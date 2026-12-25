// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/daemonkit"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	workflowsteps "github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newDaemonVersionCmd returns a command carrying just the --daemon-version flag,
// optionally marked as explicitly set by the operator.
func newDaemonVersionCmd(t *testing.T, explicit string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "install"}
	// cobra.Command.Context() returns nil until Execute sets it; the resolver reads
	// it, so stand in for what a real invocation would have done.
	cmd.SetContext(context.Background())
	var v string
	common.FlagDaemonVersion().SetVarP(cmd, &v, false)
	if explicit != "" {
		// SetVarP registers on PersistentFlags; cmd.Flags() only reflects it after
		// cobra's pre-Execute merge, which a direct unit-test call never performs.
		require.NoError(t, cmd.PersistentFlags().Set(common.FlagDaemonVersion().Name, explicit))
	}
	return cmd
}

func TestIsDownloadableDaemonVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		version string
		want    bool
		why     string
	}{
		{"released version", "1.4.2", true, "a stamped release resolves to a published artifact"},
		{"released version with prerelease", "1.4.2-rc1", true, "prerelease tags are published too"},
		{"taskfile default", "0.0.0", false, "the Taskfile's VERSION default has no release"},
		{"unstamped build", "dev", false, "the version package's placeholder has no release"},
		{"empty", "", false, "an empty version cannot resolve"},
		{"not a version", "not-a-version", false, "an unparseable version cannot resolve"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := newDaemonVersionCmd(t, "")
			require.Equal(t, tc.want, isDownloadableDaemonVersion(cmd, tc.version), tc.why)
		})
	}
}

// An operator who names a version has made a claim about what exists; let the
// download attempt produce the error rather than pre-judging it here.
func TestIsDownloadableDaemonVersion_ExplicitFlagIsAlwaysTrusted(t *testing.T) {
	t.Parallel()

	cmd := newDaemonVersionCmd(t, "0.0.0")
	require.True(t, isDownloadableDaemonVersion(cmd, "0.0.0"),
		"an explicitly-passed --daemon-version must not be second-guessed")
}

// models.SetPaths is process-wide, so these cases cannot run in parallel.
func TestInstalledDaemonBinaryPath(t *testing.T) {
	home := t.TempDir()
	restore := models.SetPaths(home)
	defer restore()

	binDir := models.Paths().BinDir
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	installed := filepath.Join(binDir, software.DaemonBinaryName)

	require.Empty(t, installedDaemonBinaryPath(), "nothing is installed yet")

	// A non-executable file is a leftover or partial write, not an installed daemon.
	require.NoError(t, os.WriteFile(installed, []byte("x"), 0o644))
	require.Empty(t, installedDaemonBinaryPath(), "a non-executable file is not an installed daemon")

	require.NoError(t, os.Chmod(installed, 0o755))
	require.Equal(t, installed, installedDaemonBinaryPath(), "an executable binary in BinDir is a usable source")
}

// The quiet resolver is what stands between the operator and the prompt, so its
// precedence order is asserted end to end. Not parallel: it mutates the
// process-wide paths, the daemon flag vars, and the environment.
func TestResolveDaemonBinarySource(t *testing.T) {
	home := t.TempDir()
	restore := models.SetPaths(home)
	defer restore()

	binDir := models.Paths().BinDir
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	installed := filepath.Join(binDir, software.DaemonBinaryName)

	// flagDaemonBin/flagDaemonVersion are package-level flag targets shared across
	// this package's commands; restore them so later tests see the real defaults.
	origBin, origVersion := flagDaemonBin, flagDaemonVersion
	defer func() { flagDaemonBin, flagDaemonVersion = origBin, origVersion }()
	flagDaemonVersion = "0.0.0"
	t.Setenv(envDaemonBin, "")

	t.Run("nothing available is an error, not a prompt", func(t *testing.T) {
		fakeDaemonQuery(t, func(context.Context, string) (bool, error) { return false, nil })
		flagDaemonBin = ""
		cmd := newDaemonVersionCmd(t, "")

		source, err := resolveDaemonBinarySource(cmd)
		require.Error(t, err, "a placeholder version with no installed binary cannot resolve")
		require.Empty(t, source.BinPath)
	})

	t.Run("nothing available is not an error when the daemon state is unknown", func(t *testing.T) {
		// ensureBlockNodeDaemon installs nothing then, so no source is needed.
		fakeDaemonQuery(t, func(context.Context, string) (bool, error) {
			return false, errorx.ExternalError.New("failed to connect to systemd")
		})
		flagDaemonBin = ""
		cmd := newDaemonVersionCmd(t, "")

		source, err := resolveDaemonBinarySource(cmd)
		require.NoError(t, err)
		require.Empty(t, source.BinPath)
	})

	t.Run("an installed binary resolves it", func(t *testing.T) {
		fakeDaemonQuery(t, func(context.Context, string) (bool, error) { return false, nil })
		flagDaemonBin = ""
		require.NoError(t, os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755))
		defer func() { require.NoError(t, os.Remove(installed)) }()

		source, err := resolveDaemonBinarySource(newDaemonVersionCmd(t, ""))
		require.NoError(t, err)
		require.Equal(t, installed, source.BinPath)
	})

	t.Run("the environment beats an installed binary", func(t *testing.T) {
		fakeDaemonQuery(t, func(context.Context, string) (bool, error) { return false, nil })
		flagDaemonBin = ""
		require.NoError(t, os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755))
		defer func() { require.NoError(t, os.Remove(installed)) }()
		t.Setenv(envDaemonBin, "/from/env/solo-provisioner-daemon")

		source, err := resolveDaemonBinarySource(newDaemonVersionCmd(t, ""))
		require.NoError(t, err)
		require.Equal(t, "/from/env/solo-provisioner-daemon", source.BinPath)
	})

	t.Run("the flag beats everything", func(t *testing.T) {
		flagDaemonBin = "/from/flag/solo-provisioner-daemon"
		require.NoError(t, os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755))
		defer func() { require.NoError(t, os.Remove(installed)) }()
		t.Setenv(envDaemonBin, "/from/env/solo-provisioner-daemon")

		source, err := resolveDaemonBinarySource(newDaemonVersionCmd(t, ""))
		require.NoError(t, err)
		require.Equal(t, "/from/flag/solo-provisioner-daemon", source.BinPath)
	})

	// A released build needs no local binary — the catalog download can supply it.
	t.Run("a downloadable version resolves without a local binary", func(t *testing.T) {
		fakeDaemonQuery(t, func(context.Context, string) (bool, error) { return false, nil })
		flagDaemonBin = ""
		flagDaemonVersion = "1.4.2"
		defer func() { flagDaemonVersion = "0.0.0" }()

		source, err := resolveDaemonBinarySource(newDaemonVersionCmd(t, ""))
		require.NoError(t, err)
		require.Empty(t, source.BinPath, "an empty BinPath selects the auto-download path")
		require.Equal(t, "1.4.2", source.Version)
	})
}

// fakeRunningDaemon makes ensureBlockNodeDaemon see a running daemon whose
// GET /status reports the given components, until the test ends.
func fakeRunningDaemon(t *testing.T, components ...string) {
	t.Helper()
	status := daemon.StatusResponse{Components: map[string]daemon.ComponentStatus{}}
	for _, name := range components {
		status.Components[name] = daemon.ComponentStatus{}
	}
	fakeRunningDaemonStatus(t, status)
}

// fakeRunningDaemonStatus is fakeRunningDaemon with the whole /status body.
func fakeRunningDaemonStatus(t *testing.T, status daemon.StatusResponse) {
	t.Helper()
	// t.TempDir() paths on macOS are too long for a unix socket.
	dir, err := os.MkdirTemp("/tmp", "bnd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	prevRunning, prevSock := isDaemonRunning, daemonSockPath
	isDaemonRunning = func(context.Context, string) (bool, error) { return true, nil }
	daemonSockPath = func() string { return sockPath }
	t.Cleanup(func() { isDaemonRunning, daemonSockPath = prevRunning, prevSock })
}

func newOfferCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "reconfigure"}
	cmd.SetContext(context.Background())
	return cmd
}

func TestEnsureBlockNodeDaemon_RunningDaemonWithoutBlockNodeFails(t *testing.T) {
	// A re-run after a failed offer: the daemon is up, so nothing provisions
	// it again, but it still runs without block-node.
	fakeRunningDaemon(t, daemon.ComponentNameNetwork)

	err := ensureBlockNodeDaemon(newOfferCmd(), "block-node", workflowsteps.DaemonBinarySource{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon is running without expected component(s): "+daemon.ComponentNameBlockNode)
}

func TestEnsureBlockNodeDaemon_RunningDaemonWithBlockNodeSucceeds(t *testing.T) {
	fakeRunningDaemon(t, daemon.ComponentNameNetwork, daemon.ComponentNameBlockNode)

	err := ensureBlockNodeDaemon(newOfferCmd(), "block-node", workflowsteps.DaemonBinarySource{})

	require.NoError(t, err)
}

func TestEnsureBlockNodeDaemon_RunningDaemonWithoutStatusFails(t *testing.T) {
	// The unit is active but nothing answers /status (a daemon that crashed
	// after READY, say), so block-node cannot be confirmed.
	fakeRunningDaemon(t)
	daemonSockPath = func() string { return filepath.Join(os.TempDir(), "no-daemon-here.sock") }

	err := ensureBlockNodeDaemon(newOfferCmd(), "block-node", workflowsteps.DaemonBinarySource{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not return a readable /status")
	assert.NotContains(t, err.Error(), "is running", "the unit may be restarting by the time /status is read")
}

func TestEnsureBlockNodeDaemon_OtherComponentProblemsDoNotFailBlockNode(t *testing.T) {
	// A consensus-node whose upgrade directory is not ready yet is a state the
	// daemon runs in by design; it is not block-node's to report.
	fakeRunningDaemonStatus(t, daemon.StatusResponse{
		Components: map[string]daemon.ComponentStatus{
			daemon.ComponentNameNetwork:       {},
			daemon.ComponentNameBlockNode:     {},
			daemon.ComponentNameConsensusNode: {},
		},
		ProbeErrors: map[string]daemonkit.StatusError{
			daemon.ComponentNameConsensusNode: {Reason: "UpgradeDirNotWritable", Message: "upgrade dir not group-writable"},
		},
	})

	err := ensureBlockNodeDaemon(newOfferCmd(), "block-node", workflowsteps.DaemonBinarySource{})

	require.NoError(t, err)
}

// fakeDaemonQuery makes the daemon offer see query's answer for the daemon
// service state, and fails the test if it goes on to run the install workflow.
func fakeDaemonQuery(t *testing.T, query func(context.Context, string) (bool, error)) {
	t.Helper()
	prevRunning, prevRun := isDaemonRunning, runDaemonInstallWorkflow
	isDaemonRunning = query
	runDaemonInstallWorkflow = func(context.Context, automa.Builder) error {
		t.Fatal("the daemon offer must not install the daemon in this test")
		return nil
	}
	t.Cleanup(func() { isDaemonRunning, runDaemonInstallWorkflow = prevRunning, prevRun })
}

func TestEnsureBlockNodeDaemon_WarnsAndSkipsWhenTheDaemonStateIsUnknown(t *testing.T) {
	fakeDaemonQuery(t, func(context.Context, string) (bool, error) {
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})
	cmd := &cobra.Command{Use: "install"}
	cmd.SetContext(context.Background())
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	err := ensureBlockNodeDaemon(cmd, "block-node", workflowsteps.DaemonBinarySource{})

	require.NoError(t, err, "the block node is installed; the daemon is a warning")
	require.Contains(t, stderr.String(), "solo-provisioner-daemon was not checked or installed")
	require.Contains(t, stderr.String(), "if sudo systemctl is-active solo-provisioner-daemon reports anything but active")
	require.Contains(t, stderr.String(), "failed to connect to systemd")
	require.Contains(t, stderr.String(),
		"sudo solo-provisioner daemon service install --components=block-node --bn-orbit=block-node")
	require.NotContains(t, stderr.String(), "{reason:")
}

// The resolver lets an unresolved source through when systemd did not answer;
// if systemd says "not running" by the time the block node is installed, the
// command fails with the resolver's cause instead of trying a download.
func TestEnsureBlockNodeDaemon_FailsWithTheResolverCauseWhenNothingCanBeInstalled(t *testing.T) {
	restore := models.SetPaths(t.TempDir())
	defer restore()
	t.Setenv(envDaemonBin, "")
	fakeDaemonQuery(t, func(context.Context, string) (bool, error) { return false, nil })
	cmd := newDaemonVersionCmd(t, "")

	err := ensureBlockNodeDaemon(cmd, "block-node", workflowsteps.DaemonBinarySource{Version: "0.0.0"})

	require.Error(t, err)
	require.Contains(t, err.Error(), "no solo-provisioner-daemon binary could be resolved")
}

// The resolver skips the local sources when the daemon is running; if it has
// stopped by the time the block node is installed, the installed binary is used.
func TestEnsureBlockNodeDaemon_UsesTheInstalledBinaryWhenTheResolverSkippedIt(t *testing.T) {
	restore := models.SetPaths(t.TempDir())
	defer restore()
	t.Setenv(envDaemonBin, "")
	binDir := models.Paths().BinDir
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	installed := filepath.Join(binDir, software.DaemonBinaryName)
	require.NoError(t, os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755))

	var got workflowsteps.DaemonBinarySource
	prevRunning, prevProvision := isDaemonRunning, provisionDaemon
	isDaemonRunning = func(context.Context, string) (bool, error) { return false, nil }
	provisionDaemon = func(_ *cobra.Command, _ string, source workflowsteps.DaemonBinarySource) error {
		got = source
		return nil
	}
	t.Cleanup(func() { isDaemonRunning, provisionDaemon = prevRunning, prevProvision })

	err := ensureBlockNodeDaemon(newDaemonVersionCmd(t, ""), "block-node", workflowsteps.DaemonBinarySource{Version: "0.0.0"})

	require.NoError(t, err)
	require.Equal(t, installed, got.BinPath)
}

func TestEnsureBlockNodeDaemon_TheUnknownStateWarningNamesTheResolvedBinary(t *testing.T) {
	fakeDaemonQuery(t, func(context.Context, string) (bool, error) {
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})
	cmd := &cobra.Command{Use: "install"}
	cmd.SetContext(context.Background())
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	err := ensureBlockNodeDaemon(cmd, "block-node", workflowsteps.DaemonBinarySource{BinPath: "/opt/bin/solo-provisioner-daemon"})

	require.NoError(t, err)
	require.Contains(t, stderr.String(),
		"--components=block-node --bn-orbit=block-node --daemon-bin=/opt/bin/solo-provisioner-daemon")
}

// upgrade takes the namespace from state, which can be empty.
func TestEnsureBlockNodeDaemon_TheUnknownStateWarningOmitsAnEmptyOrbit(t *testing.T) {
	fakeDaemonQuery(t, func(context.Context, string) (bool, error) {
		return false, errorx.ExternalError.New("failed to connect to systemd")
	})
	cmd := &cobra.Command{Use: "upgrade"}
	cmd.SetContext(context.Background())
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	err := ensureBlockNodeDaemon(cmd, "", workflowsteps.DaemonBinarySource{})

	require.NoError(t, err)
	require.Contains(t, stderr.String(), "run: sudo solo-provisioner daemon service install --components=block-node\n")
	require.NotContains(t, stderr.String(), "--bn-orbit")
}
