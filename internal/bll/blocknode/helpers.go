// SPDX-License-Identifier: Apache-2.0

package blocknode

import (
	"fmt"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/bll"
	bnpkg "github.com/hashgraph/solo-weaver/internal/blocknode"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/release"
	"k8s.io/apimachinery/pkg/api/resource"
)

// requireInstalled is the precondition shared by upgrade, reconfigure, reset and
// uninstall. A failed release passes because Helm upgrades from it.
//
// --force bypasses the absent check. It bypasses a stuck release (pending-* or
// uninstalling) only for uninstall: Helm refuses every other operation on it, and
// uninstall is the only recovery from pending-install.
func requireInstalled(info state.HelmReleaseInfo, verb string, force bool) error {
	switch {
	case info.Installed():
		if info.Status == release.StatusFailed {
			logx.As().Warn().Str("release", info.Name).Str("namespace", info.Namespace).
				Msgf("The last block node operation failed (Helm status %q); continuing with %s", info.Status, verb)
		}
		return nil
	case info.Absent():
		if force {
			return nil
		}
		return errorx.IllegalState.New("block node is not installed; cannot %s", verb).
			WithProperty(models.ErrPropertyResolution,
				"use 'solo-provisioner block node install' to install the block node first, or pass --force to continue")
	case force && verb == "uninstall":
		return nil
	default:
		return stuckReleaseError(info, verb)
	}
}

// stuckReleaseError reports a release whose last Helm operation never finished.
func stuckReleaseError(info state.HelmReleaseInfo, verb string) error {
	rel, ns := info.Name, info.Namespace
	var hint string
	switch info.Status {
	case release.StatusPendingUpgrade, release.StatusPendingRollback:
		hint = fmt.Sprintf("if no other solo-provisioner or helm command is running, find the last deployed revision "+
			"with 'helm history %s -n %s', roll back to it with 'helm rollback %s <revision> -n %s', then re-run",
			rel, ns, rel, ns)
	case release.StatusPendingInstall:
		hint = "if no other solo-provisioner or helm command is running, remove the partial install with " +
			"'solo-provisioner block node uninstall --force', then install again"
	default:
		hint = fmt.Sprintf("inspect the release with 'helm history %s -n %s'; "+
			"'solo-provisioner block node uninstall --force' removes it", rel, ns)
	}
	return errorx.IllegalState.New("block node Helm release %s in namespace %s is in state %q; cannot %s",
		rel, ns, info.Status, verb).
		WithProperty(models.ErrPropertyResolution, hint)
}

// patchBlockNodeState persists fields that cannot be recovered from the Helm
// release or PersistentVolumes into the runtime state before flushing to disk.
//
//   - ChartRef: the OCI / repo reference is not stored in Helm release metadata.
//   - Storage.BasePath: a weaver concept; Kubernetes only knows the individual PV
//     hostPaths that the reality checker reads back. Without this patch, BasePath
//     is lost after every flushState → Refresh cycle, and the next interactive
//     prompt would re-fill the PV-derived individual paths instead of the
//     operator-chosen base path.
//
// PluginPreset and PluginList are left to the refresh, which carries them over
// while the release exists; the commands that render the plugins record them
// through patchBlockNodeStateRecordingPlugins.
//
// Profile persistence is handled centrally by BaseHandler.flushState via ProfileExtractor.
func patchBlockNodeState() bll.StateCallback[models.BlockNodeInputs] {
	return func(st *state.State, effectiveInputs models.UserInputs[models.BlockNodeInputs], _ *automa.Report) error {
		if st.BlockNodeState.ReleaseInfo.Status != release.StatusDeployed {
			logx.As().Debug().Str("status", string(st.BlockNodeState.ReleaseInfo.Status)).
				Msg("Block node release is not deployed; not recording this run's chart ref and base path")
			return nil
		}
		if effectiveInputs.Custom.Chart != "" {
			logx.As().Debug().Str("chartRef", effectiveInputs.Custom.Chart).
				Msg("Persisted block node chart ref into runtime state")
			st.BlockNodeState.ReleaseInfo.ChartRef = effectiveInputs.Custom.Chart
		}
		if effectiveInputs.Custom.Storage.BasePath != "" {
			logx.As().Debug().Str("basePath", effectiveInputs.Custom.Storage.BasePath).
				Msg("Persisted block node storage base path into runtime state")
			st.BlockNodeState.Storage.BasePath = effectiveInputs.Custom.Storage.BasePath
		}
		return nil
	}
}

// patchBlockNodeStateRecordingPlugins extends patchBlockNodeState with the plugin
// preset and list the run named, while the release is deployed: a named preset is
// recorded and clears the list unless it is custom, a non-empty list is recorded,
// and a run that names neither keeps the record. It is used by the commands that
// render the plugins: install and reconfigure (through
// patchBlockNodeStateWithTrafficShaping) and upgrade. Reset and uninstall render
// none and keep the plain patch, which leaves the record the refresh carried over.
func patchBlockNodeStateRecordingPlugins() bll.StateCallback[models.BlockNodeInputs] {
	base := patchBlockNodeState()
	return func(st *state.State, effectiveInputs models.UserInputs[models.BlockNodeInputs], report *automa.Report) error {
		if err := base(st, effectiveInputs, report); err != nil {
			return err
		}
		if st.BlockNodeState.ReleaseInfo.Status != release.StatusDeployed {
			logx.As().Debug().Str("status", string(st.BlockNodeState.ReleaseInfo.Status)).
				Str("pluginPreset", effectiveInputs.Custom.PluginPreset).
				Msg("Block node release is not deployed; not recording this run's plugin preset and list")
			return nil
		}
		if effectiveInputs.Custom.PluginPreset == "" && effectiveInputs.Custom.PluginList == "" {
			logx.As().Debug().Str("pluginPreset", st.BlockNodeState.PluginPreset).
				Str("pluginList", st.BlockNodeState.PluginList).
				Msg("This run named no block node plugin preset or list; keeping the recorded ones")
		}
		if preset := effectiveInputs.Custom.PluginPreset; preset != "" {
			logx.As().Debug().Str("pluginPreset", preset).
				Msg("Persisted block node plugin preset into runtime state")
			st.BlockNodeState.PluginPreset = preset
			// Switching to a non-custom preset clears any previously stored custom list:
			// a chart-backed preset (tier1-lfh/tier1-rfh) or "none" owns the plugin set
			// (chart profile or chart default), so state must not keep a stale custom list
			// beside the new preset. A preset left empty (e.g. a reconfigure that does not
			// touch plugins) preserves whatever is stored.
			if preset != bnpkg.PresetCustom {
				st.BlockNodeState.PluginList = ""
			}
		}
		// Persist the plugin list only when non-empty, which is the custom case: the
		// explicit --plugins list is the operator's bespoke choice and cannot be
		// re-derived from a preset. Chart-backed presets (tier1-lfh/tier1-rfh) leave
		// PluginList empty here — they are re-resolved from the chart at each deploy,
		// so no name snapshot is stored for them.
		if effectiveInputs.Custom.PluginList != "" {
			logx.As().Debug().Str("pluginList", effectiveInputs.Custom.PluginList).
				Msg("Persisted block node plugin list into runtime state")
			st.BlockNodeState.PluginList = effectiveInputs.Custom.PluginList
		}
		return nil
	}
}

// patchBlockNodeStateWithTrafficShaping extends patchBlockNodeState with the
// caller's resolved TrafficShapingEnabled decision. It is used by the two
// commands that resolve a real traffic-shaping target: `block node install` and
// `block node reconfigure`.
//
// It must NOT be used by upgrade/reset/uninstall — those do not resolve
// TrafficShapingEnabled, so their effectiveInputs.Custom value is the unset zero
// value and would silently flip a true decision back to "disabled" on every run.
// Upgrade in particular reads the persisted decision (via
// currentState.BlockNodeState) to drive its silent convergence and therefore uses
// UpgradeHandler.stateCallback, which leaves this field untouched.
func patchBlockNodeStateWithTrafficShaping() bll.StateCallback[models.BlockNodeInputs] {
	base := patchBlockNodeStateRecordingPlugins()
	return func(st *state.State, effectiveInputs models.UserInputs[models.BlockNodeInputs], report *automa.Report) error {
		st.BlockNodeState.TrafficShapingEnabled = effectiveInputs.Custom.TrafficShapingEnabled
		st.BlockNodeState.TrafficShapingCleanupPending = false
		logx.As().Debug().Bool("trafficShapingEnabled", st.BlockNodeState.TrafficShapingEnabled).
			Msg("Persisted block node traffic-shaping decision into runtime state")

		// Persist the host-firewall decision + content (host-scoped) so a later
		// reconfigure/upgrade can re-assert the inet weaver-host-firewall table without the operator
		// re-supplying the allowlist. Written even when the block node is not (yet)
		// deployed, mirroring TrafficShapingEnabled — the firewall is host-scoped and
		// its application is independent of the Helm release status.
		patchMachineFirewallFromConfig(st)

		// Persist the traffic-shaping content only when it was enabled and a real
		// target was resolved, so upgrade/reconfigure re-assert the same NIC/rate/
		// overrides instead of auto-detecting. When disabled we leave any prior
		// Shaping record intact (the decision on TrafficShapingEnabled governs re-assert).
		if effectiveInputs.Custom.TrafficShapingEnabled {
			patchBlockNodeShaping(st, effectiveInputs.Custom)
		}
		return base(st, effectiveInputs, report)
	}
}

// patchMachineFirewallFromConfig records the resolved host-firewall configuration
// (config.Get().Host, set by common.ResolveHostFirewallConfig earlier in the CLI
// flow) into MachineState.Firewall. The enable/disable decision is always kept in
// sync; the CIDR/port content is updated only when the firewall is enabled with a
// non-empty allowlist, so a disable — or an enable with an empty allowlist, which
// the NetworkFirewallCreate step skips — flips Disabled but preserves the
// last-known-good allowlist for a future bare re-enable.
func patchMachineFirewallFromConfig(st *state.State) {
	hostCfg := config.Get().Host

	fw := st.MachineState.Firewall
	if fw == nil {
		fw = &state.HostFirewallState{}
	}
	fw.Disabled = hostCfg.Disabled

	if !hostCfg.Disabled && len(hostCfg.ManagementCIDRs) > 0 {
		fw.ManagementCIDRs = hostCfg.ManagementCIDRs
		fw.BlockedCIDRs = hostCfg.BlockedCIDRs
		fw.MgmtPorts = hostCfg.MgmtPorts
		fw.PodCIDR = hostCfg.PodCIDR
		fw.InClusterPorts = hostCfg.InClusterPorts
	}

	st.MachineState.Firewall = fw
	logx.As().Debug().
		Bool("disabled", fw.Disabled).
		Int("managementCidrs", len(fw.ManagementCIDRs)).
		Msg("Persisted host-firewall configuration into runtime state")
}

// patchBlockNodeShaping records the resolved traffic-shaping content bundle into
// BlockNodeState.Shaping so upgrade/reconfigure can re-assert the operator's
// original egress NIC and link rate, and so the last --shape request stays on
// record.
//
// ShapeOverrides is no longer re-asserted as an effective input (#1037), so a
// bare reconfigure arrives here with an empty map. Carry the previously recorded
// request over in that case instead of erasing it: the reality refresh already
// goes out of its way to preserve this record across a state rebuild (see
// reality.blocknode_checker, "cannot be recovered from the Helm release or the
// live cluster"), and a routine reconfigure should not be the thing that drops
// it. Current per-class values live in the shape registry either way.
func patchBlockNodeShaping(st *state.State, ins models.BlockNodeInputs) {
	overrides := ins.ShapeOverrides
	if len(overrides) == 0 && st.BlockNodeState.Shaping != nil {
		overrides = st.BlockNodeState.Shaping.ShapeOverrides
	}
	st.BlockNodeState.Shaping = &state.ShapingState{
		EgressInterface: ins.EgressInterface,
		LinkRate:        ins.LinkRate,
		ShapeOverrides:  overrides,
	}
	logx.As().Debug().
		Str("egressInterface", ins.EgressInterface).
		Str("linkRate", ins.LinkRate).
		Int("shapeOverrides", len(overrides)).
		Msg("Persisted block node traffic-shaping content into runtime state")
}

// resolveBlocknodeEffectiveInputs resolves common fields for blocknode commands.
func resolveBlocknodeEffectiveInputs(
	runtime *rsl.BlockNodeRuntimeResolver,
	intent models.Intent,
	inputs models.UserInputs[models.BlockNodeInputs],
	validator func(*models.UserInputs[models.BlockNodeInputs]) error,
) (*models.UserInputs[models.BlockNodeInputs], error) {
	// Set user inputs on the runtime state so they can be accessed by resolver strategies.
	runtime.WithIntent(intent).WithUserInputs(inputs.Custom)

	effReleaseName, err := runtime.ReleaseName()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node release name: %v", err)
	}
	logx.As().Debug().
		Any("releaseName", effReleaseName).
		Msg("Determined effective block node release name")

	effNamespace, err := runtime.Namespace()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node namespace: %v", err)
	}
	logx.As().Debug().
		Any("namespace", effNamespace).
		Msg("Determined effective block node namespace")

	effChartName, err := runtime.ChartName()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node chart name: %v", err)
	}
	logx.As().Debug().
		Any("chartName", effChartName).
		Msg("Determined effective block node chart name")

	effChartRepo, err := runtime.ChartRef()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node chart repo: %v", err)
	}
	logx.As().Debug().
		Any("chartRepo", effChartRepo).
		Msg("Determined effective block node chart repo")

	effChartVersion, err := runtime.ChartVersion()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node chart version: %v", err)
	}
	logx.As().Debug().
		Any("chartVersion", effChartVersion).
		Msg("Determined effective block node chart version")

	effStorage, err := runtime.Storage()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node storage: %v", err)
	}
	logx.As().Debug().
		Any("storage", effStorage).
		Msg("Determined effective block node storage")

	effHistoricRetention, err := runtime.HistoricRetention()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node historic retention: %v", err)
	}
	logx.As().Debug().
		Any("historicRetention", effHistoricRetention).
		Msg("Determined effective block node historic retention")

	effRecentRetention, err := runtime.RecentRetention()
	if err != nil {
		return nil, errorx.IllegalState.New("failed to resolve block node recent retention: %v", err)
	}
	logx.As().Debug().
		Any("recentRetention", effRecentRetention).
		Msg("Determined effective block node recent retention")

	// Traffic-shaping content (egress NIC, link rate, per-class overrides) has no
	// resolver tier — it is passed through from user input. Fall back to the
	// persisted BlockNodeState.Shaping for the NIC and the link rate when the
	// operator did not supply them, so `upgrade` (which never prompts for these)
	// and a bare `reconfigure` re-assert the operator's original egress device and
	// trunk rate instead of auto-detecting. Explicit user input always wins. On a
	// fresh install CurrentState carries no Shaping, so this is a no-op there.
	//
	// ShapeOverrides is deliberately NOT backfilled: it records what --shape asked
	// for at install time, and the shape registry already holds the result. Re-
	// asserting it here would re-apply a stale install-time value on top of a later
	// `network shape set` on the same class — the clobber this fallback was meant
	// to help avoid (#1037). Per-class values now come from the registry, which the
	// tc steps preserve across a re-provision at an unchanged trunk rate. The state
	// record itself is still kept lossless — see patchBlockNodeShaping, which
	// carries the previous request over when this run supplied none.
	egressInterface := inputs.Custom.EgressInterface
	linkRate := inputs.Custom.LinkRate
	if current, err := runtime.CurrentState(); err == nil && current.Shaping != nil {
		if egressInterface == "" {
			egressInterface = current.Shaping.EgressInterface
		}
		if linkRate == "" {
			linkRate = current.Shaping.LinkRate
		}
		logx.As().Debug().
			Str("egressInterface", egressInterface).
			Str("linkRate", linkRate).
			Msg("Applied persisted traffic-shaping content as fallback for unset inputs")
	}

	// An operator who passed --config is declaring desired state, so that file
	// outranks whatever the resolver read back from the deployed release. The RSL
	// selectors cannot express this on their own: with no --config the config tier
	// still holds the compiled-in deps constants (see pkg/config.globalConfig), and
	// promoting those over the deployed release would reset the running chart
	// version and storage layout on every invocation.
	//
	// Release identity — namespace, release name, chart name — is deliberately left
	// out. Redeclaring it does not reconfigure the running release; it points Helm
	// at a second one and orphans the first. The destructive actions are left out
	// too — see promotesConfigFile.
	chartRef := effChartRepo.Get().Val()
	chartVersion := effChartVersion.Get().Val()
	storage := effStorage.Get().Val()
	if configFile := config.File(); configFile != "" && promotesConfigFile(intent.Action) {
		fileCfg := config.Get().BlockNode
		envCfg := config.EnvConfig().BlockNode

		chartRef = preferConfigFile(chartRef, fileCfg.Chart, inputs.Custom.Chart, envCfg.Chart)
		chartVersion = preferConfigFile(chartVersion, fileCfg.ChartVersion, inputs.Custom.ChartVersion, envCfg.ChartVersion)

		// Storage is a per-field merge rather than a winner, so rebuild the cascade
		// with the file slotted above the deployed release. MergeFrom only fills
		// gaps, so applying it flags → file → resolved yields that precedence, and
		// it keeps base-path mode intact: once BasePath is set the individual paths
		// the reality checker read off the PVs are not merged back in.
		//
		// Not gated on fileCfg.Storage.IsEmpty(): that predicate only inspects seven
		// of the thirteen fields, so a file declaring just pluginsSize or
		// applicationStatePath would read as empty and be dropped. MergeFrom is
		// already a no-op for an all-empty source, so the cascade needs no gate.
		merged := inputs.Custom.Storage
		merged.MergeFrom(fileCfg.Storage)
		merged.MergeFrom(storage)
		storage = merged

		logx.As().Debug().
			Str("configFile", configFile).
			Str("chartRef", chartRef).
			Str("chartVersion", chartVersion).
			Any("storage", storage).
			Msg("Applied explicit config file over deployed block node state")
	}

	effectiveInputs := models.UserInputs[models.BlockNodeInputs]{
		Common: inputs.Common,
		Custom: models.BlockNodeInputs{
			OperatorManaged: inputs.Custom.OperatorManaged,
			// Resolved via resolver
			Profile:           inputs.Custom.Profile,
			Release:           effReleaseName.Get().Val(),
			Namespace:         effNamespace.Get().Val(),
			ChartName:         effChartName.Get().Val(),
			Chart:             chartRef,
			ChartVersion:      chartVersion,
			Storage:           storage,
			HistoricRetention: effHistoricRetention.Get().Val(),
			RecentRetention:   effRecentRetention.Get().Val(),
			// Passed through from user input (no resolution)
			ValuesFile:            inputs.Custom.ValuesFile,
			ReuseValues:           inputs.Custom.ReuseValues,
			SkipHardwareChecks:    inputs.Custom.SkipHardwareChecks,
			ResetStorage:          inputs.Custom.ResetStorage,
			PurgeStorage:          inputs.Custom.PurgeStorage,
			NoRestart:             inputs.Custom.NoRestart,
			LeaveScaledDown:       inputs.Custom.LeaveScaledDown,
			LoadBalancerEnabled:   inputs.Custom.LoadBalancerEnabled,
			PluginPreset:          inputs.Custom.PluginPreset,
			PluginList:            inputs.Custom.PluginList,
			EgressInterface:       egressInterface,
			LinkRate:              linkRate,
			ShapeOverrides:        inputs.Custom.ShapeOverrides,
			TrafficShapingEnabled: inputs.Custom.TrafficShapingEnabled,
			Timeout:               inputs.Custom.Timeout,
			StatuszBaseURL:        inputs.Custom.StatuszBaseURL,
			StatuszPollInterval:   inputs.Custom.StatuszPollInterval,
		},
	}

	if validator != nil {
		if err := validator(&effectiveInputs); err != nil {
			return nil, err
		}
	}

	logx.As().Debug().Any("effectiveUserInputs", effectiveInputs).
		Msg("Determined effective user inputs for block node")

	return &effectiveInputs, nil
}

// resolveStoragePathsByName canonicalizes a storage configuration for the given
// chart version and returns the three core paths plus the applicable optional
// paths keyed by storage name. Naming the optional paths is what makes them
// comparable across an upgrade: the applicable set is version-dependent, so the
// positional slice ResolveStoragePaths returns lines up only when both sides are
// resolved at the same version.
func resolveStoragePathsByName(
	storage models.BlockNodeStorage,
	chartVersion string,
) (core [3]string, optional map[string]string, err error) {
	archive, live, log, optPaths, err := bnpkg.ResolveStoragePaths(storage, chartVersion)
	if err != nil {
		return core, nil, err
	}

	applicable := bnpkg.GetApplicableOptionalStorages(chartVersion)
	optional = make(map[string]string, len(optPaths))
	for i, path := range optPaths {
		if i < len(applicable) {
			optional[applicable[i].Name] = path
		}
	}

	return [3]string{archive, live, log}, optional, nil
}

// storagePathsChanged returns true when the requested storage configuration moves
// a directory the block node is already using. Each side is canonicalized at its
// own chart version, because an upgrade resolves the deployed configuration at
// the version that produced it, not the one being installed.
//
// Only optional storages applicable to both versions are compared. One that
// appears or retires across the version boundary has no deployed path to move,
// and comparing it against an unrelated storage's path would report a move that
// is not happening.
//
// This is pure path math — no Manager / cluster client is constructed.
func storagePathsChanged(
	deployed models.BlockNodeStorage,
	deployedChartVersion string,
	requested models.BlockNodeInputs,
) (bool, error) {
	deployedCore, deployedOptional, err := resolveStoragePathsByName(deployed, deployedChartVersion)
	if err != nil {
		return false, err
	}

	requestedCore, requestedOptional, err := resolveStoragePathsByName(requested.Storage, requested.ChartVersion)
	if err != nil {
		return false, err
	}

	if deployedCore != requestedCore {
		return true, nil
	}

	for name, requestedPath := range requestedOptional {
		deployedPath, applicableToBoth := deployedOptional[name]
		if applicableToBoth && deployedPath != requestedPath {
			return true, nil
		}
	}

	return false, nil
}

// storagePlan says how an operation that clears block-node storage must treat
// the volumes involved: which paths to wipe, and whether the PVs/PVCs have to be
// deleted and recreated.
type storagePlan struct {
	// purgeIns is the effective inputs with Storage replaced by the deployed
	// configuration, so the purge steps clear the directories that exist on disk
	// rather than the ones being requested. Namespace and release are identical
	// in both, leaving the scale-down / wait steps unaffected.
	purgeIns models.BlockNodeInputs

	// recreate deletes the PVs/PVCs and creates them again at the requested
	// paths. Only --purge-storage sets it: a local PV's hostPath is immutable, so
	// there is no other way to move a block node to new paths.
	recreate bool
}

// planStorage resolves the storage plan shared by every block-node operation
// that stops the pod to clear storage — reset, reconfigure and upgrade. It
// rejects a storage path change that arrives without --purge-storage, because
// the existing PVs/PVCs cannot be mutated in place and wiping the requested
// paths would leave the deployed data orphaned on disk.
//
// A block node that is not installed has nothing on disk to reason about and is
// only reachable with --force, so the comparison is skipped and the requested
// paths are used as-is. A failed release is installed: its PVs are still bound.
func planStorage(currentState state.State, ins models.BlockNodeInputs) (storagePlan, error) {
	if !currentState.BlockNodeState.ReleaseInfo.Installed() {
		return storagePlan{purgeIns: ins, recreate: ins.PurgeStorage}, nil
	}

	deployed := currentState.BlockNodeState.Storage
	deployedChartVersion := currentState.BlockNodeState.ReleaseInfo.ChartVersion

	// The purge steps have to describe the deployed block node completely: its
	// storage config AND the chart version that config was written for, since the
	// directories to clear are derived from both (Manager.ResetStorage →
	// GetStoragePaths). Carrying the requested version here would ask the deployed
	// record for a storage the new version adds and it has never had.
	purgeIns := ins
	purgeIns.Storage = deployed
	if deployedChartVersion != "" {
		purgeIns.ChartVersion = deployedChartVersion
	}

	if ins.PurgeStorage {
		return storagePlan{purgeIns: purgeIns, recreate: true}, nil
	}

	changed, err := storagePathsChanged(deployed, purgeIns.ChartVersion, ins)
	if err != nil {
		// An incomplete deployed record — no base path and a missing individual
		// path — cannot be canonicalized, so there is nothing to compare and no
		// basis for rejecting the operation. Fall back to the requested paths and
		// let the operation proceed rather than failing on path math.
		logx.As().Debug().Err(err).
			Msg("could not compare block node storage paths; proceeding with the requested paths")
		return storagePlan{purgeIns: ins, recreate: false}, nil
	}
	if changed {
		return storagePlan{}, errorx.IllegalArgument.New(
			"storage paths have changed; PVs/PVCs cannot be updated without clearing existing data").
			WithProperty(models.ErrPropertyResolution,
				"re-run with --purge-storage to delete existing PVs/PVCs and recreate them at the new paths")
	}

	// A volume size reaches the cluster only through CreatePersistentVolumes,
	// which only the recreate path above runs. Refuse a size change here rather
	// than carrying it to a successful report against a PVC that kept its
	// capacity.
	resized, err := storageSizesChanged(deployed, ins.Storage)
	if err != nil {
		return storagePlan{}, err
	}
	if resized != "" {
		return storagePlan{}, errorx.IllegalArgument.New(
			"block node storage %s cannot be changed without --purge-storage: PVs/PVCs are not re-rendered",
			resized).
			WithProperty(models.ErrPropertyResolution,
				"re-run with --purge-storage to delete the existing PVs/PVCs and recreate them at the new "+
					"size, or drop the size from the config file to proceed at the deployed one")
	}

	return storagePlan{purgeIns: purgeIns, recreate: false}, nil
}

// preferConfigFile orders the tiers that compete with an explicitly supplied
// --config file, yielding flag > SOLO_PROVISIONER_* > file > deployed release.
//
// resolved is the resolver's answer, which for a deployed release is the value
// read off the cluster. A flag returns resolved untouched because the selectors
// already rank user input first wherever it can win; env and the file are
// returned directly, since for chartRef and chartVersion the selectors rank a
// deployed release ahead of both.
func preferConfigFile(resolved, file, flag, env string) string {
	switch {
	case flag != "":
		return resolved
	case env != "":
		return env
	case file != "":
		return file
	default:
		return resolved
	}
}

// promotesConfigFile reports whether an explicit --config file outranks the
// deployed release for the given action.
//
// uninstall is excluded. It clears the directories named by the effective
// storage and deletes the PVs, without going through planStorage, so a file
// naming a different basePath would point the wipe at a tree the block node
// never used — deleting whatever lives there and leaving the real data behind.
// Redefining where the data lives while tearing the node down has no meaning
// anyway.
//
// reset is included: planStorage gives it the same path guard the other
// provisioning actions have, and its purge always runs at the deployed paths, so
// a file can only move storage the way --purge-storage intends.
func promotesConfigFile(action models.ActionType) bool {
	switch action {
	case models.ActionInstall, models.ActionUpgrade, models.ActionReconfigure, models.ActionReset:
		return true
	default:
		return false
	}
}

// storageSizesChanged returns the config-file name of the first volume whose
// requested size differs from the deployed one, or "" when they all match.
//
// Sizes either side leaves unset are skipped: the reality checker only records a
// size for a volume with a bound PV. The rest are compared as Kubernetes
// quantities, so equivalent spellings (20Gi and 20480Mi) do not read as a change.
func storageSizesChanged(deployed, requested models.BlockNodeStorage) (string, error) {
	for _, size := range []struct {
		name                string
		deployed, requested string
	}{
		{"liveSize", deployed.LiveSize, requested.LiveSize},
		{"archiveSize", deployed.ArchiveSize, requested.ArchiveSize},
		{"logSize", deployed.LogSize, requested.LogSize},
		{"verificationSize", deployed.VerificationSize, requested.VerificationSize},
		{"pluginsSize", deployed.PluginsSize, requested.PluginsSize},
		{"applicationStateSize", deployed.ApplicationStateSize, requested.ApplicationStateSize},
	} {
		if size.deployed == "" || size.requested == "" {
			continue
		}
		deployedQty, err := resource.ParseQuantity(size.deployed)
		if err != nil {
			return "", errorx.IllegalState.Wrap(err,
				"deployed %s is not a valid storage size: %s", size.name, size.deployed)
		}
		requestedQty, err := resource.ParseQuantity(size.requested)
		if err != nil {
			return "", errorx.IllegalArgument.Wrap(err,
				"%s is not a valid storage size: %s", size.name, size.requested)
		}
		if deployedQty.Cmp(requestedQty) != 0 {
			return size.name, nil
		}
	}
	return "", nil
}

// blockNodePrechecks are the guards ahead of install, upgrade and reconfigure: solo-operator must be
// ready when the operator path is on, and the direct-Helm path must not touch an operator-managed block node.
func blockNodePrechecks(ins models.BlockNodeInputs) []automa.Builder {
	if ins.OperatorManaged {
		return steps.OperatorPrechecks(steps.BlockNodeCRDs...)
	}
	return directHelmGuard(ins)
}

// directHelmGuard refuses the direct-Helm path on an operator-managed block node; nothing when operator-managed.
func directHelmGuard(ins models.BlockNodeInputs) []automa.Builder {
	if ins.OperatorManaged {
		return nil
	}
	return []automa.Builder{steps.PrecheckBlockNodeNotOperatorManaged(ins, steps.DefaultCapsuleKubeProvider)}
}
