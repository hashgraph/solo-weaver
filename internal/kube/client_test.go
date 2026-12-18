// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/hashgraph/solo-weaver/internal/testutil"
	"github.com/joomcode/errorx"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery/cached/memory"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/restmapper"
	k8stesting "k8s.io/client-go/testing"
)

func TestParseManifests(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantCount   int
		validateFns []func(*testing.T, *unstructured.Unstructured)
	}{
		{
			name:      "single document",
			content:   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: single-ns\n",
			wantCount: 1,
			validateFns: []func(*testing.T, *unstructured.Unstructured){
				func(t *testing.T, u *unstructured.Unstructured) {
					if u.GetKind() != "Namespace" {
						t.Fatalf("expected kind Namespace, got %s", u.GetKind())
					}
					if u.GetName() != "single-ns" {
						t.Fatalf("expected name single-ns, got %s", u.GetName())
					}
				},
			},
		},
		{
			name: "multi document",
			content: `apiVersion: v1
kind: Namespace
metadata:
  name: ns1
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cm1
data:
  key: value
`,
			wantCount: 2,
			validateFns: []func(*testing.T, *unstructured.Unstructured){
				func(t *testing.T, u *unstructured.Unstructured) {
					if u.GetKind() != "Namespace" || u.GetName() != "ns1" {
						t.Fatalf("unexpected first object: kind=%s name=%s", u.GetKind(), u.GetName())
					}
				},
				func(t *testing.T, u *unstructured.Unstructured) {
					if u.GetKind() != "ConfigMap" || u.GetName() != "cm1" {
						t.Fatalf("unexpected second object: kind=%s name=%s", u.GetKind(), u.GetName())
					}
					data, found, _ := unstructured.NestedStringMap(u.Object, "data")
					if !found || data["key"] != "value" {
						t.Fatalf("configmap data mismatch: %#v", data)
					}
				},
			},
		},
		{
			name: "empty docs filtered",
			content: `
---
# empty doc above, real doc below

apiVersion: v1
kind: Namespace
metadata:
  name: with-empty
`,
			wantCount: 1,
			validateFns: []func(*testing.T, *unstructured.Unstructured){
				func(t *testing.T, u *unstructured.Unstructured) {
					if u.GetKind() != "Namespace" || u.GetName() != "with-empty" {
						t.Fatalf("unexpected object from empty-doc test: kind=%s name=%s", u.GetKind(), u.GetName())
					}
				},
			},
		},
		{
			name:      "json document",
			content:   `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"json-ns"}}`,
			wantCount: 1,
			validateFns: []func(*testing.T, *unstructured.Unstructured){
				func(t *testing.T, u *unstructured.Unstructured) {
					if u.GetKind() != "Namespace" || u.GetName() != "json-ns" {
						t.Fatalf("unexpected json object: kind=%s name=%s", u.GetKind(), u.GetName())
					}
				},
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path, cleanup := testutil.WriteTempManifest(t, tc.content)
			defer cleanup()

			objs, err := parseManifests(path)
			if err != nil {
				t.Fatalf("parseManifests returned error: %v", err)
			}
			if len(objs) != tc.wantCount {
				t.Fatalf("expected %d objects, got %d", tc.wantCount, len(objs))
			}
			// run validators
			if len(tc.validateFns) != len(objs) {
				// defensive: allow fewer validators
				if len(tc.validateFns) > len(objs) {
					t.Fatalf("not enough parsed objects for validators: have %d objects, %d validators", len(objs), len(tc.validateFns))
				}
			}
			for i, fn := range tc.validateFns {
				fn(t, objs[i])
			}

			// Additional sanity: ensure returned objects are distinct maps (no shared underlying map)
			if len(objs) > 1 {
				if reflect.ValueOf(objs[0].Object).Pointer() == reflect.ValueOf(objs[1].Object).Pointer() {
					t.Fatalf("parsed objects share underlying map pointer")
				}
			}
		})
	}
}

// TestSleepWithContext_Succeeds ensures sleepWithContext returns nil and sleeps approximately the requested duration.
func TestSleepWithContext_Succeeds(t *testing.T) {
	t.Parallel()
	d := 40 * time.Millisecond
	start := time.Now()
	if err := sleepWithContext(context.Background(), d); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}
	elapsed := time.Since(start)
	// allow some scheduling leeway; ensure we slept at least half of the requested duration
	if elapsed < d/2 {
		t.Fatalf("slept less than expected: elapsed=%v want>=%v", elapsed, d/2)
	}
}

// TestSleepWithContext_Cancelled ensures sleepWithContext returns early with context.Canceled when the context is cancelled.
func TestSleepWithContext_Cancelled(t *testing.T) {
	t.Parallel()
	d := 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// cancel shortly after starting sleepWithContext
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := sleepWithContext(ctx, d)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected error due to cancelled context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	// ensure it returned early (well before the full duration)
	if elapsed >= d {
		t.Fatalf("did not return early on cancel: elapsed=%v timeout=%v", elapsed, d)
	}
}

func TestToResourceKind(t *testing.T) {
	tests := []struct {
		name string
		gvr  schema.GroupVersionResource
		want ResourceKind
	}{
		{"namespaces", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}, KindNamespace},
		{"configmaps", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}, KindConfigMap},
		{"pods", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}, KindPod},
		{"deployments", schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, KindDeployment},
		{"jobs", schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, KindJob},
		{"pvcs", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}, KindPVC},
		{"unknown", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "foos"}, ResourceKind("foos")},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := ToResourceKind(tc.gvr)
			if got != tc.want {
				t.Fatalf("ToResourceKind(%v) = %q, want %q", tc.gvr, got, tc.want)
			}
			// round-trip: string representation stays consistent
			if got.String() != string(got) {
				t.Fatalf("ResourceKind.String mismatch: got=%q", got.String())
			}
		})
	}
}

func TestToGroupVersionResource(t *testing.T) {
	tests := []struct {
		name    string
		kind    ResourceKind
		wantGVR schema.GroupVersionResource
		wantErr bool
	}{
		{"Namespace", KindNamespace, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}, false},
		{"ConfigMap", KindConfigMap, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}, false},
		{"Pod", KindPod, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}, false},
		{"Deployment", KindDeployment, schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, false},
		{"Job", KindJob, schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, false},
		{"PVC", KindPVC, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}, false},
		{"UnknownKind", ResourceKind("DoesNotExist"), schema.GroupVersionResource{}, true},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gvr, err := ToGroupVersionResource(tc.kind)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for kind %q, got nil", tc.kind)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(gvr, tc.wantGVR) {
				t.Fatalf("ToGroupVersionResource(%q) = %v, want %v", tc.kind, gvr, tc.wantGVR)
			}
		})
	}
}

func TestToPhase(t *testing.T) {
	tests := []struct {
		in   string
		want Phase
	}{
		{"Pending", PhasePending},
		{"Running", PhaseRunning},
		{"Succeeded", PhaseSucceeded},
		{"Failed", PhaseFailed},
		{"Unknown", PhaseUnknown},
		{"CustomPhase", Phase("CustomPhase")},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.in, func(t *testing.T) {
			got := ToPhase(tc.in)
			if got != tc.want {
				t.Fatalf("ToPhase(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// ensure String returns the original textual form
			if got.String() != string(got) {
				t.Fatalf("Phase.String mismatch: got=%q", got.String())
			}
		})
	}
}

// TestWaitOptions_AsListOptions verifies that WaitOptions correctly converts to ListOptions
func TestWaitOptions_AsListOptions(t *testing.T) {
	tests := []struct {
		name     string
		opts     WaitOptions
		wantList string
		wantFld  string
	}{
		{
			name:     "empty options",
			opts:     WaitOptions{},
			wantList: "",
			wantFld:  "",
		},
		{
			name:     "label selector only",
			opts:     WaitOptions{LabelSelector: "app=test"},
			wantList: "app=test",
			wantFld:  "",
		},
		{
			name:     "field selector only",
			opts:     WaitOptions{FieldSelector: "metadata.name=foo"},
			wantList: "",
			wantFld:  "metadata.name=foo",
		},
		{
			name:     "both selectors",
			opts:     WaitOptions{LabelSelector: "app=test", FieldSelector: "metadata.name=foo"},
			wantList: "app=test",
			wantFld:  "metadata.name=foo",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			lo := tc.opts.AsListOptions()
			if lo.LabelSelector != tc.wantList {
				t.Errorf("LabelSelector = %q, want %q", lo.LabelSelector, tc.wantList)
			}
			if lo.FieldSelector != tc.wantFld {
				t.Errorf("FieldSelector = %q, want %q", lo.FieldSelector, tc.wantFld)
			}
		})
	}
}

// TestWaitOptions_String verifies the string representation of WaitOptions
func TestWaitOptions_String(t *testing.T) {
	tests := []struct {
		name string
		opts WaitOptions
		want string
	}{
		{
			name: "empty",
			opts: WaitOptions{},
			want: "[]",
		},
		{
			name: "name prefix only",
			opts: WaitOptions{NamePrefix: "test-"},
			want: "[namePrefix=test-]",
		},
		{
			name: "label selector only",
			opts: WaitOptions{LabelSelector: "app=test"},
			want: "[labelSelector=app=test]",
		},
		{
			name: "all options",
			opts: WaitOptions{
				NamePrefix:    "test-",
				LabelSelector: "app=test",
				FieldSelector: "metadata.name=foo",
			},
			want: "[namePrefix=test-, labelSelector=app=test, fieldSelector=metadata.name=foo]",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := tc.opts.String()
			if got != tc.want {
				t.Errorf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetResourceNestedString(t *testing.T) {
	tests := []struct {
		name      string
		obj       map[string]interface{}
		fields    []string
		wantValue string
		wantFound bool
		wantErr   bool
	}{
		{
			name: "simple nested string",
			obj: map[string]interface{}{
				"spec": map[string]interface{}{
					"provider": map[string]interface{}{
						"vault": map[string]interface{}{
							"server": "https://vault.example.com:8200",
						},
					},
				},
			},
			fields:    []string{"spec", "provider", "vault", "server"},
			wantValue: "https://vault.example.com:8200",
			wantFound: true,
		},
		{
			name: "top level field",
			obj: map[string]interface{}{
				"name": "test-resource",
			},
			fields:    []string{"name"},
			wantValue: "test-resource",
			wantFound: true,
		},
		{
			name: "missing field returns empty",
			obj: map[string]interface{}{
				"spec": map[string]interface{}{
					"provider": map[string]interface{}{},
				},
			},
			fields:    []string{"spec", "provider", "vault", "server"},
			wantValue: "",
			wantFound: false,
		},
		{
			name: "missing intermediate path returns empty",
			obj: map[string]interface{}{
				"spec": map[string]interface{}{},
			},
			fields:    []string{"spec", "provider", "vault", "server"},
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "empty object returns empty",
			obj:       map[string]interface{}{},
			fields:    []string{"spec", "provider"},
			wantValue: "",
			wantFound: false,
		},
		{
			name: "non-string value returns error",
			obj: map[string]interface{}{
				"spec": map[string]interface{}{
					"count": 42,
				},
			},
			fields:  []string{"spec", "count"},
			wantErr: true,
		},
		{
			name: "deeply nested value",
			obj: map[string]interface{}{
				"a": map[string]interface{}{
					"b": map[string]interface{}{
						"c": map[string]interface{}{
							"d": map[string]interface{}{
								"e": "deep-value",
							},
						},
					},
				},
			},
			fields:    []string{"a", "b", "c", "d", "e"},
			wantValue: "deep-value",
			wantFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, found, err := unstructured.NestedString(tt.obj, tt.fields...)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if found != tt.wantFound {
				t.Errorf("found = %v, want %v", found, tt.wantFound)
			}
			if value != tt.wantValue {
				t.Errorf("value = %q, want %q", value, tt.wantValue)
			}
		})
	}
}

// ── resolveKubeconfigPath ─────────────────────────────────────────────────────

func TestResolveKubeconfigPath_InCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", "/tmp/no-such-home")

	got := resolveKubeconfigPath()
	if got != "in-cluster" {
		t.Errorf("in-cluster: got %q, want %q", got, "in-cluster")
	}
}

func TestResolveKubeconfigPath_KubeconfigEnv(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "/custom/path/kubeconfig")

	got := resolveKubeconfigPath()
	if got != "/custom/path/kubeconfig" {
		t.Errorf("KUBECONFIG env: got %q, want %q", got, "/custom/path/kubeconfig")
	}
}

func TestResolveKubeconfigPath_Default(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", "/home/testuser")

	got := resolveKubeconfigPath()
	want := "/home/testuser/.kube/config"
	if got != want {
		t.Errorf("default: got %q, want %q", got, want)
	}
}

func TestResolveKubeconfigPath_NoHome(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", "")

	got := resolveKubeconfigPath()
	if got != "" {
		t.Errorf("no HOME: got %q, want empty string", got)
	}
}

// ── ProbeCluster fast-path ────────────────────────────────────────────────────

// TestProbeCluster_NotConfigured_WhenNoKubeconfig verifies the Stage-1 fast
// path: with no kubeconfig at all, ProbeCluster returns without a network call.
func TestProbeCluster_NotConfigured_WhenNoKubeconfig(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir()) // temp dir has no .kube/config

	configured, reachable := ProbeCluster()
	if configured || reachable {
		t.Fatalf("got configured=%v reachable=%v, want false, false", configured, reachable)
	}
}

// TestProbeCluster_NotConfigured_WhenKubeconfigMissing verifies that pointing
// KUBECONFIG at a non-existent file returns without a network call.
func TestProbeCluster_NotConfigured_WhenKubeconfigMissing(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "no-such-kubeconfig"))

	configured, reachable := ProbeCluster()
	if configured || reachable {
		t.Fatalf("got configured=%v reachable=%v, want false, false", configured, reachable)
	}
}

// TestProbeCluster_Unreachable_WhenKubeconfigEmpty verifies that an empty
// (unparseable) kubeconfig does not block on the network, and counts as a
// configured cluster that could not be observed.
func TestProbeCluster_Unreachable_WhenKubeconfigEmpty(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	if err := os.WriteFile(kubeconfig, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", kubeconfig)

	configured, reachable := ProbeCluster()
	if !configured || reachable {
		t.Fatalf("got configured=%v reachable=%v, want true, false", configured, reachable)
	}
}

// ---------------------------------------------------------------------
// DeleteResource
//
// These run without a cluster: the real DeferredDiscoveryRESTMapper is
// built over fake discovery, exactly as NewClient builds it over the real
// discovery client, and the dynamic client is client-go's fake.
// ---------------------------------------------------------------------

var externalSecretGVR = schema.GroupVersionResource{
	Group:    "external-secrets.io",
	Version:  "v1",
	Resource: "externalsecrets",
}

// externalSecretAPIResources is what discovery must advertise for the mapper to
// resolve external-secrets.io/v1 ExternalSecret.
func externalSecretAPIResources() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{
			GroupVersion: "external-secrets.io/v1",
			APIResources: []metav1.APIResource{
				{Name: "externalsecrets", SingularName: "externalsecret", Namespaced: true, Kind: "ExternalSecret"},
			},
		},
	}
}

// coreOnlyAPIResources simulates a healthy cluster that simply has no ESO CRDs
// installed. Discovery must advertise something: a mapper built over a totally
// empty discovery client never settles, which no real cluster reproduces.
func coreOnlyAPIResources() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
			},
		},
	}
}

func newExternalSecret(namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("external-secrets.io/v1")
	u.SetKind("ExternalSecret")
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// newFakeClient builds a Client backed by fake discovery and a fake dynamic
// client. Pass coreOnlyAPIResources() to simulate a cluster without ESO.
func newFakeClient(t *testing.T, resources []*metav1.APIResourceList, objs ...runtime.Object) *Client {
	t.Helper()

	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		externalSecretGVR: "ExternalSecretList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: resources}}

	return &Client{
		Dyn:    dyn,
		Mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco)),
	}
}

func TestDeleteResource_DeletesExistingResource(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, externalSecretAPIResources(), newExternalSecret("grafana-alloy", "grafana-alloy-secrets"))

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "grafana-alloy-secrets")
	if err != nil {
		t.Fatalf("DeleteResource returned an error: %v", err)
	}
	if !deleted {
		t.Fatalf("expected deleted=true for an existing resource")
	}

	exists, err := c.ResourceExists(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "grafana-alloy-secrets")
	if err != nil {
		t.Fatalf("ResourceExists returned an error: %v", err)
	}
	if exists {
		t.Fatalf("expected the ExternalSecret to be gone after DeleteResource")
	}
}

func TestDeleteResource_NotFoundIsNotAnError(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, externalSecretAPIResources())

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "missing")
	if err != nil {
		t.Fatalf("DeleteResource on a missing resource returned an error: %v", err)
	}
	if deleted {
		t.Fatalf("expected deleted=false for a resource that does not exist")
	}
}

// TestDeleteResource_TargetsOnlyTheNamedResource guards the argument order
// through DeleteResource: name and namespace are adjacent same-type parameters,
// and a swap would still delete something.
func TestDeleteResource_TargetsOnlyTheNamedResource(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, externalSecretAPIResources(),
		newExternalSecret("grafana-alloy", "target"),
		newExternalSecret("grafana-alloy", "bystander"),
		newExternalSecret("other-ns", "target"),
	)

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "target")
	if err != nil {
		t.Fatalf("DeleteResource returned an error: %v", err)
	}
	if !deleted {
		t.Fatalf("expected deleted=true")
	}

	survivors := []struct {
		namespace string
		name      string
	}{
		{"grafana-alloy", "bystander"},
		{"other-ns", "target"},
	}
	for _, s := range survivors {
		exists, err := c.ResourceExists(ctx, "external-secrets.io/v1", "ExternalSecret", s.namespace, s.name)
		if err != nil {
			t.Fatalf("ResourceExists(%s/%s) returned an error: %v", s.namespace, s.name, err)
		}
		if !exists {
			t.Fatalf("DeleteResource removed %s/%s, which it should not have touched", s.namespace, s.name)
		}
	}
}

// TestDeleteResource_APIFailureIsExternalError pins the namespace choice: a failed
// Kubernetes API call is an external dependency failure, not an internal bug, so
// doctor classifies and styles it accordingly.
func TestDeleteResource_APIFailureIsExternalError(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, externalSecretAPIResources(), newExternalSecret("grafana-alloy", "grafana-alloy-secrets"))

	dyn, ok := c.Dyn.(*dynamicfake.FakeDynamicClient)
	if !ok {
		t.Fatalf("expected the fake dynamic client, got %T", c.Dyn)
	}
	dyn.PrependReactor("delete", "externalsecrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, kerrors.NewInternalError(errors.New("etcd unavailable"))
	})

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "grafana-alloy-secrets")
	if err == nil {
		t.Fatalf("expected DeleteResource to surface the API failure")
	}
	if deleted {
		t.Fatalf("expected deleted=false when the API call fails")
	}
	if !errorx.IsOfType(err, errorx.ExternalError) {
		t.Fatalf("expected an ExternalError for a Kubernetes API failure, got %v", err)
	}
}

// TestDeleteResource_RequiresNamespaceForNamespacedKind pins the deliberate
// divergence from ResourceExists: an omitted namespace is an error, never a
// silent delete out of "default".
func TestDeleteResource_RequiresNamespaceForNamespacedKind(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, externalSecretAPIResources(), newExternalSecret("default", "grafana-alloy-secrets"))

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "", "grafana-alloy-secrets")
	if err == nil {
		t.Fatalf("expected DeleteResource to reject an empty namespace for a namespaced kind")
	}
	if deleted {
		t.Fatalf("expected deleted=false when the namespace is missing")
	}
	if !errorx.IsOfType(err, errorx.IllegalArgument) {
		t.Fatalf("expected an IllegalArgument error, got %v", err)
	}

	// The object in "default" must be untouched.
	exists, err := c.ResourceExists(ctx, "external-secrets.io/v1", "ExternalSecret", "default", "grafana-alloy-secrets")
	if err != nil {
		t.Fatalf("ResourceExists returned an error: %v", err)
	}
	if !exists {
		t.Fatalf("DeleteResource deleted from \"default\" despite refusing the call")
	}
}

// TestDeleteResource_UnmappedKind covers the absent-CRD path: discovery cannot
// resolve the kind, so the mapping fails as IllegalArgument. The step layer
// turns this into the "install the operator" hint.
func TestDeleteResource_UnmappedKind(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t, coreOnlyAPIResources())

	deleted, err := c.DeleteResource(ctx, "external-secrets.io/v1", "ExternalSecret", "grafana-alloy", "grafana-alloy-secrets")
	if err == nil {
		t.Fatalf("expected DeleteResource to fail when the kind is not served")
	}
	if deleted {
		t.Fatalf("expected deleted=false on a mapping failure")
	}
	if !errorx.IsOfType(err, errorx.IllegalArgument) {
		t.Fatalf("expected an IllegalArgument error, got %v", err)
	}
	if !IsKindNotServed(err) {
		t.Fatalf("expected IsKindNotServed to detect the absent CRD, got %v", err)
	}
}

func TestIsKindNotServed(t *testing.T) {
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "operator.solo.hiero.org", Kind: "Orbit"}}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bare no-match", noMatch, true},
		{"errorx-wrapped no-match", errorx.IllegalArgument.Wrap(noMatch, "mapping"), true},
		{"other error", errorx.ExternalError.New("connection refused"), false},
		{"not found", kerrors.NewNotFound(schema.GroupResource{Resource: "orbits"}, "x"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsKindNotServed(tt.err); got != tt.want {
				t.Fatalf("IsKindNotServed(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestInChain(t *testing.T) {
	forbidden := kerrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no access"))

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bare match", forbidden, true},
		{"errorx-wrapped match", errorx.ExternalError.Wrap(forbidden, "failed to list nodes"), true},
		{"fmt-wrapped match", fmt.Errorf("list: %w", forbidden), true},
		{"other answer", kerrors.NewTooManyRequests("slow down", 1), false},
		{"plain error", errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InChain(tt.err, kerrors.IsNotFound, kerrors.IsForbidden); got != tt.want {
				t.Fatalf("InChain(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
	if InChain(forbidden) {
		t.Fatal("InChain with no matchers matched")
	}
}

type fakeResourceChecker struct {
	exists bool
	err    error
}

func (f fakeResourceChecker) ResourceExists(context.Context, string, string, string, string) (bool, error) {
	return f.exists, f.err
}

func TestResourceAbsent(t *testing.T) {
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "operator.solo.hiero.org", Kind: "Orbit"}}
	connErr := errorx.ExternalError.New("connection refused")

	tests := []struct {
		name       string
		checker    fakeResourceChecker
		wantAbsent bool
		wantErr    error
	}{
		{"exists", fakeResourceChecker{exists: true}, false, nil},
		{"absent", fakeResourceChecker{exists: false}, true, nil},
		{"kind not served", fakeResourceChecker{err: errorx.IllegalArgument.Wrap(noMatch, "mapping")}, true, nil},
		{"other error", fakeResourceChecker{err: connErr}, false, connErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			absent, err := ResourceAbsent(context.Background(), tt.checker, "operator.solo.hiero.org/v1alpha1", "Orbit", "", "x")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if absent != tt.wantAbsent {
				t.Fatalf("absent = %v, want %v", absent, tt.wantAbsent)
			}
		})
	}
}

func newOwnedPVC(namespace, name string, owners ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("PersistentVolumeClaim")
	u.SetNamespace(namespace)
	u.SetName(name)
	var refs []metav1.OwnerReference
	for _, o := range owners {
		refs = append(refs, metav1.OwnerReference{APIVersion: SoloOperatorAPIVersion, Kind: "ConsensusCapsule", Name: o})
	}
	u.SetOwnerReferences(refs)
	return u
}

func pvcOwners(t *testing.T, c *Client, namespace, name string) []metav1.OwnerReference {
	t.Helper()
	gvr, _ := ToGroupVersionResource(KindPVC)
	obj, err := c.Dyn.Resource(gvr).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get PVC %s/%s: %v", namespace, name, err)
	}
	return obj.GetOwnerReferences()
}

func TestRemoveOwnerReference_KeepsOtherOwners(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data", "capsule-0", "other"))

	changed, err := c.RemoveOwnerReference(context.Background(), KindPVC, "ns", "data", "ConsensusCapsule", "capsule-0")
	if err != nil {
		t.Fatalf("RemoveOwnerReference returned an error: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}
	owners := pvcOwners(t, c, "ns", "data")
	if len(owners) != 1 || owners[0].Name != "other" {
		t.Fatalf("expected only the other owner to stay, got %v", owners)
	}
}

func TestRemoveOwnerReference_NoMatchingOwnerIsNoOp(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data", "capsule-1"))

	changed, err := c.RemoveOwnerReference(context.Background(), KindPVC, "ns", "data", "ConsensusCapsule", "capsule-0")
	if err != nil {
		t.Fatalf("RemoveOwnerReference returned an error: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when the owner is not referenced")
	}
	if owners := pvcOwners(t, c, "ns", "data"); len(owners) != 1 {
		t.Fatalf("expected the PVC to keep its owner, got %v", owners)
	}
}

func TestRemoveOwnerReference_MissingResourceIsNotAnError(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources())

	changed, err := c.RemoveOwnerReference(context.Background(), KindPVC, "ns", "missing", "ConsensusCapsule", "capsule-0")
	if err != nil || changed {
		t.Fatalf("expected (false, nil) for a missing PVC, got (%v, %v)", changed, err)
	}
}

func TestRemoveOwnerReference_UpdateFailureIsExternalError(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data", "capsule-0"))
	dyn := c.Dyn.(*dynamicfake.FakeDynamicClient)
	dyn.PrependReactor("update", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, kerrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, "data", errors.New("rbac"))
	})

	_, err := c.RemoveOwnerReference(context.Background(), KindPVC, "ns", "data", "ConsensusCapsule", "capsule-0")
	if !errorx.IsOfType(err, errorx.ExternalError) {
		t.Fatalf("expected an ExternalError, got %v", err)
	}
}

// deleteOptionsSpy records the options of each PVC delete and returns err.
func deleteOptionsSpy(c *Client, err error) *[]metav1.DeleteOptions {
	var got []metav1.DeleteOptions
	c.Dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("delete", "persistentvolumeclaims", func(a k8stesting.Action) (bool, runtime.Object, error) {
		got = append(got, a.(k8stesting.DeleteActionImpl).DeleteOptions)
		return true, nil, err
	})
	return &got
}

func TestDeletePVCWithUID_SendsUIDPrecondition(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data"))
	got := deleteOptionsSpy(c, nil)

	if err := c.DeletePVCWithUID(context.Background(), "ns", "data", "uid-1"); err != nil {
		t.Fatalf("DeletePVCWithUID returned an error: %v", err)
	}
	if len(*got) != 1 || (*got)[0].Preconditions == nil || string(*(*got)[0].Preconditions.UID) != "uid-1" {
		t.Fatalf("expected a UID precondition uid-1, got %+v", *got)
	}
}

func TestDeletePVC_SendsNoPrecondition(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data"))
	got := deleteOptionsSpy(c, nil)

	if err := c.DeletePVC(context.Background(), "ns", "data"); err != nil {
		t.Fatalf("DeletePVC returned an error: %v", err)
	}
	if len(*got) != 1 || (*got)[0].Preconditions != nil {
		t.Fatalf("expected no precondition, got %+v", *got)
	}
}

func TestDeletePVCWithUID_UIDConflictKeepsPVC(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources(), newOwnedPVC("ns", "data"))
	deleteOptionsSpy(c, kerrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, "data", errors.New("precondition failed: UID")))

	err := c.DeletePVCWithUID(context.Background(), "ns", "data", "uid-1")
	if !errorx.IsOfType(err, ErrPVCReplaced) || !errorx.IsOfType(err, errorx.IllegalState) {
		t.Fatalf("expected ErrPVCReplaced (an IllegalState), got %v", err)
	}
}

func TestDeletePVCWithUID_MissingPVCIsNotAnError(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources())
	if err := c.DeletePVCWithUID(context.Background(), "ns", "missing", "uid-1"); err != nil {
		t.Fatalf("expected nil for a missing PVC, got %v", err)
	}
}

// ---------------------------------------------------------------------
// ListResources and CRDState
// ---------------------------------------------------------------------

var pushSecretGVR = schema.GroupVersionResource{
	Group:    "external-secrets.io",
	Version:  "v1alpha1",
	Resource: "pushsecrets",
}

// newListingFakeClient is newFakeClient with every list kind these tests use
// registered, so the fake dynamic client can list them.
func newListingFakeClient(t *testing.T, resources []*metav1.APIResourceList, objs ...runtime.Object) *Client {
	t.Helper()

	gvrToListKind := map[schema.GroupVersionResource]string{
		externalSecretGVR: "ExternalSecretList",
		pushSecretGVR:     "PushSecretList",
		crdGVR:            "CustomResourceDefinitionList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, objs...)
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: resources}}

	return &Client{
		Dyn:    dyn,
		Mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco)),
	}
}

var externalSecretGK = schema.GroupKind{Group: "external-secrets.io", Kind: "ExternalSecret"}

func TestListResources_KindNotServedListsEmpty(t *testing.T) {
	c := newListingFakeClient(t, coreOnlyAPIResources())

	items, err := c.ListResources(context.Background(), externalSecretGK, "")
	if err != nil {
		t.Fatalf("ListResources returned an error: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected no items for a kind the cluster does not serve, got %d", len(items))
	}
}

func TestListResources_AllNamespaces(t *testing.T) {
	c := newListingFakeClient(t, externalSecretAPIResources(),
		newExternalSecret("grafana-alloy", "grafana-alloy-secrets"),
		newExternalSecret("team-a", "db-creds"),
	)

	items, err := c.ListResources(context.Background(), externalSecretGK, "")
	if err != nil {
		t.Fatalf("ListResources returned an error: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items across namespaces, got %d", len(items))
	}
}

func TestListResources_OneNamespace(t *testing.T) {
	c := newListingFakeClient(t, externalSecretAPIResources(),
		newExternalSecret("grafana-alloy", "grafana-alloy-secrets"),
		newExternalSecret("team-a", "db-creds"),
	)

	items, err := c.ListResources(context.Background(), externalSecretGK, "team-a")
	if err != nil {
		t.Fatalf("ListResources returned an error: %v", err)
	}
	if len(items) != 1 || items[0].GetName() != "db-creds" {
		t.Fatalf("expected only team-a/db-creds, got %v", items)
	}
}

// The kind is resolved without a version, so a CRD served at a version the
// caller did not expect is still listed rather than read as absent.
func TestListResources_ResolvesTheServedVersion(t *testing.T) {
	ps := &unstructured.Unstructured{}
	ps.SetAPIVersion("external-secrets.io/v1alpha1")
	ps.SetKind("PushSecret")
	ps.SetNamespace("team-a")
	ps.SetName("push-db")

	c := newListingFakeClient(t, []*metav1.APIResourceList{{
		GroupVersion: "external-secrets.io/v1alpha1",
		APIResources: []metav1.APIResource{
			{Name: "pushsecrets", SingularName: "pushsecret", Namespaced: true, Kind: "PushSecret"},
		},
	}}, ps)

	items, err := c.ListResources(context.Background(), schema.GroupKind{Group: "external-secrets.io", Kind: "PushSecret"}, "")
	if err != nil {
		t.Fatalf("ListResources returned an error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected the v1alpha1 PushSecret, got %d items", len(items))
	}
}

func newCRD(name string, deleting bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetKind("CustomResourceDefinition")
	u.SetName(name)
	if deleting {
		now := metav1.Now()
		u.SetDeletionTimestamp(&now)
		u.SetFinalizers([]string{"customresourcecleanup.apiextensions.k8s.io"})
	}
	return u
}

func TestCRDState(t *testing.T) {
	const name = "externalsecrets.external-secrets.io"
	tests := []struct {
		name            string
		objs            []runtime.Object
		wantExists      bool
		wantTerminating bool
	}{
		{name: "absent"},
		{name: "present", objs: []runtime.Object{newCRD(name, false)}, wantExists: true},
		{name: "terminating", objs: []runtime.Object{newCRD(name, true)}, wantExists: true, wantTerminating: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newListingFakeClient(t, coreOnlyAPIResources(), tt.objs...)

			exists, terminating, err := c.CRDState(context.Background(), name)
			if err != nil {
				t.Fatalf("CRDState returned an error: %v", err)
			}
			if exists != tt.wantExists || terminating != tt.wantTerminating {
				t.Fatalf("got exists=%v terminating=%v, want %v %v", exists, terminating, tt.wantExists, tt.wantTerminating)
			}
		})
	}
}
