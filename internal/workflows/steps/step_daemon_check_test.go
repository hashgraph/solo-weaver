// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package steps

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/daemonkit"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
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

// daemonQueryReturns makes the daemon state query (daemonServiceRunning) call
// query instead, and shortens the status retry interval.
func daemonQueryReturns(t *testing.T, query func(context.Context, string) (bool, error)) {
	t.Helper()
	origQuery, origInterval := daemonServiceRunning, daemonStatusRetryInterval
	t.Cleanup(func() { daemonServiceRunning, daemonStatusRetryInterval = origQuery, origInterval })
	daemonServiceRunning = query
	daemonStatusRetryInterval = 10 * time.Millisecond
}

func runCheckStep(t *testing.T, sockPath string, expect ...string) *automa.Report {
	t.Helper()
	step, err := RequireDaemonComponentsStep(sockPath, expect...).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func TestRequireDaemonComponentsStep_SocketUnreachableFails(t *testing.T) {
	// Right after install, /health has answered, so a daemon that then does
	// not return /status cannot be confirmed: fail, don't skip.
	daemonQueryReturns(t, func(context.Context, string) (bool, error) { return false, nil })

	report := runCheckStep(t, filepath.Join(t.TempDir(), "absent.sock"), daemon.ComponentNameBlockNode)

	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), "did not return a readable /status")
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(report.Error)
	assert.NotContains(t, strings.Join(hints, "\n"), "systemd did not say", "systemd answered")
}

func TestRequireDaemonComponentsStep_FailedQueryStillWaitsForTheSocket(t *testing.T) {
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
	assert.Equal(t, automa.StatusSuccess, report.Status, "a failed query is not read as not running")
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
	assert.Contains(t, strings.Join(warnLines(logs), "\n"), "failed to connect to systemd")
}

func TestRequireDaemonComponentsStep_FailsWithTheSystemdErrorWhenNeitherSystemdNorTheSocketAnswers(t *testing.T) {
	daemonQueryReturns(t, func(context.Context, string) (bool, error) {
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})

	report := runCheckStep(t, filepath.Join(t.TempDir(), "absent.sock"), daemon.ComponentNameBlockNode)

	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), "did not return a readable /status")
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(report.Error)
	require.GreaterOrEqual(t, len(hints), 2)
	assert.Contains(t, hints[0], "failed to connect to systemd")
	assert.NotContains(t, hints[0], "{reason:")
	assert.Equal(t, "Check: sudo systemctl is-active solo-provisioner-daemon", hints[1])
}

func TestRequireDaemonComponentsStep_ExpectedComponentPresent(t *testing.T) {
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

func TestRequireDaemonComponentsStep_ExpectedComponentMissingFails(t *testing.T) {
	// Daemon reachable but it built no components — e.g. its kubeconfig file
	// is missing.
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), daemon.ComponentNameBlockNode)

	assert.NotContains(t, report.Error.Error(), "could not build",
		"the daemon may never have tried to build it: an older binary or daemon.yaml")

	paths := models.Paths()
	bn := paths.DaemonBNKubeconfigPath
	hints, _ := errx.Hints(report.Error)
	assert.Equal(t, []string{
		"See why the daemon skipped it in its current run: sudo journalctl _SYSTEMD_INVOCATION_ID=$(systemctl show -p " +
			"InvocationID --value solo-provisioner-daemon) --no-pager | grep 'skipping daemon component'",
		"The daemon skips a component whose kubeconfig file is missing, unreadable by the weaver user, or malformed. " +
			"Check kubeconfig: under block_node in " + paths.DaemonConfigPath + " (and in the file you passed to " +
			"--from-config, if any); install writes that file to " + bn + ", so point kubeconfig: there if it names another path",
		"sudo ls -l " + bn + " must show root:weaver and -rw-r-----; fix it with sudo chown root:weaver " + bn +
			" && sudo chmod 0640 " + bn,
		"If the journal has no such line, the daemon did not try to build it: it is older than this CLI or still runs an " +
			"older daemon.yaml. Compare " + filepath.Join(paths.BinDir, "solo-provisioner-daemon") +
			" --version with solo-provisioner version",
		"Then re-provision it: sudo solo-provisioner daemon service stop && sudo solo-provisioner daemon service install",
		"Then confirm: sudo solo-provisioner daemon service check",
	}, hints)
}

func TestRequireDaemonComponentsStep_HintsNameEveryMissingComponent(t *testing.T) {
	// consensus-node is skipped too when its kubeconfig parses but its
	// client cannot be built (certificate data that does not decode, say).
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameConsensusNode, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)
	assert.Contains(t, report.Error.Error(), "consensus-node, block-node")

	paths := models.Paths()
	cn, bn := paths.DaemonCNKubeconfigPath, paths.DaemonBNKubeconfigPath
	hints, _ := errx.Hints(report.Error)
	require.Len(t, hints, 6)
	assert.Contains(t, hints[0], "See why the daemon skipped them in its current run")
	assert.Contains(t, hints[1], "Check kubeconfig: under consensus_node and block_node in "+paths.DaemonConfigPath)
	assert.Contains(t, hints[1], "install writes those files to "+cn+" and "+bn)
	assert.Equal(t, "sudo ls -l "+cn+" "+bn+" must show root:weaver and -rw-r-----; fix it with sudo chown root:weaver "+
		cn+" "+bn+" && sudo chmod 0640 "+cn+" "+bn, hints[2])
	assert.Contains(t, hints[3], "the daemon did not try to build them")
	assert.Equal(t, "Then re-provision them: sudo solo-provisioner daemon service stop && "+
		"sudo solo-provisioner daemon service install", hints[4])
}

func TestRequireDaemonComponentsStep_NoExpectationsTolerateEmpty(t *testing.T) {
	// Without expectations an empty component set is fine — the existing
	// contract of NewDaemonServiceInstallWorkflow and `daemon service check`.
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{},
	})

	report := runCheckStep(t, sockPath)
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
}

func TestRequireDaemonComponentsStep_DegradedMonitorFails(t *testing.T) {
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
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, _ := errx.Hints(report.Error)
	assert.Equal(t, []string{
		"block-node/bn-traffic-shaper-monitor is degraded (RBACMissing): watch failed",
	}, hints)
}

func TestRequireDaemonComponentsStep_MissingComponentNamedAlongsideProbeError(t *testing.T) {
	// A shared host: consensus-node has an unmet prerequisite and the daemon
	// skipped block-node. Both must be in the one error the operator sees.
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{
			daemon.ComponentNameConsensusNode: {},
		},
		ProbeErrors: map[string]daemonkit.StatusError{
			daemon.ComponentNameConsensusNode: {
				Reason:     "UpgradeDirNotWritable",
				Message:    "upgrade dir is not writable",
				Resolution: "sudo chown hedera:hedera /opt/hgcapp/upgrade",
				Since:      "2026-12-07T10:00:00Z",
			},
		},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameConsensusNode, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)
	assert.Contains(t, report.Error.Error(), "running without expected component(s): block-node")
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.PreconditionNotMet, reason)

	// The other problem comes before the re-provision hint: re-provisioning
	// first would fail again on it.
	hints, _ := errx.Hints(report.Error)
	require.Len(t, hints, 7)
	assert.Equal(t, "Before re-provisioning, fix: consensus-node is not ready (UpgradeDirNotWritable): upgrade dir is "+
		"not writable (since 2026-12-07T10:00:00Z). Resolution: sudo chown hedera:hedera /opt/hgcapp/upgrade", hints[4])
	assert.Contains(t, hints[5], "Then re-provision it:")
	assert.Equal(t, "Then confirm: sudo solo-provisioner daemon service check", hints[6])
}

// The other components' problems sit right before the re-provision hint,
// wherever that hint is in the list: re-provisioning first would fail on them.
func TestRequireDaemonComponentsStep_OtherProblemsComeRightBeforeReprovision(t *testing.T) {
	sockPath := serveDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{
			daemon.ComponentNameConsensusNode: {},
		},
		ProbeErrors: map[string]daemonkit.StatusError{
			daemon.ComponentNameConsensusNode: {Reason: "UpgradeDirNotWritable", Message: "upgrade dir is not writable"},
		},
	})

	report := runCheckStep(t, sockPath, daemon.ComponentNameConsensusNode, daemon.ComponentNameBlockNode)
	require.Error(t, report.Error)

	hints, _ := errx.Hints(report.Error)
	reprovision := slices.IndexFunc(hints, func(h string) bool { return strings.HasPrefix(h, "Then re-provision ") })
	require.Positive(t, reprovision, "hints %q", hints)
	assert.True(t, strings.HasPrefix(hints[reprovision-1], "Before re-provisioning, fix: "), "hints %q", hints)
	for _, h := range hints[reprovision:] {
		assert.False(t, strings.HasPrefix(h, "Before re-provisioning, fix: "), "hints %q", hints)
	}
}

func TestMissingDaemonComponentsError(t *testing.T) {
	withBN := &daemon.StatusResponse{Components: map[string]daemon.ComponentStatus{
		daemon.ComponentNameNetwork:   {},
		daemon.ComponentNameBlockNode: {},
	}}
	networkOnly := &daemon.StatusResponse{Components: map[string]daemon.ComponentStatus{
		daemon.ComponentNameNetwork: {},
	}}

	assert.NoError(t, MissingDaemonComponentsError(withBN, []string{daemon.ComponentNameBlockNode}, nil))
	assert.NoError(t, MissingDaemonComponentsError(networkOnly, nil, nil))

	err := MissingDaemonComponentsError(networkOnly, []string{daemon.ComponentNameConsensusNode, daemon.ComponentNameBlockNode}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon is running without expected component(s): consensus-node, block-node")
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
}

func TestIsDaemonStatusUnreadable(t *testing.T) {
	unreadable := DaemonStatusUnreadableError(nil)
	assert.True(t, IsDaemonStatusUnreadable(unreadable))
	assert.True(t, IsDaemonStatusUnreadable(errorx.ExternalError.Wrap(unreadable, "workflow failed")), "wrapped")
	assert.True(t, IsDaemonStatusUnreadable(DaemonStatusUnreadableError(errorx.ExternalError.New("no bus"))))
	assert.False(t, IsDaemonStatusUnreadable(errx.Decorate(errorx.TimeoutElapsed.New("timed out waiting for systemd"),
		reasons.ServiceOperationFailed)), "a systemd timeout")
	assert.False(t, IsDaemonStatusUnreadable(nil))
}
