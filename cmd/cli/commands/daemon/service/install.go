// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	daemon "github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	workflowsteps "github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	pkgos "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
)

var (
	flagComponents     string // comma-separated: "consensus-node", "block-node"
	flagCNNodeID       string
	flagCNOrbit        string
	flagCNUpgradeDir   string
	flagBNOrbit        string
	flagFromConfig     string
	flagDaemonBin      string
	flagDaemonChecksum string
)

// Seams so tests can fake the daemon service state and never run the workflow.
var (
	isServiceRunning   = pkgos.IsServiceRunning
	runInstallWorkflow = common.RunWorkflowBuilder
)

var installCmd = &cobra.Command{
	Use:   "install",
	Short: "Install the solo-provisioner-daemon systemd service",
	Long: "Bootstrap daemon.yaml (prompting for required fields when not supplied), " +
		"provision RBAC resources, generate the daemon kubeconfig, and install + start the " +
		"solo-provisioner-daemon systemd service. Requires root privileges and a reachable K8s cluster.\n\n" +
		"Use --components to select which components to enable (e.g. \"consensus-node,block-node\"). " +
		"At least one component must be selected — RBAC and kubeconfigs are only provisioned for " +
		"the chosen components.\n\n" +
		"If daemon.yaml already exists its values are kept and nothing is prompted; individual fields can be " +
		"overridden with --cn-node-id, --cn-orbit, --cn-upgrade-dir, and --bn-orbit. --components can add " +
		"block-node to a daemon.yaml that does not have it (needs --bn-orbit). If a named component is missing " +
		"from daemon.yaml, disabled, or has no monitor turned on, install stops before changing anything and " +
		"prints how to fix it.\n\n" +
		"Use --from-config to copy a pre-built daemon.yaml into place instead of prompting. The file is checked " +
		"before it is copied: it must load, and when --components is also given it must enable those " +
		"components.\n\n" +
		"To remove a component, run 'daemon service uninstall' first, then re-run 'daemon service install' " +
		"with the updated --components list.",
	RunE: func(cmd *cobra.Command, args []string) error {
		var rootFlags common.RootFlags
		_ = common.ExtractRootFlags(cmd, args, &rootFlags)

		paths := models.Paths()

		// ── 0. Fail fast on requested components daemon.yaml leaves out ───────
		// This runs before the running check, so the operator is not asked to
		// stop a working service only to be refused. With --from-config it
		// checks the file that is about to be copied into place.
		if err := precheckRequestedComponents(componentsToCheck(paths)); err != nil {
			return err
		}

		// ── 1. Fail fast if the service is already running ────────────────────
		// copyBinaryFile uses O_TRUNC which raises "text file busy" on an active
		// executable, but we also refuse to touch daemon.yaml while the service is
		// running to avoid leaving a partial-update state (config changed on disk,
		// service still running with old in-memory config).
		running, err := isServiceRunning(cmd.Context(), daemonServiceName)
		if err != nil {
			return errx.Decorate(
				errorx.ExternalError.Wrap(err, "could not determine whether %s is running", daemonServiceName),
				reasons.ServiceOperationFailed,
				"Check the daemon: sudo systemctl is-active "+daemonServiceName,
				"Check for a job still queued: sudo systemctl list-jobs",
			)
		}
		if running {
			return errorx.IllegalState.New(
				"daemon service 'solo-provisioner-daemon' is already running — stop it before installing").
				WithProperty(models.ErrPropertyResolution, []string{
					"Stop the service, re-run install, then verify:",
					"  sudo solo-provisioner daemon service stop",
					"  sudo solo-provisioner daemon service install [flags]",
					"  sudo solo-provisioner daemon service check",
				})
		}

		// ── 2. Determine the effective daemon config ──────────────────────────
		cfg, err := resolveDaemonConfig(cmd, args, paths, rootFlags)
		if err != nil {
			return err
		}

		// ── 3. Run the install workflow ───────────────────────────────────────
		wf, err := workflows.NewDaemonServiceInstallWorkflow(cfg, workflowsteps.DaemonBinarySource{
			BinPath:  flagDaemonBin,
			Checksum: flagDaemonChecksum,
		})
		if err != nil {
			return withHints(err, installFailureHints(cmd.Context(), paths, cfg))
		}
		if err := runInstallWorkflow(cmd.Context(), wf); err != nil {
			return withHints(err, installFailureHints(cmd.Context(), paths, cfg))
		}

		logx.As().Info().Msg("solo-provisioner-daemon service installed, enabled, and started")
		return nil
	},
}

func init() {
	common.FlagDaemonComponents().SetVarP(installCmd, &flagComponents, false)
	common.FlagDaemonCNNodeID().SetVarP(installCmd, &flagCNNodeID, false)
	common.FlagDaemonCNOrbit().SetVarP(installCmd, &flagCNOrbit, false)
	// --cn-namespace / --bn-namespace are hidden aliases bound to the same vars, so
	// the orbit can be spelled either way (aligning with `consensus node --namespace`).
	common.FlagDaemonCNNamespace().SetVarPHidden(installCmd, &flagCNOrbit, false)
	common.FlagDaemonCNUpgradeDir().SetVarP(installCmd, &flagCNUpgradeDir, false)
	common.FlagDaemonBNOrbit().SetVarP(installCmd, &flagBNOrbit, false)
	common.FlagDaemonBNNamespace().SetVarPHidden(installCmd, &flagBNOrbit, false)
	common.FlagDaemonFromConfig().SetVarP(installCmd, &flagFromConfig, false)
	common.FlagDaemonBin().SetVarP(installCmd, &flagDaemonBin, false)
	common.FlagDaemonChecksum().SetVarP(installCmd, &flagDaemonChecksum, false)
}

// resolveDaemonConfig returns the DaemonConfig to use for the install, writing
// daemon.yaml to disk if it does not already exist (or if --from-config was
// supplied). The resolution order is:
//
//  1. --from-config: copy the given file to paths.DaemonConfigPath as-is, then load it.
//  2. Existing daemon.yaml: load it, check the requested components against it,
//     add block-node when requested and absent, and apply any flag overrides.
//  3. No daemon.yaml: collect values via flags + interactive prompts, then write it.
func resolveDaemonConfig(
	cmd *cobra.Command,
	args []string,
	paths models.WeaverPaths,
	rootFlags common.RootFlags,
) (daemon.DaemonConfig, error) {
	// ── Case 1: --from-config ─────────────────────────────────────────────────
	if flagFromConfig != "" {
		if err := copyFile(flagFromConfig, paths.DaemonConfigPath); err != nil {
			return daemon.DaemonConfig{}, errorx.ExternalError.Wrap(err,
				"cannot copy config from %s to %s", flagFromConfig, paths.DaemonConfigPath).
				WithProperty(models.ErrPropertyResolution, []string{
					"Verify the source file exists and is readable: ls -la " + flagFromConfig,
					"Ensure the destination directory is writable: ls -la " + filepath.Dir(paths.DaemonConfigPath),
				})
		}
		logx.As().Info().Str("src", flagFromConfig).Str("dst", paths.DaemonConfigPath).
			Msg("daemon config copied from --from-config")
		cfg, err := daemon.LoadDaemonConfig(paths.DaemonConfigPath)
		if err != nil {
			return daemon.DaemonConfig{}, err
		}
		return cfg, nil
	}

	// ── Case 2: daemon.yaml already exists ───────────────────────────────────
	cfg, err := daemon.LoadDaemonConfig(paths.DaemonConfigPath)
	if err == nil {
		// The pre-check may have run before daemon.yaml existed or changed, so
		// check the requested components against what was loaded.
		if err := componentProblemsError(paths.DaemonConfigPath, cfg, requestedComponents(paths)); err != nil {
			return daemon.DaemonConfig{}, err
		}

		// Merge any newly requested components, then apply flag overrides so
		// they fill the new blocks too.
		added := mergeRequestedComponents(&cfg, flagComponents, paths)
		changed := applyFlagOverrides(&cfg) || len(added) > 0
		if changed {
			// componentProblemsError above has already refused requests that
			// would leave the merged config invalid.
			if err := cfg.Validate(); err != nil {
				return daemon.DaemonConfig{}, errx.WithReason(
					errorx.InternalError.Wrap(err, "merged daemon config is invalid"), reasons.Internal)
			}
			if err := daemon.WriteDaemonConfig(paths.DaemonConfigPath, cfg); err != nil {
				return daemon.DaemonConfig{}, err
			}
			logx.As().Info().Str("path", paths.DaemonConfigPath).Strs("added_components", added).
				Msg("daemon config updated with requested components and flag overrides")
		}
		return cfg, nil
	}

	// Re-raise anything other than "file not found", attaching resolution hints
	// so the doctor layer can print actionable next steps.
	if !errors.Is(err, os.ErrNotExist) && !daemon.IsConfigNotFound(err) {
		if daemon.IsConfigMalformed(err) {
			if ex := errorx.Cast(err); ex != nil {
				return daemon.DaemonConfig{}, ex.WithProperty(doctor.ErrPropertyResolution,
					configMalformedResolution(paths.DaemonConfigPath))
			}
		}
		return daemon.DaemonConfig{}, err
	}

	// ── Case 3: no daemon.yaml — build it from flags + prompts ───────────────

	// Parse --components into a ComponentSet. When the flag was not set the set
	// is empty and RunDaemonInstallPrompts will ask interactively.
	cs := prompt.ParseComponentsFlag(flagComponents)

	// Pre-populate per-component configs from any explicit flags so that
	// RunDaemonInstallPrompts receives already-filled targets and can skip
	// prompting for fields the operator supplied on the command line.
	var cnCfg *daemon.ConsensusNodeComponentConfig
	if cs.Has(prompt.ComponentConsensusNode) {
		c := daemon.ConsensusNodeComponentConfig{
			Enabled:    true,
			NodeID:     flagCNNodeID,
			Orbit:      flagCNOrbit,
			UpgradeDir: flagCNUpgradeDir,
			Kubeconfig: paths.DaemonCNKubeconfigPath,
			Monitors:   daemon.ConsensusNodeMonitors{Upgrade: true, Migration: true},
		}
		cnCfg = &c
	}

	var bnCfg *daemon.BlockNodeComponentConfig
	if cs.Has(prompt.ComponentBlockNode) {
		c := daemon.BlockNodeComponentConfig{
			Enabled:    true,
			Kubeconfig: paths.DaemonBNKubeconfigPath,
			Orbit:      flagBNOrbit,
			Monitors:   daemon.BlockNodeMonitors{TrafficShaper: true},
		}
		bnCfg = &c
	}

	cfg = daemon.DaemonConfig{
		Components: daemon.DaemonComponents{ConsensusNode: cnCfg, BlockNode: bnCfg},
	}

	// Prompt for any fields still empty (unless non-interactive / force).
	if prompt.ShouldPrompt(rootFlags.Force) {
		cv := prompt.NewChosenValues()
		targets := prompt.DaemonInstallInputTargets{
			ComponentsRaw: &flagComponents,
		}
		if cnCfg != nil {
			targets.CNNodeID = &cnCfg.NodeID
			targets.CNOrbit = &cnCfg.Orbit
			targets.CNUpgradeDir = &cnCfg.UpgradeDir
		}
		if bnCfg != nil {
			targets.BNOrbit = &bnCfg.Orbit
		}
		if err := prompt.RunDaemonInstallPrompts(cmd, &cfg, targets, paths, cv); err != nil {
			return daemon.DaemonConfig{}, err
		}
		cv.Print("Daemon configuration")
	}

	// Validate before writing — surface missing required fields with clear errors.
	if err := cfg.Validate(); err != nil {
		return daemon.DaemonConfig{}, errorx.IllegalArgument.Wrap(err,
			"daemon config incomplete: supply --components and the required per-component flags, or run interactively").
			WithProperty(doctor.ErrPropertyResolution, missingComponentsResolution())
	}

	if err := daemon.WriteDaemonConfig(paths.DaemonConfigPath, cfg); err != nil {
		return daemon.DaemonConfig{}, err
	}
	logx.As().Info().Str("path", paths.DaemonConfigPath).Msg("daemon config written")

	return cfg, nil
}

// mergeRequestedComponents adds the block a fresh install would write when
// --components requests block-node and cfg has none, and returns the names it
// added. A consensus-node block is never added here; the component check
// reports it instead.
func mergeRequestedComponents(cfg *daemon.DaemonConfig, componentsFlag string, paths models.WeaverPaths) []string {
	cs := prompt.ParseComponentsFlag(componentsFlag)
	var added []string
	if cs.Has(prompt.ComponentBlockNode) && cfg.Components.BlockNode == nil {
		cfg.Components.BlockNode = &daemon.BlockNodeComponentConfig{
			Enabled:    true,
			Kubeconfig: paths.DaemonBNKubeconfigPath,
			Monitors:   daemon.BlockNodeMonitors{TrafficShaper: true},
		}
		added = append(added, prompt.ComponentBlockNode)
	}
	return added
}

// applyFlagOverrides writes any explicitly-set flag values into cfg.
// Returns true if at least one field changed value.
func applyFlagOverrides(cfg *daemon.DaemonConfig) bool {
	changed := false
	if cn := cfg.Components.ConsensusNode; cn != nil {
		changed = override(&cn.NodeID, flagCNNodeID) || changed
		changed = override(&cn.Orbit, flagCNOrbit) || changed
		changed = override(&cn.UpgradeDir, flagCNUpgradeDir) || changed
	}
	if bn := cfg.Components.BlockNode; bn != nil {
		changed = override(&bn.Orbit, flagBNOrbit) || changed
	}
	return changed
}

// override sets *field to value when value is set and differs, and reports
// whether it did.
func override(field *string, value string) bool {
	if value == "" || *field == value {
		return false
	}
	*field = value
	return true
}

// configMalformedResolution returns resolution steps shown when an existing
// daemon.yaml fails validation (missing fields, unknown schema, etc.).
func configMalformedResolution(configPath string) string {
	return "The existing daemon config is incomplete or invalid. To fix:\n" +
		"\n" +
		"  Option A — fix what the error names in " + configPath + ", keeping the other components as\n" +
		"  they are, then re-run the same command.\n" +
		"\n" +
		"  Option B — start over; this drops the settings of every component in the file:\n" +
		"    1. Keep a copy:  sudo cp " + configPath + " " + configPath + ".bak\n" +
		"    2. Remove it:    sudo rm " + configPath + "\n" +
		"    3. Re-run the install and follow the prompts:\n" +
		"         sudo solo-provisioner daemon service install\n" +
		"\n" +
		"  Option C — copy a pre-built daemon.yaml into place:\n" +
		"    sudo solo-provisioner daemon service install --from-config /path/to/daemon.yaml"
}

// missingComponentsResolution returns resolution steps shown when no components
// are configured (--components flag was omitted in non-interactive mode).
func missingComponentsResolution() string {
	return "No daemon components were selected. To fix:\n" +
		"\n" +
		"  Option A — re-run interactively (recommended):\n" +
		"    sudo solo-provisioner daemon service install\n" +
		"\n" +
		"  Option B — pass --components explicitly:\n" +
		"    sudo solo-provisioner daemon service install \\\n" +
		"      --components consensus-node \\\n" +
		"      --cn-node-id 0.0.3 \\\n" +
		"      --cn-orbit <namespace>\n" +
		"\n" +
		"  Valid component names: \"consensus-node\", \"block-node\", or both comma-separated."
}

// copyFile copies src to dst, creating any missing parent directories.
func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // path comes from a trusted CLI flag
	if err != nil {
		return err
	}
	defer in.Close()

	// 0644, matching daemon.WriteDaemonConfig: the daemon runs as weaver and must be
	// able to read a root-written config. Chmod also repairs a pre-existing 0600 file.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := out.Chmod(0o644); err != nil {
		return err
	}

	_, err = io.Copy(out, in)
	return err
}

// installFailureHints returns the next steps after a failed install of cfg.
// The workflow may have failed before or after it started the service.
func installFailureHints(ctx context.Context, paths models.WeaverPaths, cfg daemon.DaemonConfig) []string {
	cfgPath := paths.DaemonConfigPath
	running, runErr := isServiceRunning(ctx, "solo-provisioner-daemon")
	if runErr != nil {
		logx.As().Warn().Err(runErr).Msg("Could not tell whether the daemon is running")
	}
	if running {
		return []string{"the daemon is running with " + cfgPath +
			"; once the cause is fixed, run sudo solo-provisioner daemon service check"}
	}

	var hints []string
	// The daemon refuses to start on an enabled consensus-node without its
	// kubeconfig (internal/daemon/daemon.go, Run's preflight), and an installed
	// unit starts it at boot. Removing the block
	// only helps when the unit exists and block-node is left to run.
	_, unitErr := os.Stat(paths.DaemonServiceSandboxPath)
	cn, bn := cfg.Components.ConsensusNode, cfg.Components.BlockNode
	if cn != nil && cn.Enabled && unitErr == nil && bn != nil && bn.Enabled {
		if _, err := os.Stat(cn.Kubeconfig); err != nil {
			hints = append(hints, "consensus-node has no kubeconfig yet ("+cn.Kubeconfig+"), so the daemon cannot "+
				"start with "+cfgPath+"; to start it without consensus-node, set components.consensus_node.enabled: "+
				"false in that file (or remove the block), then: sudo solo-provisioner daemon service start")
		}
	}
	return append(hints, "once the cause is fixed, re-run sudo solo-provisioner daemon service install with the same flags")
}

// withHints appends hints to the ones already on err, keeping its reason.
func withHints(err error, hints []string) error {
	if errorx.Cast(err) == nil {
		err = errorx.ExternalError.Wrap(err, "daemon service install failed")
	}
	return errx.WithHints(err, append(resolutionHints(err), hints...)...)
}

// resolutionHints returns the hints attached anywhere in err's chain,
// outermost first, the way the doctor layer reads them. Some steps store a
// single string rather than a list.
func resolutionHints(err error) []string {
	for e := err; e != nil; {
		if v, ok := errorx.ExtractProperty(e, models.ErrPropertyResolution); ok {
			switch hints := v.(type) {
			case []string:
				return hints
			case string:
				return []string{hints}
			}
			return nil
		}
		if ex := errorx.Cast(e); ex != nil {
			e = ex.Cause()
			continue
		}
		e = errors.Unwrap(e)
	}
	return nil
}

// componentsToCheck returns the daemon.yaml the pre-check reads and what the
// install flags ask of it: the file --from-config is about to copy into place,
// or the existing one. A --from-config file is copied as is, so --bn-orbit
// cannot add block-node to it.
func componentsToCheck(paths models.WeaverPaths) (string, componentRequest) {
	req := requestedComponents(paths)
	if flagFromConfig == "" {
		return paths.DaemonConfigPath, req
	}
	req.bnOrbit, req.fromConfig = "", true
	src := flagFromConfig
	if abs, err := filepath.Abs(src); err == nil {
		src = abs
	}
	return src, req
}

// requestedComponents returns what the install flags ask for.
func requestedComponents(paths models.WeaverPaths) componentRequest {
	return componentRequest{
		components:   flagComponents,
		bnOrbit:      flagBNOrbit,
		cnKubeconfig: paths.DaemonCNKubeconfigPath,
	}
}
