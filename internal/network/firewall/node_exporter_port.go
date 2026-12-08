// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"fmt"
	"strconv"

	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/sanity"
)

// PortsCover reports whether any spec, a single port or an inclusive range,
// covers port. Every spec is validated first, so an invalid one is an error
// wherever it sits in the list.
func PortsCover(specs []string, port int) (bool, error) {
	if err := sanity.ValidatePort(strconv.Itoa(port)); err != nil {
		return false, err
	}
	for _, s := range specs {
		if err := validatePortSpec(s); err != nil {
			return false, err
		}
	}
	for _, s := range specs {
		lo, hi, _ := parsePortSpec(s) // validated above
		if lo <= port && port <= hi {
			return true, nil
		}
	}
	return false, nil
}

// AddInClusterPortCommand is the command that opens port to the pod CIDR.
func AddInClusterPortCommand(port int) string {
	return "sudo solo-provisioner network firewall add --in-cluster-port " + strconv.Itoa(port)
}

// NodeExporterPortHint returns the hint shown when a command creates a table
// whose in-cluster rule does not admit node-exporter's port, or "" when it
// does. The firewall does not look for Alloy, so the hint is conditional. A
// table with no pod CIDR has no in-cluster rule at all; the create path already
// warns about that, so it gets no hint here.
func NodeExporterPortHint(t *Table) string {
	if t == nil || len(t.InCluster.CIDRs) == 0 {
		return ""
	}
	// An invalid spec cannot reach here: Create validates the table first.
	if covered, err := PortsCover(t.InCluster.Ports, models.NodeExporterPort); err == nil && covered {
		return ""
	}
	return fmt.Sprintf("If this host runs Alloy, open node-exporter's port to the pod network: `%s`",
		AddInClusterPortCommand(models.NodeExporterPort))
}
