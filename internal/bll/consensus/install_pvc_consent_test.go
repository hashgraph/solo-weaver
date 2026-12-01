// SPDX-License-Identifier: Apache-2.0

package consensus

import (
	"context"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/bll"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// strandedPVCClient lists one PVC of the saved volume, which an emptydir install does not mount.
type strandedPVCClient struct{ pvc unstructured.Unstructured }

func (f *strandedPVCClient) ResourceExists(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

func (f *strandedPVCClient) GetResource(context.Context, string, string, string, string) (*unstructured.Unstructured, bool, error) {
	return nil, false, nil
}

func (f *strandedPVCClient) List(context.Context, kube.ResourceKind, string, kube.WaitOptions) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{f.pvc}}, nil
}

func (f *strandedPVCClient) ResizePVC(context.Context, string, string, string) error { return nil }

func (f *strandedPVCClient) DeletePVCWithUID(context.Context, string, string, string) error {
	return nil
}

func (f *strandedPVCClient) WaitForResource(context.Context, kube.ResourceKind, string, string, kube.CheckFunc, time.Duration) error {
	return nil
}

func strandedPVC(namespace string) unstructured.Unstructured {
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"accessModes": []interface{}{"ReadWriteOnce"},
			"resources":   map[string]interface{}{"requests": map[string]interface{}{"storage": "500Gi"}},
		},
	}}
	obj.SetName(models.ConsensusCapsuleName(models.ConsensusOrbitName(namespace), 3) + "-" + models.ConsensusVolumeSaved)
	obj.SetUID("uid-saved")
	obj.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by":    "solo-operator",
		"operator.solo.hiero.org/orbit":   models.ConsensusOrbitName(namespace),
		"operator.solo.hiero.org/node-id": "3",
		"volume-type":                     models.ConsensusVolumeSaved,
	})
	return obj
}

// findStep returns the step with id in the built workflow, or nil.
func findStep(stp automa.Step, id string) automa.Step {
	if stp.Id() == id {
		return stp
	}
	if wf, ok := stp.(automa.Workflow); ok {
		for _, s := range wf.Steps() {
			if found := findStep(s, id); found != nil {
				return found
			}
		}
	}
	return nil
}

// #1475: --force, --non-interactive and the prompt consent pass through PrepareEffectiveInputs
// and BuildWorkflow to the PVC precheck. A test fails if one of them is dropped on the way.
func TestInstall_PVCConsentReachesPrecheck(t *testing.T) {
	const ns = "orbit-ns"
	pvc := strandedPVC(ns)
	ref := models.ConsensusPVCRef{Name: pvc.GetName(), UID: "uid-saved"}

	origKeys, origPVC := newKeyCluster, consensusPVCProvider
	newKeyCluster = func() (keyCluster, error) { return newFakeKeyClient(), nil }
	consensusPVCProvider = func(context.Context) (pvcplan.Client, error) { return &strandedPVCClient{pvc: pvc}, nil }
	t.Cleanup(func() { newKeyCluster, consensusPVCProvider = origKeys, origPVC })

	cases := []struct {
		name   string
		change func(*models.UserInputs[models.ConsensusNodeInputs])
		want   automa.TypeStatus
	}{
		{"no consent stops", func(*models.UserInputs[models.ConsensusNodeInputs]) {}, automa.StatusFailed},
		{"--force", func(in *models.UserInputs[models.ConsensusNodeInputs]) { in.Common.Force = true }, automa.StatusSuccess},
		{"--non-interactive", func(in *models.UserInputs[models.ConsensusNodeInputs]) { in.Common.NonInteractive = true }, automa.StatusSuccess},
		{"accepted at the unmounted prompt", func(in *models.UserInputs[models.ConsensusNodeInputs]) {
			in.Custom.AcceptedUnmountedPVCs = []models.ConsensusPVCRef{ref}
		}, automa.StatusSuccess},
		{"--recreate-pvcs not confirmed stops", func(in *models.UserInputs[models.ConsensusNodeInputs]) {
			in.Custom.RecreatePVCs = true
		}, automa.StatusFailed},
		{"--recreate-pvcs confirmed at the prompt", func(in *models.UserInputs[models.ConsensusNodeInputs]) {
			in.Custom.RecreatePVCs = true
			in.Custom.ConfirmedPVCRemovals = []models.ConsensusPVCRef{ref}
		}, automa.StatusSuccess},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := rsl.NewConsensusNodeRuntimeResolver(models.Config{}, nil, nil, time.Minute)
			require.NoError(t, err)
			h, err := NewInstallHandler(bll.BaseHandler[models.ConsensusNodeInputs]{}, r.(*rsl.ConsensusNodeRuntimeResolver))
			require.NoError(t, err)

			in := models.UserInputs[models.ConsensusNodeInputs]{
				Custom: models.ConsensusNodeInputs{
					Namespace: ns, NodeId: 3,
					ConsensusImageRepo: "repo", ConsensusImageTag: "v0.74.2", LedgerId: "0x00",
					SigningSecret: "s", GrpcTlsSecret: "g", AdminKeySecret: "a",
				},
			}
			tc.change(&in)
			resolved, err := h.PrepareEffectiveInputs(models.Intent{}, in)
			require.NoError(t, err)

			cluster := state.State{ClusterState: state.ClusterState{Created: true}}
			wb, err := h.BuildWorkflow(cluster, *resolved)
			require.NoError(t, err)
			wf, err := wb.Build()
			require.NoError(t, err)
			step := findStep(wf, steps.PrecheckConsensusPVCsStepId)
			require.NotNil(t, step, "the install workflow has no PVC precheck step")
			rpt := step.Execute(context.Background())
			require.NotNil(t, rpt)
			assert.Equal(t, tc.want, rpt.Status, "%v", rpt.Error)
		})
	}
}
