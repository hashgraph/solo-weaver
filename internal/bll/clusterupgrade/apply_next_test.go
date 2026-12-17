// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// scriptedApply replaces the live plan and the hop executors: each call to the
// plan returns the next of plans, and each hop runs hopErr for its index.
type scriptedApply struct {
	plans   []Plan
	planErr map[int]error
	hopErr  map[int]error
	planned int
	hops    []Hop
	onHop   func(i int) // called as hop i runs
	hopCtx  context.Context
}

func scriptApply(t *testing.T, plans ...Plan) *scriptedApply {
	t.Helper()
	stubHopFinish(t)
	s := &scriptedApply{plans: plans, planErr: map[int]error{}, hopErr: map[int]error{}}
	origPlan, origHop, origClient := livePlan, applyOneHop, newKubeClient
	t.Cleanup(func() { livePlan, applyOneHop, newKubeClient = origPlan, origHop, origClient })
	livePlan = func(context.Context, LiveSources, Options) (Plan, error) {
		i := s.planned
		s.planned++
		if err := s.planErr[i]; err != nil {
			return Plan{}, err
		}
		require.Less(t, i, len(s.plans), "more plans read than scripted")
		return s.plans[i], nil
	}
	applyOneHop = func(ctx context.Context, _ LiveSources, _ *state.HeldLocks, _ WorkflowRunner, hop Hop) error {
		s.hopCtx = ctx
		i := len(s.hops)
		s.hops = append(s.hops, hop)
		if s.onHop != nil {
			s.onHop(i)
		}
		return s.hopErr[i]
	}
	newKubeClient = func(...kube.ClientOption) (*kube.Client, error) { return &kube.Client{}, nil }
	origIdentify, origAt := identifyHostVersions, hostBinaryAt
	t.Cleanup(func() { identifyHostVersions, hostBinaryAt = origIdentify, origAt })
	identifyHostVersions = func(string) ([]string, error) { return nil, nil }
	hostBinaryAt = func(string, string) (bool, error) { return false, nil }
	return s
}

var (
	applyTarget = Target{Kubernetes: "1.36.5", Cilium: "1.20.2"}
	hopA        = ciliumHop(StepPatch, "1.18.1", "1.18.16")
	hopB        = kubeHop(StepPatch, "1.33.4", "1.33.13")
	hopC        = kubeHop(StepMinor, "1.33.13", "1.34.13")
	planABC     = Plan{Target: applyTarget, Hops: []Hop{hopA, hopB, hopC}}
	planBC      = Plan{Target: applyTarget, Hops: []Hop{hopB, hopC}}
	planC       = Plan{Target: applyTarget, Hops: []Hop{hopC}}
	planDone    = Plan{Target: applyTarget, Hops: []Hop{}}
)

func applyWith(t *testing.T, opts ApplyOptions) (ApplyResult, error, string) {
	t.Helper()
	return applyWithContext(t, context.Background(), opts)
}

func applyWithContext(t *testing.T, ctx context.Context, opts ApplyOptions) (ApplyResult, error, string) {
	t.Helper()
	src, dir := liveSources(t, v035Cluster())
	r := &fakeRunner{}
	res, err := Apply(ctx, src, holdLocks(t, dir), r.run, opts)
	return res, err, dir
}

func TestApply_OneHop(t *testing.T) {
	s := scriptApply(t, planABC, planBC)

	res, err, _ := applyWith(t, ApplyOptions{})

	require.NoError(t, err)
	assert.Equal(t, OutcomeApplied, res.Outcome)
	assert.Equal(t, []Hop{hopA}, res.Applied)
	assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
	assert.Equal(t, []Hop{hopA}, s.hops)
}

func TestApply_AllWalksToTheTarget(t *testing.T) {
	s := scriptApply(t, planABC, planBC, planC, planDone)

	res, err, dir := applyWith(t, ApplyOptions{All: true})

	require.NoError(t, err)
	assert.Equal(t, OutcomeWalked, res.Outcome)
	assert.Equal(t, []Hop{hopA, hopB, hopC}, res.Applied)
	assert.Empty(t, res.Remaining)
	assert.Equal(t, []Hop{hopA, hopB, hopC}, s.hops)
	assert.Len(t, historyEntries(t, dir), 1, "the walk ends by recording the cluster at the target")
}

// A walk runs only the hops the operator confirmed.
func TestApply_AllStopsWhenThePlanChangesAfterTheConfirmation(t *testing.T) {
	s := scriptApply(t, planABC, planC)

	res, err, _ := applyWith(t, ApplyOptions{All: true, Confirm: func([]Hop) (bool, error) { return true, nil }})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the plan changed after it was confirmed")
	assert.Equal(t, OutcomeStopped, res.Outcome)
	assert.Equal(t, []Hop{hopA}, s.hops)
	assert.Equal(t, []Hop{hopC}, res.Remaining)
}

func TestApply_FailedRecordAtTheTargetFails(t *testing.T) {
	scriptApply(t, planDone)
	nodesReadyStep = func() automa.Builder { return noopStep(NodesReadyStepID, true) }

	res, err, _ := applyWith(t, ApplyOptions{})

	require.Error(t, err)
	assert.Equal(t, OutcomeFailed, res.Outcome)
	assert.NotEmpty(t, res.Cause)
}

func TestApply_AllStopsAtTheFirstFailure(t *testing.T) {
	s := scriptApply(t, planABC, planBC)
	s.hopErr[1] = errx.Decorate(errorx.ExternalError.New("kubeadm upgrade apply failed"), reasons.PreconditionNotMet)

	res, err, _ := applyWith(t, ApplyOptions{All: true})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "kubeadm upgrade apply failed")
	assert.Equal(t, OutcomeFailed, res.Outcome)
	assert.Equal(t, []Hop{hopA}, res.Applied)
	assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
	assert.Contains(t, res.Cause, "kubeadm upgrade apply failed")
	assert.Len(t, s.hops, 2, "no hop runs after a failure")
}

func TestApply_BlockedChangesNothing(t *testing.T) {
	s := scriptApply(t, Plan{Target: applyTarget, Blockers: []Blocker{{Code: BlockerMultipleNodes, Detail: "3 nodes"}}})

	res, err, dir := applyWith(t, ApplyOptions{All: true})

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Equal(t, OutcomeBlocked, res.Outcome)
	assert.Len(t, res.Blockers, 1)
	assert.Empty(t, s.hops)
	assert.Empty(t, historyEntries(t, dir))
}

func TestApply_DeclinedChangesNothing(t *testing.T) {
	s := scriptApply(t, planABC)
	var asked []Hop

	res, err, _ := applyWith(t, ApplyOptions{All: true, Confirm: func(hops []Hop) (bool, error) {
		asked = hops
		return false, nil
	}})

	require.Error(t, err)
	assert.Equal(t, OutcomeDeclined, res.Outcome)
	assert.Equal(t, planABC.Hops, asked, "--all asks about every remaining hop")
	assert.Empty(t, s.hops)
}

// A stop asked for during a hop lets that hop finish and starts no other.
func TestApply_StopFinishesTheRunningHop(t *testing.T) {
	t.Run("with --all", func(t *testing.T) {
		s := scriptApply(t, planABC, planBC)
		stopping := false
		s.onHop = func(int) { stopping = true }

		res, err, _ := applyWith(t, ApplyOptions{All: true, Stopping: func() bool { return stopping }})

		require.Error(t, err, "a walk that did not finish exits non-zero")
		reason, _ := errx.ReasonOf(err)
		assert.Equal(t, reasons.PreconditionNotMet, reason)
		assert.Equal(t, OutcomeInterrupted, res.Outcome)
		assert.Equal(t, []Hop{hopA}, res.Applied)
		assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
		assert.Contains(t, res.Cause, "on request after "+hopA.Describe())
		assert.Equal(t, []Hop{hopA}, s.hops)
	})
	t.Run("one hop", func(t *testing.T) {
		s := scriptApply(t, planABC, planBC)
		stopping := false
		s.onHop = func(int) { stopping = true }

		res, err, _ := applyWith(t, ApplyOptions{Stopping: func() bool { return stopping }})

		require.NoError(t, err, "the one hop asked for was applied")
		assert.Equal(t, OutcomeApplied, res.Outcome)
		assert.Equal(t, []Hop{hopA}, res.Applied)
		assert.Contains(t, res.Cause, "on request")
	})
}

// The hop's steps see the run's stop request, so a step that has changed
// nothing yet can end on it.
func TestApply_HopStepsSeeTheStopRequest(t *testing.T) {
	s := scriptApply(t, planABC, planBC)
	stopping := false

	_, err, _ := applyWith(t, ApplyOptions{Stopping: func() bool { return stopping }})

	require.NoError(t, err)
	require.NotNil(t, s.hopCtx)
	assert.False(t, steps.StopRequested(s.hopCtx))
	stopping = true
	assert.True(t, steps.StopRequested(s.hopCtx))
}

// A hop that ended on the stop request before it changed anything leaves the
// run interrupted with that hop still to apply.
func TestApply_StopBeforeTheHopChangedAnything(t *testing.T) {
	s := scriptApply(t, planABC)
	stopping := false
	s.onHop = func(int) { stopping = true }
	s.hopErr[0] = errx.Decorate(steps.ErrStoppedBeforeChange.New("stopped on request while waiting for Cilium"),
		reasons.PreconditionNotMet)

	res, err, _ := applyWith(t, ApplyOptions{All: true, Stopping: func() bool { return stopping }})

	require.Error(t, err)
	assert.Equal(t, OutcomeInterrupted, res.Outcome)
	assert.Empty(t, res.Applied)
	assert.Equal(t, planABC.Hops, res.Remaining)
	assert.Contains(t, res.Cause, "on request before "+hopA.Describe()+" changed the cluster")
	assert.Len(t, s.hops, 1, "no other hop starts")
}

// A hop that fails for another reason after a stop request is a failure.
func TestApply_HopFailureAfterAStopRequestIsAFailure(t *testing.T) {
	s := scriptApply(t, planABC)
	stopping := false
	s.onHop = func(int) { stopping = true }
	s.hopErr[0] = errx.Decorate(errorx.ExternalError.New("'cilium upgrade' to 1.18.16 failed"), reasons.PreconditionNotMet)

	res, err, _ := applyWith(t, ApplyOptions{All: true, Stopping: func() bool { return stopping }})

	require.Error(t, err)
	assert.Equal(t, OutcomeFailed, res.Outcome)
	assert.Contains(t, res.Cause, "'cilium upgrade' to 1.18.16 failed")
}

// A stop asked for while the question was open applies nothing.
func TestApply_StopDuringTheConfirmationChangesNothing(t *testing.T) {
	s := scriptApply(t, planABC)
	stopping := false

	res, err, _ := applyWith(t, ApplyOptions{All: true, Stopping: func() bool { return stopping },
		Confirm: func([]Hop) (bool, error) {
			stopping = true
			return true, nil
		}})

	require.Error(t, err)
	assert.Equal(t, OutcomeInterrupted, res.Outcome)
	assert.Empty(t, res.Applied)
	assert.Empty(t, s.hops)
	assert.Contains(t, res.Cause, "nothing was changed")
}

// A stop now during a hop cancels its context. A hop that still finished is
// applied, but the cancelled context cannot plan again.
func TestApply_StopNow(t *testing.T) {
	t.Run("the hop failed", func(t *testing.T) {
		s := scriptApply(t, planABC)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.onHop = func(int) { cancel() }
		s.hopErr[0] = errx.Decorate(errorx.RejectedOperation.New("not started: the run was stopped"), reasons.PreconditionNotMet)

		res, err, _ := applyWithContext(t, ctx, ApplyOptions{All: true})

		require.Error(t, err)
		assert.Equal(t, OutcomeFailed, res.Outcome)
		assert.Contains(t, res.Cause, "on request during "+hopA.Describe())
		assert.Empty(t, res.Applied)
	})
	t.Run("the hop finished", func(t *testing.T) {
		s := scriptApply(t, planABC, planBC)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.onHop = func(int) { cancel() }

		res, err, _ := applyWithContext(t, ctx, ApplyOptions{All: true})

		require.Error(t, err)
		assert.Equal(t, OutcomeInterrupted, res.Outcome)
		assert.Equal(t, []Hop{hopA}, res.Applied)
		assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
		assert.Len(t, s.hops, 1, "no other hop starts")
	})
	t.Run("the one hop asked for finished", func(t *testing.T) {
		s := scriptApply(t, planABC, planBC)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.onHop = func(int) { cancel() }

		res, err, _ := applyWithContext(t, ctx, ApplyOptions{})

		require.NoError(t, err, "the hop asked for was applied")
		assert.Equal(t, OutcomeApplied, res.Outcome)
		assert.Equal(t, []Hop{hopA}, res.Applied)
		assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
		assert.Contains(t, res.Cause, "on request")
	})
	t.Run("the last hop finished", func(t *testing.T) {
		s := scriptApply(t, planC, planDone)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.onHop = func(int) { cancel() }

		res, err, dir := applyWithContext(t, ctx, ApplyOptions{All: true})

		require.NoError(t, err, "nothing was left to skip")
		assert.Equal(t, OutcomeWalked, res.Outcome)
		assert.Empty(t, res.Remaining)
		assert.Len(t, historyEntries(t, dir), 1, "the cluster is still recorded at the target")
	})
	t.Run("while the next plan is read", func(t *testing.T) {
		s := scriptApply(t, planABC)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.planErr[1] = context.Canceled
		plan := livePlan
		livePlan = func(c context.Context, src LiveSources, o Options) (Plan, error) {
			if s.planned == 1 {
				cancel()
			}
			return plan(c, src, o)
		}

		res, err, _ := applyWithContext(t, ctx, ApplyOptions{All: true})

		require.Error(t, err)
		assert.Equal(t, OutcomeInterrupted, res.Outcome)
		assert.Equal(t, []Hop{hopB, hopC}, res.Remaining)
	})
}

func TestApply_ConfirmsOnlyTheNextHop(t *testing.T) {
	scriptApply(t, planABC, planBC)
	var asked []Hop

	_, err, _ := applyWith(t, ApplyOptions{Confirm: func(hops []Hop) (bool, error) {
		asked = hops
		return true, nil
	}})

	require.NoError(t, err)
	assert.Equal(t, []Hop{hopA}, asked)
}

// A single hop that worked but whose next plan could not be read still
// succeeds; the walk stops with a hint to re-run.
func TestApply_UnreadableNextPlan(t *testing.T) {
	blocked := Plan{Target: applyTarget, Blockers: []Blocker{{Code: BlockerNotObserved, Detail: "the Kubernetes API server did not answer"}}}

	t.Run("one hop", func(t *testing.T) {
		scriptApply(t, planABC, blocked)
		res, err, _ := applyWith(t, ApplyOptions{})
		require.NoError(t, err)
		assert.Equal(t, OutcomeApplied, res.Outcome)
		assert.Contains(t, res.Cause, "did not answer")
	})
	t.Run("all", func(t *testing.T) {
		scriptApply(t, planABC, blocked)
		res, err, _ := applyWith(t, ApplyOptions{All: true})
		require.Error(t, err)
		assert.Equal(t, OutcomeStopped, res.Outcome)
		assert.Equal(t, []Hop{hopA}, res.Applied)
		reason, _ := errx.ReasonOf(err)
		assert.Equal(t, reasons.PreconditionNotMet, reason)
	})
}

func TestApply_NoProgressIsAnInternalError(t *testing.T) {
	s := scriptApply(t, planABC, planABC)

	res, err, _ := applyWith(t, ApplyOptions{All: true})

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.Internal, reason)
	assert.Equal(t, OutcomeFailed, res.Outcome)
	assert.Len(t, s.hops, 1)
	assert.Equal(t, planABC.Hops, res.Remaining, "what is left is the last plan read")
	assert.Contains(t, res.Cause, "just applied")
}

func TestApply_StopsAtTheHopCap(t *testing.T) {
	// Each plan names a new hop but never gets shorter.
	plans := []Plan{}
	for i := 0; i < 8; i++ {
		plans = append(plans, Plan{Target: applyTarget, Hops: []Hop{kubeHop(StepPatch, "1.33.4", "1.33."+string(rune('a'+i)))}})
	}
	s := scriptApply(t, plans...)

	_, err, _ := applyWith(t, ApplyOptions{All: true})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not reach its target in 3 hops")
	assert.Len(t, s.hops, 3)
}

// At the target the run records the cluster, and a second run adds nothing.
func TestApply_AtTargetRecordsOnlyWhatChanged(t *testing.T) {
	scriptApply(t, planDone, planDone)
	stubKubernetesApply(t, at("1.33.4", "1.33.4"), false)
	origAt := hostBinaryAt
	t.Cleanup(func() { hostBinaryAt = origAt })
	hostBinaryAt = func(string, string) (bool, error) { return true, nil }
	src, dir := liveSources(t, v035Cluster())
	locks := holdLocks(t, dir)
	r := &fakeRunner{}

	res, err := Apply(context.Background(), src, locks, r.run, ApplyOptions{})
	require.NoError(t, err)
	assert.Equal(t, OutcomeAtTarget, res.Outcome)
	assert.Equal(t, []string{NodesReadyStepID, steps.WaitClusterReadableStepID, steps.RecordStateStepID}, r.stepIDs(t))
	entries := historyEntries(t, dir)
	require.Len(t, entries, 1)
	assert.ElementsMatch(t, []state.ChangedFile{state.ComponentSystem.File(), state.ComponentCluster.File()}, entries[0].Components)
	history := readStateFile(t, dir, "action_history.yaml")
	assert.Contains(t, history, "component: cluster")
	assert.Contains(t, history, "step: record")

	_, err = Apply(context.Background(), src, locks, (&fakeRunner{}).run, ApplyOptions{})
	require.NoError(t, err)
	assert.Len(t, historyEntries(t, dir), 1, "nothing changed, so no entry")
}

func TestApply_RefusesLocksThatDoNotCoverIt(t *testing.T) {
	s := scriptApply(t, planABC)
	src, dir := liveSources(t, v035Cluster())
	only, err := state.AcquireHeldLocks(dir, []state.ComponentID{state.ComponentCluster}, 0)
	require.NoError(t, err)
	t.Cleanup(only.Release)

	_, err = Apply(context.Background(), src, only, (&fakeRunner{}).run, ApplyOptions{})

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.Internal, reason)
	assert.Zero(t, s.planned, "nothing is read without the locks")
}

func TestApply_NeedsARunner(t *testing.T) {
	src, dir := liveSources(t, v035Cluster())
	_, err := Apply(context.Background(), src, holdLocks(t, dir), nil, ApplyOptions{})
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument))
}

func TestApplyHop_UnknownKindIsInternal(t *testing.T) {
	src, dir := liveSources(t, v035Cluster())
	err := ApplyHop(context.Background(), src, holdLocks(t, dir), (&fakeRunner{}).run, Hop{Kind: "teleport"})
	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.Internal, reason)

	_, err = HopChecks(clusterShape("1.33.4", "1.18.1"), fixtureMatrix(), Hop{Kind: "teleport"})
	require.Error(t, err)
}

func TestDryRun_ChecksTheNextHop(t *testing.T) {
	src, dir := liveSources(t, v035Cluster())

	res, err := DryRun(context.Background(), src, Options{})

	require.NoError(t, err)
	require.NotNil(t, res.Next)
	assert.Equal(t, res.Plan.Hops[0], *res.Next)
	assert.NotEmpty(t, res.Checks)
	assert.Empty(t, stateFiles(t, dir), "a dry run changes nothing")
}

func TestWithKubeClient_BoundsEachRequest(t *testing.T) {
	orig := newKubeClient
	t.Cleanup(func() { newKubeClient = orig })
	var got []kube.ClientOption
	newKubeClient = func(opts ...kube.ClientOption) (*kube.Client, error) {
		got = opts
		return &kube.Client{}, nil
	}

	ctx, err := withKubeClient(context.Background())

	require.NoError(t, err)
	assert.Len(t, got, 1, "the hop client is created with a request timeout")
	_, err = kube.ClientFromContext(ctx)
	assert.NoError(t, err)
}
