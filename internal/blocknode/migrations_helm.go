// SPDX-License-Identifier: Apache-2.0

package blocknode

import (
	"context"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/migration"
	"github.com/joomcode/errorx"
)

// BuildMigrationWorkflow is the direct-Helm migration: the storage-prep steps followed by one
// StatefulSet delete + Helm upgrade to the target version. Returns nil when no migration applies.
func BuildMigrationWorkflow(manager *Manager, profile, valuesFile string) (*automa.WorkflowBuilder, error) {
	plan, err := planStorageMigrations(manager, profile, valuesFile)
	if err != nil || plan == nil {
		return nil, err
	}

	targetVersion := manager.blockNodeInputs.ChartVersion
	upgradeStep := buildMigrationUpgradeStep(manager, plan.mctx, plan.installedVersion, targetVersion, profile, valuesFile, plan.migrations)
	return plan.workflow.Steps(upgradeStep), nil
}

// buildMigrationUpgradeStep creates the final workflow step that performs a single
// StatefulSet delete + Helm upgrade after all storage migrations have created their PV/PVCs.
//
// On rollback, it downgrades to the installed version and cleans up all PV/PVCs
// created by the migration steps.
func buildMigrationUpgradeStep(
	manager *Manager,
	mctx *migration.Context,
	installedVersion, targetVersion, profile, valuesFile string,
	migrations []migration.Migration,
) automa.Builder {
	return automa.NewStepBuilder().
		WithId("migration-upgrade-chart").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			l.Info().
				Str("target", targetVersion).
				Int("migrationsApplied", len(migrations)).
				Msg("All storage PV/PVCs created, upgrading chart to target version")

			// Compute values file for the final target version (all storages now exist)
			valuesFilePath, err := manager.ComputeValuesFile(ctx, profile, valuesFile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(
					errorx.IllegalState.Wrap(err, "failed to compute values file for target version")))
			}

			// Delete StatefulSet with orphan cascade — Kubernetes forbids
			// in-place updates to volumeClaimTemplates.
			if err := manager.DeleteStatefulSetForUpgrade(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Single Helm upgrade to the final target version
			if err := manager.UpgradeChart(ctx, valuesFilePath, false); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(
					errorx.IllegalState.Wrap(err, "failed to upgrade chart to target version")))
			}

			l.Info().Str("version", targetVersion).Msg("Chart upgraded successfully after migrations")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			l.Warn().
				Str("target", installedVersion).
				Msg("Rolling back migration upgrade, downgrading chart")

			// Temporarily set version to installed version for ComputeValuesFile + UpgradeChart
			originalVersion := manager.blockNodeInputs.ChartVersion
			manager.blockNodeInputs.ChartVersion = installedVersion
			defer func() { manager.blockNodeInputs.ChartVersion = originalVersion }()

			valuesFilePath, err := manager.ComputeValuesFile(ctx, profile, valuesFile)
			if err != nil {
				l.Error().Err(err).Msg("Rollback failed: could not compute values file")
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Delete StatefulSet before downgrade (volumeClaimTemplates may differ)
			if err := manager.DeleteStatefulSetForUpgrade(ctx); err != nil {
				l.Warn().Err(err).Msg("Failed to delete StatefulSet during rollback, continuing")
			}

			if err := manager.UpgradeChart(ctx, valuesFilePath, false); err != nil {
				l.Error().Err(err).Msg("Rollback failed: could not downgrade chart")
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Clean up all PV/PVCs created by migrations (best-effort)
			for _, m := range migrations {
				sm, ok := m.(*StorageMigration)
				if !ok {
					continue
				}
				l.Info().Str("storage", sm.storage.Name).Msg("Cleaning up PV/PVC after rollback")
				if delErr := manager.kubeClient.DeletePVC(ctx, manager.blockNodeInputs.Namespace, sm.storage.PVCName); delErr != nil {
					l.Warn().Err(delErr).Str("pvc", sm.storage.PVCName).Msg("Could not delete PVC")
				}
				if delErr := manager.kubeClient.DeletePV(ctx, sm.storage.PVName); delErr != nil {
					l.Warn().Err(delErr).Str("pv", sm.storage.PVName).Msg("Could not delete PV")
				}
			}

			l.Info().Str("version", installedVersion).Msg("Migration rollback completed")
			return automa.StepSuccessReport(stp.Id())
		})
}
