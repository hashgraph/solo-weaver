// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/bll/clusterupgrade"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/drift"
	"github.com/hashgraph/solo-weaver/internal/reality"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
)

// Seams so tests can use a temp state dir and a fake cluster.
var (
	clusterStateManager = func() (state.Manager, error) { return state.NewStateManager() }
	newClusterChecker   = reality.NewLiveClusterChecker
)

// RunWorkflowRecordingCluster runs wb, a workflow that installs or uninstalls
// cluster charts, while holding the cluster record's lock. Before wb runs, it
// warns of out-of-band changes to the releases intent's target owns. A
// RecordState step at its end records the cluster as it now is; a failed run
// that stopped before that step records it once the workflow has finished. The
// run's entry, with the changes it warned of, is appended last.
func RunWorkflowRecordingCluster(ctx context.Context, wb *automa.WorkflowBuilder, intent models.Intent, inputs any) error {
	sm, err := clusterStateManager()
	if err != nil {
		return errx.Decorate(errorx.IllegalState.Wrap(err, "failed to create state manager"),
			reasons.StateOperationFailed,
			"Check that "+models.Paths().StateDir+" is readable and writable, then re-run this command.")
	}
	return RunWorkflow(ctx, func() (*automa.Report, error) {
		return runRecordingCluster(ctx, sm, intent, inputs, wb)
	})
}

// runRecordingCluster is the RunWorkflow function of RunWorkflowRecordingCluster.
// It returns no report when the workflow never ran: the lock, the state read or
// the build failed. The report warns of out-of-band changes to the owned
// releases, found before the workflow ran; that the next run may report this
// run's own changes, when the record did not land; and, when the after-run read
// could not read the cluster, that the record kept may predate the run.
func runRecordingCluster(ctx context.Context, sm state.Manager, intent models.Intent, inputs any, wb *automa.WorkflowBuilder) (*automa.Report, error) {
	release, err := lockAndReadCluster(sm, intent.Target)
	if err != nil {
		return nil, err
	}
	defer release()

	keys := ownedReleases[intent.Target]
	drops := keys // the releases whose stopped-swap record the run may drop
	if intent.Action != models.ActionUninstall {
		drops = nil // an install that leaves no release live keeps the swap's record
	}
	var read clusterRead
	write := recordCluster(sm, &read, drops)
	wf, err := wb.Steps(steps.RecordState(write)).Build()
	if err != nil {
		return nil, err
	}
	check := checkReleases(ctx, sm, keys)
	report := wf.Execute(ctx)
	steps.AddReportWarnings(report, check.lines)
	entry := steps.WorkflowEntry(ctx, intent, inputs, report)
	entry.OwnedDrift = check.records
	if steps.OutcomeOf(report) == state.OutcomeFailed && !read.ran {
		recordAfterFailure(ctx, write, &entry, report)
	}
	if check.unread && read.ran && !read.unread && !read.notRecorded {
		logSavedUnchecked(check.baseline, state.State{ClusterState: read.cs}, keys)
	}
	if read.notRecorded {
		steps.AddReportWarnings(report, []string{"The cluster was not recorded, so the next run of this command " +
			"may first report this run's changes as out-of-band."})
	}
	if read.unread {
		logx.As().Warn().Str("component", "cluster").
			Msg("Could not read the live state after the run; the record kept may predate this run's changes")
		steps.AddReportWarnings(report, []string{"cluster could not be read after the run; its recorded state " +
			"may predate this run's changes, which the next run may report as out-of-band"})
	}
	steps.RecordEntry(sm, entry, report)
	return report, nil
}

// recordAfterFailure runs write after a failed run that stopped before its
// RecordState step, names the files it wrote in entry, and logs that it ran:
// no step line in the summary says so. As in that step, a
// file written but not synced is a warning, and a write that fails is a
// warning that marks entry NotPersisted: the run's own failure stays the error.
func recordAfterFailure(ctx context.Context, write func(context.Context) ([]state.ChangedFile, error),
	entry *state.ActionHistory, report *automa.Report) {
	files, err := write(ctx)
	entry.Components = append(entry.Components, files...)
	switch {
	case err == nil && len(files) == 0:
		logx.As().Debug().Str("component", "cluster").Msg("Nothing to record after the failed run")
	case err == nil:
		logx.As().Info().Str("component", "cluster").Any("files", files).Msg("Recorded the cluster after the failed run")
	case errorx.IsOfType(err, fsx.FileSyncError):
		logx.As().Warn().Err(err).Str("component", "cluster").
			Msg("Recorded what the failed run changed, but could not sync it to disk")
		steps.AddReportWarnings(report, []string{"What the failed run changed was recorded but not synced to disk: " +
			doctor.OperatorMessage(err) + "."})
	default:
		logx.As().Warn().Err(err).Str("component", "cluster").Msg("Failed to record what the failed run changed")
		entry.NotPersisted = true
		steps.AddReportWarnings(report, []string{"What the failed run changed was not recorded: " +
			doctor.OperatorMessage(err) + ". The next run of this command records it."})
	}
}

// lockAndReadCluster takes the cluster record's lock and reads the record, so
// the RecordState step keeps what it cannot read. The caller releases the lock.
func lockAndReadCluster(sm state.Manager, target models.TargetType) (func(), error) {
	ids := []state.ComponentID{state.ComponentCluster}
	if err := state.CheckTargetOwns(target, ids); err != nil {
		return nil, err
	}
	release, err := state.AcquireComponentLocks(filepath.Dir(sm.State().StateFile), ids, 0)
	if err != nil {
		return nil, err
	}
	if err := sm.RefreshScoped(ids...); err != nil && !errorx.IsOfType(err, state.NotFoundError) {
		release()
		return nil, errx.Decorate(errorx.IllegalState.Wrap(err, "failed to read state"),
			reasons.StateOperationFailed,
			"Fix or move aside the state file named in the error, then re-run this command.")
	}
	return release, nil
}

// clusterRead is what a recordCluster write saw.
type clusterRead struct {
	ran         bool               // the write ran
	unread      bool               // the checker could not read the cluster and kept the record
	notRecorded bool               // the write failed before the record landed
	cs          state.ClusterState // what the checker read
}

// recordCluster is the RecordState write of the chart commands: the cluster as
// the checker reads it, except that the record of a stopped chart swap with
// none live stays unless drops includes its key (see keepSwapRecords). It
// notes in read that it ran, whether the cluster was
// read, and whether the record landed. The checker keeps the record when it cannot read the cluster, so
// an error from it is an internal fault.
func recordCluster(sm state.Manager, read *clusterRead, drops []string) func(ctx context.Context) ([]state.ChangedFile, error) {
	return func(ctx context.Context) ([]state.ChangedFile, error) {
		read.ran = true
		cs, err := newClusterChecker(sm).RefreshState(ctx)
		if err != nil {
			read.notRecorded = true
			return nil, errx.Decorate(errorx.InternalError.Wrap(err, "unexpected error from the cluster checker"),
				reasons.Internal)
		}
		st := sm.State()
		if !cs.Unobserved {
			keepSwapRecords(&cs, st.ClusterState.Releases, drops)
		}
		read.unread, read.cs = cs.Unobserved, cs
		st.ClusterState = cs
		files, err := sm.Set(st).Persist(state.ComponentCluster)
		read.notRecorded = err != nil && !errorx.IsOfType(err, fsx.FileSyncError)
		return files, err
	}
}

// ownedReleases are the cluster releases each target's commands install or
// uninstall, by catalog key: the only ones they report out-of-band changes to.
var ownedReleases = map[models.TargetType][]string{
	models.TargetESO:   {"external-secrets"},
	models.TargetAlloy: {alloyKey, software.NodeExporterComponentName, "prometheus-operator-crds"},
}

// alloyKey is the catalog key of the grafana-alloy release, which alloy cluster
// uninstall removes before node-exporter.
const alloyKey = "alloy"

// releaseCheck is what checkReleases found.
type releaseCheck struct {
	lines    []string                 // summary lines
	records  []state.OwnedDriftRecord // for the run's entry
	baseline state.State              // the record it compared
	unread   bool                     // the checker could not read the cluster
}

// checkReleases compares the releases recorded under keys with the cluster as
// it is before the workflow changes it. It logs each change, and returns the
// summary lines and the records for the run's entry. A change to a release the
// command does not own is logged only: the run records it as it finds it, and
// so is the removal of a release recorded under a chart the catalog no longer
// installs (see stoppedSwap). With no keys, it checks nothing.
func checkReleases(ctx context.Context, sm state.Manager, keys []string) releaseCheck {
	if len(keys) == 0 {
		return releaseCheck{}
	}
	logx.As().Debug().Strs("keys", keys).Msg("Checking owned releases for out-of-band changes")
	baseline := sm.State()
	cs, err := newClusterChecker(sm).RefreshState(ctx)
	if err != nil {
		logx.As().Warn().Err(err).Str("component", "cluster").Strs("keys", keys).
			Msg("Could not check the releases for out-of-band changes")
		return releaseCheck{lines: []string{"Could not check " + strings.Join(keys, ", ") +
			" for out-of-band changes: " + doctor.OperatorMessage(err)}}
	}
	live := state.State{ClusterState: cs}
	recorded := baseline.ClusterState.Releases
	switch {
	case len(recorded) == 0:
		logx.As().Debug().Strs("keys", keys).Msg("No releases recorded yet; not checking them for out-of-band changes")
	case cs.Unobserved:
		for _, key := range keys {
			if recorded[key].Absent() {
				logx.As().Debug().Str("component", key).Msg("Release not recorded; nothing to check on an unread cluster")
			}
		}
	}
	catalog := catalogReleases()
	logOtherReleases(baseline, live, keys, catalog)
	var lines []string
	var records []state.OwnedDriftRecord
	for _, c := range drift.Releases(keys...)(baseline, live) {
		if stoppedSwap(c, recorded[c.Component], catalog) {
			logx.As().Debug().Str("component", c.Component).Str("chart", recorded[c.Component].ChartName).
				Msg("Release recorded under a chart the catalog no longer installs is gone; not reported, as a stopped chart swap leaves this")
			continue
		}
		l := logx.As().Warn().Str("component", c.Component).Str("field", c.Field).Str("persisted", c.Persisted)
		if c.Unobserved {
			l.Msg("Live value could not be read")
		} else {
			l.Str("live", c.Live).Msg("Live value differs from persisted state")
		}
		lines = append(lines, c.String())
		records = append(records, state.OwnedDriftRecord{Component: c.Component, Field: c.Field,
			Persisted: c.Persisted, Live: c.Live, Unobserved: c.Unobserved})
	}
	return releaseCheck{lines: lines, records: records, baseline: baseline, unread: cs.Unobserved}
}

// catalogReleases maps each catalog key to its managed release. It is empty when
// the catalog cannot be read, so no removal is taken for a stopped swap.
func catalogReleases() map[string]reality.ManagedRelease {
	managed, err := reality.ManagedReleases()
	if err != nil {
		logx.As().Debug().Err(err).Msg("Could not read the catalog; every removed release is reported")
		return nil
	}
	catalog := make(map[string]reality.ManagedRelease, len(managed))
	for _, m := range managed {
		catalog[m.Key] = m
	}
	return catalog
}

// stoppedSwap says whether c is the removal of rec, the record of a stopped
// chart swap. A kube cluster upgrade that stopped between a swap's uninstall
// and install keeps such a record, and the next upgrade finishes the swap. A
// hand removal of the old chart leaves the same record.
func stoppedSwap(c drift.Change, rec state.HelmReleaseInfo, catalog map[string]reality.ManagedRelease) bool {
	return c.Removed && swapRecord(c.Component, rec, catalog)
}

// swapRecord says whether rec, recorded under key, is a record the next kube
// cluster upgrade finishes a stopped swap from (clusterupgrade.ResumesSwap).
func swapRecord(key string, rec state.HelmReleaseInfo, catalog map[string]reality.ManagedRelease) bool {
	m, ok := catalog[key]
	if !ok || rec.Absent() {
		return false
	}
	identity, _ := rsl.IdentityOf(m, rec)
	return clusterupgrade.ResumesSwap(key, identity)
}

// keepSwapRecords puts back into cs each release recorded in recorded that is
// a stopped swap's record and none live, so the next kube cluster upgrade
// still finishes the swap. It drops one that drops includes once grafana-alloy
// is gone from cs: only alloy cluster uninstall passes the key of a swapped
// chart (node-exporter), and it removes Alloy before it, so a run that failed
// while Alloy still runs keeps the record. A swapped chart another command
// owned would need its own rule; TestSwappedChartsAreOwnedByAlloy guards
// that. An install keeps the record when it leaves the chart not live, which
// only a failed run does. It copies cs.Releases before it changes it, which
// the checker may share.
func keepSwapRecords(cs *state.ClusterState, recorded map[string]state.HelmReleaseInfo, drops []string) {
	var catalog map[string]reality.ManagedRelease
	copied := false
	for key, rec := range recorded {
		if !cs.Releases[key].Absent() || (slices.Contains(drops, key) && cs.Releases[alloyKey].Absent()) {
			continue
		}
		if catalog == nil {
			if catalog = catalogReleases(); catalog == nil {
				return
			}
		}
		if swapRecord(key, rec, catalog) {
			if !copied {
				cs.Releases, copied = maps.Clone(cs.Releases), true
				if cs.Releases == nil {
					cs.Releases = map[string]state.HelmReleaseInfo{}
				}
			}
			cs.Releases[key] = rec
			logx.As().Info().Str("component", key).Str("chart", rec.ChartName).
				Msg("Kept the record of an old chart, which is gone; the next kube cluster upgrade installs the catalog chart")
		}
	}
}

// logSavedUnchecked logs each owned release change between baseline and the
// cluster the run recorded, for a run whose check could not read the cluster.
// The run may have made the change itself, so the summary does not show it.
func logSavedUnchecked(baseline, recorded state.State, keys []string) {
	for _, c := range drift.Releases(keys...)(baseline, recorded) {
		logx.As().Info().Str("component", c.Component).Str("field", c.Field).Str("persisted", c.Persisted).
			Str("live", c.Live).
			Msg("Recorded a change to an owned release the check before the run could not read; it may be this run's own")
	}
}

// logOtherReleases logs a change to a release recorded or found that is not
// among owned, which the run saves without reporting it. The record of a
// stopped swap, which the run keeps, is logged at DEBUG only.
func logOtherReleases(baseline, live state.State, owned []string, catalog map[string]reality.ManagedRelease) {
	seen := maps.Clone(baseline.ClusterState.Releases)
	if seen == nil {
		seen = map[string]state.HelmReleaseInfo{}
	}
	maps.Copy(seen, live.ClusterState.Releases)
	others := slices.DeleteFunc(slices.Sorted(maps.Keys(seen)), func(k string) bool { return slices.Contains(owned, k) })
	for _, c := range drift.Releases(others...)(baseline, live) {
		if c.Unobserved {
			continue
		}
		if rec := baseline.ClusterState.Releases[c.Component]; stoppedSwap(c, rec, catalog) {
			logx.As().Debug().Str("component", c.Component).Str("chart", rec.ChartName).
				Msg("Old chart recorded and gone; the run keeps its record")
			continue
		}
		logx.As().Info().Str("component", c.Component).Str("field", c.Field).Str("persisted", c.Persisted).
			Str("live", c.Live).Msg("Found an out-of-band change to a release this command does not own; the run records it as found")
	}
}
