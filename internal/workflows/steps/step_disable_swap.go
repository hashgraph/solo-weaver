// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/reasons"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	osx "github.com/hashgraph/solo-weaver/pkg/os"
)

const (
	DisableSwapStepId = "disable-swap"

	// swapChangesKey holds the osx.SwapChanges this step made, for its rollback.
	swapChangesKey = "swapChanges"

	keySwapsOff            = "swaps_off"
	keyCommentedFstabLines = "commented_fstab_lines"
	keyMaskedUnits         = "masked_units"
	keyReplacedUnitLinks   = "replaced_unit_links"
)

// swapInUse, disableSwap and restoreSwap are package vars so tests can stub the host.
var (
	swapInUse   = osx.SwapInUse
	disableSwap = osx.DisableSwap
	restoreSwap = osx.RestoreSwap
)

// DisableSwap disables swap on the system
// On execute, it runs the swapoff and ensures fstab is updated to prevent swap from being re-enabled on reboot
// On rollback, it restores exactly what execute changed: the swaps it turned off, the fstab lines it
// commented out and the units it masked. Swap that was already off is outside its rollback scope.
func DisableSwap() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId(DisableSwapStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			inUse, err := swapInUse()
			if err != nil && errorx.IsOfType(err, osx.ErrSwapDeviceNotFound) {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to check whether swap is in use"),
					reasons.FileMissing,
					"An uncommented swap entry in /etc/fstab points at a device or file that does not exist: comment it out, then re-run")))
			}
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to check whether swap is in use"),
					reasons.PreconditionNotMet,
					"Check that /proc/swaps and /etc/fstab are readable and that systemd answers 'systemctl list-units --type=swap'")))
			}
			if !inUse {
				return automa.SkippedReport(stp, automa.WithDetail("Swap is already disabled"))
			}

			// What DisableSwap changed is this run's to undo, even when it fails midway.
			changes, err := disableSwap(ctx)
			stp.State().Local().Set(swapChangesKey, changes)
			meta := swapChangesMeta(changes)
			logSwapChanges(stp, changes, "Swap changes this step made")
			if err != nil {
				return automa.FailureReport(stp, automa.WithMetadata(meta), automa.WithError(disableSwapFailure(err)))
			}
			if changes.IsEmpty() {
				return automa.SkippedReport(stp, automa.WithMetadata(meta), automa.WithDetail(
					"Swap was reported in use, but this step changed nothing"))
			}
			return automa.SuccessReport(stp, automa.WithMetadata(meta))

		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			val, present := stp.State().Local().Get(swapChangesKey)
			changes, ok := val.(osx.SwapChanges)
			if present && !ok {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.AssertionFailed.New("swap changes recorded as %T, not osx.SwapChanges", val),
					reasons.Internal)))
			}
			if changes.IsEmpty() {
				return automa.SkippedReport(stp, automa.WithDetail("Swap was not disabled by this step, skipping rollback"))
			}

			meta := swapChangesMeta(changes)
			logSwapChanges(stp, changes, "Restoring swap changes")
			// The undo must finish even when the run is being cancelled.
			if err := restoreSwap(context.WithoutCancel(ctx), changes); err != nil {
				failure := restoreSwapFailure(err, changes)
				// Rollback reports reach only the setup report, so the log carries the hints.
				hints, _ := errx.Hints(failure)
				logx.As().Error().Err(err).Str("step_id", stp.Id()).Strs("hints", hints).
					Msg("Swap was not fully restored")
				return automa.FailureReport(stp, automa.WithMetadata(meta), automa.WithError(failure))
			}

			return automa.SuccessReport(stp, automa.WithMetadata(meta),
				automa.WithDetail("Restored the swap changes listed in the metadata"))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Disabling swap")
			return ctx, nil

		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, report *automa.Report) {
			notify.As().StepFailure(ctx, stp, report, "Failed to disable swap")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, report *automa.Report) {
			notify.As().StepCompletion(ctx, stp, report, "Swap disabled successfully")
		})
}

// swapChangesMeta lists what DisableSwap changed for the step's report.
func swapChangesMeta(c osx.SwapChanges) automa.StringMap {
	meta := automa.StringMap{}
	if len(c.SwapsOff) > 0 {
		meta[keySwapsOff] = strings.Join(swapsOffText(c), ", ")
	}
	if len(c.FstabLines) > 0 {
		meta[keyCommentedFstabLines] = strings.Join(fstabLinesText(c), ", ")
	}
	if len(c.MaskedUnits) > 0 {
		meta[keyMaskedUnits] = strings.Join(c.MaskedUnits, ", ")
	}
	if len(c.ReplacedLinks) > 0 {
		meta[keyReplacedUnitLinks] = strings.Join(replacedLinksText(c), ", ")
	}
	return meta
}

func logSwapChanges(stp automa.Step, c osx.SwapChanges, msg string) {
	logx.As().Info().Str("step_id", stp.Id()).
		Strs(keySwapsOff, swapsOffText(c)).
		Strs(keyCommentedFstabLines, fstabLinesText(c)).
		Strs(keyMaskedUnits, c.MaskedUnits).
		Strs(keyReplacedUnitLinks, replacedLinksText(c)).
		Msg(msg)
}

// replacedLinksText lists each replaced link as "unit -> target", by unit.
func replacedLinksText(c osx.SwapChanges) []string {
	out := make([]string, 0, len(c.ReplacedLinks))
	for _, unit := range c.MaskedUnits {
		if target, ok := c.ReplacedLinks[unit]; ok {
			out = append(out, unit+" -> "+target)
		}
	}
	return out
}

func swapsOffText(c osx.SwapChanges) []string {
	out := make([]string, 0, len(c.SwapsOff))
	for _, s := range c.SwapsOff {
		out = append(out, fmt.Sprintf("%s (priority %d)", s.Path, s.Priority))
	}
	return out
}

// fstabLinesText quotes each line: fstab options contain commas.
func fstabLinesText(c osx.SwapChanges) []string {
	out := make([]string, 0, len(c.FstabLines))
	for _, l := range c.FstabLines {
		out = append(out, strconv.Quote(strings.TrimSuffix(l.Original, "\r")))
	}
	return out
}

// disableSwapFailure decorates a DisableSwap error with hints for the part
// that failed: the fstab rewrite, systemd, or swapoff.
func disableSwapFailure(err error) error {
	var hints []string
	switch {
	case errorx.HasTrait(err, osx.FileErrTrait):
		hints = []string{
			"Check that /etc/fstab is a regular, writable file (not a bind mount)",
			"Comment out its swap lines by hand with a '#', then re-run",
		}
	case errorx.HasTrait(err, osx.SystemdErrTrait):
		hints = []string{
			"Check the swap units with 'systemctl list-units --type swap' and that systemd answers 'systemctl is-system-running'",
			"Mask the active swap units by hand with 'sudo systemctl mask <unit>', then re-run",
		}
	default:
		hints = []string{
			"Check 'swapon --show' and 'free -h': swapoff fails when there is not enough free memory to move swapped pages back",
			"Turn swap off by hand with 'sudo swapoff -a', then re-run",
		}
	}
	return errx.Decorate(automa.StepExecutionError.Wrap(err, "failed to disable swap"), ReasonHostCommandFailed, hints...)
}

// restoreSwapFailure decorates what RestoreSwap left unrestored. The reason is
// FileMissing only when every item is a swap whose device is gone; the hints
// cover each kind of item present.
func restoreSwapFailure(err error, changes osx.SwapChanges) error {
	items := joinedErrors(err)
	var gone, notOn []string
	systemd, fstab := false, false
	for _, item := range items {
		path, _ := errorx.ExtractProperty(item, osx.PathProperty)
		switch {
		case errorx.IsOfType(item, osx.ErrSwapDeviceNotFound):
			gone = append(gone, fmt.Sprint(path))
		case errorx.HasTrait(item, osx.SwapErrTrait) && path != nil:
			notOn = append(notOn, fmt.Sprint(path))
		case errorx.HasTrait(item, osx.SystemdErrTrait):
			systemd = true
		default:
			fstab = true
		}
	}

	hints := []string{"Check what is back with 'swapon --show' and 'grep swap /etc/fstab'"}
	if len(gone) > 0 {
		hints = append(hints, fmt.Sprintf("Swap %s no longer exists, so it was not turned back on: re-create it, or remove its /etc/fstab line", strings.Join(gone, ", ")))
	}
	for _, path := range notOn {
		hints = append(hints, fmt.Sprintf("Turn swap back on by hand: 'sudo swapon %s'", shellQuote(path)))
	}
	if systemd && len(changes.MaskedUnits) == 0 {
		hints = append(hints, "Reload systemd by hand: 'sudo systemctl daemon-reload'")
	}
	if systemd && len(changes.MaskedUnits) > 0 {
		hints = append(hints, fmt.Sprintf("Unmask the swap units by hand: 'sudo systemctl unmask %s', then 'sudo systemctl daemon-reload'", shellQuoteAll(changes.MaskedUnits)))
		for _, unit := range changes.MaskedUnits {
			if target, ok := changes.ReplacedLinks[unit]; ok {
				hints = append(hints, fmt.Sprintf("If %s is missing after the unmask, put its link back: 'sudo ln -s %s %s'",
					unit, shellQuote(target), shellQuote("/etc/systemd/system/"+unit)))
			}
		}
	}
	if fstab && len(changes.FstabLines) > 0 {
		hints = append(hints, fmt.Sprintf("Make sure /etc/fstab has these lines uncommented: %s, then run 'sudo systemctl daemon-reload'",
			strings.Join(fstabLinesText(changes), ", ")))
	}

	reason := ReasonHostCommandFailed
	if len(gone) == len(items) {
		reason = reasons.FileMissing
	}
	return errx.Decorate(automa.StepExecutionError.Wrap(err, "failed to restore swap on rollback"), reason, hints...)
}

// shellQuoteAll quotes each word for a shell command line.
func shellQuoteAll(words []string) string {
	quoted := make([]string, 0, len(words))
	for _, w := range words {
		quoted = append(quoted, shellQuote(w))
	}
	return strings.Join(quoted, " ")
}

// joinedErrors returns the errors err joins, or err alone. errorx.IsOfType
// doesn't look inside an errors.Join.
func joinedErrors(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}
