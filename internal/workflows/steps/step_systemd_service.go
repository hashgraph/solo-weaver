// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"strconv"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/os"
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
			notify.As().StepCompletion(ctx, stp, rpt, fmt.Sprintf("%s stopped and disabled successfully", serviceName))
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			err := os.StopService(ctx, serviceName)
			if err != nil {
				logx.As().Warn().Err(err).Msgf("Failed to stop %s, continuing with teardown", serviceName)
				// Don't fail if service stop fails - service might not exist
			}

			err = os.DisableService(ctx, serviceName)
			if err != nil {
				logx.As().Warn().Err(err).Msgf("Failed to disable %s, continuing with teardown", serviceName)
			}

			return automa.SuccessReport(stp)
		})
}

// rollbackError reports a failed disable. After a failed stop it keeps the stop
// error first, with its reason and hints, and carries the disable error with it.
func rollbackError(serviceName string, stopErr, disableErr error) error {
	if stopErr == nil {
		return disableErr
	}
	return errorx.Decorate(stopErr, "failed to roll back %s", serviceName).WithUnderlyingErrors(disableErr)
}
