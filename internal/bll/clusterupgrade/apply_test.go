// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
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
		return automa.NewWorkflowBuilder().WithId("hop-" + from + "-" + to).Steps(stopStep("cilium-precheck"))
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

const unreadAfterHopLine = "cluster could not be read after the hop; its recorded state may predate the hop's changes, " +
	"which the next run may report as out-of-band"

// sequenceChecker returns reads in order, then the last one on every later read.
type sequenceChecker struct {
	reads []state.ClusterState
	calls int
}

func (c *sequenceChecker) RefreshState(context.Context) (state.ClusterState, error) {
	i := min(c.calls, len(c.reads)-1)
	c.calls++
	return c.reads[i], nil
}

// A failed hop whose after-failure read cannot reach the cluster keeps the
// record and says so once, in the log and the summary.
func TestApplyHop_UnreadClusterAfterAFailedHopIsAWarning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stub  func(t *testing.T)
		seed  state.ClusterState
		apply func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error
	}{
		{"charts", func(t *testing.T) { stubChartsApply(t, true) }, v035Cluster(),
			func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error {
				return ApplyChartsHop(context.Background(), src, locks, r.run, v035Refresh)
			}},
		{"structural", func(t *testing.T) { stubStructuralApply(t, true) }, legacyCluster(),
			func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error {
				return ApplyStructuralHop(context.Background(), src, locks, r.run, esoMigrate("0.20.2"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.stub(t)
			unread := tc.seed
			unread.Unobserved = true
			src, dir := liveSources(t, tc.seed)
			seedClusterRecord(t, src, tc.seed)
			src.Cluster = &settlingChecker{first: tc.seed, then: unread}
			r := &fakeRunner{}
			logs := captureHopLogs(t)

			require.Error(t, tc.apply(src, holdLocks(t, dir), r))

			require.Len(t, r.reports, 1)
			assert.Equal(t, 1, strings.Count(r.reports[0].Metadata[models.ReportMetaWarning], unreadAfterHopLine))
			line := hopLogLine(t, logs, "Could not read the live state after the hop; the record kept may predate the hop's changes")
			require.NotNil(t, line)
			assert.Equal(t, "warn", line["level"])
			assert.Equal(t, "cluster", line["component"])
			entries := historyEntries(t, dir)
			require.Len(t, entries, 2, "the seeded record, then the hop")
			assert.Equal(t, state.OutcomeFailed, entries[1].Outcome)
			assert.Empty(t, entries[1].Components)
			assert.False(t, entries[1].NotPersisted, "the record kept is not a failed write")
		})
	}
}

// The cluster read by RecordState can fail just after the wait saw it whole;
// the hop still succeeds and says the record may predate it.
func TestApplyChartsHop_UnreadClusterAtTheRecordIsAWarning(t *testing.T) {
	stubChartsApply(t, false)
	unread := v035Cluster()
	unread.Unobserved = true
	src, dir := liveSources(t, v035Cluster())
	seedClusterRecord(t, src, v035Cluster())
	src.Cluster = &sequenceChecker{reads: []state.ClusterState{v035Cluster(), v035Cluster(), unread}}
	r := &fakeRunner{}

	require.NoError(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh))

	require.Len(t, r.reports, 1)
	assert.True(t, r.reports[0].IsSuccess())
	assert.Equal(t, 1, strings.Count(r.reports[0].Metadata[models.ReportMetaWarning], unreadAfterHopLine))
}

// The Cilium hop's after-failure write records system.yaml only and never
// reads the cluster, so an unreadable cluster adds no line.
func TestApplyCiliumHop_FailedHopDoesNotSayTheClusterWasUnread(t *testing.T) {
	stubCiliumApply(t, true, true)
	unread := v035Cluster()
	unread.Unobserved = true
	src, dir := liveSources(t, v035Cluster())
	src.Cluster = &settlingChecker{first: v035Cluster(), then: unread}
	r := &fakeRunner{}

	require.Error(t, ApplyCiliumHop(context.Background(), src, holdLocks(t, dir), r.run, ciliumPatch()))

	require.Len(t, r.reports, 1)
	assert.NotContains(t, r.reports[0].Metadata[models.ReportMetaWarning], "could not be read after the hop")
}

// The record a run at the target writes can also find the cluster unreadable
// just after its wait; the run says the record may predate the upgrade.
func TestRecordAtTarget_UnreadClusterIsAWarning(t *testing.T) {
	stubHopFinish(t)
	unread := v035Cluster()
	unread.Unobserved = true
	src, _ := liveSources(t, v035Cluster())
	seedClusterRecord(t, src, v035Cluster())
	src.Cluster = &sequenceChecker{reads: []state.ClusterState{v035Cluster(), unread}}
	r := &fakeRunner{}

	require.NoError(t, recordAtTarget(context.Background(), src, r.run))

	require.Len(t, r.reports, 1)
	assert.Equal(t, 1, strings.Count(r.reports[0].Metadata[models.ReportMetaWarning],
		"cluster could not be read after the upgrade; its recorded state may predate the upgrade's changes, "+
			"which the next run may report as out-of-band"))
}

// stopStep ends like a wait that saw a stop request before the hop changed
// anything.
func stopStep(id string) automa.Builder {
	return automa.NewStepBuilder().WithId(id).WithExecute(func(_ context.Context, stp automa.Step) *automa.Report {
		return automa.StepFailureReport(stp.Id(), automa.WithError(
			steps.ErrStoppedBeforeChange.New("stopped on request before the hop")))
	})
}

// A charts or structural hop stopped before it changed anything does not read
// or record the cluster after it; a hop that really failed still does.
func TestApplyHop_AfterFailureRunsOnlyWhenTheHopFailed(t *testing.T) {
	stop := func(id string) *automa.WorkflowBuilder {
		return automa.NewWorkflowBuilder().WithId(id).Steps(stopStep(id + "-hop"))
	}
	for _, tc := range []struct {
		name    string
		stub    func(t *testing.T, fail bool)
		stopped func()
		seed    state.ClusterState
		apply   func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error
	}{
		{"charts", func(t *testing.T, fail bool) { stubChartsApply(t, fail) },
			func() { chartHopWorkflow = func([]steps.ChartBump) *automa.WorkflowBuilder { return stop("charts") } },
			v035Cluster(),
			func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error {
				return ApplyChartsHop(context.Background(), src, locks, r.run, v035Refresh)
			}},
		{"structural", stubStructuralApply,
			func() { externalSecretsMigrateWorkflow = func(string) *automa.WorkflowBuilder { return stop("eso") } },
			legacyCluster(),
			func(src LiveSources, locks *state.HeldLocks, r *fakeRunner) error {
				return ApplyStructuralHop(context.Background(), src, locks, r.run, esoMigrate("0.20.2"))
			}},
	} {
		for _, stopped := range []bool{true, false} {
			name := tc.name + "/failed"
			if stopped {
				name = tc.name + "/stopped"
			}
			t.Run(name, func(t *testing.T) {
				tc.stub(t, !stopped)
				if stopped {
					tc.stopped()
				}
				unread := tc.seed
				unread.Unobserved = true
				src, dir := liveSources(t, tc.seed)
				seedClusterRecord(t, src, tc.seed)
				checker := &settlingChecker{first: tc.seed, then: unread}
				src.Cluster = checker
				r := &fakeRunner{}

				err := tc.apply(src, holdLocks(t, dir), r)

				require.Error(t, err)
				assert.Equal(t, stopped, errorx.IsOfType(err, steps.ErrStoppedBeforeChange), "%v", err)
				require.Len(t, r.reports, 1)
				entries := historyEntries(t, dir)
				require.Len(t, entries, 2, "the seeded record, then the hop")
				assert.Equal(t, state.OutcomeFailed, entries[1].Outcome)
				if stopped {
					assert.Equal(t, 1, checker.calls, "only the read before the hop")
					assert.NotContains(t, r.reports[0].Metadata[models.ReportMetaWarning], unreadAfterHopLine)
					return
				}
				assert.Equal(t, 2, checker.calls, "the read before the hop, then the after-failure read")
				assert.Contains(t, r.reports[0].Metadata[models.ReportMetaWarning], unreadAfterHopLine)
			})
		}
	}
}

// runHop's after-failure write runs on a real failure for every hop kind, on
// a stop before change only for the Kubernetes and Cilium hops, and with a
// ctx that is not cancelled even when the run's ctx is.
func TestRunHop_AfterFailure(t *testing.T) {
	hops := []Hop{v035Refresh, esoMigrate("0.20.2"), kubePatch(), ciliumPatch()}
	for _, tc := range []struct {
		name string
		step func(cancel context.CancelFunc) automa.Builder
		runs map[HopKind]bool
	}{
		{"failed", func(context.CancelFunc) automa.Builder { return noopStep("hop-step", true) },
			map[HopKind]bool{KindCharts: true, KindStructural: true, KindKubernetes: true, KindCilium: true}},
		{"stopped before change", func(context.CancelFunc) automa.Builder { return stopStep("hop-step") },
			map[HopKind]bool{KindKubernetes: true, KindCilium: true}},
		{"cancelled", func(cancel context.CancelFunc) automa.Builder {
			return automa.NewStepBuilder().WithId("hop-step").WithExecute(func(_ context.Context, stp automa.Step) *automa.Report {
				cancel()
				return automa.StepFailureReport(stp.Id(), automa.WithError(errorx.ExternalError.New("cancelled mid-hop")))
			})
		}, map[HopKind]bool{KindCharts: true, KindStructural: true, KindKubernetes: true, KindCilium: true}},
	} {
		for _, hop := range hops {
			t.Run(tc.name+"/"+string(hop.Kind), func(t *testing.T) {
				stubHopFinish(t)
				src, _ := liveSources(t, v035Cluster())
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				var calls int
				var ctxErr error
				afterFailure := recordFunc(func(ctx context.Context) ([]state.ChangedFile, bool, error) {
					calls++
					ctxErr = ctx.Err()
					return nil, false, nil
				})
				wb := automa.NewWorkflowBuilder().WithId("hop").Steps(tc.step(cancel))
				r := &fakeRunner{}

				require.Error(t, runHop(ctx, src, r.run, hop, map[string]string{}, wb, hopRecord(src, nil, nil), afterFailure))

				if !tc.runs[hop.Kind] {
					assert.Zero(t, calls)
					return
				}
				assert.Equal(t, 1, calls)
				assert.NoError(t, ctxErr, "the after-failure write gets a live ctx")
			})
		}
	}
}
