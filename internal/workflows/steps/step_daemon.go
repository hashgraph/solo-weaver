// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/daemonkit"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/network/policy"
	"github.com/hashgraph/solo-weaver/internal/templates"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	pkgos "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
)

const (
	daemonServiceTemplatePath = "files/weaver/solo-provisioner-daemon.service"
	daemonServiceName         = "solo-provisioner-daemon"
)

// daemonVersionOutput is the JSON structure emitted by `solo-provisioner-daemon --version`.
type daemonVersionOutput struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// DaemonBinarySource describes where to obtain the daemon binary.
// When BinPath is empty the binary is auto-downloaded from the release URL
// embedded in the infrastructure catalog (pkg/software/catalog/host-tools.yaml)
// and checked against the digest of the co-released daemon, which is stamped into
// the CLI at link time; a version other than the CLI's own is checked against the
// release's published .sha256 asset instead.
// When BinPath is set, Checksum (sha256 hex) may be supplied to verify the
// binary before it is installed.
type DaemonBinarySource struct {
	// BinPath is the local path to the binary. Empty means auto-download.
	BinPath string
	// Checksum is an optional sha256 hex digest to verify BinPath.
	// Ignored when BinPath is empty (the auto-download path resolves its own
	// expected digest instead).
	Checksum string
	// Version selects which catalog version to auto-download. Ignored when
	// BinPath is set (no version resolution needed for a locally-supplied
	// binary). Empty means the catalog's own default version.
	Version string
}

// InstallDaemonBinaryStep obtains, verifies, and installs the solo-provisioner-daemon
// binary at paths.BinDir/solo-provisioner-daemon.
//
// Resolution order:
//  1. src.BinPath == "": auto-download via the infrastructure catalog, verifying
//     the artifact's sha256 against the digest stamped into this CLI at link time.
//  2. src.BinPath set + src.Checksum set: verify sha256 of BinPath before installing.
//  3. src.BinPath set (no checksum): copy as-is after confirming the file exists.
//
// Rollback removes the installed binary.
func InstallDaemonBinaryStep(src DaemonBinarySource, paths models.WeaverPaths) *automa.StepBuilder {
	dstPath := filepath.Join(paths.BinDir, software.DaemonBinaryName)

	return automa.NewStepBuilder().WithId("install-daemon-binary").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			// Refuse to replace a running daemon binary: the copy would succeed, but
			// the running daemon would keep the old binary until it restarts.
			// An unknown state is refused too: the daemon may be running.
			running, err := daemonServiceRunning(ctx, daemonServiceName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errx.Decorate(
						errorx.ExternalError.Wrap(err, "could not determine whether %s is running", daemonServiceName),
						reasons.ServiceOperationFailed,
						"Check the daemon: sudo systemctl is-active "+daemonServiceName,
						"Check for a job still queued: sudo systemctl list-jobs",
					)))
			}
			if running {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New(
						"daemon service '%s' is already running — stop it before installing", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Stop the service, re-run install, then verify:",
							"  sudo solo-provisioner daemon service stop",
							"  sudo solo-provisioner daemon service install [flags]",
							"  sudo solo-provisioner daemon service check",
						})))
			}

			if src.BinPath == "" {
				// ── Auto-download path: delegate entirely to daemonInstaller ────────
				var opts []software.InstallerOption
				if src.Version != "" {
					opts = append(opts, software.WithVersion(src.Version))
				}
				installer, err := software.NewDaemonInstaller(opts...)
				if err != nil {
					return automa.StepFailureReport(stp.Id(),
						automa.WithError(errorx.InternalError.Wrap(err, "failed to initialise daemon installer").
							WithProperty(models.ErrPropertyResolution, []string{
								"Retry, or build the daemon locally and install it with --daemon-bin:",
								"  task build:daemon GOOS=linux GOARCH=<arch>",
								"  sudo solo-provisioner daemon service install --daemon-bin=<path-to-binary>",
							})))
				}

				installed, err := installer.IsInstalled()
				if err == nil && installed {
					logx.As().Info().
						Str("version", installer.Version()).
						Msg("Daemon binary already installed, skipping download")
					return automa.StepSuccessReport(stp.Id())
				}

				if err := installer.Download(); err != nil {
					version := installer.Version()
					releasesURL := "https://github.com/hashgraph/solo-weaver/releases/tag/v" + version
					return automa.StepFailureReport(stp.Id(),
						automa.WithError(errorx.InternalError.Wrap(err, "failed to download daemon binary version %s", version).
							WithProperty(models.ErrPropertyResolution, []string{
								fmt.Sprintf("Verify the release exists: %s", releasesURL),
								"Check network connectivity: curl -I https://github.com",
								fmt.Sprintf("Download manually from: %s", releasesURL),
								fmt.Sprintf("Then install with: sudo solo-provisioner daemon service install --daemon-bin=<path-to-binary>"),
							})))
				}

				if err := installer.Install(); err != nil {
					return automa.StepFailureReport(stp.Id(),
						automa.WithError(errorx.InternalError.Wrap(err, "failed to install daemon binary").
							WithProperty(models.ErrPropertyResolution, []string{
								"Check available disk space: df -h " + paths.BinDir,
								"Ensure the target directory is writable: ls -la " + paths.BinDir,
							})))
				}

				_ = installer.Cleanup()

				logx.As().Info().
					Str("dst", dstPath).
					Str("version", installer.Version()).
					Msg("Daemon binary installed")
				return automa.StepSuccessReport(stp.Id())
			}

			// ── Manual binary path ──────────────────────────────────────────────
			if _, err := os.Stat(src.BinPath); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalArgument.Wrap(err, "daemon binary not found at %s", src.BinPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Verify the path: ls -la " + src.BinPath,
							"Omit --daemon-bin to auto-download the official binary",
						})))
			}

			if src.Checksum != "" {
				if err := software.VerifyChecksum(src.BinPath, src.Checksum, "sha256"); err != nil {
					return automa.StepFailureReport(stp.Id(),
						automa.WithError(errorx.InternalError.Wrap(err,
							"daemon binary at %s failed sha256 verification", src.BinPath).
							WithProperty(models.ErrPropertyResolution, []string{
								"Ensure you supplied the correct binary and checksum",
								"Re-download the binary from the official releases page",
							})))
				}
				logx.As().Info().Str("path", src.BinPath).Msg("Daemon binary sha256 verified")
			}

			if err := os.MkdirAll(paths.BinDir, 0o755); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to create bin directory %s", paths.BinDir).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check available disk space: df -h " + paths.BinDir,
							"Ensure the parent directory is writable: ls -la " + filepath.Dir(paths.BinDir),
						})))
			}
			// Reassert root:root 0755 on BinDir. The sudoers policy grants weaver
			// passwordless root to exec the solo-provisioner CLI living here; if the
			// directory is group-writable by weaver (older installs provisioned it
			// root:weaver 2775), any weaver-group member could replace the binary and
			// escalate to root. MkdirAll is a no-op on an existing dir and does not
			// fix its mode/owner, so enforce it explicitly here — daemon install runs
			// as root, so only root can ever write this dir afterwards. Must stay ahead
			// of the short-circuit below: the hosts that already have the binary are
			// exactly the older installs carrying the 2775 mode.
			if err := os.Chmod(paths.BinDir, 0o755); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to set bin directory permissions on %s", paths.BinDir)))
			}
			if err := os.Chown(paths.BinDir, 0, 0); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to set root:root ownership on bin directory %s", paths.BinDir)))
			}

			// The resolved source can already BE the installed binary, so there is
			// nothing to install. This precedes the --version probe below: the probe
			// guards a binary that is about to replace a working one, and this binary
			// already cleared it when it was installed.
			if sameFile(src.BinPath, dstPath) {
				logx.As().Info().
					Str("path", dstPath).
					Msg("Daemon binary is already installed at the destination, skipping copy")
				return automa.StepSuccessReport(stp.Id())
			}

			// TOCTOU note: the checksum above (when supplied) verifies src.BinPath,
			// then this exec and the installBinary below independently re-open the
			// same path — a swap between verify and use is theoretically possible.
			// Accepted: the path is an operator-supplied local file on a root-gated
			// install command (see DaemonBinarySource doc), so an attacker able to
			// swap it could equally replace the installed binary directly.
			//
			// Run --version to confirm the binary executes on this host's platform.
			// A wrong-arch binary (e.g. amd64 binary on arm64 host) will fail here
			// with a clear error rather than silently installing an unusable binary.
			out, err := exec.CommandContext(ctx, src.BinPath, "--version").Output() //nolint:gosec
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err,
						"daemon binary at %s cannot execute on this host — wrong platform?", src.BinPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Ensure the binary targets this host's OS/arch (linux/amd64 or linux/arm64)",
							"Verify: file " + src.BinPath,
							"If built locally, rebuild with: task build:daemon GOOS=linux GOARCH=<arch>",
						})))
			}
			var vout daemonVersionOutput
			if err := json.Unmarshal(out, &vout); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err,
						"failed to parse --version output from %s: %s", src.BinPath, string(out)).
						WithProperty(models.ErrPropertyResolution, []string{
							"Ensure the binary is a valid solo-provisioner-daemon build",
							"Test manually: " + src.BinPath + " --version",
						})))
			}
			logx.As().Info().
				Str("path", src.BinPath).
				Str("version", vout.Version).
				Str("commit", vout.Commit).
				Msg("Daemon binary platform verified")

			var warnings []string
			if err := installBinary(src.BinPath, dstPath); err != nil {
				if !errorx.IsOfType(err, fsx.FileSyncError) {
					return automa.StepFailureReport(stp.Id(),
						automa.WithError(errorx.InternalError.Wrap(err, "failed to install daemon binary to %s", dstPath).
							WithProperty(models.ErrPropertyResolution, []string{
								"Check available disk space: df -h " + paths.BinDir,
								"Ensure the target directory is writable: ls -la " + paths.BinDir,
							})))
				}
				logx.As().Warn().Err(err).Str("dst", dstPath).
					Msg("Installed the solo-provisioner-daemon binary, but could not sync it to disk")
				warnings = append(warnings, notSyncedWarning(software.DaemonBinaryName, paths.BinDir))
			}

			logx.As().Info().
				Str("src", src.BinPath).
				Str("dst", dstPath).
				Msg("Daemon binary installed")
			return automa.StepSuccessReport(stp.Id(), warningMetadata(warnings))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			if src.BinPath == "" {
				notify.As().StepStart(ctx, stp, "Downloading and installing solo-provisioner-daemon binary")
			} else {
				notify.As().StepStart(ctx, stp, "Installing solo-provisioner-daemon binary")
			}
			return ctx, nil
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			_ = os.Remove(dstPath)
			return automa.StepSuccessReport(stp.Id())
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to install daemon binary")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Daemon binary installed")
		})
}

// sameFile reports whether src and dst name the same file on disk, resolving
// symlinks and hard links.
func sameFile(src, dst string) bool {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		return false
	}
	return os.SameFile(srcInfo, dstInfo)
}

// installBinary installs src at dst as an executable, creating dst's directory.
// The copy is renamed into place, so dst is either the old binary or the whole
// new one, and a running dst does not block it. A FileSyncError means dst is in
// place but its directory may not survive a power cut; any other error leaves
// dst unchanged.
func installBinary(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), models.DefaultDirOrExecPerm); err != nil {
		return err
	}
	return atomicCopyFile(src, dst, models.DefaultDirOrExecPerm)
}

// daemonServiceTemplateData is the rendering context for the daemon service unit template.
type daemonServiceTemplateData struct {
	// ExtraReadWritePaths lists additional paths to include in ReadWritePaths beyond
	// /opt/solo. Only paths that exist on the host (created by the caller before
	// rendering) should be listed; the systemd mount namespace setup fails with
	// status=226/NAMESPACE for any listed path that is absent.
	ExtraReadWritePaths []string
}

// installDaemonServiceFiles renders the unit template and writes it to the sandbox
// path, then creates the /usr/lib/systemd/system symlink that points to it.
// sandboxPath — $home/sandbox/usr/lib/systemd/system/solo-provisioner-daemon.service
// symlinkPath — /usr/lib/systemd/system/solo-provisioner-daemon.service
func installDaemonServiceFiles(sandboxPath, symlinkPath string, extraPaths []string) error {
	rendered, err := templates.Render(daemonServiceTemplatePath, daemonServiceTemplateData{
		ExtraReadWritePaths: extraPaths,
	})
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to render daemon service template")
	}

	if err := os.MkdirAll(filepath.Dir(sandboxPath), 0o755); err != nil {
		return errorx.InternalError.Wrap(err, "failed to create sandbox systemd directory %s", filepath.Dir(sandboxPath))
	}

	// A granted path that does not exist fails namespace setup with
	// status=226/NAMESPACE, so honour the ExtraReadWritePaths contract for the
	// one path this package owns: the network config dir is created lazily by
	// the first artifact write, which on a fresh host has not happened yet when
	// the daemon is installed. The other granted paths (e.g. /opt/hgcapp) carry
	// their own ownership requirements and are created by their own provisioning
	// steps, so they are deliberately not created here.
	netConfigDir := filepath.Dir(policy.WeaverNftPath)
	if slices.Contains(extraPaths, netConfigDir) {
		if err := os.MkdirAll(netConfigDir, 0o755); err != nil {
			return errorx.InternalError.Wrap(err, "failed to create network config directory %s", netConfigDir)
		}
	}

	if err := os.WriteFile(sandboxPath, []byte(rendered), 0o644); err != nil {
		return errorx.InternalError.Wrap(err, "failed to write daemon service file to %s", sandboxPath)
	}

	// Remove any stale symlink before creating the new one.
	_ = os.Remove(symlinkPath)
	if err := os.Symlink(sandboxPath, symlinkPath); err != nil {
		// Clean up the sandbox file so a failed install doesn't leave a half-installed state.
		_ = os.Remove(sandboxPath)
		return errorx.InternalError.Wrap(err, "failed to create systemd symlink %s -> %s", symlinkPath, sandboxPath)
	}

	return nil
}

// The links systemctl enable creates for the daemon unit. Its file lives outside
// the unit search path, so both point at the sandbox unit file (by its resolved
// path on newer systemd).
var (
	daemonUnitLink  = "/etc/systemd/system/solo-provisioner-daemon.service"
	daemonWantsLink = "/etc/systemd/system/multi-user.target.wants/solo-provisioner-daemon.service"
)

// removeDaemonServiceFiles removes the /usr/lib/systemd/system symlink, each of
// unitLinks that points at the sandbox unit file, and the sandbox unit file.
// Errors for non-existent paths are ignored. It returns a warning for each unit
// link it left in place.
func removeDaemonServiceFiles(sandboxPath, symlinkPath string, unitLinks ...string) []string {
	_ = os.Remove(symlinkPath)
	var warnings []string
	for _, link := range unitLinks {
		if w := removeUnitLink(link, sandboxPath); w != "" {
			warnings = append(warnings, w)
		}
	}
	_ = os.Remove(sandboxPath)
	return warnings
}

// removeUnitLink removes link if it is a symlink to target, even a dangling one.
// systemctl disable normally removes it first; this covers a disable that failed.
// It returns a warning when link is still there afterwards, and "" otherwise.
func removeUnitLink(link, target string) string {
	info, err := os.Lstat(link)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		logx.As().Warn().Err(err).Str("path", link).Msg("Could not check solo-provisioner-daemon unit link")
		return warningLine("Could not check "+link, pathCause(err), "Check: ls -l "+link)
	}
	dest, _ := os.Readlink(link)
	if dest != "" && !filepath.IsAbs(dest) {
		dest = filepath.Join(resolvePath(filepath.Dir(link)), dest)
	}
	ours := filepath.Clean(dest) == filepath.Clean(target) || resolvePath(dest) == resolvePath(target)
	if info.Mode()&os.ModeSymlink == 0 || !ours {
		logx.As().Warn().Str("path", link).Str("target", dest).Str("expected_target", target).
			Msg("Left in place: not a link to the solo-provisioner-daemon unit file")
		if info.Mode()&os.ModeSymlink == 0 {
			return "Left " + link + " in place: it is not a symlink to " + target + ". Check: ls -l " + link
		}
		return "Left " + link + " in place: it points at " + dest + ", not " + target +
			". If it is a leftover solo-provisioner-daemon link, remove it: sudo rm " + link
	}
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		logx.As().Warn().Err(err).Str("path", link).Msg("Could not remove solo-provisioner-daemon unit link")
		dir := filepath.Dir(link)
		return warningLine("Could not remove "+link, pathCause(err), "Check: lsattr -d "+dir+"; findmnt -T "+dir)
	}
	logx.As().Info().Str("path", link).Msg("Removed a solo-provisioner-daemon unit link that systemctl disable left behind")
	return ""
}

// pathCause drops the operation and path an *os.PathError repeats.
func pathCause(err error) error {
	if inner := errors.Unwrap(err); inner != nil {
		return inner
	}
	return err
}

// resolvePath resolves the symlinks in p's deepest existing directory, so a path
// whose file or directories are gone still compares equal to its resolved form.
func resolvePath(p string) string {
	dir, rest := filepath.Clean(p), ""
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return filepath.Clean(p)
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// InstallDaemonServiceStep installs the solo-provisioner-daemon systemd service
// unit file into the weaver sandbox, creates a symlink at
// /usr/lib/systemd/system/solo-provisioner-daemon.service, runs daemon-reload,
// enables, and starts the service. extraReadWritePaths lists any additional paths
// beyond /opt/solo that the service unit must be allowed to write; each path is
// created with MkdirAll before the unit is rendered so the mount namespace setup
// does not fail with status=226/NAMESPACE for an absent directory.
func InstallDaemonServiceStep(paths models.WeaverPaths, extraReadWritePaths []string) *automa.StepBuilder {
	sandboxPath := paths.DaemonServiceSandboxPath
	symlinkPath := paths.DaemonServiceSymlinkPath

	return automa.NewStepBuilder().WithId("install-daemon-service").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			for _, p := range extraReadWritePaths {
				if err := os.MkdirAll(p, 0o755); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(
						errorx.InternalError.Wrap(err, "failed to create ReadWritePaths directory %s", p)))
				}
			}
			if err := installDaemonServiceFiles(sandboxPath, symlinkPath, extraReadWritePaths); err != nil {
				// installDaemonServiceFiles already returns an *errorx.Error; cast so we
				// can attach resolution hints without importing a second error package.
				var errWithHints error = err
				if ex := errorx.Cast(err); ex != nil {
					errWithHints = ex.WithProperty(models.ErrPropertyResolution, []string{
						fmt.Sprintf("Ensure directory is writable: ls -la %s", filepath.Dir(sandboxPath)),
						fmt.Sprintf("Check available disk space: df -h %s", filepath.Dir(sandboxPath)),
						"Re-run: sudo solo-provisioner daemon service install",
					})
				}
				return automa.StepFailureReport(stp.Id(), automa.WithError(errWithHints))
			}

			if err := pkgos.DaemonReload(ctx); err != nil {
				removeDaemonServiceFiles(sandboxPath, symlinkPath)
				errWithHints := errorx.InternalError.Wrap(err, "daemon-reload failed after writing daemon service file").
					WithProperty(models.ErrPropertyResolution, []string{
						"Run manually: sudo systemctl daemon-reload",
						"Check systemd status: sudo systemctl status",
						"Review journalctl: sudo journalctl -xe --no-pager | tail -30",
					})
				return automa.StepFailureReport(stp.Id(), automa.WithError(errWithHints))
			}

			if err := pkgos.EnableService(ctx, daemonServiceName); err != nil {
				removeDaemonServiceFiles(sandboxPath, symlinkPath)
				_ = pkgos.DaemonReload(ctx)
				errWithHints := errorx.InternalError.Wrap(err, "failed to enable service %s", daemonServiceName).
					WithProperty(models.ErrPropertyResolution, []string{
						fmt.Sprintf("Run manually: sudo systemctl enable %s", daemonServiceName),
						fmt.Sprintf("Check unit file: ls -la %s", symlinkPath),
						"Review journalctl: sudo journalctl -xe --no-pager | tail -30",
					})
				return automa.StepFailureReport(stp.Id(), automa.WithError(errWithHints))
			}

			if err := pkgos.RestartService(ctx, daemonServiceName); err != nil {
				errWithHints := errorx.InternalError.Wrap(err, "failed to start service %s", daemonServiceName).
					WithProperty(models.ErrPropertyResolution, []string{
						fmt.Sprintf("Check daemon logs: sudo journalctl -u %s -n 50 --no-pager", daemonServiceName),
						fmt.Sprintf("Check service status: sudo systemctl status %s", daemonServiceName),
						"Verify daemon binary exists: ls -la /opt/solo/weaver/bin/solo-provisioner-daemon",
						"Verify daemon config: cat /opt/solo/weaver/config/daemon.yaml",
						"Verify daemon kubeconfig: ls -la /opt/solo/weaver/config/daemon.kubeconfig",
						"Fix config issues then retry: sudo solo-provisioner daemon service start",
					})
				return automa.StepFailureReport(stp.Id(), automa.WithError(errWithHints))
			}

			logx.As().Info().
				Str("sandbox_path", sandboxPath).
				Str("symlink_path", symlinkPath).
				Msg("Solo Provisioner Daemon service installed, enabled, and started")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Installing solo-provisioner-daemon systemd service")
			return ctx, nil
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			_ = pkgos.DisableService(ctx, daemonServiceName)
			removeDaemonServiceFiles(sandboxPath, symlinkPath)
			_ = pkgos.DaemonReload(ctx)
			return automa.StepSuccessReport(stp.Id())
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to install solo-provisioner-daemon service")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service installed and enabled")
		})
}

// RemoveDaemonServiceStep stops, disables, and removes the
// solo-provisioner-daemon systemd service — both the system symlink and the
// sandbox unit file.
func RemoveDaemonServiceStep(paths models.WeaverPaths) *automa.StepBuilder {
	sandboxPath := paths.DaemonServiceSandboxPath
	symlinkPath := paths.DaemonServiceSymlinkPath

	return automa.NewStepBuilder().WithId("remove-daemon-service").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			// Stop before disable — disabling a running unit does not stop it.
			stopErr := pkgos.StopService(ctx, daemonServiceName)
			logStopFailure(daemonServiceName, stopErr)
			// Not a summary warning: the unit files are removed next, so the
			// daemon cannot start at boot even while it is still enabled.
			if err := pkgos.DisableService(ctx, daemonServiceName); err != nil {
				logx.As().Warn().Err(err).Msgf("Failed to disable %s, continuing with teardown", daemonServiceName)
			}

			warnings := removeDaemonServiceFiles(sandboxPath, symlinkPath, daemonUnitLink, daemonWantsLink)

			if err := pkgos.DaemonReload(ctx); err != nil {
				logx.As().Warn().Err(err).Msg("daemon-reload failed after removing daemon service file")
			}

			logx.As().Info().
				Str("sandbox_path", sandboxPath).
				Str("symlink_path", symlinkPath).
				Msg("Solo Provisioner Daemon service removed")
			meta := map[string]string{}
			if warning := stopWarning(ctx, daemonServiceName, stopErr); warning != "" {
				meta[models.ReportMetaWarning] = warning
			}
			report := automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
			AddReportWarnings(report, warnings)
			return report
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Removing solo-provisioner-daemon systemd service")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to remove solo-provisioner-daemon service")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service removed")
		})
}

// RemoveDaemonBinaryStep removes the solo-provisioner-daemon binary from
// paths.BinDir. This is a best-effort step — a missing binary is not an error.
func RemoveDaemonBinaryStep(paths models.WeaverPaths) *automa.StepBuilder {
	binPath := filepath.Join(paths.BinDir, software.DaemonBinaryName)

	return automa.NewStepBuilder().WithId("remove-daemon-binary").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if err := os.Remove(binPath); err != nil && !os.IsNotExist(err) {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to remove daemon binary at %s", binPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Remove manually: sudo rm " + binPath,
						})))
			}
			logx.As().Info().Str("path", binPath).Msg("Daemon binary removed")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Removing solo-provisioner-daemon binary")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to remove solo-provisioner-daemon binary")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon binary removed")
		})
}

// RemoveDaemonConfigStep removes daemon.yaml from the config directory.
// Deleted on uninstall so a subsequent install with different --components
// starts from a clean slate rather than inheriting stale component entries.
func RemoveDaemonConfigStep(paths models.WeaverPaths) *automa.StepBuilder {
	cfgPath := paths.DaemonConfigPath

	return automa.NewStepBuilder().WithId("remove-daemon-config").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if err := os.Remove(cfgPath); err != nil && !os.IsNotExist(err) {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to remove daemon config at %s", cfgPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Remove manually: sudo rm " + cfgPath,
						})))
			}
			logx.As().Info().Str("path", cfgPath).Msg("Daemon config removed")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Removing daemon config")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to remove daemon config")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Daemon config removed")
		})
}

// StartDaemonServiceStep starts the solo-provisioner-daemon systemd service.
func StartDaemonServiceStep() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId("start-daemon-service").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if err := pkgos.StartService(ctx, daemonServiceName); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to start service %s", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check for a job still queued: sudo systemctl list-jobs",
							fmt.Sprintf("Run it directly: sudo systemctl start %s", daemonServiceName),
							fmt.Sprintf("Check daemon logs: sudo journalctl -u %s -n 50 --no-pager", daemonServiceName),
							fmt.Sprintf("Check service status: sudo systemctl status %s", daemonServiceName),
							"Verify daemon binary: ls -la /opt/solo/weaver/bin/solo-provisioner-daemon",
							"Verify daemon config: cat /opt/solo/weaver/config/daemon.yaml",
							"If not yet installed: sudo solo-provisioner daemon service install",
						})))
			}
			logx.As().Info().Msgf("Service %s started", daemonServiceName)
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Starting solo-provisioner-daemon systemd service")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to start solo-provisioner-daemon service")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service started")
		})
}

// StopDaemonServiceStep stops the solo-provisioner-daemon systemd service and
// verifies the service is no longer running.
func StopDaemonServiceStep() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId("stop-daemon-service").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if err := pkgos.StopService(ctx, daemonServiceName); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to stop service %s", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check for a job still queued: sudo systemctl list-jobs",
							fmt.Sprintf("Stop manually: sudo systemctl stop %s", daemonServiceName),
							fmt.Sprintf("Check service status: sudo systemctl status %s", daemonServiceName),
							fmt.Sprintf("Check daemon logs: sudo journalctl -u %s -n 50 --no-pager", daemonServiceName),
							fmt.Sprintf("Force-kill if stuck: sudo systemctl kill %s", daemonServiceName),
						})))
			}

			var meta map[string]string
			running, err := pkgos.IsServiceRunning(ctx, daemonServiceName)
			if err != nil {
				logx.As().Warn().Err(err).Msgf(
					"could not confirm %s stopped; the stop returned no error", daemonServiceName)
				meta = map[string]string{
					models.ReportMetaWarning: warningLine("could not confirm "+daemonServiceName+" stopped", err,
						"Check: sudo systemctl status "+daemonServiceName),
				}
			}
			if running {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("service %s is still running after stop", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							fmt.Sprintf("Force-kill: sudo systemctl kill %s", daemonServiceName),
							fmt.Sprintf("Check status: sudo systemctl status %s", daemonServiceName),
						})))
			}

			logx.As().Info().Msgf("Service %s stopped", daemonServiceName)
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Stopping solo-provisioner-daemon systemd service")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to stop solo-provisioner-daemon service")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service stopped")
		})
}

// RestartDaemonServiceStepId is the step ID for RestartDaemonServiceStep.
const RestartDaemonServiceStepId = "restart-daemon-service"

// RestartDaemonServiceStep restarts the solo-provisioner-daemon systemd service
// so it re-reads daemon.yaml. The daemon loads its component config (including
// whether the block-node traffic-shaper monitor runs) only at startup — there is
// no hot-reload — so a config change such as disabling the traffic-shaper monitor
// only takes effect after a restart. Restart (not stop) is used deliberately: the
// daemon is shared, so co-located components must keep running; the now-disabled
// block-node monitor simply is not rebuilt.
//
// It is best-effort with respect to installation state: when the service is not
// running (e.g. the daemon was never installed) there is nothing to reload, so the
// step is skipped rather than failing.
func RestartDaemonServiceStep() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId(RestartDaemonServiceStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			running, err := pkgos.IsServiceRunning(ctx, daemonServiceName)
			if err != nil {
				logx.As().Warn().Err(err).Msgf(
					"could not determine %s service state; skipping the restart", daemonServiceName)
				return automa.SkippedReport(stp,
					automa.WithDetail("could not determine daemon state; restart skipped"),
					automa.WithMetadata(map[string]string{
						models.ReportMetaWarning: warningLine(daemonServiceName+" was not restarted to apply the config", err,
							"Run: sudo systemctl restart "+daemonServiceName),
					}))
			}
			if !running {
				logx.As().Info().Msgf("Service %s is not running; skipping restart", daemonServiceName)
				return automa.SkippedReport(stp,
					automa.WithDetail("daemon service not running; nothing to reload"))
			}
			if err := pkgos.RestartService(ctx, daemonServiceName); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to restart service %s", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check for a job still queued: sudo systemctl list-jobs",
							fmt.Sprintf("Check daemon logs: sudo journalctl -u %s -n 50 --no-pager", daemonServiceName),
							fmt.Sprintf("Check service status: sudo systemctl status %s", daemonServiceName),
							"Verify daemon config: cat /opt/solo/weaver/config/daemon.yaml",
							fmt.Sprintf("Restart manually: sudo systemctl restart %s", daemonServiceName),
						})))
			}
			logx.As().Info().Msgf("Service %s restarted", daemonServiceName)
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Restarting solo-provisioner-daemon to apply config")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to restart solo-provisioner-daemon service")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service restarted")
		})
}

// CheckDaemonServiceStep verifies the daemon installation and runtime health:
//  1. Sandbox unit file exists at $home/sandbox/usr/lib/systemd/system/solo-provisioner-daemon.service
//  2. System symlink exists at /usr/lib/systemd/system/solo-provisioner-daemon.service → sandbox file
//  3. Service is enabled (systemctl is-enabled)
//  4. Service is active/running (systemctl is-active)
//  5. Daemon binary exists at /opt/solo/weaver/bin/solo-provisioner-daemon
//  6. Sudoers entry exists at /etc/sudoers.d/solo-provisioner
//  7. Unix socket responds to GET /health → HTTP 200
func CheckDaemonServiceStep(paths models.WeaverPaths, sockPath string) *automa.StepBuilder {
	sandboxPath := paths.DaemonServiceSandboxPath
	symlinkPath := paths.DaemonServiceSymlinkPath

	return automa.NewStepBuilder().WithId("check-daemon-service").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			meta := map[string]string{}

			// 1. Sandbox unit file
			if _, err := os.Stat(sandboxPath); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon service unit file not found at %s", sandboxPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Run: sudo solo-provisioner daemon service install",
						})))
			}
			meta["unit_file"] = sandboxPath

			// 2. System symlink — must exist and point to the sandbox file
			linkTarget, err := os.Readlink(symlinkPath)
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon service symlink not found at %s", symlinkPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Run: sudo solo-provisioner daemon service install",
						})))
			}
			if filepath.Clean(linkTarget) != filepath.Clean(sandboxPath) {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon service symlink %s points to %s, expected %s", symlinkPath, linkTarget, sandboxPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Remove the stale symlink and reinstall: sudo rm " + symlinkPath,
							"Then run: sudo solo-provisioner daemon service install",
						})))
			}
			meta["symlink"] = symlinkPath

			// 3. Service enabled
			enabled, err := pkgos.IsServiceEnabled(ctx, daemonServiceName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to check if %s is enabled", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check systemd status: sudo systemctl status " + daemonServiceName,
							"Review journalctl: sudo journalctl -xe --no-pager | tail -30",
						})))
			}
			meta["enabled"] = fmt.Sprintf("%v", enabled)
			if !enabled {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon service %s is not enabled", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Enable and start the service: sudo solo-provisioner daemon service install",
							"Or manually: sudo systemctl enable --now " + daemonServiceName,
						})))
			}

			// 4. Service active
			running, err := pkgos.IsServiceRunning(ctx, daemonServiceName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.InternalError.Wrap(err, "failed to check if %s is running", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check service status: sudo systemctl status " + daemonServiceName,
							"Check daemon logs: sudo journalctl -u " + daemonServiceName + " -n 50 --no-pager",
						})))
			}
			meta["running"] = fmt.Sprintf("%v", running)
			if !running {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon service %s is not running", daemonServiceName).
						WithProperty(models.ErrPropertyResolution, []string{
							"Start the service: sudo solo-provisioner daemon service start",
							"Check daemon logs: sudo journalctl -u " + daemonServiceName + " -n 50 --no-pager",
						})))
			}

			// 5. Daemon binary — path derived from WeaverPaths so tests and
			// future path changes don't require touching this step.
			daemonBinPath := filepath.Join(paths.BinDir, "solo-provisioner-daemon")
			if _, err := os.Stat(daemonBinPath); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon binary not found at %s", daemonBinPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Reinstall the daemon: sudo solo-provisioner daemon service install --daemon-bin <path>",
						})))
			}
			meta["binary"] = daemonBinPath

			// 6. Sudoers entry
			if _, err := os.Stat(sudoersDstPath); err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("sudoers entry not found at %s", sudoersDstPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Run: sudo solo-provisioner install",
						})))
			}
			meta["sudoers"] = sudoersDstPath

			// 7. Unix socket health — proxy is explicitly disabled so that
			// HTTP(S)_PROXY env vars don't redirect the request away from the
			// local Unix socket.
			client := &http.Client{
				Timeout: 5 * time.Second,
				Transport: &http.Transport{
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
					},
					Proxy: nil, // disable proxy for local Unix socket requests
				},
			}
			resp, err := client.Get("http://local/health")
			if err != nil {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.Wrap(err, "daemon socket not reachable at %s", sockPath).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check the daemon is running: sudo systemctl status " + daemonServiceName,
							"Start if stopped: sudo solo-provisioner daemon service start",
							"Check daemon logs: sudo journalctl -u " + daemonServiceName + " -n 50 --no-pager",
						})))
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errorx.IllegalState.New("daemon health check returned HTTP %d", resp.StatusCode).
						WithProperty(models.ErrPropertyResolution, []string{
							"Check daemon logs: sudo journalctl -u " + daemonServiceName + " -n 50 --no-pager",
							"Restart the daemon: sudo solo-provisioner daemon service stop && sudo solo-provisioner daemon service start",
						})))
			}
			meta["socket"] = sockPath
			meta["health"] = "ok"

			logx.As().Info().Fields(meta).Msg("Solo Provisioner Daemon service is healthy")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking solo-provisioner-daemon service health")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Solo Provisioner Daemon service check failed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Solo Provisioner Daemon service is healthy")
		})
}

// socketClient returns an HTTP client that connects to the daemon Unix socket.
func socketClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
			Proxy: nil,
		},
	}
}

// FetchDaemonStatus fetches GET /status from the daemon socket and returns the
// decoded response. Returns nil if the endpoint is unreachable or returns a
// non-200 status — callers treat nil as "status unavailable, skip".
func FetchDaemonStatus(sockPath string) *daemon.StatusResponse {
	resp, err := socketClient(sockPath).Get("http://local/status")
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	defer resp.Body.Close()

	var status daemon.StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil
	}
	return &status
}

// CheckDaemonComponentPrerequisitesStepId is the step ID for
// RequireDaemonComponentsStep.
const CheckDaemonComponentPrerequisitesStepId = "check-daemon-component-prerequisites"

// RequireDaemonComponentsStep checks a daemon that has just answered /health,
// so probe failures surface in the TUI. It fails when /status cannot be read,
// since what the daemon runs cannot be confirmed, and when any component
// reports a probe error or a degraded monitor.
//
// expectComponents names components that must appear in /status. The daemon
// silently drops any component it cannot build at startup (e.g. a missing
// kubeconfig file), which neither the probe-error nor degraded-monitor checks
// would notice — naming the component here turns that into a visible failure.
func RequireDaemonComponentsStep(sockPath string, expectComponents ...string) *automa.StepBuilder {
	return automa.NewStepBuilder().WithId(CheckDaemonComponentPrerequisitesStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			status, queryErr := FetchDaemonStatusAfterRestart(ctx, sockPath, true)
			if status == nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(DaemonStatusUnreadableError(queryErr)))
			}
			problems := componentProblemHints(status)
			// A logged warning does not outlive a failed step in the TUI, so the
			// other components' problems go in as hints.
			if err := MissingDaemonComponentsError(status, expectComponents, problems); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if len(problems) > 0 {
				return automa.StepFailureReport(stp.Id(),
					automa.WithError(errx.Decorate(errorx.IllegalState.New(
						"daemon installed but component prerequisites are not satisfied — "+
							"fix the issues listed below and re-run: sudo solo-provisioner daemon service check"),
						reasons.PreconditionNotMet, problems...)))
			}
			return automa.SuccessReport(stp, automa.WithMetadata(map[string]string{"status": "all prerequisites satisfied"}))
		})
}

// MissingDaemonComponentsError returns an error naming every component in
// expect that status does not list, with hints on how to find and fix why the
// daemon skipped it, or nil when none is missing. otherProblems, one line each
// for the other components (see componentProblemHints), go in ahead of the
// re-provision hint: re-provisioning first would fail on them.
func MissingDaemonComponentsError(status *daemon.StatusResponse, expect, otherProblems []string) error {
	var missing []string
	for _, name := range expect {
		if _, ok := status.Components[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return errx.Decorate(
		errorx.IllegalState.New("daemon is running without expected component(s): %s", strings.Join(missing, ", ")),
		reasons.PreconditionNotMet,
		missingComponentHints(models.Paths(), missing, otherProblems)...)
}

// missingComponentHints tells the operator how to find and fix why the daemon
// skipped the named components. The daemon skips a component only when it
// cannot load its kubeconfig file; it does not contact the cluster to build it.
// otherProblems go in just before the re-provision hint.
func missingComponentHints(paths models.WeaverPaths, missing, otherProblems []string) []string {
	var keys, files []string
	for _, name := range missing {
		// A consensus-node kubeconfig that does not load at all stops the daemon
		// from starting (Daemon.Run's preflight), but one whose client cannot be
		// built, such as certificate data that does not decode, is skipped.
		switch name {
		case daemon.ComponentNameConsensusNode:
			keys, files = append(keys, "consensus_node"), append(files, paths.DaemonCNKubeconfigPath)
		case daemon.ComponentNameBlockNode:
			keys, files = append(keys, "block_node"), append(files, paths.DaemonBNKubeconfigPath)
		}
	}
	writes := "install writes that file to "
	if len(files) > 1 {
		writes = "install writes those files to "
	}
	them := "it"
	if len(missing) > 1 {
		them = "them"
	}
	hints := []string{
		fmt.Sprintf("See why the daemon skipped %s in its current run: sudo journalctl _SYSTEMD_INVOCATION_ID=$(systemctl "+
			"show -p InvocationID --value %s) --no-pager | grep 'skipping daemon component'", them, daemonServiceName),
	}
	if len(files) > 0 {
		fileList := strings.Join(files, " ")
		hints = append(hints,
			"The daemon skips a component whose kubeconfig file is missing, unreadable by the weaver user, or malformed. "+
				"Check kubeconfig: under "+joinAnd(keys)+" in "+paths.DaemonConfigPath+" (and in the file you passed to "+
				"--from-config, if any); "+writes+joinAnd(files)+", so point kubeconfig: there if it names another path",
			"sudo ls -l "+fileList+" must show root:weaver and -rw-r-----; fix it with sudo chown root:weaver "+fileList+
				" && sudo chmod 0640 "+fileList)
	}
	hints = append(hints,
		"If the journal has no such line, the daemon did not try to build "+them+": it is older than this CLI or still "+
			"runs an older daemon.yaml. Compare "+filepath.Join(paths.BinDir, "solo-provisioner-daemon")+
			" --version with solo-provisioner version")
	for _, p := range otherProblems {
		hints = append(hints, "Before re-provisioning, fix: "+p)
	}
	return append(hints,
		"Then re-provision "+them+": sudo solo-provisioner daemon service stop && sudo solo-provisioner daemon service install",
		"Then confirm: sudo solo-provisioner daemon service check",
	)
}

// joinAnd joins items as "a", "a and b" or "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// ErrDaemonStatusUnreadable is the type of DaemonStatusUnreadableError.
var ErrDaemonStatusUnreadable = errorx.IllegalState.NewSubtype("daemon_status_unreadable")

// IsDaemonStatusUnreadable reports whether err's cause chain holds a
// DaemonStatusUnreadableError.
func IsDaemonStatusUnreadable(err error) bool {
	for err != nil {
		if errorx.IsOfType(err, ErrDaemonStatusUnreadable) {
			return true
		}
		if ex := errorx.Cast(err); ex != nil {
			err = ex.Cause()
			continue
		}
		err = errors.Unwrap(err)
	}
	return false
}

// DaemonStatusUnreadableError reports a daemon whose /status could not be read,
// so which components it runs cannot be confirmed. queryErr, when not nil, is
// the systemd query that failed, so whether the daemon runs at all is unknown.
func DaemonStatusUnreadableError(queryErr error) error {
	var hints []string
	if queryErr != nil {
		hints = append(hints,
			"systemd did not say whether it is running: "+strings.TrimRight(doctor.OperatorMessage(queryErr), "."),
			"Check: sudo systemctl is-active "+daemonServiceName)
	}
	hints = append(hints,
		"See its recent log: sudo journalctl -u "+daemonServiceName+" -n 50 --no-pager",
		"Restart it: sudo systemctl restart "+daemonServiceName+", then re-run: sudo solo-provisioner daemon service check")
	return errx.Decorate(
		ErrDaemonStatusUnreadable.New("%s did not return a readable /status, so its components could not be confirmed",
			daemonServiceName),
		reasons.ServiceOperationFailed,
		hints...)
}

// daemonServiceRunning is the systemd query of InstallDaemonBinaryStep and
// FetchDaemonStatusAfterRestart, and daemonStatusRetryInterval the latter's
// retry interval; tests replace them.
var (
	daemonServiceRunning      = pkgos.IsServiceRunning
	daemonStatusRetryInterval = time.Second
)

// FetchDaemonStatusAfterRestart fetches /status, retrying for a few seconds
// when the service is running but its socket is not serving yet — the brief
// window right after a restart. With retry false a single fetch decides. The
// systemd query only saves the wait when the daemon is not running: when it
// fails, the retries run anyway, and queryErr is returned with a nil status if
// the socket never answers.
func FetchDaemonStatusAfterRestart(ctx context.Context, sockPath string, retry bool) (status *daemon.StatusResponse, queryErr error) {
	status = FetchDaemonStatus(sockPath)
	if status != nil || !retry {
		return status, nil
	}
	running, queryErr := daemonServiceRunning(ctx, daemonServiceName)
	if queryErr != nil {
		logx.As().Warn().Err(queryErr).Msgf(
			"could not determine %s service state; waiting for its status endpoint anyway", daemonServiceName)
	} else if !running {
		return nil, nil
	}
	for i := 0; i < 5; i++ {
		select {
		case <-ctx.Done():
			return nil, queryErr
		case <-time.After(daemonStatusRetryInterval):
		}
		if status = FetchDaemonStatus(sockPath); status != nil {
			return status, nil
		}
	}
	return nil, queryErr
}

// CheckDaemonComponentPrerequisites queries GET /status on the daemon socket at
// sockPath and returns a human-readable warning string when any component probe
// errors or degraded monitor states are present, or an empty string when
// everything is healthy.
//
// Two classes of issue are reported:
//   - Probe errors (disk prerequisites): the component's required directories
//     are missing, wrongly owned, or not writable. Operator must act.
//   - Degraded monitors: a monitor's last watch/list cycle failed (e.g. RBAC
//     revoked). The monitor retries automatically; operator should investigate.
//
// It is called by `daemon service check` after the main health workflow passes.
func CheckDaemonComponentPrerequisites(sockPath string) string {
	status := FetchDaemonStatus(sockPath)
	if status == nil {
		return ""
	}
	return componentPrerequisiteWarnings(status)
}

// componentProblemHints gives one line per probe error and degraded monitor in
// status, the same problems componentPrerequisiteWarnings renders, each with
// when it started and its resolution.
func componentProblemHints(status *daemon.StatusResponse) []string {
	line := func(what string, se daemonkit.StatusError) string {
		s := fmt.Sprintf("%s (%s): %s", what, se.Reason, se.Message)
		if se.Since != "" {
			s += " (since " + se.Since + ")"
		}
		if se.Resolution != "" {
			s += ". Resolution: " + se.Resolution
		}
		return s
	}

	var hints []string
	for _, c := range slices.Sorted(maps.Keys(status.ProbeErrors)) {
		hints = append(hints, line(c+" is not ready", status.ProbeErrors[c]))
	}
	for _, c := range slices.Sorted(maps.Keys(status.Components)) {
		monitors := status.Components[c].Monitors
		for _, m := range slices.Sorted(maps.Keys(monitors)) {
			if ms := monitors[m]; ms.State == "degraded" && ms.Error != nil {
				hints = append(hints, line(c+"/"+m+" is degraded", *ms.Error))
			}
		}
	}
	return hints
}

// componentPrerequisiteWarnings renders the warning text for a fetched /status
// response — see CheckDaemonComponentPrerequisites for what gets reported.
func componentPrerequisiteWarnings(status *daemon.StatusResponse) string {
	var sb strings.Builder
	hasIssues := false

	// Disk prerequisite failures — keyed by component name.
	if len(status.ProbeErrors) > 0 {
		hasIssues = true
		components := make([]string, 0, len(status.ProbeErrors))
		for c := range status.ProbeErrors {
			components = append(components, c)
		}
		sort.Strings(components)
		sb.WriteString("Component prerequisites not yet satisfied — automation will not run until resolved:\n")
		for _, c := range components {
			pe := status.ProbeErrors[c]
			sb.WriteString(fmt.Sprintf("  [NOT READY] %s (%s): %s\n", c, pe.Reason, pe.Message))
			if pe.Resolution != "" {
				sb.WriteString(fmt.Sprintf("    Resolution: %s\n", pe.Resolution))
			}
			if pe.Since != "" {
				sb.WriteString(fmt.Sprintf("    Since: %s\n", pe.Since))
			}
		}
		sb.WriteString("\n")
	}

	// Degraded monitors — connectivity failures visible inside a running goroutine.
	for compName, cs := range status.Components {
		for monName, ms := range cs.Monitors {
			if ms.State == "degraded" && ms.Error != nil {
				hasIssues = true
				sb.WriteString(fmt.Sprintf("  [DEGRADED] %s/%s (%s): %s\n", compName, monName, ms.Error.Reason, ms.Error.Message))
				if ms.Error.Resolution != "" {
					sb.WriteString(fmt.Sprintf("    Resolution: %s\n", ms.Error.Resolution))
				}
				if ms.Error.Since != "" {
					sb.WriteString(fmt.Sprintf("    Since: %s\n", ms.Error.Since))
				}
			}
		}
	}

	if !hasIssues {
		return ""
	}
	sb.WriteString("\nFix the issues above then re-run: sudo solo-provisioner daemon service check")
	return sb.String()
}
