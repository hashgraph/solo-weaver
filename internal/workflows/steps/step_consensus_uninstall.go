// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	ReleaseConsensusPVCsStepId     = "release-consensus-pvcs"
	DeleteConsensusCapsuleStepId   = "delete-consensus-capsule"
	DeleteConsensusConfigCRsStepId = "delete-consensus-config-crs"
	DeleteOrbitIfLastStepId        = "delete-orbit-if-last"

	// OrbitDeletedByThisStep records whether DeleteOrbitIfLast removed the Orbit.
	OrbitDeletedByThisStep = "orbitDeleted"
)

// Variables, not constants, so tests can shorten the wait.
var (
	resourceDeletePollInterval = 2 * time.Second
	resourceDeleteTimeout      = 5 * time.Minute
)

// ReleaseConsensusPVCs removes the ConsensusCapsule ownerReference from the node's PVCs. The operator
// makes the capsule their controller, so the capsule delete would otherwise garbage-collect the node's data.
func ReleaseConsensusPVCs(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(ReleaseConsensusPVCsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)

			released, err := releaseCapsulePVCs(ctx, kc, inputs.Namespace, capsuleName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err,
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for listing and updating PersistentVolumeClaims",
					fmt.Sprintf("Inspect the owners: kubectl -n %s get pvc -o custom-columns=NAME:.metadata.name,OWNERS:.metadata.ownerReferences", inputs.Namespace),
					"Re-run uninstall; the capsule is not deleted until its PVCs are released")))
			}

			logx.As().Info().Str("capsule", capsuleName).Strs("pvcs", released).Msg("PVCs released from ConsensusCapsule")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				"releasedCount": fmt.Sprintf("%d", len(released)),
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Keeping consensus node %d PVCs", inputs.NodeId))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to release PVCs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "PVCs released")
		})
}

// releaseCapsulePVCs removes the capsule ownerReference from each PVC in the namespace that has it,
// and returns the names of the PVCs it released.
func releaseCapsulePVCs(ctx context.Context, kc CapsuleKubeClient, namespace, capsuleName string) ([]string, error) {
	capsuleKind := string(kube.KindConsensusCapsule)

	list, err := kc.List(ctx, kube.KindPVC, namespace, kube.WaitOptions{})
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to list PVCs in namespace %s", namespace)
	}

	var released []string
	for i := range list.Items {
		name := list.Items[i].GetName()
		if !ownedBy(list.Items[i].GetOwnerReferences(), capsuleKind, capsuleName) {
			continue
		}
		if _, err := kc.RemoveOwnerReference(ctx, kube.KindPVC, namespace, name, capsuleKind, capsuleName); err != nil {
			return released, errorx.ExternalError.Wrap(err, "failed to release PVC %s from ConsensusCapsule %s", name, capsuleName)
		}
		released = append(released, name)
	}
	return released, nil
}

// ownedBy reports whether refs name the given owner.
func ownedBy(refs []metav1.OwnerReference, kind, name string) bool {
	for _, r := range refs {
		if r.Kind == kind && r.Name == name {
			return true
		}
	}
	return false
}

// DeleteConsensusCapsule deletes the node's ConsensusCapsule and waits until the capsule object is gone.
// The wait does not cover the capsule's pods, which can still be stopping. An absent capsule is a success.
// It releases the PVCs again before the delete and on each poll, in case the operator owns them again.
func DeleteConsensusCapsule(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(DeleteConsensusCapsuleStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			apiVersion := kube.SoloOperatorAPIVersion
			kind := string(kube.KindConsensusCapsule)
			capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)

			pvcHints := []string{
				"Verify cluster connectivity and RBAC for listing and updating PersistentVolumeClaims",
				fmt.Sprintf("Inspect the owners: kubectl -n %s get pvc -o custom-columns=NAME:.metadata.name,OWNERS:.metadata.ownerReferences", inputs.Namespace),
			}
			release := func(ctx context.Context) error {
				released, err := releaseCapsulePVCs(ctx, kc, inputs.Namespace, capsuleName)
				if len(released) > 0 {
					logx.As().Warn().Str("capsule", capsuleName).Strs("pvcs", released).Msg("PVCs were owned by the ConsensusCapsule again; released them")
				}
				return err
			}

			if err := release(ctx); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err,
					reasons.PreconditionNotMet, append(pvcHints, "Re-run uninstall; the capsule is not deleted until its PVCs are released")...)))
			}

			// An absent CRD means its CRs are gone too, so treat it as already deleted.
			deleted, err := kc.DeleteResource(ctx, apiVersion, kind, inputs.Namespace, capsuleName)
			if err != nil && !kube.IsKindNotServed(err) {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to delete ConsensusCapsule %s", capsuleName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for deleting ConsensusCapsule resources",
					fmt.Sprintf("Inspect the capsule: kubectl -n %s get consensuscapsule %s", inputs.Namespace, capsuleName))))
			}
			if !deleted {
				logx.As().Info().Str("capsule", capsuleName).Msg("ConsensusCapsule already absent; nothing to delete")
				return automa.StepSuccessReport(stp.Id())
			}

			// The delete is already sent, so a failed release here can lose the PVCs; report it on its own.
			var releaseErr error
			pollRelease := func(ctx context.Context) error {
				releaseErr = release(ctx)
				return releaseErr
			}
			if err := waitForResourceGone(ctx, kc, apiVersion, kind, inputs.Namespace, capsuleName, pollRelease); err != nil {
				if releaseErr != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(releaseErr,
						reasons.PreconditionNotMet, append(pvcHints,
							fmt.Sprintf("Check that the node's PVCs still exist: kubectl -n %s get pvc", inputs.Namespace))...)))
				}
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err,
					reasons.PreconditionNotMet,
					fmt.Sprintf("Check what blocks the delete: kubectl -n %s get consensuscapsule %s -o jsonpath='{.metadata.finalizers}'", inputs.Namespace, capsuleName),
					"Check the solo-operator is running and inspect its logs",
					"Re-run uninstall once the capsule is gone")))
			}

			logx.As().Info().Str("capsule", capsuleName).Msg("ConsensusCapsule deleted")
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Deleting consensus node %d capsule", inputs.NodeId))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to delete consensus capsule")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Consensus capsule deleted")
		})
}

// waitForResourceGone polls until the resource no longer exists, the timeout ends, or ctx is cancelled.
// If onPoll is not nil, it runs each time the resource still exists; its error stops the wait.
func waitForResourceGone(ctx context.Context, kc CapsuleKubeClient, apiVersion, kind, namespace, name string, onPoll func(context.Context) error) error {
	deadline := time.Now().Add(resourceDeleteTimeout)
	ticker := time.NewTicker(resourceDeletePollInterval)
	defer ticker.Stop()

	for {
		absent, err := kube.ResourceAbsent(ctx, kc, apiVersion, kind, namespace, name)
		if err != nil {
			return errorx.ExternalError.Wrap(err, "failed to check %s %s", kind, name)
		}
		if absent {
			return nil
		}
		if onPoll != nil {
			if err := onPoll(ctx); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) {
			return errorx.TimeoutElapsed.New("%s %s still exists %s after delete", kind, name, resourceDeleteTimeout)
		}
		select {
		case <-ctx.Done():
			return errorx.IllegalState.Wrap(ctx.Err(), "cancelled while waiting for %s %s to be deleted", kind, name)
		case <-ticker.C:
		}
	}
}

// DeleteConsensusConfigCRs deletes the node's 11 config CRs. CRs that are already absent are skipped.
func DeleteConsensusConfigCRs(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(DeleteConsensusConfigCRsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			apiVersion := kube.SoloOperatorAPIVersion
			scope := models.ConsensusNodeScope(inputs.NodeId)

			deletedCount := 0
			for _, key := range models.ConsensusConfigKeys() {
				kind := models.ConsensusConfigCRKind(key)
				name := models.ConsensusConfigCRName(scope, key)
				deleted, err := kc.DeleteResource(ctx, apiVersion, kind, inputs.Namespace, name)
				if err != nil && !kube.IsKindNotServed(err) {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.ExternalError.Wrap(err, "failed to delete %s %s", kind, name),
						reasons.PreconditionNotMet,
						"Verify cluster connectivity and RBAC for deleting solo-operator config CRs",
						"Re-run uninstall; config CRs that are already gone are skipped")))
				}
				if deleted {
					deletedCount++
				}
			}

			logx.As().Info().Str("scope", scope).Int("deleted", deletedCount).Msg("Config CRs deleted")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				"deletedCount": fmt.Sprintf("%d", deletedCount),
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Deleting config CRs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to delete config CRs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Config CRs deleted")
		})
}

// DeleteOrbitIfLast deletes the shared Orbit only when no other ConsensusCapsule remains in its
// namespace and no HelmCapsule references it. The uninstalled capsule is excluded by name, in case it is still listed.
func DeleteOrbitIfLast(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(DeleteOrbitIfLastStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			// Without the CRD the list path is NotFound and no capsule can exist. List uses a static GVR, not the
			// REST mapper, so the error is a raw 404, never the no-match error that IsKindNotServed detects.
			list, err := kc.List(ctx, kube.KindConsensusCapsule, inputs.Namespace, kube.WaitOptions{})
			if err != nil && !kerrors.IsNotFound(err) {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to list ConsensusCapsules in namespace %s", inputs.Namespace),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for listing ConsensusCapsule resources")))
			}

			capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)
			remaining := 0
			if list != nil {
				for i := range list.Items {
					if list.Items[i].GetName() != capsuleName {
						remaining++
					}
				}
			}

			// A co-located block node's HelmCapsule references the Orbit too.
			helmCapsules, err := kc.List(ctx, kube.KindHelmCapsule, "", kube.WaitOptions{})
			if err != nil && !kerrors.IsNotFound(err) {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to list HelmCapsules referencing Orbit %s", inputs.OrbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for listing HelmCapsule resources in all namespaces")))
			}
			if helmCapsules != nil {
				for i := range helmCapsules.Items {
					if ref, _, _ := unstructured.NestedString(helmCapsules.Items[i].Object, "spec", "orbitRef", "name"); ref == inputs.OrbitName {
						remaining++
					}
				}
			}

			if remaining > 0 {
				notify.As().StepDetail(ctx, stp, fmt.Sprintf("Orbit %s kept: %d other node(s) remain", inputs.OrbitName, remaining))
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
					OrbitDeletedByThisStep: "false",
				}))
			}

			deleted, err := kc.DeleteResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindOrbit), "", inputs.OrbitName)
			if err != nil && !kube.IsKindNotServed(err) {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to delete Orbit %s", inputs.OrbitName),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and RBAC for deleting the cluster-scoped solo-operator Orbit CR",
					"Inspect the Orbit: kubectl get orbit "+inputs.OrbitName+" -o yaml")))
			}

			// The delete is asynchronous; the state prune after the workflow needs the Orbit gone.
			if deleted {
				if err := waitForResourceGone(ctx, kc, kube.SoloOperatorAPIVersion, string(kube.KindOrbit), "", inputs.OrbitName, nil); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err,
						reasons.PreconditionNotMet,
						"Check what blocks the delete: kubectl get orbit "+inputs.OrbitName+" -o jsonpath='{.metadata.finalizers}'",
						"Check the solo-operator is running and inspect its logs",
						"Re-run uninstall once the Orbit is gone")))
				}
			}

			logx.As().Info().Str("orbit", inputs.OrbitName).Bool("deleted", deleted).Msg("No consensus nodes left on Orbit")
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				OrbitDeletedByThisStep: fmt.Sprintf("%t", deleted),
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Deleting Orbit %s if no nodes remain", inputs.OrbitName))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to delete Orbit")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Orbit checked")
		})
}
