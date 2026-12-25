// SPDX-License-Identifier: Apache-2.0

package consensus

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/bll"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateConsensusPullSecretHosts_KnownHosts(t *testing.T) {
	c := &models.ConsensusNodeInputs{
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		UCImageRepo:        "ghcr.io/hashgraph/solo-operator/uc",
		ImagePullSecrets: models.PullSecretSelector{ByHost: map[string]string{
			"gcr.io":    "gcr-creds",
			"ghcr.io":   "ghcr-creds",
			"docker.io": "docker-creds",
		}},
		ConsensusImageSource: &models.ImageSource{
			Repositories: []models.ImageRepositoryRef{
				{Repository: "gcr.io/hedera-registry", ImageName: "consensus-node", ImageTag: "0.74.2"},
				{Repository: "docker.io/hashgraph", ImageName: "consensus-node", ImageTag: "0.74.2"},
			},
		},
	}
	// gcr.io + docker.io (source), ghcr.io (UC) are all known ⇒ no error.
	require.NoError(t, validateConsensusPullSecretHosts(c))
}

func TestValidateConsensusPullSecretHosts_BareDefaultAllowed(t *testing.T) {
	// A bare default has no host, so it is never rejected.
	c := &models.ConsensusNodeInputs{
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ImagePullSecrets:   models.PullSecretSelector{Default: "private-registry-creds", HasDefault: true},
	}
	require.NoError(t, validateConsensusPullSecretHosts(c))
}

func TestValidateConsensusPullSecretHosts_UnknownHostRejected(t *testing.T) {
	c := &models.ConsensusNodeInputs{
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		UCImageRepo:        "ghcr.io/hashgraph/solo-operator/uc",
		ImagePullSecrets:   models.PullSecretSelector{ByHost: map[string]string{"typo.example.com": "creds"}},
	}
	err := validateConsensusPullSecretHosts(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "typo.example.com")
}

func TestValidateConsensusNetworkIdentity(t *testing.T) {
	tests := []struct {
		name, ledger, chain, wantErr string
	}{
		{"hex ledger, decimal chain", "0x00", "295", ""},
		{"free-form long ledger", "ab" + strings.Repeat("cd", 31), "", ""},
		{"empty chain is allowed", "0x01", "", ""},
		{"empty ledger", "", "295", "ledger-id could not be resolved"},
		{"ledger with space", "0x 00", "295", "whitespace"},
		{"ledger with newline", "0x00\n", "295", "whitespace"},
		{"non-numeric chain", "0x00", "abc", "decimal"},
		{"negative chain", "0x00", "-1", "decimal"},
		{"hex chain", "0x00", "0x127", "decimal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConsensusNetworkIdentity(&models.ConsensusNodeInputs{LedgerId: tt.ledger, ChainId: tt.chain})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// capsuleNameRecorder records the capsule names that the key lookup reads.
type capsuleNameRecorder struct {
	*fakeKeyClient
	names []string
}

func (r *capsuleNameRecorder) GetResourceNestedString(ctx context.Context, apiVersion, kind, ns, name string, fields ...string) (string, error) {
	r.names = append(r.names, name)
	return r.fakeKeyClient.GetResourceNestedString(ctx, apiVersion, kind, ns, name, fields...)
}

// #1473: the install handler and the CLI PVC prompts use the same OrbitName.
func TestInstall_PrepareEffectiveInputs_UsesSharedOrbitName(t *testing.T) {
	rec := &capsuleNameRecorder{fakeKeyClient: newFakeKeyClient()}
	orig := newKeyCluster
	newKeyCluster = func() (keyCluster, error) { return rec, nil }
	t.Cleanup(func() { newKeyCluster = orig })

	r, err := rsl.NewConsensusNodeRuntimeResolver(models.Config{}, nil, nil, time.Minute)
	require.NoError(t, err)
	h, err := NewInstallHandler(bll.BaseHandler[models.ConsensusNodeInputs]{}, r.(*rsl.ConsensusNodeRuntimeResolver))
	require.NoError(t, err)

	in := models.UserInputs[models.ConsensusNodeInputs]{
		Custom: models.ConsensusNodeInputs{Namespace: "orbit-ns", NodeId: 3},
	}
	_, _ = h.PrepareEffectiveInputs(models.Intent{}, in) // only the capsule lookup matters

	require.NotEmpty(t, rec.names)
	want := models.ConsensusCapsuleName(models.ConsensusOrbitName("orbit-ns"), 3)
	for _, n := range rec.names {
		assert.Equal(t, want, n)
	}
}

// startPolicyClient serves only the capsule's spec.startPolicy and the CRD check.
type startPolicyClient struct {
	keyCluster
	live      string
	err       error
	reads     int
	crdAbsent bool
	crdErr    error
}

func (c *startPolicyClient) GetResourceNestedString(_ context.Context, _, _, _, _ string, _ ...string) (string, error) {
	c.reads++
	return c.live, c.err
}

func (c *startPolicyClient) CRDExists(_ context.Context, _ string) (bool, error) {
	return !c.crdAbsent, c.crdErr
}

func TestResolveStartPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, flag, live, want string
		wantReads              int
	}{
		{"flag wins, no read", "Auto", "Manual", "Auto", 0},
		{"empty keeps live Manual", "", "Manual", "Manual", 1},
		{"empty on a new node gives Auto", "", "", "Auto", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &startPolicyClient{live: tc.live}
			in := &models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns", StartPolicy: tc.flag}
			require.NoError(t, resolveStartPolicy(context.Background(), c, in))
			assert.Equal(t, tc.want, in.StartPolicy)
			assert.Equal(t, tc.wantReads, c.reads)
		})
	}

	t.Run("read error fails, so the policy is not reset", func(t *testing.T) {
		c := &startPolicyClient{err: errors.New("forbidden")}
		in := &models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns"}
		require.Error(t, resolveStartPolicy(context.Background(), c, in))
		assert.Empty(t, in.StartPolicy)
	})

	t.Run("read error with a failed CRD check fails", func(t *testing.T) {
		c := &startPolicyClient{err: errors.New("forbidden"), crdErr: errors.New("forbidden")}
		in := &models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns"}
		require.Error(t, resolveStartPolicy(context.Background(), c, in))
		assert.Empty(t, in.StartPolicy)
	})

	t.Run("missing CRD gives Auto, so the operator precheck reports it", func(t *testing.T) {
		c := &startPolicyClient{err: errors.New("no matches for kind"), crdAbsent: true}
		in := &models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns"}
		require.NoError(t, resolveStartPolicy(context.Background(), c, in))
		assert.Equal(t, models.StartPolicyAuto, in.StartPolicy)
	})
}

// flattenStepIDs lists the leaf step IDs of a workflow, in order, descending into phases.
func flattenStepIDs(t *testing.T, stp automa.Step) []string {
	t.Helper()
	wf, ok := stp.(automa.Workflow)
	if !ok {
		return []string{stp.Id()}
	}
	var ids []string
	for _, s := range wf.Steps() {
		ids = append(ids, flattenStepIDs(t, s)...)
	}
	return ids
}

// The reconcile wait runs after the apply and before the status report.
func TestInstall_BuildWorkflow_WaitsForReconcileAfterCreate(t *testing.T) {
	h := &InstallHandler{}
	cur := state.State{}
	cur.ClusterState.Created = true
	in := models.UserInputs[models.ConsensusNodeInputs]{
		Custom: models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns", NodeId: 0, ReconcileTimeout: time.Minute},
	}

	wb, err := h.BuildWorkflow(cur, in)
	require.NoError(t, err)
	wf, err := wb.Build()
	require.NoError(t, err)

	ids := flattenStepIDs(t, wf)
	n := len(ids)
	require.GreaterOrEqual(t, n, 3)
	assert.Equal(t, []string{
		steps.CreateConsensusCapsuleStepId,
		steps.WaitCapsuleReconciledStepId,
		steps.ReportCapsuleStatusStepId,
	}, ids[n-3:])
}

// A failed reconcile wait still records the node, so a later uninstall finds it.
func TestPatchConsensusNodeState_RecordsTheNodeAfterAFailedWait(t *testing.T) {
	full := &state.State{}
	in := models.UserInputs[models.ConsensusNodeInputs]{
		Custom: models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "ns", NodeId: 0, LedgerId: "0x01"},
	}
	failed := automa.StepFailureReport(steps.WaitCapsuleReconciledStepId, automa.WithError(errors.New("not reconciled")))

	require.NoError(t, patchConsensusNodeState()(full, in, failed))
	assert.Contains(t, full.ConsensusNodes, models.ConsensusNodeStateKey("ns", 0))
	assert.Contains(t, full.ConsensusOrbits, "ns")
}
