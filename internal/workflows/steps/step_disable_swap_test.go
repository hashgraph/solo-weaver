// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	osx "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// stubSwap replaces the host swap calls and records which ran. inUse is what
// the probe reports before the step acts; changes is what DisableSwap returns.
func stubSwap(t *testing.T, inUse bool, changes osx.SwapChanges) *swapCalls {
	t.Helper()
	calls := &swapCalls{}
	origInUse, origDisable, origRestore := swapInUse, disableSwap, restoreSwap
	swapInUse = func() (bool, error) { return inUse, nil }
	disableSwap = func(context.Context) (osx.SwapChanges, error) {
		calls.order = append(calls.order, "disable")
		return changes, nil
	}
	restoreSwap = func(ctx context.Context, c osx.SwapChanges) error {
		calls.order = append(calls.order, "restore")
		calls.restored = c
		calls.restoreCtxErr = ctx.Err()
		return nil
	}
	t.Cleanup(func() { swapInUse, disableSwap, restoreSwap = origInUse, origDisable, origRestore })
	return calls
}

type swapCalls struct {
	order         []string
	restored      osx.SwapChanges
	restoreCtxErr error
}

var someSwapChanges = osx.SwapChanges{
	SwapsOff:      []osx.ActiveSwap{{Path: "/swap.img", Priority: -2}},
	FstabLines:    []osx.FstabLine{{Original: "/swap.img none swap sw 0 0", Occurrence: 1}},
	MaskedUnits:   []string{"swap.img.swap"},
	ReplacedLinks: map[string]string{"swap.img.swap": "/opt/units/swap.img.swap"},
}

// Rollback scope: disable-swap undoes exactly what this run changed.

func TestDisableSwap_AlreadyOffIsSkippedAndNotRolledBack(t *testing.T) {
	calls := stubSwap(t, false, osx.SwapChanges{})

	step, err := DisableSwap().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.Empty(t, calls.order, "a host that had no swap in use must be left alone")
}

func TestDisableSwap_RollbackRestoresExactlyWhatWasChanged(t *testing.T) {
	calls := stubSwap(t, true, someSwapChanges)

	step, err := DisableSwap().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSuccess, rollback.Status)
	assert.Equal(t, []string{"disable", "restore"}, calls.order)
	assert.Equal(t, someSwapChanges, calls.restored)
}

// Swap counted as in use (an uncommented fstab line, say) but DisableSwap
// changing nothing leaves the rollback nothing to undo.
func TestDisableSwap_NothingChangedIsNotRolledBack(t *testing.T) {
	calls := stubSwap(t, true, osx.SwapChanges{})

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status, "nothing was disabled")

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.Equal(t, []string{"disable"}, calls.order)
}

// The report says what was changed, and what the rollback restored, so the
// setup report shows what to look at on the host.
func TestDisableSwap_ReportsWhatItChangedAndRestored(t *testing.T) {
	stubSwap(t, true, someSwapChanges)

	step, err := DisableSwap().Build()
	require.NoError(t, err)

	want := automa.StringMap{
		"swaps_off":             "/swap.img (priority -2)",
		"commented_fstab_lines": `"/swap.img none swap sw 0 0"`,
		"masked_units":          "swap.img.swap",
		"replaced_unit_links":   "swap.img.swap -> /opt/units/swap.img.swap",
	}
	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, want, report.Metadata)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, want, rollback.Metadata)
}

// A DisableSwap that fails midway has already touched the host, so the failed
// step's rollback restores what it changed before failing.
func TestDisableSwap_MidwayFailureIsRolledBack(t *testing.T) {
	calls := stubSwap(t, true, osx.SwapChanges{})
	partial := osx.SwapChanges{MaskedUnits: []string{"swap.img.swap"}}
	disableSwap = func(context.Context) (osx.SwapChanges, error) {
		calls.order = append(calls.order, "disable")
		return partial, assert.AnError
	}

	step, err := DisableSwap().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSuccess, rollback.Status)
	assert.Equal(t, []string{"disable", "restore"}, calls.order)
	assert.Equal(t, partial, calls.restored)
}

// A cancelled run (Ctrl-C) still finishes the undo it started.
func TestDisableSwap_RollbackIgnoresACancelledContext(t *testing.T) {
	calls := stubSwap(t, true, someSwapChanges)

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	require.NoError(t, step.Execute(context.Background()).Error)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, step.Rollback(ctx).Error)
	assert.NoError(t, calls.restoreCtxErr)
}

// A swap whose device is gone by rollback time is the operator's to look at,
// and the reason and hint say which one.
func TestDisableSwap_RollbackNamesAGoneDevice(t *testing.T) {
	stubSwap(t, true, someSwapChanges)
	restoreSwap = func(context.Context, osx.SwapChanges) error {
		return errors.Join(
			osx.ErrSwapDeviceNotFound.New("/swap.img: swapon failed, no such file").WithProperty(osx.PathProperty, "/swap.img"),
		)
	}

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	require.NoError(t, step.Execute(context.Background()).Error)

	rollback := step.Rollback(context.Background())
	require.Error(t, rollback.Error)
	assert.Equal(t, automa.StatusFailed, rollback.Status)
	reason, _ := errx.ReasonOf(rollback.Error)
	assert.Equal(t, reasons.FileMissing, reason)
	hints, _ := errx.Hints(rollback.Error)
	assert.Contains(t, strings.Join(hints, "\n"), "/swap.img")
}

// A rollback that left more than gone devices behind is a host command that
// failed; every unrestored item is in the error, with a hint for each kind.
func TestDisableSwap_RollbackWithMixedFailures(t *testing.T) {
	stubSwap(t, true, someSwapChanges)
	restoreSwap = func(context.Context, osx.SwapChanges) error {
		return errors.Join(
			osx.ErrSystemdOperation.New("failed to unmask swap.img.swap"),
			osx.ErrSwapDeviceNotFound.New("/swap.img: swapon failed, no such file").WithProperty(osx.PathProperty, "/swap.img"),
		)
	}

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	require.NoError(t, step.Execute(context.Background()).Error)

	rollback := step.Rollback(context.Background())
	require.Error(t, rollback.Error)
	reason, _ := errx.ReasonOf(rollback.Error)
	assert.Equal(t, ReasonHostCommandFailed, reason)
	assert.Contains(t, rollback.Error.Error(), "swap.img.swap")
	assert.Contains(t, rollback.Error.Error(), "/swap.img: swapon failed")
	hints, _ := errx.Hints(rollback.Error)
	joined := strings.Join(hints, "\n")
	assert.Contains(t, joined, "systemctl unmask 'swap.img.swap'")
	assert.Contains(t, joined, "ln -s '/opt/units/swap.img.swap' '/etc/systemd/system/swap.img.swap'")
	assert.Contains(t, joined, "/swap.img")
}

// A stale fstab entry is the operator's to fix, and the hint must say so rather
// than point at file permissions.
func TestDisableSwap_StaleFstabEntryNamesTheEntry(t *testing.T) {
	calls := stubSwap(t, false, osx.SwapChanges{})
	swapInUse = func() (bool, error) {
		return false, osx.ErrSwapDeviceNotFound.New("device with UUID abc not found in /dev/disk/by-uuid")
	}

	step, err := DisableSwap().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.FileMissing, reason)
	hints, _ := errx.Hints(report.Error)
	require.NotEmpty(t, hints)
	assert.Contains(t, hints[0], "/etc/fstab")
	assert.Empty(t, calls.order)
}

// A swap that failed to turn back on gets a swapon hint; an fstab line that
// wasn't put back is named in the hint, not only in the error.
func TestDisableSwap_RollbackHintsNameEachItem(t *testing.T) {
	stubSwap(t, true, someSwapChanges)
	restoreSwap = func(context.Context, osx.SwapChanges) error {
		return errors.Join(
			osx.ErrInvalidSwapFile.New("/swap.img: swapon failed, invalid swap file").WithProperty(osx.PathProperty, "/swap.img"),
			osx.ErrFileWrite.New("failed to write fstab file: /etc/fstab"),
		)
	}

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	require.NoError(t, step.Execute(context.Background()).Error)

	rollback := step.Rollback(context.Background())
	require.Error(t, rollback.Error)
	hints, _ := errx.Hints(rollback.Error)
	joined := strings.Join(hints, "\n")
	assert.Contains(t, joined, "sudo swapon '/swap.img'")
	assert.Contains(t, joined, `"/swap.img none swap sw 0 0"`)
	assert.NotContains(t, joined, "systemctl unmask")
}

// A record that isn't a SwapChanges is a bug, not "nothing to undo".
func TestDisableSwap_RollbackFailsOnAnUnreadableRecord(t *testing.T) {
	stubSwap(t, true, someSwapChanges)

	step, err := DisableSwap().Build()
	require.NoError(t, err)
	require.NoError(t, step.Execute(context.Background()).Error)
	step.State().Local().Set(swapChangesKey, map[string]any{"MaskedUnits": []any{"swap.img.swap"}})

	rollback := step.Rollback(context.Background())
	require.Error(t, rollback.Error)
	reason, _ := errx.ReasonOf(rollback.Error)
	assert.Equal(t, reasons.Internal, reason)
}

// In a workflow under --rollback-on-error, a later step's failure undoes what
// disable-swap recorded, through automa's per-step state.
func TestDisableSwap_LaterFailureRestoresTheRecordInAWorkflow(t *testing.T) {
	calls := stubSwap(t, true, someSwapChanges)
	failing := automa.NewStepBuilder().WithId("fails").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			return automa.FailureReport(stp, automa.WithError(assert.AnError))
		})

	wf, err := automa.NewWorkflowBuilder().WithId("wf").
		WithExecutionMode(automa.RollbackOnError).
		Steps(DisableSwap(), failing).
		Build()
	require.NoError(t, err)

	report := wf.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, []string{"disable", "restore"}, calls.order)
	assert.Equal(t, someSwapChanges, calls.restored)
}

// A failed disable gets hints for what failed: only a swapoff failure points
// at free memory.
func TestDisableSwap_FailureHintsMatchWhatFailed(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		notWant string
	}{
		{"swapoff", osx.ErrSwapOutOfMemory.New("/swap.img: swapoff failed, out of memory"), "free -h", "/etc/fstab is"},
		{"fstab write", osx.ErrFileWrite.New("failed to write fstab file: /etc/fstab"), "/etc/fstab is a regular, writable file", "free -h"},
		{"mask", osx.ErrSystemdOperation.New("failed to mask some swap units: swap.img.swap"), "systemctl list-units --type swap", "free -h"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := stubSwap(t, true, osx.SwapChanges{})
			disableSwap = func(context.Context) (osx.SwapChanges, error) {
				calls.order = append(calls.order, "disable")
				return osx.SwapChanges{}, tt.err
			}

			step, err := DisableSwap().Build()
			require.NoError(t, err)
			report := step.Execute(context.Background())
			require.Error(t, report.Error)

			hints, _ := errx.Hints(report.Error)
			joined := strings.Join(hints, "\n")
			assert.Contains(t, joined, tt.want)
			assert.NotContains(t, joined, tt.notWant)
		})
	}
}

// In a workflow under --rollback-on-error, disable-swap's own midway failure
// undoes the part it recorded.
func TestDisableSwap_OwnFailureRestoresThePartialRecordInAWorkflow(t *testing.T) {
	calls := stubSwap(t, true, osx.SwapChanges{})
	partial := osx.SwapChanges{MaskedUnits: []string{"swap.img.swap"}}
	disableSwap = func(context.Context) (osx.SwapChanges, error) {
		calls.order = append(calls.order, "disable")
		return partial, osx.ErrSwapOutOfMemory.New("/swap.img: swapoff failed, out of memory")
	}

	wf, err := automa.NewWorkflowBuilder().WithId("wf").
		WithExecutionMode(automa.RollbackOnError).
		Steps(DisableSwap()).
		Build()
	require.NoError(t, err)

	report := wf.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, []string{"disable", "restore"}, calls.order)
	assert.Equal(t, partial, calls.restored)
}
