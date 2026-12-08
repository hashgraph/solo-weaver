// SPDX-License-Identifier: Apache-2.0

package reality

import (
	"context"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/internal/state"
	helm2 "github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/release"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Checker is the composite abstraction for accessing the current state of the
type Checker[T any] interface {
	RefreshState(ctx context.Context) (T, error)
}

// Checkers is the aggregate of all reality checkers, providing a single entry point for callers to access the
// current state of the cluster, machines, and block node.
type Checkers struct {
	Cluster   Checker[state.ClusterState]
	Machine   Checker[state.MachineState]
	BlockNode Checker[state.BlockNodeState]
	Consensus Checker[map[string]state.ConsensusNodeState]
	Teleport  Checker[state.TeleportState]
	// Probe is the probe the checkers use, for callers that must know why the
	// cluster could not be read.
	Probe ClusterProbe
	// Firewall reads the host firewall for the drift producer. Nil in a
	// Checkers built by hand, so a unit test never runs nft; NewCheckers sets it.
	Firewall FirewallReader
}

// ---------------------------------------------------------------------------
// Injectable dependency types
// ---------------------------------------------------------------------------

// HelmManager is the subset of helm2.Manager used by the BlockNode checker.
// Swap in a fake for unit tests.
type HelmManager interface {
	ListAll() ([]*release.Release, error)
}

// KubeClient is the subset of kube.Client used by the BlockNode checker.
type KubeClient interface {
	List(ctx context.Context, kind kube.ResourceKind, namespace string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error)
}

// ClusterReachability is the outcome of probing for a Kubernetes cluster. Only
// Reachable means the cluster was observed. For the other two a checker falls
// back as it would for no cluster, and must not record what it could not see
// as gone: no kubeconfig on this host does not prove a cluster was removed.
// Unobservable proves nothing either way: the Teleport and block node checkers
// mark what they keep then as unobserved, so a destructive action doesn't take
// it for unchanged.
type ClusterReachability int

const (
	NotConfigured ClusterReachability = iota // no kubeconfig on this host
	Unobservable                             // a kubeconfig exists, but the API server did not answer
	Reachable                                // the API server answered
)

// Observed reports whether the probe reached the cluster.
func (r ClusterReachability) Observed() bool { return r == Reachable }

// Configured reports whether this host has a kubeconfig.
func (r ClusterReachability) Configured() bool { return r != NotConfigured }

// ClusterProbe reports cluster reachability. It cannot fail: an unobservable
// cluster is an outcome to fall back from, not an error to return.
// Exported so callers can provide fakes in tests.
type ClusterProbe func() ClusterReachability

// probeCluster is the production ClusterProbe.
func probeCluster() ClusterReachability {
	configured, reachable := kube.ProbeCluster()
	switch {
	case reachable:
		return Reachable
	case configured:
		return Unobservable
	default:
		return NotConfigured
	}
}

// ---------------------------------------------------------------------------
// CheckerOption — functional options applied to all sub-checkers
// ---------------------------------------------------------------------------

// checkerConfig holds all options before the sub-checkers are constructed.
type checkerConfig struct {
	sm            state.Manager
	sandboxBinDir string
	stateDir      string
	newHelm       func() (HelmManager, error)
	newKube       func() (KubeClient, error)
	newReader     func() (ClusterReader, error)
	probe         ClusterProbe
}

// CheckerOption configures the Checker.
type CheckerOption func(*checkerConfig)

func WithSandboxBinDir(dir string) CheckerOption {
	return func(c *checkerConfig) { c.sandboxBinDir = dir }
}

func WithStateDir(dir string) CheckerOption {
	return func(c *checkerConfig) { c.stateDir = dir }
}

func WithHelmFactory(fn func() (HelmManager, error)) CheckerOption {
	return func(c *checkerConfig) { c.newHelm = fn }
}

func WithKubeFactory(fn func() (KubeClient, error)) CheckerOption {
	return func(c *checkerConfig) { c.newKube = fn }
}

func WithClusterReaderFactory(fn func() (ClusterReader, error)) CheckerOption {
	return func(c *checkerConfig) { c.newReader = fn }
}

func WithClusterProbe(fn ClusterProbe) CheckerOption {
	return func(c *checkerConfig) { c.probe = fn }
}

// ---------------------------------------------------------------------------
// NewCheckers — production factory
// ---------------------------------------------------------------------------

// NewCheckers constructs a Checker composed of three focused sub-checkers.
// Production defaults are applied; use CheckerOption to override for tests.
func NewCheckers(sm state.Manager, opts ...CheckerOption) (Checkers, error) {
	cc := &checkerConfig{
		sm:        sm,
		newHelm:   func() (HelmManager, error) { return helm2.NewManager() },
		newKube:   func() (KubeClient, error) { return kube.NewClient() },
		newReader: newKubeClusterReader,
		probe:     probeCluster,
	}
	for _, o := range opts {
		o(cc)
	}

	cluster, err := NewClusterChecker(cc.sm, cc.newHelm, cc.newReader, cc.probe)
	if err != nil {
		return Checkers{}, errorx.IllegalState.Wrap(err, "failed to create cluster checker")
	}

	machine, err := NewMachineChecker(cc.sm, cc.sandboxBinDir, cc.stateDir)
	if err != nil {
		return Checkers{}, errorx.IllegalState.Wrap(err, "failed to create machine checker")
	}

	blocknode, err := NewBlockNodeChecker(cc.sm, cc.newHelm, cc.newKube, cc.probe)
	if err != nil {
		return Checkers{}, errorx.IllegalState.Wrap(err, "failed to create block node checker")
	}

	consensus, err := NewConsensusChecker(cc.sm,
		func() (ConsensusKubeClient, error) { return kube.NewClient() },
		cc.probe)
	if err != nil {
		return Checkers{}, errorx.IllegalState.Wrap(err, "failed to create consensus checker")
	}

	teleport, err := NewTeleportChecker(cc.sm, cc.newHelm, cc.probe)
	if err != nil {
		return Checkers{}, errorx.IllegalState.Wrap(err, "failed to create teleport checker")
	}

	return Checkers{
		Cluster:   cluster,
		Machine:   machine,
		BlockNode: blocknode,
		Consensus: consensus,
		Teleport:  teleport,
		Probe:     cc.probe,
		Firewall:  firewallReader(firewall.NewManager().ObserveDrift),
	}, nil
}
