// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	WaitCapsuleReconciledStepId = "wait-consensus-capsule-reconciled"

	// DefaultCapsuleReconcileTimeout is the default of --reconcile-timeout.
	DefaultCapsuleReconcileTimeout = 3 * time.Minute

	// capsuleNotReconciledLabel replaces the phase of a capsule whose current
	// spec the operator has not read yet; such a capsule is never shown as Pending.
	capsuleNotReconciledLabel = "not reconciled yet"
)

// capsuleReconcilePollInterval is a var so tests can poll faster.
var capsuleReconcilePollInterval = 2 * time.Second

// capsuleReconciled reports whether the operator has read the current spec of the
// capsule: status.observedGeneration has reached metadata.generation.
func capsuleReconciled(obj *unstructured.Unstructured) bool {
	gen := obj.GetGeneration()
	if gen <= 0 {
		return true
	}
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	return observed >= gen
}

// capsuleFalseConditions lists the status=False conditions of the capsule as
// "Type=False (Reason): message"; they are the operator's own explanation.
func capsuleFalseConditions(obj *unstructured.Unstructured) []string {
	if obj == nil {
		return nil
	}
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	var out []string
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["status"] != "False" {
			continue
		}
		line := fmt.Sprintf("%v=False", m["type"])
		if r, _ := m["reason"].(string); r != "" {
			line += fmt.Sprintf(" (%s)", r)
		}
		if msg, _ := m["message"].(string); msg != "" {
			line += ": " + msg
		}
		out = append(out, line)
	}
	return out
}

// capsuleWaitTimeoutError explains a timed-out reconcile wait. A failed last read
// is the cause, not the operator; otherwise the False conditions of the last read come first.
func capsuleWaitTimeoutError(readErr error, last *unstructured.Unstructured, namespace, name string, nodeID int64, timeout time.Duration) error {
	if readErr != nil {
		return errx.Decorate(
			errorx.IllegalState.Wrap(readErr, "cannot read ConsensusCapsule %s while waiting for the solo-operator to reconcile consensus node %d", name, nodeID),
			reasons.K8sAPIFailed,
			"Verify your kubeconfig and that 'kubectl get nodes' works",
			fmt.Sprintf("Check the capsule: kubectl -n %s get consensuscapsule %s", namespace, name))
	}
	msg := fmt.Sprintf("the solo-operator did not reconcile consensus node %d in %s", nodeID, timeout)
	if conds := capsuleFalseConditions(last); len(conds) > 0 {
		msg += "; condition " + strings.Join(conds, "; condition ")
	}
	return errx.Decorate(
		errorx.IllegalState.New("%s", msg),
		reasons.PreconditionNotMet,
		fmt.Sprintf("Read the operator log: kubectl -n %s logs deploy/%s", operatorNamespace, operatorDeploymentName),
		fmt.Sprintf("Inspect the capsule conditions and events: kubectl -n %s describe consensuscapsule %s", namespace, name),
		fmt.Sprintf("After you repair the cause, the operator reconciles the node automatically. Do not install it again. Check it with: kubectl -n %s get consensuscapsule %s", namespace, name))
}

// WaitConsensusCapsuleReconciled waits until the operator has read the current spec
// of the capsule. The generation is read after the apply, so it is at least the
// applied one. Any phase is a success: install does not wait for Running.
// A timeout of 0 skips the wait.
func WaitConsensusCapsuleReconciled(inputs models.ConsensusNodeInputs, provider CapsuleKubeProvider, timeout time.Duration) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitCapsuleReconciledStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if timeout <= 0 {
				notify.As().StepDetail(ctx, stp, "not waited: --reconcile-timeout is 0")
				return automa.StepSkippedReport(stp.Id())
			}
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(capsuleConnectError(err)))
			}

			name := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)
			deadline := time.Now().Add(timeout)
			for {
				// Only the result of the last read explains a timeout.
				obj, found, readErr := kc.GetResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindConsensusCapsule), inputs.Namespace, name)
				if readErr == nil && found && capsuleReconciled(obj) {
					gen := obj.GetGeneration()
					phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
					notify.As().StepDetail(ctx, stp, fmt.Sprintf("node %d: reconciled (generation %d, phase=%s)", inputs.NodeId, gen, phase))
					return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
						"generation": fmt.Sprintf("%d", gen),
						"phase":      phase,
					}))
				}
				if !time.Now().Before(deadline) {
					return automa.StepFailureReport(stp.Id(), automa.WithError(
						capsuleWaitTimeoutError(readErr, obj, inputs.Namespace, name, inputs.NodeId, timeout)))
				}
				select {
				case <-ctx.Done():
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(ctx.Err(), "cancelled while waiting for the solo-operator to reconcile consensus node %d", inputs.NodeId),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Check the capsule: kubectl -n %s get consensuscapsule %s", inputs.Namespace, name))))
				case <-time.After(capsuleReconcilePollInterval):
				}
			}
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Waiting for the solo-operator to reconcile consensus node %d (timeout %s)", inputs.NodeId, timeout))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "The solo-operator did not reconcile the ConsensusCapsule")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			if rpt.Status == automa.StatusSkipped {
				notify.As().StepCompletion(ctx, stp, rpt, "Reconcile wait skipped (--reconcile-timeout 0)")
				return
			}
			notify.As().StepCompletion(ctx, stp, rpt, "ConsensusCapsule reconciled by the solo-operator")
		})
}
