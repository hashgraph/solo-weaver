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

// TestConsensusOrbitState_Conflicts covers the fill-in semantics: a live field
// the Orbit does not hold is adoptable, only a held value that differs conflicts.
func TestConsensusOrbitState_Conflicts(t *testing.T) {
	desired := ConsensusOrbitState{ProvisionerDaemonEnabled: true, LedgerId: "0x00", ChainId: "295"}
	network := map[string]interface{}{"ledgerId": "0x00", "chainId": "295", "realmId": int64(0), "shardId": int64(0)}

	tests := []struct {
		name    string
		desired ConsensusOrbitState
		spec    map[string]interface{}
		want    []string
	}{
		{name: "empty spec (block-node Orbit) is all fillable", desired: desired, spec: map[string]interface{}{}},
		{name: "nil spec is all fillable", desired: desired, spec: nil},
		{name: "matching live Orbit", desired: desired, spec: map[string]interface{}{
			"network": network, "consensus": map[string]interface{}{"provisionerDaemonEnabled": true},
		}},
		{name: "different ledgerId", desired: desired, spec: map[string]interface{}{
			"network": map[string]interface{}{"ledgerId": "0x01"},
		}, want: []string{"ledgerId"}},
		{name: "live daemon true, desired false", desired: ConsensusOrbitState{LedgerId: "0x00", ChainId: "295"}, spec: map[string]interface{}{
			"network": network, "consensus": map[string]interface{}{"provisionerDaemonEnabled": true},
		}, want: []string{"provisionerDaemonEnabled"}},
		{name: "live daemon false, desired true", desired: desired, spec: map[string]interface{}{
			"network": network, "consensus": map[string]interface{}{"provisionerDaemonEnabled": false},
		}, want: []string{"provisionerDaemonEnabled"}},
		{name: "consensus section with defaulted daemon key omitted", desired: desired, spec: map[string]interface{}{
			"network": network, "consensus": map[string]interface{}{},
		}, want: []string{"provisionerDaemonEnabled"}},
		{name: "no consensus section leaves daemon fillable", desired: desired, spec: map[string]interface{}{"network": network}},
		{name: "live realm 0, desired realm 1", desired: ConsensusOrbitState{LedgerId: "0x00", ChainId: "295", RealmId: 1, ShardId: 1}, spec: map[string]interface{}{
			"network": map[string]interface{}{"ledgerId": "0x00"},
		}, want: []string{"realmId", "shardId"}},
		{name: "no network section leaves realm and shard fillable", desired: ConsensusOrbitState{RealmId: 1, ShardId: 1}, spec: map[string]interface{}{}},
		{name: "live requireDigestOnDeploy false, desired true", desired: ConsensusOrbitState{RequireDigestOnDeploy: true}, spec: map[string]interface{}{
			"requireDigestOnDeploy": false,
		}, want: []string{"requireDigestOnDeploy"}},
		{name: "live requireDigestOnDeploy true, desired false", desired: ConsensusOrbitState{}, spec: map[string]interface{}{
			"requireDigestOnDeploy": true,
		}, want: []string{"requireDigestOnDeploy"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, d := range tc.desired.Conflicts(LiveConsensusOrbitFromSpec(tc.spec)) {
				got = append(got, d.Field)
			}
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("fillable fields still show in Diff so EnsureOrbit applies", func(t *testing.T) {
		live := LiveConsensusOrbitFromSpec(map[string]interface{}{})
		assert.Empty(t, desired.Conflicts(live))
		assert.NotEmpty(t, desired.Diff(live.ConsensusOrbitState))
	})
}
