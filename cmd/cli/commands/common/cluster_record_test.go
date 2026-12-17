// SPDX-License-Identifier: Apache-2.0

package common

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/bll/clusterupgrade"
	"github.com/hashgraph/solo-weaver/internal/reality"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
)

type clusterFunc func() (state.ClusterState, error)

func (f clusterFunc) RefreshState(context.Context) (state.ClusterState, error) { return f() }

var liveAlloy = map[string]state.HelmReleaseInfo{
	"alloy": {Name: "grafana-alloy", Namespace: "grafana-alloy", ChartVersion: "1.13.1", Status: release.StatusDeployed},
}

// useCluster makes the recorder read a cluster whose releases are releases,
// or whose read fails with err.
func useCluster(t *testing.T, releases map[string]state.HelmReleaseInfo, err error) {
	t.Helper()
	orig := newClusterChecker
	t.Cleanup(func() { newClusterChecker = orig })
	newClusterChecker = func(state.Manager) reality.Checker[state.ClusterState] {
		return clusterFunc(func() (state.ClusterState, error) {
			return state.ClusterState{Created: true, Releases: releases}, err
		})
	}
}

func newRecordingManager(t *testing.T) (state.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	sm, err := state.NewStateManager(state.WithStateFile(filepath.Join(dir, state.StateFileName)))
	require.NoError(t, err)
	return sm, dir
}

func oneStepWorkflow(fails bool) *automa.WorkflowBuilder {
	return workflowWith(fails, automa.StopOnError, nil)
}

// workflowWith is a one-step chart install in mode. rolledBack, when set, is
// told whether the step was rolled back.
func workflowWith(fails bool, mode automa.TypeMode, rolledBack *bool) *automa.WorkflowBuilder {
	step := automa.NewStepBuilder().WithId("install-chart").
		WithExecute(func(context.Context, automa.Step) *automa.Report {
			if fails {
				return automa.StepFailureReport("install-chart", automa.WithError(errors.New("helm install failed")))
			}
			return automa.StepSuccessReport("install-chart")
		}).
		WithRollback(func(context.Context, automa.Step) *automa.Report {
			if rolledBack != nil {
				*rolledBack = true
			}
			return automa.StepSuccessReport("install-chart", automa.WithActionType(automa.ActionRollback))
		})
	return automa.NewWorkflowBuilder().WithId("install").WithExecutionMode(mode).Steps(step)
}

var alloyIntent = models.Intent{Action: models.ActionInstall, Target: models.TargetAlloy}

func loadClusterRecord(t *testing.T, dir string) state.ClusterState {
	t.Helper()
	sm, err := state.NewStateManager(state.WithStateFile(filepath.Join(dir, state.StateFileName)))
	require.NoError(t, err)
	require.NoError(t, sm.Refresh())
	return sm.State().ClusterState
}

func lastEntry(t *testing.T, dir string) state.ActionHistory {
	t.Helper()
	entries, err := state.ReadActionHistory(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	return entries[0]
}

func hasStep(report *automa.Report, id string) bool {
	for _, sr := range report.StepReports {
		if sr.Id == id {
			return true
		}
	}
	return false
}

// A successful run records the cluster in its RecordState step, and one entry
// naming the cluster file.
func TestRunRecordingCluster_SuccessRecordsTheCluster(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, dir := newRecordingManager(t)

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.True(t, hasStep(report, steps.RecordStateStepID))
	require.Equal(t, liveAlloy, loadClusterRecord(t, dir).Releases)
	entry := lastEntry(t, dir)
	require.Equal(t, state.OutcomeSucceeded, entry.Outcome)
	require.Equal(t, models.TargetAlloy, entry.Intent.Target)
	require.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, entry.Components)
	require.Empty(t, ui.CollectWarnings(report))
}

var esoUninstall = models.Intent{Action: models.ActionUninstall, Target: models.TargetESO}

// An uninstall records the cluster as it now is: a release it removed has no
// key, and the other recorded releases stay. Its own removal is not reported.
func TestRunRecordingCluster_UninstallDropsTheRemovedRelease(t *testing.T) {
	sm, dir := newRecordingManager(t)
	recorded := map[string]state.HelmReleaseInfo{"alloy": liveAlloy["alloy"], "external-secrets": esoRelease}
	seedClusterRecord(t, sm, recorded)
	useClusterReads(t, liveRead(recorded), liveRead(liveAlloy))

	report, err := runRecordingCluster(context.Background(), sm, esoUninstall,
		map[string]any{"namespace": "external-secrets"}, oneStepWorkflow(false))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.Equal(t, liveAlloy, loadClusterRecord(t, dir).Releases)
	entries, err := state.ReadActionHistory(dir)
	require.NoError(t, err)
	entry := entries[len(entries)-1]
	require.Equal(t, esoUninstall, entry.Intent)
	require.Equal(t, state.OutcomeSucceeded, entry.Outcome)
	require.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, entry.Components)
	require.Empty(t, entry.OwnedDrift)
	require.Empty(t, ui.CollectWarnings(report))
}

// A failed run records the cluster once in every execution mode: after the
// workflow when it stopped before the RecordState step, in the step under
// --continue-on-error.
func TestRunRecordingCluster_FailedRunRecordsTheCluster(t *testing.T) {
	for _, mode := range []automa.TypeMode{automa.StopOnError, automa.RollbackOnError, automa.ContinueOnError} {
		t.Run(mode.String(), func(t *testing.T) {
			reads := 0
			orig := newClusterChecker
			t.Cleanup(func() { newClusterChecker = orig })
			newClusterChecker = func(state.Manager) reality.Checker[state.ClusterState] {
				return clusterFunc(func() (state.ClusterState, error) {
					reads++
					return state.ClusterState{Created: true, Releases: liveAlloy}, nil
				})
			}
			sm, dir := newRecordingManager(t)

			logs := captureLogs(t)

			report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, workflowWith(true, mode, nil))

			require.NoError(t, err)
			require.ErrorContains(t, steps.FailureOf(report), "helm install failed")
			require.Equal(t, 2, reads, "one check before the run, one record after")
			// Outside the workflow, the write has no step line in the summary: the log says it ran.
			afterFailure := logLinesByMessage(t, logs)["Recorded the cluster after the failed run"]
			if mode == automa.ContinueOnError {
				require.Nil(t, afterFailure, "the RecordState step recorded it")
			} else {
				require.NotNil(t, afterFailure)
				require.Equal(t, "info", afterFailure["level"])
				require.Equal(t, "cluster", afterFailure["component"])
			}
			require.Equal(t, liveAlloy, loadClusterRecord(t, dir).Releases)
			entry := lastEntry(t, dir)
			require.Equal(t, state.OutcomeFailed, entry.Outcome)
			require.Contains(t, entry.Error, "helm install failed")
			require.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, entry.Components)
			require.False(t, entry.NotPersisted)
		})
	}
}

// A failed run that leaves the record as it was logs no "Recorded" line, read
// or unread.
func TestRunRecordingCluster_FailedRunWithNothingToRecordSaysSo(t *testing.T) {
	for name, after := range map[string]state.ClusterState{
		"unchanged": {Created: true, Releases: liveAlloy},
		"unread":    {Created: true, Releases: liveAlloy, Unobserved: true},
	} {
		t.Run(name, func(t *testing.T) {
			useClusterReads(t, liveRead(liveAlloy), checkerRead{cs: after})
			sm, dir := newRecordingManager(t)
			seedClusterRecord(t, sm, liveAlloy)
			logs := captureLogs(t)

			report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil,
				workflowWith(true, automa.StopOnError, nil))

			require.NoError(t, err)
			require.ErrorContains(t, steps.FailureOf(report), "helm install failed")
			lines := logLinesByMessage(t, logs)
			require.Nil(t, lines["Recorded the cluster after the failed run"])
			nothing := lines["Nothing to record after the failed run"]
			require.NotNil(t, nothing)
			require.Equal(t, "debug", nothing["level"])
			require.Equal(t, "cluster", nothing["component"])
			require.Empty(t, latestEntry(t, dir).Components)
		})
	}
}

// A record that can't be written after a failed run is a warning; the run's
// own failure stays the entry's error.
func TestRunRecordingCluster_RecordFailureAfterAFailedRunIsAWarning(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, dir := newRecordingManager(t)

	report, err := runRecordingCluster(context.Background(), failingPersist{sm}, alloyIntent, nil, oneStepWorkflow(true))

	require.NoError(t, err)
	require.ErrorContains(t, steps.FailureOf(report), "helm install failed")
	require.Contains(t, strings.Join(ui.CollectWarnings(report), "\n"), "What the failed run changed was not recorded: disk full")
	require.Equal(t, 1, strings.Count(report.Metadata[models.ReportMetaWarning], notRecordedWarning))
	entry := lastEntry(t, dir)
	require.Equal(t, state.OutcomeFailed, entry.Outcome)
	require.True(t, entry.NotPersisted)
	require.Contains(t, entry.Error, "helm install failed")
}

// failingPersist is a state manager whose Persist fails.
type failingPersist struct{ state.Manager }

func (f failingPersist) Set(s state.State) state.Writer {
	f.Manager.Set(s)
	return f
}

func (failingPersist) Persist(...state.ComponentID) ([]state.ChangedFile, error) {
	return nil, errors.New("disk full")
}

// unsyncedPersist is a state manager whose Persist writes the cluster record
// but cannot sync it to disk.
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
	return files, fsx.FileSyncError.New("fsync: input/output error")
}

// A record written after a failed run but not synced to disk is a warning, as
// in the RecordState step: the file landed, so the entry names it and is not
// NotPersisted.
func TestRunRecordingCluster_UnsyncedRecordAfterAFailedRunIsAWarning(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, dir := newRecordingManager(t)

	report, err := runRecordingCluster(context.Background(), unsyncedPersist{sm}, alloyIntent, nil, oneStepWorkflow(true))

	require.NoError(t, err)
	require.Contains(t, strings.Join(ui.CollectWarnings(report), "\n"), "not synced to disk")
	require.NotContains(t, ui.CollectWarnings(report), notRecordedWarning, "the file landed")
	require.Equal(t, liveAlloy, loadClusterRecord(t, dir).Releases)
	entry := lastEntry(t, dir)
	require.Equal(t, state.OutcomeFailed, entry.Outcome)
	require.False(t, entry.NotPersisted)
	require.Equal(t, []state.ChangedFile{state.ComponentCluster.File()}, entry.Components)
}

// A record that can't be written leaves the run successful, with a warning in
// the summary and an entry marked NotPersisted.
func TestRunRecordingCluster_RecordFailureIsAWarning(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, dir := newRecordingManager(t)

	report, err := runRecordingCluster(context.Background(), failingPersist{sm}, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.Contains(t, strings.Join(ui.CollectWarnings(report), "\n"), "The state was not recorded: disk full")
	require.Equal(t, 1, strings.Count(report.Metadata[models.ReportMetaWarning], notRecordedWarning))
	entry := lastEntry(t, dir)
	require.Equal(t, state.OutcomeSucceeded, entry.Outcome)
	require.True(t, entry.NotPersisted)
	require.Contains(t, entry.Error, "disk full")
	require.Equal(t, reasons.StateOperationFailed, entry.Reason)
}

// Under --rollback-on-error, a record that can't be written does not roll back
// the chart the run installed.
func TestRunRecordingCluster_RecordFailureRollsNothingBack(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, _ := newRecordingManager(t)
	rolledBack := false

	report, err := runRecordingCluster(context.Background(), failingPersist{sm}, alloyIntent, nil,
		workflowWith(false, automa.RollbackOnError, &rolledBack))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.False(t, rolledBack)
}

// The cluster checker reports a cluster it cannot read by keeping the record,
// so an error from it is an internal fault: nothing is recorded, and the entry
// says why.
func TestRunRecordingCluster_UnexpectedCheckerErrorIsNotRecorded(t *testing.T) {
	useCluster(t, nil, errors.New("checker bug"))
	sm, dir := newRecordingManager(t)

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.NoFileExists(t, state.ComponentFilePath(dir, state.ComponentCluster))
	entry := lastEntry(t, dir)
	require.True(t, entry.NotPersisted)
	require.Contains(t, entry.Error, "unexpected error from the cluster checker")
	require.Equal(t, reasons.Internal, entry.Reason)
	require.Contains(t, ui.CollectWarnings(report), notRecordedWarning)
}

const notRecordedWarning = "The cluster was not recorded, so the next run of this command may first report " +
	"this run's changes as out-of-band."

const unreadWarning = "cluster could not be read after the run; its recorded state may predate this run's changes, " +
	"which the next run may report as out-of-band"

// A cluster the after-run read could not reach keeps its record, recorded
// release included, and the summary says once that it may be stale, whether
// the run succeeded or failed.
func TestRunRecordingCluster_UnreadClusterKeepsTheRecordAndWarns(t *testing.T) {
	recorded := map[string]state.HelmReleaseInfo{
		"external-secrets": {Name: "external-secrets", Namespace: "external-secrets", ChartVersion: "0.10.4", Status: release.StatusDeployed},
	}
	for name, fails := range map[string]bool{"succeeded": false, "failed": true} {
		t.Run(name, func(t *testing.T) {
			sm, dir := newRecordingManager(t)
			st := sm.State()
			st.ClusterState = state.ClusterState{Created: true, Releases: recorded}
			require.NoError(t, sm.Set(st).Commit(state.ActionHistory{}, state.ComponentCluster))

			orig := newClusterChecker
			t.Cleanup(func() { newClusterChecker = orig })
			newClusterChecker = func(sm state.Manager) reality.Checker[state.ClusterState] {
				c, err := reality.NewClusterChecker(sm,
					func() (reality.HelmManager, error) { return nil, errors.New("not called") },
					func() (reality.ClusterReader, error) { return nil, errors.New("not called") },
					func() reality.ClusterReachability { return reality.Unobservable })
				require.NoError(t, err)
				return c
			}

			report, err := runRecordingCluster(context.Background(), sm, esoUninstall, nil, oneStepWorkflow(fails))

			require.NoError(t, err)
			require.Equal(t, recorded, loadClusterRecord(t, dir).Releases)
			require.Contains(t, ui.CollectWarnings(report), unreadWarning)
			// The summary drops repeated lines; the saved report keeps them.
			require.Equal(t, 1, strings.Count(report.Metadata[models.ReportMetaWarning], unreadWarning))
		})
	}
}

// A command that cannot take the cluster lock fails before its workflow runs
// and records nothing.
func TestRunRecordingCluster_FailsFastWhenTheClusterIsLocked(t *testing.T) {
	useCluster(t, liveAlloy, nil)
	sm, dir := newRecordingManager(t)
	release, err := state.AcquireComponentLocks(dir, []state.ComponentID{state.ComponentCluster}, 0)
	require.NoError(t, err)
	defer release()

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.Error(t, err)
	require.Nil(t, report, "the workflow must not run")
	entries, err := state.ReadActionHistory(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRunWorkflowRecordingCluster_StateManagerErrorIsDecorated(t *testing.T) {
	orig := clusterStateManager
	t.Cleanup(func() { clusterStateManager = orig })
	clusterStateManager = func() (state.Manager, error) { return nil, errors.New("permission denied") }

	err := RunWorkflowRecordingCluster(context.Background(), oneStepWorkflow(false), alloyIntent, nil)

	require.ErrorContains(t, err, "permission denied")
	reason, _ := errx.ReasonOf(err)
	require.Equal(t, reasons.StateOperationFailed, reason)
	hints, _ := errx.Hints(err)
	require.NotEmpty(t, hints)
}

type checkerRead struct {
	cs  state.ClusterState
	err error
}

func liveRead(releases map[string]state.HelmReleaseInfo) checkerRead {
	return checkerRead{cs: state.ClusterState{Created: true, Releases: releases}}
}

// useClusterReads makes the n-th cluster read return reads[n], and every later
// read the last of them. It returns the number of reads so far.
func useClusterReads(t *testing.T, reads ...checkerRead) *int {
	t.Helper()
	n := 0
	orig := newClusterChecker
	t.Cleanup(func() { newClusterChecker = orig })
	newClusterChecker = func(state.Manager) reality.Checker[state.ClusterState] {
		return clusterFunc(func() (state.ClusterState, error) {
			r := reads[min(n, len(reads)-1)]
			n++
			return r.cs, r.err
		})
	}
	return &n
}

func seedClusterRecord(t *testing.T, sm state.Manager, releases map[string]state.HelmReleaseInfo) {
	t.Helper()
	st := sm.State()
	st.ClusterState = state.ClusterState{Created: true, Releases: releases}
	require.NoError(t, sm.Set(st).Commit(state.ActionHistory{}, state.ComponentCluster))
}

func latestEntry(t *testing.T, dir string) state.ActionHistory {
	t.Helper()
	entries, err := state.ReadActionHistory(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	return entries[len(entries)-1]
}

// logLines decodes the captured JSON log lines whose message is msg.
func logLines(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m), "not JSON: %q", l)
		if m["message"] == msg {
			lines = append(lines, m)
		}
	}
	return lines
}

var (
	ciliumRelease = state.HelmReleaseInfo{Name: "cilium", Namespace: "kube-system", ChartVersion: "1.18.0", Status: release.StatusDeployed}
	esoRelease    = state.HelmReleaseInfo{Name: "external-secrets", Namespace: "external-secrets", ChartVersion: "0.10.4", Status: release.StatusDeployed}
	esoInstall    = models.Intent{Action: models.ActionInstall, Target: models.TargetESO}
)

// A change made to an owned release since the last run is reported once in the
// summary, recorded in the run's entry, and logged.
const absorbedMessage = "Recorded a change to an owned release the check before the run could not read; " +
	"it may be this run's own"

const otherReleaseMessage = "Found an out-of-band change to a release this command does not own; the run records it as found"

func TestRunRecordingCluster_ReportsAnOutOfBandChangeToAnOwnedRelease(t *testing.T) {
	sm, dir := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease})
	upgraded := esoRelease
	upgraded.ChartVersion = "0.11.0"
	reads := useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": upgraded}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, 2, *reads, "one check before the run, one record after")
	require.Equal(t, []string{
		`external-secrets version differs from persisted state: recorded "0.10.4", live "0.11.0"`,
	}, ui.CollectWarnings(report))
	require.Equal(t, []state.OwnedDriftRecord{
		{Component: "external-secrets", Field: "version", Persisted: "0.10.4", Live: "0.11.0"},
	}, latestEntry(t, dir).OwnedDrift)
	warned := logLines(t, logs, "Live value differs from persisted state")
	require.Len(t, warned, 1)
	require.Equal(t, "warn", warned[0]["level"])
	require.Equal(t, "external-secrets", warned[0]["component"])
	require.Equal(t, "version", warned[0]["field"])
	require.Equal(t, "0.10.4", warned[0]["persisted"])
	require.Equal(t, "0.11.0", warned[0]["live"])
	require.Empty(t, logLines(t, logs, otherReleaseMessage))
	require.Empty(t, logLines(t, logs, absorbedMessage), "the check before the run read it")
	checking := logLines(t, logs, "Checking owned releases for out-of-band changes")
	require.Len(t, checking, 1)
	require.Equal(t, "debug", checking[0]["level"])
	require.Equal(t, []any{"external-secrets"}, checking[0]["keys"])
}

// An Alloy command owns three releases and reports them in that order.
func TestRunRecordingCluster_AlloyReportsEachOwnedRelease(t *testing.T) {
	sm, _ := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{
		"cilium": ciliumRelease, "prometheus-operator-crds": esoRelease, "node-exporter": esoRelease, "alloy": esoRelease,
	})
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(liveAlloy))

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{
		`alloy installed differs from persisted state: recorded "true", live "false"`,
		`node-exporter installed differs from persisted state: recorded "true", live "false"`,
		`prometheus-operator-crds installed differs from persisted state: recorded "true", live "false"`,
	}, ui.CollectWarnings(report))
}

// legacyNodeExporter is node-exporter as recorded before kube cluster upgrade
// swaps it for the catalog chart, prometheus-node-exporter.
var legacyNodeExporter = state.HelmReleaseInfo{Name: "node-exporter", Namespace: "node-exporter",
	ChartName: "node-exporter", ChartVersion: "4.4.9", Status: release.StatusDeployed}

// A swap that kube cluster upgrade stopped after removing the old chart keeps
// the record of it. The upgrade finishes the swap, so its removal is not
// reported; a hand removal of the old chart leaves the same record.
func TestRunRecordingCluster_StoppedSwapIsNotReported(t *testing.T) {
	sm, dir := newRecordingManager(t)
	logs := captureLogs(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter})
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(liveAlloy))

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Empty(t, ui.CollectWarnings(report))
	require.Empty(t, latestEntry(t, dir).OwnedDrift)
	require.Empty(t, logLines(t, logs, "Live value differs from persisted state"))
	skipped := logLines(t, logs, stoppedSwapMessage)
	require.Len(t, skipped, 1)
	require.Equal(t, "debug", skipped[0]["level"])
	require.Equal(t, "node-exporter", skipped[0]["component"])
	require.Equal(t, "node-exporter", skipped[0]["chart"])
}

const stoppedSwapMessage = "Release recorded under a chart the catalog no longer installs is gone; " +
	"not reported, as a stopped chart swap leaves this"

// Only the removal of the old chart is taken for a stopped swap: a change to it
// while it runs is reported.
func TestRunRecordingCluster_ChangedLegacyChartIsReported(t *testing.T) {
	sm, _ := newRecordingManager(t)
	upgraded := legacyNodeExporter
	upgraded.ChartVersion = "4.5.0"
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter})
	live := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": upgraded}
	useClusterReads(t, liveRead(live), liveRead(live))

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{`node-exporter version differs from persisted state: recorded "4.4.9", live "4.5.0"`},
		ui.CollectWarnings(report))
}

// A command that does not own node-exporter keeps the record of a stopped
// swap, so the next kube cluster upgrade still finishes it. A failed run's
// record keeps it too.
func TestRunRecordingCluster_ESORunKeepsAStoppedSwapRecord(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("fails=%v", fails), func(t *testing.T) {
			sm, dir := newRecordingManager(t)
			logs := captureLogs(t)
			seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter})
			installed := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}
			useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(installed))

			report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(fails))

			require.NoError(t, err)
			require.Empty(t, ui.CollectWarnings(report))
			want := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease,
				"node-exporter": legacyNodeExporter}
			require.Equal(t, want, loadClusterRecord(t, dir).Releases)
			require.Empty(t, logLines(t, logs, otherReleaseMessage))
			kept := logLines(t, logs, keptSwapMessage)
			require.Len(t, kept, 1, "the write that keeps it says so")
			require.Equal(t, "info", kept[0]["level"])
			require.Equal(t, "node-exporter", kept[0]["component"])
		})
	}
}

// A recorded old chart that Helm marks uninstalled is not a stopped swap's
// record: the next upgrade does not resume from it, so the run records the
// cluster as it finds it.
func TestRunRecordingCluster_UninstalledLegacyRecordIsNotKept(t *testing.T) {
	sm, dir := newRecordingManager(t)
	logs := captureLogs(t)
	uninstalled := legacyNodeExporter
	uninstalled.Status = release.StatusUninstalled
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": uninstalled})
	installed := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(installed))

	_, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, installed, loadClusterRecord(t, dir).Releases)
	require.Empty(t, logLines(t, logs, keptSwapMessage))
}

// The kept record is logged by the write that keeps it, also when the check
// before the run could not read the cluster.
func TestRunRecordingCluster_KeptSwapRecordIsLoggedAfterAnUnreadCheck(t *testing.T) {
	sm, dir := newRecordingManager(t)
	logs := captureLogs(t)
	recorded := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter}
	seedClusterRecord(t, sm, recorded)
	useClusterReads(t, checkerRead{cs: state.ClusterState{Created: true, Unobserved: true, Releases: recorded}},
		liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}))

	_, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, recorded, loadClusterRecord(t, dir).Releases)
	kept := logLines(t, logs, keptSwapMessage)
	require.Len(t, kept, 1)
	require.Equal(t, "node-exporter", kept[0]["component"])
	require.Equal(t, "node-exporter", kept[0]["chart"])
}

// An alloy cluster install that fails before node-exporter runs keeps the
// record of a stopped swap, in every execution mode: a rolled-back run returns
// to the record it found.
func TestRunRecordingCluster_FailedAlloyInstallKeepsAStoppedSwapRecord(t *testing.T) {
	for _, mode := range []automa.TypeMode{automa.StopOnError, automa.RollbackOnError, automa.ContinueOnError} {
		t.Run(mode.String(), func(t *testing.T) {
			sm, dir := newRecordingManager(t)
			recorded := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter}
			seedClusterRecord(t, sm, recorded)
			gone := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}
			useClusterReads(t, liveRead(gone), liveRead(gone))

			report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, workflowWith(true, mode, nil))

			require.NoError(t, err)
			require.Error(t, steps.FailureOf(report))
			require.Empty(t, ui.CollectWarnings(report))
			require.Equal(t, recorded, loadClusterRecord(t, dir).Releases)
		})
	}
}

// alloy cluster uninstall removes Alloy before node-exporter, so one that fails
// while Alloy still runs keeps the record of a stopped swap, and one that fails
// after it removed Alloy records node-exporter as gone.
func TestRunRecordingCluster_FailedAlloyUninstallDropsTheSwapRecordOnceAlloyIsGone(t *testing.T) {
	alloyUninstall := models.Intent{Action: models.ActionUninstall, Target: models.TargetAlloy}
	cases := []struct {
		name  string
		mode  automa.TypeMode
		after map[string]state.HelmReleaseInfo
		kept  bool
	}{
		{"alloy runs, stop", automa.StopOnError, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]}, true},
		{"alloy runs, continue", automa.ContinueOnError, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]}, true},
		{"alloy gone, stop", automa.StopOnError, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm, dir := newRecordingManager(t)
			seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"],
				"node-exporter": legacyNodeExporter})
			useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]}),
				liveRead(tc.after))

			report, err := runRecordingCluster(context.Background(), sm, alloyUninstall, nil, workflowWith(true, tc.mode, nil))

			require.NoError(t, err)
			require.Error(t, steps.FailureOf(report))
			want := maps.Clone(tc.after)
			if tc.kept {
				want["node-exporter"] = legacyNodeExporter
			}
			require.Equal(t, want, loadClusterRecord(t, dir).Releases)
		})
	}
}

// alloy cluster uninstall removes node-exporter on purpose, so it records it
// as gone.
func TestRunRecordingCluster_AlloyUninstallDropsAStoppedSwapRecord(t *testing.T) {
	sm, dir := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter})
	gone := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}
	useClusterReads(t, liveRead(gone), liveRead(gone))

	_, err := runRecordingCluster(context.Background(), sm,
		models.Intent{Action: models.ActionUninstall, Target: models.TargetAlloy}, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}, loadClusterRecord(t, dir).Releases)
}

// A node-exporter that runs is recorded as it runs, though the record holds
// the old chart.
func TestRunRecordingCluster_ESORunRecordsARunningNodeExporter(t *testing.T) {
	sm, dir := newRecordingManager(t)
	current := legacyNodeExporter
	current.ChartName, current.ChartVersion = "prometheus-node-exporter", "4.59.0"
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": legacyNodeExporter})
	live := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": current}
	useClusterReads(t, liveRead(live), liveRead(live))

	_, err := runRecordingCluster(context.Background(), sm, esoUninstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": current},
		loadClusterRecord(t, dir).Releases)
}

// Only a record of the old chart is kept: a gone node-exporter recorded under
// the catalog chart is recorded as gone.
func TestRunRecordingCluster_ESORunDropsAGoneCatalogChart(t *testing.T) {
	sm, dir := newRecordingManager(t)
	current := legacyNodeExporter
	current.ChartName, current.ChartVersion = "prometheus-node-exporter", "4.59.0"
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": current})
	gone := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}
	useClusterReads(t, liveRead(gone), liveRead(gone))

	_, err := runRecordingCluster(context.Background(), sm, esoUninstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, gone, loadClusterRecord(t, dir).Releases)
}

const keptSwapMessage = "Kept the record of an old chart, which is gone; " +
	"the next kube cluster upgrade installs the catalog chart"

// Only a chart a hop replaces has a stopped swap, so the removal of another
// release recorded under a chart the catalog does not install is reported.
func TestRunRecordingCluster_RemovedForeignChartIsReported(t *testing.T) {
	sm, _ := newRecordingManager(t)
	foreign := state.HelmReleaseInfo{Name: "grafana-alloy", Namespace: "grafana-alloy",
		ChartName: "my-alloy", ChartVersion: "1.0.0", Status: release.StatusDeployed}
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": foreign})
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(liveAlloy))

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{`alloy installed differs from persisted state: recorded "true", live "false"`},
		ui.CollectWarnings(report))
}

// A removed node-exporter recorded under the catalog chart is reported.
func TestRunRecordingCluster_RemovedCatalogChartIsReported(t *testing.T) {
	sm, _ := newRecordingManager(t)
	current := legacyNodeExporter
	current.ChartName, current.ChartVersion = "prometheus-node-exporter", "4.59.0"
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "node-exporter": current})
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(liveAlloy))

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{`node-exporter installed differs from persisted state: recorded "true", live "false"`},
		ui.CollectWarnings(report))
}

// A run's own install is in the record it leaves, so neither it nor the next
// run reports it.
func TestRunRecordingCluster_OwnInstallIsNeverReported(t *testing.T) {
	sm, _ := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease})
	installed := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}), liveRead(installed))

	for range 2 {
		report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

		require.NoError(t, err)
		require.Empty(t, ui.CollectWarnings(report))
	}
}

// A failed run still reports what it found before it ran, ahead of what went
// wrong recording the cluster afterwards.
func TestRunRecordingCluster_FailedRunStillReportsTheChange(t *testing.T) {
	sm, dir := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease})
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}))

	report, err := runRecordingCluster(context.Background(), failingPersist{sm}, esoInstall, nil, oneStepWorkflow(true))

	require.NoError(t, err)
	warnings := ui.CollectWarnings(report)
	require.Len(t, warnings, 3)
	require.Equal(t, `external-secrets installed differs from persisted state: recorded "true", live "false"`, warnings[0])
	require.Contains(t, warnings[1], "What the failed run changed was not recorded")
	require.Equal(t, notRecordedWarning, warnings[2])
	require.Equal(t, []state.OwnedDriftRecord{
		{Component: "external-secrets", Field: "installed", Persisted: "true", Live: "false"},
	}, latestEntry(t, dir).OwnedDrift)
}

// A record written before releases were recorded has none to compare: the run
// reports nothing and says why in the debug log.
func TestRunRecordingCluster_OldRecordIsNotChecked(t *testing.T) {
	sm, _ := newRecordingManager(t)
	seedClusterRecord(t, sm, nil)
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Empty(t, ui.CollectWarnings(report))
	debug := logLines(t, logs, "No releases recorded yet; not checking them for out-of-band changes")
	require.Len(t, debug, 1)
	require.Equal(t, "debug", debug[0]["level"])
	require.Equal(t, []any{"external-secrets"}, debug[0]["keys"])
}

// A cluster that cannot be read before the run is reported once per owned
// release recorded as installed; an owned release not recorded is logged at
// debug only.
func TestRunRecordingCluster_UnreadClusterBeforeTheRun(t *testing.T) {
	sm, dir := newRecordingManager(t)
	recorded := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]}
	seedClusterRecord(t, sm, recorded)
	useClusterReads(t, checkerRead{cs: state.ClusterState{Created: true, Unobserved: true, Releases: recorded}})
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, alloyIntent, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{
		`alloy installed could not be read from the live system: recorded "true"`,
		unreadWarning,
	}, ui.CollectWarnings(report))
	require.Equal(t, []state.OwnedDriftRecord{
		{Component: "alloy", Field: "installed", Persisted: "true", Unobserved: true},
	}, latestEntry(t, dir).OwnedDrift)
	warned := logLines(t, logs, "Live value could not be read")
	require.Len(t, warned, 1)
	require.Equal(t, "warn", warned[0]["level"])
	require.NotContains(t, warned[0], "live")
	var unrecorded []any
	for _, l := range logLines(t, logs, "Release not recorded; nothing to check on an unread cluster") {
		require.Equal(t, "debug", l["level"])
		unrecorded = append(unrecorded, l["component"])
	}
	require.Equal(t, []any{"node-exporter", "prometheus-operator-crds"}, unrecorded)
	require.Empty(t, logLines(t, logs, absorbedMessage), "the record after the run was not read either")
}

// A change to a release the command does not own is saved with the record it
// writes, but only logged.
func TestRunRecordingCluster_ChangeToAnotherCommandsReleaseIsOnlyLogged(t *testing.T) {
	sm, dir := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]})
	upgraded := liveAlloy["alloy"]
	upgraded.ChartVersion = "1.14.0"
	useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": upgraded}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Empty(t, ui.CollectWarnings(report))
	require.Empty(t, latestEntry(t, dir).OwnedDrift)
	require.Equal(t, upgraded, loadClusterRecord(t, dir).Releases["alloy"])
	logged := logLines(t, logs, otherReleaseMessage)
	require.Len(t, logged, 1)
	require.Equal(t, "info", logged[0]["level"])
	require.Equal(t, "alloy", logged[0]["component"])
	require.Equal(t, "version", logged[0]["field"])
	require.Equal(t, "1.13.1", logged[0]["persisted"])
	require.Equal(t, "1.14.0", logged[0]["live"])
}

// A check that cannot run says so in the summary; the run and its record go
// ahead.
func TestRunRecordingCluster_CheckThatCannotRunIsASummaryLine(t *testing.T) {
	sm, dir := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease})
	useClusterReads(t, checkerRead{err: errors.New("clone failed")}, liveRead(liveAlloy))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.True(t, report.IsSuccess())
	require.Equal(t, []string{"Could not check external-secrets for out-of-band changes: clone failed"},
		ui.CollectWarnings(report))
	require.Equal(t, liveAlloy, loadClusterRecord(t, dir).Releases)
	warned := logLines(t, logs, "Could not check the releases for out-of-band changes")
	require.Len(t, warned, 1)
	require.Equal(t, "warn", warned[0]["level"])
	require.Equal(t, "clone failed", warned[0]["error"])
	require.Equal(t, "cluster", warned[0]["component"])
}

// An owned key the cluster checker does not record could never be reported.
func TestOwnedReleases_AreRecordedByTheClusterChecker(t *testing.T) {
	managed, err := reality.ManagedReleases()
	require.NoError(t, err)
	recorded := map[string]bool{}
	for _, m := range managed {
		recorded[m.Key] = true
	}
	for target, keys := range ownedReleases {
		for _, key := range keys {
			require.Truef(t, recorded[key], "%s owns %q, which the cluster checker does not record", target, key)
		}
	}
}

// A target that owns no release checks nothing, and logs no release as
// another command's.
func TestRunRecordingCluster_TargetWithoutReleasesChecksNothing(t *testing.T) {
	sm, _ := newRecordingManager(t)
	seedClusterRecord(t, sm, map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "alloy": liveAlloy["alloy"]})
	reads := useClusterReads(t, liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm,
		models.Intent{Action: models.ActionInstall, Target: models.TargetBlockNode}, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, 1, *reads, "only the record after the run")
	require.Empty(t, ui.CollectWarnings(report))
	require.Empty(t, logLines(t, logs, otherReleaseMessage))
}

// A change the check before the run could not read, but the record after the
// run saves, is logged: the summary cannot tell it from the run's own.
func TestRunRecordingCluster_ChangeSavedWhileTheCheckCouldNotReadIsLogged(t *testing.T) {
	sm, dir := newRecordingManager(t)
	recorded := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}
	seedClusterRecord(t, sm, recorded)
	upgraded := esoRelease
	upgraded.ChartVersion = "0.11.0"
	useClusterReads(t, checkerRead{cs: state.ClusterState{Created: true, Unobserved: true, Releases: recorded}},
		liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": upgraded}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), sm, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Equal(t, []string{`external-secrets installed could not be read from the live system: recorded "true"`},
		ui.CollectWarnings(report))
	require.Equal(t, []state.OwnedDriftRecord{
		{Component: "external-secrets", Field: "installed", Persisted: "true", Unobserved: true},
	}, latestEntry(t, dir).OwnedDrift)
	logged := logLines(t, logs, absorbedMessage)
	require.Len(t, logged, 1)
	require.Equal(t, "info", logged[0]["level"])
	require.Equal(t, "external-secrets", logged[0]["component"])
	require.Equal(t, "version", logged[0]["field"])
	require.Equal(t, "0.10.4", logged[0]["persisted"])
	require.Equal(t, "0.11.0", logged[0]["live"])
}

// A record that did not land saved nothing, so nothing is logged as recorded.
func TestRunRecordingCluster_UncheckedChangeIsNotLoggedWhenTheRecordFails(t *testing.T) {
	sm, _ := newRecordingManager(t)
	recorded := map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": esoRelease}
	seedClusterRecord(t, sm, recorded)
	upgraded := esoRelease
	upgraded.ChartVersion = "0.11.0"
	useClusterReads(t, checkerRead{cs: state.ClusterState{Created: true, Unobserved: true, Releases: recorded}},
		liveRead(map[string]state.HelmReleaseInfo{"cilium": ciliumRelease, "external-secrets": upgraded}))
	logs := captureLogs(t)

	report, err := runRecordingCluster(context.Background(), failingPersist{sm}, esoInstall, nil, oneStepWorkflow(false))

	require.NoError(t, err)
	require.Contains(t, ui.CollectWarnings(report), notRecordedWarning)
	require.Empty(t, logLines(t, logs, absorbedMessage))
}

// keepSwapRecords drops a stopped swap's record only once grafana-alloy is
// gone, which holds for a swapped chart only alloy cluster uninstall removes.
func TestSwappedChartsAreOwnedByAlloy(t *testing.T) {
	var swapped []string
	for target, keys := range ownedReleases {
		for _, key := range keys {
			if clusterupgrade.ResumesSwap(key, rsl.IdentityLegacy) {
				swapped = append(swapped, key)
				require.Equal(t, models.TargetAlloy, target, "%s is swapped by kube cluster upgrade", key)
			}
		}
	}
	require.NotEmpty(t, swapped, "no owned chart is swapped; the test checks nothing")
}
