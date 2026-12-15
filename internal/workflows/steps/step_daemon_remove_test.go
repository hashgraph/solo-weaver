// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package steps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/templates"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemoveDaemonServiceStep_RemovesUnitLinksWhenSystemdIsUnreachable: when
// systemctl disable cannot run, the step still leaves no link to the deleted unit.
func TestRemoveDaemonServiceStep_RemovesUnitLinksWhenSystemdIsUnreachable(t *testing.T) {
	dir := t.TempDir()
	deadBus := filepath.Join(dir, "no-bus")
	// godbus reads the first on linux and the second on darwin.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+deadBus)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", deadBus)

	paths := models.WeaverPaths{
		DaemonServiceSandboxPath: filepath.Join(dir, "sandbox", "solo-provisioner-daemon.service"),
		DaemonServiceSymlinkPath: filepath.Join(dir, "usr-lib", "solo-provisioner-daemon.service"),
	}
	unitLink := filepath.Join(dir, "etc", "solo-provisioner-daemon.service")
	wantsLink := filepath.Join(dir, "etc", "multi-user.target.wants", "solo-provisioner-daemon.service")
	prevUnit, prevWants := daemonUnitLink, daemonWantsLink
	daemonUnitLink, daemonWantsLink = unitLink, wantsLink
	t.Cleanup(func() { daemonUnitLink, daemonWantsLink = prevUnit, prevWants })

	for _, link := range []string{paths.DaemonServiceSymlinkPath, unitLink, wantsLink} {
		require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
		require.NoError(t, os.Symlink(paths.DaemonServiceSandboxPath, link))
	}

	step, err := RemoveDaemonServiceStep(paths).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")

	for _, link := range []string{paths.DaemonServiceSymlinkPath, unitLink, wantsLink} {
		_, err := os.Lstat(link)
		assert.True(t, os.IsNotExist(err), "%s should be removed", link)
	}
}

// TestRemoveDaemonServiceStep_WarnsInTheSummaryWhenALinkIsKept: a link the step
// leaves in place shows in the run summary, not only in the log file.
func TestRemoveDaemonServiceStep_WarnsInTheSummaryWhenALinkIsKept(t *testing.T) {
	dir := t.TempDir()
	deadBus := filepath.Join(dir, "no-bus")
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+deadBus)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", deadBus)

	paths := models.WeaverPaths{
		DaemonServiceSandboxPath: filepath.Join(dir, "sandbox", "solo-provisioner-daemon.service"),
		DaemonServiceSymlinkPath: filepath.Join(dir, "usr-lib", "solo-provisioner-daemon.service"),
	}
	unitLink := filepath.Join(dir, "etc", "solo-provisioner-daemon.service")
	prevUnit, prevWants := daemonUnitLink, daemonWantsLink
	daemonUnitLink, daemonWantsLink = unitLink, filepath.Join(dir, "etc", "multi-user.target.wants", "solo-provisioner-daemon.service")
	t.Cleanup(func() { daemonUnitLink, daemonWantsLink = prevUnit, prevWants })
	require.NoError(t, os.MkdirAll(filepath.Dir(unitLink), 0o755))
	require.NoError(t, os.WriteFile(unitLink, []byte("[Unit]\n"), 0o644))

	step, err := RemoveDaemonServiceStep(paths).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status, "teardown keeps going")
	// The dead bus fails the stop too, so its warning comes first.
	lines := strings.Split(report.Metadata[models.ReportMetaWarning], "\n")
	require.Len(t, lines, 2)
	assert.True(t, strings.HasPrefix(lines[0], "solo-provisioner-daemon was not stopped; teardown went on: "), lines[0])
	assert.Equal(t, "Left "+unitLink+" in place: it is not a symlink to "+paths.DaemonServiceSandboxPath+". Check: ls -l "+unitLink, lines[1])
}

// TestDaemonWantsLink_MatchesTheUnitsWantedBy: enable creates the .wants link
// under the unit's WantedBy target, so the path removed must follow it.
func TestDaemonWantsLink_MatchesTheUnitsWantedBy(t *testing.T) {
	unit, err := templates.Render(daemonServiceTemplatePath, daemonServiceTemplateData{})
	require.NoError(t, err)

	var wantedBy []string
	for line := range strings.SplitSeq(unit, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "WantedBy="); ok {
			wantedBy = append(wantedBy, strings.Fields(v)...)
		}
	}
	wantsDir := filepath.Base(filepath.Dir(daemonWantsLink))
	assert.Equal(t, []string{strings.TrimSuffix(wantsDir, ".wants")}, wantedBy)
}

// TestRemoveDaemonServiceFiles_UnitLinks: a unit link is removed only when it is
// a symlink into the sandbox unit, whether or not that unit file still exists.
func TestRemoveDaemonServiceFiles_UnitLinks(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, link, sandbox string)
		wantGone bool
		wantWarn bool
	}{
		{
			name:     "dangling link into the sandbox is removed",
			setup:    func(t *testing.T, link, sandbox string) { require.NoError(t, os.Symlink(sandbox, link)) },
			wantGone: true,
		},
		{
			name: "link to another unit is kept",
			setup: func(t *testing.T, link, _ string) {
				require.NoError(t, os.Symlink("/usr/lib/systemd/system/other.service", link))
			},
			wantWarn: true,
		},
		{
			name:     "regular file is kept",
			setup:    func(t *testing.T, link, _ string) { require.NoError(t, os.WriteFile(link, []byte("[Unit]\n"), 0o644)) },
			wantWarn: true,
		},
		{
			name:     "missing link is fine",
			setup:    func(*testing.T, string, string) {},
			wantGone: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sandbox := filepath.Join(dir, "sandbox", "solo-provisioner-daemon.service")
			usrLib := filepath.Join(dir, "usr-lib", "solo-provisioner-daemon.service")
			link := filepath.Join(dir, "etc", "solo-provisioner-daemon.service")
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			tt.setup(t, link, sandbox)
			logs := captureLogs(t)

			warnings := removeDaemonServiceFiles(sandbox, usrLib, link)

			_, err := os.Lstat(link)
			assert.Equal(t, tt.wantGone, os.IsNotExist(err), "link removed")
			assert.Equal(t, tt.wantWarn, len(warnLines(logs)) > 0, "warned: %s", logs.String())
			assert.Equal(t, tt.wantWarn, len(warnings) == 1, "returned warnings: %q", warnings)
		})
	}
}

// TestRemoveDaemonServiceFiles_RelativeLinkUnderASymlinkedDir: a relative target
// resolves from the link's real directory, as the kernel follows it, so a ".."
// that only lexically lands on the sandbox unit is kept.
func TestRemoveDaemonServiceFiles_RelativeLinkUnderASymlinkedDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "real", "etc", "system"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(dir, "real", "etc"), filepath.Join(dir, "etc")))
	sandbox := filepath.Join(dir, "opt", "sandbox", "solo-provisioner-daemon.service")
	require.NoError(t, os.MkdirAll(filepath.Dir(sandbox), 0o755))
	link := filepath.Join(dir, "etc", "system", "solo-provisioner-daemon.service")
	// Followed by the kernel, this is <dir>/real/opt/sandbox/..., not the sandbox unit.
	require.NoError(t, os.Symlink(filepath.Join("..", "..", "opt", "sandbox", "solo-provisioner-daemon.service"), link))
	logs := captureLogs(t)

	warnings := removeDaemonServiceFiles(sandbox, filepath.Join(dir, "usr-lib", "solo-provisioner-daemon.service"), link)

	_, err := os.Lstat(link)
	assert.NoError(t, err, "link kept")
	assert.Len(t, warnLines(logs), 1, "warned: %s", logs.String())
	assert.Len(t, warnings, 1)
}

// TestRemoveDaemonServiceFiles_UnitLinksThroughASymlinkedDir: systemd writes the
// resolved unit path into the links, so a sandbox under a symlinked directory
// (such as /opt/solo on a data disk) still matches.
func TestRemoveDaemonServiceFiles_UnitLinksThroughASymlinkedDir(t *testing.T) {
	tests := []struct {
		name       string
		sandboxDir bool   // whether the sandbox directory still exists
		linkTo     string // link target, relative to the real directory
		relative   bool   // write the link target relative to the link
		wantGone   bool
	}{
		{name: "resolved link is removed", sandboxDir: true, linkTo: "weaver/sandbox/solo-provisioner-daemon.service", wantGone: true},
		{name: "resolved link is removed after the sandbox is gone", linkTo: "weaver/sandbox/solo-provisioner-daemon.service", wantGone: true},
		{name: "relative link is removed", sandboxDir: true, linkTo: "weaver/sandbox/solo-provisioner-daemon.service", relative: true, wantGone: true},
		{name: "link to another unit under the same directory is kept", sandboxDir: true, linkTo: "weaver/other/solo-provisioner-daemon.service"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			realDir := filepath.Join(dir, "data")
			alias := filepath.Join(dir, "opt")
			require.NoError(t, os.MkdirAll(realDir, 0o755))
			require.NoError(t, os.Symlink(realDir, alias))
			if tt.sandboxDir {
				require.NoError(t, os.MkdirAll(filepath.Join(realDir, "weaver", "sandbox"), 0o755))
			}
			sandbox := filepath.Join(alias, "weaver", "sandbox", "solo-provisioner-daemon.service")
			link := filepath.Join(dir, "etc", "solo-provisioner-daemon.service")
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			dest := filepath.Join(realDir, tt.linkTo)
			if tt.relative {
				rel, err := filepath.Rel(filepath.Dir(link), dest)
				require.NoError(t, err)
				dest = rel
			}
			require.NoError(t, os.Symlink(dest, link))
			logs := captureLogs(t)

			warnings := removeDaemonServiceFiles(sandbox, filepath.Join(dir, "usr-lib", "solo-provisioner-daemon.service"), link)

			_, err := os.Lstat(link)
			assert.Equal(t, tt.wantGone, os.IsNotExist(err), "link removed")
			assert.Equal(t, !tt.wantGone, len(warnLines(logs)) > 0, "warned: %s", logs.String())
			assert.Equal(t, !tt.wantGone, len(warnings) == 1, "returned warnings: %q", warnings)
			if !tt.wantGone && len(warnings) == 1 {
				assert.Contains(t, warnings[0], "it points at "+dest+", not "+sandbox)
			}
		})
	}
}
