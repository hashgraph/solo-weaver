// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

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
