// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"path/filepath"

	"github.com/automa-saga/automa"
	daemon "github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/network/policy"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	rbacv1 "k8s.io/api/rbac/v1"
)

// buildComponentSpecs constructs the slice of DaemonComponentSpec for all
// K8s-dependent components that are enabled in cfg. Host-only components
// (those that need no K8s RBAC or kubeconfig) are excluded.
//
// Adding a new K8s-dependent component (e.g. block-node) requires only a new
// branch here — no changes to the step implementations are needed.
func buildComponentSpecs(cfg daemon.DaemonConfig, paths models.WeaverPaths) []steps.DaemonComponentSpec {
	var specs []steps.DaemonComponentSpec

	if cn := cfg.Components.ConsensusNode; cn != nil && cn.Enabled {
		specs = append(specs, steps.DaemonComponentSpec{
			ShortName:      "cn",
			Namespace:      cn.Orbit,
			KubeconfigPath: paths.DaemonCNKubeconfigPath,
			PolicyRules: []rbacv1.PolicyRule{
				{
					// Watch NetworkUpgradeExecute CRs for the ReadyForProvisionerDaemon
					// trigger and read them during the handshake.
					APIGroups: []string{kube.SoloOperatorGroup},
					Resources: []string{"networkupgradeexecutes"},
					Verbs:     []string{"get", "list", "watch"},
				},
				{
					// Write the handshake: the DaemonResult/ConfigCRsApplied conditions
					// and the daemon-owned PendingInfraUpgrade/PendingNodeUpgrade phase
					// transitions (status subresource, merge patch).
					APIGroups: []string{kube.SoloOperatorGroup},
					Resources: []string{"networkupgradeexecutes/status"},
					Verbs:     []string{"patch"},
				},
				{
					// Create the per-operation ConsensusConfig CRs from the upgrade
					// package and read them back while waiting for Valid=True. Create +
					// get only: the operator, not the daemon, reconciles and mutates them.
					APIGroups: []string{kube.SoloOperatorGroup},
					Resources: []string{
						"log4j2configs",
						"nodesettings",
						"applicationproperties",
						"applicationoverrideproperties",
						"bootstrapproperties",
						"nodepropertiesconfigs",
						"throttlesconfigs",
						"feeschedules",
						"simplefeesschedules",
						"apipermissionproperties",
						"blocknodesconfigs",
					},
					Verbs: []string{"create", "get"},
				},
			},
		})
	}

	// block_node: only the traffic-shaper monitor touches the K8s API, so RBAC is
	// provisioned only when that monitor is enabled. The daemon's pod-lifecycle
	// watcher lists/watches BN pods (pods: get/list/watch) and the veth resolver
	// execs into a pod to read eth0's iflink (pods/exec: create). The statusz poll
	// loop talks HTTP + `sudo network policy set`, so it needs no API access.
	if bn := cfg.Components.BlockNode; bn != nil && bn.Enabled && bn.Monitors.TrafficShaper {
		specs = append(specs, steps.DaemonComponentSpec{
			ShortName:      "bn",
			Namespace:      bn.Orbit,
			KubeconfigPath: paths.DaemonBNKubeconfigPath,
			PolicyRules: []rbacv1.PolicyRule{
				{
					APIGroups: []string{""},
					Resources: []string{"pods"},
					Verbs:     []string{"get", "list", "watch"},
				},
				{
					APIGroups: []string{""},
					Resources: []string{"pods/exec"},
					Verbs:     []string{"create"},
				},
			},
		})
	}

	return specs
}

// loadComponentSpecs reads daemon.yaml from paths and rebuilds the component
// spec slice. Used by uninstall which must derive specs from the on-disk config
// rather than a caller-supplied config.
func loadComponentSpecs(paths models.WeaverPaths) ([]steps.DaemonComponentSpec, error) {
	cfg, err := daemon.LoadDaemonConfig(paths.DaemonConfigPath)
	if err != nil {
		return nil, err
	}
	return buildComponentSpecs(cfg, paths), nil
}

// daemonExtraReadWritePaths returns the set of host paths that must be added to
// the service unit's ReadWritePaths beyond /opt/solo. Each component appends its
// own data root only when that component is enabled — the paths must exist before
// systemd sets up the mount namespace or the service fails with status=226/NAMESPACE.
func daemonExtraReadWritePaths(cfg daemon.DaemonConfig) []string {
	var paths []string
	if cn := cfg.Components.ConsensusNode; cn != nil && cn.Enabled {
		paths = append(paths, "/opt/hgcapp")
	}
	if bn := cfg.Components.BlockNode; bn != nil && bn.Enabled && bn.Monitors.TrafficShaper {
		// The traffic-shaper monitor's sudo'd children rewrite
		// network-weaver-workload-policy.nft to persist statusz-derived set
		// membership, so it survives a reboot. Those children inherit this
		// unit's ProtectSystem=strict namespace, which is read-only everywhere
		// not listed here — the write fails with "read-only file system" even on
		// a host whose / is mounted rw.
		//
		// systemd has no per-file granularity, so this also grants write access
		// to the operator-owned host firewall artifact and the policy registry
		// in the same directory. That widening is deliberate, so the condition is
		// kept exactly as narrow as the writer's: the monitor that performs the
		// write is itself gated on Monitors.TrafficShaper (see
		// blocknode.NewComponent), so granting on Enabled alone would widen the
		// sandbox on nodes where nothing can ever write there.
		paths = append(paths, filepath.Dir(policy.WeaverNftPath))
	}
	return paths
}

// NewDaemonServiceInstallWorkflow provisions the full daemon stack. The step
// list is built dynamically from cfg so that only the preflight and RBAC steps
// relevant to the enabled components are included:
//
//  1. Check root privileges                           (always)
//  2. Install the daemon binary                       (always)
//  3. Ensure hedera user/group exists; add weaver     (always)
//     Make the CN upgrade dir hedera-group writable   (consensus_node enabled)
//  4. Check K8s cluster is reachable                  (any K8s-dependent component)
//  5. Create RBAC resources for all K8s components    (any K8s-dependent component)
//  6. Write per-component kubeconfigs                 (any K8s-dependent component)
//  7. Install + enable + start systemd service unit   (always)
//  8. Add invoking operator (SUDO_USER) to weaver group (always)
//  9. Check the daemon answers and runs every component
//     in cfg.ExpectedComponents()                     (always)
//
// The caller is responsible for ensuring daemon.yaml exists at
// paths.DaemonConfigPath before calling this function.
func NewDaemonServiceInstallWorkflow(cfg daemon.DaemonConfig, daemonSrc steps.DaemonBinarySource) (*automa.WorkflowBuilder, error) {
	if err := cfg.Validate(); err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "invalid daemon config")
	}

	paths := models.Paths()
	componentSpecs := buildComponentSpecs(cfg, paths)

	wfSteps := []automa.Builder{
		CheckPrivilegesStep(),
		steps.InstallDaemonBinaryStep(daemonSrc, paths),
		steps.EnsureHederaOwnerStep(),
	}

	if cn := cfg.Components.ConsensusNode; cn != nil && cn.Enabled {
		wfSteps = append(wfSteps, steps.EnsureConsensusUpgradeDirStep(cn.EffectiveUpgradeDir()))
	}

	// K8s-dependent components: cluster reachability + RBAC + kubeconfigs.
	if len(componentSpecs) > 0 {
		wfSteps = append(wfSteps,
			steps.CheckClusterStep(),
			steps.CreateDaemonRBACStep(componentSpecs),
			steps.WriteDaemonKubeconfigStep(componentSpecs),
		)
	}

	wfSteps = append(wfSteps,
		steps.InstallDaemonServiceStep(paths, daemonExtraReadWritePaths(cfg)),
		//steps.AddOperatorToWeaverGroupStep(),
		steps.CheckDaemonServiceStep(paths, paths.DaemonSockPath),
		steps.RequireDaemonComponentsStep(paths.DaemonSockPath, cfg.ExpectedComponents()...),
	)

	return automa.NewWorkflowBuilder().WithId("daemon-service-install-workflow").Steps(wfSteps...), nil
}

// NewDaemonServiceUninstallWorkflow tears down the daemon stack in reverse:
//  1. Check root privileges
//  2. Stop + disable + remove systemd service unit
//  3. Remove the daemon binary from paths.BinDir
//  4. Remove per-component kubeconfig files
//  5. Remove daemon.yaml so a fresh install with different --components starts clean
//  6. Delete per-component RBAC resources (CRB + CR + Secret + SA)
func NewDaemonServiceUninstallWorkflow() (*automa.WorkflowBuilder, error) {
	paths := models.Paths()
	componentSpecs, err := loadComponentSpecs(paths)
	if err != nil {
		return nil, err
	}
	return automa.NewWorkflowBuilder().WithId("daemon-service-uninstall-workflow").Steps(
		CheckPrivilegesStep(),
		steps.RemoveDaemonServiceStep(paths),
		steps.RemoveDaemonBinaryStep(paths),
		steps.RemoveDaemonKubeconfigStep(componentSpecs),
		steps.RemoveDaemonConfigStep(paths),
		steps.DeleteDaemonRBACStep(componentSpecs),
	), nil
}

// NewDaemonServiceStartWorkflow starts the daemon service and verifies health.
func NewDaemonServiceStartWorkflow() *automa.WorkflowBuilder {
	paths := models.Paths()
	return automa.NewWorkflowBuilder().WithId("daemon-service-start-workflow").Steps(
		CheckPrivilegesStep(),
		steps.StartDaemonServiceStep(),
		steps.CheckDaemonServiceStep(paths, paths.DaemonSockPath),
	)
}

// NewDaemonServiceStopWorkflow stops the daemon service.
func NewDaemonServiceStopWorkflow() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId("daemon-service-stop-workflow").Steps(
		CheckPrivilegesStep(),
		steps.StopDaemonServiceStep(),
	)
}

// NewDaemonServiceCheckWorkflow checks the health of the daemon installation:
// sandbox unit file, system symlink, service enabled/running, binary, sudoers entry,
// and Unix socket health.
func NewDaemonServiceCheckWorkflow() *automa.WorkflowBuilder {
	paths := models.Paths()
	return automa.NewWorkflowBuilder().WithId("daemon-service-check-workflow").Steps(
		CheckPrivilegesStep(),
		steps.CheckDaemonServiceStep(paths, paths.DaemonSockPath),
	)
}
