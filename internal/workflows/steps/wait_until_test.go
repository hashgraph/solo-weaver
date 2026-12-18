// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// captureStepDetails collects what steps show on their TUI line.
func captureStepDetails(t *testing.T) *[]string {
	t.Helper()
	var got []string
	prev := *notify.As()
	notify.SetDefault(&notify.Handler{StepDetail: func(_ context.Context, _ automa.Step, msg string, args ...interface{}) {
		got = append(got, fmt.Sprintf(msg, args...))
	}})
	t.Cleanup(func() { notify.SetDefault(&prev) })
	return &got
}

func waitTestStep(t *testing.T) automa.Step {
	t.Helper()
	stp, err := automa.NewStepBuilder().WithId("wait-test").
		WithExecute(func(context.Context, automa.Step) *automa.Report { return nil }).Build()
	require.NoError(t, err)
	return stp
}

// notReadyFor returns a check that is not ready for n calls, then ready.
func notReadyFor(n int, calls *int) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		*calls++
		if *calls <= n {
			return "agents: 0 available", nil
		}
		return "", nil
	}
}

func TestWaitUntil_RejectsAnInvalidSpec(t *testing.T) {
	ready := func(context.Context) (string, error) { return "", nil }
	valid := waitSpec{what: "Cilium", timeout: time.Second, interval: time.Millisecond}
	for _, tc := range []struct {
		name  string
		spec  func(waitSpec) waitSpec
		check func(context.Context) (string, error)
	}{
		{"no subject", func(s waitSpec) waitSpec { s.what = ""; return s }, ready},
		{"zero timeout", func(s waitSpec) waitSpec { s.timeout = 0; return s }, ready},
		{"negative timeout", func(s waitSpec) waitSpec { s.timeout = -time.Second; return s }, ready},
		{"zero interval", func(s waitSpec) waitSpec { s.interval = 0; return s }, ready},
		{"negative interval", func(s waitSpec) waitSpec { s.interval = -time.Millisecond; return s }, ready},
		{"no check", func(s waitSpec) waitSpec { return s }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome, err := waitUntil(context.Background(), waitTestStep(t), tc.spec(valid), tc.check)

			assert.Equal(t, waitFailed, outcome)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
			reason, _ := errx.ReasonOf(err)
			assert.Equal(t, reasons.Internal, reason)
		})
	}
}

func TestWaitUntil_ShowsWhyWhileItWaits(t *testing.T) {
	details := captureStepDetails(t)
	calls := 0

	outcome, err := waitUntil(context.Background(), waitTestStep(t),
		waitSpec{what: "Cilium 1.18.16 to roll out", timeout: time.Minute, interval: time.Millisecond}, notReadyFor(2, &calls))

	require.NoError(t, err)
	assert.Equal(t, waitReady, outcome)
	assert.Equal(t, 3, calls)
	require.Len(t, *details, 2)
	assert.Contains(t, (*details)[0], "waiting for Cilium 1.18.16 to roll out: agents: 0 available (")
	assert.Contains(t, (*details)[0], " of 1m0s)")
}

func TestWaitUntil_ReadyAtOnceShowsNothing(t *testing.T) {
	details := captureStepDetails(t)
	calls := 0

	outcome, err := waitUntil(context.Background(), waitTestStep(t),
		waitSpec{what: "Cilium", timeout: time.Minute, interval: time.Millisecond}, notReadyFor(0, &calls))

	require.NoError(t, err)
	assert.Equal(t, waitReady, outcome)
	assert.Equal(t, 1, calls)
	assert.Empty(t, *details)
}

func TestWaitUntil_ACheckErrorEndsTheWait(t *testing.T) {
	calls := 0

	outcome, err := waitUntil(context.Background(), waitTestStep(t),
		waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Millisecond}, func(context.Context) (string, error) {
			calls++
			return "", assert.AnError
		})

	assert.Equal(t, waitFailed, outcome)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 1, calls)
}

func TestWaitUntil_TimesOut(t *testing.T) {
	outcome, err := waitUntil(context.Background(), waitTestStep(t),
		waitSpec{what: "Cilium", timeout: 5 * time.Millisecond, interval: time.Millisecond},
		func(context.Context) (string, error) { return "operator: 0 of 1 available", nil })

	require.NoError(t, err)
	assert.Equal(t, waitTimedOut, outcome)
}

func TestWaitUntil_CancelledContextStopsTheWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0

	outcome, err := waitUntil(ctx, waitTestStep(t),
		waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Hour}, func(context.Context) (string, error) {
			calls++
			cancel()
			return "agents: 0 available", nil
		})

	require.NoError(t, err)
	assert.Equal(t, waitCancelled, outcome)
	assert.Equal(t, 1, calls)
}

func TestWaitUntil_StopRequest(t *testing.T) {
	stopped := WithStopRequest(context.Background(), func() bool { return true })
	notReady := func(context.Context) (string, error) { return "agents: 0 available", nil }

	t.Run("ends a wait before a change", func(t *testing.T) {
		outcome, err := waitUntil(stopped, waitTestStep(t),
			waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Hour, beforeChange: true}, notReady)

		require.NoError(t, err)
		assert.Equal(t, waitStopRequested, outcome)
	})
	t.Run("does not end a wait after a change", func(t *testing.T) {
		outcome, err := waitUntil(stopped, waitTestStep(t),
			waitSpec{what: "Cilium", timeout: 5 * time.Millisecond, interval: time.Millisecond}, notReady)

		require.NoError(t, err)
		assert.Equal(t, waitTimedOut, outcome)
	})
	t.Run("does not stop a ready check", func(t *testing.T) {
		calls := 0
		outcome, err := waitUntil(stopped, waitTestStep(t),
			waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Hour, beforeChange: true}, notReadyFor(0, &calls))

		require.NoError(t, err)
		assert.Equal(t, waitReady, outcome)
	})
}

func TestWaitUntil_AStopDuringTheSleepBeatsReadiness(t *testing.T) {
	asked := 0
	ctx := WithStopRequest(context.Background(), func() bool { asked++; return asked > 1 })
	calls := 0

	outcome, err := waitUntil(ctx, waitTestStep(t),
		waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Millisecond, beforeChange: true}, notReadyFor(1, &calls))

	require.NoError(t, err)
	assert.Equal(t, waitStopRequested, outcome)
	assert.Equal(t, 1, calls, "the check that would find it ready does not run")
}

// hungCheck is a check whose API server never answers: it returns only when
// its context ends.
func hungCheck(calls *int) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		*calls++
		<-ctx.Done()
		return "the API server does not answer", nil
	}
}

func TestWaitUntil_AHungCheckEndsAtItsOwnLimit(t *testing.T) {
	orig := waitCheckTimeout
	t.Cleanup(func() { waitCheckTimeout = orig })
	waitCheckTimeout = 5 * time.Millisecond

	t.Run("the wait still times out", func(t *testing.T) {
		calls := 0
		outcome, err := waitUntil(context.Background(), waitTestStep(t),
			waitSpec{what: "Cilium", timeout: 20 * time.Millisecond, interval: time.Millisecond}, hungCheck(&calls))

		require.NoError(t, err)
		assert.Equal(t, waitTimedOut, outcome)
		assert.GreaterOrEqual(t, calls, 2)
	})
	t.Run("a stop request still ends the wait", func(t *testing.T) {
		calls := 0
		stopped := WithStopRequest(context.Background(), func() bool { return true })
		outcome, err := waitUntil(stopped, waitTestStep(t),
			waitSpec{what: "Cilium", timeout: time.Hour, interval: time.Hour, beforeChange: true}, hungCheck(&calls))

		require.NoError(t, err)
		assert.Equal(t, waitStopRequested, outcome)
		assert.Equal(t, 1, calls)
	})
}

func TestStopRequested(t *testing.T) {
	ctx := context.Background()
	assert.False(t, StopRequested(ctx), "no stop request in ctx")
	assert.Equal(t, ctx, WithStopRequest(ctx, nil), "a nil stop request leaves ctx as it is")

	stopping := false
	ctx = WithStopRequest(ctx, func() bool { return stopping })
	assert.False(t, StopRequested(ctx))
	stopping = true
	assert.True(t, StopRequested(ctx))
}

func TestWaitEnd_Report(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	end := waitEnd{
		stopped: "stopped on request", cancelled: "stopped waiting", cancelledHints: []string{"cancelled hint"},
		timedOut: errorx.IllegalState.New("still not ready"), timedOutHints: []string{"timed out hint"},
	}
	for _, tc := range []struct {
		name    string
		outcome waitOutcome
		err     error
		typ     *errorx.Type
		reason  errx.Reason
		hint    string
	}{
		{"failed", waitFailed, errx.Decorate(errorx.ExternalError.New("refused"), reasons.K8sAPIFailed), errorx.ExternalError, reasons.K8sAPIFailed, ""},
		{"stop requested", waitStopRequested, nil, ErrStoppedBeforeChange, reasons.PreconditionNotMet, "Run the command again to continue the upgrade"},
		{"cancelled", waitCancelled, nil, errorx.IllegalState, reasons.PreconditionNotMet, "cancelled hint"},
		{"timed out", waitTimedOut, nil, errorx.IllegalState, reasons.PreconditionNotMet, "timed out hint"},
		{"ready is not a failure", waitReady, nil, errorx.IllegalState, reasons.Internal, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpt := end.report(ctx, waitTestStep(t), tc.outcome, tc.err)

			assert.Equal(t, automa.StatusFailed, rpt.Status)
			assert.True(t, errorx.IsOfType(rpt.Error, tc.typ), "%v", rpt.Error)
			reason, _ := errx.ReasonOf(rpt.Error)
			assert.Equal(t, tc.reason, reason)
			if tc.hint != "" {
				hints, _ := errx.Hints(rpt.Error)
				assert.Contains(t, hints, tc.hint)
			}
		})
	}
}
