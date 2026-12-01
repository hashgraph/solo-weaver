// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// fakePVCClient is an in-memory ConsensusPVCClient. `expandable` maps a
// StorageClass name to its allowVolumeExpansion; `classNoField` are classes
// without that field; `calls` records the changes in order.
type fakePVCClient struct {
	pvcs          []unstructured.Unstructured
	capsuleExists bool
	expandable    map[string]bool
	classNoField  []string
	calls         []string
	waitErr       error
	waitErrOn     string // when set, only the wait for this PVC fails
	deleteErrOn   string // when set, the delete request for this PVC fails
	deleteErr     error  // the error for deleteErrOn; nil means a connection error
	deletedUIDs   []string
}

func (f *fakePVCClient) ResourceExists(_ context.Context, _, kind, _, name string) (bool, error) {
	if kind == "StorageClass" {
		_, ok := f.expandable[name]
		return ok || slices.Contains(f.classNoField, name), nil
	}
	return f.capsuleExists, nil
}

func (f *fakePVCClient) List(context.Context, kube.ResourceKind, string, kube.WaitOptions) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{Items: f.pvcs}, nil
}

func (f *fakePVCClient) GetResourceNestedBool(_ context.Context, _, _, _, name string, _ ...string) (bool, bool, error) {
	v, ok := f.expandable[name]
	return v, ok, nil
}

func (f *fakePVCClient) ResizePVC(_ context.Context, _, name, size string) error {
	f.calls = append(f.calls, "resize:"+name+":"+size)
	return nil
}

func (f *fakePVCClient) DeletePVCWithUID(_ context.Context, _, name, uid string) error {
	f.calls = append(f.calls, "delete:"+name)
	f.deletedUIDs = append(f.deletedUIDs, uid)
	if name == f.deleteErrOn {
		if f.deleteErr != nil {
			return f.deleteErr
		}
		return errors.New("connection refused")
	}
	return nil
}

func (f *fakePVCClient) WaitForResource(_ context.Context, _ kube.ResourceKind, _, name string, _ kube.CheckFunc, _ time.Duration) error {
	f.calls = append(f.calls, "wait:"+name)
	if f.waitErrOn != "" && name != f.waitErrOn {
		return nil
	}
	return f.waitErr
}

func (f *fakePVCClient) provider() ConsensusPVCProvider {
	return func(context.Context) (ConsensusPVCClient, error) { return f, nil }
}

const savedPVC = "orbit-consensus-0-saved"

// pvcObj builds a Bound PVC for the given volume of node 0 in orbit "orbit", with a UID, the
// labels that solo-operator sets and a capacity equal to its size.
func pvcObj(volume, size, storageClass string, accessModes ...string) unstructured.Unstructured {
	modes := make([]interface{}, 0, len(accessModes))
	for _, m := range accessModes {
		modes = append(modes, m)
	}
	spec := map[string]interface{}{
		"accessModes": modes,
		"resources":   map[string]interface{}{"requests": map[string]interface{}{"storage": size}},
	}
	if storageClass != "" {
		spec["storageClassName"] = storageClass
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]interface{}{
			"name":      models.ConsensusCapsuleName("orbit", 0) + "-" + volume,
			"namespace": "ns",
			"uid":       "uid-" + volume,
			"labels": map[string]interface{}{
				"app.kubernetes.io/managed-by":    "solo-operator",
				"app.kubernetes.io/part-of":       "consensus-node",
				"operator.solo.hiero.org/orbit":   "orbit",
				"operator.solo.hiero.org/node-id": "0",
				"volume-type":                     volume,
			},
		},
		"spec": spec,
		"status": map[string]interface{}{
			"phase":    "Bound",
			"capacity": map[string]interface{}{"storage": size},
		},
	}}
}

// withUID sets the PVC UID, which a prompt confirmation is bound to.
func withUID(obj unstructured.Unstructured, uid string) unstructured.Unstructured {
	obj.SetUID(types.UID(uid))
	return obj
}

// refs returns the confirmation refs of the given PVCs.
func refs(objs ...unstructured.Unstructured) []models.ConsensusPVCRef {
	out := make([]models.ConsensusPVCRef, 0, len(objs))
	for _, o := range objs {
		out = append(out, models.ConsensusPVCRef{Name: o.GetName(), UID: string(o.GetUID())})
	}
	return out
}

func savedPVCObj(size, storageClass string) unstructured.Unstructured {
	return pvcObj(models.ConsensusVolumeSaved, size, storageClass, "ReadWriteOnce")
}

// pvcInputs backs the saved volume with a PVC of the given settings; the other volumes are emptydir.
func pvcInputs(size, storageClass, accessMode string) models.ConsensusNodeInputs {
	cfg := models.ConsensusVolumeConfig{}
	cfg.SetVolume(models.ConsensusVolumeSaved, models.ConsensusVolumeSpec{
		Type: models.VolumeBackingPVC, Size: size, StorageClass: storageClass, AccessMode: accessMode,
	})
	return models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0, Volumes: cfg}
}

// emptyDirInputs leaves every volume emptydir.
func emptyDirInputs() models.ConsensusNodeInputs {
	return models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}
}

func runPrecheck(t *testing.T, fake *fakePVCClient, in models.ConsensusNodeInputs, force, nonInteractive bool) *automa.Report {
	t.Helper()
	step, err := PrecheckConsensusPVCs(in, force, nonInteractive, fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func runPVCPrecheck(t *testing.T, in models.ConsensusNodeInputs, force, nonInteractive bool, pvcs ...unstructured.Unstructured) *automa.Report {
	t.Helper()
	return runPrecheck(t, &fakePVCClient{pvcs: pvcs}, in, force, nonInteractive)
}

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

// --- PrecheckConsensusPVCs: drift and stranded PVCs without flags ---

func TestPrecheckConsensusPVCs_FreshInstallPasses(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, false)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
}

func TestPrecheckConsensusPVCs_MatchingPVCPasses(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "fast-ssd", "ReadWriteOnce"), false, false,
		savedPVCObj("500Gi", "fast-ssd"))
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Empty(t, rpt.Metadata[models.ReportMetaWarning], "a matching PVC gives no warning")
}

func TestPrecheckConsensusPVCs_EqualQuantitiesPass(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, false, savedPVCObj("1024Gi", "standard"))
	assert.Equal(t, automa.StatusSuccess, rpt.Status, "1Ti and 1024Gi are the same size")
}

func TestPrecheckConsensusPVCs_EmptyStorageClassAcceptsClusterDefault(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "", ""), false, false, savedPVCObj("500Gi", "standard"))
	assert.Equal(t, automa.StatusSuccess, rpt.Status, "an empty request means the cluster default class")
}

func TestPrecheckConsensusPVCs_SizeDriftStops(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)

	msg := rpt.Error.Error()
	assert.Contains(t, msg, savedPVC)
	assert.Contains(t, msg, "size is 500Gi, requested 1Ti")

	hints := hintsOf(rpt.Error)
	assert.Contains(t, hints, "To keep the existing PVCs, install with their current values: --volume name=saved,size=500Gi")
	assert.Contains(t, hints, "Pass --expand-pvcs to grow "+savedPVC+" (the StorageClass must allow volume expansion; the data is kept)")
	assert.Contains(t, hints, "Pass --recreate-pvcs to delete these PVCs and create them with the requested settings (this deletes their data)")
	assert.Contains(t, hints, "Pass --force to reuse the existing PVCs as they are")
}

func TestPrecheckConsensusPVCs_ShrinkHasNoExpandHint(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("100Gi", "", ""), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)
	for _, h := range hintsOf(rpt.Error) {
		assert.NotContains(t, h, "--expand-pvcs", "a PVC cannot shrink")
	}
}

func TestPrecheckConsensusPVCs_StorageClassDriftStops(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "fast-ssd", ""), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "storageClass is standard, requested fast-ssd")
	assert.Contains(t, hintsOf(rpt.Error), "To keep the existing PVCs, install with their current values: --volume name=saved,storageClass=standard")
}

func TestPrecheckConsensusPVCs_AccessModeDriftStops(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "", "ReadWriteOncePod"), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "accessMode is ReadWriteOnce, requested ReadWriteOncePod")
}

func TestPrecheckConsensusPVCs_DriftWithForcePasses(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), true, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	// The TUI shows only report warnings on screen, not logs.
	assert.Equal(t, "PVC "+savedPVC+" is reused as it is (size is 500Gi, requested 1Ti); the requested settings have no effect",
		rpt.Metadata[models.ReportMetaWarning])
}

func TestPrecheckConsensusPVCs_DriftNonInteractiveStillStops(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, true, savedPVCObj("500Gi", "standard"))
	assert.Equal(t, automa.StatusFailed, rpt.Status, "only --force reuses a PVC that differs from the request")
}

func TestPrecheckConsensusPVCs_StrandedPVCStops(t *testing.T) {
	rpt := runPVCPrecheck(t, emptyDirInputs(), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)

	assert.Contains(t, rpt.Error.Error(), "saved is emptydir, but PVC "+savedPVC+" exists")
	hints := hintsOf(rpt.Error)
	assert.Contains(t, hints, "To keep the data, back the volumes with their PVCs again: --volume name=saved,type=pvc,size=500Gi,storageClass=standard,accessMode=ReadWriteOnce")
	assert.Contains(t, hints, "Pass --recreate-pvcs to delete these PVCs (this deletes their data)")
	assert.Contains(t, hints, "Pass --force or --non-interactive to install without this data (the PVCs are kept)")
}

func TestPrecheckConsensusPVCs_StrandedHostPathStops(t *testing.T) {
	cfg := models.ConsensusVolumeConfig{}
	cfg.SetVolume(models.ConsensusVolumeSaved, models.ConsensusVolumeSpec{Type: models.VolumeBackingHostPath})
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0, Volumes: cfg}

	rpt := runPVCPrecheck(t, in, false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "saved is hostpath")
}

func TestPrecheckConsensusPVCs_StrandedWithForceOrNonInteractivePasses(t *testing.T) {
	pvc := savedPVCObj("500Gi", "standard")
	want := "PVC " + savedPVC + " has data but is not mounted (saved is emptydir); the PVC is kept"
	for name, flags := range map[string][2]bool{"--force": {true, false}, "--non-interactive": {false, true}} {
		rpt := runPVCPrecheck(t, emptyDirInputs(), flags[0], flags[1], pvc)
		require.Equal(t, automa.StatusSuccess, rpt.Status, name)
		assert.Equal(t, want, rpt.Metadata[models.ReportMetaWarning], name)
	}
}

func TestPrecheckConsensusPVCs_StrandedAcceptedAtPromptPasses(t *testing.T) {
	pvc := savedPVCObj("500Gi", "standard")
	in := emptyDirInputs()
	in.AcceptedUnmountedPVCs = refs(pvc)
	rpt := runPVCPrecheck(t, in, false, false, pvc)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Contains(t, rpt.Metadata[models.ReportMetaWarning], "has data but is not mounted", "the warning still shows")
}

func TestPrecheckConsensusPVCs_AcceptUnmountedDoesNotSkipDrift(t *testing.T) {
	pvc := savedPVCObj("500Gi", "standard")
	in := pvcInputs("1Ti", "", "")
	in.AcceptedUnmountedPVCs = refs(pvc)
	rpt := runPVCPrecheck(t, in, false, false, pvc)
	assert.Equal(t, automa.StatusFailed, rpt.Status, "only --force reuses a changed PVC")
}

// #1473: an unmounted PVC that appears after the prompt was not accepted.
func TestPrecheckConsensusPVCs_StrandedNotInAcceptedListStops(t *testing.T) {
	saved := savedPVCObj("500Gi", "standard")
	stats := pvcObj(models.ConsensusVolumeStats, "1Gi", "standard", "ReadWriteOnce")
	in := emptyDirInputs()
	in.AcceptedUnmountedPVCs = refs(saved)

	rpt := runPVCPrecheck(t, in, false, false, saved, stats)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "stats is emptydir, but PVC orbit-consensus-0-stats exists")
	assert.NotContains(t, rpt.Error.Error(), savedPVC, "the accepted PVC is not named")
}

func TestPreviewConsensusPVCs_Unmounted(t *testing.T) {
	stats := pvcObj(models.ConsensusVolumeStats, "1Gi", "standard", "ReadWriteOnce")
	preview := func(in models.ConsensusNodeInputs, pvcs ...unstructured.Unstructured) ConsensusPVCPreview {
		p, err := PreviewConsensusPVCs(context.Background(), in, (&fakePVCClient{pvcs: pvcs}).provider())
		require.NoError(t, err)
		return p
	}

	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	p := preview(emptyDirInputs(), saved)
	assert.Equal(t, []string{"saved is emptydir, but PVC " + savedPVC + " exists"}, p.UnmountedLines)
	assert.Equal(t, refs(saved), p.Unmounted, "the accepted PVC is bound to its UID")
	assert.Equal(t, "--volume name=saved,type=pvc,size=500Gi,storageClass=standard,accessMode=ReadWriteOnce", p.Keep)

	p = preview(pvcInputs("500Gi", "standard", "ReadWriteOnce"), savedPVCObj("500Gi", "standard"))
	assert.Empty(t, p.Unmounted, "a mounted PVC is not reported")

	p = preview(pvcInputs("1Ti", "", ""), savedPVCObj("500Gi", "standard"), stats)
	assert.Empty(t, p.Unmounted, "no prompt when the precheck stops on a changed PVC first")

	in := emptyDirInputs()
	in.RecreatePVCs = true
	p = preview(in, savedPVCObj("500Gi", "standard"))
	assert.Empty(t, p.Unmounted, "--recreate-pvcs deletes the PVC; its own prompt covers it")
}

func TestPrecheckConsensusPVCs_IgnoresUnmanagedPVCs(t *testing.T) {
	other := savedPVCObj("500Gi", "standard")
	other.SetName(models.ConsensusCapsuleName("orbit", 1) + "-saved") // another node

	rpt := runPVCPrecheck(t, emptyDirInputs(), false, false,
		pvcObj("uc-data", "10Gi", "standard", "ReadWriteOnce"), other)
	assert.Equal(t, automa.StatusSuccess, rpt.Status, "uc-data and other nodes' PVCs are not checked")
}

// --- planPVCs: which flag takes which PVC ---

func TestPlanPVCs_Precedence(t *testing.T) {
	growOnly := pvcDrift{volume: "saved", grow: "1Ti", mismatches: []pvcMismatch{{field: "size"}}}
	shrink := pvcDrift{volume: "state", mismatches: []pvcMismatch{{field: "size"}}}
	growAndClass := pvcDrift{volume: "logs", grow: "10Gi", mismatches: []pvcMismatch{{field: "size"}, {field: "storageClass"}}}
	stranded := []pvcStranded{{volume: "stats"}}
	drifts := []pvcDrift{growOnly, shrink, growAndClass}

	none := planPVCs(drifts, stranded, false, false)
	assert.Len(t, none.drifts, 3)
	assert.Len(t, none.stranded, 1)
	assert.False(t, none.hasActions())

	expand := planPVCs(drifts, stranded, true, false)
	require.Len(t, expand.expand, 1, "--expand-pvcs takes only the grow-only drift")
	assert.Equal(t, "saved", expand.expand[0].volume)
	assert.Len(t, expand.drifts, 2)
	assert.Len(t, expand.stranded, 1)
	assert.Empty(t, expand.remove)

	recreate := planPVCs(drifts, stranded, false, true)
	assert.Empty(t, recreate.expand)
	assert.Len(t, recreate.remove, 4, "--recreate-pvcs takes every drift and stranded PVC")
	assert.Empty(t, recreate.drifts)
	assert.Empty(t, recreate.stranded)

	both := planPVCs(drifts, stranded, true, true)
	require.Len(t, both.expand, 1, "--expand-pvcs wins for a grow-only drift")
	assert.Equal(t, "saved", both.expand[0].volume)
	assert.Len(t, both.remove, 3)
	for _, r := range both.remove {
		assert.Equal(t, r.volume != "stats", r.recreated, "only a pvc-backed volume is created again")
	}
}

// --- --expand-pvcs ---

func expandInputs() models.ConsensusNodeInputs {
	in := pvcInputs("1Ti", "", "")
	in.ExpandPVCs = true
	return in
}

func TestPrecheckConsensusPVCs_ExpandPasses(t *testing.T) {
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": true}}
	rpt := runPrecheck(t, fake, expandInputs(), false, false)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Empty(t, fake.calls, "the precheck changes nothing")
}

func TestPrecheckConsensusPVCs_ExpandBlocked(t *testing.T) {
	notBound := savedPVCObj("500Gi", "standard")
	_ = unstructured.SetNestedField(notBound.Object, "Pending", "status", "phase")

	cases := []struct {
		name         string
		pvc          unstructured.Unstructured
		expandable   map[string]bool
		classNoField []string
		want         string
	}{
		{"class disallows expansion", savedPVCObj("500Gi", "standard"), map[string]bool{"standard": false}, nil, "StorageClass standard does not allow volume expansion"},
		{"class without the field", savedPVCObj("500Gi", "standard"), nil, []string{"standard"}, "StorageClass standard does not allow volume expansion"},
		{"class not found", savedPVCObj("500Gi", "standard"), nil, nil, "StorageClass standard not found"},
		{"no class", savedPVCObj("500Gi", ""), nil, nil, "the PVC has no StorageClass"},
		{"not bound", notBound, map[string]bool{"standard": true}, nil, "the PVC is Pending, not Bound"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Even with --force: a requested expand that cannot run must not be skipped.
			fake := &fakePVCClient{pvcs: []unstructured.Unstructured{tc.pvc}, expandable: tc.expandable, classNoField: tc.classNoField}
			rpt := runPrecheck(t, fake, expandInputs(), true, false)
			require.Equal(t, automa.StatusFailed, rpt.Status)
			assert.Contains(t, rpt.Error.Error(), tc.want)
			assert.Contains(t, hintsOf(rpt.Error), "To keep the PVCs, install with their current size: --volume name=saved,size=500Gi")
		})
	}
}

func TestPrecheckConsensusPVCs_ExpandBlockedWithBothFlagsDoesNotDelete(t *testing.T) {
	in := expandInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": false}}
	rpt := runPrecheck(t, fake, in, false, false)
	require.Equal(t, automa.StatusFailed, rpt.Status, "a failed expand never falls back to a delete")
	assert.Contains(t, hintsOf(rpt.Error), "Run install with --recreate-pvcs and without --expand-pvcs to delete these PVCs and create them again (this deletes their data)")
	assert.Empty(t, fake.calls)
}

func TestPrecheckConsensusPVCs_ExpandDoesNotCoverOtherDrift(t *testing.T) {
	in := pvcInputs("1Ti", "fast-ssd", "")
	in.ExpandPVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": true}}
	rpt := runPrecheck(t, fake, in, false, false)
	require.Equal(t, automa.StatusFailed, rpt.Status, "a class change cannot be expanded")
	assert.Contains(t, rpt.Error.Error(), "storageClass is standard, requested fast-ssd")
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

// --- --recreate-pvcs ---

func TestPrecheckConsensusPVCs_RecreatePasses(t *testing.T) {
	in := pvcInputs("500Gi", "fast-ssd", "")
	in.RecreatePVCs = true
	pvc := savedPVCObj("500Gi", "standard")
	in.ConfirmedPVCRemovals = refs(pvc)
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{pvc}}
	rpt := runPrecheck(t, fake, in, false, false)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Empty(t, fake.calls, "the precheck changes nothing")
}

func TestPrecheckConsensusPVCs_RecreateStopsWhenCapsuleExists(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, capsuleExists: true}
	rpt := runPrecheck(t, fake, in, true, false)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "while ConsensusCapsule")
	assert.Contains(t, hintsOf(rpt.Error), "Uninstall the node first: sudo solo-provisioner consensus node uninstall --experimental --namespace ns --node-id 0")
}

// #1471: only --force or a confirmed prompt allows the delete.
func TestPrecheckConsensusPVCs_RecreateWithoutConsentStops(t *testing.T) {
	for _, tc := range []struct {
		name           string
		nonInteractive bool
	}{
		{name: "prompt not confirmed"},
		{name: "--non-interactive", nonInteractive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := emptyDirInputs()
			in.RecreatePVCs = true
			fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}}
			rpt := runPrecheck(t, fake, in, false, tc.nonInteractive)
			require.Equal(t, automa.StatusFailed, rpt.Status)
			assert.True(t, errorx.IsOfType(rpt.Error, errorx.RejectedOperation))
			assert.Contains(t, rpt.Error.Error(), "--recreate-pvcs was not confirmed, so these PVCs and their data are kept: "+savedPVC+" (500Gi)")
			reason, _ := errx.ReasonOf(rpt.Error)
			assert.Equal(t, reasons.PreconditionNotMet, reason)
			assert.Contains(t, hintsOf(rpt.Error), "Check the PVCs: kubectl -n ns get pvc "+savedPVC)
			assert.Contains(t, hintsOf(rpt.Error), "Or pass --force to delete these PVCs without a prompt (this deletes their data)")
			assert.Empty(t, fake.calls)
		})
	}
}

func TestPrecheckConsensusPVCs_RecreateWithForcePasses(t *testing.T) {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}}
	rpt := runPrecheck(t, fake, in, true, true)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Empty(t, fake.calls, "the precheck changes nothing")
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

func TestPreviewConsensusPVCs_Remove(t *testing.T) {
	cfg := models.ConsensusVolumeConfig{}
	cfg.SetVolume(models.ConsensusVolumeSaved, models.ConsensusVolumeSpec{Type: models.VolumeBackingPVC, Size: "1Ti"})
	cfg.SetVolume(models.ConsensusVolumeState, models.ConsensusVolumeSpec{Type: models.VolumeBackingPVC, Size: "100Gi"})
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0, Volumes: cfg, RecreatePVCs: true}

	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	logs := withUID(pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"), "uid-logs")
	fake := &fakePVCClient{pvcs: []unstructured.Unstructured{
		saved, pvcObj(models.ConsensusVolumeState, "100Gi", "standard", "ReadWriteOnce"), logs,
	}}
	p, err := PreviewConsensusPVCs(context.Background(), in, fake.provider())
	require.NoError(t, err)
	assert.Equal(t, []string{savedPVC + " (500Gi)", "orbit-consensus-0-logs (5Gi)"}, p.RemoveLines, "a matching PVC is not listed")
	assert.Equal(t, refs(saved, logs), p.Remove)
	assert.Empty(t, fake.calls, "the lookup changes nothing")

	in.RecreatePVCs = false
	p, err = PreviewConsensusPVCs(context.Background(), in, fake.provider())
	require.NoError(t, err)
	assert.Empty(t, p.Remove)
}

// #1473: the prompt never asks about a delete that cannot run.
func TestPreviewConsensusPVCs_PlanThatCannotRunFails(t *testing.T) {
	recreate := emptyDirInputs()
	recreate.RecreatePVCs = true
	both := expandInputs()
	both.RecreatePVCs = true

	for _, tc := range []struct {
		name string
		in   models.ConsensusNodeInputs
		fake *fakePVCClient
		want string
	}{
		{"capsule exists", recreate, &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, capsuleExists: true}, "while ConsensusCapsule"},
		{"expand blocked", both, &fakePVCClient{pvcs: []unstructured.Unstructured{savedPVCObj("500Gi", "standard")}, expandable: map[string]bool{"standard": false}}, "--expand-pvcs cannot grow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PreviewConsensusPVCs(context.Background(), tc.in, tc.fake.provider())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			reason, _ := errx.ReasonOf(err)
			assert.Equal(t, reasons.PreconditionNotMet, reason)
		})
	}
}

// --- #1473: only the PVCs that the user confirmed are deleted ---

func confirmedRecreateInputs(confirmed ...unstructured.Unstructured) models.ConsensusNodeInputs {
	in := emptyDirInputs()
	in.RecreatePVCs = true
	in.ConfirmedPVCRemovals = refs(confirmed...)
	return in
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

func TestPrecheckConsensusPVCs_PVCAddedAfterPromptStops(t *testing.T) {
	saved := withUID(savedPVCObj("500Gi", "standard"), "uid-saved")
	logs := withUID(pvcObj(models.ConsensusVolumeLogs, "5Gi", "standard", "ReadWriteOnce"), "uid-logs")
	rpt := runPVCPrecheck(t, confirmedRecreateInputs(saved), false, false, saved, logs)
	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "not in the list you confirmed")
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

// --- the check before the first PVC change ---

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
	deleted := &DeletedPVCs{}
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

// --- #1474: change only this node's PVCs, never one with an unreadable UID, size or access modes ---

// withLabels replaces the PVC labels; nil removes them.
func withLabels(obj unstructured.Unstructured, labels map[string]string) unstructured.Unstructured {
	obj.SetLabels(labels)
	return obj
}

// withCapacity sets status.capacity; "" removes it.
func withCapacity(obj unstructured.Unstructured, capacity string) unstructured.Unstructured {
	if capacity == "" {
		unstructured.RemoveNestedField(obj.Object, "status", "capacity")
		return obj
	}
	_ = unstructured.SetNestedField(obj.Object, capacity, "status", "capacity", "storage")
	return obj
}

// foreignPVCs returns saved PVCs of node 0 that solo-operator did not create for that node.
func foreignPVCs() map[string]func() unstructured.Unstructured {
	relabel := func(key, value string) func() unstructured.Unstructured {
		return func() unstructured.Unstructured {
			obj := savedPVCObj("500Gi", "standard")
			labels := obj.GetLabels()
			labels[key] = value
			return withLabels(obj, labels)
		}
	}
	return map[string]func() unstructured.Unstructured{
		"no labels":     func() unstructured.Unstructured { return withLabels(savedPVCObj("500Gi", "standard"), nil) },
		"other manager": relabel("app.kubernetes.io/managed-by", "Helm"),
		"other orbit":   relabel("operator.solo.hiero.org/orbit", "other"),
		"other node":    relabel("operator.solo.hiero.org/node-id", "1"),
		"other volume":  relabel("volume-type", models.ConsensusVolumeState),
		"empty node id": relabel("operator.solo.hiero.org/node-id", ""),
	}
}

const foreignPVCMsg = "solo-operator did not create these PVCs for this node, so --expand-pvcs and --recreate-pvcs change no PVC without --force: "

// pvcChangeCases are installs that would resize (expand) or delete (recreate) the saved PVC.
func pvcChangeCases(pvc unstructured.Unstructured) map[string]models.ConsensusNodeInputs {
	recreate := emptyDirInputs()
	recreate.RecreatePVCs = true
	recreate.ConfirmedPVCRemovals = refs(pvc)
	return map[string]models.ConsensusNodeInputs{"expand": expandInputs(), "recreate": recreate}
}

func TestConsensusPVCs_ForeignPVCNeedsForce(t *testing.T) {
	for name, build := range foreignPVCs() {
		for flag, in := range pvcChangeCases(build()) {
			t.Run(name+"/"+flag, func(t *testing.T) {
				fake := &fakePVCClient{pvcs: []unstructured.Unstructured{build()}, expandable: map[string]bool{"standard": true}}
				for _, rpt := range []*automa.Report{runPrecheck(t, fake, in, false, false), runReconcile(t, fake, in, false)} {
					require.Equal(t, automa.StatusFailed, rpt.Status)
					assert.True(t, errorx.IsOfType(rpt.Error, errorx.IllegalState))
					assert.Contains(t, rpt.Error.Error(), foreignPVCMsg+savedPVC+" (500Gi)")
					reason, _ := errx.ReasonOf(rpt.Error)
					assert.Equal(t, reasons.PreconditionNotMet, reason)
					assert.Contains(t, hintsOf(rpt.Error), "Check who created the PVCs: kubectl -n ns get pvc "+savedPVC+" --show-labels")
					assert.Contains(t, hintsOf(rpt.Error), "If the PVCs are for this node, run install again with --force to change them (--force also skips the delete prompt)")
				}
				assert.Empty(t, fake.calls, "without --force, no PVC of another owner is changed")
			})
		}
	}
}

func TestConsensusPVCs_ForceChangesForeignPVC(t *testing.T) {
	want := map[string][]string{
		"expand":   {"resize:" + savedPVC + ":1Ti"},
		"recreate": {"delete:" + savedPVC, "wait:" + savedPVC},
	}
	warning := "PVC " + savedPVC + " is changed (--force), but solo-operator did not create it for this node (its labels do not match)"
	for name, build := range foreignPVCs() {
		for flag, in := range pvcChangeCases(build()) {
			t.Run(name+"/"+flag, func(t *testing.T) {
				fake := &fakePVCClient{pvcs: []unstructured.Unstructured{build()}, expandable: map[string]bool{"standard": true}}
				rpt := runPrecheck(t, fake, in, true, false)
				require.Equal(t, automa.StatusSuccess, rpt.Status)
				assert.Contains(t, strings.Split(rpt.Metadata[models.ReportMetaWarning], "\n"), warning)

				rpt = runReconcile(t, fake, in, true)
				require.Equal(t, automa.StatusSuccess, rpt.Status)
				assert.Equal(t, want[flag], fake.calls, "--force is the override for the owner check")
			})
		}
	}
}

func TestPrecheckConsensusPVCs_OwnPVCHasNoForceWarning(t *testing.T) {
	pvc := savedPVCObj("500Gi", "standard")
	for flag, in := range pvcChangeCases(pvc) {
		t.Run(flag, func(t *testing.T) {
			fake := &fakePVCClient{pvcs: []unstructured.Unstructured{pvc}, expandable: map[string]bool{"standard": true}}
			rpt := runPrecheck(t, fake, in, true, false)
			require.Equal(t, automa.StatusSuccess, rpt.Status)
			assert.NotContains(t, rpt.Metadata[models.ReportMetaWarning], "did not create it")
		})
	}
}

func TestPreviewConsensusPVCs_ForeignPVCFails(t *testing.T) {
	pvc := foreignPVCs()["no labels"]()
	in := emptyDirInputs()
	in.RecreatePVCs = true
	_, err := PreviewConsensusPVCs(context.Background(), in, (&fakePVCClient{pvcs: []unstructured.Unstructured{pvc}}).provider())
	require.Error(t, err, "the prompt never names a PVC of another owner")
	assert.Contains(t, err.Error(), foreignPVCMsg+savedPVC)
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

func TestPrecheckConsensusPVCs_ForeignMountedPVCWarns(t *testing.T) {
	want := "PVC " + savedPVC + " is mounted, but solo-operator did not create it for this node (its labels do not match); check: kubectl -n ns get pvc " + savedPVC + " --show-labels"

	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "standard", "ReadWriteOnce"), false, false, foreignPVCs()["no labels"]())
	require.Equal(t, automa.StatusSuccess, rpt.Status, "without a PVC flag, the install continues")
	assert.Equal(t, want, rpt.Metadata[models.ReportMetaWarning])

	rpt = runPVCPrecheck(t, pvcInputs("1Ti", "", ""), true, false, foreignPVCs()["other node"]())
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Contains(t, strings.Split(rpt.Metadata[models.ReportMetaWarning], "\n"), want, "--force reuses a changed PVC, so it is mounted")

	rpt = runPVCPrecheck(t, emptyDirInputs(), true, false, foreignPVCs()["no labels"]())
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.NotContains(t, rpt.Metadata[models.ReportMetaWarning], "is mounted", "an emptydir volume does not mount the PVC")
}

const unreadablePVCMsg = "--expand-pvcs and --recreate-pvcs change only PVCs whose UID, size and access modes can be read, so no PVC is changed: "

// unreadablePVCs returns saved PVCs of node 0 with a value that the PVC changes need.
func unreadablePVCs() map[string]struct {
	build func() unstructured.Unstructured
	why   string
} {
	type c = struct {
		build func() unstructured.Unstructured
		why   string
	}
	return map[string]c{
		"no UID": {func() unstructured.Unstructured { return withUID(savedPVCObj("500Gi", "standard"), "") }, "no UID"},
		"no access modes": {func() unstructured.Unstructured {
			obj := savedPVCObj("500Gi", "standard")
			unstructured.RemoveNestedField(obj.Object, "spec", "accessModes")
			return obj
		}, "no access modes"},
		"size not parsed": {func() unstructured.Unstructured { return savedPVCObj("lots", "standard") }, `size "lots" cannot be parsed`},
	}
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

func TestPrecheckConsensusPVCs_UnreadableSizeWithoutFlagsKeepsOldBehavior(t *testing.T) {
	pvc := savedPVCObj("lots", "standard")

	rpt := runPVCPrecheck(t, pvcInputs("500Gi", "", ""), false, false, pvc)
	require.Equal(t, automa.StatusFailed, rpt.Status, "a size that cannot be read is a drift")
	assert.Contains(t, rpt.Error.Error(), "size is lots, requested 500Gi")

	rpt = runPVCPrecheck(t, pvcInputs("500Gi", "", ""), true, false, pvc)
	require.Equal(t, automa.StatusSuccess, rpt.Status, "--force reuses the PVC as it is")
	assert.Contains(t, rpt.Metadata[models.ReportMetaWarning], "PVC "+savedPVC+" is reused as it is (size is lots, requested 500Gi)")
}

func TestPrecheckConsensusPVCs_InvalidRequestedSizeKeepsVolumeHint(t *testing.T) {
	rpt := runPVCPrecheck(t, pvcInputs("lots", "", ""), false, false, savedPVCObj("500Gi", "standard"))
	require.Equal(t, automa.StatusFailed, rpt.Status)
	reason, _ := errx.ReasonOf(rpt.Error)
	assert.Equal(t, reasons.InvalidArgument, reason)
	assert.Contains(t, hintsOf(rpt.Error), "Fix the --volume / --volumes-file entry for this volume")
}

func TestPrecheckConsensusPVCs_PendingExpansionWarns(t *testing.T) {
	pvc := withCapacity(savedPVCObj("1Ti", "standard"), "500Gi")
	rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, false, pvc)
	require.Equal(t, automa.StatusSuccess, rpt.Status)
	assert.Equal(t, "PVC "+savedPVC+" expansion to 1Ti is not finished (capacity is 500Gi); check: kubectl -n ns describe pvc "+savedPVC,
		rpt.Metadata[models.ReportMetaWarning])
}

func TestPrecheckConsensusPVCs_NoPendingExpansionWarning(t *testing.T) {
	for name, pvc := range map[string]unstructured.Unstructured{
		"capacity equal":      savedPVCObj("1Ti", "standard"),
		"capacity larger":     withCapacity(savedPVCObj("1Ti", "standard"), "1100Gi"),
		"no capacity":         withCapacity(savedPVCObj("1Ti", "standard"), ""),
		"unreadable capacity": withCapacity(savedPVCObj("1Ti", "standard"), "lots"),
	} {
		t.Run(name, func(t *testing.T) {
			rpt := runPVCPrecheck(t, pvcInputs("1Ti", "", ""), false, false, pvc)
			require.Equal(t, automa.StatusSuccess, rpt.Status)
			assert.Empty(t, rpt.Metadata[models.ReportMetaWarning])
		})
	}

	t.Run("deleted by --recreate-pvcs", func(t *testing.T) {
		in := pvcInputs("1Ti", "fast-ssd", "")
		in.RecreatePVCs = true
		rpt := runPVCPrecheck(t, in, true, false, withCapacity(savedPVCObj("1Ti", "standard"), "500Gi"))
		require.Equal(t, automa.StatusSuccess, rpt.Status)
		assert.NotContains(t, rpt.Metadata[models.ReportMetaWarning], "is not finished")
	})
}
