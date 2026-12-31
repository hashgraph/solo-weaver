// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	cnkeys "github.com/hashgraph/solo-weaver/internal/consensus/keys"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/automa-saga/version"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
)

const (
	PrecheckConsensusNotInstalledStepId = "precheck-consensus-not-installed"
	EnsureOrbitStepId                   = "ensure-orbit"
	EnsureConfigCRsStepId               = "ensure-config-crs"
	EnsureHostPathsStepId               = "ensure-consensus-host-paths"
	CreateConsensusCapsuleStepId        = "create-consensus-capsule"
	ReportCapsuleStatusStepId           = "report-consensus-capsule-status"
)

// CapsuleKubeClient is the subset of *kube.Client used by the consensus capsule
// steps. Depending on this narrow interface (rather than *kube.Client) lets the
// steps be unit-tested with a fake, mirroring reality.ConsensusKubeClient.
type CapsuleKubeClient interface {
	ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	GetResourceNestedString(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (string, error)
	GetResourceNestedMap(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (map[string]interface{}, bool, error)
	ApplyTyped(ctx context.Context, obj runtime.Object, opts ...kube.ApplyOption) error
	GetResource(ctx context.Context, apiVersion, kind, namespace, name string) (*unstructured.Unstructured, bool, error)
	List(ctx context.Context, kind kube.ResourceKind, namespace string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error)
	DeleteResource(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	RemoveOwnerReference(ctx context.Context, kind kube.ResourceKind, namespace, name, ownerKind, ownerName string) (bool, error)
}

// CapsuleKubeProvider resolves a CapsuleKubeClient at step-execution time,
// following the step_cluster_* provider convention. Tests inject a fake.
type CapsuleKubeProvider func(ctx context.Context) (CapsuleKubeClient, error)

// DefaultCapsuleKubeProvider returns a live kube client. It ignores ctx (the
// client is not context-scoped) but keeps the provider signature uniform.
func DefaultCapsuleKubeProvider(context.Context) (CapsuleKubeClient, error) {
	return kube.NewClient()
}

// PrecheckConsensusNotInstalled guards consensus node install against mutating an
// already-deployed node. If the ConsensusCapsule CR exists and --force is not set,
// the step fails fast before any CR is applied. With --force it logs a warning and
// proceeds (re-apply path).
func PrecheckConsensusNotInstalled(inputs models.ConsensusNodeInputs, force bool, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(PrecheckConsensusNotInstalledStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			apiVersion := kube.SoloOperatorAPIVersion
			capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)

			exists, err := kc.ResourceExists(ctx, apiVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check ConsensusCapsule %s", capsuleName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for reading ConsensusCapsule resources")))
			}

			if exists && !force {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.New("consensus node %d is already installed (ConsensusCapsule %q exists); cannot install again — pass --force to re-apply", inputs.NodeId, capsuleName),
					reasons.PreconditionNotMet,
					"Pass --force to re-apply the install over the existing node",
					fmt.Sprintf("Or run 'solo-provisioner consensus node uninstall --namespace %s --node-id %d' first", inputs.Namespace, inputs.NodeId),
					"Or use 'solo-provisioner consensus node upgrade' for day-2 changes (planned)")))
			}

			if exists && force {
				logx.As().Warn().Msgf("ConsensusCapsule %q already exists — re-applying because --force was passed", capsuleName)
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking consensus node not already installed")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Consensus node already installed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Consensus node install guard passed")
		})
}

// EnsureOrbit creates or updates the Orbit CR (cluster-scoped).
// DesiredOrbitState is the Orbit this install requests: the fields weaver sets
// from the install inputs, with every other tracked field at its zero value
// (operator default). EnsureOrbit creates the Orbit from it, requires an existing
// Orbit to match it, and the install handler records it as the drift baseline.
func DesiredOrbitState(inputs models.ConsensusNodeInputs) state.ConsensusOrbitState {
	return state.ConsensusOrbitState{
		ProvisionerDaemonEnabled: inputs.ProvisionerDaemonEnabled,
		LedgerId:                 inputs.LedgerId,
		ChainId:                  inputs.ChainId,
	}
}

func EnsureOrbit(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(EnsureOrbitStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			exists, err := kc.ResourceExists(ctx,
				kube.SoloOperatorAPIVersion,
				string(kube.KindOrbit), "", inputs.OrbitName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check Orbit %s", inputs.OrbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to read the cluster-scoped solo-operator Orbit CR")))
			}

			if exists {
				// The Orbit is shared by every node that names it and is never
				// re-applied here, so a node asking for a different Orbit would
				// silently run against the wrong network or mode.
				spec, _, err := kc.GetResourceNestedMap(ctx,
					kube.SoloOperatorAPIVersion, string(kube.KindOrbit), "", inputs.OrbitName, "spec")
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(err, "failed to read Orbit %s", inputs.OrbitName),
						reasons.PreconditionNotMet,
						"Verify cluster connectivity and that your kubeconfig has RBAC to read the cluster-scoped solo-operator Orbit CR")))
				}
				live := state.LiveConsensusOrbitFromSpec(spec)
				desired := DesiredOrbitState(inputs)

				// A set live value that differs is a conflict; unset live fields are filled in.
				if conflicts := desired.Conflicts(live); len(conflicts) > 0 {
					parts := make([]string, 0, len(conflicts))
					for _, d := range conflicts {
						parts = append(parts, fmt.Sprintf("%s: Orbit has %q, install requests %q", d.Field, d.Live, d.Want))
					}
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.New("Orbit %q already exists and conflicts with this install (%s); every node on an Orbit must use the same Orbit settings",
							inputs.OrbitName, strings.Join(parts, "; ")),
						reasons.PreconditionNotMet,
						"Re-run with the same --ledger-id, --chain-id and --provisioner-daemon as the existing Orbit",
						"Inspect the Orbit: kubectl get orbit "+inputs.OrbitName+" -o yaml",
						"To change the Orbit, uninstall every consensus node on it (the last uninstall deletes the Orbit)")))
				}

				if len(desired.Diff(live.ConsensusOrbitState)) == 0 {
					l.Info().Str("orbit", inputs.OrbitName).Msg("Orbit already matches this install, skipping creation")
					return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
						AlreadyInstalled: "true",
					}))
				}

				// No conflicts, but the live Orbit is missing fields this install sets —
				// fall through to apply (SSA) and fill them in.
				l.Info().Str("orbit", inputs.OrbitName).Msg("Filling in empty Orbit fields for this install")
			}

			orbit := &operatorv1alpha1.Orbit{
				TypeMeta: metav1.TypeMeta{
					APIVersion: kube.SoloOperatorAPIVersion,
					Kind:       string(kube.KindOrbit),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: inputs.OrbitName,
					// Record the installed provisioner versions on the Orbit. The
					// operator's execute reconciler compares these against an upgrade
					// package's declared provisioner versions (infrastructure-versions.yaml)
					// to decide whether infra-level work (a full pod scale-down) is needed.
					// The CLI and daemon co-release at the same version, so stamp both from
					// the running binary's version; the daemon refreshes its own on self-upgrade.
					Annotations: map[string]string{
						operatorv1alpha1.AnnotationProvisionerCLIVersion:    version.Version,
						operatorv1alpha1.AnnotationProvisionerDaemonVersion: version.Version,
					},
				},
				Spec: operatorv1alpha1.OrbitSpec{
					// Network identity is shared by every component on the Orbit.
					Network: &operatorv1alpha1.OrbitNetwork{
						LedgerId: inputs.LedgerId,
						ChainId:  inputs.ChainId,
					},
					Consensus: &operatorv1alpha1.OrbitConsensus{
						// When true, the UC sidecar runs UC_MODE=mainnet and defers the
						// execute phase to the host solo-provisioner-daemon; false
						// (default) is cluster-only (the in-pod UC runs execute).
						ProvisionerDaemonEnabled: inputs.ProvisionerDaemonEnabled,
					},
				},
			}

			if err := kc.ApplyTyped(ctx, orbit); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to apply Orbit %s", inputs.OrbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to create/update the cluster-scoped solo-operator Orbit CR",
					"Check the solo-operator is installed and running (provisioned by 'kube cluster install' with soloOperator.enabled)")))
			}

			l.Info().Str("orbit", inputs.OrbitName).Msg("Orbit created successfully")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				InstalledByThisStep: "true",
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Ensuring Orbit CR")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to ensure Orbit CR")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Orbit CR ensured")
		})
}

// EnsureConfigCRs reconciles all 11 config CRs required by a ConsensusCapsule.
// Config contents and their per-file source (package vs embedded) are resolved
// by the BLL layer. Apply policy: create when missing; update when the source is
// the deployment package; preserve deployed content when an embedded default
// would otherwise overwrite it, unless force resets it to defaults.
func EnsureConfigCRs(inputs models.ConsensusNodeInputs, force bool, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(EnsureConfigCRsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			scope := models.ConsensusNodeScope(inputs.NodeId)

			type configEntry struct {
				key     string
				content string
				crName  string
				kind    string
				builder func(scope, content, orbit, ns, name string) runtime.Object
			}

			entries := []configEntry{
				{models.ConfigKeyLog4j2, inputs.ConfigLog4j2, fmt.Sprintf("%s-log4j2", scope), "Log4j2Config",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.Log4j2Config{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "Log4j2Config"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.Log4j2ConfigSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeySettings, inputs.ConfigSettings, fmt.Sprintf("%s-settings", scope), "NodeSettings",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.NodeSettings{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "NodeSettings"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.NodeSettingsSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyAppProperties, inputs.ConfigAppProperties, fmt.Sprintf("%s-appprops", scope), "ApplicationProperties",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.ApplicationProperties{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "ApplicationProperties"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.ApplicationPropertiesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyAppOverride, inputs.ConfigAppOverrideProperties, fmt.Sprintf("%s-appoverride", scope), "ApplicationOverrideProperties",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.ApplicationOverrideProperties{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "ApplicationOverrideProperties"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.ApplicationOverridePropertiesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyApiPermission, inputs.ConfigApiPermission, fmt.Sprintf("%s-apiperm", scope), "ApiPermissionProperties",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.ApiPermissionProperties{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "ApiPermissionProperties"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.ApiPermissionPropertiesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyBootstrap, inputs.ConfigBootstrap, fmt.Sprintf("%s-bootstrap", scope), "BootstrapProperties",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.BootstrapProperties{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "BootstrapProperties"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.BootstrapPropertiesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyNodeProperties, inputs.ConfigNodeProperties, fmt.Sprintf("%s-nodeprops", scope), "NodePropertiesConfig",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.NodePropertiesConfig{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "NodePropertiesConfig"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.NodePropertiesConfigSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyFeeSchedules, inputs.ConfigFeeSchedules, fmt.Sprintf("%s-feeschedules", scope), "FeeSchedules",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.FeeSchedules{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "FeeSchedules"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.FeeSchedulesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeySimpleFeesSchedules, inputs.ConfigSimpleFeesSchedules, fmt.Sprintf("%s-simplefeesschedules", scope), "SimpleFeesSchedules",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.SimpleFeesSchedules{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "SimpleFeesSchedules"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.SimpleFeesSchedulesSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyThrottles, inputs.ConfigThrottles, fmt.Sprintf("%s-throttles", scope), "ThrottlesConfig",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.ThrottlesConfig{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "ThrottlesConfig"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.ThrottlesConfigSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
				{models.ConfigKeyBlockNodes, inputs.ConfigBlockNodes, fmt.Sprintf("%s-blocknodes", scope), "BlockNodesConfig",
					func(scope, content, orbit, ns, name string) runtime.Object {
						return &operatorv1alpha1.BlockNodesConfig{
							TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: "BlockNodesConfig"},
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
							Spec:       operatorv1alpha1.BlockNodesConfigSpec{Scope: scope, Content: content, Orbit: orbit},
						}
					}},
			}

			// Derive every CR name from the shared source of truth so the config CR
			// names always match the capsule's *Ref names (see ConsensusConfigCRName).
			for i := range entries {
				entries[i].crName = models.ConsensusConfigCRName(scope, entries[i].key)
			}

			l := logx.As()
			apiVersion := kube.SoloOperatorAPIVersion

			apply := func(e configEntry) error {
				obj := e.builder(scope, e.content, inputs.OrbitName, inputs.Namespace, e.crName)
				if err := kc.ApplyTyped(ctx, obj); err != nil {
					return errx.Decorate(
						errorx.IllegalState.Wrap(err, "failed to apply %s %s", e.kind, e.crName),
						reasons.PreconditionNotMet,
						"Verify cluster connectivity and that your kubeconfig has RBAC to create/update solo-operator config CRs",
						"Check the solo-operator is installed and running (it is provisioned by 'kube cluster install' with soloOperator.enabled)")
				}
				return nil
			}

			for _, e := range entries {
				if e.content == "" {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.New("config content for %s is empty — check deployment package or embedded defaults", e.kind),
						reasons.InvalidArgument,
						"Verify --deployment-package-dir contains the expected config file for this kind, or omit it to use embedded defaults")))
				}

				exists, err := kc.ResourceExists(ctx, apiVersion, e.kind, inputs.Namespace, e.crName)
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(err, "failed to check %s %s", e.kind, e.crName),
						reasons.PreconditionNotMet,
						"Verify cluster connectivity and that your kubeconfig has RBAC to read solo-operator config CRs")))
				}

				if !exists {
					if err := apply(e); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(err))
					}
					l.Info().Str("name", e.crName).Str("kind", e.kind).Msg("Created config CR")
					continue
				}

				deployed, err := kc.GetResourceNestedString(ctx, apiVersion, e.kind, inputs.Namespace, e.crName, "spec", "content")
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(err, "failed to read deployed %s %s", e.kind, e.crName),
						reasons.PreconditionNotMet,
						"Verify cluster connectivity and that your kubeconfig has RBAC to read solo-operator config CRs")))
				}

				if deployed == e.content {
					l.Debug().Str("name", e.crName).Str("kind", e.kind).Msg("Config CR unchanged; skipping")
					continue
				}

				// The resolved content differs from what is deployed. An explicit
				// package source is authoritative and applies. An implicit embedded
				// default must not silently overwrite operator config — refuse unless
				// forced (which resets to defaults on purpose).
				if inputs.ConfigSources[e.key] == models.ConfigSourcePackage {
					if err := apply(e); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(err))
					}
					l.Info().Str("name", e.crName).Str("kind", e.kind).Msg("Updated config CR from deployment package")
					continue
				}

				if !force {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalArgument.New(
							"refusing to overwrite deployed config %q with embedded defaults — "+
								"re-run with --deployment-package-dir to keep it, or --force to reset to defaults",
							e.crName),
						reasons.InvalidArgument,
						"Re-run with --deployment-package-dir to keep the deployed config",
						"Or pass --force to reset this config CR to embedded defaults")))
				}

				if err := apply(e); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
				l.Warn().Str("name", e.crName).Str("kind", e.kind).Msg("Reset config CR to embedded defaults (--force)")
			}

			logx.As().Info().Str("scope", scope).Int("count", len(entries)).Msg("All config CRs reconciled")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Reconciling all 11 config CRs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create config CRs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Config CRs created")
		})
}

// capsuleApplyBackoff spaces the retries of a transient capsule apply error.
var capsuleApplyBackoff = wait.Backoff{Steps: 4, Duration: 500 * time.Millisecond, Factor: 2, Jitter: 0.1}

// CreateConsensusCapsule creates the ConsensusCapsule CR. deleted holds the PVCs that
// the reconcile step deleted; a failure report names them. It can be nil.
func CreateConsensusCapsule(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider, deleted *pvcplan.Deleted) automa.Builder {
	return automa.NewStepBuilder().WithId(CreateConsensusCapsuleStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			fail := func(err error) *automa.Report {
				return automa.StepFailureReport(stp.Id(), automa.WithError(withLostPVCHints(err, deleted.Names())))
			}

			kc, err := provider(ctx)
			if err != nil {
				return fail(capsuleConnectError(err))
			}

			capsule, err := buildConsensusCapsule(ctx, kc, inputs)
			if err != nil {
				return fail(err)
			}

			if err := applyCapsuleWithRetry(ctx, kc, capsule); err != nil {
				return fail(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to apply ConsensusCapsule %s", capsule.Name),
					reasons.PreconditionNotMet, capsuleApplyHints()...))
			}

			logx.As().Info().
				Str("name", capsule.Name).
				Int64("nodeId", inputs.NodeId).
				Msg("ConsensusCapsule created successfully")

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				InstalledByThisStep: "true",
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Creating ConsensusCapsule for node %d", inputs.NodeId))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create ConsensusCapsule")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "ConsensusCapsule created")
		})
}

// ConsensusCapsuleDryRun returns a check that sends the capsule as a server-side dry-run.
// Admission, RBAC and schema errors then show before an irreversible PVC change.
func ConsensusCapsuleDryRun(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) func(context.Context) error {
	return func(ctx context.Context) error {
		kc, err := provider(ctx)
		if err != nil {
			return capsuleConnectError(err)
		}
		capsule, err := buildConsensusCapsule(ctx, kc, inputs)
		if err != nil {
			return err
		}
		if err := kc.ApplyTyped(ctx, capsule, kube.WithDryRun()); err != nil {
			return errx.Decorate(
				errorx.IllegalState.Wrap(err, "dry-run of ConsensusCapsule %s failed; no PVC was changed", capsule.Name),
				reasons.PreconditionNotMet, capsuleApplyHints()...)
		}
		return nil
	}
}

func capsuleConnectError(err error) error {
	return errx.Decorate(
		errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
		reasons.PreconditionNotMet,
		"Verify your kubeconfig and that 'kubectl get nodes' works")
}

// applyCapsuleWithRetry applies the capsule and retries a transient error. The apply is
// idempotent; an admission, RBAC or schema error is not retried.
func applyCapsuleWithRetry(ctx context.Context, kc CapsuleKubeClient, capsule *operatorv1alpha1.ConsensusCapsule) error {
	attempt := 0
	retriable := func(err error) bool {
		if ctx.Err() != nil || !kube.IsTransientAPIError(err) {
			return false
		}
		if attempt < capsuleApplyBackoff.Steps {
			logx.As().Warn().Err(err).Str("name", capsule.Name).Int("attempt", attempt).
				Msg("ConsensusCapsule apply failed with a transient error; retrying")
		}
		return true
	}
	return retry.OnError(capsuleApplyBackoff, retriable, func() error {
		attempt++
		return kc.ApplyTyped(ctx, capsule)
	})
}

// withLostPVCHints names the PVCs that --recreate-pvcs deleted before this failure.
// It keeps the reason and hints of err.
func withLostPVCHints(err error, deleted []string) error {
	if len(deleted) == 0 {
		return err
	}
	hints, _ := errx.Hints(err)
	return errx.WithHints(err, append(hints,
		fmt.Sprintf("--recreate-pvcs already deleted these PVCs and their data cannot be restored: %s", strings.Join(deleted, ", ")),
		"Nothing was installed. Fix the cause, then re-run the same install command; it creates the node with new PVCs")...)
}

func capsuleApplyHints() []string {
	return []string{
		"Verify cluster connectivity and that your kubeconfig has RBAC to create/update solo-operator ConsensusCapsule CRs",
		"If the solo-operator rejected the capsule (admission), read its message — a required image or UC sidecar version is the usual cause; re-check the resolved images via --image-repo/--image-tag, --uc-image-tag, or --deployment-package-dir",
	}
}

// buildConsensusCapsule builds the ConsensusCapsule for inputs. It reads the live
// capsule and the admin key Secret. Errors are decorated.
func buildConsensusCapsule(ctx context.Context, kc CapsuleKubeClient, inputs models.ConsensusNodeInputs) (*operatorv1alpha1.ConsensusCapsule, error) {
	scope := models.ConsensusNodeScope(inputs.NodeId)
	capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)

	// The operator requires a non-empty imageName and assembles the image as
	// repository/imageName:tag (see solo-operator docs/example). The resolved
	// ConsensusImageRepo is the full "registry/path/name", so split off the
	// last segment as the image name.
	imageRepository, imageName := splitConsensusImage(inputs.ConsensusImageRepo)

	// The UC sidecar image is the operator's own image (no operator default),
	// so it is split the same way and defaults to the pinned operator version.
	ucRepository, ucImageName := splitConsensusImage(valueOrDefault(inputs.UCImageRepo, models.ConsensusDefaultUCImageRepo))

	// Resolve container sizing/JVM from inputs, falling back to defaults.
	resources, err := buildConsensusResources(inputs)
	if err != nil {
		return nil, errx.Decorate(
			err, reasons.InvalidArgument,
			"Provide valid Kubernetes quantities for --cpu-limit/--cpu-request/--memory-limit/--memory-request (e.g. 2, 250m, 5Gi, 1Gi)")
	}

	capsule := &operatorv1alpha1.ConsensusCapsule{
		TypeMeta: metav1.TypeMeta{
			APIVersion: kube.SoloOperatorAPIVersion,
			Kind:       string(kube.KindConsensusCapsule),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      capsuleName,
			Namespace: inputs.Namespace,
		},
		Spec: operatorv1alpha1.ConsensusCapsuleSpec{
			Orbit:                            inputs.OrbitName,
			NodeId:                           inputs.NodeId,
			AccountId:                        inputs.AccountId,
			Weight:                           inputs.Weight,
			StartPolicy:                      operatorv1alpha1.StartPolicy(inputs.StartPolicy), // desiredRunState stays unset: start/stop own it
			Log4j2ConfigRef:                  models.ConsensusConfigCRName(scope, models.ConfigKeyLog4j2),
			SettingsConfigRef:                models.ConsensusConfigCRName(scope, models.ConfigKeySettings),
			ApplicationPropertiesRef:         models.ConsensusConfigCRName(scope, models.ConfigKeyAppProperties),
			ApplicationOverridePropertiesRef: models.ConsensusConfigCRName(scope, models.ConfigKeyAppOverride),
			ApiPermissionPropertiesRef:       models.ConsensusConfigCRName(scope, models.ConfigKeyApiPermission),
			BootstrapPropertiesRef:           models.ConsensusConfigCRName(scope, models.ConfigKeyBootstrap),
			NodePropertiesRef:                models.ConsensusConfigCRName(scope, models.ConfigKeyNodeProperties),
			FeeSchedulesRef:                  models.ConsensusConfigCRName(scope, models.ConfigKeyFeeSchedules),
			SimpleFeesSchedulesRef:           models.ConsensusConfigCRName(scope, models.ConfigKeySimpleFeesSchedules),
			ThrottlesConfigRef:               models.ConsensusConfigCRName(scope, models.ConfigKeyThrottles),
			BlockNodesConfigRef:              models.ConsensusConfigCRName(scope, models.ConfigKeyBlockNodes),
			PodProperties: operatorv1alpha1.ConsensusPodProperties{
				Containers: operatorv1alpha1.ConsensusContainers{
					ConsensusNode: operatorv1alpha1.ConsensusNodeContainer{
						Name: valueOrDefault(inputs.ContainerName, models.ConsensusDefaultContainerName),
						SoftwareVersion: &operatorv1alpha1.SoftwareVersion{
							Repository: imageRepository,
							ImageName:  imageName,
							ImageTag:   inputs.ConsensusImageTag,
							// This secret is chosen by the image's host. The operator copies
							// these onto the pod and its service account and drops duplicates,
							// so sharing a name with the UC image is fine.
							ImagePullSecrets: consensusImagePullSecrets(inputs.ImagePullSecrets.SecretForHost(models.RegistryHost(inputs.ConsensusImageRepo))),
						},
						JavaHeapMin: valueOrDefault(inputs.JavaHeapMin, models.ConsensusDefaultJavaHeapMin),
						JavaHeapMax: valueOrDefault(inputs.JavaHeapMax, models.ConsensusDefaultJavaHeapMax),
						JavaOpts:    valueOrDefault(inputs.JavaOpts, models.ConsensusDefaultJavaOpts),
						Resources:   resources,
					},
					// The UC (Update Coordinator) sidecar is mandatory: it is the
					// sole writer of status.platformStatus, so the operator rejects
					// a capsule that does not enable it (UCSidecarRequired). The
					// operator provides no default UC image, so its SoftwareVersion must
					// be declared explicitly or the operator rejects the capsule with
					// ImageRequired.
					UC: &operatorv1alpha1.UcSidecar{
						Enabled: true,
						SoftwareVersion: &operatorv1alpha1.SoftwareVersion{
							Repository:       ucRepository,
							ImageName:        ucImageName,
							ImageTag:         valueOrDefault(inputs.UCImageTag, models.ConsensusDefaultUCImageTag),
							ImagePullSecrets: consensusImagePullSecrets(inputs.ImagePullSecrets.SecretForHost(models.RegistryHost(ucRepository))),
						},
					},
				},
			},
		},
	}

	// Pick exactly one of SoftwareVersion / SoftwareVersionSource on the
	// consensus-node container, per the v0.8.0 CRD rule (hashgraph/solo-operator#1372).
	// A manifest multi-registry source wins; otherwise, when no new source and the
	// user did not pin the image, preserve any source already on the live CR
	// (ApplyTyped is server-side apply, so omitting the field would silently drop
	// it). When a source is set we drop the single SoftwareVersion so the CR does
	// not carry a misleading registries[0] duplicate.
	src := buildSoftwareVersionSource(inputs.ConsensusImageSource, inputs.ImagePullSecrets)
	if src == nil && !inputs.ImagePinned {
		existing, err := existingConsensusSource(ctx, kc, inputs.Namespace, capsuleName)
		if err != nil {
			return nil, errx.Decorate(
				errorx.IllegalState.Wrap(err, "failed to read existing ConsensusCapsule %s", capsuleName),
				reasons.PreconditionNotMet,
				"Verify cluster connectivity, or re-run with --deployment-package-dir so the image source is resolved from the manifest")
		}
		src = existing
	}
	// SelectionStrategy precedence: --registry-selection-strategy flag beats
	// the manifest's images.consensusNode.selectionStrategy, which beats the
	// weaver default (Sequential — manifest primary first, deterministic
	// failover). An empty src.SelectionStrategy here means neither the new
	// manifest source nor the preserved live CR carried one.
	if src != nil {
		if inputs.RegistrySelectionStrategy != "" {
			src.SelectionStrategy = inputs.RegistrySelectionStrategy
		} else if src.SelectionStrategy == "" {
			src.SelectionStrategy = models.RegistrySelectionSequential
		}
	}
	if src != nil {
		capsule.Spec.PodProperties.Containers.ConsensusNode.SoftwareVersionSource = src
		capsule.Spec.PodProperties.Containers.ConsensusNode.SoftwareVersion = nil
	}

	// Resolve per-volume backing (emptyDir / hostPath / PVC) onto the capsule.
	if err := applyConsensusVolumes(capsule, inputs); err != nil {
		return nil, err
	}

	if inputs.GrpcTlsSecret != "" || inputs.SigningSecret != "" {
		sr := &operatorv1alpha1.ConsensusSecretResources{}
		if inputs.GrpcTlsSecret != "" {
			sr.GrpcTlsPrivateKey = operatorv1alpha1.KeyReference{
				SecretName: inputs.GrpcTlsSecret,
				KeyName:    cnkeys.FileGrpcKey,
			}
			sr.GrpcTlsPublicCertificate = operatorv1alpha1.KeyReference{
				SecretName: inputs.GrpcTlsSecret,
				KeyName:    cnkeys.FileGrpcCert,
			}
		}
		if inputs.SigningSecret != "" {
			sr.SigningPrivateKey = operatorv1alpha1.KeyReference{
				SecretName: inputs.SigningSecret,
				KeyName:    cnkeys.FileGossipPrivate,
			}
			sr.SigningPublicCertificate = operatorv1alpha1.KeyReference{
				SecretName: inputs.SigningSecret,
				KeyName:    cnkeys.FileGossipCert,
			}
		}
		adminRef, aerr := adminKeyReference(ctx, kc, inputs)
		if aerr != nil {
			return nil, aerr
		}
		sr.AdminPublicKey = adminRef
		capsule.Spec.Secrets = &operatorv1alpha1.ConsensusSecrets{
			SecretResources: sr,
		}
	}

	return capsule, nil
}

// ReportConsensusCapsuleStatus reads the ConsensusCapsule's current status once
// and reports it — it does NOT wait or block. Install provisions the CR; whether
// the node then reaches Running depends on the network genesis (fresh networks are
// unblocked out-of-band by `consensus network genesis`) and the start policy
// (held-stopped nodes stay Stopped until `consensus node start`), so blocking here would
// wrongly time out. The step surfaces the phase plus the right next-step hint and
// always succeeds. A capsule whose current spec the operator has not read yet shows
// as "not reconciled yet", not as Pending. `consensus network genesis` waits for the
// nodes to become Active.
func ReportConsensusCapsuleStatus(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(ReportCapsuleStatusStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				// Reporting is best-effort; a read failure must not fail install.
				notify.As().StepDetail(ctx, stp, fmt.Sprintf("node %d: status unavailable (%v)", inputs.NodeId, err))
				return automa.StepSuccessReport(stp.Id())
			}

			apiVersion := kube.SoloOperatorAPIVersion
			capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)

			phase, _ := kc.GetResourceNestedString(ctx, apiVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName, "status", "phase")
			if phase == "" {
				phase = string(operatorv1alpha1.PhasePending)
			}
			reconciled := true
			if obj, found, err := kc.GetResource(ctx, apiVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName); err == nil && found {
				reconciled = capsuleReconciled(obj)
			}
			if !reconciled {
				phase = capsuleNotReconciledLabel
			}
			policy, _ := kc.GetResourceNestedString(ctx, apiVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName, "spec", "startPolicy")
			desired, _ := kc.GetResourceNestedString(ctx, apiVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName, "spec", "desiredRunState")
			held := consensusStopIntended(policy, desired)
			if policy == "" {
				policy = string(operatorv1alpha1.StartPolicyAuto) // CRD default is Auto
			}
			genesisExists, _ := kc.ResourceExists(ctx, "v1", "ConfigMap", inputs.Namespace, NetworkGenesisConfigMapName)

			// Pick the most actionable next step for the operator.
			var hint string
			switch {
			case !reconciled:
				hint = fmt.Sprintf("the solo-operator has not read the current spec yet — check: kubectl -n %s get consensuscapsule %s", inputs.Namespace, capsuleName)
			case !genesisExists:
				hint = fmt.Sprintf("awaiting network genesis — run 'solo-provisioner consensus network genesis --namespace %s'", inputs.Namespace)
			case held:
				hint = fmt.Sprintf("held stopped — run 'solo-provisioner consensus node start --experimental --namespace %s --node-id %d' to start it", inputs.Namespace, inputs.NodeId)
			case operatorv1alpha1.Phase(phase) == operatorv1alpha1.PhaseRunning || operatorv1alpha1.Phase(phase) == operatorv1alpha1.PhaseActive:
				hint = "running"
			case operatorv1alpha1.Phase(phase) == operatorv1alpha1.PhaseFailed:
				hint = fmt.Sprintf("Failed — inspect: kubectl -n %s describe consensuscapsule %s", inputs.Namespace, capsuleName)
			default:
				hint = fmt.Sprintf("starting — track with 'kubectl -n %s get consensuscapsule %s'", inputs.Namespace, capsuleName)
			}

			notify.As().StepDetail(ctx, stp, fmt.Sprintf("node %d: phase=%s (%s)", inputs.NodeId, phase, hint))
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				"phase":       phase,
				"startPolicy": policy,
				"heldStopped": strconv.FormatBool(held),
				"reconciled":  strconv.FormatBool(reconciled),
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Recording consensus node %d status (not started yet — see next steps)", inputs.NodeId))
			return ctx, nil
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Consensus node status recorded")
		})
}

// splitConsensusImage splits a full image reference "registry/path/name" into
// the operator's separate repository (registry + path) and imageName (the last
// path segment). The solo-operator requires a non-empty imageName and assembles
// the container image as repository/imageName:tag (see solo-operator
// docs/example/node0/consensus-capsule.yaml). When the reference has no slash the
// whole value is treated as the image name with an empty repository.
func splitConsensusImage(full string) (repository, imageName string) {
	full = strings.TrimSpace(full)
	if i := strings.LastIndex(full, "/"); i != -1 {
		return full[:i], full[i+1:]
	}
	return "", full
}

// buildSoftwareVersionSource turns an ImageSource into the operator's
// SoftwareVersionSource. Each registry gets its own pull secret, picked by host,
// and one verification entry per platform (sorted, so the output is stable).
// Returns nil when there is nothing to build. SelectionStrategy is left empty
// here; the caller sets it (weaver default = Sequential, or the user override).
func buildSoftwareVersionSource(src *models.ImageSource, pullSecrets models.PullSecretSelector) *operatorv1alpha1.SoftwareVersionSource {
	if src == nil || len(src.Repositories) == 0 || len(src.LayerHashes) == 0 {
		return nil
	}

	repos := make([]operatorv1alpha1.ImageRepository, 0, len(src.Repositories))
	for _, r := range src.Repositories {
		repos = append(repos, operatorv1alpha1.ImageRepository{
			Repository:       r.Repository,
			ImageName:        r.ImageName,
			ImageTag:         r.ImageTag,
			ImagePullSecrets: consensusImagePullSecrets(pullSecrets.SecretForHost(models.RegistryHost(r.Repository))),
		})
	}

	platforms := make([]string, 0, len(src.LayerHashes))
	for p := range src.LayerHashes {
		platforms = append(platforms, p)
	}
	sort.Strings(platforms)

	specs := make([]operatorv1alpha1.ImageVerificationSpec, 0, len(platforms))
	for _, p := range platforms {
		osName, arch, ok := strings.Cut(p, "/")
		if !ok || osName == "" || arch == "" || len(src.LayerHashes[p]) == 0 {
			continue
		}
		specs = append(specs, operatorv1alpha1.ImageVerificationSpec{
			OS:           osName,
			Architecture: arch,
			LayerHashes:  src.LayerHashes[p],
		})
	}
	if len(specs) == 0 {
		return nil
	}

	return &operatorv1alpha1.SoftwareVersionSource{
		ImageRepositories:     repos,
		ImageVerificationSpec: specs,
		// Carry the manifest's preferred strategy through; the caller still applies
		// the CLI override and the weaver default (Sequential) in that precedence.
		SelectionStrategy: src.SelectionStrategy,
	}
}

// existingConsensusSource reads the SoftwareVersionSource already set on the live
// ConsensusCapsule's consensus-node container, or nil when the CR or field is absent.
func existingConsensusSource(ctx context.Context, kc CapsuleKubeClient, namespace, name string) (*operatorv1alpha1.SoftwareVersionSource, error) {
	apiVersion := kube.SoloOperatorAPIVersion
	m, found, err := kc.GetResourceNestedMap(ctx, apiVersion, string(kube.KindConsensusCapsule), namespace, name,
		"spec", "podProperties", "containers", "consensusNode", "softwareVersionSource")
	if err != nil || !found {
		return nil, err
	}
	src := &operatorv1alpha1.SoftwareVersionSource{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, src); err != nil {
		return nil, errorx.IllegalFormat.Wrap(err, "decoding existing softwareVersionSource")
	}
	return src, nil
}

// consensusImagePullSecrets maps an optional image-pull secret name to the
// operator's ImagePullSecrets slice. An empty name yields nil (no secret —
// public images), otherwise a single LocalObjectReference the operator threads
// onto the pod and the node's ServiceAccount.
func consensusImagePullSecrets(name string) []corev1.LocalObjectReference {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return []corev1.LocalObjectReference{{Name: name}}
}

// valueOrDefault returns v when non-empty (after trimming), otherwise def.
func valueOrDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// buildConsensusResources parses the consensus-node container's CPU/memory limits
// and requests from inputs (falling back to the ConsensusDefault* values), returning
// an error on any invalid quantity so install fails with an actionable message
// rather than applying a malformed CR.
func buildConsensusResources(inputs models.ConsensusNodeInputs) (*corev1.ResourceRequirements, error) {
	parse := func(value, def, flag string) (resource.Quantity, error) {
		q, err := resource.ParseQuantity(valueOrDefault(value, def))
		if err != nil {
			return resource.Quantity{}, errorx.IllegalArgument.Wrap(err, "invalid quantity %q for %s", valueOrDefault(value, def), flag)
		}
		return q, nil
	}

	cpuLimit, err := parse(inputs.CPULimit, models.ConsensusDefaultCPULimit, "--cpu-limit")
	if err != nil {
		return nil, err
	}
	memLimit, err := parse(inputs.MemoryLimit, models.ConsensusDefaultMemoryLimit, "--memory-limit")
	if err != nil {
		return nil, err
	}
	cpuRequest, err := parse(inputs.CPURequest, models.ConsensusDefaultCPURequest, "--cpu-request")
	if err != nil {
		return nil, err
	}
	memRequest, err := parse(inputs.MemoryRequest, models.ConsensusDefaultMemoryRequest, "--memory-request")
	if err != nil {
		return nil, err
	}

	return &corev1.ResourceRequirements{
		Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: memLimit},
		Requests: corev1.ResourceList{corev1.ResourceCPU: cpuRequest, corev1.ResourceMemory: memRequest},
	}, nil
}

// applyConsensusVolumes resolves each data volume's backing from inputs.Volumes and
// sets the capsule's hostPath overrides (PodProperties.Volumes) and PVC specs
// (PersistentVolumeClaims). emptyDir-backed volumes are left to the operator default.
func applyConsensusVolumes(capsule *operatorv1alpha1.ConsensusCapsule, inputs models.ConsensusNodeInputs) error {
	var podVols *operatorv1alpha1.ConsensusPodVolumes
	var pvc *operatorv1alpha1.ConsensusPVCConfig
	dirOrCreate := corev1.HostPathDirectoryOrCreate

	for _, name := range models.ConsensusVolumeNames() {
		spec, err := inputs.Volumes.EffectiveSpec(name)
		if err != nil {
			return errx.Decorate(
				errorx.IllegalArgument.Wrap(err, "resolve volume %q", name),
				reasons.InvalidArgument,
				"Fix the --volume / --volumes-file entry for this volume")
		}
		switch spec.Type {
		case models.VolumeBackingEmptyDir:
			// operator default — nothing to set.
		case models.VolumeBackingHostPath:
			if podVols == nil {
				podVols = &operatorv1alpha1.ConsensusPodVolumes{}
			}
			setHostPathVolume(podVols, name, &corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: spec.Path, Type: &dirOrCreate},
				},
			})
		case models.VolumeBackingPVC:
			if pvc == nil {
				pvc = &operatorv1alpha1.ConsensusPVCConfig{}
			}
			q, err := resource.ParseQuantity(spec.Size)
			if err != nil {
				return errx.Decorate(
					errorx.IllegalArgument.Wrap(err, "invalid size %q for volume %q", spec.Size, name),
					reasons.InvalidArgument,
					"Provide a valid Kubernetes quantity (e.g. 100Gi, 500Gi)")
			}
			ps := &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.PersistentVolumeAccessMode(spec.AccessMode)},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: q},
				},
			}
			if spec.StorageClass != "" {
				sc := spec.StorageClass
				ps.StorageClassName = &sc
			}
			setPVCSpec(pvc, name, ps)
		}
	}
	if podVols != nil {
		capsule.Spec.PodProperties.Volumes = podVols
	}
	if pvc != nil {
		capsule.Spec.PersistentVolumeClaims = pvc
	}
	return nil
}

// setHostPathVolume assigns a hostPath override to the named field. `state` has no
// dedicated field, so it rides AdditionalVolumes (the operator replaces the built-in
// "state" volume by name). Names must equal the operator's VolumeType* identifiers.
func setHostPathVolume(v *operatorv1alpha1.ConsensusPodVolumes, name string, vol *corev1.Volume) {
	switch name {
	case models.ConsensusVolumeUpgrade:
		v.Upgrade = vol
	case models.ConsensusVolumeLogs:
		v.Logs = vol
	case models.ConsensusVolumeStats:
		v.Stats = vol
	case models.ConsensusVolumeSaved:
		v.Saved = vol
	case models.ConsensusVolumeState:
		v.AdditionalVolumes = append(v.AdditionalVolumes, *vol)
	case models.ConsensusVolumeBlocks, models.ConsensusVolumeRecords, models.ConsensusVolumeEvents:
		if v.Streams == nil {
			v.Streams = &operatorv1alpha1.ConsensusStreamVolumes{}
		}
		switch name {
		case models.ConsensusVolumeBlocks:
			v.Streams.Block = vol
		case models.ConsensusVolumeRecords:
			v.Streams.Record = vol
		case models.ConsensusVolumeEvents:
			v.Streams.Events = vol
		}
	}
}

// setPVCSpec assigns a PVC spec to the named field.
func setPVCSpec(c *operatorv1alpha1.ConsensusPVCConfig, name string, ps *corev1.PersistentVolumeClaimSpec) {
	switch name {
	case models.ConsensusVolumeUpgrade:
		c.Upgrade = ps
	case models.ConsensusVolumeLogs:
		c.Logs = ps
	case models.ConsensusVolumeStats:
		c.Stats = ps
	case models.ConsensusVolumeSaved:
		c.Saved = ps
	case models.ConsensusVolumeState:
		c.State = ps
	case models.ConsensusVolumeBlocks, models.ConsensusVolumeRecords, models.ConsensusVolumeEvents:
		if c.Streams == nil {
			c.Streams = &operatorv1alpha1.ConsensusPVCStreams{}
		}
		switch name {
		case models.ConsensusVolumeBlocks:
			c.Streams.Block = ps
		case models.ConsensusVolumeRecords:
			c.Streams.Record = ps
		case models.ConsensusVolumeEvents:
			c.Streams.Events = ps
		}
	}
}

// hostPathVolume pairs a hostpath-backed volume with its host directory.
type hostPathVolume struct {
	Name string
	Path string
}

// hostPathBackedVolumes returns every volume resolved to a hostPath backing (with its
// host dir) so the caller can create/chown the dirs. Empty when none are hostPath.
func hostPathBackedVolumes(inputs models.ConsensusNodeInputs) ([]hostPathVolume, error) {
	var out []hostPathVolume
	for _, name := range models.ConsensusVolumeNames() {
		spec, err := inputs.Volumes.EffectiveSpec(name)
		if err != nil {
			return nil, err
		}
		if spec.Type == models.VolumeBackingHostPath {
			out = append(out, hostPathVolume{Name: name, Path: spec.Path})
		}
	}
	return out, nil
}

// ConsensusHasHostPathVolumes reports whether any data volume resolves to a hostPath
// backing, so the install schedules EnsureConsensusHostPaths on this host.
func ConsensusHasHostPathVolumes(inputs models.ConsensusNodeInputs) bool {
	hp, err := hostPathBackedVolumes(inputs)
	return err == nil && len(hp) > 0
}

// EnsureConsensusHostPaths creates + chowns the hostPath directories for
// hostpath-backed volumes to the hedera uid/gid, so the consensus pod (uid 2000) can
// write them — kubelet applies no fsGroup ownership to hostPath. Runs before the
// capsule; chown needs root (fails with an actionable hint otherwise).
func EnsureConsensusHostPaths(inputs models.ConsensusNodeInputs) automa.Builder {
	// Fall back to the canonical hedera user/group (pkg/config, the single source of
	// "2000"). Hedera*Id() are strings; parse to int — the trusted constant can't fail.
	hederaUID, _ := strconv.Atoi(config.HederaUserId())
	hederaGID, _ := strconv.Atoi(config.HederaGroupId())
	uid := intOrDefault(inputs.HostPathUID, hederaUID)
	gid := intOrDefault(inputs.HostPathGID, hederaGID)
	return automa.NewStepBuilder().WithId(EnsureHostPathsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			vols, err := hostPathBackedVolumes(inputs)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalArgument.Wrap(err, "resolve host-path volumes"),
					reasons.InvalidArgument,
					"Fix the --volume / --volumes-file entries")))
			}
			for _, v := range vols {
				if err := os.MkdirAll(v.Path, 0o755); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.ExternalError.Wrap(err, "create host dir %s for the %s volume", v.Path, v.Name),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Run the install as root on the node's host, or pre-create %s", v.Path))))
				}
				if err := os.Chown(v.Path, uid, gid); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.ExternalError.Wrap(err, "chown host dir %s to %d:%d for the %s volume", v.Path, uid, gid, v.Name),
						reasons.PreconditionNotMet,
						fmt.Sprintf("chown needs root — run the install with sudo, or manually: sudo chown %d:%d %s", uid, gid, v.Path))))
				}
				logx.As().Info().Str("volume", v.Name).Str("path", v.Path).Int("uid", uid).Int("gid", gid).Msg("ensured consensus host path")
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Ensuring consensus node host directories")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to ensure consensus host directories")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Consensus host directories ready")
		})
}

// intOrDefault returns def when v is non-positive.
func intOrDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

// adminKeyReference returns the AdminPublicKey reference for the capsule, or nil
// when none was resolved. The install handler fills AdminKeySecret from the node's
// labelled secrets or from --admin-key-secret; a named secret must exist, because
// the operator fails genesis on a reference to a missing secret.
func adminKeyReference(ctx context.Context, kc CapsuleKubeClient, inputs models.ConsensusNodeInputs) (*operatorv1alpha1.KeyReference, error) {
	name := inputs.AdminKeySecret
	if name == "" {
		logx.As().Info().Msg("No admin public key secret; the capsule will not reference one")
		return nil, nil
	}
	exists, err := kc.ResourceExists(ctx, "v1", "Secret", inputs.Namespace, name)
	if err != nil {
		return nil, errx.Decorate(
			errorx.IllegalState.Wrap(err, "failed to check admin key Secret %s", name),
			reasons.PreconditionNotMet,
			"Verify cluster connectivity and that your kubeconfig has RBAC to read Secrets")
	}
	if !exists {
		return nil, errx.Decorate(
			errorx.IllegalState.New("admin key Secret %q not found in namespace %s", name, inputs.Namespace),
			reasons.PreconditionNotMet,
			"Create it with `consensus keys import --admin`, or drop --admin-key-secret")
	}
	return &operatorv1alpha1.KeyReference{SecretName: name, KeyName: cnkeys.FileAdminPublic}, nil
}
