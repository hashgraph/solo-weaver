// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package blocknode

import (
	"fmt"
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/bll"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
)

// newMinimalInstallHandler returns a handler with only the fields used by
// BuildWorkflow (runtime and mr are not accessed during workflow construction),
// owning managed.
func newMinimalInstallHandler(managed ...bll.Component) *InstallHandler {
	return &InstallHandler{BaseHandler: bll.BaseHandler[models.BlockNodeInputs]{Managed: managed}}
}

// installInputs returns minimal valid UserInputs for an install. Traffic
// shaping is off by default so the daemon-config step is excluded.
func installInputs(basePath string, trafficShapingEnabled bool) models.UserInputs[models.BlockNodeInputs] {
	return models.UserInputs[models.BlockNodeInputs]{
		Custom: models.BlockNodeInputs{
			OperatorManaged:       true,
			Namespace:             "block-node-ns",
			Release:               "block-node",
			Chart:                 "oci://example.com/block-node",
			ChartVersion:          "0.37.0",
			Storage:               models.BlockNodeStorage{BasePath: basePath},
			TrafficShapingEnabled: trafficShapingEnabled,
		},
	}
}

// TestInstallHandler_BuildWorkflow_ExistingCluster_PrechecksRunFirst covers
// the branch taken when kube cluster install already ran: the operator
// prechecks run before EnsureWeaverOwnerStep and every other host change.
func TestInstallHandler_BuildWorkflow_ExistingCluster_PrechecksRunFirst(t *testing.T) {
	h := newMinimalInstallHandler()
	currentState := state.State{StateRecord: state.StateRecord{
		ClusterState: state.ClusterState{Created: true},
	}}

	wb, err := h.BuildWorkflow(currentState, installInputs("/mnt/storage", true))
	require.NoError(t, err)
	require.NotNil(t, wb)

	ids := workflowStepIDs(t, wb)
	assert.Equal(t, []string{
		steps.PrecheckOperatorCRDsStepId,
		steps.PrecheckOperatorRunningStepId,
		steps.PrecheckOperatorVersionStepId,
		steps.PrecheckBlockNodeStepId,
		"ensure-weaver-owner",
		steps.CheckStorageMediaStepId,
		"block-node-network-setup",
		steps.SetupBlockNodeStepId,
		"block-node-daemon-config",
	}, ids)
}

// TestInstallHandler_BuildWorkflow_FreshInstall_MediaCheckRunsEarly covers the
// branch taken when no cluster exists yet: the same weaver-owner guard and
// storage media check run before NodeSetupWorkflow/KubernetesSetupWorkflow
// stand up the substrate, so the operator sees a non-local storage warning
// before the (potentially long) cluster bootstrap even starts.
func TestInstallHandler_BuildWorkflow_FreshInstall_MediaCheckRunsEarly(t *testing.T) {
	h := newMinimalInstallHandler(bll.BlockNode, bll.Profile, bll.Firewall, bll.System)
	currentState := state.State{StateRecord: state.StateRecord{
		ClusterState: state.ClusterState{Created: false},
	}}

	inputs := directHelm(installInputs("/mnt/storage", false))
	wb, err := h.BuildWorkflow(currentState, inputs)
	require.NoError(t, err)
	require.NotNil(t, wb)

	ids := workflowStepIDs(t, wb)
	require.GreaterOrEqual(t, len(ids), 2)
	assert.Equal(t, "ensure-weaver-owner", ids[0])
	assert.Equal(t, steps.CheckStorageMediaStepId, ids[1],
		"storage media check must run right after the weaver-owner guard, ahead of cluster bootstrap")
	assert.Equal(t, []string{
		"ensure-weaver-owner",
		steps.CheckStorageMediaStepId,
		"block-node-setup",
		"kubernetes-setup",
		steps.PrecheckBlockNodeNotOperatorStepId,
		"block-node-network-setup",
		steps.SetupBlockNodeStepId,
	}, ids, "traffic shaping disabled: no daemon-config step")
}

// TestInstallHandler_RefusesExistingNonDeployedRelease verifies install stops
// before any cluster step when Helm still holds a release it cannot install over.
func TestInstallHandler_RefusesExistingNonDeployedRelease(t *testing.T) {
	tests := []struct {
		status release.Status
		want   string
		hint   string
	}{
		{status: release.StatusFailed, want: "last operation failed", hint: "block node upgrade"},
		{status: release.StatusPendingInstall, want: `"pending-install"`, hint: "uninstall --force"},
		{status: release.StatusPendingUpgrade, want: `"pending-upgrade"`, hint: "helm rollback"},
	}
	for _, tc := range tests {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%t", tc.status, force), func(t *testing.T) {
				h := newMinimalInstallHandler()
				currentState := state.State{StateRecord: state.StateRecord{
					ClusterState:   state.ClusterState{Created: true},
					BlockNodeState: state.BlockNodeState{ReleaseInfo: releaseInfo(tc.status)},
				}}
				inputs := installInputs("/mnt/storage", false)
				inputs.Common.Force = force

				_, err := h.BuildWorkflow(currentState, inputs)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
				assertResolutionMentions(t, err, tc.hint)
			})
		}
	}
}

// TestInstallHandler_NoReleaseInstalls verifies install proceeds when Helm
// holds no release, including the default state a fresh machine starts with.
func TestInstallHandler_NoReleaseInstalls(t *testing.T) {
	tests := map[string]state.BlockNodeState{
		"default state": state.NewBlockNodeState(),
		"empty status":  {},
		"uninstalled":   {ReleaseInfo: releaseInfo(release.StatusUninstalled)},
	}
	for name, bn := range tests {
		t.Run(name, func(t *testing.T) {
			h := newMinimalInstallHandler()
			currentState := state.State{StateRecord: state.StateRecord{
				ClusterState:   state.ClusterState{Created: true},
				BlockNodeState: bn,
			}}

			_, err := h.BuildWorkflow(currentState, installInputs("/mnt/storage", false))
			require.NoError(t, err)
		})
	}
}

// TestInstallHandler_BuildWorkflow_NoClusterWithoutSystemIsRefused: standing up
// Kubernetes writes the system record, so the install handler that does not
// own it, picked because Kubernetes was installed when the command started,
// refuses instead of guessing.
func TestInstallHandler_BuildWorkflow_NoClusterWithoutSystemIsRefused(t *testing.T) {
	h := newMinimalInstallHandler(bll.BlockNode, bll.Profile, bll.Firewall)
	noCluster := state.State{StateRecord: state.StateRecord{ClusterState: state.ClusterState{Created: false}}}
	inputs := directHelm(installInputs("/mnt/storage", false))

	wb, err := h.BuildWorkflow(noCluster, inputs)
	require.Nil(t, wb)
	require.ErrorContains(t, err,
		"found no running Kubernetes cluster, although Kubernetes was installed when this command started")
	reason, ok := errx.ReasonOf(err)
	require.True(t, ok, "no reason attached")
	require.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(err)
	require.True(t, ok, "no hints attached")
	require.Len(t, hints, 2)
	require.Contains(t, hints[0], "systemctl status kubelet")
	require.Contains(t, hints[1], "Re-run this command")
}

// TestInstallHandler_BuildWorkflow_NoClusterOperatorManagedIsRefused: solo-operator
// needs a running cluster, so --experimental refuses before any host change.
func TestInstallHandler_BuildWorkflow_NoClusterOperatorManagedIsRefused(t *testing.T) {
	for name, managed := range map[string][]bll.Component{
		"owns system":    {bll.BlockNode, bll.Profile, bll.Firewall, bll.System},
		"without system": {bll.BlockNode, bll.Profile, bll.Firewall},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMinimalInstallHandler(managed...)
			noCluster := state.State{StateRecord: state.StateRecord{ClusterState: state.ClusterState{Created: false}}}

			ins := installInputs("/mnt/storage", false)
			ins.Custom.Profile = models.ProfileLocal
			wb, err := h.BuildWorkflow(noCluster, ins)
			require.Nil(t, wb)
			require.ErrorContains(t, err, "found no Kubernetes cluster; --experimental")
			reason, ok := errx.ReasonOf(err)
			require.True(t, ok, "no reason attached")
			require.Equal(t, reasons.PreconditionNotMet, reason)
			hints, ok := errx.Hints(err)
			require.True(t, ok, "no hints attached")
			require.Len(t, hints, 2)
			require.Contains(t, hints[0], "sudo solo-provisioner kube cluster install --profile local --node-type block")
			require.Contains(t, hints[0], "sudo solo-provisioner kube operator install")
			require.Contains(t, hints[1], "drop --experimental")
		})
	}
}
