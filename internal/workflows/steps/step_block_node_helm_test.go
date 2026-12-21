// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package steps

import (
	"testing"

	"github.com/automa-saga/automa"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildStepIDs(t *testing.T, wb *automa.WorkflowBuilder) []string {
	t.Helper()
	stp, err := wb.Build()
	require.NoError(t, err)
	wf, ok := stp.(automa.Workflow)
	require.True(t, ok, "expected a Workflow, got %T", stp)

	ids := make([]string, 0, len(wf.Steps()))
	for _, s := range wf.Steps() {
		ids = append(ids, s.Id())
	}
	return ids
}

func TestSetupBlockNode_DirectHelmInstallsTheChart(t *testing.T) {
	inputs := bnCapsuleInputs()
	inputs.OperatorManaged = false

	ids := buildStepIDs(t, SetupBlockNode(inputs))

	assert.Equal(t, []string{
		"ensure-hedera-owner",
		SetupBlockNodeStorageStepId,
		CreateBlockNodeNamespaceStepId,
		CreateBlockNodePVsStepId,
		InstallBlockNodeStepId,
		WaitForBlockNodeStepId,
		VerifyBlockNodeReachableStepId,
	}, ids)
}

func TestSetupBlockNode_OperatorManagedAppliesTheCapsule(t *testing.T) {
	ids := buildStepIDs(t, SetupBlockNode(bnCapsuleInputs()))

	assert.Equal(t, []string{
		"ensure-hedera-owner",
		SetupBlockNodeStorageStepId,
		CreateBlockNodeNamespaceStepId,
		CreateBlockNodePVsStepId,
		EnsureBlockNodeOrbitStepId,
		CreateBlockNodeCapsuleStepId,
		WaitForBlockNodeCapsuleReadyStepId,
		ScaleUpBlockNodeStepId,
		WaitForBlockNodeStepId,
		VerifyBlockNodeReachableStepId,
	}, ids)
}

func TestUpgradeBlockNode_DirectHelmUpgradesTheChart(t *testing.T) {
	inputs := bnCapsuleInputs()
	inputs.OperatorManaged = false

	ids := buildStepIDs(t, UpgradeBlockNode(inputs))

	assert.Equal(t, []string{
		"ensure-hedera-owner",
		UpgradeBlockNodeStepId,
		WaitForBlockNodeStepId,
		VerifyBlockNodeReachableStepId,
	}, ids)
}

func TestRolloutRestartBlockNode_ScalesDownAndUp(t *testing.T) {
	inputs := bnCapsuleInputs()
	inputs.OperatorManaged = false

	ids := buildStepIDs(t, RolloutRestartBlockNode(inputs))

	assert.Equal(t, []string{
		ScaleDownBlockNodeStepId,
		WaitForBlockNodeTerminatedStepId,
		ScaleUpBlockNodeStepId,
		WaitForBlockNodeStepId,
	}, ids)
}

func TestUninstallBlockNode_ReleaseStepHasItsOwnId(t *testing.T) {
	for _, operatorManaged := range []bool{true, false} {
		inputs := bnCapsuleInputs()
		inputs.OperatorManaged = operatorManaged

		assert.Equal(t, []string{UninstallBlockNodeReleaseStepId}, buildStepIDs(t, UninstallBlockNode(inputs)), "operatorManaged=%t", operatorManaged)
	}
}
