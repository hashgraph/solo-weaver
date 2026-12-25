// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package workflows

import (
	"slices"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/stretchr/testify/require"
)

// TestKubernetesSetupWorkflow_RecordsTheVersionRightAfterInit: once kubeadm init
// succeeds the host has Kubernetes, so a later failure in the same workflow
// (Cilium, MetalLB, metrics, the health check) must not leave the version
// unrecorded. Otherwise the next command re-runs every boundary migration on
// the cluster this CLI just built. The two must stay siblings in one workflow:
// the record step reads the flag init sets in the workflow's Global() state,
// which a nested sub-workflow would only see a copy of.
func TestKubernetesSetupWorkflow_RecordsTheVersionRightAfterInit(t *testing.T) {
	stp, err := KubernetesSetupWorkflow(nil).Build()
	require.NoError(t, err)
	wf, ok := stp.(automa.Workflow)
	require.True(t, ok, "expected a Workflow, got %T", stp)

	var ids []string
	for _, s := range wf.Steps() {
		ids = append(ids, s.Id())
	}
	init := slices.Index(ids, "init-cluster")
	require.NotEqual(t, -1, init, "steps: %v", ids)
	require.Less(t, init+1, len(ids))
	require.Equal(t, "record-provisioner-version", ids[init+1], "steps: %v", ids)

	records := 0
	for _, id := range ids {
		if id == "record-provisioner-version" {
			records++
		}
	}
	require.Equal(t, 1, records, "the version is recorded once; steps: %v", ids)
}

// TestUninstallClusterWorkflow_TearsDownOnlyBehindTheReset: every teardown step
// sits behind the reset gate, so no error mode runs one after a reset that
// failed or was refused.
func TestUninstallClusterWorkflow_TearsDownOnlyBehindTheReset(t *testing.T) {
	stp, err := UninstallClusterWorkflow().Build()
	require.NoError(t, err)
	wf, ok := stp.(automa.Workflow)
	require.True(t, ok, "expected a Workflow, got %T", stp)

	top := wf.Steps()
	require.Len(t, top, 2)
	require.Equal(t, "reset-cluster", top[0].Id())
	require.Equal(t, "teardown-after-reset", top[1].Id())

	gate, ok := top[1].(automa.Workflow)
	require.True(t, ok, "expected the gate to be a Workflow, got %T", top[1])
	var ids []string
	for _, s := range gate.Steps() {
		ids = append(ids, s.Id())
	}
	require.Equal(t, []string{
		"remove-daemon-service",
		"teardown-systemd-service-crio",
		"teardown-systemd-service-kubelet",
		"teardown-bind-mounts",
		"remove-systemd-service-files",
		"remove-config-directories",
		"remove-shell-completion-loaders",
		"cleanup-weaver-files",
	}, ids)
}
