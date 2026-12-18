// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
)

// phaseEvent is one phase notification: its kind, phase id and name.
type phaseEvent struct {
	kind, id, name string
}

// recordPhases captures the phase notifications for the test.
func recordPhases(t *testing.T) *[]phaseEvent {
	t.Helper()
	prev := *notify.As()
	t.Cleanup(func() { notify.SetDefault(&prev) })
	var events []phaseEvent
	add := func(kind string, stp automa.Step, msg string, args []interface{}) {
		require.Equal(t, "%s", msg, "a hop title is never a format string")
		require.Len(t, args, 1)
		events = append(events, phaseEvent{kind, stp.Id(), args[0].(string)})
	}
	notify.SetDefault(&notify.Handler{
		PhaseStart: func(_ context.Context, stp automa.Step, msg string, args ...interface{}) {
			add("start", stp, msg, args)
		},
		PhaseCompletion: func(_ context.Context, stp automa.Step, report *automa.Report, msg string, args ...interface{}) {
			kind := "done"
			if report.Status == automa.StatusSkipped {
				kind = "skipped"
			}
			add(kind, stp, msg, args)
		},
		PhaseFailure: func(_ context.Context, stp automa.Step, _ *automa.Report, msg string, args ...interface{}) {
			add("failed", stp, msg, args)
		},
	})
	return &events
}

func TestRunHop_HopIsOnePhaseNamedByTheHop(t *testing.T) {
	events := recordPhases(t)
	stubCiliumApply(t, false, false)
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}

	require.NoError(t, ApplyCiliumHop(context.Background(), src, holdLocks(t, dir), r.run, ciliumPatch()))

	title := "Upgrade cilium 1.18.1 -> 1.18.16 (patch)"
	assert.Equal(t, []phaseEvent{
		{"start", "hop-1.18.1-1.18.16", title},
		{"done", "hop-1.18.1-1.18.16", title},
	}, *events)
}

func TestRunHop_FailedHopEndsItsPhaseAsFailed(t *testing.T) {
	events := recordPhases(t)
	stubCiliumApply(t, false, true)
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}

	require.Error(t, ApplyCiliumHop(context.Background(), src, holdLocks(t, dir), r.run, ciliumPatch()))

	title := "Upgrade cilium 1.18.1 -> 1.18.16 (patch)"
	assert.Equal(t, []phaseEvent{
		{"start", "hop-1.18.1-1.18.16", title},
		{"failed", "hop-1.18.1-1.18.16", title},
	}, *events)
}

func TestRunHop_HopStoppedBeforeChangeEndsItsPhaseAsSkipped(t *testing.T) {
	events := recordPhases(t)
	stubCiliumApply(t, true, false)
	ciliumHopWorkflow = func(from, to, _ string) *automa.WorkflowBuilder {
		return automa.NewWorkflowBuilder().WithId("hop-" + from + "-" + to).Steps(
			automa.NewStepBuilder().WithId("cilium-precheck").
				WithExecute(func(_ context.Context, stp automa.Step) *automa.Report {
					return automa.StepFailureReport(stp.Id(), automa.WithError(
						steps.ErrStoppedBeforeChange.New("stopped on request while waiting for Cilium")))
				}))
	}
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}

	err := ApplyCiliumHop(context.Background(), src, holdLocks(t, dir), r.run, ciliumPatch())

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, steps.ErrStoppedBeforeChange), "the hop still ends with the stop error: %v", err)
	title := "Upgrade cilium 1.18.1 -> 1.18.16 (patch)"
	assert.Equal(t, []phaseEvent{
		{"start", "hop-1.18.1-1.18.16", title},
		{"skipped", "hop-1.18.1-1.18.16", title},
	}, *events)
}

func TestHopTitle(t *testing.T) {
	for _, tc := range []struct {
		hop  Hop
		want string
	}{
		{kubeHop(StepMinor, "1.33.13", "1.34.13"), "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)"},
		{kubeHop(StepResume, "1.34.13", "1.34.13"), "Upgrade kubernetes 1.34.13 -> 1.34.13 (resume)"},
		{ciliumHop(StepMinor, "1.18.16", "1.19.10"), "Upgrade cilium 1.18.16 -> 1.19.10 (minor)"},
		{Hop{Kind: KindStructural, Step: StepReplace, Component: "node-exporter", From: "bitnami", To: "4.52.0"},
			"Upgrade node-exporter bitnami -> 4.52.0 (replace)"},
		{Hop{Kind: KindCharts, Step: StepRefresh, Charts: []ChartBump{
			{Chart: "metallb", From: "0.15.2", To: "0.15.3"},
			{Chart: "metrics-server", From: "3.12.2", To: "3.13.0"},
		}}, "Upgrade 2 charts (refresh)"},
		{Hop{Kind: KindCharts, Step: StepCoupled, Kubernetes: "1.35", Charts: []ChartBump{
			{Chart: "metallb", From: "0.15.2", To: "0.15.3"},
		}}, "Upgrade chart metallb 0.15.2 -> 0.15.3 (coupled)"},
	} {
		assert.Equal(t, tc.want, hopTitle(tc.hop))
	}
}
