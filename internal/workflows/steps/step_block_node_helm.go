// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/blocknode"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
)

// Direct-Helm block node path, used while the BlockNodeOperatorManaged feature gate is off.
const (
	InstallBlockNodeStepId        = "install-block-node"
	ScaleDownAfterUpgradeStepId   = "scale-down-block-node-after-upgrade"
	RolloutRestartBlockNodeStepId = "rollout-restart-block-node"
)

// installBlockNode installs the block node helm chart
func installBlockNode(profile string, valuesFile string, getManager func() (*blocknode.Manager, error)) *automa.StepBuilder {
	return automa.NewStepBuilder().WithId(InstallBlockNodeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			valuesFilePath, err := manager.ComputeValuesFile(ctx, profile, valuesFile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			installed, err := manager.InstallChart(ctx, valuesFilePath)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(blockNodeChartError(ctx, err, manager, "install")))
			}

			if !installed {
				meta[AlreadyInstalled] = "true"
			} else {
				meta[InstalledByThisStep] = "true"
				stp.State().Local().Set(InstalledByThisStep, true)
			}

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(InstalledByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.UninstallChart(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Installing Block Node")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to install Block Node")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node installed successfully")
		})
}

// blockNodeChartError enriches a failed Helm install/upgrade with an
// operator-actionable resolution. When the failure is a --timeout budget
// overrun (Helm rolled the release back under --atomic before the resources
// became ready), it fetches live pod state and recent Warning events from the
// cluster and includes them in the error so the operator sees the actual failure
// reason (e.g. ImagePullBackOff) without having to run kubectl manually.
// action is "install" or "upgrade".
func blockNodeChartError(ctx context.Context, err error, manager *blocknode.Manager, action string) error {
	namespace := manager.Namespace()
	if blocknode.IsHelmTimeoutError(err) {
		hints := []string{
			fmt.Sprintf("The block node did not become ready within the --timeout budget (%s) and was rolled back (--atomic).", manager.ResolveHelmTimeout()),
			"Re-run with a longer --timeout, e.g.:",
			fmt.Sprintf("  solo-provisioner block node %s --timeout 15m ...", action),
			"A cold first boot can be slow when the chart's resolve-plugins init container resolves plugins from Maven.",
		}
		if diag := manager.PodDiagnostics(ctx); len(diag) > 0 {
			hints = append(hints, "Pod state at timeout:")
			hints = append(hints, diag...)
		}
		return errorx.Decorate(err, "block node %s exceeded the --timeout budget", action).
			WithProperty(models.ErrPropertyResolution, hints)
	}
	return errorx.Decorate(err, "block node %s failed", action).
		WithProperty(models.ErrPropertyResolution, []string{
			"Inspect the block node pod for the underlying cause:",
			fmt.Sprintf("  kubectl -n %s get pods", namespace),
			fmt.Sprintf("  kubectl -n %s describe pod -l app.kubernetes.io/name=block-node-server", namespace),
			fmt.Sprintf("  kubectl -n %s logs -l app.kubernetes.io/name=block-node-server --all-containers", namespace),
		})
}

// upgradeBlockNodeHelm upgrades the block node by direct Helm upgrade.
//
// The upgradeBlockNode step deletes the helm-owned Services immediately
// before calling helm so that helm recreates them as fresh CREATE events.
// Cilium's eBPF service reconciler drops the `spec.type` transition UPDATE
// event (the root cause of #619) but handles CREATE cleanly, so the
// topology flip heals itself without any kube-system-wide Cilium DaemonSet
// restart. The delete is placed AFTER preflight (migration discovery,
// values-file rendering) so a preflight failure leaves the Services intact
// — the failure window between delete and helm shrinks to a function call.
// The post-upgrade reachability probe converts any remaining failure mode
// (Cilium, MetalLB, chart, firewall) into a loud workflow error. See #644.
func upgradeBlockNodeHelm(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	blockNodeManagerProvider := newBlockNodeManagerProvider(inputs)

	return automa.NewWorkflowBuilder().WithId(UpgradeBlockNodeStepId).Steps(
		EnsureHederaOwnerStep(),
		upgradeBlockNode(inputs, blockNodeManagerProvider),
		waitForBlockNode(blockNodeManagerProvider),
		verifyBlockNodeReachable(blockNodeManagerProvider),
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Upgrading Block Node")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to upgrade Block Node")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node upgraded successfully")
		})
}

// upgradeBlockNode upgrades the block node helm chart.
//
// Order matters: preflight (CheckUpgradable, BuildMigrationWorkflow, ComputeValuesFile,
// migrationWorkflow.Build) runs before DeleteHelmOwnedServices so that any
// preflight failure leaves the Services intact and the cluster reachable.
// The Services are deleted only at the commit point — immediately before the
// helm operation that would have recreated them anyway — so the failure
// window between delete and helm is a function call. Helm's atomic mode
// covers anything that fails from UpgradeChart onward.
func upgradeBlockNode(inputs models.BlockNodeInputs, getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(UpgradeBlockNodeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Preflight: any failure here is safe — Services intact, no outage.
			if err := manager.CheckUpgradable(); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errorx.Decorate(err, "block node cannot be upgraded").
					WithProperty(models.ErrPropertyResolution, []string{
						fmt.Sprintf("Inspect the release: helm history %s -n %s", inputs.Release, inputs.Namespace),
					})))
			}

			migrationWorkflow, err := blocknode.BuildMigrationWorkflow(manager, inputs.Profile, inputs.ValuesFile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if migrationWorkflow != nil {
				logx.As().Info().Msg("Breaking chart change detected, performing automatic migration")

				workflow, err := migrationWorkflow.Build()
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}

				// Commit point: delete Services immediately before the helm
				// operation that the migration workflow will perform.
				if err := manager.DeleteHelmOwnedServices(ctx); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}

				report := workflow.Execute(ctx)
				if report.Error != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(report.Error))
				}

				meta["migrated"] = "true"
				meta["upgraded"] = "true"
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
			}

			// Normal upgrade path: preflight values computation first.
			valuesFilePath, err := manager.ComputeValuesFile(ctx, inputs.Profile, inputs.ValuesFile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Commit point: delete Services immediately before helm upgrade.
			if err := manager.DeleteHelmOwnedServices(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = manager.UpgradeChart(ctx, valuesFilePath, inputs.ReuseValues)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(blockNodeChartError(ctx, err, manager, "upgrade")))
			}

			meta["upgraded"] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Upgrading Block Node chart")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to upgrade Block Node chart")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node chart upgraded successfully")
		})
}

// restartBlockNodeSteps returns the four-step sequence that scales the block node
// StatefulSet down, waits for termination, scales it back up, and waits for readiness.
// It is the building block for RolloutRestartBlockNode and conceptually mirrors
// purgeBlockNodeStorageSteps for the data-clearing path.
func restartBlockNodeSteps(inputs models.BlockNodeInputs, managerProvider func() (*blocknode.Manager, error)) []automa.Builder {
	return []automa.Builder{
		scaleDownBlockNode(inputs, managerProvider, DefaultCapsuleKubeProvider, ScaleDownBlockNodeStepId),
		waitForBlockNodeTerminated(managerProvider),
		scaleUpBlockNode(inputs, managerProvider, DefaultCapsuleKubeProvider),
		waitForBlockNode(managerProvider),
	}
}

// RolloutRestartBlockNode restarts the block node pod by scaling the StatefulSet
// down to 0, waiting for termination, scaling back up to 1, and waiting for readiness.
// This reuses the existing ScaleStatefulSet infrastructure and guarantees the pod
// picks up any configuration changes (including ConfigMap-only updates) that Helm
// did not propagate via a pod-spec diff.
func RolloutRestartBlockNode(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	managerProvider := newBlockNodeManagerProvider(inputs)

	return automa.NewWorkflowBuilder().WithId(RolloutRestartBlockNodeStepId).Steps(
		restartBlockNodeSteps(inputs, managerProvider)...,
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Restarting Block Node pod")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to restart Block Node pod")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node pod restarted successfully")
		})
}

// ScaleDownBlockNodeAfterUpgrade returns the step that leaves the block node
// StatefulSet at 0 replicas once a reconfigure/upgrade has finished, honouring
// --no-scale-up. It must run after UpgradeBlockNode: `helm upgrade` re-asserts
// the chart's replica default, so a scale-down placed any earlier is undone.
//
// Like DeleteBlockNodePersistentVolumes this is a thin public facade over the
// package-private helper, which already carries its own notify hooks. It takes a
// distinct step id because the purge prefix contributes a scale-down to the same
// workflow and two steps sharing an id collide.
func ScaleDownBlockNodeAfterUpgrade(inputs models.BlockNodeInputs) automa.Builder {
	return scaleDownBlockNode(inputs, newBlockNodeManagerProvider(inputs), DefaultCapsuleKubeProvider, ScaleDownAfterUpgradeStepId)
}
