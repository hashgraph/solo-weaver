// SPDX-License-Identifier: Apache-2.0

//go:build integration

package steps

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/coreos/go-systemd/v22/dbus"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"

	osx "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/stretchr/testify/require"
)

// Helper function to Reset unit states before and after tests
func resetSystemdState(t *testing.T, unitName string) {
	t.Helper()

	err := cleanupSystemdState(t, unitName)
	require.NoError(t, err)

	// Register cleanup to run after test completes
	t.Cleanup(func() {
		_ = cleanupSystemdState(t, unitName)
	})

	// Make sure unit is not enabled or running
	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, running)

	createTempService(t, unitName)

	// Make sure unit is still not enabled or running
	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled)

	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, running)
}

// Helper function to Reset unit states
func cleanupSystemdState(t *testing.T, unitName string) error {
	t.Helper()

	ctx := context.Background()

	_ = osx.StopService(ctx, unitName)
	_ = osx.DisableService(ctx, unitName)

	// Remove unit file from systemd directory
	systemdDir := "/etc/systemd/system"
	systemdUnitFile := filepath.Join(systemdDir, unitName)
	_ = os.Remove(systemdUnitFile)

	// Reload daemon to apply changes
	return osx.DaemonReload(ctx)
}

func createTempService(t *testing.T, unitName string) {
	// Create a temporary test unit file
	tempDir := t.TempDir()
	unitFile := filepath.Join(tempDir, unitName)
	unitContent := `[Unit]
Description=Test Service for Integration Testing
After=network.target

[Service]
Type=oneshot
ExecStart=/bin/true
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
`
	err := os.WriteFile(unitFile, []byte(unitContent), models.DefaultFilePerm)
	require.NoError(t, err)

	// Copy to systemd directory
	systemdDir := "/etc/systemd/system"
	systemdUnitFile := filepath.Join(systemdDir, unitName)
	err = os.WriteFile(systemdUnitFile, []byte(unitContent), models.DefaultFilePerm)
	require.NoError(t, err)
}

func toBool(s string) bool {
	b, _ := strconv.ParseBool(s)
	return b
}

func Test_StepSystemdService_Fresh_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-fresh.service"
	resetSystemdState(t, unitName)

	//
	// When
	//
	step, err := SetupSystemdService(unitName).Build()

	//
	// Then
	//
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	require.False(t, toBool(report.Metadata[ServiceAlreadyEnabled]))
	require.False(t, toBool(report.Metadata[ServiceAlreadyRunning]))
	require.True(t, toBool(report.Metadata[ServiceEnabledByThisStep]))
	require.True(t, toBool(report.Metadata[ServiceStartedByThisStep]))

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)
}

// Test when service is already enabled and running
func Test_StepSystemdService_AlreadyEnabledRunning_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-already-enabled-running.service"
	resetSystemdState(t, unitName)

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)

	//
	// When
	//
	step, err = SetupSystemdService(unitName).Build()

	//
	// Then
	//
	require.NoError(t, err)
	report = step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	require.True(t, toBool(report.Metadata[ServiceAlreadyEnabled]))
	require.True(t, toBool(report.Metadata[ServiceAlreadyRunning]))
	require.False(t, toBool(report.Metadata[ServiceEnabledByThisStep]))
	require.False(t, toBool(report.Metadata[ServiceStartedByThisStep]))

	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)
}

// Test when service is already enabled but not running
func Test_StepSystemdService_AlreadyEnabledNotRunning_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-already-enabled-not-running.service"
	resetSystemdState(t, unitName)

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)

	err = osx.StopService(context.Background(), unitName)
	require.NoError(t, err)

	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, running)

	//
	// When
	//
	step, err = SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report = step.Execute(context.Background())

	//
	// Then
	//
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.True(t, toBool(report.Metadata[ServiceAlreadyEnabled]))
	require.False(t, toBool(report.Metadata[ServiceAlreadyRunning]))
	require.False(t, toBool(report.Metadata[ServiceEnabledByThisStep]))
	require.True(t, toBool(report.Metadata[ServiceStartedByThisStep]))

	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)
	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)
}

// Test when service is not enabled but running
func Test_StepSystemdService_NotEnabledRunning_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-not-enabled-running.service"
	resetSystemdState(t, unitName)

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)

	err = osx.DisableService(context.Background(), unitName)
	require.NoError(t, err)

	running, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, running)

	//
	// When
	//
	step, err = SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report = step.Execute(context.Background())

	//
	// Then
	//
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.False(t, toBool(report.Metadata[ServiceAlreadyEnabled]))
	require.True(t, toBool(report.Metadata[ServiceAlreadyRunning]))
	require.True(t, toBool(report.Metadata[ServiceEnabledByThisStep]))
	require.False(t, toBool(report.Metadata[ServiceStartedByThisStep]))

	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)
	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)
}

// Test full rollback
func Test_StepSystemdService_Rollback_Fresh_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-fresh.service"
	resetSystemdState(t, unitName)

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusSuccess, rollbackReport.Status)

	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled)

	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, running)
}

// Test rollback when service was already enabled and running
func Test_StepSystemdService_Rollback_AlreadyEnabledRunning_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-already-enabled-running.service"
	resetSystemdState(t, unitName)

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err := osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)

	// Call it a second time so that it detects service is already enabled and running
	step, err = SetupSystemdService(unitName).Build()
	require.NoError(t, err)
	report = step.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusSkipped, rollbackReport.Status)

	enabled, err = osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, enabled)

	running, err = osx.IsServiceRunning(context.Background(), unitName)
	require.NoError(t, err)
	require.True(t, running)
}

// unitStateAndJobs reads a unit's ActiveState and the jobs systemd holds for it.
// osx.IsServiceRunning cannot tell "activating" from "inactive".
func unitStateAndJobs(t *testing.T, unit string) (string, []string) {
	t.Helper()
	ctx := context.Background()
	conn, err := dbus.NewSystemConnectionContext(ctx)
	require.NoError(t, err)
	defer conn.Close()

	props, err := conn.GetUnitPropertiesContext(ctx, unit)
	require.NoError(t, err)
	jobs, err := conn.ListJobsContext(ctx)
	require.NoError(t, err)

	var forUnit []string
	for _, j := range jobs {
		if j.Unit == unit {
			forUnit = append(forUnit, j.JobType+"/"+j.Status)
		}
	}
	state, _ := props["ActiveState"].(string)
	return state, forUnit
}

// Test rollback after a restart whose start job never finishes: the rollback
// must stop the unit, cancelling the start job systemd still holds. A 5s caller
// deadline stands in for jobTimeout, and rollback runs on a live context, as it
// does under the CLI, whose context has no deadline.
func Test_StepSystemdService_Rollback_RestartTimeout_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-restart-timeout.service"
	resetSystemdState(t, unitName)
	// A notify unit that never reports ready stays "activating" until systemd's
	// default start timeout, so a leaked unit cleans itself up.
	unit := "[Unit]\nDescription=Start never completes\n\n" +
		"[Service]\nType=notify\nExecStart=/bin/sleep infinity\n\n" +
		"[Install]\nWantedBy=multi-user.target\n"
	require.NoError(t, os.WriteFile(filepath.Join("/etc/systemd/system", unitName), []byte(unit), models.DefaultFilePerm))

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := step.Execute(ctx)

	require.Equal(t, automa.StatusFailed, report.Status)
	require.NotContains(t, report.Metadata, ServiceStartedByThisStep, "the unit never started")
	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok, "the restart timed out: %v", report.Error)
	require.Equal(t, reasons.ServiceOperationFailed, reason)
	state, jobs := unitStateAndJobs(t, unitName)
	require.Equal(t, "activating", state)
	require.NotEmpty(t, jobs, "systemd still holds the start job")

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusSuccess, rollbackReport.Status)
	state, jobs = unitStateAndJobs(t, unitName)
	require.Contains(t, []string{"inactive", "failed"}, state)
	require.Empty(t, jobs, "the rollback's stop cancelled the start job")
	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled, "rollback went on past the stop to disable the unit")
}

func Test_StepSystemdService_Rollback_RestartRejected_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-restart-rejected.service"
	resetSystemdState(t, unitName)
	// systemd loads this unit with a bad setting: it can be enabled, but a start
	// is rejected, and a stop of the inactive unit fails with "not loaded".
	unit := "[Unit]\nDescription=Rejected by systemd\n\n" +
		"[Service]\nExecStart=relative/path\n\n" +
		"[Install]\nWantedBy=multi-user.target\n"
	require.NoError(t, os.WriteFile(filepath.Join("/etc/systemd/system", unitName), []byte(unit), models.DefaultFilePerm))

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status)
	require.NotContains(t, report.Metadata, ServiceStartedByThisStep, "the unit never started")
	require.Equal(t, "true", report.Metadata[ServiceEnabledByThisStep])

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusSuccess, rollbackReport.Status, "nothing was running to stop: %v", rollbackReport.Error)
	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled, "rollback disabled the unit")
}

func Test_StepSystemdService_Rollback_RestartRefused_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-restart-refused.service"
	resetSystemdState(t, unitName)
	// systemd refuses both a manual start and a manual stop of this unit.
	unit := "[Unit]\nDescription=Started only as a dependency\nRefuseManualStart=yes\nRefuseManualStop=yes\n\n" +
		"[Service]\nType=oneshot\nExecStart=/bin/true\nRemainAfterExit=yes\n\n" +
		"[Install]\nWantedBy=multi-user.target\n"
	require.NoError(t, os.WriteFile(filepath.Join("/etc/systemd/system", unitName), []byte(unit), models.DefaultFilePerm))

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status)
	require.ErrorContains(t, report.Error, "dependency")
	require.Equal(t, "true", report.Metadata[ServiceEnabledByThisStep])

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusSuccess, rollbackReport.Status, "systemd queued no start job: %v", rollbackReport.Error)
	state, jobs := unitStateAndJobs(t, unitName)
	require.Equal(t, "inactive", state)
	require.Empty(t, jobs)
	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled, "rollback disabled the unit")
}

func Test_StepSystemdService_Rollback_StopRefused_Integration(t *testing.T) {
	//
	// Given
	//
	unitName := "test-systemd-rollback-stop-refused.service"
	resetSystemdState(t, unitName)
	unit := "[Unit]\nDescription=Runs until stopped\n\n" +
		"[Service]\nExecStart=/bin/sleep infinity\n\n" +
		"[Install]\nWantedBy=multi-user.target\n"
	require.NoError(t, os.WriteFile(filepath.Join("/etc/systemd/system", unitName), []byte(unit), models.DefaultFilePerm))
	dropIn := filepath.Join("/etc/systemd/system", unitName+".d")
	t.Cleanup(func() {
		_ = os.RemoveAll(dropIn)
		_ = osx.DaemonReload(context.Background())
		_ = osx.StopService(context.Background(), unitName)
	})

	step, err := SetupSystemdService(unitName).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	require.Equal(t, "true", report.Metadata[ServiceStartedByThisStep])

	// A drop-in that refuses manual stops; rollback's own daemon-reload loads it,
	// so rollback's stop fails.
	require.NoError(t, os.MkdirAll(dropIn, models.DefaultDirOrExecPerm))
	require.NoError(t, os.WriteFile(filepath.Join(dropIn, "refuse-stop.conf"),
		[]byte("[Unit]\nRefuseManualStop=yes\n"), models.DefaultFilePerm))

	//
	// When
	//
	rollbackReport := step.Rollback(context.Background())

	//
	// Then
	//
	require.NotNil(t, rollbackReport)
	require.Equal(t, automa.StatusFailed, rollbackReport.Status)
	require.ErrorContains(t, rollbackReport.Error, "failed to stop service "+unitName)
	enabled, err := osx.IsServiceEnabled(context.Background(), unitName)
	require.NoError(t, err)
	require.False(t, enabled, "rollback went on past the failed stop to disable the unit")
}
