// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"strings"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

const PrecheckConsensusPVCsStepId = "precheck-consensus-pvcs"

// PrecheckConsensusPVCs runs pvcplan.Plan.Check, which stops an install that would silently
// reuse or not mount an existing PVC. It changes nothing.
func PrecheckConsensusPVCs(inputs models.ConsensusNodeInputs, force, nonInteractive bool, provider pvcplan.Provider) automa.Builder {
	return automa.NewStepBuilder().WithId(PrecheckConsensusPVCsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			plan, err := pvcplan.Load(ctx, inputs, provider)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			warnings, err := plan.Check(ctx, force, nonInteractive)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			// The TUI sends logs only to the file, so the warnings also go to the end summary.
			return automa.StepSuccessReport(stp.Id(), summaryMeta(warnings))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking existing consensus node PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Existing PVCs do not match the install request")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Existing PVC check passed")
		})
}

// summaryMeta records lines as report warnings, which the end summary shows.
func summaryMeta(lines []string) automa.ReportOption {
	if len(lines) == 0 {
		return func(*automa.Report) {}
	}
	return automa.WithMetadata(automa.StringMap{models.ReportMetaWarning: strings.Join(lines, "\n")})
}
