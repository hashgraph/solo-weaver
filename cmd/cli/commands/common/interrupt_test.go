// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testInterruptMessages = map[InterruptLevel]string{
	InterruptFinish: "finishing", InterruptStop: "stopping", InterruptExit: "exiting",
}

// recordedInterrupter is an Interrupter whose messages and exit are recorded.
type recordedInterrupter struct {
	*Interrupter
	ctx context.Context

	mu       sync.Mutex
	messages []InterruptLevel
	exits    chan int
}

func newRecordedInterrupter(t *testing.T) *recordedInterrupter {
	t.Helper()
	ctx, i, err := NewInterrupter(context.Background(), testInterruptMessages)
	require.NoError(t, err)
	r := &recordedInterrupter{Interrupter: i, ctx: ctx, exits: make(chan int, 1)}
	i.exit = func(code int) { r.exits <- code }
	i.notify = func(level InterruptLevel, _ string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.messages = append(r.messages, level)
	}
	return r
}

func (r *recordedInterrupter) told() []InterruptLevel {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]InterruptLevel(nil), r.messages...)
}

func TestNewInterrupter_NeedsEveryMessage(t *testing.T) {
	for _, missing := range []InterruptLevel{InterruptFinish, InterruptStop, InterruptExit} {
		msgs := map[InterruptLevel]string{}
		for l, m := range testInterruptMessages {
			if l != missing {
				msgs[l] = m
			}
		}
		_, _, err := NewInterrupter(context.Background(), msgs)
		require.Error(t, err, "level %d", missing)
	}
}

func TestInterrupter_EachRequestGoesUpOneLevel(t *testing.T) {
	r := newRecordedInterrupter(t)
	require.Same(t, r.Interrupter, InterrupterFrom(r.ctx))
	require.False(t, r.Stopping())

	require.Equal(t, InterruptFinish, r.Request(false))
	assert.True(t, r.Stopping())
	assert.NoError(t, r.ctx.Err(), "the first request lets the step finish")

	require.Equal(t, InterruptStop, r.Request(false))
	assert.ErrorIs(t, r.ctx.Err(), context.Canceled)
	assert.Eventually(t, func() bool { return len(r.told()) == 2 }, time.Second, time.Millisecond)
	assert.ElementsMatch(t, []InterruptLevel{InterruptFinish, InterruptStop}, r.told())

	require.Equal(t, InterruptExit, r.Request(false))
	select {
	case code := <-r.exits:
		assert.Equal(t, ExitCodeInterrupted, code)
	case <-time.After(time.Second):
		t.Fatal("no exit")
	}

	require.Equal(t, InterruptExit, r.Request(false), "it never goes past exit")
	assert.Equal(t, InterruptExit, r.Level())
}

func TestInterrupter_StopNowSkipsTheFinish(t *testing.T) {
	r := newRecordedInterrupter(t)

	require.Equal(t, InterruptStop, r.Request(true))
	assert.ErrorIs(t, r.ctx.Err(), context.Canceled)
	require.Equal(t, InterruptExit, r.Request(true))
	assert.Equal(t, ExitCodeInterrupted, <-r.exits)
}

func TestInterrupter_ExitRestoresTheTerminalFirst(t *testing.T) {
	r := newRecordedInterrupter(t)
	var order []string
	var mu sync.Mutex
	restore := r.takeOver(func(InterruptLevel, string) {}, func() {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, "terminal restored")
	})
	defer restore()
	r.exit = func(code int) {
		mu.Lock()
		order = append(order, "exit")
		mu.Unlock()
		r.exits <- code
	}

	r.Request(true)
	r.Request(false)
	<-r.exits

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"terminal restored", "exit"}, order)
}

// unignoreSIGHUP undoes a SIGHUP ignored by nohup. Reset keeps the runtime's
// ignored mark; Notify clears it.
func unignoreSIGHUP() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP)
	signal.Stop(c)
}

func TestInterrupter_WatchesSignals(t *testing.T) {
	unignoreSIGHUP()
	for name, tc := range map[string]struct {
		sig  syscall.Signal
		want InterruptLevel
	}{
		"SIGINT finishes the step": {syscall.SIGINT, InterruptFinish},
		"SIGHUP finishes the step": {syscall.SIGHUP, InterruptFinish},
		"SIGTERM stops now":        {syscall.SIGTERM, InterruptStop},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecordedInterrupter(t)
			stop := r.Watch()
			defer stop()

			require.NoError(t, syscall.Kill(syscall.Getpid(), tc.sig))

			assert.Eventually(t, func() bool { return r.Level() == tc.want }, time.Second, time.Millisecond)
		})
	}
}

func TestInterrupter_HangupOnlyAsksToFinish(t *testing.T) {
	unignoreSIGHUP()
	r := newRecordedInterrupter(t)
	stop := r.Watch()
	defer stop()

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))
	assert.Eventually(t, func() bool { return r.Level() == InterruptFinish }, time.Second, time.Millisecond)

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, InterruptFinish, r.Level(), "a second hangup does not stop the step")
	assert.NoError(t, r.ctx.Err())
	assert.Len(t, r.told(), 1)

	require.Equal(t, InterruptStop, r.Request(true))
	assert.Equal(t, InterruptStop, r.hangup(), "a hangup never lowers the level")
}

// Under nohup SIGHUP is ignored at start, and must stay ignored.
func TestInterrupter_KeepsAnIgnoredSIGHUP(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	t.Cleanup(unignoreSIGHUP)
	r := newRecordedInterrupter(t)
	stop := r.Watch()
	defer stop()

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, InterruptNone, r.Level())
}
