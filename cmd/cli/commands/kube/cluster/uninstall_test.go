// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLockAllState_FailsFastOnEveryStateLock: the teardown deletes every state
// file, so any one of the locks guarding them being held stops it before it
// starts, and it releases whatever it had already taken.
func TestLockAllState_FailsFastOnEveryStateLock(t *testing.T) {
	holders := map[string]func(dir string) (func(), error){
		"provisioner":        func(dir string) (func(), error) { return state.AcquireProvisionerLock(dir, 0) },
		"startup migrations": func(dir string) (func(), error) { return state.AcquireStartupMigrationsLock(dir, 0) },
	}
	for _, id := range state.AllComponentIDs {
		holders[string(id)] = func(dir string) (func(), error) {
			return state.AcquireComponentLocks(dir, []state.ComponentID{id}, 0)
		}
	}

	for name, hold := range holders {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			release, err := hold(dir)
			require.NoError(t, err)

			_, err = lockAllState(dir)
			require.Error(t, err, "the teardown must not start while %s is locked", name)
			release()

			all, err := lockAllState(dir)
			require.NoError(t, err, "a failed attempt must release the locks it took")
			all()
		})
	}
}

// TestUninstallCluster_RefusesBeforeTheTeardownUnderContinueOnError: a reset
// that cannot run stops the uninstall before its workflow starts. Continue is
// the mode that would otherwise run the teardown past a refused reset; the
// mode only applies once the workflow is built, after the check.
func TestUninstallCluster_RefusesBeforeTheTeardownUnderContinueOnError(t *testing.T) {
	dir := t.TempDir()
	refused := errors.New("reset refused")
	orig := checkClusterResettable
	checkClusterResettable = func() error {
		release, err := lockAllState(dir)
		if err == nil {
			release()
		}
		assert.Error(t, err, "the check must run while the uninstall holds every state lock")
		return refused
	}
	t.Cleanup(func() { checkClusterResettable = orig })

	// Stands in for the real teardown, which must never run here.
	tripwire := automa.NewWorkflowBuilder().WithId("tripwire").Steps(
		automa.NewStepBuilder().WithId("teardown").WithExecute(
			func(_ context.Context, stp automa.Step) *automa.Report {
				t.Error("the teardown ran past a refused reset")
				return automa.SuccessReport(stp)
			}))

	opts := workflows.DefaultWorkflowExecutionOptions()
	opts.ExecutionMode = automa.ContinueOnError
	err := uninstallCluster(context.Background(), dir, opts, tripwire)
	require.ErrorIs(t, err, refused)

	_, statErr := os.Stat(filepath.Join(dir, state.ActionHistoryFileName))
	assert.True(t, os.IsNotExist(statErr), "a refused uninstall changed nothing and records nothing: %v", statErr)

	release, err := lockAllState(dir)
	require.NoError(t, err, "a refused uninstall must release the state locks")
	release()
}

// runUninstall runs the uninstall command's RunE against a temp state dir. The
// teardown is replaced by a refused reset check, so no case can reach it; the
// returned func reports whether the run got that far.
func runUninstall(t *testing.T, args []string) (reachedTeardown func() bool, err error) {
	t.Helper()
	if clusterCmd.PersistentFlags().Lookup(common.FlagForce().Name) == nil {
		common.FlagForce().SetVarP(clusterCmd, &forceForTests, true)
	}
	t.Cleanup(models.SetPaths(t.TempDir()))
	reached := false
	orig := checkClusterResettable
	checkClusterResettable = func() error {
		reached = true
		return errors.New("tripwire: the teardown is not run in tests")
	}
	t.Cleanup(func() {
		checkClusterResettable = orig
		forceForTests = false
		uninstallCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
		common.OutputFormat = ""
	})
	require.NoError(t, uninstallCmd.ParseFlags(args))
	uninstallCmd.SetContext(context.Background())
	err = uninstallCmd.RunE(uninstallCmd, nil)
	return func() bool { return reached }, err
}

func TestUninstall_JSONOnATerminalWithoutForceIsRefused(t *testing.T) {
	jsonRun(t, true)

	reached, err := runUninstall(t, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a run with --output json cannot ask for confirmation")
	assert.False(t, reached(), "a refused run must not start the teardown")
}

func TestUninstall_JSONGoesOnWithForceOrNoTerminal(t *testing.T) {
	for _, tt := range []struct {
		name     string
		terminal bool
		args     []string
	}{
		{name: "terminal with --force", terminal: true, args: []string{"--force"}},
		{name: "no terminal", terminal: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			jsonRun(t, tt.terminal)

			reached, _ := runUninstall(t, tt.args)

			assert.True(t, reached(), "the run goes on to the teardown without asking")
		})
	}
}
