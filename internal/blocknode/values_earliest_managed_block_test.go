// SPDX-License-Identifier: Apache-2.0

package blocknode

import (
	"testing"

	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const earliestManagedBlockKey = "BLOCK_NODE_EARLIEST_MANAGED_BLOCK"

func renderedBlockNodeConfig(t *testing.T, values []byte) map[string]interface{} {
	t.Helper()
	var vals map[string]interface{}
	require.NoError(t, yaml.Unmarshal(values, &vals))
	blockNode, ok := vals["blockNode"].(map[string]interface{})
	require.True(t, ok, "blockNode must be rendered")
	config, ok := blockNode["config"].(map[string]interface{})
	require.True(t, ok, "blockNode.config must be rendered")
	return config
}

func TestRenderDefaultValues_OmitsEarliestManagedBlock(t *testing.T) {
	for _, profile := range models.SupportedProfiles() {
		t.Run(profile, func(t *testing.T) {
			m := &Manager{
				blockNodeInputs: models.BlockNodeInputs{ChartVersion: "0.46.0"},
				logger:          testLogger(),
			}
			out, err := m.renderDefaultValues(profile)
			require.NoError(t, err)

			config := renderedBlockNodeConfig(t, out)
			assert.NotContains(t, config, earliestManagedBlockKey)
		})
	}
}

func TestEarliestManagedBlock_OperatorValueIsKept(t *testing.T) {
	m := &Manager{
		blockNodeInputs: models.BlockNodeInputs{ChartVersion: "0.46.0"},
		logger:          testLogger(),
	}
	base, err := m.renderDefaultValues(models.ProfileTestnet)
	require.NoError(t, err)

	merged, err := mergeValues(base, []byte("blockNode:\n  config:\n    "+earliestManagedBlockKey+": \"44500000\"\n"))
	require.NoError(t, err)

	assert.Equal(t, "44500000", renderedBlockNodeConfig(t, merged)[earliestManagedBlockKey])
}
