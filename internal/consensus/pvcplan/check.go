// SPDX-License-Identifier: Apache-2.0

package pvcplan

import (
	"context"
	"fmt"
	"strings"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Preview is what the install prompts show, from one PVC lookup.
type Preview struct {
	// Remove are the PVCs that --recreate-pvcs deletes; RemoveLines name them with their size.
	Remove      []models.ConsensusPVCRef
	RemoveLines []string
	// Unmounted are the kept PVCs that this install will not mount; Keep has the
	// --volume flags that keep their data.
	Unmounted      []models.ConsensusPVCRef
	UnmountedLines []string
	Keep           string
}

// LoadPreview plans the PVC actions for the install prompts. It returns the
// precheck error when the plan cannot run, so no prompt asks about it. It changes nothing.
func LoadPreview(ctx context.Context, inputs models.ConsensusNodeInputs, provider Provider) (Preview, error) {
	p, err := Load(ctx, inputs, provider)
	if err != nil {
		return Preview{}, err
	}
	return p.Preview(ctx)
}

// Preview returns what the install prompts show. It changes nothing.
func (p *Plan) Preview(ctx context.Context) (Preview, error) {
	var out Preview
	plan := p.plan
	// The prompts run only without --force, so a PVC of another owner stops here.
	if err := checkPVCPlanCanRun(ctx, p.kc, p.inputs, plan, false); err != nil {
		return out, err
	}
	for _, r := range plan.remove {
		out.Remove = append(out.Remove, r.pvc.ref())
		out.RemoveLines = append(out.RemoveLines, fmt.Sprintf("%s (%s)", r.pvc.name, orNone(r.pvc.size)))
	}
	// A changed PVC stops the precheck first, so there is no unmounted prompt.
	if len(plan.drifts) == 0 && len(plan.stranded) > 0 {
		for _, st := range plan.stranded {
			out.Unmounted = append(out.Unmounted, st.pvc.ref())
		}
		var keep []string
		out.UnmountedLines, keep = describeStranded(plan.stranded)
		out.Keep = strings.Join(keep, " ")
	}
	return out, nil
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

// Check stops an install that would silently reuse (drift: --force skips) or not mount
// (stranded: --force/--non-interactive/a confirmed prompt skip) an existing PVC. It also
// validates the --expand-pvcs / --recreate-pvcs actions. It returns the warnings for the
// end summary and changes nothing. --recreate-pvcs deletes only with --force or a
// confirmed prompt, never on --non-interactive alone.
func (p *Plan) Check(ctx context.Context, force, nonInteractive bool) ([]string, error) {
	inputs, plan := p.inputs, p.plan
	if len(plan.drifts) > 0 && !force {
		return nil, pvcDriftError(inputs, plan.drifts)
	}
	if !force && !nonInteractive {
		if unaccepted := unacceptedStranded(inputs, plan.stranded); len(unaccepted) > 0 {
			return nil, pvcStrandedError(inputs, unaccepted)
		}
	}
	if err := p.Validate(ctx, force); err != nil {
		return nil, err
	}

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
	return warnings, nil
}

// Validate checks that each planned action can run and that each delete has consent.
func (p *Plan) Validate(ctx context.Context, force bool) error {
	if err := checkPVCPlanCanRun(ctx, p.kc, p.inputs, p.plan, force); err != nil {
		return err
	}
	return checkPVCRemovalConsent(p.inputs, p.plan.remove, force)
}

// checkPVCPlanCanRun checks that each planned action can run. A failed expand never falls
// back to a delete. The install prompts run it too, so they never ask about a plan that cannot run.
func checkPVCPlanCanRun(ctx context.Context, kc Client, inputs models.ConsensusNodeInputs, plan pvcPlan, force bool) error {
	if err := checkPVCChangesAllowed(inputs, plan, force); err != nil {
		return err
	}

	var problems, keep []string
	for _, d := range plan.expand {
		reason, err := pvcExpandBlocker(ctx, kc, d.pvc)
		if err != nil {
			return err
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

// pvcExpandBlocker returns why a PVC cannot be expanded, or "" when it can. Errors are decorated.
func pvcExpandBlocker(ctx context.Context, kc Client, pvc existingPVC) (string, error) {
	if pvc.phase != "Bound" {
		return fmt.Sprintf("the PVC is %s, not Bound", orNone(pvc.phase)), nil
	}
	if pvc.storageClass == "" {
		return "the PVC has no StorageClass", nil
	}
	sc, found, err := kc.GetResource(ctx, "storage.k8s.io/v1", "StorageClass", "", pvc.storageClass)
	if err != nil {
		return "", errx.Decorate(
			errorx.ExternalError.Wrap(err, "failed to read StorageClass %s", pvc.storageClass),
			reasons.K8sAPIFailed,
			"Verify cluster connectivity and RBAC for reading StorageClasses")
	}
	if !found {
		return fmt.Sprintf("StorageClass %s not found", pvc.storageClass), nil
	}
	// An absent allowVolumeExpansion means false.
	allowed, _, err := unstructured.NestedBool(sc.Object, "allowVolumeExpansion")
	if err != nil {
		return "", errx.Decorate(
			errorx.IllegalFormat.Wrap(err, "StorageClass %s has an allowVolumeExpansion that is not a bool", pvc.storageClass),
			reasons.PreconditionNotMet,
			fmt.Sprintf("Inspect the StorageClass: kubectl get storageclass %s -o yaml", pvc.storageClass))
	}
	if !allowed {
		return fmt.Sprintf("StorageClass %s does not allow volume expansion", pvc.storageClass), nil
	}
	return "", nil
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
