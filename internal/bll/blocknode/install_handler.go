// SPDX-License-Identifier: Apache-2.0

package blocknode

import (
	"context"
	"fmt"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/bll"
	bnpkg "github.com/hashgraph/solo-weaver/internal/blocknode"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/network/shape"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/release"
)

// InstallHandler handles the ActionInstall intent for a block node.
// It resolves effective inputs (applying RequiresExplicitOverride guards so
// fields already set by a running deployment cannot be silently overridden),
// then builds an install workflow that optionally bootstraps the cluster first.
type InstallHandler struct {
	bll.BaseHandler[models.BlockNodeInputs]
	runtime *rsl.BlockNodeRuntimeResolver
	mr      software.MachineRuntime
}

// PrepareEffectiveInputs resolves the winning value for every block-node field.
// For each field the priority is: StrategyCurrent > StrategyUserInput > StrategyConfig.
// RequiresExplicitOverride fires when the user supplied a value but the current
// deployed state already owns that field and --force is set — preventing silent
// overwrites during a plain install.
func (h *InstallHandler) PrepareEffectiveInputs(
	intent models.Intent,
	inputs models.UserInputs[models.BlockNodeInputs],
) (*models.UserInputs[models.BlockNodeInputs], error) {
	return resolveBlocknodeEffectiveInputs(h.runtime, intent, inputs, nil)
}

// BuildWorkflow validates install preconditions and returns the workflow.
// If the cluster has already been created only the block node setup step is
// included; otherwise the full cluster bootstrap is prepended.
func (h *InstallHandler) BuildWorkflow(
	currentState state.State,
	inputs models.UserInputs[models.BlockNodeInputs],
) (*automa.WorkflowBuilder, error) {
	// Only a deployed release honours --force. Helm refuses to install over any
	// other existing release, so stop before the cluster steps run.
	switch info := currentState.BlockNodeState.ReleaseInfo; {
	case info.Status == release.StatusDeployed:
		if !inputs.Common.Force {
			return nil, errorx.IllegalState.New(
				"block node is already installed; cannot install again").
				WithProperty(models.ErrPropertyResolution,
					"use 'solo-provisioner block node reset' or 'solo-provisioner block node upgrade', or pass --force to continue")
		}
	case info.Status == release.StatusFailed:
		return nil, errorx.IllegalState.New(
			"block node is already installed, but its last operation failed; cannot install again").
			WithProperty(models.ErrPropertyResolution,
				"re-run 'solo-provisioner block node upgrade' or 'solo-provisioner block node reconfigure' to retry, "+
					"or 'solo-provisioner block node uninstall' first to start over")
	case !info.Absent():
		return nil, stuckReleaseError(info, "install")
	}

	// Fail fast if storage paths can't be resolved — don't set up a cluster for nothing.
	managesPlugins := !bnpkg.EffectivePluginsNamesEmpty(inputs.Custom.PluginList, inputs.Custom.ValuesFile)
	if err := bnpkg.ValidateStorageCompleteness(inputs.Custom.Storage, inputs.Custom.ChartVersion, managesPlugins); err != nil {
		return nil, err
	}

	ins := inputs.Custom

	ports, err := resolveBlockNodePorts(ins, nil)
	if err != nil {
		return nil, err
	}

	// Enable the traffic-shaper monitor in daemon.yaml only when the policy
	// plane it reconciles against was actually created — with traffic shaping
	// disabled there is no inet weaver-workload-policy classification for the daemon to watch.
	var daemonConfigStep []automa.Builder
	if ins.TrafficShapingEnabled {
		daemonConfigStep = []automa.Builder{workflows.BlockNodeDaemonConfigWorkflow(ins.Namespace, daemon.StatuszConfig{BaseURL: ins.StatuszBaseURL, PollInterval: ins.StatuszPollInterval})}
	}

	prechecks := blockNodePrechecks(ins)
	if ins.OperatorManaged {
		// A legacy release reaches here only with --force; the capsule apply adopts it.
		prechecks = append(prechecks, steps.PrecheckBlockNode(ins, inputs.Common.Force, steps.DefaultCapsuleKubeProvider))
	}
	deploySteps := append([]automa.Builder{steps.SetupBlockNode(ins)}, daemonConfigStep...)

	var wb *automa.WorkflowBuilder
	if currentState.ClusterState.Created {
		// Prechecks read only the cluster, so they run before any host change.
		stepList := append([]automa.Builder{}, prechecks...)
		stepList = append(stepList,
			// Backwards-compat guard: older released binaries did not create
			// weaver:2500 during self-install, so the account may be absent on
			// machines upgraded from an old binary. The global pre-run check only
			// verifies the binary exists, not the user account. This step is
			// idempotent and safe to repeat on up-to-date installations.
			steps.EnsureWeaverOwnerStep(),
			// Warn (never block) on non-local storage, before the long install runs.
			steps.BlockNodeStorageMediaStep(ins.Storage, ins.ChartVersion, managesPlugins),
			// Static network plane (host firewall + weaver policy persistence +
			// $EGRESS/$VETH tc shape config), grouped as the "Network Setup" phase.
			// The host firewall is owned by the block-node workflow (not the generic
			// kube cluster install); nftables is already installed/enabled by prior
			// cluster provisioning, so it's safe to apply here.
			workflows.NetworkSetupWorkflow(ins.EgressInterface, ins.LinkRate, toClassOverrides(ins.ShapeOverrides), inputs.Common.Force, ins.TrafficShapingEnabled, ports),
		)
		stepList = append(stepList, deploySteps...)
		wb = automa.NewWorkflowBuilder().WithId("block-node-install").Steps(stepList...)
	} else {
		// solo-operator needs a running cluster, so the operator path cannot bootstrap one.
		if ins.OperatorManaged {
			return nil, errx.Decorate(
				errorx.IllegalState.New("found no Kubernetes cluster; --experimental installs the block node through solo-operator, which needs one"),
				reasons.PreconditionNotMet,
				fmt.Sprintf("Run 'sudo solo-provisioner kube cluster install --profile %s --node-type block', then 'sudo solo-provisioner kube operator install', then re-run this command.", ins.Profile),
				"Or drop --experimental to set up the cluster and install the block node with Helm.")
		}
		// Standing up Kubernetes writes the system record. ForAction picked
		// the owned set from /etc/kubernetes/admin.conf before the locks were
		// taken; this branch follows the refreshed ClusterState.Created. When
		// they disagree, the install is refused, never guessed.
		if !h.Owns(bll.System) {
			return nil, errx.Decorate(
				errorx.IllegalState.New(
					"found no running Kubernetes cluster, although Kubernetes was installed when this command started"),
				reasons.PreconditionNotMet,
				"Check the control plane: sudo systemctl status kubelet, then kubectl get nodes.",
				"Re-run this command; if Kubernetes was removed, it will set the cluster up.")
		}
		stepList := []automa.Builder{
			// Same backwards-compat guard as above: ensure weaver:2500 exists
			// before the preflight check validates it. Older binaries did not
			// create this account during self-install.
			steps.EnsureWeaverOwnerStep(),
			// Warn (never block) on non-local storage, before the long install runs.
			steps.BlockNodeStorageMediaStep(ins.Storage, ins.ChartVersion, managesPlugins),
			// Block node install owns its workload-sized preflight (block provider,
			// profile, plugin preset) plus system setup, then stands up Kubernetes.
			// InstallClusterWorkflow is intentionally not reused here: it validates
			// only the substrate floor, which is weaker than the block-node floor.
			workflows.NodeSetupWorkflow(models.NodeTypeBlock, ins.Profile, ins.PluginPreset, ins.SkipHardwareChecks),
			workflows.KubernetesSetupWorkflow(h.mr),
		}
		stepList = append(stepList, prechecks...)
		stepList = append(stepList,
			// Static network plane (host firewall + weaver policy persistence +
			// $EGRESS/$VETH tc shape config), grouped as the "Network Setup" phase.
			// nftables was just installed/enabled by NodeSetupWorkflow's
			// systemSetupWorkflow, so applying the host firewall here (rather than
			// in that generic, node-type-agnostic workflow) is safe.
			workflows.NetworkSetupWorkflow(ins.EgressInterface, ins.LinkRate, toClassOverrides(ins.ShapeOverrides), inputs.Common.Force, ins.TrafficShapingEnabled, ports),
		)
		stepList = append(stepList, deploySteps...)
		wb = automa.NewWorkflowBuilder().WithId("block-node-install").Steps(stepList...)
	}
	return wb, nil
}

// toClassOverrides converts the neutral models.ShapeOverride map carried on the
// inputs into the shape package's ClassOverride map the network setup workflow
// consumes. It exists so pkg/models stays decoupled from internal/network/shape.
func toClassOverrides(in map[string]models.ShapeOverride) map[string]shape.ClassOverride {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]shape.ClassOverride, len(in))
	for name, o := range in {
		out[name] = shape.ClassOverride{Rate: o.Rate, Ceil: o.Ceil, Prio: o.Prio}
	}
	return out
}

// HandleIntent delegates to the shared BaseHandler which orchestrates all block-node intents.
func (h *InstallHandler) HandleIntent(
	ctx context.Context,
	intent models.Intent,
	inputs models.UserInputs[models.BlockNodeInputs],
) (*automa.Report, error) {
	return h.BaseHandler.HandleIntent(ctx, intent, inputs, h, patchBlockNodeStateWithTrafficShaping())
}

func NewInstallHandler(
	base bll.BaseHandler[models.BlockNodeInputs],
	runtime *rsl.BlockNodeRuntimeResolver,
	mr software.MachineRuntime) (*InstallHandler, error) {
	return &InstallHandler{BaseHandler: base, runtime: runtime, mr: mr}, nil
}
