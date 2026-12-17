// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

// onInitializeForTest stands in for the cobra.OnInitialize hook that Execute
// registers; a test cannot call Execute, which requires root.
var onInitializeForTest func()

func init() {
	cobra.OnInitialize(func() {
		if onInitializeForTest != nil {
			onInitializeForTest()
		}
	})
}

// executeRoot runs args through rootCmd with the real initConfig, logs and state
// in a temp dir, and the install check and startup migrations skipped.
func executeRoot(t *testing.T, args ...string) error {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(models.SetPaths(t.TempDir()))

	origPreRun := rootCmd.PersistentPreRunE
	origOutput, origNI, origForce := common.OutputFormat, ui.NonInteractive, flagForce
	t.Cleanup(func() {
		rootCmd.PersistentPreRunE = origPreRun
		onInitializeForTest = nil
		common.OutputFormat, ui.NonInteractive, flagForce = origOutput, origNI, origForce
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		resetChanged(rootCmd)
	})
	rootCmd.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	onInitializeForTest = func() { initConfig(ctx) }

	var out bytes.Buffer
	rootCmd.SetArgs(args)
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	return rootCmd.ExecuteContext(ctx)
}

// resetChanged clears pflag's Changed on every command, since the commands are
// package-level and keep it from one Execute to the next.
func resetChanged(c *cobra.Command) {
	unset := func(f *pflag.Flag) { f.Changed = false }
	c.Flags().VisitAll(unset)
	c.PersistentFlags().VisitAll(unset)
	for _, sub := range c.Commands() {
		resetChanged(sub)
	}
}

// Root sets ui.NonInteractive for --output json, which skips every confirmation.
// On a terminal the upgrade must refuse instead of applying without asking.
func TestRoot_UpgradeJSONOnATerminalWithoutForceIsRefused(t *testing.T) {
	for _, tt := range []struct {
		name  string
		extra []string
	}{
		{name: "json"},
		{name: "json with --non-interactive", extra: []string{"--non-interactive"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			origTerm := prompt.StdinIsTerminal
			t.Cleanup(func() { prompt.StdinIsTerminal = origTerm })
			prompt.StdinIsTerminal = func() bool { return true }

			// An unknown --to fails planning before any step, should the guard ever break.
			args := append([]string{"kube", "cluster", "upgrade", "--experimental", "--output", "json",
				"--to", "not-a-version"}, tt.extra...)
			err := executeRoot(t, args...)

			require.Error(t, err)
			assert.True(t, ui.NonInteractive, "root sets NonInteractive for JSON output")
			assert.Contains(t, err.Error(), "a run with --output json cannot ask for confirmation")
		})
	}
}
