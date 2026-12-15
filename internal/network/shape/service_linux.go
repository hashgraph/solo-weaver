// SPDX-License-Identifier: Apache-2.0

//go:build linux

package shape

import (
	"context"
	"os"

	"github.com/hashgraph/solo-weaver/internal/network/unitconv"
	"github.com/hashgraph/solo-weaver/internal/templates"
	soos "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/joomcode/errorx"
)

// EnsureTcEgressUnit installs the embedded bandwidth-shaper unit at
// TcEgressServiceUnitPath, daemon-reloads, and enables it for boot.
// See unitconv.EnsureUnit for the convergence rules (#980).
func EnsureTcEgressUnit(ctx context.Context) error {
	content, err := templates.Files.ReadFile(tcEgressServiceTemplate)
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to read embedded %s", tcEgressServiceTemplate)
	}
	return unitconv.EnsureUnit(ctx, TcEgressServiceUnitPath, TcEgressService, content)
}

// RestartTcEgressService restarts the bandwidth-shaper oneshot so it replays the
// boot script. It writes nothing, so it is safe under the daemon's read-only fs.
func RestartTcEgressService(ctx context.Context) error {
	return soos.RestartService(ctx, TcEgressService)
}

// RemoveTcEgressUnit is the teardown counterpart to EnsureTcEgressUnit: it
// removes the boot script, then stops, disables and removes the unit, then
// daemon-reloads. Callers must tear the egress hierarchy down first — this
// removes only the boot-replay machinery, not the live tc state.
//
// The script is removed first because it is the guard the startup migration
// keys on; see docs/dev/traffic-shaper.md. Idempotent.
//
// A failed stop does not stop the teardown: it comes back as stopErr, for the
// caller to log and report, and err is nil unless a later step failed.
func RemoveTcEgressUnit(ctx context.Context) (stopErr, err error) {
	_, statErr := os.Stat(TcEgressServiceUnitPath)
	unitPresent := statErr == nil

	// Removed even when the unit is already gone, so no orphaned script is left.
	if err := os.Remove(TcEgressScriptPath); err != nil && !os.IsNotExist(err) {
		return nil, errorx.ExternalError.Wrap(err, "failed to remove boot script %s", TcEgressScriptPath)
	}

	if !unitPresent {
		return nil, nil
	}

	// Stopped whatever its state: with no ExecStop, a stop runs nothing and
	// leaves the live tc state alone.
	stopErr = soos.StopService(ctx, TcEgressService)
	if err := soos.DisableService(ctx, TcEgressService); err != nil {
		return stopErr, errorx.ExternalError.Wrap(err, "failed to disable %s", TcEgressService)
	}
	if err := os.Remove(TcEgressServiceUnitPath); err != nil && !os.IsNotExist(err) {
		return stopErr, errorx.ExternalError.Wrap(err, "failed to remove unit file %s", TcEgressServiceUnitPath)
	}
	return stopErr, soos.DaemonReload(ctx)
}
