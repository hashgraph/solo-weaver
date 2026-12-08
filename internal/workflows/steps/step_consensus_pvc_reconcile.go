// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

const ReconcileConsensusPVCsStepId = "reconcile-consensus-pvcs"

// ReconcileConsensusPVCs runs the --expand-pvcs / --recreate-pvcs actions before the
// capsule is created. It plans and validates again, so it acts only on checked PVCs.
// A ConsensusCapsule dry-run runs before the first change, so a rejected capsule changes no PVC.
// Each deleted PVC goes into deleted, which can be nil.
func ReconcileConsensusPVCs(inputs models.ConsensusNodeInputs, force bool, provider pvcplan.Provider, capsuleProvider CapsuleKubeProvider, deleted *pvcplan.Deleted) automa.Builder {
	return reconcileConsensusPVCs(inputs, force, provider, ConsensusCapsuleDryRun(inputs, capsuleProvider), deleted)
}

// reconcileConsensusPVCs runs beforeChange before the first change; its decorated error
// stops the step with no PVC changed.
func reconcileConsensusPVCs(inputs models.ConsensusNodeInputs, force bool, provider pvcplan.Provider, beforeChange func(context.Context) error, deleted *pvcplan.Deleted) automa.Builder {
	return automa.NewStepBuilder().WithId(ReconcileConsensusPVCsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			plan, err := pvcplan.Load(ctx, inputs, provider)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := plan.Validate(ctx, force); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			// A resize or delete cannot be undone, so the check runs in this step, not an earlier one.
			if plan.HasActions() {
				if err := beforeChange(ctx); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
			}
			// The TUI sends logs only to the file, so each change also goes to the end summary.
			done, err := plan.Apply(ctx, deleted)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err), summaryMeta(done))
			}
			return automa.StepSuccessReport(stp.Id(), summaryMeta(done))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Expanding or deleting existing consensus node PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to change existing PVCs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Existing PVCs updated")
		})
}
