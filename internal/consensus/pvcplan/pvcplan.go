// SPDX-License-Identifier: Apache-2.0

// Package pvcplan compares the existing PVCs of a consensus node with an install request.
// It plans, checks and runs the --expand-pvcs and --recreate-pvcs actions.
package pvcplan

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Client is the subset of *kube.Client used by the PVC plan.
type Client interface {
	ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	GetResource(ctx context.Context, apiVersion, kind, namespace, name string) (*unstructured.Unstructured, bool, error)
	List(ctx context.Context, kind kube.ResourceKind, namespace string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error)
	ResizePVC(ctx context.Context, namespace, name, size string) error
	DeletePVCWithUID(ctx context.Context, namespace, name, uid string) error
	WaitForResource(ctx context.Context, kind kube.ResourceKind, namespace, name string, checkFn kube.CheckFunc, timeout time.Duration) error
}

// Provider resolves a Client at step-execution time. Tests inject a fake.
type Provider func(ctx context.Context) (Client, error)

// DefaultProvider returns a live kube client.
func DefaultProvider(context.Context) (Client, error) {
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

// Plan is the PVC plan of one install and the client that read it.
type Plan struct {
	kc     Client
	inputs models.ConsensusNodeInputs
	plan   pvcPlan
}

// Load lists the namespace PVCs and plans the actions. Errors are decorated.
func Load(ctx context.Context, inputs models.ConsensusNodeInputs, provider Provider) (*Plan, error) {
	kc, plan, err := loadPVCPlan(ctx, inputs, provider)
	if err != nil {
		return nil, err
	}
	return &Plan{kc: kc, inputs: inputs, plan: plan}, nil
}

// HasActions reports whether the plan resizes or deletes a PVC.
func (p *Plan) HasActions() bool { return p.plan.hasActions() }

// loadPVCPlan lists the namespace PVCs and plans the actions. Errors are decorated.
func loadPVCPlan(ctx context.Context, inputs models.ConsensusNodeInputs, provider Provider) (Client, pvcPlan, error) {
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
