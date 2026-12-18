// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func reconcileInputs() models.ConsensusNodeInputs {
	return models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}
}

var reconcileCapsuleName = models.ConsensusCapsuleName("orbit", 0)

// genCapsule is a capsule with the given generation, observedGeneration and phase.
// observed < 0 leaves status.observedGeneration unset.
func genCapsule(name string, gen, observed int64, phase string) *unstructured.Unstructured {
	status := map[string]any{"phase": phase}
	if observed >= 0 {
		status["observedGeneration"] = observed
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name, "generation": gen},
		"spec":     map[string]any{"nodeId": int64(0)},
		"status":   status,
	}}
}

func runReconcileWait(t *testing.T, fake *fakeCapsuleClient, timeout time.Duration) *automa.Report {
	t.Helper()
	old := capsuleReconcilePollInterval
	capsuleReconcilePollInterval = time.Millisecond
	t.Cleanup(func() { capsuleReconcilePollInterval = old })
	step, err := WaitConsensusCapsuleReconciled(reconcileInputs(), fake.provider(), timeout).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func TestWaitCapsuleReconciled_ReconciledByObservedGeneration(t *testing.T) {
	fake := &fakeCapsuleClient{resources: map[string]*unstructured.Unstructured{
		reconcileCapsuleName: genCapsule(reconcileCapsuleName, 2, 2, "Pending"),
	}}
	rpt := runReconcileWait(t, fake, time.Second)
	require.Equal(t, automa.StatusSuccess, rpt.Status, rpt.Error)
	assert.Equal(t, "Pending", rpt.Metadata["phase"], "any phase of the current generation is a success")
}

func TestWaitCapsuleReconciled_WaitsUntilTheOperatorCatchesUp(t *testing.T) {
	calls := 0
	fake := &fakeCapsuleClient{getFn: func(name string) (*unstructured.Unstructured, bool, error) {
		calls++
		if calls < 3 {
			return genCapsule(name, 2, 1, "Active"), true, nil
		}
		return genCapsule(name, 2, 2, "Stopped"), true, nil
	}}
	rpt := runReconcileWait(t, fake, time.Second)
	require.Equal(t, automa.StatusSuccess, rpt.Status, rpt.Error)
	assert.Equal(t, 3, calls)
}

// A --force reinstall keeps the phase of the old generation; it must not pass.
func TestWaitCapsuleReconciled_OldPhaseWithNewGenerationIsNotSuccess(t *testing.T) {
	fake := &fakeCapsuleClient{resources: map[string]*unstructured.Unstructured{
		reconcileCapsuleName: genCapsule(reconcileCapsuleName, 3, 2, "Active"),
	}}
	rpt := runReconcileWait(t, fake, 20*time.Millisecond)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "the solo-operator did not reconcile consensus node 0 in 20ms")
	assertReconcileHints(t, rpt.Error)
}

// The RBAC gap of #1526: the operator never writes status.
func TestWaitCapsuleReconciled_NoStatusTimesOut(t *testing.T) {
	fake := &fakeCapsuleClient{resources: map[string]*unstructured.Unstructured{
		reconcileCapsuleName: genCapsule(reconcileCapsuleName, 1, -1, ""),
	}}
	rpt := runReconcileWait(t, fake, 10*time.Millisecond)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assertReconcileHints(t, rpt.Error)
}

// The operator's own False conditions explain the timeout; True ones are left out.
func TestWaitCapsuleReconciled_TimeoutShowsFalseConditions(t *testing.T) {
	obj := genCapsule(reconcileCapsuleName, 2, 1, "Pending")
	obj.Object["status"].(map[string]any)["conditions"] = []any{
		map[string]any{"type": "NodeSettingsReady", "status": "True", "reason": "Found"},
		map[string]any{"type": "ApplicationPropertiesReady", "status": "False", "reason": "ConfigMapNotFound",
			"message": `referenced config "app-props" has no ConfigMap "app-props" yet`},
	}
	fake := &fakeCapsuleClient{resources: map[string]*unstructured.Unstructured{reconcileCapsuleName: obj}}
	rpt := runReconcileWait(t, fake, 10*time.Millisecond)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	msg := rpt.Error.Error()
	assert.Contains(t, msg, "did not reconcile consensus node 0")
	assert.Contains(t, msg, `condition ApplicationPropertiesReady=False (ConfigMapNotFound): referenced config "app-props" has no ConfigMap "app-props" yet`)
	assert.NotContains(t, msg, "NodeSettingsReady")
	assertReconcileHints(t, rpt.Error)
}

func TestCapsuleFalseConditions(t *testing.T) {
	assert.Nil(t, capsuleFalseConditions(nil))
	assert.Nil(t, capsuleFalseConditions(genCapsule("c", 1, -1, "")), "no conditions")

	obj := genCapsule("c", 1, -1, "")
	obj.Object["status"].(map[string]any)["conditions"] = []any{
		map[string]any{"type": "A", "status": "False"},
		"not-a-map",
		map[string]any{"type": "B", "status": "Unknown", "reason": "R"},
		map[string]any{"type": "C", "status": "False", "reason": "R"},
	}
	assert.Equal(t, []string{"A=False", "C=False (R)"}, capsuleFalseConditions(obj))
}

func TestWaitCapsuleReconciled_ZeroTimeoutSkipsTheWait(t *testing.T) {
	fake := &fakeCapsuleClient{}
	rpt := runReconcileWait(t, fake, 0)
	assert.Equal(t, automa.StatusSkipped, rpt.Status)
	assert.Equal(t, 0, fake.getCalls, "a skipped wait reads nothing")
}

// A skipped wait must not say that the operator reconciled the capsule.
func TestWaitCapsuleReconciled_SkipDoesNotClaimReconciled(t *testing.T) {
	orig := notify.As().StepCompletion
	t.Cleanup(func() { notify.SetDefault(&notify.Handler{StepCompletion: orig}) })
	var msgs []string
	notify.SetDefault(&notify.Handler{
		StepCompletion: func(_ context.Context, _ automa.Step, _ *automa.Report, msg string, _ ...interface{}) {
			msgs = append(msgs, msg)
		},
	})

	runReconcileWait(t, &fakeCapsuleClient{}, 0)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "skipped")
	assert.NotContains(t, msgs[0], "reconciled by")
}

func assertReconcileHints(t *testing.T, err error) {
	t.Helper()
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, _ := errx.Hints(err)
	require.Len(t, hints, 3)
	assert.Contains(t, hints[0], "kubectl -n solo-operator logs deploy/solo-operator-controller-manager")
	assert.Contains(t, hints[1], "kubectl -n ns describe consensuscapsule "+reconcileCapsuleName)
	assert.Contains(t, hints[2], "Do not install it again")
	assert.NotContains(t, strings.Join(hints, "\n"), "--allow-upgrade")
}

func TestWaitCapsuleReconciled_ReadErrorIsTheCause(t *testing.T) {
	fake := &fakeCapsuleClient{}
	fake.getFn = func(string) (*unstructured.Unstructured, bool, error) {
		return nil, false, errors.New("connection refused")
	}
	rpt := runReconcileWait(t, fake, 10*time.Millisecond)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "cannot read ConsensusCapsule "+reconcileCapsuleName)
	assert.Contains(t, rpt.Error.Error(), "connection refused")
	assert.NotContains(t, rpt.Error.Error(), "did not reconcile")
	reason, _ := errx.ReasonOf(rpt.Error)
	assert.Equal(t, reasons.K8sAPIFailed, reason)
	hints, _ := errx.Hints(rpt.Error)
	require.Len(t, hints, 2)
	assert.Contains(t, hints[0], "kubectl get nodes")
}

// A read error before the last read does not hide the operator as the cause.
func TestWaitCapsuleReconciled_OnlyTheLastReadExplainsTheTimeout(t *testing.T) {
	calls := 0
	fake := &fakeCapsuleClient{}
	fake.getFn = func(string) (*unstructured.Unstructured, bool, error) {
		calls++
		if calls == 1 {
			return nil, false, errors.New("connection refused")
		}
		return genCapsule(reconcileCapsuleName, 1, -1, ""), true, nil
	}
	rpt := runReconcileWait(t, fake, 50*time.Millisecond)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "did not reconcile consensus node 0")
	assertReconcileHints(t, rpt.Error)
}

func TestReportConsensusCapsuleStatus_UnreconciledIsNotPending(t *testing.T) {
	fake := &fakeCapsuleClient{
		existing:  map[string]string{reconcileCapsuleName: ""},
		resources: map[string]*unstructured.Unstructured{reconcileCapsuleName: genCapsule(reconcileCapsuleName, 2, 1, "")},
	}
	details := captureStepDetails(t)
	rpt := runReport(t, fake)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Equal(t, capsuleNotReconciledLabel, rpt.Metadata["phase"])
	assert.Equal(t, "false", rpt.Metadata["reconciled"])
	require.Len(t, *details, 1)
	assert.Contains(t, (*details)[0], "phase=not reconciled yet")
	assert.NotContains(t, (*details)[0], "Pending")
	assert.Contains(t, (*details)[0], "kubectl -n ns get consensuscapsule "+reconcileCapsuleName)
}

func TestReportConsensusCapsuleStatus_ReconciledKeepsThePhase(t *testing.T) {
	fake := &fakeCapsuleClient{
		existing:  map[string]string{reconcileCapsuleName: ""},
		resources: map[string]*unstructured.Unstructured{reconcileCapsuleName: genCapsule(reconcileCapsuleName, 2, 2, "")},
	}
	rpt := runReport(t, fake)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Equal(t, "Pending", rpt.Metadata["phase"])
	assert.Equal(t, "true", rpt.Metadata["reconciled"])
}

func runReport(t *testing.T, fake *fakeCapsuleClient) *automa.Report {
	t.Helper()
	step, err := ReportConsensusCapsuleStatus(reconcileInputs(), fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

// captureStepDetails records the StepDetail lines for the test.
func captureStepDetails(t *testing.T) *[]string {
	t.Helper()
	orig := notify.As().StepDetail
	t.Cleanup(func() { notify.SetDefault(&notify.Handler{StepDetail: orig}) })
	var lines []string
	notify.SetDefault(&notify.Handler{
		StepDetail: func(_ context.Context, _ automa.Step, msg string, _ ...interface{}) {
			lines = append(lines, msg)
		},
	})
	return &lines
}
