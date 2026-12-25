// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	workflowsteps "github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	pkgos "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/semver"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
)

// daemonServiceName is the systemd unit for the solo-provisioner daemon; matched
// against systemd's active state to decide whether the daemon is already running.
const daemonServiceName = "solo-provisioner-daemon"

// Vars so tests can stand in for systemd, the daemon socket and the install
// workflow.
var (
	isDaemonRunning          = pkgos.IsServiceRunning
	daemonSockPath           = func() string { return models.Paths().DaemonSockPath }
	runDaemonInstallWorkflow = common.RunWorkflowBuilder
	provisionDaemon          = provisionBlockNodeDaemon
)

// ensureBlockNodeDaemon closes the gap between installing a block node and
// getting its traffic-shaper daemon running. Daemon activation is not a
// separate decision from the operator: it is part of the traffic-shaping
// bundle. install.go calls this only when TrafficShapingEnabled is true — a
// block node with the policy plane and tc shaping in place, but no daemon,
// would otherwise have no ingress prioritization (the veth HTB is never
// installed) and nothing reconciling the daemon-owned nft sets from statusz.
//
// When the daemon is not running, it installs and provisions the daemon
// (RBAC + daemon-bn.kubeconfig + systemd unit) scoped to this block node's
// namespace — no prompt, no flag. When it is running, the calling workflow
// has just written daemon.yaml and restarted it (#1018), so this only checks
// that the daemon runs block-node: a daemon that could not build it keeps
// running without it. Either way, nil means the daemon runs block-node,
// except when systemd cannot say whether it runs: then it prints a warning
// and returns nil.
// source picks where the daemon binary comes from (see
// resolveDaemonBinarySource).
func ensureBlockNodeDaemon(cmd *cobra.Command, namespace string, source workflowsteps.DaemonBinarySource) error {
	ctx := cmd.Context()

	// A running daemon was already restarted by the workflow, so it only needs
	// checking. When systemd cannot say, the daemon is left alone: installing
	// it would query, enable and start on a bus that does not answer. The block
	// node is installed, so that is a warning, not a failure.
	running, err := isDaemonRunning(ctx, daemonServiceName)
	if err != nil {
		logx.As().Warn().Err(err).Msg(
			"could not determine solo-provisioner-daemon service state; not installing it")
		install := "sudo solo-provisioner daemon service install --components=block-node"
		if namespace != "" {
			install += " --bn-orbit=" + namespace
		}
		if source.BinPath != "" {
			install += " --daemon-bin=" + source.BinPath
		}
		common.PrintWarnings(cmd.ErrOrStderr(), []string{
			daemonServiceName + " was not checked or installed; systemd did not say whether it is running: " +
				strings.TrimRight(doctor.OperatorMessage(err), ".") +
				". Once systemd answers, if sudo systemctl is-active " + daemonServiceName + " reports anything but active, run: " +
				install,
		})
		return nil
	}
	if running {
		return checkRunningBlockNodeDaemon(ctx)
	}
	// The resolver skips the local sources when the daemon was running, and
	// lets an empty source through when it could not tell; with the daemon now
	// known to be stopped, look again before giving up.
	if source.BinPath == "" {
		source.BinPath = localDaemonBinary()
	}
	if source.BinPath == "" && !isDownloadableDaemonVersion(cmd, source.Version) {
		return unresolvedDaemonBinaryError()
	}

	return provisionDaemon(cmd, namespace, source)
}

// checkRunningBlockNodeDaemon fails unless the running daemon reports
// block-node. It reads /status itself rather than running the check step:
// another component's problems (a consensus-node probe error, say) are not
// block-node's to fail on, and a step run as a workflow would save a second
// report over the calling command's, which is named to the same second. It
// fails when /status cannot be read, since a running daemon should answer.
func checkRunningBlockNodeDaemon(ctx context.Context) error {
	status, queryErr := workflowsteps.FetchDaemonStatusAfterRestart(ctx, daemonSockPath(), true)
	if status == nil {
		return workflowsteps.DaemonStatusUnreadableError(queryErr)
	}
	return workflowsteps.MissingDaemonComponentsError(status, []string{daemon.ComponentNameBlockNode}, nil)
}

// envDaemonBin is the environment-variable equivalent of --daemon-bin, for dev
// loops that would otherwise repeat the flag on every invocation.
const envDaemonBin = "SOLO_PROVISIONER_DAEMON_BIN"

// resolveDaemonBinarySource determines where ensureBlockNodeDaemon should get the
// daemon binary from, in descending precedence:
//
//  1. --daemon-bin — an explicit operator override; bypasses the catalog entirely.
//  2. SOLO_PROVISIONER_DAEMON_BIN — the same override without repeating the flag.
//  3. A daemon binary already installed at paths.BinDir. CLI self-install puts the
//     co-built binary there (see steps.InstallColocatedDaemonBinary), so a host
//     provisioned from a local build already has a matching daemon to install.
//  4. Auto-download from the infrastructure catalog, at --daemon-version (which
//     defaults to this CLI's own version — the CLI and daemon are co-released
//     under one tag, so a released build always resolves to a real artifact).
//
// An exhausted list is an error, never a prompt — which is what lets `upgrade`
// share this resolver despite its silent-convergence contract.
func resolveDaemonBinarySource(cmd *cobra.Command) (workflowsteps.DaemonBinarySource, error) {
	source := workflowsteps.DaemonBinarySource{BinPath: flagDaemonBin, Version: flagDaemonVersion}
	if source.BinPath != "" {
		return source, nil
	}

	// ensureBlockNodeDaemon only checks the service when it is up, so any
	// source resolved here would be discarded. Don't fail for the want of one.
	running, queryErr := isDaemonRunning(cmd.Context(), daemonServiceName)
	if queryErr == nil && running {
		return source, nil
	}

	if source.BinPath = localDaemonBinary(); source.BinPath != "" {
		return source, nil
	}

	// An empty BinPath selects the catalog download.
	if isDownloadableDaemonVersion(cmd, source.Version) {
		return source, nil
	}

	// With the daemon's state unknown, the check waits for ensureBlockNodeDaemon,
	// which asks again: if systemd still does not answer it warns and installs
	// nothing, and if the daemon is stopped it fails with this error.
	if queryErr != nil {
		return source, nil
	}
	return source, unresolvedDaemonBinaryError()
}

// localDaemonBinary returns the daemon binary from the environment, or else the
// one already installed in the weaver bin directory, or "" when there is neither.
func localDaemonBinary() string {
	if envPath := os.Getenv(envDaemonBin); envPath != "" {
		logx.As().Info().Str("path", envPath).Str("env", envDaemonBin).
			Msg("Using the daemon binary from the environment")
		return envPath
	}
	if installed := installedDaemonBinaryPath(); installed != "" {
		logx.As().Info().Str("path", installed).
			Msg("Using the daemon binary already present on this host")
		return installed
	}
	return ""
}

// unresolvedDaemonBinaryError reports that every source in resolveDaemonBinarySource's
// precedence list came up empty, and lists the ways an operator can supply one.
func unresolvedDaemonBinaryError() error {
	return errorx.IllegalArgument.New(
		"no solo-provisioner-daemon binary could be resolved: this build's version (%s) has no "+
			"downloadable release and no binary is installed at %s",
		flagDaemonVersion, models.Paths().BinDir).
		WithProperty(models.ErrPropertyResolution, []string{
			"Build the daemon locally: task build:daemon GOOS=linux GOARCH=<arch>",
			"Then either re-run the self-install so it is picked up automatically:",
			"  sudo bin/solo-provisioner-linux-<arch> install",
			"or pass the path explicitly: --daemon-bin=<path-to-binary>",
			"or set " + envDaemonBin + "=<path-to-binary>",
			"For a released build, pass a published version: --daemon-version=<x.y.z>",
		})
}

// installedDaemonBinaryPath returns the path of an executable daemon binary
// already installed at paths.BinDir, or "" if there is none. Only stat'ed: this
// path is the install destination, so InstallDaemonBinaryStep short-circuits
// ahead of both its platform probe and the copy.
//
// This deliberately does not go through software.Installer.IsInstalled(): that
// gates on a recorded install-manifest entry, which a binary placed by CLI
// self-install does not have.
func installedDaemonBinaryPath() string {
	p := filepath.Join(models.Paths().BinDir, software.DaemonBinaryName)
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return ""
	}
	return p
}

// isDownloadableDaemonVersion reports whether v can plausibly resolve to a
// published release, i.e. whether the catalog auto-download path is worth trying.
//
// An explicitly-supplied --daemon-version is always trusted: the operator named a
// version, so let the download attempt produce the error rather than second-guessing
// it here. Otherwise v is this build's own stamped version, and the placeholders
// that unstamped and locally-built binaries carry — "dev" from the version package's
// default and 0.0.0 from the Taskfile's VERSION default — have no release to fetch.
func isDownloadableDaemonVersion(cmd *cobra.Command, v string) bool {
	// cmd.Flag resolves through the persistent set too — SetVarP registers these on
	// PersistentFlags, which cmd.Flags() only reflects after cobra's pre-Execute merge.
	if f := cmd.Flag(common.FlagDaemonVersion().Name); f != nil && f.Changed {
		return true
	}
	if v == "" || v == devVersionPlaceholder {
		return false
	}
	parsed, err := semver.NewSemver(v)
	if err != nil {
		return false
	}
	return !parsed.EqualTo(zeroVersion)
}

// devVersionPlaceholder is what github.com/automa-saga/version reports for a build
// that was not stamped via -ldflags (`go run`, a plain `go build`).
const devVersionPlaceholder = "dev"

// zeroVersion is the Taskfile's default VERSION, carried by every local `task build`
// binary. No v0.0.0 release exists or ever will.
var zeroVersion = func() semver.Semver {
	v, _ := semver.NewSemver("0.0.0")
	return v
}()

// provisionBlockNodeDaemon runs the daemon install + provisioning workflow for
// the block-node component. daemon.yaml has already been written by the install
// workflow's Traffic-shaper Monitor phase, so it is loaded here as the source of
// truth; the block-node component's orbit is defaulted to this install's
// namespace if not already set (never re-prompted).
func provisionBlockNodeDaemon(cmd *cobra.Command, namespace string, source workflowsteps.DaemonBinarySource) error {
	paths := models.Paths()

	cfg, err := daemon.LoadDaemonConfig(paths.DaemonConfigPath)
	if err != nil {
		// A missing daemon.yaml is expected on some paths — fall back to a fresh
		// config and provision for this namespace. A malformed (or otherwise
		// unreadable) daemon.yaml is fatal: swallowing it would provision the
		// daemon while the operator's broken config silently goes unnoticed.
		if !daemon.IsConfigNotFound(err) {
			return err
		}
		cfg = daemon.DaemonConfig{}
	}
	// This path is an explicit request to install/provision the block-node
	// daemon, so force the block-node component and its traffic-shaper monitor
	// on regardless of any pre-existing disabled state — otherwise
	// NewDaemonServiceInstallWorkflow would skip BN RBAC/kubeconfig and the
	// monitor would never run.
	if cfg.Components.BlockNode == nil {
		cfg.Components.BlockNode = &daemon.BlockNodeComponentConfig{}
	}
	cfg.Components.BlockNode.Enabled = true
	cfg.Components.BlockNode.Monitors.TrafficShaper = true
	if cfg.Components.BlockNode.Kubeconfig == "" {
		cfg.Components.BlockNode.Kubeconfig = paths.DaemonBNKubeconfigPath
	}
	if cfg.Components.BlockNode.Orbit == "" {
		cfg.Components.BlockNode.Orbit = namespace
	}

	wf, err := workflows.NewDaemonServiceInstallWorkflow(cfg, source)
	if err != nil {
		return err
	}
	if err := runDaemonInstallWorkflow(cmd.Context(), wf); err != nil {
		return err
	}
	logx.As().Info().Msg("solo-provisioner-daemon service installed, enabled, and started")
	return nil
}
