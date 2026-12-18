// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
)

// jsonRun sets up a --output json run as root does (ui.NonInteractive on), with
// stdin a terminal or not.
func jsonRun(t *testing.T, terminal bool) {
	t.Helper()
	origOutput, origNI, origTerm := common.OutputFormat, ui.NonInteractive, prompt.StdinIsTerminal
	t.Cleanup(func() { common.OutputFormat, ui.NonInteractive, prompt.StdinIsTerminal = origOutput, origNI, origTerm })
	common.OutputFormat = "json"
	ui.NonInteractive = true
	prompt.StdinIsTerminal = func() bool { return terminal }
}

func TestDeleteCmd_JSONOnATerminalWithoutForceIsRefused(t *testing.T) {
	for _, args := range [][]string{{"delete", "--all"}, {"delete"}} {
		t.Run(args[len(args)-1], func(t *testing.T) {
			nftPath, _ := stubManager(t)
			require.NoError(t, run(t, "create", "--mgmt-cidrs", "192.168.50.0/24"))
			jsonRun(t, true)

			err := run(t, args...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "a run with --output json cannot ask for confirmation")
			assert.FileExists(t, nftPath, "a refused delete must leave the firewall in place")
		})
	}
}

func TestDeleteCmd_JSONDeletesWithForceOrNoTerminal(t *testing.T) {
	for _, tt := range []struct {
		name     string
		terminal bool
		args     []string
	}{
		{name: "terminal with --force", terminal: true, args: []string{"delete", "--all", "--force"}},
		{name: "no terminal", terminal: false, args: []string{"delete", "--all"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nftPath, _ := stubManager(t)
			require.NoError(t, run(t, "create", "--mgmt-cidrs", "192.168.50.0/24"))
			jsonRun(t, tt.terminal)

			require.NoError(t, run(t, tt.args...))
			assert.NoFileExists(t, nftPath)
		})
	}
}

// Deleting one rule has no question, so --output json on a terminal is not refused.
func TestDeleteCmd_ByNameIsNotRefusedUnderJSON(t *testing.T) {
	stubManager(t)
	path := filepath.Join(t.TempDir(), "rules.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`version: 1
mgmt:
  cidrs: ["192.168.68.0/24"]
blocked:
  cidrs: []
in_cluster:
  cidrs: []
allow:
  - name: k8s-node
    cidrs: ["10.0.0.0/24"]
    ports: ["6443"]
`), 0o600))
	require.NoError(t, run(t, "create", "--from-file", path))
	jsonRun(t, true)

	assert.NoError(t, run(t, "delete", "--name", "k8s-node"))
}
