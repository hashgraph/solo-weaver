// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/models"
)

func TestPortsCover(t *testing.T) {
	cases := []struct {
		name  string
		specs []string
		want  bool
	}{
		{"single port", []string{"6443", "9100"}, true},
		{"inside a range", []string{"9000-9200"}, true},
		{"range starts at the port", []string{"9100-9200"}, true},
		{"range ends at the port", []string{"9000-9100"}, true},
		{"range just below", []string{"9000-9099"}, false},
		{"range just above", []string{"9101-9200"}, false},
		{"old defaults", PortStrings([]int{6443, 4244, 7472, 10250}), false},
		{"empty list", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PortsCover(tc.specs, 9100)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPortsCover_RejectsInvalidPort(t *testing.T) {
	for _, port := range []int{-1, 0, 65536} {
		_, err := PortsCover([]string{"9100"}, port)
		assert.Error(t, err, "port %d", port)
	}
}

// An invalid spec is an error even after a spec that covers the port, so the
// answer does not depend on list order.
func TestPortsCover_RejectsInvalidSpec(t *testing.T) {
	for _, spec := range []string{"abc", "9200-9000", "0", "70000", "9000-"} {
		_, err := PortsCover([]string{"9100", spec}, 9100)
		assert.Error(t, err, "spec %q", spec)
	}
}

func TestAddInClusterPortCommand(t *testing.T) {
	assert.Equal(t, "sudo solo-provisioner network firewall add --in-cluster-port 9100", AddInClusterPortCommand(9100))
}

func TestNodeExporterPortHint(t *testing.T) {
	withPorts := func(cidrs []string, ports ...string) *Table {
		tb := NewTable()
		tb.InCluster.CIDRs = cidrs
		tb.InCluster.Ports = ports
		return tb
	}
	pod := []string{models.DefaultClusterPodCIDR}

	assert.Contains(t, NodeExporterPortHint(withPorts(pod, PortStrings(DefaultInClusterPorts)...)),
		AddInClusterPortCommand(models.NodeExporterPort), "the default in-cluster ports do not include node-exporter's")
	assert.Contains(t, NodeExporterPortHint(withPorts(pod, "6443")), "If this host runs Alloy")
	assert.Empty(t, NodeExporterPortHint(withPorts(pod, "6443", "9100")))
	assert.Empty(t, NodeExporterPortHint(withPorts(pod, "9000-9200")))
	assert.Empty(t, NodeExporterPortHint(withPorts(nil, "6443")), "no pod CIDR means no in-cluster rule")
	assert.Empty(t, NodeExporterPortHint(nil))
}
