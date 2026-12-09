// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"slices"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/blocknode"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"

	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"helm.sh/helm/v3/pkg/release"
	"sigs.k8s.io/yaml"
)

const (
	SetupBlockNodeStepId             = "setup-block-node"
	SetupBlockNodeStorageStepId      = "setup-block-node-storage"
	CreateBlockNodeNamespaceStepId   = "create-block-node-namespace"
	CreateBlockNodePVsStepId         = "create-block-node-pvs"
	DeleteBlockNodePVsStepId         = "delete-block-node-pvs"
	RecreateBlockNodeStorageStepId   = "recreate-block-node-storage"
	UninstallBlockNodeStepId         = "uninstall-block-node"
	UpgradeBlockNodeStepId           = "upgrade-block-node"
	EnsureStorageMigrationsStepId    = "ensure-block-node-storage-migrations"
	WaitForBlockNodeStepId           = "wait-for-block-node"
	ResetBlockNodeStepId             = "reset-block-node"
	PurgeBlockNodeStorageStepId      = "purge-block-node-storage"
	ScaleDownBlockNodeStepId         = "scale-down-block-node"
	ClearBlockNodeStorageStepId      = "clear-block-node-storage"
	ScaleUpBlockNodeStepId           = "scale-up-block-node"
	WaitForBlockNodeTerminatedStepId = "wait-for-block-node-terminated"
	VerifyBlockNodeReachableStepId   = "verify-block-node-reachable"
)

// SetupBlockNode prepares the host (owner, storage, namespace, PVs) and deploys the block node, through solo-operator (#1319) or direct Helm.
func SetupBlockNode(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	blockNodeManagerProvider := newBlockNodeManagerProvider(inputs)

	return automa.NewWorkflowBuilder().WithId(SetupBlockNodeStepId).Steps(slices.Concat(
		[]automa.Builder{
			EnsureHederaOwnerStep(),
			setupBlockNodeStorage(blockNodeManagerProvider),
			createBlockNodeNamespace(blockNodeManagerProvider),
			createBlockNodePVs(blockNodeManagerProvider),
		},
		deployBlockNode(inputs, blockNodeManagerProvider),
		[]automa.Builder{verifyBlockNodeReachable(blockNodeManagerProvider)},
	)...).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().PhaseStart(ctx, stp, "Block Node Deployment")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseFailure(ctx, stp, rpt, "Block Node Deployment")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseCompletion(ctx, stp, rpt, "Block Node Deployment")
		})
}

// setupBlockNodeStorage creates the required directories for block node storage
func setupBlockNodeStorage(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(SetupBlockNodeStorageStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.SetupStorage(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			stp.State().Local().Set(ConfiguredByThisStep, true)

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Setting up Block Node storage directories")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to setup Block Node storage directories")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node storage directories setup successfully")
		})
}

// createBlockNodeNamespace creates the block-node namespace in the cluster
func createBlockNodeNamespace(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(CreateBlockNodeNamespaceStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = manager.CreateNamespace(ctx, models.Paths().TempDir)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			stp.State().Local().Set(ConfiguredByThisStep, true)

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(ConfiguredByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.DeleteNamespace(ctx, models.Paths().TempDir); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Creating Block Node namespace")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create Block Node namespace")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node namespace created successfully")
		})
}

// createBlockNodePVs creates the PersistentVolumes and PersistentVolumeClaims for blocknode
func createBlockNodePVs(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(CreateBlockNodePVsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.CreatePersistentVolumes(ctx, models.Paths().TempDir); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			stp.State().Local().Set(ConfiguredByThisStep, true)

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(ConfiguredByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.DeleteAllPersistentVolumes(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Creating Block Node PVs and PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create Block Node PVs and PVCs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node PVs and PVCs created successfully")
		})
}

func UninstallBlockNode(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	blockNodeManagerProvider := newBlockNodeManagerProvider(inputs)
	return automa.NewWorkflowBuilder().WithId(UninstallBlockNodeStepId).Steps(
		uninstallBlockNode(inputs, blockNodeManagerProvider, DefaultCapsuleKubeProvider),
	)
}

// deleteBlockNodeCapsule deletes the HelmCapsule, if any, and waits for the operator to uninstall the release; it reports whether a capsule existed.
func deleteBlockNodeCapsule(ctx context.Context, inputs models.BlockNodeInputs, capsuleProvider CapsuleKubeProvider) (bool, error) {
	kc, err := capsuleProvider(ctx)
	if err != nil {
		return false, err
	}

	apiVersion := kube.SoloOperatorGroup + "/" + kube.SoloOperatorVersion
	name := blockNodeCapsuleName(inputs)

	exists, err := kc.ResourceExists(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name)
	if err != nil || !exists {
		return false, err
	}

	if _, err := kc.DeleteResource(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name); err != nil {
		return false, err
	}
	// The operator's finalizer drops the CR only after its helm uninstall succeeds.
	if err := waitForResourceGone(ctx, kc, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name, nil); err != nil {
		return false, errx.Decorate(err, reasons.PreconditionNotMet,
			fmt.Sprintf("Inspect the capsule and its finalizer: kubectl -n %s describe helmcapsule %s", inputs.Namespace, name),
			"Check the solo-operator logs: kubectl -n solo-operator logs deploy/solo-operator-controller-manager")
	}
	logx.As().Info().Str("name", name).Msg("HelmCapsule deleted and its Helm release uninstalled by the operator")
	return true, nil
}

// uninstallBlockNode deletes the HelmCapsule when operator-managed, otherwise helm-uninstalls the release. PVs and PVCs stay.
func uninstallBlockNode(
	inputs models.BlockNodeInputs,
	getManager func() (*blocknode.Manager, error),
	capsuleProvider CapsuleKubeProvider,
) *automa.StepBuilder {
	stepId := UninstallBlockNodeStepId
	if !inputs.OperatorManaged {
		stepId = InstallBlockNodeStepId // main's id for this step
	}
	return automa.NewStepBuilder().WithId(stepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if inputs.OperatorManaged {
				deleted, err := deleteBlockNodeCapsule(ctx, inputs, capsuleProvider)
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
				if deleted {
					return automa.StepSuccessReport(stp.Id())
				}
			}

			// No capsule: uninstall the weaver-helm-managed release.
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Direct Helm keeps main's behavior: UninstallChart runs unconditionally and reports a missing release itself.
			if inputs.OperatorManaged {
				installed, err := manager.IsInstalled()
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
				if !installed {
					logx.As().Info().Str("release", inputs.Release).Msg("No HelmCapsule and no Helm release found; nothing to uninstall")
					return automa.StepSuccessReport(stp.Id())
				}
			}

			if err := manager.UninstallChart(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			logx.As().Info().Str("release", inputs.Release).Msg("Uninstalled legacy Helm-managed block node release")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Uninstalling Block Node")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to uninstall Block Node")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node uninstalled successfully")
		})
}

// waitForBlockNode waits for the block node pod to be ready
func waitForBlockNode(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitForBlockNodeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.WaitForPodReady(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Waiting for Block Node to be ready")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block Node failed to become ready")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node is ready")
		})
}

// UpgradeBlockNode applies the capsule for both upgrade and reconfigure, adopting a legacy Helm release in place.
func UpgradeBlockNode(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	if !inputs.OperatorManaged {
		return upgradeBlockNodeHelm(inputs)
	}
	blockNodeManagerProvider := newBlockNodeManagerProvider(inputs)

	// Restart Cilium if the Service shape changed (#619).
	recordShape, healCilium := BlockNodeServiceShapeGuard(inputs, DefaultCapsuleKubeProvider)

	return automa.NewWorkflowBuilder().WithId(UpgradeBlockNodeStepId).Steps(slices.Concat(
		[]automa.Builder{
			EnsureHederaOwnerStep(),
			// Create PV/PVCs for storage a newer chart requires; no-op without such a boundary.
			EnsureBlockNodeStorageMigrations(inputs),
			recordShape,
		},
		deployBlockNodeCapsule(inputs, blockNodeManagerProvider, inputs.ReuseValues),
		[]automa.Builder{
			healCilium,
			verifyBlockNodeReachable(blockNodeManagerProvider),
		},
	)...).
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

// EnsureBlockNodeStorageMigrations creates the PV/PVCs a newer chart needs before the capsule is applied; no-op otherwise.
func EnsureBlockNodeStorageMigrations(inputs models.BlockNodeInputs) automa.Builder {
	managerProvider := newBlockNodeManagerProvider(inputs)
	return automa.NewStepBuilder().WithId(EnsureStorageMigrationsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			manager, err := managerProvider()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			wf, err := blocknode.BuildStorageMigrationWorkflow(manager, inputs.Profile, inputs.ValuesFile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if wf == nil {
				// No breaking-boundary storage migration applies.
				return automa.StepSuccessReport(stp.Id())
			}

			workflow, err := wf.Build()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if report := workflow.Execute(ctx); report.Error != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(report.Error))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Preparing storage for chart changes")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to prepare storage for chart changes")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Storage prepared for chart changes")
		})
}

// deployBlockNode installs the block node: the capsule path never reuses values (a --force re-apply is a clean render), the Helm path installs and waits for the pod.
func deployBlockNode(inputs models.BlockNodeInputs, getManager func() (*blocknode.Manager, error)) []automa.Builder {
	if inputs.OperatorManaged {
		return deployBlockNodeCapsule(inputs, getManager, false)
	}
	return []automa.Builder{
		installBlockNode(inputs.Profile, inputs.ValuesFile, getManager),
		waitForBlockNode(getManager),
	}
}

// deployBlockNodeCapsule ensures the Orbit, applies the HelmCapsule, and waits for it to be ready.
func deployBlockNodeCapsule(inputs models.BlockNodeInputs, getManager func() (*blocknode.Manager, error), reuseValues bool) []automa.Builder {
	valuesFn := func(ctx context.Context) ([]byte, error) {
		manager, err := getManager()
		if err != nil {
			return nil, err
		}
		return manager.ComputeValues(ctx, inputs.Profile, inputs.ValuesFile)
	}
	legacy := func() (*release.Release, error) {
		manager, err := getManager()
		if err != nil {
			return nil, err
		}
		return manager.GetRelease()
	}
	restore := &blockNodeCapsuleRestore{}
	return []automa.Builder{
		EnsureBlockNodeOrbit(inputs, DefaultCapsuleKubeProvider),
		CreateBlockNodeCapsule(inputs, valuesFn, reuseValues, legacy, restore, DefaultCapsuleKubeProvider),
		WaitForBlockNodeCapsuleReady(inputs, restore, DefaultCapsuleKubeProvider),
	}
}

// newBlockNodeManagerProvider creates a lazy-initialized block node manager provider
// This ensures that the manager is only created once and shared across steps, while also allowing for proper error handling during initialization.
func newBlockNodeManagerProvider(inputs models.BlockNodeInputs) func() (*blocknode.Manager, error) {
	var blockNodeManager *blocknode.Manager
	return func() (*blocknode.Manager, error) {
		if blockNodeManager == nil {
			var err error
			blockNodeManager, err = blocknode.NewManager(inputs)
			if err != nil {
				return nil, err
			}
		}
		return blockNodeManager, nil
	}
}

// purgeBlockNodeStorageSteps returns the steps to scale down, wait for termination, and clear storage
func purgeBlockNodeStorageSteps(inputs models.BlockNodeInputs, managerProvider func() (*blocknode.Manager, error), capsuleProvider CapsuleKubeProvider) []automa.Builder {
	return []automa.Builder{
		scaleDownBlockNode(inputs, managerProvider, capsuleProvider, ScaleDownBlockNodeStepId),
		waitForBlockNodeTerminated(managerProvider),
		clearBlockNodeStorage(managerProvider),
	}
}

// ResetBlockNode resets the block node by clearing all storage and, unless
// inputs.LeaveScaledDown is set, restarting the pod and waiting for it to be ready.
//
// deployedStorage is the storage configuration the block node is currently
// running with; the directories are cleared there rather than at
// inputs.Storage, which is where the operator wants them next. The two differ
// only under inputs.PurgeStorage, the one flag that can move a block node to new
// paths — a local PV's hostPath is immutable, so the PVs/PVCs are deleted and
// recreated between clearing the old directories and starting the pod again.
func ResetBlockNode(deployedStorage models.BlockNodeStorage, inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	deployedIns := inputs
	deployedIns.Storage = deployedStorage

	managerProvider := newBlockNodeManagerProvider(inputs)

	stepList := purgeBlockNodeStorageSteps(deployedIns, newBlockNodeManagerProvider(deployedIns), DefaultCapsuleKubeProvider)
	if inputs.PurgeStorage {
		stepList = append(stepList, RecreateBlockNodeStorage(inputs))
	}
	if !inputs.LeaveScaledDown {
		stepList = append(stepList,
			scaleUpBlockNode(inputs, managerProvider, DefaultCapsuleKubeProvider),
			waitForBlockNode(managerProvider),
		)
	}

	return automa.NewWorkflowBuilder().WithId(ResetBlockNodeStepId).Steps(stepList...).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Resetting Block Node")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to reset Block Node")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node reset successfully")
		})
}

// DeleteBlockNodePersistentVolumes returns the step that deletes the block
// node's PVCs and PVs by label selector. Used by the uninstall --purge-storage
// workflow after the data directories have been wiped.
//
// This is a thin public facade over the package-private deleteBlockNodePVs
// helper; handlers in internal/bll/blocknode/ cannot reach the helper directly.
// The inner step already carries its own DeleteBlockNodePVsStepId and notify
// hooks (StepStart/StepFailure/StepCompletion), so no wrapper workflow is
// added here — wrapping would either collide on the step id or duplicate the
// notifications.
func DeleteBlockNodePersistentVolumes(inputs models.BlockNodeInputs) automa.Builder {
	return deleteBlockNodePVs(newBlockNodeManagerProvider(inputs))
}

// PurgeBlockNodeStorage scales down the block node and clears all storage.
// This does NOT scale back up - use ResetBlockNode if you need to restart the pod after clearing.
func PurgeBlockNodeStorage(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	managerProvider := newBlockNodeManagerProvider(inputs)

	return automa.NewWorkflowBuilder().WithId(PurgeBlockNodeStorageStepId).Steps(
		purgeBlockNodeStorageSteps(inputs, managerProvider, DefaultCapsuleKubeProvider)...,
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Purging Block Node storage")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to purge Block Node storage")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node storage purged")
		})
}

// setBlockNodeReplicas re-applies the capsule with the new replicaCount when operator-managed, otherwise scales the StatefulSet.
func setBlockNodeReplicas(ctx context.Context, inputs models.BlockNodeInputs, manager *blocknode.Manager, capsuleProvider CapsuleKubeProvider, scaledDown bool) error {
	replicas := int32(1)
	if scaledDown {
		replicas = 0
	}
	if !inputs.OperatorManaged {
		return manager.ScaleStatefulSet(ctx, replicas)
	}

	kc, err := capsuleProvider(ctx)
	if err != nil {
		return err
	}
	apiVersion := kube.SoloOperatorGroup + "/" + kube.SoloOperatorVersion
	name := blockNodeCapsuleName(inputs)

	exists, err := kc.ResourceExists(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name)
	if err != nil {
		return err
	}

	if !exists {
		// Legacy release: no operator to fight, scale the StatefulSet directly.
		return manager.ScaleStatefulSet(ctx, replicas)
	}

	// Read-modify-write of the live spec.values: keeps other values and does not re-render config.
	deployed, _, err := kc.GetResourceNestedMap(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name, "spec", "values")
	if err != nil {
		return err
	}
	if deployed == nil {
		deployed = map[string]interface{}{}
	}
	deployed["replicaCount"] = replicas
	valuesYAML, err := yaml.Marshal(deployed)
	if err != nil {
		return err
	}
	capsule, err := buildBlockNodeHelmCapsule(inputs, valuesYAML, operatorv1alpha1.HelmValuesModeReset)
	if err != nil {
		return err
	}
	return kc.ApplyTyped(ctx, capsule)
}

// scaleDownBlockNode scales to 0; stepId avoids id collisions when used twice in a workflow.
func scaleDownBlockNode(inputs models.BlockNodeInputs, getManager func() (*blocknode.Manager, error), capsuleProvider CapsuleKubeProvider, stepId string) automa.Builder {
	return automa.NewStepBuilder().WithId(stepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := setBlockNodeReplicas(ctx, inputs, manager, capsuleProvider, true); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{ConfiguredByThisStep: "true"}
			stp.State().Local().Set(ConfiguredByThisStep, true)
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			// On rollback, scale back up.
			if v, _ := stp.State().Local().Bool(ConfiguredByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := setBlockNodeReplicas(ctx, inputs, manager, capsuleProvider, false); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Scaling down Block Node StatefulSet")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to scale down Block Node StatefulSet")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node StatefulSet scaled down successfully")
		})
}

// waitForBlockNodeTerminated waits for all block node pods to terminate
func waitForBlockNodeTerminated(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitForBlockNodeTerminatedStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.WaitForPodsTerminated(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Waiting for Block Node pods to terminate")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block Node pods failed to terminate")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node pods terminated")
		})
}

// clearBlockNodeStorage clears all block node storage directories
func clearBlockNodeStorage(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(ClearBlockNodeStorageStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := manager.ResetStorage(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[ConfiguredByThisStep] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Clearing Block Node storage")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to clear Block Node storage")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node storage cleared successfully")
		})
}

// scaleUpBlockNode scales up the block node StatefulSet to 1 replica
func scaleUpBlockNode(inputs models.BlockNodeInputs, getManager func() (*blocknode.Manager, error), capsuleProvider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(ScaleUpBlockNodeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if err := setBlockNodeReplicas(ctx, inputs, manager, capsuleProvider, false); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{ConfiguredByThisStep: "true"}
			stp.State().Local().Set(ConfiguredByThisStep, true)
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			// On rollback, scale back down (though this is an unusual case).
			if v, _ := stp.State().Local().Bool(ConfiguredByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := setBlockNodeReplicas(ctx, inputs, manager, capsuleProvider, true); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Scaling up Block Node StatefulSet")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to scale up Block Node StatefulSet")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node StatefulSet scaled up successfully")
		})
}

// deleteBlockNodePVs deletes all known block-node PVs and PVCs by name.
func deleteBlockNodePVs(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(DeleteBlockNodePVsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := manager.DeleteAllPersistentVolumes(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Deleting Block Node PVs and PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to delete Block Node PVs and PVCs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node PVs and PVCs deleted")
		})
}

// RecreateBlockNodeStorage deletes existing PVs/PVCs, creates storage directories at the
// new paths, then creates fresh PVs/PVCs bound to those directories.
// It is used in the reconfigure --with-reset workflow to apply storage path changes.
func RecreateBlockNodeStorage(inputs models.BlockNodeInputs) *automa.WorkflowBuilder {
	managerProvider := newBlockNodeManagerProvider(inputs)

	return automa.NewWorkflowBuilder().WithId(RecreateBlockNodeStorageStepId).Steps(
		deleteBlockNodePVs(managerProvider),
		setupBlockNodeStorage(managerProvider),
		createBlockNodePVs(managerProvider),
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Recreating Block Node storage")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to recreate Block Node storage")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node storage recreated successfully")
		})
}

// verifyBlockNodeReachable TCP-dials the block-node LoadBalancer Service from
// the solo-provisioner host process. No-ops when LoadBalancerEnabled is false
// (local profile). See `blocknode.Manager.VerifyExternalReachable`.
func verifyBlockNodeReachable(getManager func() (*blocknode.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(VerifyBlockNodeReachableStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			manager, err := getManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := manager.VerifyExternalReachable(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Verifying Block Node external reachability")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block Node is not reachable from the provisioner host")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node external reachability verified")
		})
}
