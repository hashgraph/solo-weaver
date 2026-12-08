// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func runReconcile(t *testing.T, fake *fakePVCClient, in models.ConsensusNodeInputs, force bool) *automa.Report {
	t.Helper()
	return runReconcileWithCheck(t, fake, in, force, func(context.Context) error { return nil })
}

func runReconcileWithCheck(t *testing.T, fake *fakePVCClient, in models.ConsensusNodeInputs, force bool, check func(context.Context) error) *automa.Report {
	t.Helper()
	step, err := reconcileConsensusPVCs(in, force, fake.provider(), check, nil).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func TestReconcileConsensusPVCs_ExpandResizesWithoutWait(t *testing.T) {
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": true}}
	rpt := runReconcile(t, fake, expandInputs(), false)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Equal(t, []string{"resize:" + savedPVC + ":1Ti"}, fake.calls)
	assert.Equal(t, "PVC "+savedPVC+" expansion from 500Gi to 1Ti requested (--expand-pvcs); the data is kept",
		rpt.Metadata[models.ReportMetaWarning], "the end summary names the expanded PVC")
}

func TestReconcileConsensusPVCs_ExpandRevalidates(t *testing.T) {
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": false}}
	rpt := runReconcile(t, fake, expandInputs(), false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.calls)
}

func TestReconcileConsensusPVCs_RecreateWithoutConsentDeletesNothing(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}}
	rpt := runReconcile(t, fake, in, false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "--recreate-pvcs was not confirmed")
	assert.Empty(t, fake.calls)
}

func TestReconcileConsensusPVCs_PVCAddedAfterPromptDeletesNothing(t *testing.T) {
	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	logs := withUID(pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"), "uid-logs")
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{saved, logs}}

	rpt := runReconcile(t, fake, confirmedRecreateInputs(saved), false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.True(t, errorx.IsOfType(rpt.Error, errorx.IllegalState))
	assert.Contains(t, rpt.Error.Error(), "not in the list you confirmed for --recreate-pvcs, so no PVC is changed: orbit-consensus-0-logs (5Gi)")
	assert.NotContains(t, rpt.Error.Error(), savedPVC, "the confirmed PVC is not named")
	assert.Contains(t, hintsOf(rpt.Error), "The PVCs changed after the prompt. Run install again to confirm the current list")
	assert.Empty(t, fake.calls, "no PVC is deleted, also not the confirmed one")
}

func TestReconcileConsensusPVCs_PVCCreatedAgainAfterPromptDeletesNothing(t *testing.T) {
	confirmed := withUID(savedPVCObj("500Gi", "standard"), "uid-old")
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{withUID(savedPVCObj("500Gi", "standard"), "uid-new")}}

	rpt := runReconcile(t, fake, confirmedRecreateInputs(confirmed), false)
	require.Equal(t, automa.StatusFailed, rpt.Status, "the same name and size with a new UID is a different PVC")
	assert.Empty(t, fake.calls)
}

// The PVC is created again between the reconcile read and the delete: the UID precondition keeps it.
func TestReconcileConsensusPVCs_PVCReplacedAtDeleteIsKept(t *testing.T) {
	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	fake := &fakePVCClient{
		pvcs:        []unstructured.Unstructured{saved},
		deleteErrOn: savedPVC,
		deleteErr:   kube.ErrPVCReplaced.New("PVC ns/%s is not the checked PVC (its UID changed), so it is kept", savedPVC),
	}
	rpt := runReconcile(t, fake, confirmedRecreateInputs(saved), false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.True(t, errorx.IsOfType(rpt.Error, kube.ErrPVCReplaced))
	assert.Contains(t, hintsOf(rpt.Error), "The PVCs changed after the prompt. Run install again to confirm the current list")
	assert.NotContains(t, hintsOf(rpt.Error), "Re-run install once the PVC is gone")
	assert.Equal(t, []string{"delete:" + savedPVC}, fake.calls, "no wait after a rejected delete")
	assert.Equal(t, "PVC "+savedPVC+" (500Gi) and its data kept; the delete request failed", rpt.Metadata[models.ReportMetaWarning])
}

func TestReconcileConsensusPVCs_FewerPVCsThanConfirmedDeletes(t *testing.T) {
	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	logs := withUID(pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"), "uid-logs")
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{saved}}

	rpt := runReconcile(t, fake, confirmedRecreateInputs(saved, logs), false)
	require.Equal(t, automa.StatusSuccess, rpt.Status, rpt.Error)
	assert.Equal(t, []string{"delete:" + savedPVC, "wait:" + savedPVC}, fake.calls)
	assert.Equal(t, []string{"uid-saved"}, fake.deletedUIDs, "the delete is bound to the checked UID")
}

func TestReconcileConsensusPVCs_RecreateDeletesOnlyPlannedPVCs(t *testing.T) {
	cfg := models.ConsensusVolumeConfig{}
	cfg.SetVolume(models.ConsensusVolumeSaved, models.ConsensusVolumeSpec{Type: models.VolumeBackingPVC, Size: "1Ti"})
	cfg.SetVolume(models.ConsensusVolumeState, models.ConsensusVolumeSpec{Type: models.VolumeBackingPVC, Size: "100Gi"})
	saved := savedPVCObj("500Gi", "standard")                                      // differs: deleted
	logs := pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce") // stranded: deleted
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0, Volumes: cfg, RecreatePVCs: true,
		ConfirmedPVCRemovals: refs(saved, logs)}

	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{
		saved,
		pvcObj(models.ConsensusVolumeState, "100Gi", "standard", "ReadWriteOnce"), // matches: kept
		logs,
	}}
	rpt := runReconcile(t, fake, in, false)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Equal(t, []string{
		"delete:" + savedPVC, "wait:" + savedPVC,
		"delete:orbit-consensus-0-logs", "wait:orbit-consensus-0-logs",
	}, fake.calls)
	assert.Equal(t,
		"PVC "+savedPVC+" (500Gi) and its data deleted (--recreate-pvcs); the operator creates it again with the requested settings\n"+
			"PVC orbit-consensus-0-logs (5Gi) and its data deleted (--recreate-pvcs)",
		rpt.Metadata[models.ReportMetaWarning], "the end summary names each deleted PVC")
}

func TestReconcileConsensusPVCs_PartialDeleteReportsDeletedPVCs(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{
		pvcs: []unstructured.Unstructured{
			savedPVCObj("500Gi", "standard"),
			pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"),
		},
		waitErr:   errors.New("timed out"),
		waitErrOn: savedPVC, // logs is deleted first
	}
	rpt := runReconcile(t, fake, in, true)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, "PVC orbit-consensus-0-logs (5Gi) and its data deleted (--recreate-pvcs)\n"+
		"PVC "+savedPVC+" (500Gi) delete requested (--recreate-pvcs) but not confirmed; expect its data to be lost",
		rpt.Metadata[models.ReportMetaWarning], "a failed run still names the PVCs it deleted")
}

func TestReconcileConsensusPVCs_DeleteWaitTimeoutFails(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, waitErr: errors.New("timed out")}
	rpt := runReconcile(t, fake, in, true)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, hintsOf(rpt.Error), "See what still uses the PVC (Used By): kubectl -n ns describe pvc "+savedPVC)
}

func TestReconcileConsensusPVCs_RecreateStopsWhenCapsuleExists(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, capsuleExists: true}
	rpt := runReconcile(t, fake, in, true)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.calls)
}

// The recreate case is in TestReconcileConsensusPVCs_RejectedDryRunDeletesNothing.
func TestReconcileConsensusPVCs_FailedCheckBlocksExpand(t *testing.T) {
	checkErr := errorx.RejectedOperation.New("admission denied")
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": true}}

	rpt := runReconcileWithCheck(t, fake, expandInputs(), true, func(context.Context) error { return checkErr })
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.ErrorIs(t, rpt.Error, checkErr)
	assert.Empty(t, fake.calls, "no PVC may change when the check fails")
	assert.Empty(t, rpt.Metadata[models.ReportMetaWarning])
}

func TestReconcileConsensusPVCs_CheckRunsBeforeFirstChange(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}}
	rpt := runReconcileWithCheck(t, fake, in, true, func(context.Context) error {
		fake.calls = append(fake.calls, "check")
		return nil
	})
	require.Equal(t, automa.StatusSuccess, rpt.Status, rpt.Error)
	assert.Equal(t, []string{"check", "delete:" + savedPVC, "wait:" + savedPVC}, fake.calls)
}

// A re-run after a failed install: the deleted PVC is gone, so the plan has no change
// left and needs no dry-run.
func TestReconcileConsensusPVCs_ReRunAfterDeleteConverges(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{}
	ran := false
	rpt := runReconcileWithCheck(t, fake, in, false, func(context.Context) error { ran = true; return nil })
	require.Equal(t, automa.StatusSuccess, rpt.Status, rpt.Error)
	assert.False(t, ran, "a plan with no change needs no dry-run")
	assert.Empty(t, fake.calls)
}

// The issue's case: the second of three deletes fails.
func TestReconcileConsensusPVCs_SecondOfThreeDeletesFails(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{
		pvcs: []unstructured.Unstructured{
			pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"),
			savedPVCObj("500Gi", "standard"),
			pvcObj(models.ConsensusVolumeState, "100Gi", "standard", "ReadWriteOnce"),
		},
		waitErr:   errors.New("timed out"),
		waitErrOn: savedPVC, // deleted second, after logs
	}
	deleted := &pvcplan.Deleted{}
	step, err := reconcileConsensusPVCs(in, true, fake.provider(), func(context.Context) error { return nil }, deleted).Build()
	require.NoError(t, err)
	rpt := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []string{
		"delete:orbit-consensus-0-logs", "wait:orbit-consensus-0-logs",
		"delete:" + savedPVC, "wait:" + savedPVC,
	}, fake.calls, "the state PVC is kept")
	assert.Equal(t, []string{
		"PVC orbit-consensus-0-logs (5Gi) and its data deleted (--recreate-pvcs)",
		"PVC " + savedPVC + " (500Gi) delete requested (--recreate-pvcs) but not confirmed; expect its data to be lost",
		"PVC orbit-consensus-0-state (100Gi) and its data kept; not deleted after the earlier delete failed",
	}, strings.Split(rpt.Metadata[models.ReportMetaWarning], "\n"), "the summary names each PVC")
	assert.Equal(t, []string{"orbit-consensus-0-logs"}, deleted.Names(), "only a confirmed delete is recorded")
}

func TestReconcileConsensusPVCs_FailedDeleteRequestKeepsPVC(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{
		pvcs: []unstructured.Unstructured{
			pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"),
			savedPVCObj("500Gi", "standard"),
		},
		deleteErrOn: "orbit-consensus-0-logs",
	}
	rpt := runReconcile(t, fake, in, true)

	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []string{"delete:orbit-consensus-0-logs"}, fake.calls)
	assert.Equal(t, []string{
		"PVC orbit-consensus-0-logs (5Gi) and its data kept; the delete request failed",
		"PVC " + savedPVC + " (500Gi) and its data kept; not deleted after the earlier delete failed",
	}, strings.Split(rpt.Metadata[models.ReportMetaWarning], "\n"))
}

func TestReconcileConsensusPVCs_ForeignPVCKeepsOwnPVCs(t *testing.T) {
	saved := foreignPVCs()["no labels"]()
	logs := pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce")
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{logs, saved}}

	in.ConfirmedPVCRemovals = refs(logs, saved)
	rpt := runReconcile(t, fake, in, false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), foreignPVCMsg+savedPVC+" (500Gi)")
	assert.NotContains(t, rpt.Error.Error(), "orbit-consensus-0-logs", "only the foreign PVC is named")
	assert.Empty(t, fake.calls, "a plan with one foreign PVC changes no PVC")
}

func TestReconcileConsensusPVCs_RecreateUnreadablePVCChangesNothing(t *testing.T) {
	for name, tc := range unreadablePVCs() {
		t.Run(name, func(t *testing.T) {
			pvc := tc.build()
			in := pvcChangeCases(pvc)["recreate"]
			fake := &fakePVCClient{pvcs: []unstructured.Unstructured{pvc}}
			for _, rpt := range []*automa.Report{runPrecheck(t, fake, in, true, false), runReconcile(t, fake, in, true)} {
				require.Equal(t, automa.StatusFailed, rpt.Status)
				assert.True(t, errorx.IsOfType(rpt.Error, errorx.IllegalState))
				assert.Contains(t, rpt.Error.Error(), unreadablePVCMsg+savedPVC+" ("+tc.why+")")
				reason, _ := errx.ReasonOf(rpt.Error)
				assert.Equal(t, reasons.PreconditionNotMet, reason)
				assert.Contains(t, hintsOf(rpt.Error), "Inspect the PVCs: kubectl -n ns get pvc "+savedPVC+" -o yaml")
			}
			assert.Empty(t, fake.calls)
		})
	}
}

// --expand-pvcs takes only a grow-only drift, so only a PVC without a UID reaches the check;
// the others are drifts. No case resizes the PVC.
func TestReconcileConsensusPVCs_ExpandUnreadablePVCChangesNothing(t *testing.T) {
	for name, tc := range unreadablePVCs() {
		t.Run(name, func(t *testing.T) {
			fake := &fakePVCClient{pvcs: []unstructured.Unstructured{tc.build()}, expandable: map[string]bool{"standard": true}}
			rpt := runReconcile(t, fake, expandInputs(), false)
			if name == "no UID" {
				require.Equal(t, automa.StatusFailed, rpt.Status)
				assert.Contains(t, rpt.Error.Error(), unreadablePVCMsg+savedPVC+" (no UID)")
			}
			assert.Empty(t, fake.calls)
		})
	}
}
