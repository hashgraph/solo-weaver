// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func storageAPIResources() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{
			GroupVersion: "storage.k8s.io/v1",
			APIResources: []metav1.APIResource{
				{Name: "storageclasses", SingularName: "storageclass", Namespaced: false, Kind: "StorageClass"},
			},
		},
	}
}

func newStorageClass(name string, allowExpansion *bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	u.SetAPIVersion("storage.k8s.io/v1")
	u.SetKind("StorageClass")
	u.SetName(name)
	if allowExpansion != nil {
		u.Object["allowVolumeExpansion"] = *allowExpansion
	}
	return u
}

func TestGetResource_FoundAndMissing(t *testing.T) {
	yes := true
	c := newFakeClient(t, storageAPIResources(), newStorageClass("fast", &yes))

	obj, found, err := c.GetResource(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "fast")
	if err != nil || !found || obj.GetName() != "fast" {
		t.Fatalf("fast: got (%v, %v, %v), want the StorageClass", obj, found, err)
	}
	obj, found, err = c.GetResource(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "missing")
	if err != nil || found || obj != nil {
		t.Fatalf("missing: got (%v, %v, %v), want (nil, false, nil)", obj, found, err)
	}
}

func TestGetResourceNested_WrongTypeIsAnError(t *testing.T) {
	sc := newStorageClass("odd", nil)
	sc.Object["allowVolumeExpansion"] = "yes"
	sc.Object["reclaimPolicy"] = "Delete"
	c := newFakeClient(t, storageAPIResources(), sc)

	if _, _, err := c.GetResourceNestedInt64(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "odd", "allowVolumeExpansion"); err == nil {
		t.Fatal("GetResourceNestedInt64: want an error for a string field")
	}
	if _, _, err := c.GetResourceNestedMap(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "odd", "reclaimPolicy"); err == nil {
		t.Fatal("GetResourceNestedMap: want an error for a string field")
	}
	v, found, err := c.GetResourceNestedInt64(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "odd", "absent")
	if err != nil || found || v != 0 {
		t.Fatalf("absent field: got (%v, %v, %v), want (0, false, nil)", v, found, err)
	}
	v, found, err = c.GetResourceNestedInt64(context.Background(), "storage.k8s.io/v1", "StorageClass", "", "missing", "absent")
	if err != nil || found || v != 0 {
		t.Fatalf("missing resource: got (%v, %v, %v), want (0, false, nil)", v, found, err)
	}
}

func TestResizePVC_SetsRequestedStorage(t *testing.T) {
	pvc := newOwnedPVC("ns", "data")
	_ = unstructured.SetNestedField(pvc.Object, "500Gi", "spec", "resources", "requests", "storage")
	_ = unstructured.SetNestedStringSlice(pvc.Object, []string{"ReadWriteOnce"}, "spec", "accessModes")
	c := newFakeClient(t, coreOnlyAPIResources(), pvc)

	if err := c.ResizePVC(context.Background(), "ns", "data", "1Ti"); err != nil {
		t.Fatalf("ResizePVC returned an error: %v", err)
	}

	gvr, _ := ToGroupVersionResource(KindPVC)
	obj, err := c.Dyn.Resource(gvr).Namespace("ns").Get(context.Background(), "data", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get PVC: %v", err)
	}
	size, _, _ := unstructured.NestedString(obj.Object, "spec", "resources", "requests", "storage")
	if size != "1Ti" {
		t.Fatalf("expected storage 1Ti, got %q", size)
	}
	modes, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "accessModes")
	if len(modes) != 1 || modes[0] != "ReadWriteOnce" {
		t.Fatalf("expected other spec fields to stay, got accessModes %v", modes)
	}
}

func TestResizePVC_MissingPVCIsError(t *testing.T) {
	c := newFakeClient(t, coreOnlyAPIResources())
	if err := c.ResizePVC(context.Background(), "ns", "missing", "1Ti"); err == nil {
		t.Fatalf("expected an error for a missing PVC")
	}
}
