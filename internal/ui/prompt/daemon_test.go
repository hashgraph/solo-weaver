// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package prompt

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestComponentSet_Unknown(t *testing.T) {
	tests := []struct {
		raw  string
		want []string
	}{
		{"consensus-node,block-node", nil},
		{"", nil},
		{"zzz,block-node,blok-node", []string{"blok-node", "zzz"}},
		{" block-node , consensus_node ", []string{"consensus_node"}},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseComponentsFlag(tt.raw).Unknown())
		})
	}
}

func TestKnownComponents(t *testing.T) {
	assert.Equal(t, "consensus-node,block-node", KnownComponents().String())
	assert.Empty(t, KnownComponents().Unknown())
}
