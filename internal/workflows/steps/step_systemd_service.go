// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"strconv"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
)

// SetupSystemdService enables and starts a systemd service by name
// It also reloads the systemd daemon to apply any changes
// Example: SetupSystemdService("kubelet")
func SetupSystemdService(serviceName string) *automa.StepBuilder {
	stepId := fmt.Sprintf("setup-systemd-service-%s", serviceName)

	return automa.NewStepBuilder().WithId(stepId).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Enabling and starting %s", serviceName))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, fmt.Sprintf("Failed to enable and start %s", serviceName))
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, fmt.Sprintf("%s enabled and started successfully", serviceName))
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			err := os.DaemonReload(ctx)
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			// Prepare metadata for reporting
			meta := map[string]string{}

			serviceEnabled, err := os.IsServiceEnabled(ctx, serviceName)
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			stp.State().Local().Set(ServiceAlreadyEnabled, serviceEnabled)
			meta[ServiceAlreadyEnabled] = strconv.FormatBool(serviceEnabled)

			if !serviceEnabled {
				err = os.EnableService(ctx, serviceName)
				if err != nil {
					return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
				}
				stp.State().Local().Set(ServiceEnabledByThisStep, true)
				meta[ServiceEnabledByThisStep] = "true"
			}

			serviceRunning, err := os.IsServiceRunning(ctx, serviceName)
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			stp.State().Local().Set(ServiceAlreadyRunning, serviceRunning)
			meta[ServiceAlreadyRunning] = strconv.FormatBool(serviceRunning)

			if !serviceRunning {
				// Set before the restart: a restart that times out leaves its start job
				// queued, and rollback must still stop the unit to cancel it.
				stp.State().Local().Set(ServiceStartedByThisStep, true)
				err = os.RestartService(ctx, serviceName)
				if err != nil {
					if os.IsRequestRejected(err) {
						// systemd refused the restart, so no start job is queued.
						stp.State().Local().Set(ServiceStartedByThisStep, false)
					}
					return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
				}
				meta[ServiceStartedByThisStep] = "true"
			}

			return automa.SuccessReport(stp, automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			var serviceAlreadyEnabled bool
			if v, ok := stp.State().Local().Bool(ServiceAlreadyEnabled); ok {
				serviceAlreadyEnabled = v
			}

			var serviceAlreadyRunning bool
			if v, ok := stp.State().Local().Bool(ServiceAlreadyRunning); ok {
				serviceAlreadyRunning = v
			}

			if serviceAlreadyEnabled && serviceAlreadyRunning {
				return automa.SkippedReport(stp, automa.WithDetail("service was not modified by this step, skipping rollback"))
			}

			err := os.DaemonReload(ctx)
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			var serviceStartedByThisStep bool
			if v, ok := stp.State().Local().Bool(ServiceStartedByThisStep); ok {
				serviceStartedByThisStep = v
			}

			// A failed stop, such as a timeout, still disables the unit so it does
			// not start at boot.
			var stopErr error
			if serviceStartedByThisStep {
				stopErr = os.StopService(ctx, serviceName)
			}

			var serviceEnabledByThisStep bool
			if v, ok := stp.State().Local().Bool(ServiceEnabledByThisStep); ok {
				serviceEnabledByThisStep = v
			}

			if serviceEnabledByThisStep {
				err = os.DisableService(ctx, serviceName)
				if err != nil {
					return automa.FailureReport(stp, automa.WithError(rollbackError(serviceName, stopErr, err)))
				}
			}

			if stopErr != nil {
				return automa.FailureReport(stp, automa.WithError(stopErr))
			}

			return automa.SuccessReport(stp)
		})
}

// TeardownSystemdService stops and disables a systemd service
// Used during cluster uninstall/teardown
func TeardownSystemdService(serviceName string) *automa.StepBuilder {
	stepId := fmt.Sprintf("teardown-systemd-service-%s", serviceName)

	return automa.NewStepBuilder().WithId(stepId).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Stopping and disabling %s", serviceName))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, fmt.Sprintf("Failed to stop and disable %s", serviceName))
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			if msg := rpt.Metadata[metaTeardownCompletion]; msg != "" {
				notify.As().StepCompletion(ctx, stp, rpt, msg)
				return
			}
			notify.As().StepCompletion(ctx, stp, rpt, fmt.Sprintf("%s stopped and disabled successfully", serviceName))
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			// Teardown goes on either way: a unit that does not exist has nothing to stop.
			stopErr := os.StopService(ctx, serviceName)
			logStopFailure(serviceName, stopErr)

			disableErr := os.DisableService(ctx, serviceName)
			if disableErr != nil {
				logx.As().Warn().Err(disableErr).Msgf("Failed to disable %s, continuing with teardown", serviceName)
			}
			disabled := "disabled"
			if disableErr != nil && !os.IsNoSuchUnit(disableErr) {
				disabled = "not disabled"
			}

			meta := map[string]string{}
			if warning := stopWarning(ctx, serviceName, stopErr); warning != "" {
				meta[models.ReportMetaWarning] = warning
				meta[metaTeardownCompletion] = stopFailedMessage(ctx, serviceName, stopErr) + "; " + disabled
			} else if disabled != "disabled" {
				stopped := serviceName + " stopped"
				if os.IsNoSuchUnit(stopErr) {
					stopped = serviceName + " not loaded"
				}
				meta[metaTeardownCompletion] = stopped + "; " + disabled
			}
			report := automa.SuccessReport(stp, automa.WithMetadata(meta))
			if warning := disableWarning(serviceName, disableErr); warning != "" {
				AddReportWarnings(report, []string{warning})
			}
			return report
		})
}

// metaTeardownCompletion is the report metadata key for TeardownSystemdService's
// completion message when the stop or the disable did not succeed.
const metaTeardownCompletion = "teardown-completion"

// logStopFailure logs a failed stop of unit at Warn, with the error's hints.
func logStopFailure(unit string, err error) {
	if err == nil {
		return
	}
	hints, _ := errx.Hints(err)
	logx.As().Warn().Err(err).Str("unit", unit).Bool("no_such_unit", os.IsNoSuchUnit(err)).Strs("hints", hints).
		Msgf("Failed to stop %s, continuing with teardown", unit)
}

// stopWarning is the summary warning for a failed stop of unit, or "" when the
// stop succeeded or unit does not exist.
func stopWarning(ctx context.Context, unit string, err error) string {
	if err == nil || os.IsNoSuchUnit(err) {
		return ""
	}
	next := "Run: sudo systemctl stop " + unit
	switch {
	case ctx.Err() != nil:
		next = "Check for a job still queued: sudo systemctl list-jobs"
	case os.IsRequestRejected(err):
		next = "Check why systemd refused the stop: sudo systemctl status " + unit
	}
	return warningLine(unit+" was not stopped; teardown went on", err, next)
}

// disableWarning is the summary warning for a failed disable of unit, or ""
// when the disable succeeded or unit does not exist. Teardown leaves the unit
// file in place, so an enabled unit starts again at boot.
func disableWarning(unit string, err error) string {
	if err == nil || os.IsNoSuchUnit(err) {
		return ""
	}
	return warningLine(unit+" was not disabled, so it may start again at boot; teardown went on", err,
		"Run: sudo systemctl disable "+unit)
}

// stopFailedMessage says how a stop of unit failed. A stop that gave up waiting,
// on a timeout or a cancelled ctx, leaves its job queued, so it did not complete.
func stopFailedMessage(ctx context.Context, unit string, err error) string {
	if reason, _ := errx.ReasonOf(err); reason == reasons.ServiceOperationFailed || ctx.Err() != nil {
		return "Stop of " + unit + " did not complete"
	}
	return "Could not stop " + unit
}

// rollbackError reports a failed disable. After a failed stop it keeps the stop
// error first, with its reason and hints, and carries the disable error with it.
func rollbackError(serviceName string, stopErr, disableErr error) error {
	if stopErr == nil {
		return disableErr
	}
	return errorx.Decorate(stopErr, "failed to roll back %s", serviceName).WithUnderlyingErrors(disableErr)
}
