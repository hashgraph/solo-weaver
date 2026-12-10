// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/reality"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// LiveSources are what PlanLive reads.
type LiveSources struct {
	State   state.Manager
	Cluster reality.Checker[state.ClusterState]
	Machine reality.Checker[state.MachineState]
	Managed func() ([]reality.ManagedRelease, error)
	Catalog func() (*software.InfrastructureCatalog, error)
	// Probe must be the probe the cluster checker uses.
	Probe reality.ClusterProbe
	// ServiceState returns a systemd unit's ActiveState. It is optional: when
	// nil, a cluster that cannot be read gets no hint about cri-o and the
	// kubelet.
	ServiceState func(ctx context.Context, name string) (string, error)
}

// PlanLive plans the upgrade of the cluster as it runs now. It reads state and
// the cluster and writes nothing: the checkers return what they read without
// recording it. It takes no lock, because a plan is a snapshot that the next
// call recomputes anyway.
//
// The cluster is read directly, not through the runtime resolver, which keeps
// the recorded cluster when the read fails: the plan must see a failed read to
// refuse to plan from it.
func PlanLive(ctx context.Context, src LiveSources, opts Options) (Plan, error) {
	shape, m, reach, err := readLive(ctx, src)
	if err != nil {
		return Plan{}, err
	}
	if !reach.Observed() {
		return blockedPlan(m, opts, unreachableBlocker(ctx, src, reach))
	}
	plan, err := Resolve(shape, m, opts)
	return explainNotObserved(ctx, src, plan), err
}

// readLive reads the matrix of the embedded catalog and the live shape. When
// the probe cannot reach the cluster it reads nothing more and returns an
// empty shape with the probe's answer.
func readLive(ctx context.Context, src LiveSources) (rsl.ClusterShape, Matrix, reality.ClusterReachability, error) {
	if src.State == nil || src.Cluster == nil || src.Machine == nil || src.Managed == nil || src.Catalog == nil || src.Probe == nil {
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalArgument.New("every live source must be set")
	}

	// The cluster checker falls back to recorded values, so load them first.
	var recorded *state.State
	switch err := src.State.Refresh(); {
	case err == nil:
		st := src.State.State()
		recorded = &st
	case !errorx.IsOfType(err, state.NotFoundError):
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalState.Wrap(err, "failed to read the recorded state")
	}

	cat, err := src.Catalog()
	if err != nil {
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalState.Wrap(err, "failed to load the catalog")
	}
	m, err := MatrixFromCatalog(cat)
	if err != nil {
		return rsl.ClusterShape{}, Matrix{}, 0, err
	}
	// With no kubeconfig the cluster checker returns the record as read, so the
	// plan would come from the record.
	reach := src.Probe()
	if !reach.Observed() {
		return rsl.ClusterShape{}, m, reach, nil
	}

	managed, err := src.Managed()
	if err != nil {
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalState.Wrap(err, "failed to list the managed releases")
	}

	var live state.State
	if live.MachineState, err = src.Machine.RefreshState(ctx); err != nil {
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalState.Wrap(err, "failed to read the host")
	}
	if live.ClusterState, err = src.Cluster.RefreshState(ctx); err != nil {
		return rsl.ClusterShape{}, Matrix{}, 0, errorx.IllegalState.Wrap(err, "failed to read the cluster")
	}

	// Live values always win; the record says what was there before, such as a
	// release that went away.
	return rsl.ResolveClusterShape(live, recorded, managed), m, reach, nil
}

// unreachableBlocker is the blocker for a cluster the probe could not reach. It
// names the cause and what to do about it.
func unreachableBlocker(ctx context.Context, src LiveSources, r reality.ClusterReachability) Blocker {
	cause, remedy := unreachableOnNode(ctx, src, r)
	logx.As().Warn().Msg("Cannot reach the cluster; cannot plan the cluster upgrade: " + cause)
	return Blocker{Code: BlockerNotObserved, Detail: cause + "; " + remedy}
}

// unreachable says why the probe could not reach the cluster and what to do.
func unreachable(r reality.ClusterReachability) (cause, remedy string) {
	if !r.Configured() {
		return "no kubeconfig was found in KUBECONFIG or $HOME/.kube/config",
			"run the command with sudo, or set KUBECONFIG to the cluster's admin kubeconfig"
	}
	return "the Kubernetes API server did not answer",
		"check it with 'kubectl get --raw /readyz', then run the command again"
}

// unreachableOnNode is unreachable, except that when the API server did not
// answer and cri-o or the kubelet is not running, starting them is what to do.
func unreachableOnNode(ctx context.Context, src LiveSources, r reality.ClusterReachability) (cause, remedy string) {
	cause, remedy = unreachable(r)
	if r.Configured() {
		if hint := nodeServicesHint(ctx, src); hint != "" {
			remedy = hint
		}
	}
	return cause, remedy
}

// explainNotObserved adds the cri-o and kubelet hint to a plan blocked because
// the cluster could not be fully read.
func explainNotObserved(ctx context.Context, src LiveSources, plan Plan) Plan {
	i := slices.IndexFunc(plan.Blockers, func(b Blocker) bool { return b.Code == BlockerNotObserved })
	if i < 0 {
		return plan
	}
	if hint := nodeServicesHint(ctx, src); hint != "" {
		plan.Blockers = slices.Clone(plan.Blockers)
		plan.Blockers[i].Detail += "; " + hint
	}
	return plan
}

// nodeServicesHint says what to do when cri-o or the kubelet is not active: the
// API server and the node depend on both. It returns "" when both are active,
// or when systemd cannot tell.
func nodeServicesHint(ctx context.Context, src LiveSources) string {
	if src.ServiceState == nil {
		return ""
	}
	var states []string
	stopped, starting, crioStopped := false, false, false
	for _, name := range []string{software.CrioServiceName, software.KubeletServiceName} {
		st, err := src.ServiceState(ctx, name)
		if err != nil {
			logx.As().Debug().Err(err).Str("service", name).Msg("Could not read the service's state from systemd")
			return ""
		}
		switch st {
		case "active":
			continue
		case "activating", "reloading":
			starting = true
		default:
			stopped = true
			crioStopped = crioStopped || name == software.CrioServiceName
		}
		states = append(states, name+" is "+st)
	}
	start := steps.StartNodeServicesHint
	switch {
	case starting && !crioStopped:
		// A start queued behind cri-o shows the kubelet as inactive until
		// cri-o is up, so a service still starting means wait. A stopped
		// cri-o never brings the kubelet up, however long it restarts.
		return fmt.Sprintf("systemd reports %s; cri-o can take minutes to start, as a new cri-o minor removes every pod first. "+
			"Wait until 'systemctl is-active crio kubelet' prints active twice, then run the command again. "+
			"If a service stays inactive, %s", strings.Join(states, " and "), strings.ToLower(start[:1])+start[1:])
	case stopped || starting:
		return fmt.Sprintf("systemd reports %s. %s, then run the command again", strings.Join(states, " and "), start)
	}
	return ""
}
