// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/godbus/dbus/v5"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// activeSystemd points the system bus at a stand-in for systemd that reports
// every unit as active, completes every unit job, answers other calls with an
// empty reply, and never answers hangOn (a D-Bus member name such as "StopUnit").
func activeSystemd(t *testing.T, hangOn string) {
	t.Helper()
	serveFakeSystemd(t, &activeBus{hangOn: hangOn})
}

// rejectingSystemd is activeSystemd, except that it answers each of members with
// the D-Bus error errName (such as "org.freedesktop.systemd1.NoSuchUnit") and
// answers every other call.
func rejectingSystemd(t *testing.T, errName string, members ...string) {
	t.Helper()
	reject := map[string]string{}
	for _, m := range members {
		reject[m] = errName
	}
	serveFakeSystemd(t, &activeBus{reject: reject})
}

func serveFakeSystemd(t *testing.T, bus *activeBus) {
	t.Helper()

	// t.TempDir() is too long for a unix socket path on macOS (104 bytes).
	dir, err := os.MkdirTemp("/tmp", "sw-dbus-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "bus")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			bc := &busConn{Conn: c}
			bus.mu.Lock()
			bus.conns = append(bus.conns, bc)
			bus.mu.Unlock()
			go bus.serve(bc)
		}
	}()

	// godbus reads the first on linux and the second on darwin.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+sock)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", sock)
}

type activeBus struct {
	hangOn string
	reject map[string]string // member -> D-Bus error name
	mu     sync.Mutex
	conns  []*busConn
}

type busConn struct {
	net.Conn
	writeMu sync.Mutex
}

func (c *busConn) send(m *dbus.Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return m.EncodeTo(c, binary.LittleEndian)
}

func (b *activeBus) serve(c *busConn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)

	// SASL handshake: a NUL byte, then text lines until BEGIN.
	if _, err := r.ReadByte(); err != nil {
		return
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(line, "AUTH EXTERNAL"):
			_, _ = c.Write([]byte("OK 0123456789abcdef0123456789abcdef\r\n"))
		case strings.HasPrefix(line, "AUTH"):
			_, _ = c.Write([]byte("REJECTED EXTERNAL\r\n"))
		case strings.HasPrefix(line, "NEGOTIATE_UNIX_FD"):
			_, _ = c.Write([]byte("ERROR\r\n"))
		case strings.HasPrefix(line, "BEGIN"):
			b.serveCalls(c, r)
			return
		}
	}
}

func (b *activeBus) serveCalls(c *busConn, r *bufio.Reader) {
	const jobPath = dbus.ObjectPath("/org/freedesktop/systemd1/job/4711")
	for {
		m, err := dbus.DecodeMessage(r)
		if err != nil {
			return
		}
		if m.Type != dbus.TypeMethodCall {
			continue
		}
		member, _ := m.Headers[dbus.FieldMember].Value().(string)
		if member == b.hangOn {
			continue
		}
		if errName, ok := b.reject[member]; ok {
			if err := c.send(errorReply(m, errName)); err != nil {
				return
			}
			continue
		}
		var body []any
		isJob := false
		switch member {
		case "Hello":
			body = []any{":1.42"}
		case "GetAll":
			body = []any{map[string]dbus.Variant{"ActiveState": dbus.MakeVariant("active")}}
		case "StartUnit", "StopUnit", "RestartUnit":
			isJob = true
			body = []any{jobPath}
		case "DisableUnitFiles":
			body = []any{[]struct{ Type, Filename, Destination string }{}}
		}
		reply := &dbus.Message{Type: dbus.TypeMethodReply, Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldReplySerial: dbus.MakeVariant(m.Serial()),
		}, Body: body}
		if len(body) > 0 {
			reply.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(body...))
		}
		if err := c.send(reply); err != nil {
			return
		}
		if isJob {
			unit, _ := m.Body[0].(string)
			b.broadcastJobDone(jobPath, unit)
		}
	}
}

// errorReply answers call with the D-Bus error errName.
func errorReply(call *dbus.Message, errName string) *dbus.Message {
	body := []any{"refused by the test"}
	return &dbus.Message{Type: dbus.TypeError, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
		dbus.FieldErrorName:   dbus.MakeVariant(errName),
		dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(body...)),
	}, Body: body}
}

// broadcastJobDone sends systemd's JobRemoved signal with result "done" on every
// connection; go-systemd listens for it on a second connection of its own.
func (b *activeBus) broadcastJobDone(job dbus.ObjectPath, unit string) {
	body := []any{uint32(4711), job, unit, "done"}
	sig := &dbus.Message{Type: dbus.TypeSignal, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath("/org/freedesktop/systemd1")),
		dbus.FieldInterface: dbus.MakeVariant("org.freedesktop.systemd1.Manager"),
		dbus.FieldMember:    dbus.MakeVariant("JobRemoved"),
		dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(body...)),
	}, Body: body}
	b.mu.Lock()
	conns := append([]*busConn(nil), b.conns...)
	b.mu.Unlock()
	for _, c := range conns {
		_ = c.send(sig)
	}
}

// captureLogs sends logx output to a buffer for the test. logx is process-global
// state, so callers must not run in parallel.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevLogger, prevLevel := *logx.As(), zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	logx.SetLogger(zerolog.New(&buf))
	t.Cleanup(func() {
		logx.SetLogger(prevLogger)
		zerolog.SetGlobalLevel(prevLevel)
	})
	return &buf
}

func warnLines(buf *bytes.Buffer) []string {
	var warns []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.Contains(line, `"level":"warn"`) {
			warns = append(warns, line)
		}
	}
	return warns
}

func TestDaemonServiceSteps_TimeoutHints(t *testing.T) {
	tests := []struct {
		name      string
		step      func() *automa.StepBuilder
		hangOn    string
		wantHints []string
	}{
		{
			name:   "start",
			step:   StartDaemonServiceStep,
			hangOn: "StartUnit",
			wantHints: []string{
				"Check for a job still queued: sudo systemctl list-jobs",
				"Run it directly: sudo systemctl start solo-provisioner-daemon",
				"Check daemon logs: sudo journalctl -u solo-provisioner-daemon -n 50 --no-pager",
				"Check service status: sudo systemctl status solo-provisioner-daemon",
				"Verify daemon binary: ls -la /opt/solo/weaver/bin/solo-provisioner-daemon",
				"Verify daemon config: cat /opt/solo/weaver/config/daemon.yaml",
				"If not yet installed: sudo solo-provisioner daemon service install",
			},
		},
		{
			name:   "stop",
			step:   StopDaemonServiceStep,
			hangOn: "StopUnit",
			wantHints: []string{
				"Check for a job still queued: sudo systemctl list-jobs",
				"Stop manually: sudo systemctl stop solo-provisioner-daemon",
				"Check service status: sudo systemctl status solo-provisioner-daemon",
				"Check daemon logs: sudo journalctl -u solo-provisioner-daemon -n 50 --no-pager",
				"Force-kill if stuck: sudo systemctl kill solo-provisioner-daemon",
			},
		},
		{
			name:   "restart",
			step:   RestartDaemonServiceStep,
			hangOn: "RestartUnit",
			wantHints: []string{
				"Check for a job still queued: sudo systemctl list-jobs",
				"Check daemon logs: sudo journalctl -u solo-provisioner-daemon -n 50 --no-pager",
				"Check service status: sudo systemctl status solo-provisioner-daemon",
				"Verify daemon config: cat /opt/solo/weaver/config/daemon.yaml",
				"Restart manually: sudo systemctl restart solo-provisioner-daemon",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			activeSystemd(t, tc.hangOn)
			step, err := tc.step().Build()
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			report := step.Execute(ctx)

			require.Equal(t, automa.StatusFailed, report.Status)
			require.Error(t, report.Error)
			hints, ok := errx.Hints(report.Error)
			require.True(t, ok, "the step attaches hints")
			assert.Equal(t, tc.wantHints, hints)
			reason, ok := errx.ReasonOf(report.Error)
			require.True(t, ok, "the timeout's reason survives the step's wrap")
			assert.Equal(t, reasons.ServiceOperationFailed, reason)
		})
	}
}

func TestStopDaemonServiceStep_WarnsWhenTheStoppedStateCannotBeConfirmed(t *testing.T) {
	logs := captureLogs(t)
	activeSystemd(t, "GetAll") // the stop job completes; the state query never answers
	step, err := StopDaemonServiceStep().Build()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	report := step.Execute(ctx)

	require.Equal(t, automa.StatusSuccess, report.Status, "systemd reported the stop job done")
	warns := warnLines(logs)
	require.Len(t, warns, 1, "%s", logs.String())
	assert.Contains(t, warns[0], "could not confirm solo-provisioner-daemon stopped")

	summary := report.Metadata[models.ReportMetaWarning]
	assert.Contains(t, summary, "could not confirm solo-provisioner-daemon stopped")
	assert.Contains(t, summary, "timed out waiting for systemd")
	assert.Contains(t, summary, "sudo systemctl status solo-provisioner-daemon")
	assert.NotContains(t, summary, "{reason:")
}

func TestRestartDaemonServiceStep_WarnsWhenTheStateCannotBeRead(t *testing.T) {
	logs := captureLogs(t)
	activeSystemd(t, "GetAll")
	step, err := RestartDaemonServiceStep().Build()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	report := step.Execute(ctx)

	require.Equal(t, automa.StatusSkipped, report.Status)
	warns := warnLines(logs)
	require.Len(t, warns, 1, "%s", logs.String())
	assert.Contains(t, warns[0], "could not determine solo-provisioner-daemon service state")
	assert.NotContains(t, logs.String(), "is not running", "the state is unknown, not stopped")

	summary := report.Metadata[models.ReportMetaWarning]
	assert.Contains(t, summary, "solo-provisioner-daemon was not restarted to apply the config")
	assert.Contains(t, summary, "timed out waiting for systemd")
	assert.Contains(t, summary, "Run: sudo systemctl restart solo-provisioner-daemon")
	assert.NotContains(t, summary, "{reason:")
}

// removeDaemonService runs RemoveDaemonServiceStep on ctx against unit files in a
// temp dir, and returns its report and the dir.
func removeDaemonService(t *testing.T, ctx context.Context) (*automa.Report, models.WeaverPaths) {
	t.Helper()
	dir := t.TempDir()
	paths := models.WeaverPaths{
		DaemonServiceSandboxPath: filepath.Join(dir, "sandbox", "solo-provisioner-daemon.service"),
		DaemonServiceSymlinkPath: filepath.Join(dir, "system", "solo-provisioner-daemon.service"),
	}
	for _, p := range []string{paths.DaemonServiceSandboxPath, paths.DaemonServiceSymlinkPath} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("[Unit]\n"), 0o644))
	}

	step, err := RemoveDaemonServiceStep(paths).Build()
	require.NoError(t, err)
	return step.Execute(ctx), paths
}

func TestRemoveDaemonServiceStep_WarnsWhenTheStopTimesOut(t *testing.T) {
	logs := captureLogs(t)
	activeSystemd(t, "StopUnit")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	report, paths := removeDaemonService(t, ctx)

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	warning := report.Metadata[models.ReportMetaWarning]
	assert.Contains(t, warning, "solo-provisioner-daemon was not stopped")
	assert.Contains(t, warning, "timed out waiting for systemd")
	assert.Contains(t, warning, "sudo systemctl list-jobs")
	assert.NotContains(t, warning, "{reason:")
	assert.NoFileExists(t, paths.DaemonServiceSandboxPath)
	assert.NoFileExists(t, paths.DaemonServiceSymlinkPath)
	assert.Contains(t, strings.Join(warnLines(logs), "\n"), "Failed to stop solo-provisioner-daemon")
}

func TestRemoveDaemonServiceStep_MissingUnitIsNotAWarning(t *testing.T) {
	logs := captureLogs(t)
	rejectingSystemd(t, "org.freedesktop.systemd1.NoSuchUnit", "StopUnit")

	report, _ := removeDaemonService(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
	assert.Contains(t, strings.Join(warnLines(logs), "\n"), "Failed to stop solo-provisioner-daemon",
		"the refused stop is still logged")
}

// The unit files are removed after the disable, so a still-enabled daemon
// cannot start at boot: the failed disable is logged, not a summary warning.
func TestRemoveDaemonServiceStep_LogsAFailedDisable(t *testing.T) {
	logs := captureLogs(t)
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "DisableUnitFiles")

	report, paths := removeDaemonService(t, context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
	assert.Contains(t, strings.Join(warnLines(logs), "\n"), "Failed to disable solo-provisioner-daemon")
	assert.NoFileExists(t, paths.DaemonServiceSandboxPath)
	assert.NoFileExists(t, paths.DaemonServiceSymlinkPath)
}

func TestInstallDaemonBinaryStep_RefusesWhenTheDaemonStateIsUnknown(t *testing.T) {
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "GetAll")
	dir := t.TempDir()
	src := filepath.Join(dir, "solo-provisioner-daemon")
	require.NoError(t, os.WriteFile(src, []byte("#!/bin/sh\n"), 0o755))
	paths := models.WeaverPaths{BinDir: filepath.Join(dir, "bin")}

	step, err := InstallDaemonBinaryStep(DaemonBinarySource{BinPath: src}, paths).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status, "a running daemon's binary must not be overwritten")
	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok, "%v", report.Error)
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(report.Error)
	assert.Contains(t, hints, "Check the daemon: sudo systemctl is-active solo-provisioner-daemon")
	assert.NoFileExists(t, filepath.Join(paths.BinDir, "solo-provisioner-daemon"))
}
