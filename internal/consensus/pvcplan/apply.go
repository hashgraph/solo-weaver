// SPDX-License-Identifier: Apache-2.0

package pvcplan

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
)

// deleteTimeout bounds the wait for a deleted PVC to be gone.
const deleteTimeout = 2 * time.Minute

// Deleted records the PVCs that the reconcile step deleted, so a later failed step
// can name them. A nil *Deleted records nothing.
type Deleted struct{ names []string }

// Add records a deleted PVC name.
func (d *Deleted) Add(name string) {
	if d != nil {
		d.names = append(d.names, name)
	}
}

// Names returns the deleted PVC names, in delete order.
func (d *Deleted) Names() []string {
	if d == nil {
		return nil
	}
	return slices.Clone(d.names)
}

// Apply runs the --expand-pvcs / --recreate-pvcs actions. Run Validate first. done names
// each change for the end summary, also when an error stops the actions. Each deleted PVC
// goes into deleted, which can be nil.
func (p *Plan) Apply(ctx context.Context, deleted *Deleted) (done []string, err error) {
	inputs, plan, kc := p.inputs, p.plan, p.kc
	for _, d := range plan.expand {
		if err := kc.ResizePVC(ctx, inputs.Namespace, d.pvc.name, d.grow); err != nil {
			return done, errx.Decorate(err,
				reasons.K8sAPIFailed,
				fmt.Sprintf("Inspect the PVC: kubectl -n %s describe pvc %s", inputs.Namespace, d.pvc.name),
				"Verify RBAC for patching PersistentVolumeClaims")
		}
		// No wait: many drivers finish the filesystem resize only when a pod mounts the volume.
		logx.As().Info().Str("pvc", d.pvc.name).Str("from", d.pvc.size).Str("to", d.grow).Msg("PVC expansion requested")
		done = append(done, fmt.Sprintf("PVC %s expansion from %s to %s requested (--expand-pvcs); the data is kept",
			d.pvc.name, d.pvc.size, d.grow))
	}

	for i, r := range plan.remove {
		if requested, err := deletePVCAndWait(ctx, kc, inputs.Namespace, r.pvc); err != nil {
			done = append(done, unfinishedDeleteLines(r, requested, plan.remove[i+1:])...)
			if errorx.IsOfType(err, kube.ErrPVCReplaced) {
				return done, errx.Decorate(err, reasons.PreconditionNotMet,
					fmt.Sprintf("Check the PVC: kubectl -n %s get pvc %s", inputs.Namespace, r.pvc.name),
					"The PVCs changed after the prompt. Run install again to confirm the current list")
			}
			return done, errx.Decorate(err,
				reasons.K8sAPIFailed,
				fmt.Sprintf("See what still uses the PVC (Used By): kubectl -n %s describe pvc %s", inputs.Namespace, r.pvc.name),
				"Re-run install once the PVC is gone")
		}
		logx.As().Warn().Str("volume", r.volume).Str("pvc", r.pvc.name).Str("size", r.pvc.size).
			Bool("recreatedByOperator", r.recreated).Msg("PVC and its data deleted (--recreate-pvcs)")
		deleted.Add(r.pvc.name)
		line := fmt.Sprintf("PVC %s (%s) and its data deleted (--recreate-pvcs)", r.pvc.name, orNone(r.pvc.size))
		if r.recreated {
			line += "; the operator creates it again with the requested settings"
		}
		done = append(done, line)
	}
	return done, nil
}

// deletePVCAndWait deletes the checked PVC (by UID) and waits until it is gone. requested
// is true when the API server accepted the delete, even if the wait then failed.
func deletePVCAndWait(ctx context.Context, kc Client, namespace string, pvc existingPVC) (requested bool, err error) {
	if err := kc.DeletePVCWithUID(ctx, namespace, pvc.name, pvc.uid); err != nil {
		if errorx.IsOfType(err, kube.ErrPVCReplaced) {
			return false, err // its message says why; the caller gives its own hints
		}
		return false, errorx.ExternalError.Wrap(err, "failed to delete PVC %s/%s", namespace, pvc.name)
	}
	if err := kc.WaitForResource(ctx, kube.KindPVC, namespace, pvc.name, kube.IsDeleted, deleteTimeout); err != nil {
		return true, errorx.ExternalError.Wrap(err, "PVC %s/%s is not gone after %s", namespace, pvc.name, deleteTimeout)
	}
	return true, nil
}

// unfinishedDeleteLines reports the PVC whose delete failed and the PVCs not reached.
func unfinishedDeleteLines(failed pvcRemoval, requested bool, rest []pvcRemoval) []string {
	var lines []string
	if requested {
		lines = append(lines, fmt.Sprintf("PVC %s (%s) delete requested (--recreate-pvcs) but not confirmed; expect its data to be lost",
			failed.pvc.name, orNone(failed.pvc.size)))
	} else {
		lines = append(lines, fmt.Sprintf("PVC %s (%s) and its data kept; the delete request failed", failed.pvc.name, orNone(failed.pvc.size)))
	}
	for _, r := range rest {
		lines = append(lines, fmt.Sprintf("PVC %s (%s) and its data kept; not deleted after the earlier delete failed", r.pvc.name, orNone(r.pvc.size)))
	}
	return lines
}
