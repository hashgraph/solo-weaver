// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/godbus/dbus/v5"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

// TestNetworkFirewallDelete_RemovesTable verifies the step deletes the live inet
// host table (and its on-disk artifact) via the firewall manager.
func TestNetworkFirewallDelete_RemovesTable(t *testing.T) {
	r := &fakeFwRunner{exists: true}
	nftPath := withStubbedFirewall(t, r)
	// Seed an on-disk artifact so we can assert the delete removes it.
	require.NoError(t, os.MkdirAll(filepath.Dir(nftPath), 0o755))
	require.NoError(t, os.WriteFile(nftPath, []byte("table inet weaver-host-firewall {}\n"), 0o644))

	step, err := NetworkFirewallDelete().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.True(t, r.deleted, "delete step should remove the live table")
	require.NoFileExists(t, nftPath, "delete step should remove the on-disk nft artifact")
}

// TestNetworkFirewallDelete_Idempotent verifies deleting when no table is present
// is a no-op success (firewall.Manager.Delete existence-checks first).
func TestNetworkFirewallDelete_Idempotent(t *testing.T) {
	r := &fakeFwRunner{exists: false}
	withStubbedFirewall(t, r)

	step, err := NetworkFirewallDelete().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.False(t, r.deleted, "no live table present, nothing to delete")
}

// fakeTimerStop makes the firewall steps see stopErr from the DNS refresh
// timer stop, and no error from removing its files.
func fakeTimerStop(t *testing.T, stopErr error) {
	t.Helper()
	prev := removeDNSRefreshTimer
	removeDNSRefreshTimer = func(context.Context) (error, error) { return stopErr, nil }
	t.Cleanup(func() { removeDNSRefreshTimer = prev })
}

func TestNetworkFirewallDelete_WarnsWhenTheTimerStopFails(t *testing.T) {
	withStubbedFirewall(t, &fakeFwRunner{exists: true})
	fakeTimerStop(t, errorx.ExternalError.New("access denied"))

	step, err := NetworkFirewallDelete().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, firewall.DNSRefreshTimer+" was not stopped")
	require.Contains(t, warning, "Run: sudo systemctl stop "+firewall.DNSRefreshTimer)
}

func TestNetworkFirewallDelete_AMissingTimerIsNotAWarning(t *testing.T) {
	withStubbedFirewall(t, &fakeFwRunner{exists: true})
	fakeTimerStop(t, dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"})

	step, err := NetworkFirewallDelete().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	require.Empty(t, report.Metadata[models.ReportMetaWarning])
}

// Delete removes its files after the timer; one it cannot remove fails the
// step, which keeps the stop's warning and says to stop the timer first.
func TestNetworkFirewallDelete_SaysToStopTheTimerWhenItFailsAfterAFailedStop(t *testing.T) {
	nftPath := withStubbedFirewall(t, &fakeFwRunner{exists: true})
	// A non-empty directory where the nft artifact goes cannot be removed.
	require.NoError(t, os.MkdirAll(filepath.Join(nftPath, "keep"), 0o755))
	fakeTimerStop(t, errorx.ExternalError.New("access denied"))

	step, err := NetworkFirewallDelete().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status)
	require.Contains(t, report.Metadata[models.ReportMetaWarning], firewall.DNSRefreshTimer+" was not stopped")
	resolution, _ := errorx.ExtractProperty(report.Error, models.ErrPropertyResolution)
	require.Contains(t, resolution, "Stop: sudo systemctl stop "+firewall.DNSRefreshTimer)
}
