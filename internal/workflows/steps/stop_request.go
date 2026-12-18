// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"

	"github.com/joomcode/errorx"
)

// ErrStoppedBeforeChange is the error of a step that ended on a stop request
// before its hop changed the cluster.
var ErrStoppedBeforeChange = errorx.RejectedOperation.NewSubtype("stopped_before_change")

type stopRequestKey struct{}

// WithStopRequest gives the steps run with ctx the run's stop request: the
// operator's first Ctrl-C, which lets a running hop finish. A step that has
// changed nothing yet may end on it. Ctrl-C level 2 cancels ctx instead. A nil
// stopping leaves ctx as it is.
func WithStopRequest(ctx context.Context, stopping func() bool) context.Context {
	if stopping == nil {
		return ctx
	}
	return context.WithValue(ctx, stopRequestKey{}, stopping)
}

// StopRequested reports whether the run's operator asked it to stop.
func StopRequested(ctx context.Context) bool {
	stopping, _ := ctx.Value(stopRequestKey{}).(func() bool)
	return stopping != nil && stopping()
}
