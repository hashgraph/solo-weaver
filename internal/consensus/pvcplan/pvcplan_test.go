// SPDX-License-Identifier: Apache-2.0

package pvcplan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// planPVCs: which flag takes which PVC.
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
