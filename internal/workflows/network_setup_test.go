// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package workflows

import (
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pins the fix for #1018: the daemon reads daemon.yaml only at startup, so
// install's daemon-config phase must restart it or a daemon left running by
// uninstall keeps its stale config. What the restarted daemon runs is checked
// after the workflow (ensureBlockNodeDaemon), as for reconfigure and upgrade.
func TestBlockNodeDaemonConfigWorkflow_PairsWriteWithRestart(t *testing.T) {
	assert.Equal(t, []string{
		steps.BlockNodeDaemonConfigStepId,
		steps.RestartDaemonServiceStepId,
	}, daemonConfigWorkflowStepIds(t))
}

// install, reconfigure and upgrade end with the same daemon steps, so a running
// daemon is judged by one rule: the check after the workflow.
func TestBlockNodeDaemonConfigWorkflow_MatchesTheDaemonStepsOfReconfigureAndUpgrade(t *testing.T) {
	plane := NetworkPlaneSteps(NetworkPlaneOptions{
		TrafficShapingEnabled: true,
		Namespace:             "hedera-block-node",
		WithDaemonReload:      true,
	})
	ids := daemonConfigWorkflowStepIds(t)
	require.GreaterOrEqual(t, len(plane), len(ids))

	tail := make([]string, 0, len(ids))
	for _, b := range plane[len(plane)-len(ids):] {
		tail = append(tail, b.Id())
	}
	assert.Equal(t, tail, ids)
}

func daemonConfigWorkflowStepIds(t *testing.T) []string {
	t.Helper()
	stp, err := BlockNodeDaemonConfigWorkflow("hedera-block-node", daemon.StatuszConfig{}).Build()
	require.NoError(t, err)
	wf, ok := stp.(automa.Workflow)
	require.True(t, ok, "expected a Workflow, got %T", stp)

	ids := make([]string, 0, len(wf.Steps()))
	for _, s := range wf.Steps() {
		ids = append(ids, s.Id())
	}
	return ids
}
