// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// DefaultWorkflowExecutionOptions returns WorkflowExecutionOptions with all boolean options defaulted to true.
func DefaultWorkflowExecutionOptions() *models.WorkflowExecutionOptions {
	return &models.WorkflowExecutionOptions{
		ExecutionMode: automa.StopOnError,
		RollbackMode:  automa.ContinueOnError,
	}
}

// InstallClusterWorkflow creates a workflow to set up a kubernetes cluster.
//
// It is workload-agnostic: it validates only the Kubernetes substrate hardware floor
// (what Kubernetes itself needs), not any per-workload sizing. Per-workload preflight
// belongs to the node install commands (e.g. block node install), which run
// NodeSetupWorkflow before composing KubernetesSetupWorkflow themselves.
// profile selects the preflight hardware floor: when non-empty, a workload-sized
// check for (nodeType, profile) runs instead of the workload-agnostic substrate
// floor — so `kube cluster install --profile mainnet --node-type consensus`
// validates the host against that workload. Both are optional (empty profile keeps
// the substrate-only floor).
//
// Cluster install is workload-agnostic and does NOT install the solo-operator: the
// operator chart/images may live in a private registry, so it is installed separately by
// `kube operator install` (see InstallOperatorWorkflow) once its image-pull secret
// is in place. See docs/dev/acceptance-tests.md §F.
func InstallClusterWorkflow(skipHardwareChecks bool, mr software.MachineRuntime, profile, nodeType string) *automa.WorkflowBuilder {
	preflight := SubstrateSetupWorkflow(skipHardwareChecks)
	if profile != "" {
		preflight = NodeSetupWorkflow(nodeType, profile, "", skipHardwareChecks)
	}
	return automa.NewWorkflowBuilder().
		WithId("setup-kubernetes").
		Steps(
			preflight,
			KubernetesSetupWorkflow(mr),
		)
}

// InstallOperatorWorkflow installs the solo-operator (and its bundled CRDs) into an
// existing cluster. It is decoupled from cluster install because the operator chart
// and images can be in a private registry: the caller must first place an image-pull
// secret (imagePullSecret) in the operator namespace, which the operator's pods
// reference. imagePullSecret is passed to the chart as imagePullSecrets; empty
// installs with no pull secret (public images only). allowUpgrade permits upgrading
// an already-installed operator to the pinned version (otherwise a version mismatch
// fails rather than silently changing a running operator).
func InstallOperatorWorkflow(imagePullSecret string, allowUpgrade bool) *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().
		WithId("install-operator").
		Steps(
			steps.InstallSoloOperator(imagePullSecret, allowUpgrade),
		)
}

// UninstallOperatorWorkflow removes the solo-operator release.
func UninstallOperatorWorkflow() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().
		WithId("uninstall-operator").
		Steps(
			steps.UninstallSoloOperator(),
		)
}

// KubernetesSetupWorkflow installs and configures Kubernetes components.
// Rendered as the "Kubernetes Setup" phase in the TUI. It is node-type-agnostic and is
// composed both by InstallClusterWorkflow (cluster install) and by node install handlers
// (e.g. block node install) after their own workload preflight + system setup.
func KubernetesSetupWorkflow(mr software.MachineRuntime) *automa.WorkflowBuilder {
	wfSteps := []automa.Builder{
		// Must run before any Kubernetes component is installed or configured.
		steps.CheckKubernetesHost(mr),

		// setup env for k8s
		steps.DisableSwap(),
		steps.ConfigureSysctlForKubernetes(),
		steps.SetupBindMounts(),

		// kubelet
		steps.SetupKubelet(mr),
		steps.VerifyExecutablesStep("kubelet"),
		steps.SetupSystemdService(software.KubeletServiceName),

		// setup cli tools
		steps.SetupKubectl(mr),
		steps.SetupHelm(mr), // required by MetalLB setup, so we install it earlier
		steps.SetupK9s(mr),
		steps.SetupShellCompletion(),

		// CRI-O
		steps.SetupCrio(mr),
		steps.VerifyExecutablesStep(software.CrioArtifactName),
		steps.SetupSystemdService(software.CrioServiceName),

		// kubeadm
		steps.SetupKubeadm(mr),

		// init cluster
		steps.InitializeCluster(),
		// Record the CLI version as soon as a cluster exists, whichever command
		// created it, so a later step's failure cannot leave it unrecorded:
		// without it the next invocation synthesises the 0.0.0 baseline and
		// re-runs historical startup migrations on this cluster.
		steps.RecordProvisionerVersion(),

		steps.SetupCilium(mr),
		steps.StartCilium(),

		steps.SetupMetalLB(),

		steps.DeployMetricsServer(nil),

		steps.CheckClusterHealth(),
	}

	return automa.NewWorkflowBuilder().
		WithId("kubernetes-setup").
		Steps(wfSteps...).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().PhaseStart(ctx, stp, "Kubernetes Setup")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseFailure(ctx, stp, rpt, "Kubernetes Setup")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseCompletion(ctx, stp, rpt, "Kubernetes Setup")
		})
}

// WithWorkflowExecutionMode applies the given WorkflowExecutionOptions to the provided WorkflowBuilder.
// If opts is nil, it uses DefaultWorkflowExecutionOptions.
func WithWorkflowExecutionMode(wf *automa.WorkflowBuilder, opts *models.WorkflowExecutionOptions) *automa.WorkflowBuilder {
	if opts == nil {
		opts = DefaultWorkflowExecutionOptions()
	}

	return wf.WithExecutionMode(opts.ExecutionMode).WithRollbackMode(opts.RollbackMode)
}

// UninstallClusterWorkflow creates a workflow to tear down a kubernetes cluster.
// The teardown runs only after reset-cluster completed, in every execution
// mode. Call steps.CheckClusterResettable first, so a reset that cannot run is
// refused before anything is recorded.
func UninstallClusterWorkflow() *automa.WorkflowBuilder {
	teardownSteps := []automa.Builder{
		// Stop services
		steps.RemoveDaemonServiceStep(models.Paths()),
		steps.TeardownSystemdService(software.CrioServiceName),
		steps.TeardownSystemdService(software.KubeletServiceName),

		// Remove bind mounts
		steps.TeardownBindMounts(),

		// Remove systemd service files
		steps.RemoveSystemdServiceFiles(),

		// Remove configuration directories
		steps.RemoveConfigDirectories(),

		// Remove the kubectl/helm bash completion loaders
		steps.RemoveShellCompletionLoaders(),

		// Cleanup weaver files (preserving downloads)
		steps.CleanupWeaverFiles(),
	}

	return automa.NewWorkflowBuilder().
		WithId("teardown-kubernetes").
		Steps(steps.ResetCluster(), steps.AfterClusterReset(teardownSteps...))
}
