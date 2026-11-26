// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

const inClusterSentinel = "in-cluster"

type ResourceKind string

func (k ResourceKind) String() string { return string(k) }

const (
	KindNode         ResourceKind = "Node"
	KindService      ResourceKind = "Service"
	KindNamespace    ResourceKind = "Namespace"
	KindConfigMap    ResourceKind = "ConfigMap"
	KindPod          ResourceKind = "Pod"
	KindDeployment   ResourceKind = "Deployment"
	KindStatefulSet  ResourceKind = "StatefulSet"
	KindDaemonSet    ResourceKind = "DaemonSet"
	KindJob          ResourceKind = "Job"
	KindPVC          ResourceKind = "PersistentVolumeClaim"
	KindPV           ResourceKind = "PersistentVolume"
	KindCRD          ResourceKind = "CustomResourceDefinition"
	KindEvent        ResourceKind = "Event"
	KindStorageClass ResourceKind = "StorageClass"
)

var kindToGVR = map[ResourceKind]schema.GroupVersionResource{
	KindNode:         {Group: "", Version: "v1", Resource: "nodes"},
	KindService:      {Group: "", Version: "v1", Resource: "services"},
	KindNamespace:    {Group: "", Version: "v1", Resource: "namespaces"},
	KindConfigMap:    {Group: "", Version: "v1", Resource: "configmaps"},
	KindPod:          {Group: "", Version: "v1", Resource: "pods"},
	KindDeployment:   {Group: "apps", Version: "v1", Resource: "deployments"},
	KindStatefulSet:  {Group: "apps", Version: "v1", Resource: "statefulsets"},
	KindDaemonSet:    {Group: "apps", Version: "v1", Resource: "daemonsets"},
	KindJob:          {Group: "batch", Version: "v1", Resource: "jobs"},
	KindPVC:          {Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
	KindPV:           {Group: "", Version: "v1", Resource: "persistentvolumes"},
	KindCRD:          {Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
	KindEvent:        {Group: "", Version: "v1", Resource: "events"},
	KindStorageClass: {Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"},
}

func RegisterKind(kind ResourceKind, gvr schema.GroupVersionResource) {
	kindToGVR[kind] = gvr
	key := gvr.Group + "/" + gvr.Version + "/" + gvr.Resource
	gvrToKind[key] = kind
}

var gvrToKind = map[string]ResourceKind{}

func init() {
	for k, v := range kindToGVR {
		key := v.Group + "/" + v.Version + "/" + v.Resource
		gvrToKind[key] = k
	}
}

func ToGroupVersionResource(kind ResourceKind) (schema.GroupVersionResource, error) {
	gvr, ok := kindToGVR[kind]
	if !ok {
		return schema.GroupVersionResource{}, errorx.IllegalArgument.New("unsupported resource kind: %s", kind)
	}
	return gvr, nil
}

func ToResourceKind(gvr schema.GroupVersionResource) ResourceKind {
	key := gvr.Group + "/" + gvr.Version + "/" + gvr.Resource
	if kind, ok := gvrToKind[key]; ok {
		return kind
	}
	return ResourceKind(gvr.Resource) // fallback
}

type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
	PhaseUnknown   Phase = "Unknown"
)

var knownPhases = map[string]Phase{
	"Pending":   PhasePending,
	"Running":   PhaseRunning,
	"Succeeded": PhaseSucceeded,
	"Failed":    PhaseFailed,
	"Unknown":   PhaseUnknown,
}

func (p Phase) String() string {
	return string(p)
}

// ToPhase converts a string to a Phase, normalizing the case
func ToPhase(s string) Phase {
	sn := cases.Title(language.Und, cases.NoLower).String(strings.ToLower(strings.TrimSpace(s)))
	if p, ok := knownPhases[sn]; ok {
		return p
	}
	return Phase(s)
}

// RegisterPhase allows registering a new Phase value
func RegisterPhase(name string) Phase {
	p := Phase(name)
	knownPhases[name] = p
	return p
}

// CheckFunc defines a function type for checking resource conditions
// Notes: when err != nil, obj may be nil.
// CheckFunc should handle API errors like IsNotFound, IsForbidden.
type CheckFunc func(obj *unstructured.Unstructured, err error) (bool, error)

// =====================
// Client
// =====================

// Client wraps Kubernetes dynamic client and REST mapper
// It is intended to be a replacement of invoking kubectl commands directly
type Client struct {
	Dyn    dynamic.Interface
	Mapper *restmapper.DeferredDiscoveryRESTMapper
}

// ClientProviderFromContext is a function that provides a kube client instance from context.
// ClientFromContext can be used for this provider type
type ClientProviderFromContext func(ctx context.Context) (*Client, error)

// ClientProvider is a function that provides a kube client.
// Wrap NewClient in a closure to use it as one.
type ClientProvider func() (*Client, error)

// Context key for kube client
type kubeClientKeyType struct{}

var kubeClientKey = kubeClientKeyType{}

func ClientFromContext(ctx context.Context) (*Client, error) {
	if ctx == nil {
		return nil, errorx.IllegalArgument.New("context is nil")
	}

	val := ctx.Value(kubeClientKey)
	if val == nil {
		return nil, errorx.IllegalArgument.New("kube client not found in context")
	}

	kc, ok := val.(*Client)
	if !ok || kc == nil {
		return nil, errorx.IllegalArgument.New("invalid kube client stored in context")
	}

	return kc, nil
}

func WithKubeClient(ctx context.Context, kc *Client) context.Context {
	return context.WithValue(ctx, kubeClientKey, kc)
}

// clientOptions are the NewClient settings a ClientOption changes.
type clientOptions struct {
	kubeconfig string
	timeout    time.Duration
}

// ClientOption changes how NewClient builds its client.
type ClientOption func(*clientOptions)

// WithKubeconfig makes NewClient read only the kubeconfig at path, instead of
// the in-cluster config, $KUBECONFIG or ~/.kube/config.
func WithKubeconfig(path string) ClientOption {
	return func(o *clientOptions) { o.kubeconfig = path }
}

// WithRequestTimeout bounds every request the client makes, discovery
// included, which a context deadline does not reach.
func WithRequestTimeout(d time.Duration) ClientOption {
	return func(o *clientOptions) { o.timeout = d }
}

// NewClient creates a Kubernetes client that automatically detects
// whether it is running inside a cluster or using a kubeconfig file.
// It returns a fully prepared dynamic client + discovery mapper.
func NewClient(opts ...ClientOption) (*Client, error) {
	var o clientOptions
	for _, opt := range opts {
		opt(&o)
	}

	var config *rest.Config
	var err error
	if o.kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", o.kubeconfig)
		if err != nil {
			return nil, errorx.IllegalArgument.Wrap(err, "failed to load kubeconfig %s", o.kubeconfig)
		}
	} else if config, err = loadKubeConfig(); err != nil {
		return nil, err
	}
	if o.timeout > 0 {
		config.Timeout = o.timeout
	}

	// Create dynamic client
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to create dynamic client")
	}

	// Create discovery client
	disco, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to create discovery client")
	}

	// Create RESTMapper (auto-refreshing)
	memcache := memory.NewMemCacheClient(disco)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memcache)

	// Warm discovery cache to avoid first-call latency
	_, _ = mapper.ResourcesFor(schema.GroupVersionResource{Resource: "pods"})

	return &Client{
		Dyn:    dyn,
		Mapper: mapper,
	}, nil
}

// ---------------------------------------------------------------------
// loadKubeConfig detects in-cluster configuration or falls back
// to a kubeconfig file. Supports multi-KUBECONFIG paths.
// ---------------------------------------------------------------------
func loadKubeConfig() (*rest.Config, error) {
	// Detect in-cluster
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, errorx.IllegalArgument.Wrap(err, "failed to load in-cluster config")
		}
		return cfg, nil
	}

	// Detect KUBECONFIG (supports : separated multi-path)
	kubeconfigEnv := os.Getenv("KUBECONFIG")
	if kubeconfigEnv != "" {
		cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigEnv)
		if err != nil {
			return nil, errorx.IllegalArgument.Wrap(err, "failed to load kubeconfig from $KUBECONFIG")
		}
		return cfg, nil
	}

	// Default ~/.kube/config
	defaultPath := filepath.Join(os.Getenv("HOME"), ".kube", "config")
	cfg, err := clientcmd.BuildConfigFromFlags("", defaultPath)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err,
			"failed to load default kubeconfig at %s", defaultPath)
	}
	return cfg, nil
}

// =====================
// Manifest Parsing
// =====================

// parseManifests reads and parses Kubernetes manifests from the given file path
func parseManifests(manifestPath string) ([]*unstructured.Unstructured, error) {
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "error reading manifest")
	}

	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
	var objs []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if err == io.EOF {
				break
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				continue
			}
			return nil, errorx.IllegalFormat.Wrap(err, "error decoding yaml")
		}
		if len(u.Object) == 0 {
			continue
		}
		objs = append(objs, u)
	}
	return objs, nil
}

// =====================
// ResourceKind Processing
// =====================

// resourceHandler defines a function type for processing a resource
type resourceHandler func(ctx context.Context, mapping *meta.RESTMapping, dr dynamic.ResourceInterface, u *unstructured.Unstructured) error

// processResources processes a list of unstructured objects using the given handler function
func (c *Client) processResources(ctx context.Context, objs []*unstructured.Unstructured, handler resourceHandler) error {
	for _, u := range objs {
		gvk := schema.FromAPIVersionAndKind(u.GetAPIVersion(), u.GetKind())
		mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return errorx.IllegalArgument.Wrap(err, "error in restmapping %s", gvk.String())
		}

		var dr dynamic.ResourceInterface
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			ns := u.GetNamespace()
			if ns == "" {
				ns = "default"
			}
			dr = c.Dyn.Resource(mapping.Resource).Namespace(ns)
		} else {
			dr = c.Dyn.Resource(mapping.Resource)
		}

		if err := handler(ctx, mapping, dr, u); err != nil {
			return err
		}
	}
	return nil
}

// =====================
// Apply / Delete Manifests
// =====================

// ApplyManifest applies resources defined in the given manifest file using
// Server-Side Apply (SSA). A single PATCH per resource replaces the previous
// Get → Create/Update two-step, eliminating the 409 Conflict race that occurs
// when a controller (e.g. the storage provisioner) mutates a resource between
// the Get and the Update.
//
// SSA rules that matter here:
//   - No resourceVersion is sent — the API server handles optimistic concurrency.
//   - fieldManager "solo-weaver" declares ownership of every field in the manifest.
//   - force:true tells the API server to accept the manifest's values even when
//     they conflict with fields managed by other actors, resolving ownership
//     conflicts in favor of "solo-weaver" and potentially changing existing values.
//   - Create-or-update is handled automatically by the API server; no explicit
//     IsNotFound branch is needed.
//
// Manifests must only contain desired-state fields (no status, resourceVersion,
// uid, managedFields). The block-node storage-config templates already satisfy
// this requirement.
func (c *Client) ApplyManifest(ctx context.Context, manifestPath string) error {
	objs, err := parseManifests(manifestPath)
	if err != nil {
		return err
	}

	handler := func(ctx context.Context, mapping *meta.RESTMapping, dr dynamic.ResourceInterface, u *unstructured.Unstructured) error {
		data, err := u.MarshalJSON()
		if err != nil {
			return errorx.InternalError.Wrap(err, "error marshaling %s/%s for server-side apply", mapping.Resource.Resource, u.GetName())
		}

		force := true
		if _, err := dr.Patch(ctx, u.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{
			FieldManager: "solo-weaver",
			Force:        &force,
		}); err != nil {
			if kerrors.IsBadRequest(err) || kerrors.IsInvalid(err) {
				return errorx.IllegalArgument.Wrap(err, "error during apply %s/%s", mapping.Resource.Resource, u.GetName())
			}
			if kerrors.IsForbidden(err) || kerrors.IsUnauthorized(err) {
				return errorx.ExternalError.Wrap(err, "error during apply %s/%s", mapping.Resource.Resource, u.GetName())
			}
			return errorx.InternalError.Wrap(err, "error during apply %s/%s", mapping.Resource.Resource, u.GetName())
		}
		return nil
	}

	return c.processResources(ctx, objs, handler)
}

// DeleteManifest deletes resources defined in the given manifest file
func (c *Client) DeleteManifest(ctx context.Context, manifestPath string) error {
	objs, err := parseManifests(manifestPath)
	if err != nil {
		return err
	}

	handler := func(ctx context.Context, mapping *meta.RESTMapping, dr dynamic.ResourceInterface, u *unstructured.Unstructured) error {
		policy := metav1.DeletePropagationBackground
		if err := dr.Delete(ctx, u.GetName(), metav1.DeleteOptions{
			PropagationPolicy: &policy,
		}); err != nil && !kerrors.IsNotFound(err) {
			return errorx.InternalError.Wrap(err, "error during delete %s/%s", mapping.Resource.Resource, u.GetName())
		}
		return nil
	}

	return c.processResources(ctx, objs, handler)
}

// ListPVCs returns all PersistentVolumeClaims in the given namespace that match
// the provided label selector. An empty selector matches all PVCs in the namespace.
func (c *Client) ListPVCs(ctx context.Context, namespace, labelSelector string) ([]unstructured.Unstructured, error) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}
	list, err := c.Dyn.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to list PVCs in namespace %s with selector %q", namespace, labelSelector)
	}
	return list.Items, nil
}

// ListPVs returns all cluster-scoped PersistentVolumes that match the provided
// label selector. Callers that want namespace-scoped results should filter the
// returned items by spec.claimRef.namespace afterwards (PVs are cluster-scoped,
// so namespace cannot be a list parameter).
func (c *Client) ListPVs(ctx context.Context, labelSelector string) ([]unstructured.Unstructured, error) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumes"}
	list, err := c.Dyn.Resource(gvr).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to list PVs with selector %q", labelSelector)
	}
	return list.Items, nil
}

// DeletePV deletes a PersistentVolume by name.
// Returns nil if the PV doesn't exist.
func (c *Client) DeletePV(ctx context.Context, name string) error {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumes"}
	policy := metav1.DeletePropagationBackground
	err := c.Dyn.Resource(gvr).Delete(ctx, name, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	if err != nil && !kerrors.IsNotFound(err) {
		return errorx.InternalError.Wrap(err, "failed to delete PV %s", name)
	}
	return nil
}

// DeletePVC deletes a PersistentVolumeClaim by name and namespace.
// Returns nil if the PVC doesn't exist.
func (c *Client) DeletePVC(ctx context.Context, namespace, name string) error {
	return c.DeletePVCWithUID(ctx, namespace, name, "")
}

// ErrPVCReplaced is returned when the PVC to delete has a different UID: it was created again.
var ErrPVCReplaced = errorx.IllegalState.NewSubtype("pvc_replaced")

// DeletePVCWithUID deletes a PVC only if its UID is uid; an empty uid skips the check.
// A missing PVC is not an error. A PVC with a different UID is kept and returns an error.
func (c *Client) DeletePVCWithUID(ctx context.Context, namespace, name, uid string) error {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}
	policy := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{PropagationPolicy: &policy}
	if uid != "" {
		u := types.UID(uid)
		opts.Preconditions = &metav1.Preconditions{UID: &u}
	}
	err := c.Dyn.Resource(gvr).Namespace(namespace).Delete(ctx, name, opts)
	if kerrors.IsConflict(err) {
		return ErrPVCReplaced.Wrap(err, "PVC %s/%s is not the checked PVC (its UID changed), so it is kept", namespace, name)
	}
	if err != nil && !kerrors.IsNotFound(err) {
		return errorx.InternalError.Wrap(err, "failed to delete PVC %s/%s", namespace, name)
	}
	return nil
}

// ResizePVC sets spec.resources.requests.storage of a PVC to size with a merge patch.
// Kubernetes allows only a larger size on a bound PVC whose StorageClass allows expansion.
func (c *Client) ResizePVC(ctx context.Context, namespace, name, size string) error {
	patch, err := json.Marshal(map[string]interface{}{
		"spec": map[string]interface{}{
			"resources": map[string]interface{}{"requests": map[string]interface{}{"storage": size}},
		},
	})
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to build resize patch for PVC %s/%s", namespace, name)
	}
	gvr := kindToGVR[KindPVC]
	if _, err := c.Dyn.Resource(gvr).Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return errorx.ExternalError.Wrap(err, "failed to resize PVC %s/%s to %s", namespace, name, size)
	}
	return nil
}

// DeleteStatefulSet deletes a StatefulSet by name and namespace using orphan cascading.
// Orphan cascading removes the StatefulSet controller object but keeps the pods running.
// This is required when upgrading a StatefulSet that needs volumeClaimTemplates changes,
// since Kubernetes forbids in-place updates to those fields.
// Returns nil if the StatefulSet doesn't exist.
func (c *Client) DeleteStatefulSet(ctx context.Context, namespace, name string) error {
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	policy := metav1.DeletePropagationOrphan
	err := c.Dyn.Resource(gvr).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	if err != nil && !kerrors.IsNotFound(err) {
		return errorx.InternalError.Wrap(err, "failed to delete StatefulSet %s/%s", namespace, name)
	}
	return nil
}

// ResourceExists checks if a resource exists in the cluster.
// For cluster-scoped resources, pass empty string for namespace.
// The apiVersion should be in the format "group/version" (e.g., "external-secrets.io/v1beta1").
func (c *Client) ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if namespace == "" {
			namespace = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	_, err = dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return false, nil
		}
		return false, errorx.InternalError.Wrap(err, "failed to get %s/%s", kind, name)
	}
	return true, nil
}

// DeleteResource deletes a resource by apiVersion/kind/namespace/name and reports
// whether it deleted anything (false = the resource did not exist).
// For cluster-scoped resources, pass empty string for namespace. For namespaced
// kinds an empty namespace is rejected, NOT defaulted to "default".
// The apiVersion should be in the format "group/version" (e.g., "external-secrets.io/v1").
func (c *Client) DeleteResource(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		// ResourceExists defaults an empty namespace to "default"; a delete must not.
		// A caller that forgot to set the namespace means "I don't know where", not
		// "remove it from default".
		if namespace == "" {
			return false, errorx.IllegalArgument.New("namespace is required to delete %s/%s", kind, name)
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	policy := metav1.DeletePropagationBackground
	if err := dr.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil {
		if kerrors.IsNotFound(err) {
			return false, nil
		}
		return false, errorx.ExternalError.Wrap(err, "failed to delete %s/%s", kind, name)
	}
	return true, nil
}

// IsKindNotServed reports whether err comes from a REST mapping of a kind the cluster does not
// serve (its CRD is absent). It walks errorx causes, which errors.Is cannot see through.
func IsKindNotServed(err error) bool {
	return anyInChain(err, meta.IsNoMatchError)
}

// anyInChain reports whether match is true for err or for one of its causes.
// It walks errorx causes, which errors.Is and errors.As cannot see through.
func anyInChain(err error, match func(error) bool) bool {
	for e := err; e != nil; {
		if match(e) {
			return true
		}
		if ex := errorx.Cast(e); ex != nil {
			e = ex.Cause()
			continue
		}
		e = errors.Unwrap(e)
	}
	return false
}

// ResourceChecker is the part of *Client that ResourceAbsent needs, so callers can pass a narrow fake.
type ResourceChecker interface {
	ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
}

// ResourceAbsent reports whether a resource is absent. A kind the cluster does not serve counts as absent.
func ResourceAbsent(ctx context.Context, rc ResourceChecker, apiVersion, kind, namespace, name string) (bool, error) {
	exists, err := rc.ResourceExists(ctx, apiVersion, kind, namespace, name)
	if err != nil {
		if IsKindNotServed(err) {
			return true, nil
		}
		return false, err
	}
	return !exists, nil
}

// RemoveOwnerReference drops every ownerReference to ownerKind/ownerName from a namespaced
// resource, so deleting that owner does not garbage-collect it. It reports whether it changed anything.
func (c *Client) RemoveOwnerReference(ctx context.Context, kind ResourceKind, namespace, name, ownerKind, ownerName string) (bool, error) {
	gvr, err := ToGroupVersionResource(kind)
	if err != nil {
		return false, err
	}
	dr := c.Dyn.Resource(gvr).Namespace(namespace)

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return false, nil
		}
		return false, errorx.ExternalError.Wrap(err, "failed to get %s %s/%s", kind, namespace, name)
	}

	refs := obj.GetOwnerReferences()
	kept := make([]metav1.OwnerReference, 0, len(refs))
	for _, r := range refs {
		if r.Kind != ownerKind || r.Name != ownerName {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(refs) {
		return false, nil
	}

	// Update carries the read resourceVersion, so a concurrent change fails instead of being overwritten.
	obj.SetOwnerReferences(kept)
	if _, err := dr.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return false, errorx.ExternalError.Wrap(err, "failed to remove %s %s owner from %s %s/%s", ownerKind, ownerName, kind, namespace, name)
	}
	return true, nil
}

// GetResourceNestedString retrieves a nested string value from a Kubernetes resource.
// For cluster-scoped resources, pass empty string for namespace.
// The apiVersion should be in the format "group/version" (e.g., "external-secrets.io/v1beta1").
// The fields parameter specifies the path to the nested string (e.g., "spec", "provider", "vault", "server").
// Returns empty string if the resource doesn't exist or the field is not found.
func (c *Client) GetResourceNestedString(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (string, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return "", errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if namespace == "" {
			namespace = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return "", nil
		}
		return "", errorx.InternalError.Wrap(err, "failed to get %s/%s", kind, name)
	}

	value, found, err := unstructured.NestedString(obj.Object, fields...)
	if err != nil || !found {
		return "", nil
	}

	return value, nil
}

// GetResourceNestedInt64 retrieves a nested int64 value from a Kubernetes resource.
// For cluster-scoped resources, pass empty string for namespace.
// Returns (0, false, nil) if the resource doesn't exist or the field is not found.
func (c *Client) GetResourceNestedInt64(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (int64, bool, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return 0, false, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if namespace == "" {
			namespace = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return 0, false, nil
		}
		return 0, false, errorx.InternalError.Wrap(err, "failed to get %s/%s", kind, name)
	}

	value, found, err := unstructured.NestedInt64(obj.Object, fields...)
	if err != nil || !found {
		return 0, false, nil
	}

	return value, true, nil
}

// GetResourceNestedBool retrieves a nested bool value from a Kubernetes resource.
// For cluster-scoped resources, pass empty string for namespace.
// Returns (false, false, nil) if the resource doesn't exist or the field is not found.
func (c *Client) GetResourceNestedBool(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (bool, bool, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, false, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if namespace == "" {
			namespace = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, errorx.ExternalError.Wrap(err, "failed to get %s/%s", kind, name)
	}

	value, found, err := unstructured.NestedBool(obj.Object, fields...)
	if err != nil || !found {
		return false, false, nil
	}
	return value, true, nil
}

// GetResourceNestedMap retrieves a nested object (map) from a Kubernetes resource.
// Returns (nil, false, nil) if the resource or the field is absent.
func (c *Client) GetResourceNestedMap(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (map[string]interface{}, bool, error) {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, false, errorx.IllegalArgument.Wrap(err, "failed to get REST mapping for %s", gvk.String())
	}

	var dr dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if namespace == "" {
			namespace = "default"
		}
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(mapping.Resource)
	}

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errorx.InternalError.Wrap(err, "failed to get %s/%s", kind, name)
	}

	m, found, err := unstructured.NestedMap(obj.Object, fields...)
	if err != nil {
		return nil, false, errorx.InternalError.Wrap(err, "reading nested field on %s/%s", kind, name)
	}
	return m, found, nil
}

// GetSecretKeys returns the keys present in a Kubernetes Secret's data field.
// Returns nil and no error if the secret does not exist.
func (c *Client) GetSecretKeys(ctx context.Context, namespace, name string) ([]string, error) {
	dr := c.Dyn.Resource(schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "secrets",
	}).Namespace(namespace)

	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errorx.InternalError.Wrap(err, "failed to get Secret %s/%s", namespace, name)
	}

	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	return keys, nil
}

// secretsGVR is the GroupVersionResource for core v1 Secrets.
var secretsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

// ApplySecret creates or updates an Opaque Secret via Server-Side Apply, keeping
// the key bytes in memory (no temp file). The named data values are stored
// base64-encoded under .data. fieldManager "solo-weaver" owns the fields it sets,
// matching ApplyManifest; force resolves ownership conflicts in weaver's favor.
func (c *Client) ApplySecret(ctx context.Context, namespace, name string, data map[string][]byte, labels, annotations map[string]string) error {
	encoded := make(map[string]interface{}, len(data))
	for k, v := range data {
		encoded[k] = base64.StdEncoding.EncodeToString(v)
	}

	metadata := map[string]interface{}{
		"name":      name,
		"namespace": namespace,
	}
	if len(labels) > 0 {
		lbls := make(map[string]interface{}, len(labels))
		for k, v := range labels {
			lbls[k] = v
		}
		metadata["labels"] = lbls
	}
	if len(annotations) > 0 {
		anns := make(map[string]interface{}, len(annotations))
		for k, v := range annotations {
			anns[k] = v
		}
		metadata["annotations"] = anns
	}

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   metadata,
		"type":       "Opaque",
		"data":       encoded,
	}}

	payload, err := obj.MarshalJSON()
	if err != nil {
		return errorx.InternalError.Wrap(err, "marshal Secret %s/%s for server-side apply", namespace, name)
	}

	force := true
	dr := c.Dyn.Resource(secretsGVR).Namespace(namespace)
	if _, err := dr.Patch(ctx, name, types.ApplyPatchType, payload, metav1.PatchOptions{
		FieldManager: "solo-weaver",
		Force:        &force,
	}); err != nil {
		if kerrors.IsForbidden(err) || kerrors.IsUnauthorized(err) {
			return errorx.ExternalError.Wrap(err, "apply Secret %s/%s", namespace, name)
		}
		return errorx.InternalError.Wrap(err, "apply Secret %s/%s", namespace, name)
	}
	return nil
}

// SecretInfo is a Secret's name and metadata, without its data.
type SecretInfo struct {
	Name        string
	Labels      map[string]string
	Annotations map[string]string
}

// GetSecretInfo returns a Secret's name and metadata, without its data. The
// second result is false (with no error) when the Secret does not exist.
func (c *Client) GetSecretInfo(ctx context.Context, namespace, name string) (*SecretInfo, bool, error) {
	obj, err := c.Dyn.Resource(secretsGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errorx.InternalError.Wrap(err, "get Secret %s/%s", namespace, name)
	}
	return &SecretInfo{Name: obj.GetName(), Labels: obj.GetLabels(), Annotations: obj.GetAnnotations()}, true, nil
}

// PatchSecretLabels sets the given labels on a Secret with a merge patch that
// touches only metadata.labels. The Secret's data is never sent, so it cannot be
// overwritten. Labels not in the map are left as they are.
func (c *Client) PatchSecretLabels(ctx context.Context, namespace, name string, labels map[string]string) error {
	body, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"labels": labels}})
	if err != nil {
		return errorx.InternalError.Wrap(err, "marshal label patch for Secret %s/%s", namespace, name)
	}
	if _, err := c.Dyn.Resource(secretsGVR).Namespace(namespace).Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{FieldManager: "solo-weaver"}); err != nil {
		if kerrors.IsForbidden(err) || kerrors.IsUnauthorized(err) {
			return errorx.ExternalError.Wrap(err, "label Secret %s/%s", namespace, name)
		}
		return errorx.InternalError.Wrap(err, "label Secret %s/%s", namespace, name)
	}
	return nil
}

// ListSecrets returns the Secrets in a namespace that match a label selector
// (empty selects all), sorted by name. Only metadata is returned; read the data
// with GetSecretData.
func (c *Client) ListSecrets(ctx context.Context, namespace, labelSelector string) ([]SecretInfo, error) {
	list, err := c.Dyn.Resource(secretsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "list Secrets in %s (selector %q)", namespace, labelSelector)
	}
	out := make([]SecretInfo, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, SecretInfo{Name: item.GetName(), Labels: item.GetLabels(), Annotations: item.GetAnnotations()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GetSecretData returns a Secret's decoded data values. The second result is
// false (with no error) when the Secret does not exist.
func (c *Client) GetSecretData(ctx context.Context, namespace, name string) (map[string][]byte, bool, error) {
	dr := c.Dyn.Resource(secretsGVR).Namespace(namespace)
	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errorx.InternalError.Wrap(err, "get Secret %s/%s", namespace, name)
	}

	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	out := make(map[string][]byte, len(data))
	for k, v := range data {
		s, ok := v.(string)
		if !ok {
			return nil, false, errorx.IllegalState.New("Secret %s/%s data key %q is not a string", namespace, name, k)
		}
		decoded, derr := base64.StdEncoding.DecodeString(s)
		if derr != nil {
			return nil, false, errorx.IllegalState.Wrap(derr, "decode Secret %s/%s data key %q", namespace, name, k)
		}
		out[k] = decoded
	}
	return out, true, nil
}

// =====================
// Generic WaitFor
// =====================

type WaitOptions struct {
	// NamePrefix restricts the list of returned objects to those whose names start with the given prefix.
	// +optional
	NamePrefix string `json:"namePrefix,omitempty"`
	// A selector to restrict the list of returned objects by their labels.
	// Defaults to everything.
	// +optional
	LabelSelector string `json:"labelSelector,omitempty"`
	// A selector to restrict the list of returned objects by their fields.
	// Defaults to everything.
	// +optional
	FieldSelector string `json:"fieldSelector,omitempty"`
}

func (w WaitOptions) AsListOptions() metav1.ListOptions {
	return metav1.ListOptions{
		LabelSelector: w.LabelSelector,
		FieldSelector: w.FieldSelector,
	}
}

func (w WaitOptions) String() string {
	var parts []string
	if w.NamePrefix != "" {
		parts = append(parts, "namePrefix="+w.NamePrefix)
	}
	if w.LabelSelector != "" {
		parts = append(parts, "labelSelector="+w.LabelSelector)
	}
	if w.FieldSelector != "" {
		parts = append(parts, "fieldSelector="+w.FieldSelector)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// List lists resources of the given kind in the specified namespace with optional filtering.
// If opts.NamePrefix is set, client-side filtering is applied to return only resources
// whose names start with the specified prefix.
func (c *Client) List(ctx context.Context, kind ResourceKind, namespace string, opts WaitOptions) (*unstructured.UnstructuredList, error) {
	gvr, err := ToGroupVersionResource(kind)
	if err != nil {
		return nil, err
	}

	var dr dynamic.ResourceInterface
	if namespace != "" {
		dr = c.Dyn.Resource(gvr).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(gvr)
	}

	list, err := dr.List(ctx, opts.AsListOptions())
	if err != nil {
		// Return the unwrapped error to preserve Kubernetes error semantics
		// (e.g., kerrors.IsNotFound) for callers that need to check error types
		return nil, err
	}

	// No prefix filtering required
	if opts.NamePrefix == "" {
		return list, nil
	}

	// Client-side filtering by prefix
	filtered := &unstructured.UnstructuredList{
		Items: make([]unstructured.Unstructured, 0, len(list.Items)),
	}

	// Preserve metadata
	filtered.SetGroupVersionKind(list.GroupVersionKind())
	filtered.SetResourceVersion(list.GetResourceVersion())
	filtered.SetContinue(list.GetContinue())

	for _, item := range list.Items {
		if strings.HasPrefix(item.GetName(), opts.NamePrefix) {
			filtered.Items = append(filtered.Items, item)
		}
	}

	return filtered, nil
}

// WaitForResources waits until all resources of the given kind in the specified namespace
// satisfy the condition defined by checkFn within the timeout.
// It returns an error if the timeout is reached or if any fatal API errors occur.
func (c *Client) WaitForResources(
	ctx context.Context,
	kind ResourceKind,
	namespace string,
	checkFn CheckFunc,
	timeout time.Duration,
	opts WaitOptions,
) error {

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errorx.IllegalState.New(
				"timed out waiting for %s in ns=%s with opts=%s",
				kind, namespace, opts.String(),
			)

		case <-ticker.C:
			items, err := c.List(ctx, kind, namespace, opts)
			if err != nil {
				if kerrors.IsNotFound(err) {
					// Resource not created yet → keep waiting
					continue
				}

				if isFatalAPIError(err) {
					return errorx.InternalError.Wrap(err, "fatal API error listing for %s in ns=%s", kind, namespace)
				}

				return errorx.InternalError.Wrap(
					err, "list failed while waiting for %s in ns=%s",
					kind, namespace,
				)
			}

			if len(items.Items) == 0 {
				// No items matched → keep waiting
				continue
			}

			// All or nothing: every resource must satisfy condition
			allReady := true
			for _, item := range items.Items {
				ok, err := checkFn(item.DeepCopy(), nil)
				if err != nil {
					return err
				}
				if !ok {
					allReady = false
					break
				}
			}

			if allReady {
				return nil
			}
		}
	}
}

// WaitForResourcesDeletion waits until all resources of the given kind matching the options
// are deleted from the specified namespace within the timeout.
// It returns nil when no matching resources exist, or an error if the timeout is reached.
func (c *Client) WaitForResourcesDeletion(
	ctx context.Context,
	kind ResourceKind,
	namespace string,
	timeout time.Duration,
	opts WaitOptions,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errorx.IllegalState.New(
				"timed out waiting for %s deletion in ns=%s with opts=%s",
				kind, namespace, opts.String(),
			)

		case <-ticker.C:
			items, err := c.List(ctx, kind, namespace, opts)
			if err != nil {
				if kerrors.IsNotFound(err) {
					// Resource type not found or namespace gone → resources are deleted
					return nil
				}

				if isFatalAPIError(err) {
					return errorx.InternalError.Wrap(err, "fatal API error listing for %s in ns=%s", kind, namespace)
				}

				return errorx.InternalError.Wrap(
					err, "list failed while waiting for %s deletion in ns=%s",
					kind, namespace,
				)
			}

			// No items means all resources have been deleted
			if len(items.Items) == 0 {
				return nil
			}
		}
	}
}

// WaitForResource waits until the specified resource of the given kind in the specified namespace
// satisfies the condition defined by checkFn within the timeout.
// It returns an error if the timeout is reached or if any fatal API errors occur.
func (c *Client) WaitForResource(
	ctx context.Context,
	kind ResourceKind,
	namespace, name string,
	checkFn CheckFunc,
	timeout time.Duration,
) error {

	gvr, err := ToGroupVersionResource(kind)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var dr dynamic.ResourceInterface
	if namespace != "" {
		dr = c.Dyn.Resource(gvr).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(gvr)
	}

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errorx.IllegalState.Wrap(
				ctx.Err(),
				"timeout waiting for %s/%s in namespace=%s",
				gvr.Resource, name, namespace,
			)

		case <-ticker.C:
			obj, err := dr.Get(ctx, name, metav1.GetOptions{})
			if err != nil && isFatalAPIError(err) {
				return errorx.InternalError.Wrap(err, "fatal API error waiting for %s/%s", gvr.Resource, name)
			}

			// DeepCopy for safety
			if obj != nil {
				obj = obj.DeepCopy()
			}

			// Delegate handling of errors and readiness to checkFn.
			done, checkErr := checkFn(obj, err)
			if checkErr != nil {
				return checkErr
			}

			if done {
				return nil
			}
		}
	}
}

func isFatalAPIError(err error) bool {
	return kerrors.IsForbidden(err) ||
		kerrors.IsUnauthorized(err) ||
		kerrors.IsInvalid(err) ||
		kerrors.IsBadRequest(err)
}

// sleepWithContext sleeps for the given duration or returns early if the context is done
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WaitForContainer waits until the specified container in the given Pod is ready
// or has terminated successfully within the timeout. It returns an error when the
// container terminates with a non-zero exit code or on other failures.
func (c *Client) WaitForContainer(ctx context.Context, namespace string, checkFn CheckFunc, timeout time.Duration, opts WaitOptions) error {
	return c.WaitForResources(ctx, KindPod, namespace, checkFn, timeout, opts)
}

// =====================
// Condition Functions
// =====================

// IsPresent checks if the item exists
func IsPresent(obj *unstructured.Unstructured, err error) (bool, error) {
	if err == nil {
		return true, nil
	}

	if kerrors.IsNotFound(err) {
		return false, nil
	}

	return false, err
}

// IsDeleted checks if a resource has been deleted (returns true if obj is nil or error is NotFound)
func IsDeleted(obj *unstructured.Unstructured, err error) (bool, error) {
	// If there's an error, check if it's NotFound
	if err != nil {
		if kerrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	// If no error, the object should exist (not deleted)
	if obj != nil {
		return false, nil
	}

	// obj is nil but no error - inconsistent state
	return false, errorx.IllegalState.New("resource returned nil object with no error")
}

// IsNodeReady checks if a Node has Ready condition == True
func IsNodeReady(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, nil
	}

	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "Ready" {
			if m["status"] == "True" {
				return true, nil
			}
			return false, nil
		}
	}
	return false, nil
}

// IsPodReady checks if a Pod is in Ready condition
func IsPodReady(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	status, found, _ := unstructured.NestedMap(obj.Object, "status")
	if !found {
		return false, nil
	}

	phase, _, _ := unstructured.NestedString(status, "phase")
	if phase == "Failed" {
		return false, errorx.IllegalState.New("pod %q failed", obj.GetName())
	}
	if phase != "Running" {
		return false, nil
	}

	conditions, found, _ := unstructured.NestedSlice(status, "conditions")
	if !found {
		return false, nil
	}

	for _, c := range conditions {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}

		if m["type"] == "Ready" && m["status"] == "True" {
			return true, nil
		}
	}
	return false, nil
}

// IsDeploymentReady checks if a Deployment has all desired replicas ready
func IsDeploymentReady(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	status, found, _ := unstructured.NestedMap(obj.Object, "status")
	if !found {
		return false, nil
	}

	desired, _, _ := unstructured.NestedInt64(status, "replicas")
	ready, _, _ := unstructured.NestedInt64(status, "readyReplicas")

	if desired > 0 && ready == desired {
		return true, nil
	}
	return false, nil
}

// IsJobComplete checks if a Job has completed successfully
func IsJobComplete(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, nil
	}

	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}

		if m["type"] == "Complete" && m["status"] == "True" {
			return true, nil
		}
		if m["type"] == "Failed" && m["status"] == "True" {
			return false, errorx.IllegalState.New("job %q failed", obj.GetName())
		}
	}
	return false, nil
}

// IsPVCBound checks if a PersistentVolumeClaim is in Bound phase
func IsPVCBound(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	phase, found, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if !found {
		return false, nil
	}
	return phase == "Bound", nil
}

// IsPhase returns a check function that verifies if the resource is in the desired phase
func IsPhase(desired Phase) func(obj *unstructured.Unstructured, err error) (bool, error) {
	return func(obj *unstructured.Unstructured, err error) (bool, error) {
		if ok, err := IsPresent(obj, err); !ok || err != nil {
			return ok, err
		}

		phase, found, _ := unstructured.NestedString(obj.Object, "status", "phase")
		if !found {
			return false, nil
		}
		return phase == desired.String(), nil
	}
}

// IsContainerReady returns a CheckFunc that succeeds when the named container reports Ready==true.
// This is meant to be used for WaitForContainer function.
func IsContainerReady(containerName string) CheckFunc {
	return func(obj *unstructured.Unstructured, err error) (bool, error) {
		if ok, err := IsPresent(obj, err); !ok || err != nil {
			return ok, err
		}

		cs, found, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
		if !found {
			return false, nil
		}

		for _, it := range cs {
			m, ok := it.(map[string]interface{})
			if !ok {
				continue
			}

			name, _, _ := unstructured.NestedString(m, "name")
			if name != containerName {
				continue
			}
			ready, foundReady, _ := unstructured.NestedBool(m, "ready")
			if foundReady && ready {
				return true, nil
			}
		}

		return false, nil
	}
}

// IsContainerTerminated returns a CheckFunc that succeeds when the named container terminated with the specified exit code.
// If terminated with a different exit code it returns an error.
// This is meant to be used for WaitForContainer function.
func IsContainerTerminated(containerName string, wantCode int64) CheckFunc {
	return func(obj *unstructured.Unstructured, err error) (bool, error) {
		if ok, err := IsPresent(obj, err); !ok || err != nil {
			return ok, err
		}

		cs, found, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
		if !found {
			return false, nil
		}
		for _, it := range cs {
			m, ok := it.(map[string]interface{})
			if !ok {
				continue
			}

			name, _, _ := unstructured.NestedString(m, "name")
			if name != containerName {
				continue
			}
			code, foundTerm, _ := unstructured.NestedInt64(m, "state", "terminated", "exitCode")
			if !foundTerm {
				return false, nil
			}
			if code == wantCode {
				return true, nil
			}
			return false, errorx.IllegalState.New("container %q terminated with exit code %d (want %d)", containerName, code, wantCode)
		}
		return false, nil
	}
}

// IsCRDReady checks if a CustomResourceDefinition is established
func IsCRDReady(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}

	conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, nil
	}

	var established bool
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}

		// name acceptance failure should be surfaced as an error
		if m["type"] == "NamesAccepted" && m["status"] == "False" {
			reason, _ := m["reason"].(string)
			msg, _ := m["message"].(string)
			if reason == "" && msg == "" {
				return false, errorx.IllegalState.New("crd %q names not accepted", obj.GetName())
			}
			return false, errorx.IllegalState.New("crd %q names not accepted: %s %s", obj.GetName(), reason, msg)
		}

		if m["type"] == "Established" && m["status"] == "True" {
			established = true
		}
	}

	return established, nil
}

var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

// CRDExists checks if a CustomResourceDefinition exists in the cluster.
// The crdName should be in the format "resource.group.domain" (e.g., "servicemonitors.monitoring.coreos.com").
func (c *Client) CRDExists(ctx context.Context, crdName string) (bool, error) {
	_, err := c.Dyn.Resource(crdGVR).Get(ctx, crdName, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return false, nil
		}
		return false, errorx.InternalError.Wrap(err, "failed to check CRD existence: %s", crdName)
	}

	return true, nil
}

// CRDState reports whether a CustomResourceDefinition exists and whether it is
// being deleted. A terminating CRD waits on the finalizers of its objects.
func (c *Client) CRDState(ctx context.Context, crdName string) (exists, terminating bool, err error) {
	obj, err := c.Dyn.Resource(crdGVR).Get(ctx, crdName, metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, errorx.ExternalError.Wrap(err, "failed to get CRD %s", crdName)
	}

	return true, obj.GetDeletionTimestamp() != nil, nil
}

// ListResources lists every object of a kind, across all namespaces when
// namespace is empty; namespace is ignored for a cluster-scoped kind. The kind
// is resolved by group and kind only, at the
// version the cluster serves, so an empty result means no objects or no CRD,
// never a version mismatch.
func (c *Client) ListResources(ctx context.Context, gk schema.GroupKind, namespace string) ([]unstructured.Unstructured, error) {
	mapping, err := c.Mapper.RESTMapping(gk)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, errorx.ExternalError.Wrap(err, "failed to get REST mapping for %s", gk.String())
	}

	var dr dynamic.ResourceInterface = c.Dyn.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace && namespace != "" {
		dr = c.Dyn.Resource(mapping.Resource).Namespace(namespace)
	}

	list, err := dr.List(ctx, metav1.ListOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			// The CRD was deleted after the mapper cached it.
			return nil, nil
		}
		return nil, errorx.ExternalError.Wrap(err, "failed to list %s", gk.String())
	}
	return list.Items, nil
}

// ScaleDeployment scales a Deployment to the specified number of replicas.
// It uses a JSON Merge Patch (RFC 7386) on spec.replicas for atomic scaling
// with minimal RBAC requirements and reduced conflict potential.
func (c *Client) ScaleDeployment(ctx context.Context, namespace, name string, replicas int32) error {
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	return c.patchReplicas(ctx, gvr, namespace, name, replicas)
}

// ScaleStatefulSet scales a StatefulSet to the specified number of replicas.
// It uses a JSON Merge Patch (RFC 7386) on spec.replicas for atomic scaling
// with minimal RBAC requirements and reduced conflict potential.
func (c *Client) ScaleStatefulSet(ctx context.Context, namespace, name string, replicas int32) error {
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	return c.patchReplicas(ctx, gvr, namespace, name, replicas)
}

// patchReplicas patches the spec.replicas field of a scalable resource.
func (c *Client) patchReplicas(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, replicas int32) error {
	patch := []byte(`{"spec":{"replicas":` + strconv.FormatInt(int64(replicas), 10) + `}}`)

	_, err := c.Dyn.Resource(gvr).Namespace(namespace).Patch(
		ctx,
		name,
		types.MergePatchType,
		patch,
		metav1.PatchOptions{},
	)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to scale %s: %s/%s", gvr.Resource, namespace, name)
	}

	return nil
}

// RolloutRestart triggers a rolling restart of a Deployment/StatefulSet/DaemonSet
// by stamping the pod template's kubectl.kubernetes.io/restartedAt annotation —
// the same mechanism as `kubectl rollout restart`. The controller then recreates
// the pods, which is required to apply config that pods only read at startup.
func (c *Client) RolloutRestart(ctx context.Context, kind ResourceKind, namespace, name string) error {
	gvr, err := ToGroupVersionResource(kind)
	if err != nil {
		return err
	}

	patch := []byte(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"` +
		time.Now().UTC().Format(time.RFC3339) + `"}}}}}`)

	_, err = c.Dyn.Resource(gvr).Namespace(namespace).Patch(
		ctx,
		name,
		types.MergePatchType,
		patch,
		metav1.PatchOptions{},
	)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to rollout restart %s: %s/%s", kind, namespace, name)
	}

	return nil
}

// AnnotateResource adds or updates annotations on a resource.
// The annotations map is merged with existing annotations.
func (c *Client) AnnotateResource(ctx context.Context, kind ResourceKind, namespace, name string, annotations map[string]string) error {
	gvr, err := ToGroupVersionResource(kind)
	if err != nil {
		return err
	}

	var dr dynamic.ResourceInterface
	if namespace != "" {
		dr = c.Dyn.Resource(gvr).Namespace(namespace)
	} else {
		dr = c.Dyn.Resource(gvr)
	}

	// Get the current resource
	obj, err := dr.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to get %s: %s/%s", kind, namespace, name)
	}

	// Get existing annotations or create empty map
	existingAnnotations := obj.GetAnnotations()
	if existingAnnotations == nil {
		existingAnnotations = make(map[string]string)
	}

	// Merge new annotations
	for k, v := range annotations {
		existingAnnotations[k] = v
	}
	obj.SetAnnotations(existingAnnotations)

	// Update the resource
	_, err = dr.Update(ctx, obj, metav1.UpdateOptions{})
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to annotate %s: %s/%s", kind, namespace, name)
	}

	return nil
}

// ProbeCluster reports whether a Kubernetes cluster is reachable, using a
// two-stage fast path to avoid the default 32-second API timeout:
//
//  1. Kubeconfig presence check (local, no I/O beyond a stat call).
//     If no kubeconfig file exists at the resolved path, no cluster is
//     configured — returns false, false immediately.
//
//  2. Short-deadline API probe (3 s).
//     Calls /version with a tight deadline. A config that will not load, a
//     timeout or a network error returns true, false: a cluster is configured
//     but could not be observed.
//
// Neither case is an error, so callers can skip cluster-dependent work without
// aborting. Callers that only gate on reachability ignore configured.
func ProbeCluster() (configured, reachable bool) {
	// ── Stage 1: kubeconfig presence (no network) ─────────────────────────────
	kubeconfigPath := resolveKubeconfigPath()
	if kubeconfigPath == "" {
		// No kubeconfig source found at all — cluster cannot exist.
		logx.As().Debug().Msg("No kubeconfig found; cluster does not exist")
		return false, false
	}

	if kubeconfigPath != inClusterSentinel {
		if _, err := os.Stat(kubeconfigPath); err != nil {
			// File absent or unreadable — treat as no cluster.
			logx.As().Debug().Str("path", kubeconfigPath).Msg("Kubeconfig file not found; cluster does not exist")
			return false, false
		}
	}

	// ── Stage 2: short-deadline API probe ────────────────────────────────────
	cfg, err := loadKubeConfig()
	if err != nil {
		// Config cannot be parsed (corrupted / missing context): a cluster is
		// configured but cannot be read.
		logx.As().Debug().Err(err).Msg("Failed to load kubeconfig; the cluster could not be read")
		return true, false
	}

	// Override the default timeout (which can be up to 32 s) with a tight deadline.
	const probeTimeout = 3 * time.Second
	cfg.Timeout = probeTimeout

	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		logx.As().Debug().Err(err).Msg("Failed to create discovery client; the cluster could not be read")
		return true, false
	}

	if _, err = disco.ServerVersion(); err != nil {
		// Any error here (timeout, connection refused, TLS failure) means the
		// cluster is not reachable right now — not a hard error for callers.
		logx.As().Debug().Err(err).Msg("API server probe failed; the cluster could not be read")
		return true, false
	}

	return true, true
}

// ProbeAPIServer asks the API server named in kubeconfigPath for /readyz and
// gives up after timeout. Unlike ProbeCluster it reads only that file, so a
// missing or stale default kubeconfig cannot hide a cluster that exists.
func ProbeAPIServer(kubeconfigPath string, timeout time.Duration) error {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to load kubeconfig %s", kubeconfigPath)
	}
	cfg.Timeout = timeout

	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to create discovery client")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := disco.RESTClient().Get().AbsPath("/readyz").DoRaw(ctx); err != nil {
		return errorx.ExternalError.Wrap(err, "API server %s is not ready", cfg.Host)
	}
	return nil
}

// resolveKubeconfigPath returns the kubeconfig path that loadKubeConfig would
// use, without actually loading it.  Returns "" if no path can be determined.
func resolveKubeconfigPath() string {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		// In-cluster: no file path, but config comes from the service-account mount.
		// Return a non-empty sentinel so Stage 1 is skipped and Stage 2 runs.
		return inClusterSentinel
	}
	if p := os.Getenv("KUBECONFIG"); p != "" {
		return p
	}
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, ".kube", "config")
	}
	return ""
}

// ServerVersion returns the API server's version, such as "v1.36.5". It reads
// the same kubeconfig as NewClient and gives up after timeout.
func ServerVersion(timeout time.Duration) (string, error) {
	cfg, err := loadKubeConfig()
	if err != nil {
		return "", err
	}
	cfg.Timeout = timeout

	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return "", errorx.InternalError.Wrap(err, "failed to create discovery client")
	}

	info, err := disco.ServerVersion()
	if err != nil {
		return "", errorx.ExternalError.Wrap(err, "failed to read the API server version from %s", cfg.Host)
	}
	return info.GitVersion, nil
}

func RetrieveClusterInfo() (*models.ClusterInfo, error) {
	cfg, err := loadKubeConfig()
	if err != nil {
		// Couldn't construct config (no kubeconfig / in-cluster config failure)
		return nil, err
	}

	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		if kerrors.IsUnauthorized(err) || kerrors.IsForbidden(err) {
			// API server is reachable but credentials are invalid or insufficient
			return nil, errorx.ExternalError.Wrap(err, "API server is reachable but credentials are invalid or insufficient")
		}
		if kerrors.IsNotFound(err) {
			// API server is reachable but the requested resource is not found (e.g., /version)
			return nil, errorx.ExternalError.Wrap(err, "API server is reachable but the requested resource is not found")
		}
		// Any other error likely indicates the cluster is not reachable or misconfigured
		return nil, errorx.ExternalError.Wrap(err, "failed to retrieve cluster info")
	}

	// ServerVersion performs a simple call to the API server; if it succeeds
	// the cluster is reachable and responding.
	server, err := disco.ServerVersion()
	if err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to contact API server")
	}

	cls := &models.ClusterInfo{
		Host:           cfg.Host,
		ServerVersion:  *server,
		KubeconfigEnv:  os.Getenv("KUBECONFIG"),
		KubeconfigPath: filepath.Join(os.Getenv("HOME"), ".kube", "config"),
	}

	if _, err := os.Stat(cls.KubeconfigPath); err != nil {
		logx.As().Debug().Str("defaultKubeconfigPath", cls.KubeconfigPath).Msg("Default kubeconfig not found, skipping kubeconfig parsing")
		cls.KubeconfigPath = ""
	} else {
		logx.As().Debug().Str("kubeconfigPath", cls.KubeconfigPath).Msg("Using kubeconfig to retrieve cluster contexts and namespace")
		conf := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			&clientcmd.ClientConfigLoadingRules{ExplicitPath: cls.KubeconfigPath},
			&clientcmd.ConfigOverrides{CurrentContext: ""},
		)

		rawCfg, err := conf.RawConfig()
		if err != nil {
			return nil, errorx.InternalError.Wrap(err, "failed to get raw kubeconfig")
		}

		cls.Contexts = rawCfg.Contexts
		for _, c := range cls.Contexts {
			c.Extensions = map[string]runtime.Object{} // Don't include extensions data
		}

		cls.Clusters = rawCfg.Clusters
		for _, c := range cls.Clusters {
			c.CertificateAuthorityData = []byte{} // Don't include cert data
		}

		cls.CurrentContext = rawCfg.CurrentContext

		ns, _, err := conf.Namespace()
		if err != nil {
			return nil, errorx.InternalError.Wrap(err, "failed to get namespace from kubeconfig")
		}
		cls.Namespace = ns
	}

	return cls, nil
}
