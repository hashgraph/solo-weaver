// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package node

import (
	"context"
	"testing"

	"github.com/hashgraph/solo-weaver/internal/featuregate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockNodeOperatorPath_OffByDefault(t *testing.T) {
	gate, err := featuregate.Gate(context.Background())
	require.NoError(t, err)
	assert.False(t, gate.Enabled(featuregate.BlockNodeOperatorManaged))
}

func TestBlockNodeOperatorPath_AcceptsExperimentalFlag(t *testing.T) {
	assert.NotNil(t, nodeCmd.PersistentFlags().Lookup("experimental"), "block node must accept --experimental")
	assert.False(t, nodeCmd.Hidden, "the block node command stays available without the opt-in")
}
