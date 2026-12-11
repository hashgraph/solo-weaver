// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	cnbll "github.com/hashgraph/solo-weaver/internal/bll/consensus"
	cnkeys "github.com/hashgraph/solo-weaver/internal/consensus/keys"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/hardware"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
)

var installCmd = &cobra.Command{
	Use:   "install",
	Short: "Install a Hedera consensus node",
	Long:  "Deploy a consensus node by creating the required solo-operator CRs (Orbit, config CRs, ConsensusCapsule)",
	RunE: func(cmd *cobra.Command, args []string) error {
		sr, err := common.Setup()
		if err != nil {
			return err
		}

		handler, err := cnbll.NewHandlerFactory(sr.Runtime)
		if err != nil {
			return errx.Decorate(
				errorx.IllegalState.Wrap(err, "failed to initialise consensus-node intent handler"),
				reasons.Internal)
		}

		force, err := common.FlagForce().Value(cmd, args)
		if err != nil {
			return errx.Decorate(
				errorx.IllegalArgument.Wrap(err, "failed to get %s flag", common.FlagForce().Name),
				reasons.Internal)
		}

		// Interactive prompts for any core-identity flags not supplied on the
		// command line. Skipped under --non-interactive / --force / no-TTY, and
		// per-flag when the operator already passed the flag.
		if err := promptForMissingFlags(cmd, force); err != nil {
			return err
		}

		// Reject an empty/whitespace --namespace before building or submitting any
		// CR. Namespace doubles as the Orbit name (OrbitName = Namespace), so an
		// empty value (e.g. an unset $NS env var) would silently target the
		// "default" namespace with an unset orbit. Runs after the interactive
		// prompt so a prompted namespace is still honoured.
		if err := common.ValidateNamespaceFlag(flagNamespace); err != nil {
			return err
		}

		if err := checkNodeAdminKeys(flagDeploymentPkgDir, flagAllowGenesisAdminKey, prompt.ShouldPrompt(force), confirmGenesisAdminKey); err != nil {
			return err
		}

		// The key secret names are resolved later, from the node's labelled secrets
		// (see the install handler), unless --signing-secret, --grpc-tls-secret or
		// --admin-key-secret name them. The account id defaults from the node ID.
		if flagAccountId == "" {
			flagAccountId = models.ConsensusDefaultAccountId(flagNodeId)
		}

		// --profile sizes the host hardware floor when this install has to
		// bootstrap the cluster. It is required (interactive mode prompts for it
		// above; --non-interactive / --force must pass it explicitly), mirroring
		// block node install. When a cluster already exists it is unused, but we
		// require it uniformly for a consistent, predictable contract.
		if flagProfile == "" {
			return errx.Decorate(
				errorx.IllegalArgument.New("profile flag is required"),
				reasons.InvalidArgument,
				fmt.Sprintf("Pass --profile with one of: %v", models.SupportedProfiles()),
				"Interactive runs prompt for it; --non-interactive and --force require it explicitly")
		}
		if flagReconcileTimeout < 0 {
			return errx.Decorate(
				errorx.IllegalArgument.New("--reconcile-timeout must not be negative, got %s", flagReconcileTimeout),
				reasons.InvalidArgument,
				"Pass a duration such as 3m, or 0 to skip the wait")
		}
		if !hardware.IsValidProfile(flagProfile) {
			return errx.Decorate(
				errorx.IllegalArgument.New("unsupported profile: %q", flagProfile),
				reasons.InvalidArgument,
				fmt.Sprintf("Pass one of the supported profiles via --profile: %v", models.SupportedProfiles()))
		}

		skipHardwareChecks, err := common.FlagSkipHardwareChecks().Value(cmd, args)
		if err != nil {
			return errx.Decorate(
				errorx.IllegalArgument.Wrap(err, "failed to get %s flag", common.FlagSkipHardwareChecks().Name),
				reasons.Internal)
		}

		intent := models.Intent{
			Action: models.ActionInstall,
			Target: models.TargetConsensusNode,
		}

		pullSecrets, perr := models.ParsePullSecretSelector(flagImagePullSecret)
		if perr != nil {
			return errx.Decorate(perr, reasons.InvalidArgument,
				"Use a bare NAME to apply one secret to all registries, or HOST=NAME per registry (e.g. ghcr.io=ghcr-creds)")
		}

		registryStrategy, rserr := models.NormalizeRegistrySelectionStrategy(flagRegistryStrategy)
		if rserr != nil {
			return errx.Decorate(rserr, reasons.InvalidArgument,
				"Pass --registry-selection-strategy Random or Sequential (or omit it to use the weaver default, Sequential)")
		}

		startPolicy, sperr := models.NormalizeStartPolicy(flagStartPolicy)
		if sperr != nil {
			return errx.Decorate(sperr, reasons.InvalidArgument,
				"Pass --start-policy Auto (start on pod boot) or Manual (stay stopped until 'consensus node start')")
		}

		volCfg, verr := resolveVolumeConfig()
		if verr != nil {
			return verr
		}
		// In provisioner-daemon (mainnet) mode the upgrade dir must be a hostPath
		// shared with the host solo-provisioner-daemon (it reads <upgrade>/current
		// during the execute phase). Default it to hostPath unless the operator set
		// the upgrade volume's backing explicitly.
		if flagProvisionerDaemon {
			if up := volCfg.Volumes[models.ConsensusVolumeUpgrade]; up.Type == "" {
				up.Type = models.VolumeBackingHostPath
				volCfg.SetVolume(models.ConsensusVolumeUpgrade, up)
			}
		}

		custom := models.ConsensusNodeInputs{
			Namespace:                 flagNamespace,
			ProvisionerDaemonEnabled:  flagProvisionerDaemon,
			NodeId:                    flagNodeId,
			AccountId:                 flagAccountId,
			Weight:                    flagWeight,
			LedgerId:                  flagLedgerId,
			ChainId:                   flagChainId,
			ConsensusImageRepo:        flagImageRepo,
			ConsensusImageTag:         flagImageTag,
			UCImageRepo:               flagUCImageRepo,
			UCImageTag:                flagUCImageTag,
			DeploymentPackageDir:      flagDeploymentPkgDir,
			GrpcTlsSecret:             flagGrpcTlsSecret,
			SigningSecret:             flagSigningSecret,
			AdminKeySecret:            flagAdminKeySecret,
			ImagePullSecrets:          pullSecrets,
			RegistrySelectionStrategy: registryStrategy,
			StartPolicy:               startPolicy,
			Profile:                   flagProfile,
			SkipHardwareChecks:        skipHardwareChecks,
			ContainerName:             flagContainerName,
			JavaHeapMin:               flagJavaHeapMin,
			JavaHeapMax:               flagJavaHeapMax,
			JavaOpts:                  flagJavaOpts,
			CPULimit:                  flagCPULimit,
			CPURequest:                flagCPURequest,
			MemoryLimit:               flagMemoryLimit,
			MemoryRequest:             flagMemoryRequest,
			Volumes:                   volCfg,
			ExpandPVCs:                flagExpandPVCs,
			RecreatePVCs:              flagRecreatePVCs,
			HostPathUID:               flagHostPathUID,
			HostPathGID:               flagHostPathGID,
			ReconcileTimeout:          flagReconcileTimeout,
		}

		logx.As().Info().
			Int64("nodeId", custom.NodeId).
			Str("namespace", custom.Namespace).
			Msg("Installing consensus node")

		var report *automa.Report
		runner := installRunner{
			canConfirm:   prompt.CanConfirm,
			shouldPrompt: prompt.ShouldPrompt,
			confirm:      prompt.RunConfirm,
			preview: func(c models.ConsensusNodeInputs) (pvcplan.Preview, error) {
				ctx, cancel := context.WithTimeout(cmd.Context(), pvcLookupTimeout)
				defer cancel()
				return pvcplan.LoadPreview(ctx, pvcLookupInputs(c), pvcplan.DefaultProvider)
			},
			run: func(inputs models.UserInputs[models.ConsensusNodeInputs]) error {
				ac, err := handler.ForAction(intent.Action)
				if err != nil {
					return err
				}
				return common.RunWorkflow(cmd.Context(), func() (*automa.Report, error) {
					r, herr := ac.HandleIntent(cmd.Context(), intent, inputs)
					report = r
					return r, herr
				})
			},
		}
		if err := runner.install(force, custom); err != nil {
			return err
		}

		logx.As().Info().
			Int64("nodeId", custom.NodeId).
			Msg("Successfully installed consensus node")

		// The status step's hint is transient in the TUI, so print the next steps here.
		printConsensusInstallNextSteps(cmd, flagNamespace, flagNodeId, nodeHeldStopped(startPolicy, report), flagDeploymentPkgDir)

		return nil
	},
}

func init() {
	installCmd.Flags().StringVar(&flagAccountId, "account-id", "", "Node account ID (e.g. 0.0.3); defaults to 0.0.(3 + node-id)")
	installCmd.Flags().IntVar(&flagWeight, "weight", models.ConsensusDefaultWeight, "Consensus weight for this node")
	installCmd.Flags().StringVar(&flagLedgerId, "ledger-id", "", "Ledger ID of the network: 0x00 (mainnet), 0x01 (local/dev), or the 64-character genesis address-book hash on TSS networks — extracted from deployment package if not set")
	installCmd.Flags().StringVar(&flagChainId, "chain-id", "", "Decimal EVM chain ID (e.g. 295 for mainnet, 298 for local/dev) — extracted from deployment package if not set")
	installCmd.Flags().StringVar(&flagImageRepo, "image-repo", "", "Consensus node container image repository — extracted from deployment package if not set")
	installCmd.Flags().StringVar(&flagImageTag, "image-tag", "", "Consensus node container image tag — extracted from deployment package if not set")
	installCmd.Flags().StringVar(&flagUCImageRepo, "uc-image-repo", models.ConsensusDefaultUCImageRepo, "UC (Update Coordinator) sidecar image repository (the operator's own image; no operator default)")
	installCmd.Flags().StringVar(&flagUCImageTag, "uc-image-tag", models.ConsensusDefaultUCImageTag, "UC sidecar image tag (tracks the solo-operator version)")
	installCmd.Flags().StringVar(&flagDeploymentPkgDir, "deployment-package-dir", "", "Path to extracted HIP-1494 deployment package — config files at well-known paths override embedded defaults")
	installCmd.Flags().StringVar(&flagGrpcTlsSecret, "grpc-tls-secret", "", "Name of K8s Secret containing gRPC TLS key/cert (keys: hedera.key, hedera.crt)")
	installCmd.Flags().StringVar(&flagAdminKeySecret, "admin-key-secret", "", "Name of K8s Secret containing the node admin public key (key: admin.pub); defaults to node<N>-admin-pubkey when that Secret exists")
	installCmd.Flags().StringVar(&flagSigningSecret, "signing-secret", "", "Name of K8s Secret containing gossip signing key/cert (keys: s-private.pem, s-public.pem)")
	installCmd.Flags().StringArrayVar(&flagImagePullSecret, "image-pull-secret", []string{models.ConsensusDefaultImagePullSecret}, "Map a docker-registry Secret to a registry for pulling private consensus/UC images. Repeatable. Bare NAME applies to all registries (default private-registry-creds); keyed HOST=NAME overrides one registry host (e.g. ghcr.io=ghcr-creds). Empty (\"\") disables (public images). Registries come from the deployment manifest; each Secret must already exist in the namespace")
	installCmd.Flags().StringVar(&flagRegistryStrategy, "registry-selection-strategy", "", "Order the operator probes candidate registries for a multi-registry image: Random or Sequential. Empty uses the weaver default (Sequential — manifest primary first, deterministic failover). Pass Random to spread probe traffic. Applies only when the manifest yields multiple registries")
	installCmd.Flags().StringVar(&flagStartPolicy, "start-policy", "", "When the consensus process starts: Auto (on pod boot) or Manual (stays stopped until 'consensus node start'). Empty keeps the current policy of an installed node, or uses Auto for a new node")

	// Consensus-node container sizing + JVM tuning. Defaults are a working baseline;
	// the explicit Java heap is required or the node stalls on startup.
	installCmd.Flags().StringVar(&flagContainerName, "container-name", models.ConsensusDefaultContainerName, "Consensus-node container name")
	installCmd.Flags().StringVar(&flagJavaHeapMin, "java-heap-min", models.ConsensusDefaultJavaHeapMin, "JVM minimum heap (-Xms) for the consensus node")
	installCmd.Flags().StringVar(&flagJavaHeapMax, "java-heap-max", models.ConsensusDefaultJavaHeapMax, "JVM maximum heap (-Xmx) for the consensus node")
	installCmd.Flags().StringVar(&flagJavaOpts, "java-opts", models.ConsensusDefaultJavaOpts, "Additional JVM options for the consensus node")
	installCmd.Flags().StringVar(&flagCPULimit, "cpu-limit", models.ConsensusDefaultCPULimit, "Consensus-node CPU limit (Kubernetes quantity, e.g. 2)")
	installCmd.Flags().StringVar(&flagCPURequest, "cpu-request", models.ConsensusDefaultCPURequest, "Consensus-node CPU request (e.g. 250m)")
	installCmd.Flags().StringVar(&flagMemoryLimit, "memory-limit", models.ConsensusDefaultMemoryLimit, "Consensus-node memory limit (e.g. 5Gi)")
	installCmd.Flags().StringVar(&flagMemoryRequest, "memory-request", models.ConsensusDefaultMemoryRequest, "Consensus-node memory request (e.g. 1Gi)")
	installCmd.Flags().BoolVar(&flagProvisionerDaemon, "provisioner-daemon", false, "Deploy the Orbit in mainnet mode: the UC sidecar defers the execute phase to a host-level solo-provisioner-daemon (Orbit.spec.consensus.provisionerDaemonEnabled). Default false = cluster-only (the in-pod UC runs execute)")

	// Volume backing. Each data volume (upgrade/logs/stats/saved/state/blocks/records/
	// events) can be emptyDir, hostPath, or a PVC. --default-* set fallbacks; --volume
	// overrides one volume; --volumes-file supplies the same as YAML (flags win).
	installCmd.Flags().StringVar(&flagDefaultVolumeType, "default-volume-type", "", "Default backing for all data volumes: emptydir|hostpath|pvc (empty = emptydir)")
	installCmd.Flags().StringVar(&flagDefaultPVCSize, "default-pvc-size", "", "Default PVC size for pvc-backed volumes when size= is omitted (empty = per-volume default)")
	installCmd.Flags().StringVar(&flagDefaultPVCStorageClass, "default-pvc-storage-class", "", "Default StorageClass for pvc-backed volumes (empty = cluster default)")
	installCmd.Flags().StringVar(&flagDefaultPVCAccessMode, "default-pvc-access-mode", "", "Default access mode for pvc-backed volumes: ReadWriteOnce|ReadWriteOncePod (empty = ReadWriteOnce). A consensus node is a single writer; ReadWriteMany/ReadOnlyMany are rejected")
	installCmd.Flags().StringArrayVar(&flagVolumes, "volume", nil, "Per-volume backing override, repeatable: name=<vol>[,type=,path=,size=,storageClass=,accessMode=] (e.g. name=saved,size=500Gi,storageClass=fast-ssd)")
	installCmd.Flags().StringVar(&flagVolumesFile, "volumes-file", "", "YAML file of volume backings (defaults: + volumes:). CLI flags override the file")
	installCmd.Flags().BoolVar(&flagExpandPVCs, "expand-pvcs", false, "Grow a kept PVC that is smaller than the requested size; size must be the only difference, the PVC must be Bound and its StorageClass must allow volume expansion. A PVC that solo-operator did not create for this node needs --force. The data is kept")
	installCmd.Flags().BoolVar(&flagRecreatePVCs, "recreate-pvcs", false, "Delete each kept PVC that differs from the requested volume settings (the operator then creates it again) or that this install will not mount (emptydir/hostpath). DELETES THE DATA in those PVCs. The node must be uninstalled. A PVC that solo-operator did not create for this node needs --force. Asks for confirmation; without a prompt (--non-interactive, --output=json or no terminal), needs --force")
	// hostPath dirs are chowned to the canonical hedera user/group (pkg/config, the
	// single source of "2000"). Hedera*Id() are strings; parse to int for IntVar (the
	// value is the trusted "2000" constant, so the error can't fire).
	hederaUID, _ := strconv.Atoi(config.HederaUserId())
	hederaGID, _ := strconv.Atoi(config.HederaGroupId())
	installCmd.Flags().IntVar(&flagHostPathUID, "hostpath-uid", hederaUID, "Owner UID for hostPath volume dirs (the hedera user the pod runs as)")
	installCmd.Flags().IntVar(&flagHostPathGID, "hostpath-gid", hederaGID, "Owner GID for hostPath volume dirs (the hedera group the pod runs as)")

	// flagProfile is a binding target for Cobra; install reads it after the prompts.
	common.FlagProfile().SetVarP(installCmd, &flagProfile, false)
	installCmd.Flags().DurationVar(&flagReconcileTimeout, "reconcile-timeout", steps.DefaultCapsuleReconcileTimeout, "How long to wait for the solo-operator to reconcile the ConsensusCapsule (read its new spec). The install fails after this time; it does not wait for the node to run. 0 skips the wait")
	installCmd.Flags().BoolVar(&flagAllowGenesisAdminKey, "allow-genesis-admin-key", false, "Install even when the deployment package has no data/config/node-admin-keys.json; the node then uses the genesis key as its admin key (local dev/test only)")
}

// resolveVolumeConfig builds the merged volume configuration: the --volumes-file
// (if any) is loaded first, then CLI flags override it — global --default-* over the
// file's defaults, and each --volume over the file's per-volume entry. It fails fast
// if any volume cannot resolve (e.g. a key that doesn't apply to its backing).
func resolveVolumeConfig() (models.ConsensusVolumeConfig, error) {
	var cfg models.ConsensusVolumeConfig
	if flagVolumesFile != "" {
		data, err := os.ReadFile(flagVolumesFile)
		if err != nil {
			return cfg, errx.Decorate(
				errorx.ExternalError.Wrap(err, "read volumes file %s", flagVolumesFile),
				reasons.FileMissing,
				"Check the --volumes-file path exists and is readable")
		}
		cfg, err = models.LoadVolumeConfigYAML(data)
		if err != nil {
			return cfg, errx.Decorate(err, reasons.InvalidArgument,
				"Fix the --volumes-file YAML (defaults: and volumes: blocks)")
		}
	}
	// Global defaults: CLI overrides the file.
	if flagDefaultVolumeType != "" {
		if !models.IsValidVolumeBacking(flagDefaultVolumeType) {
			return cfg, errx.Decorate(
				errorx.IllegalArgument.New("invalid --default-volume-type %q (allowed: emptydir, hostpath, pvc)", flagDefaultVolumeType),
				reasons.InvalidArgument, "Use emptydir, hostpath, or pvc")
		}
		cfg.Defaults.Type = flagDefaultVolumeType
	}
	if flagDefaultPVCSize != "" {
		cfg.Defaults.PVCSize = flagDefaultPVCSize
	}
	if flagDefaultPVCStorageClass != "" {
		cfg.Defaults.StorageClass = flagDefaultPVCStorageClass
	}
	if flagDefaultPVCAccessMode != "" {
		cfg.Defaults.AccessMode = flagDefaultPVCAccessMode
	}
	// Per-volume overrides (highest precedence).
	for _, arg := range flagVolumes {
		name, spec, err := models.ParseVolumeArg(arg)
		if err != nil {
			return cfg, errx.Decorate(err, reasons.InvalidArgument, "Fix the --volume argument")
		}
		cfg.SetVolume(name, spec)
	}
	// Fail fast on any volume that cannot resolve (invalid key/backing combination).
	for _, name := range models.ConsensusVolumeNames() {
		if _, err := cfg.EffectiveSpec(name); err != nil {
			return cfg, errx.Decorate(err, reasons.InvalidArgument, "Fix the volume configuration")
		}
	}
	return cfg, nil
}

// nodeAdminKeysPath is where a deployment package sets each genesis node's admin
// key. Without it, consensus node v0.74.2+ uses the genesis key as admin key.
var nodeAdminKeysPath = cnkeys.NodeAdminKeysPath

// checkNodeAdminKeys requires node-admin-keys.json in the deployment package. When
// it is missing, it continues only if allow is set or the operator confirms.
// The admin key cannot be changed after genesis yet (NodeUpdate needs a freeze upgrade).
func checkNodeAdminKeys(pkgDir string, allow, interactive bool, confirm func() (bool, error)) error {
	pkgDir = strings.TrimSpace(pkgDir)
	if pkgDir == "" {
		return nil
	}
	path := filepath.Join(pkgDir, nodeAdminKeysPath)
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
			return nil
		}
	}

	if !allow {
		if !interactive {
			return errx.Decorate(
				errorx.IllegalState.New("deployment package has no %s", nodeAdminKeysPath),
				reasons.FileMissing,
				fmt.Sprintf("Add %s with the node admin public keys (Ed25519) to the deployment package", path),
				"For local dev/test only, pass --allow-genesis-admin-key to use the genesis key as the admin key")
		}
		ok, err := confirm()
		if err != nil {
			return err
		}
		if !ok {
			return errorx.IllegalState.New("aborted: consensus node not installed")
		}
	}

	logx.As().Warn().Str("path", path).
		Msg("node-admin-keys.json is missing; the node will use the genesis key as its admin key (local dev/test only)")
	return nil
}

// pvcLookupTimeout bounds the PVC lookup before the PVC prompts.
const pvcLookupTimeout = 15 * time.Second

// pvcLookupInputs returns the inputs for the PVC lookup, with the OrbitName that the
// install handler also sets.
func pvcLookupInputs(custom models.ConsensusNodeInputs) models.ConsensusNodeInputs {
	custom.OrbitName = models.ConsensusOrbitName(custom.Namespace)
	return custom
}

// pvcPromptGates says which PVC prompts can run.
type pvcPromptGates struct {
	recreate, force, canConfirm, shouldPrompt bool
	nodeId                                    int64
	namespace                                 string
}

// askRecreate: --force is the consent, so the delete prompt does not run.
func (g pvcPromptGates) askRecreate() bool { return g.recreate && !g.force && g.canConfirm }

// checkPVCPrompts does one PVC lookup and runs the PVC prompts. It returns the PVCs that
// the user confirmed to delete and the PVCs the user accepted to leave unmounted.
// #1360, #1471: without a prompt, the precheck step stops instead.
func checkPVCPrompts(g pvcPromptGates, find func() (pvcplan.Preview, error),
	confirm func(title, description string, defaultValue bool) (bool, error)) (confirmed, accepted []models.ConsensusPVCRef, err error) {
	if !g.askRecreate() && !g.shouldPrompt {
		return nil, nil, nil
	}
	preview, err := find()
	if err != nil {
		// #1473: a delete prompt that cannot name the PVCs, or that names a plan that cannot run, is not asked.
		if g.askRecreate() {
			return nil, nil, err
		}
		logx.As().Debug().Err(err).Msg("Skipping the unmounted PVC prompt: the PVC lookup failed")
		return nil, nil, nil
	}
	if g.askRecreate() {
		if confirmed, err = checkRecreatePVCs(g.nodeId, g.namespace, preview, confirm); err != nil {
			return nil, nil, err
		}
	}
	if g.shouldPrompt {
		if accepted, err = checkUnmountedPVCs(g.nodeId, preview, confirm); err != nil {
			return nil, nil, err
		}
	}
	return confirmed, accepted, nil
}

// installRunner holds the prompt, PVC lookup and workflow functions of install. Tests replace them.
type installRunner struct {
	canConfirm   func() bool
	shouldPrompt func(force bool) bool
	confirm      func(title, description string, defaultValue bool) (bool, error)
	preview      func(custom models.ConsensusNodeInputs) (pvcplan.Preview, error)
	run          func(inputs models.UserInputs[models.ConsensusNodeInputs]) error
}

// install runs the PVC prompts and then the workflow. The inputs carry --force,
// --non-interactive and the prompt answers, which the PVC steps read.
func (r installRunner) install(force bool, custom models.ConsensusNodeInputs) error {
	// The PVC prompts run before the TUI starts. The steps delete only the PVCs confirmed here.
	g := pvcPromptGates{
		recreate:     custom.RecreatePVCs,
		force:        force,
		canConfirm:   r.canConfirm(),
		shouldPrompt: r.shouldPrompt(force),
		nodeId:       custom.NodeId,
		namespace:    custom.Namespace,
	}
	confirmed, accepted, err := checkPVCPrompts(g, func() (pvcplan.Preview, error) { return r.preview(custom) }, r.confirm)
	if err != nil {
		return err
	}
	custom.ConfirmedPVCRemovals = confirmed
	custom.AcceptedUnmountedPVCs = accepted
	return r.run(models.UserInputs[models.ConsensusNodeInputs]{
		Common: models.CommonInputs{
			NodeType:         models.NodeTypeConsensus,
			Force:            force,
			NonInteractive:   ui.NonInteractive,
			ExecutionOptions: *workflows.DefaultWorkflowExecutionOptions(),
		},
		Custom: custom,
	})
}

// checkRecreatePVCs asks the user to confirm the PVCs that --recreate-pvcs deletes.
// It returns the confirmed PVCs; the steps delete no other PVC.
func checkRecreatePVCs(nodeId int64, namespace string, preview pvcplan.Preview,
	confirm func(title, description string, defaultValue bool) (bool, error)) ([]models.ConsensusPVCRef, error) {
	if len(preview.Remove) == 0 {
		return nil, nil
	}
	ok, err := confirm(
		fmt.Sprintf("Delete kept PVCs of consensus node %d in namespace %s?", nodeId, namespace),
		"--recreate-pvcs deletes these PVCs and their data: "+strings.Join(preview.RemoveLines, ", ")+
			". PVCs that match the requested volume settings are kept.",
		false)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errx.Decorate(
			errorx.RejectedOperation.New("aborted: --recreate-pvcs was not confirmed"),
			reasons.PreconditionNotMet,
			"Run install again without --recreate-pvcs to keep the PVCs")
	}
	return preview.Remove, nil
}

// checkUnmountedPVCs asks the user to confirm an install that does not mount kept PVCs
// with data. It returns the accepted PVCs.
func checkUnmountedPVCs(nodeId int64, preview pvcplan.Preview,
	confirm func(title, description string, defaultValue bool) (bool, error)) ([]models.ConsensusPVCRef, error) {
	if len(preview.Unmounted) == 0 {
		return nil, nil
	}
	ok, err := confirm(
		fmt.Sprintf("Install consensus node %d without the data in its kept PVCs?", nodeId),
		"Existing PVCs hold data that this install will not mount: "+strings.Join(preview.UnmountedLines, "; ")+
			". The PVCs and their data are kept. Choose No to stop and keep the data.",
		false)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errx.Decorate(
			errorx.RejectedOperation.New("aborted: consensus node %d not installed, because it would not mount its kept PVCs", nodeId),
			reasons.PreconditionNotMet,
			"To keep the data, back the volumes with their PVCs again: "+preview.Keep,
			"Pass --recreate-pvcs to delete these PVCs (this deletes their data)")
	}
	return preview.Unmounted, nil
}

func confirmGenesisAdminKey() (bool, error) {
	return prompt.RunConfirm(
		"Use the genesis key as the node admin key?",
		"The deployment package has no "+nodeAdminKeysPath+", so the node gets the genesis key as its admin key. "+
			"The admin key cannot be changed after genesis yet. Use this for local dev/test only.",
		false)
}

// nodeHeldStopped tells if the node stays stopped until 'consensus node start'.
// It uses the live capsule that the status step read; if that read failed, it uses --start-policy.
func nodeHeldStopped(startPolicy string, report *automa.Report) bool {
	if held, ok := statusStepHeldStopped(report); ok {
		return held
	}
	return startPolicy == models.StartPolicyManual
}

func statusStepHeldStopped(r *automa.Report) (bool, bool) {
	if r == nil {
		return false, false
	}
	if r.Id == steps.ReportCapsuleStatusStepId {
		v, ok := r.Metadata["heldStopped"]
		return v == "true", ok
	}
	for _, sr := range r.StepReports {
		if held, ok := statusStepHeldStopped(sr); ok {
			return held, true
		}
	}
	return false, false
}

// printConsensusInstallNextSteps writes the post-install guidance to stdout after
// the workflow TUI has closed and restored the terminal, so it persists in the
// scrollback (unlike a transient step-detail line).
func printConsensusInstallNextSteps(cmd *cobra.Command, namespace string, nodeId int64, heldStopped bool, pkgDir string) {
	// --experimental is required: the consensus group is gated, and under sudo the
	// SOLO_PROVISIONER_ENABLE_CONSENSUS_NODE_OPERATOR_MANAGED env var is dropped, so the flag is the
	// reliable opt-in for a copy-pasted command.
	base := fmt.Sprintf("sudo solo-provisioner consensus network genesis --experimental --namespace %s", namespace)
	pkg := strings.TrimSpace(pkgDir)
	if pkg == "" {
		pkg = "<deployment-package-dir>"
	}

	cmd.Println()
	cmd.Println("Next steps:")
	cmd.Println("  1. Generate the network genesis so the node(s) can leave genesis-init and start.")
	cmd.Println("     Choose one:")
	cmd.Println("     a) Discovery (recommended for a fresh in-cluster network — operator writes cluster-DNS endpoints):")
	cmd.Printf("          %s\n", base)
	if strings.TrimSpace(pkgDir) != "" {
		cmd.Println("        Needs nodes.gossipFqdnRestricted=false in the package's data/config/application.properties.")
	}
	cmd.Println("     b) From a deployment package (mainnet/testnet/... — its genesis-network.json is applied verbatim):")
	cmd.Printf("          %s --deployment-package-dir %s\n", base, pkg)
	cmd.Println("     c) From a custom genesis file:")
	cmd.Printf("          %s --genesis-file <path/to/genesis-network.json>\n", base)
	step := 2
	if heldStopped {
		cmd.Println("  2. Start the node (it stays stopped until you do):")
		cmd.Printf("       sudo solo-provisioner consensus node start --experimental --namespace %s --node-id %d\n", namespace, nodeId)
		step = 3
	}
	cmd.Printf("  %d. Watch the node come up:\n", step)
	cmd.Printf("       kubectl -n %s get consensuscapsules\n", namespace)
}

// promptForMissingFlags presents an interactive wizard for the core consensus
// install flags the operator did not supply. It is a no-op under
// --non-interactive / --force / non-TTY (prompt.ShouldPrompt) and per-flag when
// the flag was already set on the command line, so scripted runs are unaffected.
func promptForMissingFlags(cmd *cobra.Command, force bool) error {
	if !prompt.ShouldPrompt(force) {
		return nil
	}

	cv := prompt.NewChosenValues()
	w := prompt.NewWizard()

	// node-id is an int64 flag; prompt into a string, then parse it back below.
	nodeIdStr := strconv.FormatInt(flagNodeId, 10)

	prompt.AddSelectPrompts(w, cmd, prompt.ConsensusNodeSelectPrompts(&flagProfile), cv)
	prompt.AddInputPrompts(w, cmd,
		prompt.ConsensusNodeInputPrompts(&flagNamespace, &nodeIdStr, &flagAccountId, &flagDeploymentPkgDir), cv)

	if err := w.Run(); err != nil {
		return err
	}

	// Parse the (possibly prompted) node ID back into the int64 flag var. The
	// prompt validator guarantees a non-negative integer; parse defensively so a
	// skipped prompt (unchanged string) round-trips cleanly.
	if n, perr := strconv.ParseInt(strings.TrimSpace(nodeIdStr), 10, 64); perr == nil {
		flagNodeId = n
	}

	// Without a deployment package, the image/ledger identity it would supply must
	// come from flags — so prompt for whatever the operator did not pass on the CLI
	// rather than dead-ending later with "image-repo/image-tag could not be resolved".
	if strings.TrimSpace(flagDeploymentPkgDir) == "" {
		w2 := prompt.NewWizard()
		prompt.AddInputPrompts(w2, cmd,
			prompt.ConsensusNodeIdentityInputPrompts(&flagImageRepo, &flagImageTag, &flagLedgerId, &flagChainId), cv)
		if err := w2.Run(); err != nil {
			return err
		}
	}

	cv.Print("Selected values:")
	return nil
}
