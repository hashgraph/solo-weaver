// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/joomcode/errorx"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/dynamic"
)

const (
	SoloOperatorGroup   = "operator.solo.hiero.org"
	SoloOperatorVersion = "v1alpha1"

	// SoloOperatorAPIVersion is the apiVersion of the solo-operator CRs.
	SoloOperatorAPIVersion = SoloOperatorGroup + "/" + SoloOperatorVersion
)

const (
	KindOrbit            ResourceKind = "Orbit"
	KindConsensusCapsule ResourceKind = "ConsensusCapsule"
	KindNetworkGenesis   ResourceKind = "NetworkGenesis"
	KindHAProxyCapsule   ResourceKind = "HAProxyCapsule"
	KindEnvoyProxy       ResourceKind = "EnvoyProxy"
	KindHelmCapsule      ResourceKind = "HelmCapsule"
)

func init() {
	RegisterKind(KindOrbit, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "orbits",
	})
	RegisterKind(KindConsensusCapsule, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "consensuscapsules",
	})
	RegisterKind(KindNetworkGenesis, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "networkgeneses",
	})
	RegisterKind(KindHAProxyCapsule, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "haproxycapsules",
	})
	RegisterKind(KindEnvoyProxy, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "envoyproxies",
	})
	RegisterKind(KindHelmCapsule, schema.GroupVersionResource{
		Group: SoloOperatorGroup, Version: SoloOperatorVersion, Resource: "helmcapsules",
	})
}

// ApplyOption changes how ApplyTyped sends the apply request.
type ApplyOption func(*metav1.PatchOptions)

// WithDryRun runs validation and admission on the server but saves nothing.
func WithDryRun() ApplyOption {
	return func(o *metav1.PatchOptions) { o.DryRun = []string{metav1.DryRunAll} }
}

// ApplyTyped converts a typed Kubernetes object to unstructured and applies it
// via Server-Side Apply. The object must have TypeMeta set (APIVersion + Kind).
func (c *Client) ApplyTyped(ctx context.Context, obj runtime.Object, opts ...ApplyOption) error {
	data, err := json.Marshal(obj)
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to marshal typed object")
	}

	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(data, &u.Object); err != nil {
		return errorx.InternalError.Wrap(err, "failed to unmarshal to unstructured")
	}

	gvk := u.GroupVersionKind()
	if gvk.Empty() {
		return errorx.IllegalArgument.New("object has no GVK set; ensure TypeMeta is populated")
	}

	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	ns := u.GetNamespace()
	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if ns == "" {
			ns = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(ns)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	force := true
	patchOpts := metav1.PatchOptions{
		FieldManager: "solo-weaver",
		Force:        &force,
	}
	for _, opt := range opts {
		opt(&patchOpts)
	}
	if _, err := dr.Patch(ctx, u.GetName(), types.ApplyPatchType, data, patchOpts); err != nil {
		// A 403 from an admission webhook (ValidatingAdmissionPolicy) or RBAC carries
		// the single most operator-actionable line — the admission message (e.g.
		// "spec.orbit ... must match namespace default"). Surface it verbatim as a
		// rejected-operation error instead of flattening it under a generic
		// "failed to apply" internal-error wrapper that buries the message.
		if kerrors.IsForbidden(err) || kerrors.IsUnauthorized(err) {
			return errorx.RejectedOperation.New("%s", admissionMessage(err))
		}
		return errorx.InternalError.Wrap(err, "failed to apply %s/%s", gvk.Kind, u.GetName())
	}

	return nil
}

// ApplyFieldsAs server-side applies obj under fieldManager. obj must hold only the
// fields this manager owns: SSA removes owned fields that obj leaves out.
func (c *Client) ApplyFieldsAs(ctx context.Context, fieldManager string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if fieldManager == "" {
		return nil, errorx.IllegalArgument.New("field manager must not be empty")
	}
	gvk := obj.GroupVersionKind()
	if gvk.Empty() {
		return nil, errorx.IllegalArgument.New("object has no GVK set; set apiVersion and kind")
	}
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		dr = c.Dyn.Resource(mapping.Resource).Namespace(obj.GetNamespace())
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	data, err := obj.MarshalJSON()
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to marshal %s/%s for server-side apply", gvk.Kind, obj.GetName())
	}

	force := true
	live, err := dr.Patch(ctx, obj.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{
		FieldManager: fieldManager,
		Force:        &force,
	})
	if err != nil {
		if kerrors.IsForbidden(err) || kerrors.IsUnauthorized(err) {
			return nil, errorx.RejectedOperation.New("%s", admissionMessage(err))
		}
		return nil, errorx.InternalError.Wrap(err, "failed to apply %s/%s", gvk.Kind, obj.GetName())
	}
	return live, nil
}

// admissionMessage returns the Kubernetes Status message for a rejected request
// (the admission-webhook / RBAC denial text), which is the operator-actionable
// part of a ValidatingAdmissionPolicy rejection. It falls back to err.Error()
// when no API status is attached.
func admissionMessage(err error) string {
	var status kerrors.APIStatus
	if errors.As(err, &status) {
		if msg := status.Status().Message; msg != "" {
			return msg
		}
	}
	return err.Error()
}

// IsTransientAPIError reports whether err is a short-lived API server or network failure,
// so the same request can succeed later.
func IsTransientAPIError(err error) bool {
	return anyInChain(err, isTransientAPIError)
}

func isTransientAPIError(err error) bool {
	return kerrors.IsServerTimeout(err) || kerrors.IsTimeout(err) || kerrors.IsTooManyRequests(err) ||
		kerrors.IsServiceUnavailable(err) || kerrors.IsInternalError(err) ||
		utilnet.IsConnectionRefused(err) || utilnet.IsConnectionReset(err) ||
		utilnet.IsProbableEOF(err) || utilnet.IsHTTP2ConnectionLost(err) || utilnet.IsTimeout(err)
}
