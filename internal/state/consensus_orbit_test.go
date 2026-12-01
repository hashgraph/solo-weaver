// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestConsensusOrbitStateFromSpec(t *testing.T) {
	spec := map[string]interface{}{
		"requireDigestOnDeploy": true,
		"deploymentModel":       "SingleKubernetesCluster",
		"network": map[string]interface{}{
			"ledgerId": "0x00", "chainId": "295",
			"realmId": int64(1), "shardId": float64(2),
		},
		"consensus": map[string]interface{}{
			"provisionerDaemonEnabled": true,
			"provisioningModel":        "InitContainerJava",
			"addressBook": map[string]interface{}{
				"externalAddresses": []interface{}{
					map[string]interface{}{"nodeId": int64(9), "nickName": "ext"},
				},
			},
		},
	}
	got := ConsensusOrbitStateFromSpec(spec)
	assert.True(t, got.ProvisionerDaemonEnabled)
	assert.True(t, got.RequireDigestOnDeploy)
	assert.Equal(t, "SingleKubernetesCluster", got.DeploymentModel)
	assert.Equal(t, "InitContainerJava", got.ProvisioningModel)
	assert.Equal(t, "0x00", got.LedgerId)
	assert.Equal(t, "295", got.ChainId)
	assert.Equal(t, 1, got.RealmId)
	assert.Equal(t, 2, got.ShardId)
	require.Len(t, got.ExternalAddresses, 1)
	assert.Equal(t, int64(9), got.ExternalAddresses[0].NodeId)
	assert.NotEmpty(t, got.ExternalAddresses[0].Digest)

	assert.Equal(t, ConsensusOrbitState{}, ConsensusOrbitStateFromSpec(nil), "an empty spec is all zero values")
}

func TestConsensusOrbitState_Diff(t *testing.T) {
	base := ConsensusOrbitState{LedgerId: "0x00", ChainId: "295"}

	t.Run("equal", func(t *testing.T) { assert.Empty(t, base.Diff(base)) })

	t.Run("empty chainId equals 0", func(t *testing.T) {
		assert.Empty(t, ConsensusOrbitState{LedgerId: "0x00"}.Diff(ConsensusOrbitState{LedgerId: "0x00", ChainId: "0"}))
	})

	t.Run("external addresses are matched by node id and digest", func(t *testing.T) {
		want := ConsensusOrbitState{ExternalAddresses: []OrbitExternalAddress{{NodeId: 1, Digest: "a"}, {NodeId: 2, Digest: "b"}}}
		live := ConsensusOrbitState{ExternalAddresses: []OrbitExternalAddress{{NodeId: 2, Digest: "x"}, {NodeId: 3, Digest: "c"}}}
		diffs := want.Diff(live)
		require.Len(t, diffs, 3)
		assert.Equal(t, "externalAddresses[1]", diffs[0].Field)
		assert.Equal(t, "absent", diffs[0].Live)
		assert.Equal(t, "externalAddresses[2]", diffs[1].Field)
		assert.Equal(t, "externalAddresses[3]", diffs[2].Field)
		assert.Equal(t, "present", diffs[2].Live)
	})
}

func TestConsensusOrbitState_YAMLRoundTrip(t *testing.T) {
	in := ConsensusOrbitState{
		ProvisionerDaemonEnabled: true, LedgerId: "0x00", ChainId: "295", RealmId: 1,
		ExternalAddresses: []OrbitExternalAddress{{NodeId: 4, Digest: "d"}},
	}
	b, err := yaml.Marshal(in)
	require.NoError(t, err)
	var out ConsensusOrbitState
	require.NoError(t, yaml.Unmarshal(b, &out))
	assert.Equal(t, in, out)
}

// TestConsensusOrbitState_Conflicts covers the fill-in semantics: an empty/zero
// live field is adoptable (not a conflict), only a live value that is set and
// differs from the desired one conflicts.
func TestConsensusOrbitState_Conflicts(t *testing.T) {
	desired := ConsensusOrbitState{ProvisionerDaemonEnabled: true, LedgerId: "0x00", ChainId: "295"}

	t.Run("minimal live orbit has no conflicts (all fillable)", func(t *testing.T) {
		assert.Empty(t, desired.Conflicts(ConsensusOrbitState{}))
	})

	t.Run("empty live fields are fillable even when desired sets them", func(t *testing.T) {
		live := ConsensusOrbitState{} // empty ledger/chain, daemon false
		assert.Empty(t, desired.Conflicts(live))
		// Diff still reports them so EnsureOrbit knows to apply (fill in).
		assert.NotEmpty(t, desired.Diff(live))
	})

	t.Run("live ledgerId set and different is a conflict", func(t *testing.T) {
		live := ConsensusOrbitState{LedgerId: "0x01"}
		c := desired.Conflicts(live)
		require.Len(t, c, 1)
		assert.Equal(t, "ledgerId", c[0].Field)
	})

	t.Run("live daemon true the desired wants false is a conflict", func(t *testing.T) {
		d := ConsensusOrbitState{LedgerId: "0x00", ChainId: "295"} // daemon false
		c := d.Conflicts(ConsensusOrbitState{ProvisionerDaemonEnabled: true, LedgerId: "0x00", ChainId: "295"})
		require.Len(t, c, 1)
		assert.Equal(t, "provisionerDaemonEnabled", c[0].Field)
	})

	t.Run("live daemon false is fillable (not a conflict) even when desired true", func(t *testing.T) {
		assert.Empty(t, desired.Conflicts(ConsensusOrbitState{LedgerId: "0x00", ChainId: "295"}))
	})

	t.Run("matching live orbit has no conflicts", func(t *testing.T) {
		assert.Empty(t, desired.Conflicts(desired))
	})
}
