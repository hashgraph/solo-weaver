// SPDX-License-Identifier: Apache-2.0

package common

import (
	"fmt"

	"github.com/automa-saga/version"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

// Flag descriptor factories.
//
// Each function returns a fresh FlagDefinition value so callers always receive an
// independent copy. Direct mutation of the descriptor (e.g. FlagConfig().ShortName = "z")
// is harmless because it only affects the caller's local copy; the next call to
// FlagConfig() returns a pristine value.
//
// Call sites:
//
//	common.FlagConfig().SetVarP(cmd, &flagConfig, false)
//	val, err := common.FlagConfig().Value(cmd, args)
//	flagName := common.FlagConfig().Name

func FlagConfig() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "config",
		ShortName:   "c",
		Description: "Path to config file",
		Default:     "",
	}
}

func FlagVersion() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "version",
		ShortName:   "v",
		Description: "Print version and exit",
		Default:     false,
	}
}

func FlagOutputFormat() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "output",
		ShortName:   "o",
		Description: "Output format (text, json)",
		Default:     "text",
	}
}

func FlagNodeType() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "node-type",
		ShortName:   "n",
		Description: fmt.Sprintf("The workload intended for this cluster %s. With --profile, selects which hardware floor the host is validated against. Cluster install installs no operator/CRDs — those come from 'kube operator install'", []string{models.NodeTypeBlock, models.NodeTypeMirror, models.NodeTypeConsensus}),
		Default:     models.NodeTypeBlock,
	}
}

func FlagStopOnError() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "stop-on-error",
		ShortName:   "",
		Description: "Stop execution on first error (default behaviour when no execution-mode flag is set)",
		Default:     false,
	}
}

func FlagRollbackOnError() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "rollback-on-error",
		ShortName:   "",
		Description: "Rollback executed steps on error",
		Default:     false,
	}
}

func FlagContinueOnError() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "continue-on-error",
		ShortName:   "",
		Description: "Continue executing steps even if some steps fail",
		Default:     false,
	}
}

func FlagProfile() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "profile",
		ShortName:   "p",
		Description: fmt.Sprintf("Deployment profiles %s", models.SupportedProfiles()),
		Default:     "",
	}
}

func FlagValuesFile() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "values",
		ShortName:   "f",
		Description: "Path to custom values file for chart",
		Default:     "",
	}
}

func FlagESONamespace() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "namespace",
		ShortName:   "",
		Description: "Kubernetes namespace for the External Secrets Operator",
		Default:     "external-secrets",
	}
}

func FlagESOSecretStore() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "store",
		ShortName:   "",
		Description: "Name of the ClusterSecretStore resource to sync from",
		Default:     "",
	}
}

func FlagESOSecretName() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "name",
		ShortName:   "",
		Description: "Name of the resulting Kubernetes Secret (and the ExternalSecret)",
		Default:     "",
	}
}

func FlagESOSecretNamespace() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "namespace",
		ShortName:   "",
		Description: "Namespace for both the ExternalSecret and the Kubernetes Secret",
		Default:     "",
	}
}

func FlagESORefreshInterval() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "refresh-interval",
		ShortName:   "",
		Description: "How often ESO re-syncs the secret from the store",
		Default:     "1h",
	}
}

func FlagESOSecretSet() RepeatableStringFlagDefinition {
	return RepeatableStringFlagDefinition{
		Name:        "set",
		ShortName:   "",
		Description: "Map a Secret key to a store path (format: KEY=store/path[#field]). Can be specified multiple times.",
		Default:     nil,
	}
}

func FlagMetricsServer() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "metrics-server",
		ShortName:   "m",
		Description: "Install Metrics Server",
		Default:     true,
	}
}

func FlagWithStorageReset() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "with-reset",
		ShortName:   "",
		Description: "Wipe block node data directories; PVs and PVCs are preserved",
		Default:     false,
	}
}

func FlagPurgeStorage() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "purge-storage",
		ShortName:   "",
		Description: "Delete PersistentVolumes and PersistentVolumeClaims in addition to wiping data (implies --with-reset)",
		Default:     false,
	}
}

func FlagNoReuseValues() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "no-reuse-values",
		ShortName:   "",
		Description: "Do not reuse values from previous installations (resets to chart defaults)",
	}
}

func FlagNoRestart() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "no-restart",
		ShortName:   "",
		Description: "Skip the rollout-restart of the block node pod after reconfiguring (use when the chart guarantees pod-spec changes trigger restarts automatically)",
		Default:     false,
	}
}

// FlagNoScaleUp is registered on the block node subcommands that stop the pod to
// do their work (reset, reconfigure, upgrade).
func FlagNoScaleUp() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:      "no-scale-up",
		ShortName: "",
		Description: "Leave the block node StatefulSet at 0 replicas when the operation completes " +
			"instead of scaling it back up. On reconfigure and upgrade the pod still starts and " +
			"becomes ready during the Helm upgrade before it is scaled back down",
		Default: false,
	}
}

// FlagSkipHardwareChecks is a hidden persistent flag registered on the root command.
// When set, it skips CPU, memory, and storage validation in NewNodeSafetyCheckWorkflow
// (see internal/workflows/preflight.go). Privilege, user, and host profile checks
// still run. This flag is intentionally not supported by the "check" command since its
// purpose is to validate hardware requirements.
//
// Used by: block node install, kube cluster install.
// Registered in: cmd/cli/commands/root.go (hidden).
// See docs/dev/hidden-flags.md for full documentation.
func FlagSkipHardwareChecks() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "skip-hardware-checks",
		ShortName:   "",
		Description: "DANGEROUS: Skip hardware validation checks. May cause node instability or data loss.",
		Default:     false,
	}
}

func FlagForce() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "force",
		ShortName:   "y",
		Description: fmt.Sprintf("Force override or skip prompts where applicable"),
		Default:     false,
	}
}

// FlagOverrideDrift is registered on the commands that can destroy owned drift
// (teleport node and cluster uninstall), and read through ExtractDriftGuardFlags.
func FlagOverrideDrift() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "override-drift",
		ShortName:   "",
		Description: "Proceed even if this destroys changes made outside solo-provisioner; they are recorded in the action history",
		Default:     false,
	}
}

// FlagRecoverPartialUninstall is registered on eso operator install, so the
// global --force keeps its meaning there.
func FlagRecoverPartialUninstall() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "recover-partial-uninstall",
		ShortName:   "",
		Description: "Reinstall over a partial uninstall: one that removed the Helm release but left the External Secrets Operator CRDs being deleted",
		Default:     false,
	}
}

func FlagLogLevel() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "log-level",
		ShortName:   "",
		Description: "Set log level (debug, info, warn, error)",
		Default:     "",
	}
}

func FlagNonInteractive() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "non-interactive",
		ShortName:   "",
		Description: "Disable TUI, output raw logs and skip confirmation questions (for CI/pipelines)",
		Default:     false,
	}
}

func FlagVerbose() CountFlagDefinition {
	return CountFlagDefinition{
		Name:        "verbose",
		ShortName:   "V",
		Description: "Show expanded step-by-step output",
	}
}

// ── Daemon service install flags ─────────────────────────────────────────────

// FlagDaemonComponents selects which daemon components to enable.
// Accepts a comma-separated list of component names: "consensus-node", "block-node".
// When omitted the operator is prompted interactively.
func FlagDaemonComponents() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "components",
		ShortName:   "",
		Description: `Comma-separated list of daemon components to enable (choices: "consensus-node", "block-node")`,
		Default:     "",
	}
}

// FlagDaemonCNNodeID is the numeric node identifier written into daemon.yaml as
// the consensus-node node_id. Required when daemon.yaml does not already exist
// and consensus-node is enabled.
func FlagDaemonCNNodeID() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "cn-node-id",
		ShortName:   "",
		Description: `Numeric node identifier for the consensus node (e.g. "0", "1", "2")`,
		Default:     "",
	}
}

// FlagDaemonCNOrbit is the Kubernetes namespace (orbit) for the consensus-node
// component written into daemon.yaml. Required when daemon.yaml does not already
// exist and consensus-node is enabled.
func FlagDaemonCNOrbit() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "cn-orbit",
		ShortName:   "",
		Description: "Kubernetes namespace (orbit) where consensus-node NetworkUpgradeExecute CRs are watched (alias: --cn-namespace)",
		Default:     "",
	}
}

// FlagDaemonCNNamespace is a hidden alias for --cn-orbit: the orbit IS the
// Kubernetes namespace, and `consensus node` commands spell it --namespace, so
// both spellings are accepted. Register it with SetVarPHidden onto the SAME
// variable as FlagDaemonCNOrbit.
func FlagDaemonCNNamespace() FlagDefinition[string] {
	f := FlagDaemonCNOrbit()
	f.Name = "cn-namespace"
	return f
}

// FlagDaemonCNUpgradeDir is an optional override for the consensus-node upgrade
// staging directory.
// Defaults to /opt/hgcapp/services-hedera/HapiApp2.0/data/upgrade/current.
func FlagDaemonCNUpgradeDir() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "cn-upgrade-dir",
		ShortName:   "",
		Description: "Path to the consensus-node upgrade staging directory (default: /opt/hgcapp/services-hedera/HapiApp2.0/data/upgrade/current)",
		Default:     "",
	}
}

// FlagDaemonBNOrbit is the Kubernetes namespace (orbit) for the block-node
// component written into daemon.yaml. Required when daemon.yaml does not already
// exist and block-node is enabled.
func FlagDaemonBNOrbit() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "bn-orbit",
		ShortName:   "",
		Description: "Kubernetes namespace (orbit) for the block-node component (alias: --bn-namespace)",
		Default:     "",
	}
}

// FlagDaemonBNNamespace is a hidden alias for --bn-orbit (see FlagDaemonCNNamespace).
func FlagDaemonBNNamespace() FlagDefinition[string] {
	f := FlagDaemonBNOrbit()
	f.Name = "bn-namespace"
	return f
}

// FlagDaemonFromConfig is an optional path to an existing daemon.yaml to copy
// into place before running the install workflow.
func FlagDaemonFromConfig() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "from-config",
		ShortName:   "",
		Description: "Path to an existing daemon.yaml to copy into /opt/solo/weaver/config/daemon.yaml",
		Default:     "",
	}
}

// FlagDaemonBin is the optional path to a locally-built solo-provisioner-daemon
// binary, and the highest-precedence source for it. When omitted the binary is
// resolved automatically — from SOLO_PROVISIONER_DAEMON_BIN, from an existing
// install in the weaver bin directory, or by download from the official GitHub
// Releases URL embedded in the infrastructure catalog.
func FlagDaemonBin() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "daemon-bin",
		ShortName:   "",
		Description: "Path to a locally-built solo-provisioner-daemon binary to install; omit to resolve it automatically ($SOLO_PROVISIONER_DAEMON_BIN, then an already-installed binary, then the embedded catalog)",
		Default:     "",
	}
}

// FlagDaemonChecksum is an optional sha256 hex digest used to verify a binary
// supplied via --daemon-bin. Ignored when --daemon-bin is not set (the catalog
// checksum is used for auto-downloaded binaries).
func FlagDaemonChecksum() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "daemon-checksum",
		ShortName:   "",
		Description: "SHA-256 hex digest of the binary supplied via --daemon-bin (e.g. the value from a .sha256 release asset)",
		Default:     "",
	}
}

// FlagDaemonVersion is the solo-provisioner-daemon version to auto-download
// from the infrastructure catalog. Ignored when --daemon-bin is set (the local
// binary is installed as-is; no version resolution needed). Defaults to this
// CLI's own running version, which resolves to a real artifact because the CLI
// and daemon are co-released under one tag.
//
// Locally-built binaries carry a placeholder version instead — 0.0.0 from the
// Taskfile's VERSION default, or "dev" when nothing stamped it at all — neither
// of which has a release to download. Those builds get their daemon binary from
// the install-time resolution order instead (see resolveDaemonBinarySource).
func FlagDaemonVersion() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "daemon-version",
		ShortName:   "",
		Description: "Version of solo-provisioner-daemon to auto-download (defaults to this CLI's own version); ignored when --daemon-bin is set",
		Default:     version.Get().Version,
	}
}

// Flags of `diagnose logs`.

func FlagLogsSource() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "source",
		ShortName:   "",
		Description: "Log to read (cli, daemon, all); all merges both by timestamp",
		Default:     "cli",
	}
}

func FlagLogsTail() FlagDefinition[int] {
	return FlagDefinition[int]{
		Name:        "tail",
		ShortName:   "n",
		Description: "Show the last N entries that match; 0 shows none (useful with --follow)",
		Default:     50,
	}
}

func FlagLogsHead() FlagDefinition[int] {
	return FlagDefinition[int]{
		Name:        "head",
		ShortName:   "",
		Description: "Show the first N entries that match instead of the last",
		Default:     0,
	}
}

func FlagLogsFollow() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "follow",
		ShortName:   "f",
		Description: "Keep streaming new entries, and keep following across log rotation",
		Default:     false,
	}
}

func FlagLogsLevel() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "level",
		ShortName:   "",
		Description: "Show entries at this level and above (trace, debug, info, warn, error, fatal, panic)",
		Default:     "",
	}
}

func FlagLogsSince() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "since",
		ShortName:   "",
		Description: "Show entries newer than a duration (10m, 2h) or an RFC3339 time",
		Default:     "",
	}
}

func FlagLogsGrep() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "grep",
		ShortName:   "",
		Description: "Show entries whose caller, message or key=value fields match this regular expression",
		Default:     "",
	}
}

func FlagLogsMessage() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "message",
		ShortName:   "",
		Description: "Show entries whose message matches this regular expression (fields are not searched)",
		Default:     "",
	}
}

// FlagLogsField is registered as a repeatable string flag by the command; the
// Default is unused.
func FlagLogsField() FlagDefinition[string] {
	return FlagDefinition[string]{
		Name:        "field",
		ShortName:   "",
		Description: "Show entries where a field equals a value, as key=value; repeat to require several (dotted keys reach nested fields)",
		Default:     "",
	}
}

func FlagLogsLastError() FlagDefinition[bool] {
	return FlagDefinition[bool]{
		Name:        "last-error",
		ShortName:   "",
		Description: "Show the most recent error in full (stack trace, reason, hints), as -V would have; combine with --source, --since, --grep, --message or --field",
		Default:     false,
	}
}
