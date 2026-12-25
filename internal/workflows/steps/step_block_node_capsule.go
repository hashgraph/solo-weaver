// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/blocknode"
	"github.com/hashgraph/solo-weaver/internal/featuregate"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/release"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

// Block-node steps that drive a HelmCapsule instead of the Helm SDK.
const (
	PrecheckBlockNodeStepId            = "precheck-block-node"
	PrecheckBlockNodeNotOperatorStepId = "precheck-block-node-not-operator-managed"
	EnsureBlockNodeOrbitStepId         = "ensure-block-node-orbit"
	CreateBlockNodeCapsuleStepId       = "create-block-node-capsule"
	WaitForBlockNodeCapsuleReadyStepId = "wait-block-node-capsule-ready"
	DeleteBlockNodeCapsuleStepId       = "delete-block-node-capsule"
	RecordBlockNodeServiceShapeStepId  = "record-block-node-service-shape"
	HealCiliumServiceShapeStepId       = "heal-cilium-on-service-shape-change"
	RecordBlockNodePodStepId           = "record-block-node-pod"
	RestartBlockNodeIfNotRolledStepId  = "restart-block-node-if-not-rolled"
)

// Cilium DaemonSet coordinates for the service-shape heal.
const (
	ciliumNamespace      = "kube-system"
	ciliumDaemonSet      = "cilium"
	ciliumRolloutTimeout = 5 * time.Minute
)

var blockNodeCapsuleReadyPollInterval = 5 * time.Second

// blockNodeCapsuleName is the HelmCapsule and Helm release name; defaults to "block-node".
func blockNodeCapsuleName(inputs models.BlockNodeInputs) string {
	return valueOrDefault(inputs.Release, "block-node")
}

// blockNodeOrbitName is the cluster-scoped Orbit the capsule references, one per namespace.
func blockNodeOrbitName(inputs models.BlockNodeInputs) string {
	return inputs.Namespace
}

// splitBlockNodeChart splits inputs into the capsule's chart repo and name; ChartName wins over Chart's last segment.
func splitBlockNodeChart(inputs models.BlockNodeInputs) (repo, chart string) {
	ref := strings.TrimSpace(inputs.Chart)
	if name := strings.TrimSpace(inputs.ChartName); name != "" {
		return strings.TrimSuffix(ref, "/"+name), name
	}
	if i := strings.LastIndex(ref, "/"); i != -1 {
		return ref[:i], ref[i+1:]
	}
	return ref, ref
}

// resolveCapsuleTimeout is --timeout, or the Helm default of 5m.
func resolveCapsuleTimeout(inputs models.BlockNodeInputs) time.Duration {
	if inputs.Timeout > 0 {
		return inputs.Timeout
	}
	return 5 * time.Minute
}

// buildBlockNodeHelmCapsule builds the HelmCapsule from inputs and the rendered values YAML.
func buildBlockNodeHelmCapsule(inputs models.BlockNodeInputs, valuesYAML []byte, valuesMode operatorv1alpha1.HelmValuesMode) (*operatorv1alpha1.HelmCapsule, error) {
	repo, chart := splitBlockNodeChart(inputs)
	component := operatorv1alpha1.HelmComponentBlockNode

	spec := operatorv1alpha1.HelmCapsuleSpec{
		Chart: operatorv1alpha1.HelmChartSpec{
			Repo:    repo,
			Chart:   chart,
			Version: inputs.ChartVersion,
		},
		ReleaseName: blockNodeCapsuleName(inputs),
		Component:   &component,
		OrbitRef:    &corev1.LocalObjectReference{Name: blockNodeOrbitName(inputs)},
		// Same options as the old Helm SDK call; maxAttempts 1 stops operator retries after a failure.
		Atomic:      true,
		Wait:        true,
		MaxAttempts: 1,
		ValuesMode:  valuesMode,
		Timeout:     &metav1.Duration{Duration: resolveCapsuleTimeout(inputs)},
	}

	if len(valuesYAML) > 0 {
		jsonBytes, err := yaml.YAMLToJSON(valuesYAML)
		if err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "failed to convert block node values to JSON for the HelmCapsule")
		}
		spec.Values = &apiextv1.JSON{Raw: jsonBytes}
	}

	return &operatorv1alpha1.HelmCapsule{
		TypeMeta: metav1.TypeMeta{
			APIVersion: kube.SoloOperatorAPIVersion,
			Kind:       string(kube.KindHelmCapsule),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      blockNodeCapsuleName(inputs),
			Namespace: inputs.Namespace,
		},
		Spec: spec,
	}, nil
}

// freshRetryAnnotation makes each apply a new attempt, so a re-run after a failure is not stuck on exhausted retries.
func freshRetryAnnotation() map[string]string {
	return map[string]string{operatorv1alpha1.HelmCapsuleRetryAnnotation: time.Now().UTC().Format(time.RFC3339Nano)}
}

// PrecheckBlockNodeNotOperatorManaged guards the direct-Helm path: an operator-managed block node would revert any out-of-band Helm change, so it is refused.
func PrecheckBlockNodeNotOperatorManaged(inputs models.BlockNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(PrecheckBlockNodeNotOperatorStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			crdName := string(kube.KindHelmCapsule)
			crdExists, err := kc.ResourceExists(ctx, "apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "helmcapsules."+kube.SoloOperatorGroup)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check the %s CRD", crdName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to read CustomResourceDefinitions")))
			}
			if !crdExists {
				return automa.StepSuccessReport(stp.Id())
			}

			name := blockNodeCapsuleName(inputs)
			exists, err := kc.ResourceExists(ctx, kube.SoloOperatorAPIVersion, crdName, inputs.Namespace, name)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check HelmCapsule %s", name),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for reading HelmCapsule resources")))
			}
			if exists {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.New("block node is managed by solo-operator (HelmCapsule %q exists); direct Helm management is disabled for it", name),
					reasons.PreconditionNotMet,
					featuregate.OptInHint(featuregate.BlockNodeOperatorManaged)+" to manage it through solo-operator")))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking block node is not operator-managed")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block node is operator-managed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node is not operator-managed")
		})
}

// PrecheckBlockNode fails when the HelmCapsule already exists, unless --force.
func PrecheckBlockNode(inputs models.BlockNodeInputs, force bool, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(PrecheckBlockNodeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			apiVersion := kube.SoloOperatorAPIVersion
			name := blockNodeCapsuleName(inputs)

			exists, err := kc.ResourceExists(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check HelmCapsule %s", name),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for reading HelmCapsule resources")))
			}

			if exists && !force {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.New("block node is already installed (HelmCapsule %q exists); cannot install again — pass --force to re-apply", name),
					reasons.PreconditionNotMet,
					"Pass --force to re-apply the install over the existing block node",
					"Or use 'solo-provisioner block node uninstall' first",
					"Or use 'solo-provisioner block node upgrade' to move to a new chart version")))
			}
			if exists {
				logx.As().Warn().Msgf("HelmCapsule %q already exists — re-applying because --force was passed", name)
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking block node not already installed")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block node already installed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node install guard passed")
		})
}

// BlockNodeOperatorManagedNotice returns a notice when a HelmCapsule manages the block node, else ""; errors count as none.
func BlockNodeOperatorManagedNotice(ctx context.Context, namespace, release string, provider CapsuleKubeProvider) string {
	if namespace == "" {
		return ""
	}
	kc, err := provider(ctx)
	if err != nil {
		return ""
	}
	name := valueOrDefault(release, "block-node")
	exists, err := kc.ResourceExists(ctx, kube.SoloOperatorAPIVersion, string(kube.KindHelmCapsule), namespace, name)
	if err != nil || !exists {
		return ""
	}
	return fmt.Sprintf("block node is managed by solo-operator (HelmCapsule %s/%s); %s to upgrade, reconfigure, reset or uninstall it",
		namespace, name, featuregate.OptInHint(featuregate.BlockNodeOperatorManaged))
}

// EnsureBlockNodeOrbit creates the empty Orbit the capsule references; it is reused, never rolled back or deleted, as it may be shared.
func EnsureBlockNodeOrbit(inputs models.BlockNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(EnsureBlockNodeOrbitStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			orbitName := blockNodeOrbitName(inputs)
			apiVersion := kube.SoloOperatorAPIVersion

			exists, err := kc.ResourceExists(ctx, apiVersion, string(kube.KindOrbit), "", orbitName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to check Orbit %s", orbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to read the cluster-scoped solo-operator Orbit CR")))
			}

			if exists {
				logx.As().Info().Str("orbit", orbitName).Msg("Orbit already exists, skipping creation")
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
					AlreadyInstalled: "true",
				}))
			}

			orbit := &operatorv1alpha1.Orbit{
				TypeMeta: metav1.TypeMeta{
					APIVersion: apiVersion,
					Kind:       string(kube.KindOrbit),
				},
				ObjectMeta: metav1.ObjectMeta{Name: orbitName},
			}

			if err := kc.ApplyTyped(ctx, orbit); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to apply Orbit %s", orbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to create/update the cluster-scoped solo-operator Orbit CR",
					"Check the solo-operator is installed and running")))
			}

			logx.As().Info().Str("orbit", orbitName).Msg("Orbit created successfully")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				InstalledByThisStep: "true",
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Ensuring Orbit CR for block node")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to ensure Orbit CR")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Orbit CR ensured")
		})
}

// blockNodeMigration marks an upgrade that ran a breaking-version storage migration.
type blockNodeMigration struct {
	applied           bool
	orphanStatefulSet func(context.Context) error
	cleanupStorage    func(context.Context)
}

// CreateBlockNodeCapsule applies the HelmCapsule; legacy is the release being adopted, restore records the pre-apply spec.
func CreateBlockNodeCapsule(inputs models.BlockNodeInputs, valuesFn func(context.Context) ([]byte, error), reuseValues bool, legacy func() (*release.Release, error), restore *blockNodeCapsuleRestore, mig *blockNodeMigration, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(CreateBlockNodeCapsuleStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			valuesYAML, err := valuesFn(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to render block node Helm values"),
					reasons.InvalidArgument,
					"Check the --values file and the resolved storage/retention/plugin settings")))
			}

			live, err := getBlockNodeCapsule(ctx, kc, inputs)
			var previous *operatorv1alpha1.HelmCapsuleSpec
			if err == nil {
				previous, err = previousBlockNodeCapsuleSpec(live, inputs, legacy)
			}
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to read the deployed block node"),
					reasons.PreconditionNotMet,
					fmt.Sprintf("Check the capsule: kubectl -n %s get helmcapsule %s -o yaml", inputs.Namespace, blockNodeCapsuleName(inputs)),
					fmt.Sprintf("Check the release: helm get values %s -n %s", blockNodeCapsuleName(inputs), inputs.Namespace))))
			}
			if restore != nil {
				restore.spec, restore.captured = previous, true
			}

			// --no-restart: keep the deployed config-hash so the pod template does not change.
			if inputs.NoRestart {
				valuesYAML, err = blocknode.SetConfigHash(valuesYAML, deployedConfigHash(previous))
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(err, "failed to preserve deployed config hash for --no-restart"),
						reasons.Internal,
						"Retry without --no-restart to apply the configuration and roll the pod")))
				}
			}

			breaking := mig != nil && mig.applied
			// Reuse drops keys the new chart adds.
			valuesMode := operatorv1alpha1.HelmValuesModeReset
			if reuseValues && !breaking {
				valuesMode = operatorv1alpha1.HelmValuesModeResetThenReuse
			}
			capsule, err := buildBlockNodeHelmCapsule(inputs, valuesYAML, valuesMode)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					err, reasons.InvalidArgument,
					"Check the rendered block node values and --chart-repo/--chart-version")))
			}

			capsule.Annotations = freshRetryAnnotation()
			if restore != nil {
				restore.before = capsuleAttemptOf(live, capsule)
			}

			applyHints := []string{
				"Verify cluster connectivity and that your kubeconfig has RBAC to create/update solo-operator HelmCapsule CRs",
				"If the operator rejected the capsule (admission), read its message — a missing orbitRef or an invalid chart ref/version is the usual cause",
			}
			// volumeClaimTemplates are immutable.
			if breaking {
				// Validate first: a rejected apply after the orphan-delete would leave no StatefulSet.
				if err := kc.ApplyTyped(ctx, capsule, kube.WithDryRun()); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(err, "HelmCapsule %s failed server-side validation", capsule.Name),
						reasons.PreconditionNotMet, applyHints...)))
				}
				if err := mig.orphanStatefulSet(ctx); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err, reasons.PreconditionNotMet,
						fmt.Sprintf("Check the StatefulSet: kubectl -n %s get statefulset %s%s", inputs.Namespace, blockNodeCapsuleName(inputs), blocknode.ResourceNameSuffix))))
				}
				if restore != nil {
					restore.orphanStatefulSet, restore.cleanupStorage = mig.orphanStatefulSet, mig.cleanupStorage
				}
				applyHints = append(applyHints, fmt.Sprintf("The StatefulSet %s%s was already removed and its pods keep running unmanaged: re-run this command to recreate it", blockNodeCapsuleName(inputs), blocknode.ResourceNameSuffix))
			}

			if err := kc.ApplyTyped(ctx, capsule); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to apply HelmCapsule %s", capsule.Name),
					reasons.PreconditionNotMet, applyHints...)))
			}

			logx.As().Info().Str("name", capsule.Name).Str("namespace", capsule.Namespace).Msg("HelmCapsule applied successfully")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				InstalledByThisStep: "true",
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Applying block node HelmCapsule")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to apply block node HelmCapsule")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node HelmCapsule applied")
		})
}

// deployedConfigHash is the config-hash pod annotation of the previous spec, or empty.
func deployedConfigHash(spec *operatorv1alpha1.HelmCapsuleSpec) string {
	if spec == nil || spec.Values == nil {
		return ""
	}
	var values struct {
		PodAnnotations map[string]any `json:"podAnnotations"`
	}
	if err := json.Unmarshal(spec.Values.Raw, &values); err != nil {
		return ""
	}
	hash, _ := values.PodAnnotations[blocknode.ConfigHashAnnotation].(string)
	return hash
}

// getBlockNodeCapsule reads the whole HelmCapsule in one GET; nil when absent.
func getBlockNodeCapsule(ctx context.Context, kc CapsuleKubeClient, inputs models.BlockNodeInputs) (map[string]any, error) {
	obj, _, err := kc.GetResourceNestedMap(ctx, kube.SoloOperatorAPIVersion, string(kube.KindHelmCapsule), inputs.Namespace, blockNodeCapsuleName(inputs))
	return obj, err
}

// previousBlockNodeCapsuleSpec is the live capsule's spec, or one rebuilt from the legacy release; nil if neither.
func previousBlockNodeCapsuleSpec(capsule map[string]any, inputs models.BlockNodeInputs, legacy func() (*release.Release, error)) (*operatorv1alpha1.HelmCapsuleSpec, error) {
	if capsule != nil {
		specMap, _, _ := unstructured.NestedMap(capsule, "spec")
		var spec operatorv1alpha1.HelmCapsuleSpec
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(specMap, &spec); err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "failed to decode HelmCapsule %s spec", blockNodeCapsuleName(inputs))
		}
		return &spec, nil
	}

	rel, err := legacy()
	if err != nil || rel == nil {
		return nil, err
	}
	prev := inputs
	if rel.Chart != nil && rel.Chart.Metadata != nil {
		prev.ChartVersion = rel.Chart.Metadata.Version
	}
	var valuesYAML []byte
	if len(rel.Config) > 0 {
		if valuesYAML, err = yaml.Marshal(rel.Config); err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "failed to encode the Helm release values")
		}
	}
	adopted, err := buildBlockNodeHelmCapsule(prev, valuesYAML, operatorv1alpha1.HelmValuesModeReset)
	if err != nil {
		return nil, err
	}
	logx.As().Info().Str("release", rel.Name).Str("namespace", inputs.Namespace).
		Msg("No HelmCapsule yet; adopting the existing Helm release")
	return &adopted.Spec, nil
}

// blockNodeCapsuleRestore passes the pre-apply spec from Create to Wait.
type blockNodeCapsuleRestore struct {
	captured          bool
	spec              *operatorv1alpha1.HelmCapsuleSpec
	orphanStatefulSet func(context.Context) error
	cleanupStorage    func(context.Context)
	before            capsuleAttempt
}

// apply restores the pre-apply spec, or deletes the capsule if none existed, so the operator stops retrying.
func (r *blockNodeCapsuleRestore) apply(ctx context.Context, kc CapsuleKubeClient, inputs models.BlockNodeInputs) error {
	name := blockNodeCapsuleName(inputs)
	if r.spec == nil {
		if _, err := kc.DeleteResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindHelmCapsule), inputs.Namespace, name); err != nil {
			return err
		}
		return waitForResourceGone(ctx, kc, kube.SoloOperatorAPIVersion, string(kube.KindHelmCapsule), inputs.Namespace, name, nil)
	}

	capsule := &operatorv1alpha1.HelmCapsule{
		TypeMeta:   metav1.TypeMeta{APIVersion: kube.SoloOperatorAPIVersion, Kind: string(kube.KindHelmCapsule)},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: inputs.Namespace, Annotations: freshRetryAnnotation()},
		Spec:       *r.spec,
	}
	// Reuse would merge the previous values over the failed release's, which cannot unset keys.
	capsule.Spec.ValuesMode = operatorv1alpha1.HelmValuesModeReset

	if r.orphanStatefulSet != nil {
		if err := r.orphanStatefulSet(ctx); err != nil {
			logx.As().Warn().Err(err).Str("name", name).Msg("Failed to delete the StatefulSet before restoring the previous chart, continuing")
		}
		// The operator skips Helm for an unchanged values hash, which would not recreate the StatefulSet.
		values, err := withRestoreNonce(capsule.Spec.Values)
		if err != nil {
			return err
		}
		capsule.Spec.Values = values
	}

	live, err := getBlockNodeCapsule(ctx, kc, inputs)
	if err != nil {
		return err
	}
	before := capsuleAttemptOf(live, capsule)
	if err := kc.ApplyTyped(ctx, capsule); err != nil {
		return err
	}
	if _, err := waitForBlockNodeCapsule(ctx, kc, inputs, before); err != nil {
		return err
	}
	if r.orphanStatefulSet == nil {
		return nil
	}

	sts := name + blocknode.ResourceNameSuffix
	exists, err := kc.ResourceExists(ctx, "apps/v1", string(kube.KindStatefulSet), inputs.Namespace, sts)
	if err != nil {
		return err
	}
	if !exists {
		return errorx.IllegalState.New("the previous block node spec is ready, but StatefulSet %s was not recreated", sts)
	}
	if r.cleanupStorage != nil {
		r.cleanupStorage(ctx)
	}
	return nil
}

// restoreNonceKey is a top-level value the chart ignores; a new value makes the operator run Helm.
const restoreNonceKey = "soloProvisionerRestore"

func withRestoreNonce(values *apiextv1.JSON) (*apiextv1.JSON, error) {
	merged := map[string]any{}
	if values != nil && len(values.Raw) > 0 {
		if err := json.Unmarshal(values.Raw, &merged); err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "failed to decode the previous block node values")
		}
	}
	merged[restoreNonceKey] = time.Now().UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, errorx.IllegalFormat.Wrap(err, "failed to encode the restored block node values")
	}
	return &apiextv1.JSON{Raw: raw}, nil
}

// WaitForBlockNodeCapsuleReady waits for Ready at the current generation; on failure it restores the previous spec.
func WaitForBlockNodeCapsuleReady(inputs models.BlockNodeInputs, restore *blockNodeCapsuleRestore, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitForBlockNodeCapsuleReadyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			var before capsuleAttempt
			if restore != nil {
				before = restore.before
			}
			phase, err := waitForBlockNodeCapsule(ctx, kc, inputs, before)
			if err == nil {
				notify.As().StepDetail(ctx, stp, fmt.Sprintf("block node ready (phase=%s)", phase))
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{"phase": phase}))
			}

			name := blockNodeCapsuleName(inputs)
			hints := []string{fmt.Sprintf("Inspect the capsule: kubectl -n %s describe helmcapsule %s", inputs.Namespace, name)}
			if errorx.IsOfType(err, errorx.TimeoutElapsed) {
				hints = append(hints, "Raise --timeout if the block node legitimately needs longer to start")
				if diag := blocknode.PodDiagnostics(ctx, kc, inputs.Namespace, "app.kubernetes.io/instance="+name); len(diag) > 0 {
					hints = append(hints, "Pod state at timeout:")
					hints = append(hints, diag...)
				}
			} else {
				hints = append(hints, "Check the block node pod and events for the underlying failure")
			}
			switch {
			case restore == nil || !restore.captured:
			case operatorv1alpha1.Phase(phase) == operatorv1alpha1.PhaseRunning:
				hints = append(hints, fmt.Sprintf("The operator is still applying the change, so the previous spec was not restored: watch it with kubectl -n %s get helmcapsule %s -w", inputs.Namespace, name))
			default:
				if rerr := restore.apply(ctx, kc, inputs); rerr != nil {
					logx.As().Warn().Err(rerr).Str("name", name).Msg("Failed to restore the previous block node spec")
					hints = append(hints, "Restoring the previous block node spec also failed, so the operator keeps retrying: fix or delete the HelmCapsule")
				} else {
					hints = append(hints, "The previous block node spec was restored, so the operator no longer retries the failed change")
				}
			}
			return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err, reasons.PreconditionNotMet, hints...)))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Waiting for block node to become ready")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Block node did not become ready")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node is ready")
		})
}

// capsuleWaitGrace lets the operator's own Helm timeout expire first, so its error reaches status.lastFailure.
var capsuleWaitGrace = time.Minute

// capsuleAttempt is the live status an apply starts from and the retry token it applies with.
type capsuleAttempt struct {
	token          string
	failedHash     string
	failedAttempts int64
	ready          string
}

func capsuleAttemptOf(live map[string]any, applied *operatorv1alpha1.HelmCapsule) capsuleAttempt {
	failedHash, _, _ := unstructured.NestedString(live, "status", "failedHash")
	failedAttempts, _, _ := unstructured.NestedInt64(live, "status", "failedAttempts")
	return capsuleAttempt{
		token:          applied.Annotations[operatorv1alpha1.HelmCapsuleRetryAnnotation],
		failedHash:     failedHash,
		failedAttempts: failedAttempts,
		ready:          capsuleReadyMessage(live),
	}
}

// helmFailed is true once the operator records a failed Helm run under this apply's retry token.
func (a capsuleAttempt) helmFailed(failedHash string) bool {
	return a.token != "" && strings.HasSuffix(failedHash, "/"+a.token)
}

// failedBeforeHelm is true when the operator failed without a Helm run (no new failedHash), seen as a new Ready condition.
func (a capsuleAttempt) failedBeforeHelm(capsule map[string]any) bool {
	now := capsuleAttemptOf(capsule, &operatorv1alpha1.HelmCapsule{})
	return now.failedHash == a.failedHash && now.failedAttempts == a.failedAttempts && now.ready != a.ready
}

// waitForBlockNodeCapsule polls until the apply that started from before is Ready or has failed; Running is not ready.
func waitForBlockNodeCapsule(ctx context.Context, kc CapsuleKubeClient, inputs models.BlockNodeInputs, before capsuleAttempt) (string, error) {
	name := blockNodeCapsuleName(inputs)
	// Atomic: a failed upgrade's rollback can take a second timeout.
	deadline := time.Now().Add(2*resolveCapsuleTimeout(inputs) + capsuleWaitGrace)

	var phase, lastFailure, readyMessage string
	var readErr error
	for {
		capsule, err := getBlockNodeCapsule(ctx, kc, inputs)
		switch {
		case err != nil && !kube.IsTransientAPIError(err):
			return phase, errorx.ExternalError.Wrap(err, "failed to read block node HelmCapsule %q", name)
		case err != nil:
			readErr = err
		case capsule == nil:
			return phase, errorx.IllegalState.New("block node HelmCapsule %q was deleted while waiting for it", name)
		default:
			readErr = nil
			phase, _, _ = unstructured.NestedString(capsule, "status", "phase")
			generation, _, _ := unstructured.NestedInt64(capsule, "metadata", "generation")
			observed, _, _ := unstructured.NestedInt64(capsule, "status", "observedGeneration")
			current := generation > 0 && observed >= generation
			failedHash, _, _ := unstructured.NestedString(capsule, "status", "failedHash")
			helmFailed := before.helmFailed(failedHash)
			if helmFailed {
				lastFailure, _, _ = unstructured.NestedString(capsule, "status", "lastFailure")
			}
			readyMessage = capsuleReadyMessage(capsule)

			failed := current && operatorv1alpha1.Phase(phase) == operatorv1alpha1.PhaseFailed
			switch {
			case current && capsuleReady(capsule):
				return phase, nil
			case failed && (helmFailed || before.failedBeforeHelm(capsule)):
				releaseStatus, _, _ := unstructured.NestedString(capsule, "status", "releaseStatus")
				cause := lastFailure
				if cause == "" {
					cause = readyMessage
				}
				return phase, errorx.IllegalState.New("block node HelmCapsule %q reported phase=Failed (releaseStatus=%q): %s", name, releaseStatus, cause)
			}
		}

		if time.Now().After(deadline) {
			details := []string{fmt.Sprintf("last phase=%q", phase)}
			if lastFailure != "" {
				details = append(details, "last failure: "+lastFailure)
			}
			if readyMessage != "" {
				details = append(details, "ready condition: "+readyMessage)
			}
			if readErr != nil {
				details = append(details, "last read error: "+readErr.Error())
			}
			return phase, errorx.TimeoutElapsed.New("timed out waiting for block node HelmCapsule %q to become ready (%s)", name, strings.Join(details, "; "))
		}

		select {
		case <-ctx.Done():
			return phase, errorx.IllegalState.Wrap(ctx.Err(), "waiting for block node HelmCapsule %q was cancelled", name)
		case <-time.After(blockNodeCapsuleReadyPollInterval):
		}
	}
}

func readyCondition(capsule map[string]any) map[string]any {
	conditions, _, _ := unstructured.NestedSlice(capsule, "status", "conditions")
	for _, c := range conditions {
		if cond, ok := c.(map[string]any); ok && cond["type"] == "Ready" {
			return cond
		}
	}
	return nil
}

func capsuleReady(capsule map[string]any) bool {
	return readyCondition(capsule)["status"] == string(metav1.ConditionTrue)
}

func capsuleReadyMessage(capsule map[string]any) string {
	cond := readyCondition(capsule)
	reason, _ := cond["reason"].(string)
	message, _ := cond["message"].(string)
	return strings.TrimSpace(reason + " " + message)
}

// DeleteBlockNodeCapsule deletes only the CR (the operator uninstalls the release); PVs and PVCs stay.
func DeleteBlockNodeCapsule(inputs models.BlockNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(DeleteBlockNodeCapsuleStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			apiVersion := kube.SoloOperatorAPIVersion
			name := blockNodeCapsuleName(inputs)

			existed, err := kc.DeleteResource(ctx, apiVersion, string(kube.KindHelmCapsule), inputs.Namespace, name)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to delete HelmCapsule %s", name),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to delete solo-operator HelmCapsule CRs")))
			}

			if !existed {
				logx.As().Info().Str("name", name).Msg("HelmCapsule not found, nothing to delete")
			} else {
				logx.As().Info().Str("name", name).Msg("HelmCapsule deleted; operator will uninstall the Helm release")
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Removing block node HelmCapsule")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to remove block node HelmCapsule")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node HelmCapsule removed")
		})
}

// blockNodePods is the set of block node pod UIDs recorded before a reconfigure.
type blockNodePods struct {
	uids     map[string]bool
	recorded bool
}

// BlockNodePodRestartGuard restarts the block node pod after a reconfigure unless the apply already rolled it.
func BlockNodePodRestartGuard(inputs models.BlockNodeInputs, provider CapsuleKubeProvider) (record, restart automa.Builder) {
	getManager := newBlockNodeManagerProvider(inputs)
	pods := &blockNodePods{}
	return recordBlockNodePods(inputs, provider, pods), restartBlockNodeIfNotRolled(inputs, provider, pods, func(ctx context.Context) error {
		manager, err := getManager()
		if err != nil {
			return err
		}
		return restartBlockNodePod(ctx, manager)
	})
}

func restartBlockNodePod(ctx context.Context, manager *blocknode.Manager) error {
	if err := manager.ScaleStatefulSet(ctx, 0); err != nil {
		return err
	}
	if err := manager.WaitForPodsTerminated(ctx); err != nil {
		return err
	}
	if err := manager.ScaleStatefulSet(ctx, 1); err != nil {
		return err
	}
	return manager.WaitForPodReady(ctx)
}

func blockNodePodUIDs(ctx context.Context, kc CapsuleKubeClient, inputs models.BlockNodeInputs) (map[string]bool, error) {
	list, err := kc.List(ctx, kube.KindPod, inputs.Namespace, kube.WaitOptions{LabelSelector: "app.kubernetes.io/instance=" + blockNodeCapsuleName(inputs)})
	if err != nil {
		return nil, err
	}
	uids := map[string]bool{}
	if list != nil {
		for i := range list.Items {
			uids[string(list.Items[i].GetUID())] = true
		}
	}
	return uids, nil
}

func recordBlockNodePods(inputs models.BlockNodeInputs, provider CapsuleKubeProvider, pods *blockNodePods) automa.Builder {
	return automa.NewStepBuilder().WithId(RecordBlockNodePodStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Pod restart guard: cannot reach cluster; the pod will be restarted")
				return automa.StepSuccessReport(stp.Id())
			}
			uids, err := blockNodePodUIDs(ctx, kc, inputs)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Pod restart guard: cannot list block node pods; the pod will be restarted")
				return automa.StepSuccessReport(stp.Id())
			}
			pods.uids, pods.recorded = uids, true
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Recording block node pod")
			return ctx, nil
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node pod recorded")
		})
}

func restartBlockNodeIfNotRolled(inputs models.BlockNodeInputs, provider CapsuleKubeProvider, pods *blockNodePods, restart func(context.Context) error) automa.Builder {
	return automa.NewStepBuilder().WithId(RestartBlockNodeIfNotRolledStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if pods.recorded && blockNodePodRolled(ctx, provider, inputs, pods.uids) {
				notify.As().StepDetail(ctx, stp, "Block node pod already restarted by the configuration change")
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{"restarted": "false"}))
			}
			if err := restart(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to restart the block node pod"),
					reasons.PreconditionNotMet,
					fmt.Sprintf("Check the pod: kubectl -n %s get pods -l app.kubernetes.io/instance=%s", inputs.Namespace, blockNodeCapsuleName(inputs)),
					fmt.Sprintf("Scale it back up if it stayed down: kubectl -n %s scale statefulset %s --replicas=1", inputs.Namespace, inputs.Release+blocknode.ResourceNameSuffix))))
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{"restarted": "true"}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Restarting Block Node pod")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to restart Block Node pod")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node pod restarted")
		})
}

// blockNodePodRolled reports whether every current pod is new; an unreadable or empty list counts as not rolled.
func blockNodePodRolled(ctx context.Context, provider CapsuleKubeProvider, inputs models.BlockNodeInputs, before map[string]bool) bool {
	kc, err := provider(ctx)
	if err != nil {
		return false
	}
	after, err := blockNodePodUIDs(ctx, kc, inputs)
	if err != nil || len(after) == 0 {
		return false
	}
	for uid := range after {
		if before[uid] {
			return false
		}
	}
	return true
}

// blockNodeServiceShape is the Service signature recorded before an upgrade.
type blockNodeServiceShape struct {
	before   string
	recorded bool
}

// BlockNodeServiceShapeGuard restarts Cilium after a Service type change, which it would otherwise blackhole.
func BlockNodeServiceShapeGuard(inputs models.BlockNodeInputs, provider CapsuleKubeProvider) (record, heal automa.Builder) {
	shape := &blockNodeServiceShape{}
	return recordBlockNodeServiceShape(inputs, provider, shape), healCiliumOnServiceShapeChange(inputs, provider, shape)
}

func recordBlockNodeServiceShape(inputs models.BlockNodeInputs, provider CapsuleKubeProvider, shape *blockNodeServiceShape) automa.Builder {
	return automa.NewStepBuilder().WithId(RecordBlockNodeServiceShapeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Service-shape guard: cannot reach cluster to record shape; skipping")
				return automa.StepSuccessReport(stp.Id())
			}
			sig, err := blockNodeServiceSignature(ctx, kc, inputs)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Service-shape guard: could not record deployed Service shape; skipping")
				return automa.StepSuccessReport(stp.Id())
			}
			shape.before = sig
			shape.recorded = true
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Recording block node Service shape")
			return ctx, nil
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node Service shape recorded")
		})
}

func healCiliumOnServiceShapeChange(inputs models.BlockNodeInputs, provider CapsuleKubeProvider, shape *blockNodeServiceShape) automa.Builder {
	return automa.NewStepBuilder().WithId(HealCiliumServiceShapeStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if !shape.recorded {
				// Couldn't record the before-shape; the reachability probe is the safety net.
				return automa.StepSuccessReport(stp.Id())
			}
			kc, err := provider(ctx)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Service-shape guard: cannot reach cluster to compare shape; skipping")
				return automa.StepSuccessReport(stp.Id())
			}
			after, err := blockNodeServiceSignature(ctx, kc, inputs)
			if err != nil {
				logx.As().Debug().Err(err).Msg("Service-shape guard: could not read current Service shape; skipping")
				return automa.StepSuccessReport(stp.Id())
			}
			if after == shape.before {
				return automa.StepSuccessReport(stp.Id())
			}

			logx.As().Info().
				Str("before", shape.before).
				Str("after", after).
				Msg("Block node Service shape changed; restarting Cilium to rebuild eBPF LoadBalancer entries")

			if err := restartCiliumDaemonSet(ctx, kc); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to restart Cilium after a block node Service shape change"),
					reasons.PreconditionNotMet,
					"Restart Cilium manually so it rebuilds the LoadBalancer entry: kubectl rollout restart ds/cilium -n kube-system",
					"Then verify external reachability to the block node LoadBalancer IP")))
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{"ciliumRestarted": "true"}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking block node Service shape for Cilium reconcile")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to heal Cilium after a Service shape change")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block node Service shape checked")
		})
}

// blockNodeServiceSignature is a sorted "name:spec.type" list of the block node's Services.
func blockNodeServiceSignature(ctx context.Context, kc CapsuleKubeClient, inputs models.BlockNodeInputs) (string, error) {
	opts := kube.WaitOptions{LabelSelector: "app.kubernetes.io/instance=" + blockNodeCapsuleName(inputs)}
	list, err := kc.List(ctx, kube.KindService, inputs.Namespace, opts)
	if err != nil {
		return "", err
	}
	entries := make([]string, 0, len(list.Items))
	for i := range list.Items {
		t, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "type")
		entries = append(entries, list.Items[i].GetName()+":"+t)
	}
	sort.Strings(entries)
	return strings.Join(entries, ";"), nil
}

// restartCiliumDaemonSet rolls the DaemonSet and waits for the rollout.
func restartCiliumDaemonSet(ctx context.Context, kc CapsuleKubeClient) error {
	if err := kc.RolloutRestart(ctx, kube.KindDaemonSet, ciliumNamespace, ciliumDaemonSet); err != nil {
		return err
	}
	return kc.WaitForResource(ctx, kube.KindDaemonSet, ciliumNamespace, ciliumDaemonSet, ciliumDaemonSetRolledOut, ciliumRolloutTimeout)
}

// ciliumDaemonSetRolledOut is true once the rollout is observed, updated and ready.
func ciliumDaemonSetRolledOut(obj *unstructured.Unstructured, err error) (bool, error) {
	if err != nil || obj == nil {
		return false, nil
	}
	generation, _, _ := unstructured.NestedInt64(obj.Object, "metadata", "generation")
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	desired, _, _ := unstructured.NestedInt64(obj.Object, "status", "desiredNumberScheduled")
	updated, _, _ := unstructured.NestedInt64(obj.Object, "status", "updatedNumberScheduled")
	ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "numberReady")
	return observed >= generation && desired > 0 && updated == desired && ready == desired, nil
}
