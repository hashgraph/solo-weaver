// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

type fakeFirewallReader struct {
	active    bool
	activeErr error
	table     *firewall.Table
	tableErr  error
}

func (f fakeFirewallReader) IsActive(context.Context) (bool, error) { return f.active, f.activeErr }

func (f fakeFirewallReader) Table(context.Context) (*firewall.Table, error) {
	return f.table, f.tableErr
}

func inClusterTable(cidrs []string, ports ...string) *firewall.Table {
	t := firewall.NewTable()
	t.InCluster.CIDRs = cidrs
	t.InCluster.Ports = ports
	return t
}

func TestCheckNodeExporterPort(t *testing.T) {
	pod := []string{models.DefaultClusterPodCIDR}
	add := firewall.AddInClusterPortCommand(models.NodeExporterPort)

	cases := []struct {
		name        string
		reader      fakeFirewallReader
		verdict     nodeExporterPortVerdict
		wantWarning []string // substrings; none means no warning
	}{
		{
			name:    "firewall off",
			reader:  fakeFirewallReader{active: false},
			verdict: nodeExporterPortFirewallOff,
		},
		{
			name:    "port listed",
			reader:  fakeFirewallReader{active: true, table: inClusterTable(pod, "6443", "9100")},
			verdict: nodeExporterPortOpen,
		},
		{
			name:    "port inside a range",
			reader:  fakeFirewallReader{active: true, table: inClusterTable(pod, "9000-9200")},
			verdict: nodeExporterPortOpen,
		},
		{
			name:        "default ports",
			reader:      fakeFirewallReader{active: true, table: inClusterTable(pod, firewall.PortStrings(firewall.DefaultInClusterPorts)...)},
			verdict:     nodeExporterPortClosed,
			wantWarning: []string{"does not admit node-exporter's port 9100", add},
		},
		{
			name:        "no pod CIDR, port listed",
			reader:      fakeFirewallReader{active: true, table: inClusterTable(nil, "9100")},
			verdict:     nodeExporterPortNoPodCIDR,
			wantWarning: []string{"has no pod CIDR", "network firewall add --name in_cluster --cidr <pod CIDR>"},
		},
		{
			name:        "cannot tell whether the firewall is on",
			reader:      fakeFirewallReader{activeErr: errors.New("nft: permission denied")},
			verdict:     nodeExporterPortUnchecked,
			wantWarning: []string{"Could not check", "nft: permission denied", add},
		},
		{
			name:        "cannot read the config",
			reader:      fakeFirewallReader{active: true, tableErr: errors.New("config unreadable")},
			verdict:     nodeExporterPortUnchecked,
			wantWarning: []string{"Could not check", "config unreadable", add},
		},
		{
			name:        "invalid port spec in the config",
			reader:      fakeFirewallReader{active: true, table: inClusterTable(pod, "9100", "abc")},
			verdict:     nodeExporterPortUnchecked,
			wantWarning: []string{"Could not check", add},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := checkNodeExporterPortVerdict(context.Background(), tc.reader)
			assert.Equal(t, tc.verdict, v)
			assert.Equal(t, tc.verdict == nodeExporterPortUnchecked, err != nil, "an error comes only with Unchecked")

			step, err := checkNodeExporterPort(func() firewallReader { return tc.reader }).Build()
			require.NoError(t, err)
			report := step.Execute(context.Background())
			require.NoError(t, report.Error, "the check never fails the install")

			warning := report.Metadata[models.ReportMetaWarning]
			if len(tc.wantWarning) == 0 {
				assert.Empty(t, warning)
				return
			}
			for _, want := range tc.wantWarning {
				assert.Contains(t, warning, want)
			}
		})
	}
}
