// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package node

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateUninstallFlags(t *testing.T) {
	tests := []struct {
		name      string
		nodeIdSet bool
		namespace string
		nodeId    int64
		wantErr   string
	}{
		{"node 0 is valid", true, "hiero-network-1", 0, ""},
		{"node-id missing", false, "hiero-network-1", 0, "--node-id is required"},
		{"negative node-id", true, "hiero-network-1", -1, "must not be negative"},
		{"empty namespace", true, "  ", 0, "--namespace is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUninstallFlags(tt.nodeIdSet, tt.namespace, tt.nodeId)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			reason, ok := errx.ReasonOf(err)
			require.True(t, ok, "error must carry a reason code")
			assert.Equal(t, reasons.InvalidArgument, reason)
		})
	}
}

// A non-empty profile would overwrite the machine profile in state on flush.
func TestConsensusUninstallInputs_NoProfileAndValid(t *testing.T) {
	origNs, origId, origProfile := flagNamespace, flagNodeId, flagProfile
	t.Cleanup(func() { flagNamespace, flagNodeId, flagProfile = origNs, origId, origProfile })
	flagNamespace, flagNodeId, flagProfile = "hiero-network-1", 3, "mainnet"

	inputs := consensusUninstallInputs(true)

	assert.Empty(t, inputs.Custom.Profile)
	assert.Equal(t, "hiero-network-1", inputs.Custom.Namespace)
	assert.Equal(t, int64(3), inputs.Custom.NodeId)
	assert.True(t, inputs.Common.Force)
	require.NoError(t, inputs.ValidateFor(models.ActionUninstall), "the base handler validates these inputs")
}

func TestUninstallCmd_IsRegistered(t *testing.T) {
	found := false
	for _, c := range GetCmd().Commands() {
		if c.Name() == "uninstall" {
			found = true
		}
	}
	assert.True(t, found, "consensus node must have an uninstall subcommand")
}

// Install-only flags must not show in uninstall --help.
func TestNodeFlags_InstallOnlyFlagsScopedToInstall(t *testing.T) {
	for _, name := range []string{"namespace", "orbit", "node-id"} {
		assert.NotNil(t, nodeCmd.PersistentFlags().Lookup(name), "--%s must stay on consensus node", name)
	}
	for _, name := range []string{"profile", "account-id", "weight", "image-tag", "cpu-limit", "default-volume-type", "hostpath-uid"} {
		assert.Nil(t, nodeCmd.PersistentFlags().Lookup(name), "--%s must not be on consensus node", name)
		assert.NotNil(t, installCmd.Flag(name), "--%s must be on install", name)
		assert.Nil(t, uninstallCmd.Flag(name), "--%s must not be on uninstall", name)
	}
}

// Only the refusal is run here: past the question the command talks to the
// cluster. The cases that go on are covered by common.RefuseUnconfirmedJSON's tests.
func TestUninstallCmd_JSONOnATerminalWithoutForceIsRefused(t *testing.T) {
	if nodeCmd.PersistentFlags().Lookup(common.FlagForce().Name) == nil {
		var force bool
		common.FlagForce().SetVarP(nodeCmd, &force, true)
	}
	origOutput, origNI, origTerm := common.OutputFormat, ui.NonInteractive, prompt.StdinIsTerminal
	origNamespace, origNodeId := flagNamespace, flagNodeId
	t.Cleanup(func() {
		common.OutputFormat, ui.NonInteractive, prompt.StdinIsTerminal = origOutput, origNI, origTerm
		flagNamespace, flagNodeId = origNamespace, origNodeId
		uninstallCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
	})
	t.Cleanup(models.SetPaths(t.TempDir()))
	// No cluster to reach, so a broken guard cannot use the developer's kubeconfig.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "no-kubeconfig"))
	common.OutputFormat, ui.NonInteractive = "json", true
	prompt.StdinIsTerminal = func() bool { return true }

	// A namespace that cannot exist, so a broken guard has nothing to delete.
	require.NoError(t, uninstallCmd.ParseFlags([]string{"--node-id", "0", "--namespace", "refused-run-absent-ns"}))
	uninstallCmd.SetContext(context.Background())
	err := uninstallCmd.RunE(uninstallCmd, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a run with --output json cannot ask for confirmation")
}
