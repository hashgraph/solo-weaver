// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package reality

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/hashgraph/solo-weaver/internal/kube"
)

// A node without its kubelet or runtime version is a failed read, so the
// recorded values are kept rather than saved as empty.
func TestNodeInfoField(t *testing.T) {
	node := func(nodeInfo any) map[string]any {
		return map[string]any{"status": map[string]any{"nodeInfo": nodeInfo}}
	}

	v, err := nodeInfoField(node(map[string]any{"kubeletVersion": "v1.36.5"}), "kubeletVersion")
	require.NoError(t, err)
	require.Equal(t, "v1.36.5", v)

	for name, obj := range map[string]map[string]any{
		"missing":      node(map[string]any{}),
		"empty":        node(map[string]any{"kubeletVersion": ""}),
		"not a string": node(map[string]any{"kubeletVersion": int64(1)}),
		"no status":    {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := nodeInfoField(obj, "kubeletVersion")
			require.Error(t, err)
		})
	}
}

// Only the upgrade's own mark is its cordon; a cordon without the mark is the
// operator's and reads as not cordoned for the upgrade.
func TestNodeInfoOf_UpgradeMark(t *testing.T) {
	node := func(unschedulable bool, annotations map[string]any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "n1", "annotations": annotations},
			"spec":     map[string]any{"unschedulable": unschedulable},
			"status": map[string]any{"nodeInfo": map[string]any{
				"kubeletVersion": "v1.36.5", "containerRuntimeVersion": "cri-o://1.36.7",
			}},
		}}
	}

	for name, tc := range map[string]struct {
		node unstructured.Unstructured
		want bool
	}{
		"marked and cordoned":      {node(true, map[string]any{kube.UpgradeCordonAnnotation: "true"}), true},
		"marked, cordon lifted":    {node(false, map[string]any{kube.UpgradeCordonAnnotation: "true"}), true},
		"cordoned by the operator": {node(true, nil), false},
		"not cordoned":             {node(false, nil), false},
	} {
		t.Run(name, func(t *testing.T) {
			n, err := nodeInfoOf(tc.node)
			require.NoError(t, err)
			require.Equal(t, tc.want, n.UpgradeCordoned)
			require.Equal(t, "v1.36.5", n.KubeletVersion)
		})
	}
}
