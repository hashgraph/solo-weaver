// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
)

// InterruptLevel is how far the operator has asked a run to stop. Each Ctrl-C
// or signal moves it up one level; it never goes down.
type InterruptLevel int

const (
	InterruptNone InterruptLevel = iota
	// InterruptFinish lets the current step finish and starts no other.
	InterruptFinish
	// InterruptStop cancels the run's context. Failure handlers still run.
	InterruptStop
	// InterruptExit exits at once, after restoring the terminal.
	InterruptExit
)

// ExitCodeInterrupted is the exit code of a run that exits on InterruptExit.
const ExitCodeInterrupted = 130

// Interrupter turns Ctrl-C presses and signals into interrupt levels. Only a
// command that can finish its current step safely installs one; other
// commands keep the default handling.
type Interrupter struct {
	cancel   context.CancelFunc
	messages map[InterruptLevel]string
	exit     func(code int)

	mu         sync.Mutex
	level      InterruptLevel
	notify     func(level InterruptLevel, msg string)
	beforeExit func()
}

type interrupterKey struct{}

// NewInterrupter returns an Interrupter and a context it cancels at
// InterruptStop. messages holds what the operator is told at each level, and
// must have one for each of InterruptFinish, InterruptStop and InterruptExit.
func NewInterrupter(ctx context.Context, messages map[InterruptLevel]string) (context.Context, *Interrupter, error) {
	for _, l := range []InterruptLevel{InterruptFinish, InterruptStop, InterruptExit} {
		if messages[l] == "" {
			return ctx, nil, errorx.IllegalArgument.New("no message for interrupt level %d", l)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	i := &Interrupter{cancel: cancel, messages: messages, exit: os.Exit, notify: printLevel}
	return context.WithValue(ctx, interrupterKey{}, i), i, nil
}

// InterrupterFrom returns the Interrupter in ctx, or nil.
func InterrupterFrom(ctx context.Context) *Interrupter {
	i, _ := ctx.Value(interrupterKey{}).(*Interrupter)
	return i
}

// Level returns the current level.
func (i *Interrupter) Level() InterruptLevel {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.level
}

// Stopping reports whether a stop was asked for, at any level.
func (i *Interrupter) Stopping() bool { return i.Level() >= InterruptFinish }

// Request moves up one level, or with stopNow to at least InterruptStop, and
// returns the new level. It is safe to call from the TUI's event loop: the
// operator is told and the process exits from other goroutines.
func (i *Interrupter) Request(stopNow bool) InterruptLevel {
	i.mu.Lock()
	next := i.level + 1
	if stopNow && next < InterruptStop {
		next = InterruptStop
	}
	if next > InterruptExit {
		i.mu.Unlock()
		return InterruptExit
	}
	i.level = next
	notify, beforeExit := i.notify, i.beforeExit
	i.mu.Unlock()

	msg := i.messages[next]
	logx.As().Warn().Int("level", int(next)).Msg("Interrupted: " + msg)
	if next >= InterruptStop {
		i.cancel()
	}
	if next == InterruptExit {
		go func() {
			if beforeExit != nil {
				beforeExit()
			}
			printLevel(next, msg)
			i.exit(ExitCodeInterrupted)
		}()
		return next
	}
	// Messages can arrive out of order; the level says which is the latest.
	go notify(next, msg)
	return next
}

// takeOver routes the operator's messages to notify and runs beforeExit
// before an InterruptExit, until the returned function restores the defaults.
// The TUI uses it while it owns the terminal.
func (i *Interrupter) takeOver(notify func(level InterruptLevel, msg string), beforeExit func()) (restore func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.notify, i.beforeExit = notify, beforeExit
	return func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.notify, i.beforeExit = printLevel, nil
	}
}

// Watch turns SIGINT and SIGHUP into Request(false) and SIGTERM into
// Request(true) until the returned function is called. SIGHUP is not watched
// when it was ignored at start, so nohup keeps working.
func (i *Interrupter) Watch() (stop func()) {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-ch:
				i.Request(s == syscall.SIGTERM)
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
		})
	}
}

func printLevel(_ InterruptLevel, msg string) { _, _ = fmt.Fprintln(os.Stderr, msg) }
