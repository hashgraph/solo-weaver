// SPDX-License-Identifier: Apache-2.0

package os

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/godbus/dbus/v5"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Systemd_EnsureServiceSuffix(t *testing.T) {
	cases := map[string]string{
		"foo":         "foo.service",
		"foo.service": "foo.service",
		"foo.timer":   "foo.timer",
		"foo.socket":  "foo.socket",
		"solo-provisioner-network-dns-refresh.timer": "solo-provisioner-network-dns-refresh.timer",
	}
	for in, want := range cases {
		if got := ensureServiceSuffix(in); got != want {
			t.Errorf("ensureServiceSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

// hangOnAuth makes fakeSystemd never answer the connection handshake.
const hangOnAuth = "AUTH"

// fakeBus is a stand-in for systemd on the system bus. It answers every method
// call except hangOn and replies to unit jobs with job 4711. When jobResult is
// set it then reports that result for the job; otherwise it never does. When
// jobError is set it rejects unit jobs with that D-Bus error name instead.
// When answerState is set it answers ListJobs, listing job 4711 only while
// holdJob is set, and reports the unit as unitState, leaving out an empty
// ActiveState; otherwise both calls get an empty reply that fails to decode.
type fakeBus struct {
	hangOn      string
	jobResult   string
	jobError    string
	answerState bool
	holdJob     bool
	unitState   [2]string // ActiveState, SubState

	mu       sync.Mutex
	conns    []*fakeConn
	jobCalls [][]any // the arguments of each StartUnit, StopUnit and RestartUnit call
}

type fakeConn struct {
	net.Conn
	writeMu sync.Mutex
}

func (c *fakeConn) send(m *dbus.Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return m.EncodeTo(c, binary.LittleEndian)
}

// fakeSystemd serves a fakeBus that never reports a job's result. hangOn is a
// D-Bus member name such as "StopUnit", hangOnAuth, or "" to hang only the wait
// for the result.
func fakeSystemd(t *testing.T, hangOn string) *fakeBus {
	t.Helper()
	b := &fakeBus{hangOn: hangOn}
	b.serve(t)
	return b
}

// fakeSystemdReporting serves a fakeBus that reports jobResult for every job.
func fakeSystemdReporting(t *testing.T, jobResult string) *fakeBus {
	t.Helper()
	b := &fakeBus{jobResult: jobResult}
	b.serve(t)
	return b
}

// fakeSystemdLosingResult serves a fakeBus that never reports a job's result
// but answers ListJobs and the unit's state, as systemd does once a job's
// JobRemoved signal is lost.
func fakeSystemdLosingResult(t *testing.T, holdJob bool, activeState, subState string) *fakeBus {
	t.Helper()
	b := &fakeBus{answerState: true, holdJob: holdJob, unitState: [2]string{activeState, subState}}
	b.serve(t)
	return b
}

// fakeSystemdRejecting serves a fakeBus that rejects every unit job with the
// D-Bus error errName, as systemd does for a unit it cannot act on.
func fakeSystemdRejecting(t *testing.T, errName string) *fakeBus {
	t.Helper()
	b := &fakeBus{jobError: errName}
	b.serve(t)
	return b
}

func (b *fakeBus) serve(t *testing.T) {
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
			fc := &fakeConn{Conn: c}
			b.mu.Lock()
			b.conns = append(b.conns, fc)
			b.mu.Unlock()
			go b.serveConn(fc)
		}
	}()

	// godbus reads the first on linux and the second on darwin.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+sock)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", sock)
}

func (b *fakeBus) recordedJobCalls() [][]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([][]any(nil), b.jobCalls...)
}

func (b *fakeBus) serveConn(c *fakeConn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)

	if b.hangOn == hangOnAuth {
		_, _ = r.ReadByte()
		_, _ = r.ReadString('\n')
		_, _ = r.ReadByte() // blocks until the client gives up and closes
		return
	}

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

func (b *fakeBus) serveCalls(c *fakeConn, r *bufio.Reader) {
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
		var body []any
		isJob := false
		switch member {
		case "Hello":
			body = []any{":1.42"}
		case "ListJobs":
			if b.answerState {
				jobs := []listedJob{}
				if b.holdJob {
					jobs = append(jobs, listedJob{Id: 4711, Unit: "sw-test.service", JobType: "stop",
						Status: "running", JobPath: jobPath, UnitPath: "/org/freedesktop/systemd1/unit/sw_2dtest_2eservice"})
				}
				body = []any{jobs}
			}
		case "GetAll":
			if b.answerState {
				props := map[string]dbus.Variant{"SubState": dbus.MakeVariant(b.unitState[1])}
				if b.unitState[0] != "" {
					props["ActiveState"] = dbus.MakeVariant(b.unitState[0])
				}
				body = []any{props}
			}
		case "StartUnit", "StopUnit", "RestartUnit":
			if b.jobError != "" {
				if err := c.send(errorReply(m, b.jobError)); err != nil {
					return
				}
				continue
			}
			isJob = true
			body = []any{jobPath}
			b.mu.Lock()
			b.jobCalls = append(b.jobCalls, m.Body)
			b.mu.Unlock()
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
		if isJob && b.jobResult != "" {
			unit, _ := m.Body[0].(string)
			b.broadcastJobRemoved(jobPath, unit)
		}
	}
}

// listedJob is one row of systemd's ListJobs reply, a(usssoo).
type listedJob struct {
	Id       uint32
	Unit     string
	JobType  string
	Status   string
	JobPath  dbus.ObjectPath
	UnitPath dbus.ObjectPath
}

func errorReply(call *dbus.Message, name string) *dbus.Message {
	body := []any{"Unit sw-test.service not loaded."}
	return &dbus.Message{Type: dbus.TypeError, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
		dbus.FieldErrorName:   dbus.MakeVariant(name),
		dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(body...)),
	}, Body: body}
}

// broadcastJobRemoved sends systemd's JobRemoved signal on every connection;
// go-systemd listens for it on a second connection of its own.
func (b *fakeBus) broadcastJobRemoved(job dbus.ObjectPath, unit string) {
	body := []any{uint32(4711), job, unit, b.jobResult}
	sig := &dbus.Message{Type: dbus.TypeSignal, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath("/org/freedesktop/systemd1")),
		dbus.FieldInterface: dbus.MakeVariant("org.freedesktop.systemd1.Manager"),
		dbus.FieldMember:    dbus.MakeVariant("JobRemoved"),
		dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(body...)),
	}, Body: body}
	b.mu.Lock()
	conns := append([]*fakeConn(nil), b.conns...)
	b.mu.Unlock()
	for _, c := range conns {
		_ = c.send(sig)
	}
}

func setJobTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := jobTimeout
	jobTimeout = d
	t.Cleanup(func() { jobTimeout = old })
}

// returnsWithin runs call and fails the test if it has not returned after 5s,
// so a missing bound fails fast instead of hanging the test binary.
func returnsWithin(t *testing.T, call func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("call did not return: it is not bounded")
		return nil
	}
}

func Test_Systemd_JobHelpers_TimeOutAtEveryStage(t *testing.T) {
	helpers := []struct {
		verb   string
		member string
		call   func(ctx context.Context, name string) error
	}{
		{verb: "start", member: "StartUnit", call: StartService},
		{verb: "stop", member: "StopUnit", call: StopService},
		{verb: "restart", member: "RestartUnit", call: RestartService},
	}
	for _, h := range helpers {
		stages := []struct {
			name     string
			hangOn   string
			wantText string
		}{
			{name: "connect", hangOn: hangOnAuth, wantText: "failed to connect to systemd"},
			{name: "subscribe", hangOn: "AddMatch", wantText: "failed to " + h.verb + " service sw-test.service"},
			{name: "request", hangOn: h.member, wantText: "failed to " + h.verb + " service sw-test.service"},
			{name: "wait for the result", hangOn: "", wantText: "stopped waiting for job 4711"},
		}
		for _, st := range stages {
			t.Run(h.verb+"/"+st.name, func(t *testing.T) {
				fakeSystemd(t, st.hangOn)
				setJobTimeout(t, time.Second)

				err := returnsWithin(t, func() error { return h.call(context.Background(), "sw-test") })

				require.Error(t, err)
				assert.True(t, errorx.IsOfType(err, ErrSystemdOperation), "got %v", err)
				assert.Contains(t, err.Error(), "timed out waiting for systemd to "+h.verb+" sw-test.service")
				assert.Contains(t, err.Error(), st.wantText)

				reason, ok := errx.ReasonOf(err)
				require.True(t, ok, "timeout carries a reason")
				assert.Equal(t, reasons.ServiceOperationFailed, reason)

				hints, ok := errx.Hints(err)
				require.True(t, ok, "timeout carries hints")
				assert.Equal(t, []string{
					"Check for a job still queued: sudo systemctl list-jobs",
					"Once list-jobs shows no job for sw-test.service: sudo systemctl " + h.verb + " sw-test.service",
					"Check the unit's logs: sudo journalctl -u sw-test.service -n 50 --no-pager",
				}, hints)
			})
		}
	}
}

func Test_Systemd_JobHelpers_ReportTheJobResult(t *testing.T) {
	helpers := []struct {
		verb string
		call func(ctx context.Context, name string) error
	}{
		{verb: "start", call: StartService},
		{verb: "stop", call: StopService},
		{verb: "restart", call: RestartService},
	}
	for _, h := range helpers {
		t.Run(h.verb+"/done", func(t *testing.T) {
			bus := fakeSystemdReporting(t, "done")

			err := returnsWithin(t, func() error { return h.call(context.Background(), "sw-test") })

			require.NoError(t, err)
			assert.Equal(t, [][]any{{"sw-test.service", "replace"}}, bus.recordedJobCalls())
		})
		t.Run(h.verb+"/failed", func(t *testing.T) {
			fakeSystemdReporting(t, "failed")

			err := returnsWithin(t, func() error { return h.call(context.Background(), "sw-test") })

			require.Error(t, err)
			assert.Contains(t, err.Error(), "service sw-test.service "+h.verb+" failed: failed")
			_, hasReason := errx.ReasonOf(err)
			assert.False(t, hasReason, "a failed job is not a timeout: %v", err)
		})
	}
}

func Test_Systemd_OtherHelpers_TimeOutWithoutHints(t *testing.T) {
	helpers := []struct {
		name   string
		member string
		op     string
		call   func(ctx context.Context) error
	}{
		{name: "DaemonReload", member: "Reload", op: "reload its unit files",
			call: func(ctx context.Context) error { return DaemonReload(ctx) }},
		{name: "EnableService", member: "EnableUnitFiles", op: "enable sw-test.service",
			call: func(ctx context.Context) error { return EnableService(ctx, "sw-test") }},
		{name: "DisableService", member: "DisableUnitFiles", op: "disable sw-test.service",
			call: func(ctx context.Context) error { return DisableService(ctx, "sw-test") }},
		{name: "IsServiceEnabled", member: "ListUnitFilesByPatterns", op: "report whether sw-test.service is enabled",
			call: func(ctx context.Context) error { _, err := IsServiceEnabled(ctx, "sw-test"); return err }},
		{name: "IsServiceRunning", member: "GetAll", op: "report the state of sw-test.service",
			call: func(ctx context.Context) error { _, err := IsServiceRunning(ctx, "sw-test"); return err }},
		{name: "ServiceActiveState", member: "GetAll", op: "report the state of sw-test.service",
			call: func(ctx context.Context) error { _, err := ServiceActiveState(ctx, "sw-test"); return err }},
		{name: "StartServiceNoBlock", member: "StartUnit", op: "queue a start of sw-test.service",
			call: func(ctx context.Context) error { return StartServiceNoBlock(ctx, "sw-test") }},
		{name: "MaskUnit", member: "MaskUnitFiles", op: "mask sw-test.swap",
			call: func(ctx context.Context) error { return MaskUnit(ctx, "sw-test.swap") }},
		{name: "UnmaskUnit", member: "UnmaskUnitFiles", op: "unmask sw-test.swap",
			call: func(ctx context.Context) error { return UnmaskUnit(ctx, "sw-test.swap") }},
	}
	for _, h := range helpers {
		stages := []struct{ name, hangOn string }{
			{name: "connect", hangOn: hangOnAuth},
			{name: "subscribe", hangOn: "AddMatch"},
			{name: "request", hangOn: h.member},
		}
		for _, st := range stages {
			t.Run(h.name+"/"+st.name, func(t *testing.T) {
				fakeSystemd(t, st.hangOn)
				setJobTimeout(t, time.Second)

				err := returnsWithin(t, func() error { return h.call(context.Background()) })

				require.Error(t, err)
				assert.True(t, errorx.IsOfType(err, ErrSystemdOperation), "got %v", err)
				assert.Contains(t, err.Error(), "timed out waiting for systemd to "+h.op)
				_, hasReason := errx.ReasonOf(err)
				assert.False(t, hasReason, "only start, stop and restart carry a reason")
				_, hasHints := errx.Hints(err)
				assert.False(t, hasHints, "only start, stop and restart carry hints")
			})
		}
	}
}

// fakeSystemd replies to these calls with an empty body, so go-systemd fails to
// decode the reply: an error that has nothing to do with the deadline.
func Test_Systemd_OtherHelpers_PassOtherErrorsThrough(t *testing.T) {
	helpers := []struct {
		name     string
		wantText string
		call     func(ctx context.Context) error
	}{
		{name: "EnableService", wantText: "failed to enable service sw-test.service",
			call: func(ctx context.Context) error { return EnableService(ctx, "sw-test") }},
		{name: "DisableService", wantText: "failed to disable service sw-test.service",
			call: func(ctx context.Context) error { return DisableService(ctx, "sw-test") }},
		{name: "IsServiceEnabled", wantText: "length mismatch",
			call: func(ctx context.Context) error { _, err := IsServiceEnabled(ctx, "sw-test"); return err }},
		{name: "IsServiceRunning", wantText: "length mismatch",
			call: func(ctx context.Context) error { _, err := IsServiceRunning(ctx, "sw-test"); return err }},
		{name: "ServiceActiveState", wantText: "length mismatch",
			call: func(ctx context.Context) error { _, err := ServiceActiveState(ctx, "sw-test"); return err }},
		{name: "MaskUnit", wantText: "failed to mask unit sw-test.swap",
			call: func(ctx context.Context) error { return MaskUnit(ctx, "sw-test.swap") }},
		{name: "UnmaskUnit", wantText: "failed to unmask unit sw-test.swap",
			call: func(ctx context.Context) error { return UnmaskUnit(ctx, "sw-test.swap") }},
	}
	for _, h := range helpers {
		t.Run(h.name, func(t *testing.T) {
			fakeSystemd(t, "")
			setJobTimeout(t, 4*time.Second)

			err := returnsWithin(t, func() error { return h.call(context.Background()) })

			require.Error(t, err)
			assert.Contains(t, err.Error(), h.wantText)
			assert.NotContains(t, err.Error(), "timed out")
		})
	}
}

func Test_Systemd_StartServiceNoBlock_ReturnsOnceTheJobIsQueued(t *testing.T) {
	bus := fakeSystemd(t, "") // never reports the job's result
	setJobTimeout(t, 4*time.Second)

	err := returnsWithin(t, func() error { return StartServiceNoBlock(context.Background(), "sw-test") })

	require.NoError(t, err)
	assert.Equal(t, [][]any{{"sw-test.service", "replace"}}, bus.recordedJobCalls())
}

func Test_Systemd_StartServiceNoBlock_RejectedStart(t *testing.T) {
	fakeSystemdRejecting(t, "org.freedesktop.systemd1.NoSuchUnit")

	err := returnsWithin(t, func() error { return StartServiceNoBlock(context.Background(), "sw-test") })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to queue a start of service sw-test.service")
	assert.True(t, IsRequestRejected(err), "got %v", err)
}

func Test_Systemd_ServiceActiveState(t *testing.T) {
	for _, state := range []string{"active", "activating", "failed"} {
		t.Run(state, func(t *testing.T) {
			fakeSystemdLosingResult(t, false, state, "sub")

			got, err := ServiceActiveState(context.Background(), "sw-test")
			require.NoError(t, err)
			assert.Equal(t, state, got)

			running, err := IsServiceRunning(context.Background(), "sw-test")
			require.NoError(t, err)
			assert.Equal(t, state == "active", running)
		})
	}
}

func Test_Systemd_StopService_CallerDeadlineShorterThanTimeoutWins(t *testing.T) {
	fakeSystemd(t, "")
	setJobTimeout(t, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	err := returnsWithin(t, func() error { return StopService(ctx, "sw-test") })

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
}

func Test_Systemd_StopService_CancelledCallerGetsPlainError(t *testing.T) {
	fakeSystemd(t, "")
	// If the cancel ever stops unblocking the call, this deadline fires and the
	// no-reason assertion fails instead of the test hanging.
	setJobTimeout(t, 4*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := returnsWithin(t, func() error { return StopService(ctx, "sw-test") })

	require.Error(t, err)
	_, hasReason := errx.ReasonOf(err)
	assert.False(t, hasReason, "a cancel is not a timeout: %v", err)
	assert.NotContains(t, err.Error(), "timed out")
}

func Test_Systemd_AwaitJob(t *testing.T) {
	expired := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		t.Cleanup(cancel)
		<-ctx.Done()
		return ctx
	}
	cancelled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	result := func(r string) <-chan string {
		ch := make(chan string, 1)
		ch <- r
		return ch
	}
	silent := make(chan string)

	tests := []struct {
		name     string
		ctx      context.Context
		jobChan  <-chan string
		wantErr  bool
		wantText []string
	}{
		{name: "done", ctx: context.Background(), jobChan: result("done")},
		{name: "failed", ctx: context.Background(), jobChan: result("failed"), wantErr: true,
			wantText: []string{"service sw-test.service stop failed: failed"}},
		{name: "deadline before a result", ctx: expired(), jobChan: silent, wantErr: true,
			wantText: []string{"stopped waiting for job 4711", "context deadline exceeded"}},
		{name: "cancel before a result", ctx: cancelled(), jobChan: silent, wantErr: true,
			wantText: []string{"stopped waiting for job 4711", "context canceled"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := awaitJob(tc.ctx, tc.jobChan, 4711, "stop", "sw-test.service", probeFails)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, ErrSystemdOperation), "got %v", err)
			for _, s := range tc.wantText {
				assert.Contains(t, err.Error(), s)
			}
			assert.NotContains(t, err.Error(), "timed out", "awaitJob leaves the timeout wording to onDeadline")
		})
	}
}

// probeFails stands in for a probe whose systemd query fails.
func probeFails(context.Context) (bool, string, string, error) {
	return false, "", "", errors.New("no reply")
}

// jobGone is a probe for a job systemd no longer holds, with the unit in state.
func jobGone(state, subState string) jobProbe {
	return func(context.Context) (bool, string, string, error) {
		return false, state, subState, nil
	}
}

func setPollTimings(t *testing.T, poll, lateSignal time.Duration) {
	t.Helper()
	oldPoll, oldLate := jobPollInterval, lateSignalWait
	jobPollInterval, lateSignalWait = poll, lateSignal
	t.Cleanup(func() { jobPollInterval, lateSignalWait = oldPoll, oldLate })
}

func Test_Systemd_AwaitJob_ReadsTheUnitWhenTheResultIsLost(t *testing.T) {
	setPollTimings(t, 10*time.Millisecond, 10*time.Millisecond)
	silent := func() <-chan string { return make(chan string) }

	tests := []struct {
		name     string
		verb     string
		probe    jobProbe
		wantErr  []string // empty: no error
		wantWait bool     // the wait runs to the deadline
	}{
		{name: "stop reached inactive", verb: "stop", probe: jobGone("inactive", "dead")},
		{name: "stop reached failed", verb: "stop", probe: jobGone("failed", "failed")},
		{name: "stop left the unit active", verb: "stop", probe: jobGone("active", "running"),
			wantErr: []string{"service sw-test.service stop failed: unit is active (running)"}},
		{name: "restart reached active", verb: "restart", probe: jobGone("active", "running")},
		{name: "start reached active", verb: "start", probe: jobGone("active", "exited")},
		{name: "restart left the unit activating", verb: "restart", probe: jobGone("activating", "auto-restart"),
			wantErr: []string{"service sw-test.service restart failed: unit is activating (auto-restart)"}},
		{name: "start left the unit inactive", verb: "start", probe: jobGone("inactive", "dead"),
			wantErr: []string{"service sw-test.service start failed: unit is inactive (dead)"}},
		{name: "job still held", verb: "stop", wantWait: true,
			probe: func(context.Context) (bool, string, string, error) { return true, "", "", nil }},
		{name: "probe fails", verb: "stop", probe: probeFails, wantWait: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			err := awaitJob(ctx, silent(), 4711, tc.verb, "sw-test.service", tc.probe)

			switch {
			case tc.wantWait:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "stopped waiting for job 4711")
				assert.Contains(t, err.Error(), "context deadline exceeded")
			case len(tc.wantErr) > 0:
				require.Error(t, err)
				assert.True(t, errorx.IsOfType(err, ErrSystemdOperation), "got %v", err)
				for _, s := range tc.wantErr {
					assert.Contains(t, err.Error(), s)
				}
				assert.NoError(t, ctx.Err(), "resolved before the deadline")
				_, hasReason := errx.ReasonOf(err)
				assert.False(t, hasReason, "a job that failed is not a timeout: %v", err)
			default:
				require.NoError(t, err)
				assert.NoError(t, ctx.Err(), "resolved before the deadline")
			}
		})
	}
}

func Test_Systemd_AwaitJob_LateResultWinsOverTheUnitState(t *testing.T) {
	setPollTimings(t, 10*time.Millisecond, time.Second)
	jobChan := make(chan string, 1)
	probe := func(context.Context) (bool, string, string, error) {
		jobChan <- "failed" // the signal arrives just after ListJobs stopped listing the job
		return false, "inactive", "dead", nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := awaitJob(ctx, jobChan, 4711, "stop", "sw-test.service", probe)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "service sw-test.service stop failed: failed")
}

func Test_Systemd_AwaitJob_DeadlineEndsTheLateSignalWait(t *testing.T) {
	setPollTimings(t, 10*time.Millisecond, 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := returnsWithin(t, func() error {
		return awaitJob(ctx, make(chan string), 4711, "stop", "sw-test.service", jobGone("inactive", "dead"))
	})

	require.Error(t, err, "the deadline came before the unit's state was trusted")
	assert.Contains(t, err.Error(), "stopped waiting for job 4711")
}

func Test_Systemd_AwaitJob_AWedgedProbeDoesNotHoldBackTheResult(t *testing.T) {
	setPollTimings(t, 20*time.Millisecond, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	jobChan := make(chan string, 1)
	probe := func(ctx context.Context) (bool, string, string, error) {
		select {
		case jobChan <- "done": // the result arrives while the probe's call hangs
		default:
		}
		<-ctx.Done()
		return false, "", "", ctx.Err()
	}

	start := time.Now()
	err := awaitJob(ctx, jobChan, 4711, "stop", "sw-test.service", probe)

	require.NoError(t, err)
	assert.Less(t, time.Since(start), time.Second, "the probe gave up after its own timeout")
}

func Test_Systemd_AwaitJob_LogsALostResult(t *testing.T) {
	setPollTimings(t, 10*time.Millisecond, 10*time.Millisecond)
	var buf bytes.Buffer
	prevLogger, prevLevel := *logx.As(), zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logx.SetLogger(zerolog.New(&buf))
	t.Cleanup(func() {
		logx.SetLogger(prevLogger)
		zerolog.SetGlobalLevel(prevLevel)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := awaitJob(ctx, make(chan string), 4711, "stop", "sw-test.service", jobGone("inactive", "dead"))

	require.NoError(t, err)
	line := buf.String()
	assert.Contains(t, line, `"level":"warn"`)
	assert.Contains(t, line, `"job":4711`)
	assert.Contains(t, line, `"unit":"sw-test.service"`)
	assert.Contains(t, line, `"state":"inactive"`)
	assert.Contains(t, line, "result never arrived")
}

func Test_Systemd_AwaitJob_DoesNotPollWithoutAJobID(t *testing.T) {
	setPollTimings(t, 10*time.Millisecond, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	probe := func(context.Context) (bool, string, string, error) {
		t.Error("probed a job systemd gave no ID for")
		return false, "inactive", "dead", nil
	}

	err := awaitJob(ctx, make(chan string), 0, "stop", "sw-test.service", probe)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func Test_Systemd_StopService_ReadsTheUnitWhenTheResultIsLost(t *testing.T) {
	tests := []struct {
		name     string
		holdJob  bool
		state    [2]string
		wantErr  string // empty: no error
		wantWait bool   // the wait runs to the deadline
	}{
		{name: "job gone, unit inactive", state: [2]string{"inactive", "dead"}},
		{name: "job gone, unit still active", state: [2]string{"active", "running"},
			wantErr: "service sw-test.service stop failed: unit is active (running)"},
		{name: "job still listed", holdJob: true, state: [2]string{"active", "running"}, wantWait: true},
		{name: "job gone, no ActiveState", state: [2]string{"", "dead"}, wantWait: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeSystemdLosingResult(t, tc.holdJob, tc.state[0], tc.state[1])
			setJobTimeout(t, time.Second)
			setPollTimings(t, 20*time.Millisecond, 20*time.Millisecond)

			start := time.Now()
			err := returnsWithin(t, func() error { return StopService(context.Background(), "sw-test") })

			switch {
			case tc.wantWait:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "timed out waiting for systemd to stop sw-test.service")
			case tc.wantErr != "":
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Less(t, time.Since(start), 900*time.Millisecond, "resolved before the deadline")
			default:
				require.NoError(t, err)
				assert.Less(t, time.Since(start), 900*time.Millisecond, "resolved before the deadline")
			}
		})
	}
}

func Test_Systemd_StopService_WaitsWhenListJobsFails(t *testing.T) {
	fakeSystemd(t, "") // ListJobs gets a reply that fails to decode
	setJobTimeout(t, 300*time.Millisecond)
	setPollTimings(t, 20*time.Millisecond, 20*time.Millisecond)

	err := returnsWithin(t, func() error { return StopService(context.Background(), "sw-test") })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out waiting for systemd to stop sw-test.service")
}

func Test_Systemd_IsNoSuchUnit(t *testing.T) {
	t.Run("systemd has no such unit loaded", func(t *testing.T) {
		fakeSystemdRejecting(t, "org.freedesktop.systemd1.NoSuchUnit")

		err := StopService(context.Background(), "sw-test")

		require.Error(t, err)
		require.True(t, IsNoSuchUnit(err), "%v", err)
	})

	others := []string{
		"org.freedesktop.systemd1.OnlyByDependency",
		"org.freedesktop.systemd1.TransactionIsDestructive",
		"org.freedesktop.DBus.Error.AccessDenied",
	}
	for _, name := range others {
		t.Run("another refusal: "+name, func(t *testing.T) {
			fakeSystemdRejecting(t, name)

			err := StopService(context.Background(), "sw-test")

			require.Error(t, err)
			require.False(t, IsNoSuchUnit(err), "%v", err)
		})
	}

	t.Run("no error", func(t *testing.T) {
		require.False(t, IsNoSuchUnit(nil))
	})
}

func Test_Systemd_IsRequestRejected(t *testing.T) {
	refusals := []string{
		"org.freedesktop.systemd1.OnlyByDependency",
		"org.freedesktop.systemd1.BadUnitSetting",
		"org.freedesktop.systemd1.NoSuchUnit",
	}
	for _, name := range refusals {
		t.Run("systemd refuses the restart: "+name, func(t *testing.T) {
			fakeSystemdRejecting(t, name)

			err := RestartService(context.Background(), "sw-test")

			require.Error(t, err)
			require.True(t, IsRequestRejected(err), "%v", err)
		})
	}

	t.Run("the bus, not systemd, answers with an error", func(t *testing.T) {
		fakeSystemdRejecting(t, "org.freedesktop.DBus.Error.NoReply")

		err := RestartService(context.Background(), "sw-test")

		require.Error(t, err)
		require.False(t, IsRequestRejected(err), "%v", err)
	})

	t.Run("a restart job that fails", func(t *testing.T) {
		fakeSystemdReporting(t, "failed")

		err := RestartService(context.Background(), "sw-test")

		require.Error(t, err)
		require.False(t, IsRequestRejected(err), "%v", err)
	})

	t.Run("a restart that times out waiting for its job", func(t *testing.T) {
		setJobTimeout(t, time.Second)
		fakeSystemd(t, "")

		err := returnsWithin(t, func() error { return RestartService(context.Background(), "sw-test") })

		require.Error(t, err)
		require.False(t, IsRequestRejected(err), "%v", err)
	})

	t.Run("no error", func(t *testing.T) {
		require.False(t, IsRequestRejected(nil))
	})
}
