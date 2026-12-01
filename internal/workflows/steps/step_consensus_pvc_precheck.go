// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	PrecheckConsensusPVCsStepId  = "precheck-consensus-pvcs"
	ReconcileConsensusPVCsStepId = "reconcile-consensus-pvcs"
)

// pvcDeleteTimeout bounds the wait for a deleted PVC to be gone.
const pvcDeleteTimeout = 2 * time.Minute

// ConsensusPVCClient is the subset of *kube.Client used by the consensus PVC steps.
type ConsensusPVCClient interface {
	ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	List(ctx context.Context, kind kube.ResourceKind, namespace string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error)
	GetResourceNestedBool(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (bool, bool, error)
	ResizePVC(ctx context.Context, namespace, name, size string) error
	DeletePVCWithUID(ctx context.Context, namespace, name, uid string) error
	WaitForResource(ctx context.Context, kind kube.ResourceKind, namespace, name string, checkFn kube.CheckFunc, timeout time.Duration) error
}

// ConsensusPVCProvider resolves a ConsensusPVCClient at step-execution time. Tests inject a fake.
type ConsensusPVCProvider func(ctx context.Context) (ConsensusPVCClient, error)

// DefaultConsensusPVCProvider returns a live kube client.
func DefaultConsensusPVCProvider(context.Context) (ConsensusPVCClient, error) {
	return kube.NewClient()
}

// Labels that solo-operator sets on each PVC it creates for a ConsensusCapsule (operator
// internal/resources/consensus/pvc.go, buildPVC). The operator sets no owner reference on a PVC,
// so these labels are the only sign that a PVC belongs to a node.
const (
	pvcLabelManagedBy  = "app.kubernetes.io/managed-by"
	pvcManagedByValue  = "solo-operator"
	pvcLabelOrbit      = "operator.solo.hiero.org/orbit"
	pvcLabelNodeId     = "operator.solo.hiero.org/node-id"
	pvcLabelVolumeType = "volume-type"
)

// existingPVC is the part of a live PVC that the install request is compared with.
type existingPVC struct {
	name         string
	uid          string
	size         string
	capacity     string // status.capacity; smaller than size while an expansion is pending
	storageClass string
	accessModes  []string
	phase        string
	labels       map[string]string
}

// ownedBy reports whether solo-operator created this PVC for the volume of this node.
func (p existingPVC) ownedBy(inputs models.ConsensusNodeInputs, volume string) bool {
	return p.labels[pvcLabelManagedBy] == pvcManagedByValue &&
		p.labels[pvcLabelOrbit] == inputs.OrbitName &&
		p.labels[pvcLabelNodeId] == strconv.FormatInt(inputs.NodeId, 10) &&
		p.labels[pvcLabelVolumeType] == volume
}

// unreadable returns why the PVC cannot be changed safely, or "" when its UID, size and access
// modes can be read.
func (p existingPVC) unreadable() string {
	switch {
	case p.uid == "":
		return "no UID"
	case len(p.accessModes) == 0:
		return "no access modes"
	}
	if _, err := resource.ParseQuantity(p.size); err != nil {
		return fmt.Sprintf("size %q cannot be parsed", p.size)
	}
	return ""
}

// resizing reports whether status.capacity is smaller than the requested size. A missing or
// unreadable value is not a pending expansion.
func (p existingPVC) resizing() bool {
	size, err := resource.ParseQuantity(p.size)
	if err != nil {
		return false
	}
	capacity, err := resource.ParseQuantity(p.capacity)
	return err == nil && capacity.Cmp(size) < 0
}

// volumePVC is an existing PVC and the data volume that it is for.
type volumePVC struct {
	volume string
	pvc    existingPVC
}

// pvcMismatch is one field of an existing PVC that differs from the request.
type pvcMismatch struct {
	field     string
	existing  string
	requested string
}

// pvcDrift is an existing pvc-backed volume whose PVC differs from the request.
type pvcDrift struct {
	volume     string
	pvc        existingPVC
	mismatches []pvcMismatch
	grow       string // requested size when it is larger than the existing one
}

// growOnly reports whether a larger size is the only difference.
func (d pvcDrift) growOnly() bool {
	return d.grow != "" && len(d.mismatches) == 1 && d.mismatches[0].field == "size"
}

// pvcStranded is an existing PVC whose volume the request backs with emptydir or hostpath.
type pvcStranded struct {
	volume  string
	backing string
	pvc     existingPVC
}

// pvcRemoval is a PVC that --recreate-pvcs deletes. recreated: the operator creates it again.
type pvcRemoval struct {
	volume    string
	pvc       existingPVC
	recreated bool
}

// pvcPlan sorts the existing PVCs into flag actions and the stops that no flag covers.
type pvcPlan struct {
	expand   []pvcDrift
	remove   []pvcRemoval
	drifts   []pvcDrift
	stranded []pvcStranded
	mounted  []volumePVC // pvc-backed PVCs that the install mounts as they are
}

func (p pvcPlan) hasActions() bool { return len(p.expand) > 0 || len(p.remove) > 0 }

// planPVCs applies the flags: --expand-pvcs takes grow-only drifts, --recreate-pvcs the rest.
func planPVCs(drifts []pvcDrift, stranded []pvcStranded, expand, recreate bool) pvcPlan {
	var p pvcPlan
	for _, d := range drifts {
		switch {
		case expand && d.growOnly():
			p.expand = append(p.expand, d)
		case recreate:
			p.remove = append(p.remove, pvcRemoval{volume: d.volume, pvc: d.pvc, recreated: true})
		default:
			p.drifts = append(p.drifts, d)
		}
	}
	for _, s := range stranded {
		if recreate {
			p.remove = append(p.remove, pvcRemoval{volume: s.volume, pvc: s.pvc})
			continue
		}
		p.stranded = append(p.stranded, s)
	}
	return p
}

// ConsensusPVCPreview is what the install prompts show, from one PVC lookup.
type ConsensusPVCPreview struct {
	// Remove are the PVCs that --recreate-pvcs deletes; RemoveLines name them with their size.
	Remove      []models.ConsensusPVCRef
	RemoveLines []string
	// Unmounted are the kept PVCs that this install will not mount; Keep has the
	// --volume flags that keep their data.
	Unmounted      []models.ConsensusPVCRef
	UnmountedLines []string
	Keep           string
}

// PreviewConsensusPVCs plans the PVC actions for the install prompts. It returns the
// precheck error when the plan cannot run, so no prompt asks about it. It changes nothing.
func PreviewConsensusPVCs(ctx context.Context, inputs models.ConsensusNodeInputs, provider ConsensusPVCProvider) (ConsensusPVCPreview, error) {
	var p ConsensusPVCPreview
	kc, plan, err := loadPVCPlan(ctx, inputs, provider)
	if err != nil {
		return p, err
	}
	// The prompts run only without --force, so a PVC of another owner stops here.
	if err := checkPVCPlanCanRun(ctx, kc, inputs, plan, false); err != nil {
		return p, err
	}
	for _, r := range plan.remove {
		p.Remove = append(p.Remove, r.pvc.ref())
		p.RemoveLines = append(p.RemoveLines, fmt.Sprintf("%s (%s)", r.pvc.name, orNone(r.pvc.size)))
	}
	// A changed PVC stops the precheck first, so there is no unmounted prompt.
	if len(plan.drifts) == 0 && len(plan.stranded) > 0 {
		for _, st := range plan.stranded {
			p.Unmounted = append(p.Unmounted, st.pvc.ref())
		}
		var keep []string
		p.UnmountedLines, keep = describeStranded(plan.stranded)
		p.Keep = strings.Join(keep, " ")
	}
	return p, nil
}

// unacceptedStranded returns the stranded PVCs that the unmounted prompt did not name.
func unacceptedStranded(inputs models.ConsensusNodeInputs, stranded []pvcStranded) []pvcStranded {
	var out []pvcStranded
	for _, st := range stranded {
		if !confirmedRef(inputs.AcceptedUnmountedPVCs, st.pvc) {
			out = append(out, st)
		}
	}
	return out
}

// PrecheckConsensusPVCs stops an install that would silently reuse (drift: --force
// skips) or not mount (stranded: --force/--non-interactive/a confirmed prompt skip) an existing PVC.
// It also validates the --expand-pvcs / --recreate-pvcs actions. It changes nothing.
// --recreate-pvcs deletes only with --force or a confirmed prompt, never on --non-interactive alone.
func PrecheckConsensusPVCs(inputs models.ConsensusNodeInputs, force, nonInteractive bool, provider ConsensusPVCProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(PrecheckConsensusPVCsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, plan, err := loadPVCPlan(ctx, inputs, provider)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if len(plan.drifts) > 0 && !force {
				return automa.StepFailureReport(stp.Id(), automa.WithError(pvcDriftError(inputs, plan.drifts)))
			}
			if !force && !nonInteractive {
				if unaccepted := unacceptedStranded(inputs, plan.stranded); len(unaccepted) > 0 {
					return automa.StepFailureReport(stp.Id(), automa.WithError(pvcStrandedError(inputs, unaccepted)))
				}
			}
			if err := validatePVCPlan(ctx, kc, inputs, plan, force); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// The TUI sends logs only to the file, so the warnings also go to the end summary.
			var warnings []string
			for _, d := range plan.drifts {
				logx.As().Warn().Str("volume", d.volume).Str("pvc", d.pvc.name).
					Str("differences", formatMismatches(d.mismatches)).
					Msg("Reusing existing PVC as it is; the requested settings have no effect")
				warnings = append(warnings, fmt.Sprintf("PVC %s is reused as it is (%s); the requested settings have no effect",
					d.pvc.name, formatMismatches(d.mismatches)))
			}
			for _, s := range plan.stranded {
				logx.As().Warn().Str("volume", s.volume).Str("backing", s.backing).Str("pvc", s.pvc.name).
					Msg("Existing PVC with data will not be mounted; the PVC is kept")
				warnings = append(warnings, fmt.Sprintf("PVC %s has data but is not mounted (%s is %s); the PVC is kept",
					s.pvc.name, s.volume, s.backing))
			}
			for _, m := range plan.mounted {
				if !m.pvc.ownedBy(inputs, m.volume) {
					logx.As().Warn().Str("volume", m.volume).Str("pvc", m.pvc.name).Any("labels", m.pvc.labels).
						Msg("Mounting a PVC that solo-operator did not create for this node")
					warnings = append(warnings, fmt.Sprintf("PVC %s is mounted, but solo-operator did not create it for this node (its labels do not match); check: kubectl -n %s get pvc %s --show-labels",
						m.pvc.name, inputs.Namespace, m.pvc.name))
				}
				if m.pvc.resizing() {
					logx.As().Warn().Str("pvc", m.pvc.name).Str("size", m.pvc.size).Str("capacity", m.pvc.capacity).
						Msg("PVC expansion is not finished")
					warnings = append(warnings, fmt.Sprintf("PVC %s expansion to %s is not finished (capacity is %s); check: kubectl -n %s describe pvc %s",
						m.pvc.name, m.pvc.size, m.pvc.capacity, inputs.Namespace, m.pvc.name))
				}
			}
			for _, t := range foreignTargets(inputs, plan) {
				logx.As().Warn().Str("volume", t.volume).Str("pvc", t.pvc.name).Any("labels", t.pvc.labels).
					Msg("Changing a PVC that solo-operator did not create for this node (--force)")
				warnings = append(warnings, fmt.Sprintf("PVC %s is changed (--force), but solo-operator did not create it for this node (its labels do not match)",
					t.pvc.name))
			}
			for _, d := range plan.expand {
				logx.As().Info().Str("pvc", d.pvc.name).Str("from", d.pvc.size).Str("to", d.grow).
					Msg("PVC will be expanded (--expand-pvcs)")
			}
			for _, r := range plan.remove {
				logx.As().Warn().Str("volume", r.volume).Str("pvc", r.pvc.name).Str("size", r.pvc.size).
					Msg("PVC and its data will be deleted (--recreate-pvcs)")
			}

			if len(warnings) == 0 {
				return automa.StepSuccessReport(stp.Id())
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(automa.StringMap{
				models.ReportMetaWarning: strings.Join(warnings, "\n"),
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking existing consensus node PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Existing PVCs do not match the install request")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Existing PVC check passed")
		})
}

// DeletedPVCs records the PVCs that the reconcile step deleted, so a later failed step
// can name them. A nil *DeletedPVCs records nothing.
type DeletedPVCs struct{ names []string }

func (d *DeletedPVCs) add(name string) {
	if d != nil {
		d.names = append(d.names, name)
	}
}

// Names returns the deleted PVC names, in delete order.
func (d *DeletedPVCs) Names() []string {
	if d == nil {
		return nil
	}
	return slices.Clone(d.names)
}

// ReconcileConsensusPVCs runs the --expand-pvcs / --recreate-pvcs actions before the
// capsule is created. It plans and validates again, so it acts only on checked PVCs.
// A ConsensusCapsule dry-run runs before the first change, so a rejected capsule changes no PVC.
// Each deleted PVC goes into deleted, which can be nil.
func ReconcileConsensusPVCs(inputs models.ConsensusNodeInputs, force bool, provider ConsensusPVCProvider, capsuleProvider CapsuleKubeProvider, deleted *DeletedPVCs) automa.Builder {
	return reconcileConsensusPVCs(inputs, force, provider, ConsensusCapsuleDryRun(inputs, capsuleProvider), deleted)
}

// reconcileConsensusPVCs runs beforeChange before the first change; its decorated error
// stops the step with no PVC changed.
func reconcileConsensusPVCs(inputs models.ConsensusNodeInputs, force bool, provider ConsensusPVCProvider, beforeChange func(context.Context) error, deleted *DeletedPVCs) automa.Builder {
	return automa.NewStepBuilder().WithId(ReconcileConsensusPVCsStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, plan, err := loadPVCPlan(ctx, inputs, provider)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if err := validatePVCPlan(ctx, kc, inputs, plan, force); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			// A resize or delete cannot be undone, so the check runs in this step, not an earlier one.
			if plan.hasActions() {
				if err := beforeChange(ctx); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
			}

			// The TUI sends logs only to the file, so each change also goes to the end summary.
			var done []string
			fail := func(err error) *automa.Report {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err), changedPVCsMeta(done))
			}

			for _, d := range plan.expand {
				if err := kc.ResizePVC(ctx, inputs.Namespace, d.pvc.name, d.grow); err != nil {
					return fail(errx.Decorate(err,
						reasons.K8sAPIFailed,
						fmt.Sprintf("Inspect the PVC: kubectl -n %s describe pvc %s", inputs.Namespace, d.pvc.name),
						"Verify RBAC for patching PersistentVolumeClaims"))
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
						return fail(errx.Decorate(err, reasons.PreconditionNotMet,
							fmt.Sprintf("Check the PVC: kubectl -n %s get pvc %s", inputs.Namespace, r.pvc.name),
							"The PVCs changed after the prompt. Run install again to confirm the current list"))
					}
					return fail(errx.Decorate(err,
						reasons.K8sAPIFailed,
						fmt.Sprintf("See what still uses the PVC (Used By): kubectl -n %s describe pvc %s", inputs.Namespace, r.pvc.name),
						"Re-run install once the PVC is gone"))
				}
				logx.As().Warn().Str("volume", r.volume).Str("pvc", r.pvc.name).Str("size", r.pvc.size).
					Bool("recreatedByOperator", r.recreated).Msg("PVC and its data deleted (--recreate-pvcs)")
				deleted.add(r.pvc.name)
				line := fmt.Sprintf("PVC %s (%s) and its data deleted (--recreate-pvcs)", r.pvc.name, orNone(r.pvc.size))
				if r.recreated {
					line += "; the operator creates it again with the requested settings"
				}
				done = append(done, line)
			}

			return automa.StepSuccessReport(stp.Id(), changedPVCsMeta(done))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Expanding or deleting existing consensus node PVCs")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to change existing PVCs")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Existing PVCs updated")
		})
}

// changedPVCsMeta records the PVC changes as report warnings, which the end summary shows.
func changedPVCsMeta(done []string) automa.ReportOption {
	if len(done) == 0 {
		return func(*automa.Report) {}
	}
	return automa.WithMetadata(automa.StringMap{models.ReportMetaWarning: strings.Join(done, "\n")})
}

// loadPVCPlan lists the namespace PVCs and plans the actions. Errors are decorated.
func loadPVCPlan(ctx context.Context, inputs models.ConsensusNodeInputs, provider ConsensusPVCProvider) (ConsensusPVCClient, pvcPlan, error) {
	kc, err := provider(ctx)
	if err != nil {
		return nil, pvcPlan{}, errx.Decorate(
			errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
			reasons.PreconditionNotMet,
			"Verify your kubeconfig and that 'kubectl get nodes' works")
	}

	list, err := kc.List(ctx, kube.KindPVC, inputs.Namespace, kube.WaitOptions{})
	if err != nil {
		return nil, pvcPlan{}, errx.Decorate(
			errorx.ExternalError.Wrap(err, "failed to list PVCs in namespace %s", inputs.Namespace),
			reasons.K8sAPIFailed,
			"Verify cluster connectivity and RBAC for listing PersistentVolumeClaims")
	}

	cmp, err := comparePVCs(inputs, list.Items)
	if err != nil {
		return nil, pvcPlan{}, errx.Decorate(err,
			reasons.InvalidArgument,
			"Fix the --volume / --volumes-file entry for this volume")
	}
	plan := planPVCs(cmp.drifts, cmp.stranded, inputs.ExpandPVCs, inputs.RecreatePVCs)
	changed := func(m volumePVC) bool {
		return slices.ContainsFunc(plan.remove, func(r pvcRemoval) bool { return r.pvc.name == m.pvc.name }) ||
			slices.ContainsFunc(plan.expand, func(d pvcDrift) bool { return d.pvc.name == m.pvc.name })
	}
	for _, m := range cmp.backed {
		if !changed(m) {
			plan.mounted = append(plan.mounted, m)
		}
	}
	return kc, plan, nil
}

// validatePVCPlan checks that each planned action can run and that each delete has consent.
func validatePVCPlan(ctx context.Context, kc ConsensusPVCClient, inputs models.ConsensusNodeInputs, plan pvcPlan, force bool) error {
	if err := checkPVCPlanCanRun(ctx, kc, inputs, plan, force); err != nil {
		return err
	}
	return checkPVCRemovalConsent(inputs, plan.remove, force)
}

// checkPVCPlanCanRun checks that each planned action can run. A failed expand never falls
// back to a delete. The install prompts run it too, so they never ask about a plan that cannot run.
func checkPVCPlanCanRun(ctx context.Context, kc ConsensusPVCClient, inputs models.ConsensusNodeInputs, plan pvcPlan, force bool) error {
	if err := checkPVCChangesAllowed(inputs, plan, force); err != nil {
		return err
	}

	var problems, keep []string
	for _, d := range plan.expand {
		reason, err := pvcExpandBlocker(ctx, kc, d.pvc)
		if err != nil {
			return errx.Decorate(err, reasons.K8sAPIFailed,
				"Verify cluster connectivity and RBAC for reading StorageClasses")
		}
		if reason != "" {
			problems = append(problems, fmt.Sprintf("%s: %s", d.pvc.name, reason))
			keep = append(keep, "--volume "+keepVolumeArg(d.volume, d.pvc, d.mismatches))
		}
	}
	if len(problems) > 0 {
		return errx.Decorate(
			errorx.IllegalState.New("consensus node %d: --expand-pvcs cannot grow these PVCs: %s",
				inputs.NodeId, strings.Join(problems, "; ")),
			reasons.PreconditionNotMet,
			"To keep the PVCs, install with their current size: "+strings.Join(keep, " "),
			"Run install with --recreate-pvcs and without --expand-pvcs to delete these PVCs and create them again (this deletes their data)")
	}

	if len(plan.remove) > 0 {
		capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)
		exists, err := kc.ResourceExists(ctx, kube.SoloOperatorAPIVersion, string(kube.KindConsensusCapsule), inputs.Namespace, capsuleName)
		if err != nil {
			return errx.Decorate(
				errorx.ExternalError.Wrap(err, "failed to check ConsensusCapsule %s", capsuleName),
				reasons.K8sAPIFailed,
				"Verify cluster connectivity and RBAC for reading ConsensusCapsule resources")
		}
		if exists {
			return errx.Decorate(
				errorx.IllegalState.New("consensus node %d: --recreate-pvcs cannot delete PVCs while ConsensusCapsule %q exists, because its pod uses them",
					inputs.NodeId, capsuleName),
				reasons.PreconditionNotMet,
				fmt.Sprintf("Uninstall the node first: sudo solo-provisioner consensus node uninstall --experimental --namespace %s --node-id %d", inputs.Namespace, inputs.NodeId),
				"Then run install again with --recreate-pvcs")
		}
	}
	return nil
}

// pvcChangeTargets returns the PVCs that the plan resizes or deletes.
func pvcChangeTargets(plan pvcPlan) []volumePVC {
	targets := make([]volumePVC, 0, len(plan.expand)+len(plan.remove))
	for _, d := range plan.expand {
		targets = append(targets, volumePVC{volume: d.volume, pvc: d.pvc})
	}
	for _, r := range plan.remove {
		targets = append(targets, volumePVC{volume: r.volume, pvc: r.pvc})
	}
	return targets
}

// foreignTargets returns the readable PVCs that the plan changes and that solo-operator did
// not create for this node.
func foreignTargets(inputs models.ConsensusNodeInputs, plan pvcPlan) []volumePVC {
	var out []volumePVC
	for _, t := range pvcChangeTargets(plan) {
		if t.pvc.unreadable() == "" && !t.pvc.ownedBy(inputs, t.volume) {
			out = append(out, t)
		}
	}
	return out
}

// checkPVCChangesAllowed stops a resize or delete of a PVC that cannot be read safely; no flag
// skips it. It also stops a change to a PVC that solo-operator did not create for this node,
// unless force is set.
func checkPVCChangesAllowed(inputs models.ConsensusNodeInputs, plan pvcPlan, force bool) error {
	var unreadable, unreadableNames []string
	for _, t := range pvcChangeTargets(plan) {
		if why := t.pvc.unreadable(); why != "" {
			unreadable = append(unreadable, fmt.Sprintf("%s (%s)", t.pvc.name, why))
			unreadableNames = append(unreadableNames, t.pvc.name)
		}
	}
	if len(unreadable) > 0 {
		return errx.Decorate(
			errorx.IllegalState.New(
				"consensus node %d: --expand-pvcs and --recreate-pvcs change only PVCs whose UID, size and access modes can be read, so no PVC is changed: %s",
				inputs.NodeId, strings.Join(unreadable, ", ")),
			reasons.PreconditionNotMet,
			fmt.Sprintf("Inspect the PVCs: kubectl -n %s get pvc %s -o yaml", inputs.Namespace, strings.Join(unreadableNames, " ")),
			"Run install without --expand-pvcs and --recreate-pvcs to keep the PVCs as they are")
	}

	foreign := foreignTargets(inputs, plan)
	if force || len(foreign) == 0 {
		return nil
	}
	lines := make([]string, 0, len(foreign))
	names := make([]string, 0, len(foreign))
	for _, t := range foreign {
		lines = append(lines, fmt.Sprintf("%s (%s)", t.pvc.name, orNone(t.pvc.size)))
		names = append(names, t.pvc.name)
	}
	return errx.Decorate(
		errorx.IllegalState.New(
			"consensus node %d: solo-operator did not create these PVCs for this node, so --expand-pvcs and --recreate-pvcs change no PVC without --force: %s",
			inputs.NodeId, strings.Join(lines, ", ")),
		reasons.PreconditionNotMet,
		fmt.Sprintf("Check who created the PVCs: kubectl -n %s get pvc %s --show-labels", inputs.Namespace, strings.Join(names, " ")),
		fmt.Sprintf("A PVC of this node has the labels %s=%s, %s=%s, %s=%d and %s=<volume>",
			pvcLabelManagedBy, pvcManagedByValue, pvcLabelOrbit, inputs.OrbitName, pvcLabelNodeId, inputs.NodeId, pvcLabelVolumeType),
		"If the PVCs are for this node, run install again with --force to change them (--force also skips the delete prompt)")
}

// checkPVCRemovalConsent allows a delete only with --force or a confirmed prompt that
// named that exact PVC (same name and UID).
func checkPVCRemovalConsent(inputs models.ConsensusNodeInputs, remove []pvcRemoval, force bool) error {
	if len(remove) == 0 || force {
		return nil
	}
	if len(inputs.ConfirmedPVCRemovals) == 0 {
		return pvcRemovalNotConfirmedError(inputs, remove)
	}
	var unconfirmed []pvcRemoval
	for _, r := range remove {
		if !confirmedRef(inputs.ConfirmedPVCRemovals, r.pvc) {
			unconfirmed = append(unconfirmed, r)
		}
	}
	if len(unconfirmed) > 0 {
		return pvcRemovalChangedError(inputs, unconfirmed)
	}
	return nil
}

// removalLines returns "name (size)" and the name of each PVC.
func removalLines(remove []pvcRemoval) ([]string, []string) {
	lines := make([]string, 0, len(remove))
	names := make([]string, 0, len(remove))
	for _, r := range remove {
		lines = append(lines, fmt.Sprintf("%s (%s)", r.pvc.name, orNone(r.pvc.size)))
		names = append(names, r.pvc.name)
	}
	return lines, names
}

// pvcRemovalChangedError: the PVCs changed after the prompt, so the consent does not cover them.
func pvcRemovalChangedError(inputs models.ConsensusNodeInputs, unconfirmed []pvcRemoval) error {
	lines, names := removalLines(unconfirmed)
	return errx.Decorate(
		errorx.IllegalState.New(
			"consensus node %d: these PVCs are not in the list you confirmed for --recreate-pvcs, so no PVC is changed: %s",
			inputs.NodeId, strings.Join(lines, ", ")),
		reasons.PreconditionNotMet,
		fmt.Sprintf("Check the PVCs: kubectl -n %s get pvc %s", inputs.Namespace, strings.Join(names, " ")),
		"The PVCs changed after the prompt. Run install again to confirm the current list")
}

func pvcRemovalNotConfirmedError(inputs models.ConsensusNodeInputs, remove []pvcRemoval) error {
	lines, names := removalLines(remove)
	return errx.Decorate(
		errorx.RejectedOperation.New(
			"consensus node %d: --recreate-pvcs was not confirmed, so these PVCs and their data are kept: %s",
			inputs.NodeId, strings.Join(lines, ", ")),
		reasons.PreconditionNotMet,
		fmt.Sprintf("Check the PVCs: kubectl -n %s get pvc %s", inputs.Namespace, strings.Join(names, " ")),
		"Run install again in a terminal, without --non-interactive, --output=json or a redirect of stdin or stderr (2>&1), to confirm the delete",
		"Or pass --force to delete these PVCs without a prompt (this deletes their data)")
}

// pvcExpandBlocker returns why a PVC cannot be expanded, or "" when it can.
func pvcExpandBlocker(ctx context.Context, kc ConsensusPVCClient, pvc existingPVC) (string, error) {
	if pvc.phase != "Bound" {
		return fmt.Sprintf("the PVC is %s, not Bound", orNone(pvc.phase)), nil
	}
	if pvc.storageClass == "" {
		return "the PVC has no StorageClass", nil
	}
	exists, err := kc.ResourceExists(ctx, "storage.k8s.io/v1", "StorageClass", "", pvc.storageClass)
	if err != nil {
		return "", errorx.ExternalError.Wrap(err, "failed to read StorageClass %s", pvc.storageClass)
	}
	if !exists {
		return fmt.Sprintf("StorageClass %s not found", pvc.storageClass), nil
	}
	allowed, _, err := kc.GetResourceNestedBool(ctx, "storage.k8s.io/v1", "StorageClass", "", pvc.storageClass, "allowVolumeExpansion")
	if err != nil {
		return "", errorx.ExternalError.Wrap(err, "failed to read StorageClass %s", pvc.storageClass)
	}
	if !allowed {
		return fmt.Sprintf("StorageClass %s does not allow volume expansion", pvc.storageClass), nil
	}
	return "", nil
}

// deletePVCAndWait deletes the checked PVC (by UID) and waits until it is gone. requested
// is true when the API server accepted the delete, even if the wait then failed.
func deletePVCAndWait(ctx context.Context, kc ConsensusPVCClient, namespace string, pvc existingPVC) (requested bool, err error) {
	if err := kc.DeletePVCWithUID(ctx, namespace, pvc.name, pvc.uid); err != nil {
		if errorx.IsOfType(err, kube.ErrPVCReplaced) {
			return false, err // its message says why; the caller gives its own hints
		}
		return false, errorx.ExternalError.Wrap(err, "failed to delete PVC %s/%s", namespace, pvc.name)
	}
	if err := kc.WaitForResource(ctx, kube.KindPVC, namespace, pvc.name, kube.IsDeleted, pvcDeleteTimeout); err != nil {
		return true, errorx.ExternalError.Wrap(err, "PVC %s/%s is not gone after %s", namespace, pvc.name, pvcDeleteTimeout)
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

// pvcComparison sorts the existing PVCs of the node's data volumes. backed has each PVC of a
// pvc-backed volume, also the drifts.
type pvcComparison struct {
	drifts   []pvcDrift
	stranded []pvcStranded
	backed   []volumePVC
}

// comparePVCs compares each data volume's resolved backing with the PVC of
// the same name, if one exists. Volumes without a PVC are a fresh install.
func comparePVCs(inputs models.ConsensusNodeInputs, items []unstructured.Unstructured) (pvcComparison, error) {
	capsuleName := models.ConsensusCapsuleName(inputs.OrbitName, inputs.NodeId)
	byName := make(map[string]*unstructured.Unstructured, len(items))
	for i := range items {
		byName[items[i].GetName()] = &items[i]
	}

	var c pvcComparison
	for _, volume := range models.ConsensusVolumeNames() {
		obj, ok := byName[capsuleName+"-"+volume]
		if !ok {
			continue
		}
		pvc := readExistingPVC(obj)

		spec, err := inputs.Volumes.EffectiveSpec(volume)
		if err != nil {
			return pvcComparison{}, errorx.IllegalArgument.Wrap(err, "resolve volume %q", volume)
		}

		if spec.Type != models.VolumeBackingPVC {
			c.stranded = append(c.stranded, pvcStranded{volume: volume, backing: spec.Type, pvc: pvc})
			continue
		}
		c.backed = append(c.backed, volumePVC{volume: volume, pvc: pvc})

		d, err := diffPVC(volume, pvc, spec)
		if err != nil {
			return pvcComparison{}, err
		}
		if len(d.mismatches) > 0 {
			c.drifts = append(c.drifts, d)
			continue
		}
		logx.As().Info().Str("volume", volume).Str("pvc", pvc.name).Msg("Reusing existing PVC")
	}
	return c, nil
}

func (p existingPVC) ref() models.ConsensusPVCRef {
	return models.ConsensusPVCRef{Name: p.name, UID: p.uid}
}

// confirmedRef reports whether refs has this exact PVC (same name and UID).
func confirmedRef(refs []models.ConsensusPVCRef, p existingPVC) bool {
	return slices.Contains(refs, p.ref())
}

func readExistingPVC(obj *unstructured.Unstructured) existingPVC {
	pvc := existingPVC{name: obj.GetName(), uid: string(obj.GetUID())}
	pvc.size, _, _ = unstructured.NestedString(obj.Object, "spec", "resources", "requests", "storage")
	pvc.capacity, _, _ = unstructured.NestedString(obj.Object, "status", "capacity", "storage")
	pvc.storageClass, _, _ = unstructured.NestedString(obj.Object, "spec", "storageClassName")
	pvc.accessModes, _, _ = unstructured.NestedStringSlice(obj.Object, "spec", "accessModes")
	pvc.phase, _, _ = unstructured.NestedString(obj.Object, "status", "phase")
	pvc.labels = obj.GetLabels()
	return pvc
}

// diffPVC compares sizes as quantities (1Ti == 1024Gi). An empty requested
// storage class means "cluster default", so the class the cluster set is accepted.
// An unreadable existing size is a mismatch; checkPVCChangesAllowed stops any change to it.
func diffPVC(volume string, pvc existingPVC, spec models.ConsensusVolumeSpec) (pvcDrift, error) {
	d := pvcDrift{volume: volume, pvc: pvc}

	want, err := resource.ParseQuantity(spec.Size)
	if err != nil {
		return d, errorx.IllegalArgument.Wrap(err, "invalid size %q for volume %q", spec.Size, volume)
	}
	have, err := resource.ParseQuantity(pvc.size)
	switch {
	case err != nil:
		d.mismatches = append(d.mismatches, pvcMismatch{"size", orNone(pvc.size), spec.Size})
	case have.Cmp(want) != 0:
		d.mismatches = append(d.mismatches, pvcMismatch{"size", pvc.size, spec.Size})
		if want.Cmp(have) > 0 {
			d.grow = spec.Size
		}
	}

	if spec.StorageClass != "" && pvc.storageClass != spec.StorageClass {
		d.mismatches = append(d.mismatches, pvcMismatch{"storageClass", orNone(pvc.storageClass), spec.StorageClass})
	}

	if !slices.Equal(pvc.accessModes, []string{spec.AccessMode}) {
		d.mismatches = append(d.mismatches, pvcMismatch{"accessMode", orNone(strings.Join(pvc.accessModes, ",")), spec.AccessMode})
	}
	return d, nil
}

func pvcDriftError(inputs models.ConsensusNodeInputs, drifts []pvcDrift) error {
	lines := make([]string, 0, len(drifts))
	keep := make([]string, 0, len(drifts))
	var grow []string
	for _, d := range drifts {
		lines = append(lines, fmt.Sprintf("%s (PVC %s): %s", d.volume, d.pvc.name, formatMismatches(d.mismatches)))
		keep = append(keep, "--volume "+keepVolumeArg(d.volume, d.pvc, d.mismatches))
		if d.growOnly() {
			grow = append(grow, d.pvc.name)
		}
	}
	hints := []string{"To keep the existing PVCs, install with their current values: " + strings.Join(keep, " ")}
	if len(grow) > 0 {
		hints = append(hints, fmt.Sprintf(
			"Pass --expand-pvcs to grow %s (the StorageClass must allow volume expansion; the data is kept)",
			strings.Join(grow, ", ")))
	}
	hints = append(hints,
		"Pass --recreate-pvcs to delete these PVCs and create them with the requested settings (this deletes their data)",
		"Pass --force to reuse the existing PVCs as they are")

	return errx.Decorate(
		errorx.IllegalState.New(
			"consensus node %d: existing PVCs differ from the requested volume settings, and the operator does not change an existing PVC: %s",
			inputs.NodeId, strings.Join(lines, "; ")),
		reasons.PreconditionNotMet, hints...)
}

// describeStranded returns one line per stranded PVC and the --volume flags that keep its data.
func describeStranded(stranded []pvcStranded) ([]string, []string) {
	lines := make([]string, 0, len(stranded))
	keep := make([]string, 0, len(stranded))
	for _, s := range stranded {
		lines = append(lines, fmt.Sprintf("%s is %s, but PVC %s exists", s.volume, s.backing, s.pvc.name))
		keep = append(keep, "--volume "+keepVolumeArg(s.volume, s.pvc, nil))
	}
	return lines, keep
}

func pvcStrandedError(inputs models.ConsensusNodeInputs, stranded []pvcStranded) error {
	lines, keep := describeStranded(stranded)

	return errx.Decorate(
		errorx.IllegalState.New(
			"consensus node %d: existing PVCs hold data that this install will not mount: %s",
			inputs.NodeId, strings.Join(lines, "; ")),
		reasons.PreconditionNotMet,
		"To keep the data, back the volumes with their PVCs again: "+strings.Join(keep, " "),
		"Pass --recreate-pvcs to delete these PVCs (this deletes their data)",
		"Pass --force or --non-interactive to install without this data (the PVCs are kept)")
}

// keepVolumeArg builds a --volume value that matches the existing PVC. With
// mismatches set, it names only the fields that differ.
func keepVolumeArg(volume string, pvc existingPVC, mismatches []pvcMismatch) string {
	parts := []string{"name=" + volume}
	if mismatches == nil {
		parts = append(parts, "type=pvc")
	}
	has := func(field string) bool {
		return mismatches == nil || slices.ContainsFunc(mismatches, func(m pvcMismatch) bool { return m.field == field })
	}
	if has("size") && pvc.size != "" {
		parts = append(parts, "size="+pvc.size)
	}
	if has("storageClass") && pvc.storageClass != "" {
		parts = append(parts, "storageClass="+pvc.storageClass)
	}
	if has("accessMode") && len(pvc.accessModes) == 1 {
		parts = append(parts, "accessMode="+pvc.accessModes[0])
	}
	return strings.Join(parts, ",")
}

func formatMismatches(ms []pvcMismatch) string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s is %s, requested %s", m.field, m.existing, m.requested))
	}
	return strings.Join(out, ", ")
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
