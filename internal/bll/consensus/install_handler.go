// SPDX-License-Identifier: Apache-2.0

package consensus

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/bll"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	htime "helm.sh/helm/v3/pkg/time"
)

// InstallHandler handles the ActionInstall intent for a consensus node.
type InstallHandler struct {
	bll.BaseHandler[models.ConsensusNodeInputs]
	runtime *rsl.ConsensusNodeRuntimeResolver
}

// PrepareEffectiveInputs resolves the winning value for each field from the
// available sources (Reality > State > UserInput > Config > Default).
func (h *InstallHandler) PrepareEffectiveInputs(
	intent models.Intent,
	inputs models.UserInputs[models.ConsensusNodeInputs],
) (*models.UserInputs[models.ConsensusNodeInputs], error) {
	l := logx.As()

	// Orbit-qualified key for the local state/reality maps so the same nodeId in
	// different orbits does not collide (see models.ConsensusNodeStateKey).
	stateKey := models.ConsensusNodeStateKey(inputs.Custom.Namespace, inputs.Custom.NodeId)

	// Seed sources: user inputs, deployment package, and per-node state/reality.
	// State comes from persisted state.yaml; Reality from the cluster (post-RefreshState).
	h.runtime.WithUserInputs(inputs.Custom)
	h.runtime.WithDeploymentPackage(inputs.Custom.DeploymentPackageDir, inputs.Custom.NodeId)

	persisted := h.runtime.PersistedNodes()
	if ps, ok := persisted[stateKey]; ok {
		h.runtime.SetStateForNode(stateKey, ps)
	}

	realityNodes, err := h.runtime.CurrentState()
	if err != nil {
		return nil, errx.Decorate(
			errorx.IllegalState.Wrap(err, "failed to read current consensus node state"),
			reasons.PreconditionNotMet,
			"Verify the cluster is reachable (kubectl get nodes) and the solo-operator CRDs are installed")
	}
	if rs, ok := realityNodes[stateKey]; ok {
		h.runtime.SetRealityForNode(stateKey, rs)
	}

	// Resolve the identity scalars. DefaultSelector never errors, so .Get() is
	// safe without an error check.
	resolved := inputs
	custom := &resolved.Custom

	custom.ConsensusImageRepo = h.runtime.ImageRepo().Get().Val()
	custom.ConsensusImageTag = h.runtime.ImageTag().Get().Val()
	custom.LedgerId = h.runtime.LedgerId().Get().Val()
	custom.ChainId = h.runtime.ChainId().Get().Val()

	// Attach the manifest's multi-registry source unless the user explicitly pinned
	// the image via --image-repo/--image-tag (which would contradict a candidate
	// list). Reality/State are not a suppression signal — keying on them would flip
	// the CR between source and single on re-runs.
	//
	// Only attach it when the manifest version agrees with the effective
	// (arbitrated) image tag. The single SoftwareVersion tag arbitrates with
	// Reality winning (StrategyReality > StrategyConfig), so a plain re-install of
	// an already-running node resolves ConsensusImageTag to the live version and
	// must not upgrade. The manifest source is unarbitrated and still carries the
	// package version; since the operator prefers SoftwareVersionSource over
	// SoftwareVersion, emitting a newer-versioned source here would silently
	// upgrade the node. Leaving it nil lets the capsule step preserve the live
	// source, which is consistent with the effective version.
	custom.ImagePinned = inputs.Custom.ConsensusImageRepo != "" || inputs.Custom.ConsensusImageTag != ""
	if !custom.ImagePinned {
		if src := h.runtime.ConsensusImageSource(); src.VersionTag() == custom.ConsensusImageTag {
			custom.ConsensusImageSource = src
		}
	}

	// Apply namespace=orbit convention. The key lookup below needs it to find the
	// node's live ConsensusCapsule.
	custom.OrbitName = models.ConsensusOrbitName(custom.Namespace)

	// Find the key secrets the operator did not name, by their labels.
	ctx, cancel := lookupContext()
	defer cancel()
	cluster, err := newKeyCluster()
	if err != nil {
		return nil, errx.Decorate(
			errorx.IllegalState.Wrap(err, "cannot connect to the Kubernetes cluster"),
			reasons.PreconditionNotMet,
			"Verify your kubeconfig and that 'kubectl get nodes' works")
	}
	if err := resolveKeySecrets(ctx, cluster, custom); err != nil {
		return nil, err
	}
	if err := resolveStartPolicy(ctx, cluster, custom); err != nil {
		return nil, err
	}

	// Resolve the config-file contents (deployment package over embedded default).
	h.runtime.ResolveConfigContents(inputs.Custom.DeploymentPackageDir, inputs.Custom.NodeId, custom)

	// Validate required fields after resolution
	if custom.ConsensusImageRepo == "" || custom.ConsensusImageTag == "" {
		return nil, errx.Decorate(
			errorx.IllegalArgument.New(
				"image-repo and image-tag could not be resolved — provide --image-repo/--image-tag or --deployment-package-dir"),
			reasons.InvalidArgument,
			"Provide both --image-repo and --image-tag",
			"Or pass --deployment-package-dir pointing at an extracted HIP-1494 deployment package")
	}
	if err := validateConsensusNetworkIdentity(custom); err != nil {
		return nil, err
	}

	// Registries come from the manifest, so a --image-pull-secret HOST=NAME with an
	// unknown host is a typo. Fail fast. The secret itself is picked by host later.
	if err := validateConsensusPullSecretHosts(custom); err != nil {
		return nil, err
	}

	l.Info().
		Str("imageRepo", custom.ConsensusImageRepo).
		Str("imageTag", custom.ConsensusImageTag).
		Str("ledgerId", custom.LedgerId).
		Str("chainId", custom.ChainId).
		Msg("Resolved effective consensus node inputs")

	return &resolved, nil
}

// resolveStartPolicy keeps the live spec.startPolicy when --start-policy is not
// given, so a re-install does not change a Manual node to Auto. A new node gets Auto.
func resolveStartPolicy(ctx context.Context, c keyCluster, custom *models.ConsensusNodeInputs) error {
	if custom.StartPolicy != "" {
		return nil
	}
	capsule := models.ConsensusCapsuleName(custom.OrbitName, custom.NodeId)
	live, err := c.GetResourceNestedString(ctx, kube.SoloOperatorAPIVersion, string(kube.KindConsensusCapsule),
		custom.Namespace, capsule, "spec", "startPolicy")
	if err != nil {
		// Without the CRD no capsule exists; the operator CRD precheck reports it.
		crd := "consensuscapsules." + kube.SoloOperatorGroup
		if exists, cerr := c.CRDExists(ctx, crd); cerr == nil && !exists {
			custom.StartPolicy = models.StartPolicyAuto
			return nil
		}
		return errx.Decorate(
			errorx.ExternalError.Wrap(err, "failed to read the start policy of ConsensusCapsule %s", capsule),
			reasons.PreconditionNotMet,
			fmt.Sprintf("Check that the capsule is readable: kubectl -n %s get consensuscapsule %s", custom.Namespace, capsule),
			"Or pass --start-policy Auto or Manual to set the policy yourself")
	}
	if live == "" {
		live = models.StartPolicyAuto
	}
	custom.StartPolicy = live
	return nil
}

// validateConsensusPullSecretHosts rejects a --image-pull-secret HOST=NAME whose
// host is not a registry used by this deployment. The CLI supplies credentials,
// never registries, so an unknown host means a typo. Known hosts are the
// multi-registry source (or the single consensus image) plus the UC image.
// validateConsensusNetworkIdentity checks the Orbit's network identity before it
// is written. ledgerId is required and free-form (no hex, numeric or length rule,
// since it may become a 64-char TSS key) but must not contain whitespace or
// control characters. chainId is optional and, when set, a non-negative decimal.
func validateConsensusNetworkIdentity(c *models.ConsensusNodeInputs) error {
	if c.LedgerId == "" {
		return errx.Decorate(
			errorx.IllegalArgument.New(
				"ledger-id could not be resolved — provide --ledger-id or --deployment-package-dir"),
			reasons.InvalidArgument,
			"Provide --ledger-id (e.g. 0x00 for mainnet)",
			"Or pass --deployment-package-dir pointing at an extracted HIP-1494 deployment package")
	}
	if strings.IndexFunc(c.LedgerId, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errx.Decorate(
			errorx.IllegalArgument.New("ledger-id %q must not contain whitespace or control characters", c.LedgerId),
			reasons.InvalidArgument,
			"Provide --ledger-id without spaces (e.g. 0x00 for mainnet)")
	}
	if c.ChainId != "" {
		for _, r := range c.ChainId {
			if r < '0' || r > '9' {
				return errx.Decorate(
					errorx.IllegalArgument.New("chain-id %q must be a non-negative decimal number", c.ChainId),
					reasons.InvalidArgument,
					"Provide --chain-id as a decimal EVM chain ID (e.g. 295 for mainnet)")
			}
		}
	}
	return nil
}

func validateConsensusPullSecretHosts(c *models.ConsensusNodeInputs) error {
	ucRepo := c.UCImageRepo
	if ucRepo == "" {
		ucRepo = models.ConsensusDefaultUCImageRepo
	}

	known := map[string]struct{}{
		models.RegistryHost(c.ConsensusImageRepo): {},
		models.RegistryHost(ucRepo):               {},
	}
	if c.ConsensusImageSource != nil {
		for _, r := range c.ConsensusImageSource.Repositories {
			known[models.RegistryHost(r.Repository)] = struct{}{}
		}
	}

	for _, h := range c.ImagePullSecrets.Hosts() {
		if _, ok := known[h]; ok {
			continue
		}
		knownList := make([]string, 0, len(known))
		for k := range known {
			knownList = append(knownList, k)
		}
		sort.Strings(knownList)
		return errx.Decorate(
			errorx.IllegalArgument.New("--image-pull-secret host %q does not match any registry in the deployment", h),
			reasons.InvalidArgument,
			fmt.Sprintf("Known registry hosts: %s", strings.Join(knownList, ", ")),
			"Check the HOST in --image-pull-secret HOST=NAME (registries come from the manifest)")
	}
	return nil
}

// consensusPVCProvider gives the PVC steps their kube client. Tests replace it.
var consensusPVCProvider = pvcplan.DefaultProvider

// BuildWorkflow constructs the install workflow from resolved inputs.
func (h *InstallHandler) BuildWorkflow(
	currentState state.State,
	inputs models.UserInputs[models.ConsensusNodeInputs],
) (*automa.WorkflowBuilder, error) {
	ins := inputs.Custom

	// Unlike block node install, consensus node install does NOT bootstrap the
	// cluster. A consensus node needs prerequisites that are set up out-of-band
	// after the cluster (and solo-operator) exist — per-node secrets (gossip,
	// gRPC TLS), private-registry pull secrets, and the network genesis — so a
	// prepared cluster is a hard precondition here. Fail fast, with a checklist,
	// rather than silently standing up infrastructure mid-install.
	if !currentState.ClusterState.Created {
		return nil, errx.Decorate(
			errorx.IllegalState.New("consensus node install requires an already-installed Kubernetes cluster with the solo-operator"),
			reasons.PreconditionNotMet,
			"Install the cluster first: sudo solo-provisioner kube cluster install --profile "+ins.Profile+" --node-type consensus",
			"Then install the solo-operator: sudo solo-provisioner kube operator install",
			"Then create the per-node secrets (gossip signing + gRPC TLS) in the namespace",
			"If the images are in a private registry, create the pull secret and attach it to the node ServiceAccounts",
			"Re-run install once the cluster is up — it fails fast if any prerequisite (operator, secrets) is still missing, without changing the cluster")
	}

	// Group the steps into named phases so the TUI renders the collapsed
	// phase + progress bar (like cluster install) rather than a flat step list.
	preflightSteps := []automa.Builder{
		// The solo-operator is installed separately by `kube operator install`, not
		// here — consensus install is a pure consumer. These prechecks are the hard
		// guard that the operator is present and the right version.
		steps.PrecheckConsensusSecrets(ins, steps.DefaultCapsuleKubeProvider),
		steps.PrecheckOperatorCRDs(steps.ConsensusNodeCRDs...),
		steps.PrecheckConsensusNotInstalled(ins, inputs.Common.Force, steps.DefaultCapsuleKubeProvider),
		steps.PrecheckConsensusPVCs(ins, inputs.Common.Force, inputs.Common.NonInteractive, consensusPVCProvider),
		steps.PrecheckOperatorRunning(),
		steps.PrecheckOperatorVersion(),
	}
	// pvc volumes need a StorageClass; kube cluster install does not provide one.
	if steps.ConsensusHasPVCVolumes(ins) {
		preflightSteps = append(preflightSteps,
			steps.PrecheckConsensusStorageClasses(ins, inputs.Common.Force, steps.DefaultCapsuleKubeProvider))
	}
	preflight := phaseWorkflow("consensus-preflight", "Preflight Checks", preflightSteps...)

	deploySteps := []automa.Builder{
		steps.EnsureOrbit(ins, steps.DefaultCapsuleKubeProvider),
		steps.EnsureConfigCRs(ins, inputs.Common.Force, steps.DefaultCapsuleKubeProvider),
	}
	// When any data volume is hostPath-backed, create + chown its host dir on this
	// host before the capsule so the pod (uid 2000) can write it (kubelet applies no
	// fsGroup to hostPath). emptyDir/PVC-only installs skip this.
	if steps.ConsensusHasHostPathVolumes(ins) {
		deploySteps = append(deploySteps, steps.EnsureConsensusHostPaths(ins))
	}
	// Expand or delete kept PVCs last, so a failed earlier step deletes no data. A capsule
	// dry-run runs first, so a capsule the cluster rejects changes no PVC.
	deletedPVCs := &pvcplan.Deleted{}
	if ins.ExpandPVCs || ins.RecreatePVCs {
		deploySteps = append(deploySteps, steps.ReconcileConsensusPVCs(ins, inputs.Common.Force,
			consensusPVCProvider, steps.DefaultCapsuleKubeProvider, deletedPVCs))
	}
	deploySteps = append(deploySteps,
		steps.CreateConsensusCapsule(ins, steps.DefaultCapsuleKubeProvider, deletedPVCs),
		// Fail when the operator does not read the new spec, instead of exit 0 with no pod.
		steps.WaitConsensusCapsuleReconciled(ins, steps.DefaultCapsuleKubeProvider, ins.ReconcileTimeout),
		// Report the node's current status (non-blocking) so the operator sees the
		// phase and next step. Install does not wait for Running: a fresh network is
		// unblocked out-of-band by `consensus network genesis`, which waits for the
		// nodes to become Active, and Manual nodes stay Stopped until `consensus node start`.
		steps.ReportConsensusCapsuleStatus(ins, steps.DefaultCapsuleKubeProvider),
	)
	deploy := phaseWorkflow("consensus-node-setup", "Consensus Node Setup", deploySteps...)

	wb := automa.NewWorkflowBuilder().WithId("consensus-node-install").Steps(preflight, deploy)

	return wb, nil
}

// phaseWorkflow wraps a group of steps as a named TUI phase — emitting
// PhaseStart/PhaseCompletion/PhaseFailure so the collapsed phase + progress bar
// renders (mirroring internal/workflows/cluster.go's phase workflows).
func phaseWorkflow(id, name string, builders ...automa.Builder) *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().
		WithId(id).
		Steps(builders...).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().PhaseStart(ctx, stp, name)
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseFailure(ctx, stp, rpt, name)
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseCompletion(ctx, stp, rpt, name)
		})
}

// HandleIntent delegates to the shared BaseHandler orchestration.
func (h *InstallHandler) HandleIntent(
	ctx context.Context,
	intent models.Intent,
	inputs models.UserInputs[models.ConsensusNodeInputs],
) (*automa.Report, error) {
	return h.BaseHandler.HandleIntent(ctx, intent, inputs, h, patchConsensusNodeState())
}

// patchConsensusNodeState returns a callback that persists the consensus node
// state into the full state map after workflow execution.
func patchConsensusNodeState() bll.StateCallback[models.ConsensusNodeInputs] {
	return func(full *state.State, effInputs models.UserInputs[models.ConsensusNodeInputs], _ *automa.Report) error {
		ins := effInputs.Custom
		stateKey := models.ConsensusNodeStateKey(ins.Namespace, ins.NodeId)

		if full.ConsensusNodes == nil {
			full.ConsensusNodes = make(map[string]state.ConsensusNodeState)
		}

		configHashes := make(map[string]state.ConfigHashEntry)
		now := htime.Now()

		// Record each config's hash tagged with its actual per-file source
		// (package vs embedded), so a later run can tell why a hash changed.
		addHash := func(key, content string) {
			if content == "" {
				return
			}
			source := ins.ConfigSources[key]
			if source == "" {
				source = models.ConfigSourceEmbedded
			}
			h := sha256.Sum256([]byte(content))
			configHashes[key] = state.ConfigHashEntry{
				Hash:       fmt.Sprintf("%x", h),
				Source:     source,
				LastUpdate: now,
			}
		}

		addHash(models.ConfigKeyLog4j2, ins.ConfigLog4j2)
		addHash(models.ConfigKeySettings, ins.ConfigSettings)
		addHash(models.ConfigKeyAppProperties, ins.ConfigAppProperties)
		addHash(models.ConfigKeyAppOverride, ins.ConfigAppOverrideProperties)
		addHash(models.ConfigKeyApiPermission, ins.ConfigApiPermission)
		addHash(models.ConfigKeyBootstrap, ins.ConfigBootstrap)
		addHash(models.ConfigKeyNodeProperties, ins.ConfigNodeProperties)
		addHash(models.ConfigKeyFeeSchedules, ins.ConfigFeeSchedules)
		addHash(models.ConfigKeySimpleFeesSchedules, ins.ConfigSimpleFeesSchedules)
		addHash(models.ConfigKeyThrottles, ins.ConfigThrottles)
		addHash(models.ConfigKeyBlockNodes, ins.ConfigBlockNodes)

		managedSpec := buildConsensusNodeManagedSpec(ins)

		full.ConsensusNodes[stateKey] = state.ConsensusNodeState{
			Namespace:      ins.Namespace,
			OrbitName:      ins.OrbitName,
			NodeId:         ins.NodeId,
			AccountId:      ins.AccountId,
			Weight:         ins.Weight,
			ImageRepo:      ins.ConsensusImageRepo,
			ImageTag:       ins.ConsensusImageTag,
			LedgerId:       ins.LedgerId,
			ChainId:        ins.ChainId,
			DeploymentPkg:  ins.DeploymentPackageDir,
			GrpcTlsSecret:  ins.GrpcTlsSecret,
			SigningSecret:  ins.SigningSecret,
			AdminKeySecret: ins.AdminKeySecret,
			ConfigHashes:   configHashes,
			ManagedSpec:    managedSpec,
			LastSync:       now,
		}

		// The Orbit is shared; record its baseline once. EnsureOrbit has already
		// verified the live Orbit agrees with this install, so never overwrite it.
		if full.ConsensusOrbits == nil {
			full.ConsensusOrbits = make(map[string]state.ConsensusOrbitState)
		}
		if _, ok := full.ConsensusOrbits[ins.OrbitName]; !ok {
			full.ConsensusOrbits[ins.OrbitName] = steps.DesiredOrbitState(ins)
		}

		logx.As().Info().Str("stateKey", stateKey).Msg("Persisted consensus node state")
		return nil
	}
}

// buildConsensusNodeManagedSpec captures the deliberate install-time shape of the
// capsule as it is actually applied — resolving the same defaults the capsule
// step uses (ConsensusDefault* for sizing/JVM/UC image, and the per-volume
// EffectiveSpec for volume backing) so the persisted baseline matches the live
// CR rather than the raw (often empty) user inputs. This is the shape drift
// detection and a disaster-recovery / migration re-apply resolve the node from.
func buildConsensusNodeManagedSpec(ins models.ConsensusNodeInputs) *state.ConsensusNodeManagedSpec {
	volumes := models.ConsensusVolumeConfig{Volumes: map[string]models.ConsensusVolumeSpec{}}
	for _, name := range models.ConsensusVolumeNames() {
		spec, err := ins.Volumes.EffectiveSpec(name)
		if err != nil {
			// resolveVolumeConfig already validated every volume before the
			// workflow ran, so this cannot fail here; skip defensively.
			continue
		}
		volumes.Volumes[name] = spec
	}

	return &state.ConsensusNodeManagedSpec{
		ContainerName:    valueOrDefaultStr(ins.ContainerName, models.ConsensusDefaultContainerName),
		CPULimit:         valueOrDefaultStr(ins.CPULimit, models.ConsensusDefaultCPULimit),
		CPURequest:       valueOrDefaultStr(ins.CPURequest, models.ConsensusDefaultCPURequest),
		MemoryLimit:      valueOrDefaultStr(ins.MemoryLimit, models.ConsensusDefaultMemoryLimit),
		MemoryRequest:    valueOrDefaultStr(ins.MemoryRequest, models.ConsensusDefaultMemoryRequest),
		JavaHeapMin:      valueOrDefaultStr(ins.JavaHeapMin, models.ConsensusDefaultJavaHeapMin),
		JavaHeapMax:      valueOrDefaultStr(ins.JavaHeapMax, models.ConsensusDefaultJavaHeapMax),
		JavaOpts:         valueOrDefaultStr(ins.JavaOpts, models.ConsensusDefaultJavaOpts),
		UCImageRepo:      valueOrDefaultStr(ins.UCImageRepo, models.ConsensusDefaultUCImageRepo),
		UCImageTag:       valueOrDefaultStr(ins.UCImageTag, models.ConsensusDefaultUCImageTag),
		ImagePullSecrets: ins.ImagePullSecrets,
		Volumes:          volumes,
		HostPathUID:      ins.HostPathUID,
		HostPathGID:      ins.HostPathGID,
		StartPolicy:      ins.StartPolicy,
	}
}

// valueOrDefaultStr returns v when non-empty (after trimming), else def. Mirrors
// the capsule step's valueOrDefault so the persisted shape matches what is applied.
func valueOrDefaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// NewInstallHandler creates a new InstallHandler.
func NewInstallHandler(
	base bll.BaseHandler[models.ConsensusNodeInputs],
	runtime *rsl.ConsensusNodeRuntimeResolver,
) (*InstallHandler, error) {
	return &InstallHandler{BaseHandler: base, runtime: runtime}, nil
}
