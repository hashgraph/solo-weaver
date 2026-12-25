// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

func TestRollbackError_KeepsTheStopErrorsReasonAndHints(t *testing.T) {
	stopErr := errx.Decorate(errorx.ExternalError.New("timed out waiting for systemd to stop sw-test.service"),
		reasons.ServiceOperationFailed,
		"Check for a job still queued: sudo systemctl list-jobs")
	disableErr := errorx.ExternalError.New("failed to disable service sw-test.service")

	err := rollbackError("sw-test.service", stopErr, disableErr)

	reason, ok := errx.ReasonOf(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(err)
	require.Equal(t, []string{"Check for a job still queued: sudo systemctl list-jobs"}, hints)
	msg := doctor.OperatorMessage(err)
	require.Contains(t, msg, "timed out waiting for systemd to stop sw-test.service")
	require.Contains(t, msg, "failed to disable service sw-test.service")
	require.NotContains(t, msg, "{reason:")
}

func TestRollbackError_WithoutAStopErrorIsTheDisableError(t *testing.T) {
	disableErr := errorx.ExternalError.New("failed to disable service sw-test.service")

	require.Same(t, disableErr, rollbackError("sw-test.service", nil, disableErr))
}

// runTeardown runs TeardownSystemdService for sw-test.service on ctx and returns
// its report and the completion message it sent.
func runTeardown(t *testing.T, ctx context.Context) (*automa.Report, string) {
	t.Helper()
	origHandler := notify.As().StepCompletion
	t.Cleanup(func() { notify.SetDefault(&notify.Handler{StepCompletion: origHandler}) })
	var completion string
	notify.SetDefault(&notify.Handler{
		StepCompletion: func(_ context.Context, _ automa.Step, _ *automa.Report, msg string, _ ...interface{}) {
			completion = msg
		},
	})

	step, err := TeardownSystemdService("sw-test.service").Build()
	require.NoError(t, err)
	return step.Execute(ctx), completion
}

func TestTeardownSystemdService_WarnsWhenTheStopTimesOut(t *testing.T) {
	logs := captureLogs(t)
	activeSystemd(t, "StopUnit")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	report, completion := runTeardown(t, ctx)

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, "sw-test.service was not stopped")
	require.Contains(t, warning, "timed out waiting for systemd")
	require.Contains(t, warning, "sudo systemctl list-jobs")
	require.NotContains(t, warning, "{reason:")
	require.True(t, strings.HasPrefix(completion, "Stop of sw-test.service did not complete; "), completion)
	require.Contains(t, logs.String(), "Failed to stop sw-test.service")
}

func TestTeardownSystemdService_WarnsWhenTheStopFails(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "StopUnit")

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, "sw-test.service was not stopped")
	require.Contains(t, warning, "refused by the test")
	require.Contains(t, warning, "Run: sudo systemctl stop sw-test.service")
	require.Equal(t, "Could not stop sw-test.service; disabled", completion)
}

func TestTeardownSystemdService_MissingUnitKeepsItsMessage(t *testing.T) {
	logs := captureLogs(t)
	// systemd refuses both for a unit it does not have, the disable with
	// "Unit file X does not exist."
	rejectingSystemd(t, "org.freedesktop.systemd1.NoSuchUnit", "StopUnit", "DisableUnitFiles")

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	require.Empty(t, report.Metadata[models.ReportMetaWarning], "a unit that does not exist is not a warning")
	require.Equal(t, "sw-test.service stopped and disabled successfully", completion)
	require.Len(t, warnLines(logs), 2, "both refusals are still logged at Warn: %s", logs.String())
}

func TestTeardownSystemdService_CancelledStopDidNotComplete(t *testing.T) {
	activeSystemd(t, "StopUnit")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	report, completion := runTeardown(t, ctx)

	require.Equal(t, automa.StatusSuccess, report.Status)
	require.True(t, strings.HasPrefix(completion, "Stop of sw-test.service did not complete; "), completion)
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, "sw-test.service was not stopped")
	require.Contains(t, warning, "sudo systemctl list-jobs", "the stop job may still be queued")
}

func TestTeardownSystemdService_SaysWhenTheDisableFails(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "DisableUnitFiles")

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, "sw-test.service was not disabled, so it may start again at boot")
	require.Contains(t, warning, "Run: sudo systemctl disable sw-test.service")
	require.NotContains(t, warning, "{reason:")
	require.NotContains(t, warning, "was not stopped")
	require.Equal(t, "sw-test.service stopped; not disabled", completion)
}

func TestTeardownSystemdService_LogsTheStopHints(t *testing.T) {
	logs := captureLogs(t)
	activeSystemd(t, "StopUnit")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, _ = runTeardown(t, ctx)

	require.Contains(t, logs.String(), "journalctl -u sw-test.service", "every hint reaches the log")
}

func TestTeardownSystemdService_WarnsWhenSystemdRefusesTheStopOfALoadedUnit(t *testing.T) {
	// RefuseManualStop=yes: systemd refuses, and the unit keeps running.
	rejectingSystemd(t, "org.freedesktop.systemd1.OnlyByDependency", "StopUnit")

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	require.Contains(t, report.Metadata[models.ReportMetaWarning], "sw-test.service was not stopped")
	require.Equal(t, "Could not stop sw-test.service; disabled", completion)
}

// Running the refused stop again would be refused the same way, so the warning
// points at why systemd refused it.
func TestTeardownSystemdService_ARefusedStopPointsAtTheUnitStatus(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.systemd1.OnlyByDependency", "StopUnit")

	report, _ := runTeardown(t, context.Background())

	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, "Check why systemd refused the stop: sudo systemctl status sw-test.service")
	require.NotContains(t, warning, "Run: sudo systemctl stop")
}

// A stop refused with NoSuchUnit stopped nothing, so the message does not say
// "stopped".
func TestTeardownSystemdService_AMissingUnitThatFailsToDisableIsNotLoaded(t *testing.T) {
	serveFakeSystemd(t, &activeBus{reject: map[string]string{
		"StopUnit":         "org.freedesktop.systemd1.NoSuchUnit",
		"DisableUnitFiles": "org.freedesktop.DBus.Error.AccessDenied",
	}})

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	warning := report.Metadata[models.ReportMetaWarning]
	require.NotContains(t, warning, "was not stopped", "a unit that does not exist has nothing to stop")
	require.Contains(t, warning, "sw-test.service was not disabled")
	require.Equal(t, "sw-test.service not loaded; not disabled", completion)
}

func TestTeardownSystemdService_AFailedStopAndDisableAreTwoWarnings(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.systemd1.OnlyByDependency", "StopUnit", "DisableUnitFiles")

	report, completion := runTeardown(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	lines := strings.Split(report.Metadata[models.ReportMetaWarning], "\n")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], "sw-test.service was not stopped")
	require.Contains(t, lines[1], "sw-test.service was not disabled")
	require.Equal(t, "Could not stop sw-test.service; not disabled", completion)
}

func TestTeardownSystemdService_ARefusedDisableIsNotDisabled(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.systemd1.UnitLinked", "DisableUnitFiles")

	_, completion := runTeardown(t, context.Background())

	require.Equal(t, "sw-test.service stopped; not disabled", completion)
}

// In production pkg/os gives up after its own bound while the step's ctx is
// still alive, so only the error's reason says the stop job may still be queued.
func TestStopFailedMessage_ATimedOutStopOnALiveContextDidNotComplete(t *testing.T) {
	timedOut := errx.Decorate(errorx.TimeoutElapsed.New("timed out waiting for systemd to stop sw-test.service"),
		reasons.ServiceOperationFailed)

	require.Equal(t, "Stop of sw-test.service did not complete",
		stopFailedMessage(context.Background(), "sw-test.service", timedOut))
	require.Equal(t, "Could not stop sw-test.service",
		stopFailedMessage(context.Background(), "sw-test.service", errorx.ExternalError.New("access denied")))
}
