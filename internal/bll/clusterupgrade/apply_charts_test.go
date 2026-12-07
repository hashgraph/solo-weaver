// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
	k8sversion "k8s.io/apimachinery/pkg/version"

	"github.com/hashgraph/solo-weaver/internal/reality"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

func refreshHop(bumps ...ChartBump) Hop { return chartsHop(StepRefresh, bumps...) }

func TestChartsHopChecks_Pass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape rsl.ClusterShape
		hop   Hop
		n     int
	}{
		{"refresh", clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.4.0"), withChart("metrics-server", "3.13.0")),
			refreshHop(bump("alloy", "1.4.0", "1.13.1"), bump("metrics-server", "3.13.0", "3.14.0")), 6},
		{"refresh that stopped part way", clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.13.1"), withChart("metrics-server", "3.13.0")),
			refreshHop(bump("alloy", "1.4.0", "1.13.1"), bump("metrics-server", "3.13.0", "3.14.0")), 6},
		{"coupled before the next minor", clusterShape("1.35.10", "1.20.2", withChart("metallb", "0.15.2")),
			coupledHop("1.36", bump("metallb", "0.15.2", "0.16.1")), 7},
		{"coupled for the current minor", clusterShape("1.36.5", "1.20.2", withChart("metallb", "0.15.2")),
			coupledHop("1.36", bump("metallb", "0.15.2", "0.16.1")), 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, err := ChartsHopChecks(tc.shape, fixtureMatrix(), tc.hop)
			require.NoError(t, err)
			assert.Empty(t, checks.Failed())
			assert.NoError(t, checks.Err())
			assert.Len(t, checks, tc.n)
		})
	}
}

func TestChartsHopChecks_Fail(t *testing.T) {
	unread := clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.4.0"))
	unread.Observed = false
	nodes := clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.4.0"))
	nodes.Kubernetes.NodeCount, nodes.Kubernetes.UnexpectedNodes = 2, true
	alloyRefresh := refreshHop(bump("alloy", "1.4.0", "1.13.1"))

	for _, tc := range []struct {
		name  string
		shape rsl.ClusterShape
		hop   Hop
		check string
	}{
		{"cluster not read", unread, alloyRefresh, "the cluster was read"},
		{"more nodes", nodes, alloyRefresh, "one node"},
		{"chart at another version", clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.3.0")), alloyRefresh, "every chart is where the hop starts"},
		{"chart under a legacy identity", clusterShape("1.36.5", "1.20.2", withLegacy("alloy", "1.4.0")), alloyRefresh, "every chart is where the hop starts"},
		{"chart not installed", clusterShape("1.36.5", "1.20.2"), alloyRefresh, "every chart is where the hop starts"},
		{"refresh target not the default", clusterShape("1.36.5", "1.20.2", withChart("metallb", "0.15.2")),
			refreshHop(bump("metallb", "0.15.2", "0.15.3")), "every target is the catalog's"},
		{"coupled target not the minimum", clusterShape("1.34.13", "1.20.2", withChart("metallb", "0.15.2")),
			coupledHop("1.35", bump("metallb", "0.15.2", "0.16.1")), "every target is the catalog's"},
		{"chart this binary does not upgrade", clusterShape("1.36.5", "1.20.2"),
			refreshHop(bump("cilium", "1.18.1", "1.20.2")), "every chart can be upgraded"},
		{"coupled for a minor two away", clusterShape("1.34.13", "1.20.2", withChart("metallb", "0.15.2")),
			coupledHop("1.36", bump("metallb", "0.15.2", "0.16.1")), "the hop is for this cluster's Kubernetes"},
		{"release not deployed", clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.4.0"), withStatus("alloy", release.StatusFailed)),
			alloyRefresh, "every release is deployed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, err := ChartsHopChecks(tc.shape, fixtureMatrix(), tc.hop)
			require.NoError(t, err)
			failed := checks.Failed()
			require.NotEmpty(t, failed)
			names := make([]string, len(failed))
			for i, c := range failed {
				names[i] = c.Name
				assert.NotEmpty(t, c.Detail)
			}
			assert.Contains(t, names, tc.check)
			err = checks.Err()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.check)
		})
	}
}

// Each way a chart is not at the hop's start says so plainly.
func TestChartsHopChecks_StartDetails(t *testing.T) {
	alloyRefresh := refreshHop(bump("alloy", "1.4.0", "1.13.1"))
	for detail, shape := range map[string]rsl.ClusterShape{
		"alloy is not installed":                                  clusterShape("1.36.5", "1.20.2"),
		"alloy runs \"1.4.0\" under another chart (legacy alloy)": clusterShape("1.36.5", "1.20.2", withLegacy("alloy", "1.4.0")),
		"alloy runs \"1.3.0\", the hop starts at 1.4.0":           clusterShape("1.36.5", "1.20.2", withChart("alloy", "1.3.0")),
	} {
		checks, err := ChartsHopChecks(shape, fixtureMatrix(), alloyRefresh)
		require.NoError(t, err)
		assert.Contains(t, checks.Err().Error(), detail)
	}
}

func TestChartsHopChecks_RejectsOtherHops(t *testing.T) {
	for _, hop := range []Hop{
		ciliumHop(StepPatch, "1.18.1", "1.18.16"),
		{Kind: KindCharts, Step: StepPatch, Charts: []ChartBump{bump("alloy", "1.4.0", "1.13.1")}},
		refreshHop(),
		refreshHop(bump("alloy", "1.4.0", "1.13.1"), bump("alloy", "1.4.0", "1.13.1")),
		refreshHop(bump("alloy", "1.4", "1.13.1")),
		refreshHop(bump("alloy", "1.4.0", "latest")),
		refreshHop(bump("alloy", "1.13.1", "1.4.0")),
		refreshHop(bump("alloy", "1.13.1", "1.13.1")),
		{Kind: KindCharts, Step: StepRefresh, Kubernetes: "1.36", Charts: []ChartBump{bump("alloy", "1.4.0", "1.13.1")}},
		coupledHop("", bump("metallb", "0.15.2", "0.16.1")),
		coupledHop("1.36.5", bump("metallb", "0.15.2", "0.16.1")),
	} {
		_, err := ChartsHopChecks(clusterShape("1.36.5", "1.20.2"), fixtureMatrix(), hop)
		require.Error(t, err)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), err.Error())
		reason, _ := errx.ReasonOf(err)
		assert.Equal(t, reasons.Internal, reason)
	}
}

func TestChartsHopChecks_InvalidMatrix(t *testing.T) {
	_, err := ChartsHopChecks(clusterShape("1.36.5", "1.20.2"), Matrix{}, refreshHop(bump("alloy", "1.4.0", "1.13.1")))
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), err.Error())
}

// stubChartsApply records the bumps each hop workflow is built with; the
// hop's step fails when fail is set.
func stubChartsApply(t *testing.T, fail bool) *[][]steps.ChartBump {
	t.Helper()
	stubHopFinish(t)
	orig := chartHopWorkflow
	t.Cleanup(func() { chartHopWorkflow = orig })
	var built [][]steps.ChartBump
	chartHopWorkflow = func(bumps []steps.ChartBump) *automa.WorkflowBuilder {
		built = append(built, bumps)
		return automa.NewWorkflowBuilder().WithId("charts").Steps(noopStep("charts-hop", fail))
	}
	return &built
}

var v035Refresh = refreshHop(bump("metallb", "0.15.2", "0.16.1"), bump("metrics-server", "3.13.0", "3.14.0"))

func TestApplyChartsHop_RunsTheHopAndRecords(t *testing.T) {
	built := stubChartsApply(t, false)
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}

	require.NoError(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh))

	assert.Equal(t, []string{"charts"}, r.ran())
	assert.Equal(t, []string{"charts-hop", NodesReadyStepID, steps.WaitClusterReadableStepID, steps.RecordStateStepID}, r.stepIDs(t))
	assert.Equal(t, [][]steps.ChartBump{{{Chart: "metallb", From: "0.15.2", To: "0.16.1"}, {Chart: "metrics-server", From: "3.13.0", To: "3.14.0"}}}, *built)
	assert.Contains(t, readStateFile(t, dir, "cluster.yaml"), "releases:")
	entries := historyEntries(t, dir)
	require.Len(t, entries, 1)
	assert.Equal(t, state.OutcomeSucceeded, entries[0].Outcome)
	assert.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, entries[0].Components)
	history := readStateFile(t, dir, "action_history.yaml")
	assert.Contains(t, history, "component: charts")
	assert.Contains(t, history, "metallb=0.15.2->0.16.1,metrics-server=3.13.0->3.14.0")
	assert.NotContains(t, history, "kubernetes:")
}

func TestApplyChartsHop_CoupledRecordsItsMinor(t *testing.T) {
	stubChartsApply(t, false)
	cs := v035Cluster()
	cs.ServerVersion = k8sversion.Info{GitVersion: "v1.35.10"}
	cs.KubeletVersion = "1.35.10"
	cs.CiliumAgentVersion = "1.20.2"
	cs.Releases["cilium"] = deployed("cilium", "1.20.2")
	src, dir := liveSources(t, cs)
	r := &fakeRunner{}

	require.NoError(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, coupledHop("1.36", bump("metallb", "0.15.2", "0.16.1"))))

	history := readStateFile(t, dir, "action_history.yaml")
	assert.Contains(t, history, "kubernetes: \"1.36\"")
	assert.Contains(t, history, "step: coupled")
}

func TestApplyChartsHop_DoneHopDoesNothing(t *testing.T) {
	built := stubChartsApply(t, false)
	cs := v035Cluster()
	cs.Releases["metallb"] = deployed("metallb", "0.16.1")
	cs.Releases["metrics-server"] = deployed("metrics-server", "3.14.0")
	src, dir := liveSources(t, cs)
	r := &fakeRunner{}

	require.NoError(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh))

	assert.Empty(t, r.ran())
	assert.Empty(t, *built)
	assert.Empty(t, stateFiles(t, dir))
}

// A release at the target whose last Helm revision failed is not done.
func TestApplyChartsHop_FailedReleaseAtTheTargetIsNotDone(t *testing.T) {
	built := stubChartsApply(t, false)
	cs := v035Cluster()
	failed := deployed("metallb", "0.16.1")
	failed.Status = release.StatusFailed
	cs.Releases["metallb"] = failed
	cs.Releases["metrics-server"] = deployed("metrics-server", "3.14.0")
	src, dir := liveSources(t, cs)
	r := &fakeRunner{}

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "every release is deployed")
	assert.Empty(t, *built)
}

func TestApplyChartsHop_FailedCheckChangesNothing(t *testing.T) {
	stubChartsApply(t, false)
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, refreshHop(bump("metallb", "0.14.0", "0.16.1")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "every chart is where the hop starts")
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Empty(t, r.ran())
	assert.Empty(t, stateFiles(t, dir))
}

// A charts hop that fails after it moved a chart records the cluster as read
// after the failure, so the next Alloy or External Secrets command does not
// report the move as out-of-band.
func TestApplyChartsHop_FailedHopRecordsTheCluster(t *testing.T) {
	stubChartsApply(t, true)
	before, after := v035Cluster(), v035Cluster()
	moved := deployed("metallb", "0.16.1")
	moved.Status = release.StatusFailed
	after.Releases["metallb"] = moved
	src, dir := liveSources(t, before)
	seedClusterRecord(t, src, before)
	src.Cluster = &settlingChecker{first: before, then: after}
	r := &fakeRunner{}
	logs := captureHopLogs(t)

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "charts-hop failed")
	assert.Equal(t, moved, recordedRelease(t, src, "metallb"))
	entries := historyEntries(t, dir)
	require.Len(t, entries, 2, "the seeded record, then the hop")
	hop := entries[1]
	assert.Equal(t, state.OutcomeFailed, hop.Outcome)
	assert.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, hop.Components)
	assert.False(t, hop.NotPersisted)
	assert.True(t, strings.Contains(readStateFile(t, dir, "action_history.yaml"), "component: charts"))
	recordedLine := hopLogLine(t, logs, "Recorded what the failed hop changed")
	require.NotNil(t, recordedLine)
	assert.Equal(t, "info", recordedLine["level"])
	assert.Equal(t, "charts", recordedLine["component"])
}

// A record that cannot be written after a failed hop is a warning; the hop's
// own failure stays the error.
func TestApplyChartsHop_UnrecordedClusterAfterAFailureIsAWarning(t *testing.T) {
	stubChartsApply(t, true)
	src, dir := liveSources(t, v035Cluster())
	src.State = failingPersist{src.State}
	r := &fakeRunner{}

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "charts-hop failed")
	require.NotEmpty(t, r.reports)
	assert.Contains(t, r.reports[0].Metadata[models.ReportMetaWarning], "What the failed hop changed was not recorded: disk full")
	entries := historyEntries(t, dir)
	require.Len(t, entries, 1)
	assert.Equal(t, state.OutcomeFailed, entries[0].Outcome)
	assert.True(t, entries[0].NotPersisted)
}

// A record written but not synced after a failed hop is a warning that says it
// landed, as RecordState: the entry is not marked NotPersisted.
func TestApplyChartsHop_UnsyncedRecordAfterAFailedHopIsAWarning(t *testing.T) {
	stubChartsApply(t, true)
	src, dir := liveSources(t, v035Cluster())
	src.State = unsyncedPersist{src.State}
	r := &fakeRunner{}

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "charts-hop failed")
	require.NotEmpty(t, r.reports)
	warnings := r.reports[0].Metadata[models.ReportMetaWarning]
	assert.Contains(t, warnings, "What the failed hop changed was recorded but not synced to disk")
	assert.NotContains(t, warnings, "was not recorded")
	entries := historyEntries(t, dir)
	require.Len(t, entries, 1)
	assert.Equal(t, state.OutcomeFailed, entries[0].Outcome)
	assert.False(t, entries[0].NotPersisted, "the file landed")
}

// unsyncedPersist is a state manager whose Persist writes the files but fails
// to sync them.
type unsyncedPersist struct{ state.Manager }

func (u unsyncedPersist) Set(s state.State) state.Writer {
	u.Manager.Set(s)
	return u
}

func (u unsyncedPersist) Persist(ids ...state.ComponentID) ([]state.ChangedFile, error) {
	files, err := u.Manager.Persist(ids...)
	if err != nil {
		return files, err
	}
	return files, fsx.FileSyncError.Wrap(errors.New("input/output error"), "failed to sync")
}

// The resolver plans from live charts, so the record a failed charts hop
// leaves does not change the next plan.
func TestApplyChartsHop_FailedHopRecordDoesNotChangeThePlan(t *testing.T) {
	stubChartsApply(t, true)
	before, after := v035Cluster(), v035Cluster()
	after.Releases["metallb"] = deployed("metallb", "0.16.1") // moved; metrics-server not yet
	unrecorded, _ := liveSources(t, after)
	seedClusterRecord(t, unrecorded, before)
	want, err := PlanLive(context.Background(), unrecorded, Options{})
	require.NoError(t, err)
	src, dir := liveSources(t, before)
	seedClusterRecord(t, src, before)
	src.Cluster = &settlingChecker{first: before, then: after}
	r := &fakeRunner{}
	require.Error(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh))
	src.Cluster = fakeChecker[state.ClusterState]{value: after}

	got, err := PlanLive(context.Background(), src, Options{})

	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func seedClusterRecord(t *testing.T, src LiveSources, cs state.ClusterState) {
	t.Helper()
	st := src.State.State()
	st.ClusterState = cs
	require.NoError(t, src.State.Set(st).Commit(state.ActionHistory{}, state.ComponentCluster))
}

func recordedRelease(t *testing.T, src LiveSources, key string) state.HelmReleaseInfo {
	t.Helper()
	require.NoError(t, src.State.Refresh())
	return src.State.State().ClusterState.Releases[key]
}

// hopLogLine returns the captured JSON log line whose message is msg, or nil.
func hopLogLine(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m), "not JSON: %q", l)
		if m["message"] == msg {
			return m
		}
	}
	return nil
}

// captureHopLogs sends logx to a buffer at INFO level for the test.
func captureHopLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(origLevel) })
	buf := new(bytes.Buffer)
	origLogger := *logx.As()
	logx.SetLogger(zerolog.New(buf))
	t.Cleanup(func() { logx.SetLogger(origLogger) })
	return buf
}

func TestApplyChartsHop_RecordFailureIsAWarning(t *testing.T) {
	stubChartsApply(t, false)
	src, dir := liveSources(t, v035Cluster())
	src.State = failingPersist{src.State}
	r := &fakeRunner{}

	require.NoError(t, ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh))

	entries := historyEntries(t, dir)
	require.Len(t, entries, 1)
	assert.Equal(t, state.OutcomeSucceeded, entries[0].Outcome)
	assert.True(t, entries[0].NotPersisted)
}

func TestApplyChartsHop_RefusesLocksThatDoNotCoverIt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		locks func(t *testing.T, dir string) *state.HeldLocks
	}{
		{"no locks", func(*testing.T, string) *state.HeldLocks { return nil }},
		{"only the system lock", func(t *testing.T, dir string) *state.HeldLocks {
			l, err := state.AcquireHeldLocks(dir, []state.ComponentID{state.ComponentSystem}, 0)
			require.NoError(t, err)
			t.Cleanup(l.Release)
			return l
		}},
		{"locks in another directory", func(t *testing.T, _ string) *state.HeldLocks { return holdLocks(t, t.TempDir()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubChartsApply(t, false)
			src, dir := liveSources(t, v035Cluster())
			r := &fakeRunner{}

			err := ApplyChartsHop(context.Background(), src, tc.locks(t, dir), r.run, v035Refresh)

			require.Error(t, err)
			reason, _ := errx.ReasonOf(err)
			assert.Equal(t, reasons.Internal, reason)
			assert.Empty(t, r.ran(), "no workflow may run without the locks")
			assert.Empty(t, historyEntries(t, dir))
		})
	}
}

func TestApplyChartsHop_UnreachableClusterIsRefused(t *testing.T) {
	stubChartsApply(t, false)
	src, dir := liveSources(t, v035Cluster())
	src.Probe = probeReturns(reality.Unobservable)
	r := &fakeRunner{}

	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), r.run, v035Refresh)

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Empty(t, r.ran())
	assert.Empty(t, historyEntries(t, dir))
}

func TestApplyChartsHop_NeedsARunner(t *testing.T) {
	src, dir := liveSources(t, v035Cluster())
	err := ApplyChartsHop(context.Background(), src, holdLocks(t, dir), nil, v035Refresh)
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument))
}
