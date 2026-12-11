// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package blocknode

import (
	"testing"

	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func directHelm(in models.UserInputs[models.BlockNodeInputs]) models.UserInputs[models.BlockNodeInputs] {
	in.Custom.OperatorManaged = false
	return in
}

func TestDirectHelm_Install_GuardsAgainstOperatorManagedNode(t *testing.T) {
	currentState := state.State{StateRecord: state.StateRecord{ClusterState: state.ClusterState{Created: true}}}

	wb, err := newMinimalInstallHandler().BuildWorkflow(currentState, directHelm(installInputs("/mnt/storage", false)))
	require.NoError(t, err)

	assert.Equal(t, []string{
		"ensure-weaver-owner",
		steps.CheckStorageMediaStepId,
		steps.PrecheckBlockNodeNotOperatorStepId,
		"block-node-network-setup",
		steps.SetupBlockNodeStepId,
	}, workflowStepIDs(t, wb), "no solo-operator prechecks and no capsule precheck")
}

func TestDirectHelm_Reconfigure_RestartsUnlessOptedOut(t *testing.T) {
	h := newMinimalReconfigureHandler()
	guarded := func(ids ...string) []string {
		return append([]string{steps.PrecheckBlockNodeNotOperatorStepId, steps.CheckStorageMediaStepId}, ids...)
	}

	for _, tc := range []struct {
		name       string
		mutate     func(*models.BlockNodeInputs)
		workflowId string
		tail       []string
	}{
		{name: "default_restarts", workflowId: "block-node-reconfigure",
			tail: []string{steps.UpgradeBlockNodeStepId, steps.RolloutRestartBlockNodeStepId}},
		{name: "no_restart", mutate: func(i *models.BlockNodeInputs) { i.NoRestart = true }, workflowId: "block-node-reconfigure-no-restart",
			tail: []string{steps.UpgradeBlockNodeStepId}},
		{name: "scaled_down_drops_restart", mutate: func(i *models.BlockNodeInputs) { i.LeaveScaledDown = true }, workflowId: "block-node-reconfigure-scaled-down",
			tail: []string{steps.UpgradeBlockNodeStepId, steps.ScaleDownAfterUpgradeStepId}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := directHelm(reconfigureInputs("/mnt/storage", false))
			if tc.mutate != nil {
				tc.mutate(&in.Custom)
			}

			wb, err := h.BuildWorkflow(deployedBlockNodeState("/mnt/storage"), in)

			require.NoError(t, err)
			assert.Equal(t, tc.workflowId, wb.Id())
			assert.Equal(t, guarded(append(append([]string{}, enableNetworkPrefix...), tc.tail...)...), workflowStepIDs(t, wb))
		})
	}
}

func TestDirectHelm_Upgrade_ScaleDownIsLastWord(t *testing.T) {
	in := directHelm(upgradeInputs())
	in.Custom.LeaveScaledDown = true

	wb, err := newMinimalUpgradeHandler().BuildWorkflow(deployedStateForUpgrade(false), in)
	require.NoError(t, err)

	ids := workflowStepIDs(t, wb)
	require.GreaterOrEqual(t, len(ids), 3)
	assert.Equal(t, steps.PrecheckBlockNodeNotOperatorStepId, ids[0])
	assert.Equal(t, []string{steps.UpgradeBlockNodeStepId, steps.ScaleDownAfterUpgradeStepId}, ids[len(ids)-2:])
}

func TestDirectHelm_UninstallAndReset_GuardFirst(t *testing.T) {
	deployed := deployedBlockNodeState("/mnt/storage")

	uninstall, err := newMinimalUninstallHandler().BuildWorkflow(deployed, directHelm(uninstallInputs(false, false)))
	require.NoError(t, err)
	assert.Equal(t, steps.PrecheckBlockNodeNotOperatorStepId, workflowStepIDs(t, uninstall)[0])

	reset, err := newMinimalResetHandler().BuildWorkflow(deployed, directHelm(resetInputs("/mnt/storage", false)))
	require.NoError(t, err)
	assert.Equal(t, steps.PrecheckBlockNodeNotOperatorStepId, workflowStepIDs(t, reset)[0])
}
