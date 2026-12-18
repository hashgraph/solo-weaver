// SPDX-License-Identifier: Apache-2.0

//go:build integration

package steps

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/internal/network/shape"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

// These tests run the network teardown steps against a fake systemd that
// refuses the stop. The steps read their unit files at fixed host paths, so the
// tests write there, and run only on a host that has none of those files.
// Real systemd is never asked to stop, disable or reload anything.

// onlyOnAHostWithout skips the test on a host that has any of paths, which
// the test creates and the step deletes: a test killed before its cleanups
// would leave such a host without them. Otherwise it removes them when the
// test ends.
func onlyOnAHostWithout(t *testing.T, paths ...string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("This test requires root privileges")
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			t.Skipf("%s exists on this host", p)
		}
		t.Cleanup(func() { _ = os.Remove(p) })
	}
}

func writeUnitFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("[Unit]\n"), 0o644))
}

func Test_NftServiceTeardown_WarnsWhenTheStopFails_Integration(t *testing.T) {
	if _, err := os.Stat(firewall.HostNftPath); err == nil {
		t.Skipf("%s exists on this host; the step keeps the service", firewall.HostNftPath)
	}
	onlyOnAHostWithout(t, firewall.NetworkNftServiceUnitPath)
	writeUnitFile(t, firewall.NetworkNftServiceUnitPath)
	// The state query fails too: the stop must not depend on it.
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "GetAll", "StopUnit")

	step, err := NftServiceTeardown().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, firewall.NetworkNftService+" was not stopped")
	require.Contains(t, warning, "Run: sudo systemctl stop "+firewall.NetworkNftService)
	require.NoFileExists(t, firewall.NetworkNftServiceUnitPath)
}

func Test_TcEgressServiceTeardown_WarnsWhenTheStopFails_Integration(t *testing.T) {
	onlyOnAHostWithout(t, shape.TcEgressServiceUnitPath, shape.TcEgressScriptPath)
	writeUnitFile(t, shape.TcEgressServiceUnitPath)
	writeUnitFile(t, shape.TcEgressScriptPath)
	// The state query fails too: the stop must not depend on it.
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "GetAll", "StopUnit")

	step, err := TcEgressServiceTeardown().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, shape.TcEgressService+" was not stopped")
	require.Contains(t, warning, "Run: sudo systemctl stop "+shape.TcEgressService)
	require.NoFileExists(t, shape.TcEgressServiceUnitPath)
	require.NoFileExists(t, shape.TcEgressScriptPath)
}

func Test_DNSRefreshServiceTeardown_WarnsWhenTheStopFails_Integration(t *testing.T) {
	onlyOnAHostWithout(t, firewall.DNSRefreshTimerUnitPath, firewall.DNSRefreshServiceUnitPath)
	writeUnitFile(t, firewall.DNSRefreshTimerUnitPath)
	writeUnitFile(t, firewall.DNSRefreshServiceUnitPath)
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "StopUnit")

	step, err := DNSRefreshServiceTeardown().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, firewall.DNSRefreshTimer+" was not stopped")
	require.Contains(t, warning, "Run: sudo systemctl stop "+firewall.DNSRefreshTimer)
	require.NoFileExists(t, firewall.DNSRefreshTimerUnitPath)
	require.NoFileExists(t, firewall.DNSRefreshServiceUnitPath)
}

func Test_NetworkTeardowns_SayToStopWhenTheyFailAfterAFailedStop_Integration(t *testing.T) {
	tests := []struct {
		name  string
		step  func() *automa.StepBuilder
		unit  string
		files []string
	}{
		{"bandwidth shaper", TcEgressServiceTeardown, shape.TcEgressService,
			[]string{shape.TcEgressServiceUnitPath, shape.TcEgressScriptPath}},
		{"dns refresh", DNSRefreshServiceTeardown, firewall.DNSRefreshTimer,
			[]string{firewall.DNSRefreshTimerUnitPath, firewall.DNSRefreshServiceUnitPath}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			onlyOnAHostWithout(t, tc.files...)
			for _, f := range tc.files {
				writeUnitFile(t, f)
			}
			// The stop is refused and the closing daemon-reload fails.
			rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "StopUnit", "Reload")

			step, err := tc.step().Build()
			require.NoError(t, err)
			report := step.Execute(context.Background())

			require.Equal(t, automa.StatusFailed, report.Status)
			require.Contains(t, report.Metadata[models.ReportMetaWarning], tc.unit+" was not stopped")
			resolution, _ := errorx.ExtractProperty(report.Error, models.ErrPropertyResolution)
			require.Contains(t, resolution, "Stop: sudo systemctl stop "+tc.unit)
		})
	}
}

func Test_NftServiceTeardown_SaysToStopWhenTheDisableFailsAfterAFailedStop_Integration(t *testing.T) {
	if _, err := os.Stat(firewall.HostNftPath); err == nil {
		t.Skipf("%s exists on this host; the step keeps the service", firewall.HostNftPath)
	}
	onlyOnAHostWithout(t, firewall.NetworkNftServiceUnitPath)
	writeUnitFile(t, firewall.NetworkNftServiceUnitPath)
	rejectingSystemd(t, "org.freedesktop.DBus.Error.AccessDenied", "StopUnit", "DisableUnitFiles")

	step, err := NftServiceTeardown().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status)
	require.Contains(t, report.Metadata[models.ReportMetaWarning], firewall.NetworkNftService+" was not stopped")
	resolution, _ := errorx.ExtractProperty(report.Error, models.ErrPropertyResolution)
	require.Contains(t, resolution, "Stop: sudo systemctl stop "+firewall.NetworkNftService)
}
