// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// waitOutcome is how a waitUntil ended.
type waitOutcome int

const (
	// waitReady: the check passed.
	waitReady waitOutcome = iota
	// waitTimedOut: the check still failed when the time ran out.
	waitTimedOut
	// waitCancelled: ctx was cancelled (Ctrl-C level 2).
	waitCancelled
	// waitStopRequested: the operator asked the run to stop (Ctrl-C level 1)
	// and the step had changed nothing yet.
	waitStopRequested
	// waitFailed: the check returned an error, or the spec is invalid.
	waitFailed
)

var (
	// waitLogInterval is how often a wait writes its progress to the log.
	waitLogInterval = 30 * time.Second
	// waitCheckTimeout bounds one check, so an API server that never answers
	// cannot hold a wait past its timeout or a stop request.
	waitCheckTimeout = 30 * time.Second
)

// waitSpec says what a step waits for and for how long.
type waitSpec struct {
	what     string // shown as "waiting for <what>: <why not yet>"
	timeout  time.Duration
	interval time.Duration
	// beforeChange: the step has changed nothing yet, so a stop request ends
	// the wait.
	beforeChange bool
}

// waitUntil calls check every interval until it returns "", for up to
// timeout. check gets a context bounded by waitCheckTimeout and returns why it
// is not ready yet, or an error that ends the wait at once and is returned as
// it is. While it waits, the reason and the time waited show on the step's
// TUI line.
func waitUntil(ctx context.Context, stp automa.Step, spec waitSpec, check func(context.Context) (string, error)) (waitOutcome, error) {
	if spec.what == "" || spec.timeout <= 0 || spec.interval <= 0 || check == nil {
		return waitFailed, errx.Decorate(
			errorx.IllegalArgument.New("a wait needs a subject, a positive timeout and interval, and a check"), reasons.Internal)
	}
	start := time.Now()
	lastLog := start
	for {
		why, err := boundedCheck(ctx, check)
		if err != nil {
			return waitFailed, err
		}
		if why == "" {
			return waitReady, nil
		}
		waited := time.Since(start)
		if waited >= spec.timeout {
			return waitTimedOut, nil
		}
		if spec.beforeChange && StopRequested(ctx) {
			return waitStopRequested, nil
		}
		msg := fmt.Sprintf("waiting for %s: %s (%s of %s)", spec.what, why, waited.Round(time.Second), spec.timeout)
		notify.As().StepDetail(ctx, stp, "%s", msg)
		if time.Since(lastLog) >= waitLogInterval {
			lastLog = time.Now()
			logx.As().Info().Str("step_id", stp.Id()).Msg("Still " + msg)
		}
		select {
		case <-ctx.Done():
			return waitCancelled, nil
		case <-time.After(spec.interval):
		}
		// A stop that came during the sleep must end the wait before the next
		// check finds the cluster ready and lets the step change it.
		if spec.beforeChange && StopRequested(ctx) {
			return waitStopRequested, nil
		}
	}
}

func boundedCheck(ctx context.Context, check func(context.Context) (string, error)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, waitCheckTimeout)
	defer cancel()
	return check(ctx)
}

// doneWithin runs done with ctx bounded by waitCheckTimeout.
func doneWithin(ctx context.Context, done func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, waitCheckTimeout)
	defer cancel()
	return done(ctx)
}

// waitEnd is how a step words a wait that did not end ready. Each failure
// has reason PreconditionNotMet.
type waitEnd struct {
	stopped        string // the message for a stop request
	cancelled      string // the message around ctx.Err()
	cancelledHints []string
	timedOut       error
	timedOutHints  []string
}

// report is the failure report for a wait that ended with outcome; err is
// the error waitUntil returned.
func (e waitEnd) report(ctx context.Context, stp automa.Step, outcome waitOutcome, err error) *automa.Report {
	switch outcome {
	case waitFailed:
	case waitStopRequested:
		err = errx.Decorate(ErrStoppedBeforeChange.New("%s", e.stopped), reasons.PreconditionNotMet,
			"Run the command again to continue the upgrade")
	case waitCancelled:
		err = errx.Decorate(errorx.IllegalState.Wrap(ctx.Err(), "%s", e.cancelled), reasons.PreconditionNotMet, e.cancelledHints...)
	case waitTimedOut:
		err = errx.Decorate(e.timedOut, reasons.PreconditionNotMet, e.timedOutHints...)
	default:
		err = errx.Decorate(errorx.IllegalState.New("a wait that ended %d is not a failure", outcome), reasons.Internal)
	}
	return automa.FailureReport(stp, automa.WithError(err))
}

// readFailed is the wait reason for a read that failed. It is never "",
// which a wait takes for ready.
func readFailed(err error) string {
	if msg := doctor.OperatorMessage(err); msg != "" {
		return msg
	}
	return "the read failed"
}
