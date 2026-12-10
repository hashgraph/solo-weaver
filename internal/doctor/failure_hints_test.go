// SPDX-License-Identifier: Apache-2.0

package doctor

import (
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func failedWorkflow(leaf *automa.Report) *automa.Report {
	return &automa.Report{Id: "wf", Status: automa.StatusFailed,
		Error: errorx.IllegalState.New("workflow failed"),
		StepReports: []*automa.Report{
			{Id: "ok", Status: automa.StatusSuccess},
			{Id: "inner", Status: automa.StatusFailed, Error: errorx.IllegalState.New("inner failed"),
				StepReports: []*automa.Report{leaf}},
		}}
}

func TestAddFailureHints_AppendsToTheDeepestFailure(t *testing.T) {
	leaf := &automa.Report{Id: "leaf", Status: automa.StatusFailed,
		Error: errx.Decorate(errorx.IllegalState.New("leaf failed"), reasons.PreconditionNotMet, "own hint")}
	r := failedWorkflow(leaf)

	AddFailureHints(r, "first", "second")

	err := DeepestFailureError(r)
	assert.Contains(t, err.Error(), "leaf failed")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"own hint", "first", "second"}, hints)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	_, innerHas := errx.Hints(r.StepReports[1].Error)
	assert.False(t, innerHas, "only the deepest failure gets the hints")
}

func TestAddFailureHints_SkipsHintsTheErrorHas(t *testing.T) {
	leaf := &automa.Report{Id: "leaf", Status: automa.StatusFailed,
		Error: errx.Decorate(errorx.IllegalState.New("leaf failed"), reasons.PreconditionNotMet, "same", "own")}

	AddFailureHints(failedWorkflow(leaf), "same", "new", "new")

	hints, _ := errx.Hints(leaf.Error)
	assert.Equal(t, []string{"same", "own", "new"}, hints)
}

func TestAddFailureHints_FailedStepWithoutError(t *testing.T) {
	leaf := &automa.Report{Id: "leaf", Status: automa.StatusFailed}
	r := failedWorkflow(leaf)

	AddFailureHints(r, "hint")

	require.Error(t, leaf.Error)
	assert.Contains(t, leaf.Error.Error(), `step "leaf" failed`)
	hints, _ := errx.Hints(leaf.Error)
	assert.Equal(t, []string{"hint"}, hints)
}

func TestAddFailureHints_NothingToAddTo(t *testing.T) {
	assert.NotPanics(t, func() { AddFailureHints(nil, "hint") })

	ok := &automa.Report{Id: "wf", Status: automa.StatusSuccess,
		StepReports: []*automa.Report{{Id: "ok", Status: automa.StatusSuccess}}}
	AddFailureHints(ok, "hint")
	assert.NoError(t, ok.StepReports[0].Error)

	leaf := &automa.Report{Id: "leaf", Status: automa.StatusFailed, Error: errorx.IllegalState.New("leaf failed")}
	AddFailureHints(failedWorkflow(leaf))
	_, has := errx.Hints(leaf.Error)
	assert.False(t, has, "no hints, no change")
}
