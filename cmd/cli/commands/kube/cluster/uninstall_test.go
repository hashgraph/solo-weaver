// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows"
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
