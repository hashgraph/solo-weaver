// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package steps

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/daemonkit"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveDaemonStatus starts an HTTP server on a unix socket answering GET /status
// with the given response, and returns the socket path.
func serveDaemonStatus(t *testing.T, status daemon.StatusResponse) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "d.sock")
	serveDaemonStatusAt(t, sockPath, status)
	return sockPath
}

// serveDaemonStatusAt is serveDaemonStatus on a socket at sockPath.
func serveDaemonStatusAt(t *testing.T, sockPath string, status daemon.StatusResponse) {
	t.Helper()
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(status))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// daemonQueryReturns makes the step's systemd query after a failed first fetch
// call query instead, and shortens the retry interval.
func daemonQueryReturns(t *testing.T, query func(context.Context, string) (bool, error)) {
	t.Helper()
	origQuery, origInterval := daemonRunningAfterRestart, daemonStatusRetryInterval
	t.Cleanup(func() { daemonRunningAfterRestart, daemonStatusRetryInterval = origQuery, origInterval })
	daemonRunningAfterRestart = query
	daemonStatusRetryInterval = 10 * time.Millisecond
}

func runCheckStep(t *testing.T, sockPath string, expect ...string) *automa.Report {
	t.Helper()
	step, err := CheckDaemonComponentPrerequisitesStep(sockPath, expect...).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func TestCheckDaemonComponentPrerequisitesStep_SocketUnreachableSkips(t *testing.T) {
	// No server behind the path — the fresh-install case, where the daemon is
	// provisioned only after the workflow.
	daemonQueryReturns(t, func(context.Context, string) (bool, error) { return false, nil })
	report := runCheckStep(t, filepath.Join(t.TempDir(), "absent.sock"), daemon.ComponentNameBlockNode)
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status)
	assert.Equal(t, "daemon status endpoint unavailable; nothing to check", report.Detail)
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
}

func TestCheckDaemonComponentPrerequisitesStep_FailedQueryStillWaitsForTheSocket(t *testing.T) {
	logs := captureLogs(t)
	sockPath := filepath.Join(t.TempDir(), "d.sock")
	// The daemon's socket comes up while systemd cannot say whether it runs.
	daemonQueryReturns(t, func(context.Context, string) (bool, error) {
		serveDaemonStatusAt(t, sockPath, daemon.StatusResponse{
			Components: map[string]daemon.ComponentStatus{daemon.ComponentNameBlockNode: {}},
		})
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameBlockNode)

	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status, "the components were checked")
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
	assert.Contains(t, strings.Join(warnLines(logs), "\n"), "failed to connect to systemd")
}

func TestCheckDaemonComponentPrerequisitesStep_WarnsWhenNeitherSystemdNorTheSocketAnswers(t *testing.T) {
	daemonQueryReturns(t, func(context.Context, string) (bool, error) {
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})

	report := runCheckStep(t, filepath.Join(t.TempDir(), "absent.sock"), daemon.ComponentNameBlockNode)

	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status)
	assert.NotContains(t, report.Detail, "nothing to check", "the daemon's state is unknown")
	warning := report.Metadata[models.ReportMetaWarning]
	assert.Contains(t, warning, daemon.ComponentNameBlockNode)
	assert.Contains(t, warning, "failed to connect to systemd")
	assert.Contains(t, warning, "Check: sudo systemctl is-active solo-provisioner-daemon")
	assert.Contains(t, warning, "sudo solo-provisioner daemon service check")
}

func TestCheckDaemonComponentPrerequisitesStep_ExpectedComponentPresent(t *testing.T) {
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{
			daemon.ComponentNameBlockNode: {Monitors: map[string]daemonkit.MonitorState{
				"bn-traffic-shaper-monitor": {State: "running"},
			}},
		},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameBlockNode)
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
}

func TestCheckDaemonComponentPrerequisitesStep_ExpectedComponentMissingFails(t *testing.T) {
	// Daemon reachable but it built no components — e.g. its kubeconfig no
	// longer reaches the cluster.
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), daemon.ComponentNameBlockNode)
}

func TestCheckDaemonComponentPrerequisitesStep_NoExpectationsTolerateEmpty(t *testing.T) {
	// Without expectations an empty component set is fine — the existing
	// contract of NewDaemonServiceInstallWorkflow and `daemon service check`.
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{},
	})

	report := runCheckStep(t, sockPath)
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
}

func TestCheckDaemonComponentPrerequisitesStep_DegradedMonitorFails(t *testing.T) {
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{
			daemon.ComponentNameBlockNode: {Monitors: map[string]daemonkit.MonitorState{
				"bn-traffic-shaper-monitor": {
					State: "degraded",
					Error: &daemonkit.StatusError{Reason: "RBACMissing", Message: "watch failed"},
				},
			}},
		},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
}
