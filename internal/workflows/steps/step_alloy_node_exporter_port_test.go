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

func podNetwork() (bool, error) { return false, nil }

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
			name:        "firewall on, config unreadable",
			reader:      fakeFirewallReader{active: true, tableErr: errors.New("config unreadable")},
			verdict:     nodeExporterPortConfigUnreadable,
			wantWarning: []string{"The host firewall is on", "config unreadable", "sudo nft list set inet weaver-host-firewall in_cluster_ports"},
		},
		{
			name:        "firewall on, invalid port spec in the config",
			reader:      fakeFirewallReader{active: true, table: inClusterTable(pod, "9100", "abc")},
			verdict:     nodeExporterPortConfigUnreadable,
			wantWarning: []string{"The host firewall is on", "sudo nft list set inet weaver-host-firewall in_cluster_ports"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := checkNodeExporterPortVerdict(context.Background(), tc.reader)
			assert.Equal(t, tc.verdict, v)
			wantErr := tc.verdict == nodeExporterPortUnchecked || tc.verdict == nodeExporterPortConfigUnreadable
			assert.Equal(t, wantErr, err != nil, "an error comes only with Unchecked or ConfigUnreadable")

			step, err := checkNodeExporterPort(func() firewallReader { return tc.reader }, podNetwork).Build()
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

// On the host network Alloy's scrape stays on the host, which the firewall's
// loopback accept admits, so a closed port is no reason to warn. If Alloy's
// network cannot be told, the firewall is still checked.
func TestCheckNodeExporterPort_HostNetwork(t *testing.T) {
	closed := fakeFirewallReader{active: true, table: inClusterTable([]string{models.DefaultClusterPodCIDR}, "6443")}
	read := false
	reader := func() firewallReader { read = true; return closed }

	cases := []struct {
		name          string
		onHostNetwork func() (bool, error)
		wantWarning   bool
	}{
		{"host network", func() (bool, error) { return true, nil }, false},
		{"pod network", podNetwork, true},
		{"unknown", func() (bool, error) { return false, errors.New("bad config") }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read = false
			step, err := checkNodeExporterPort(reader, tc.onHostNetwork).Build()
			require.NoError(t, err)
			report := step.Execute(context.Background())
			require.NoError(t, report.Error)
			assert.Equal(t, tc.wantWarning, report.Metadata[models.ReportMetaWarning] != "")
			assert.Equal(t, tc.wantWarning, read, "the firewall is read only when Alloy is on the pod network or unknown")
		})
	}
}

// No nft binary means no host firewall can exist, so the reader reports it off
// without running nft and the install gets no "could not check" warning.
func TestHostFirewallReader_NoNftIsOff(t *testing.T) {
	orig := nftInstalled
	t.Cleanup(func() { nftInstalled = orig })

	failing := fakeFirewallReader{activeErr: errors.New("exec: nft: not found")}

	nftInstalled = func() bool { return false }
	v, err := checkNodeExporterPortVerdict(context.Background(), hostFirewallReader{failing})
	require.NoError(t, err)
	assert.Equal(t, nodeExporterPortFirewallOff, v)

	nftInstalled = func() bool { return true }
	v, err = checkNodeExporterPortVerdict(context.Background(), hostFirewallReader{failing})
	require.Error(t, err)
	assert.Equal(t, nodeExporterPortUnchecked, v)
}
