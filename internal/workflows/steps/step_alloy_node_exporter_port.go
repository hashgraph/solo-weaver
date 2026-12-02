// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

const CheckNodeExporterPortStepId = "check-node-exporter-port"

// firewallReader is the read-only part of the host firewall manager.
type firewallReader interface {
	IsActive(ctx context.Context) (bool, error)
	Table(ctx context.Context) (*firewall.Table, error)
}

func newFirewallReader() firewallReader { return newFirewallManager() }

// nodeExporterPortVerdict is whether the host firewall lets pods reach
// node-exporter's port, which Alloy scrapes from the pod network.
type nodeExporterPortVerdict int

const (
	// nodeExporterPortUnchecked: the firewall could not be read.
	nodeExporterPortUnchecked nodeExporterPortVerdict = iota
	// nodeExporterPortFirewallOff: no host firewall table in the kernel.
	nodeExporterPortFirewallOff
	// nodeExporterPortOpen: the in-cluster rule admits the port from the pod CIDR.
	nodeExporterPortOpen
	// nodeExporterPortNoPodCIDR: the in-cluster rule has no pod CIDR, so it is
	// not rendered and no pod reaches any host port.
	nodeExporterPortNoPodCIDR
	// nodeExporterPortClosed: the in-cluster ports do not cover the port.
	nodeExporterPortClosed
)

// checkNodeExporterPortVerdict reads the host firewall. It never writes it.
// A non-nil error comes with nodeExporterPortUnchecked and names the failed read.
func checkNodeExporterPortVerdict(ctx context.Context, r firewallReader) (nodeExporterPortVerdict, error) {
	active, err := r.IsActive(ctx)
	if err != nil {
		return nodeExporterPortUnchecked, errorx.Decorate(err, "failed to check whether the host firewall is on")
	}
	if !active {
		return nodeExporterPortFirewallOff, nil
	}
	t, err := r.Table(ctx)
	if err != nil {
		return nodeExporterPortUnchecked, errorx.Decorate(err, "failed to read the host firewall config")
	}
	if len(t.InCluster.CIDRs) == 0 {
		return nodeExporterPortNoPodCIDR, nil
	}
	covered, err := firewall.PortsCover(t.InCluster.Ports, models.NodeExporterPort)
	if err != nil {
		return nodeExporterPortUnchecked, errorx.Decorate(err, "failed to read the host firewall's in-cluster ports")
	}
	if !covered {
		return nodeExporterPortClosed, nil
	}
	return nodeExporterPortOpen, nil
}

// nodeExporterPortWarning is the operator warning for a verdict, or "" when
// there is nothing to do.
func nodeExporterPortWarning(v nodeExporterPortVerdict, err error) string {
	port := models.NodeExporterPort
	add := firewall.AddInClusterPortCommand(port)
	switch v {
	case nodeExporterPortClosed:
		return fmt.Sprintf("The host firewall does not admit node-exporter's port %d from the pod network, "+
			"so Alloy cannot scrape this host's metrics. Open it: `%s`", port, add)
	case nodeExporterPortNoPodCIDR:
		return fmt.Sprintf("The host firewall's in-cluster rule has no pod CIDR, so Alloy cannot reach "+
			"node-exporter's port %d. Add the pod CIDR: "+
			"`sudo solo-provisioner network firewall add --name %s --cidr <pod CIDR>`", port, firewall.RuleInCluster)
	case nodeExporterPortUnchecked:
		return fmt.Sprintf("Could not check whether the host firewall admits node-exporter's port %d: %s. "+
			"If the host firewall is on, open the port: `%s`", port, doctor.OperatorMessage(err), add)
	default:
		return ""
	}
}

// checkNodeExporterPort warns when the host firewall is on and pods cannot
// reach node-exporter's port. Opening the port is the operator's step, so the
// check only reads the firewall and never fails the install.
func checkNodeExporterPort(newReader func() firewallReader) automa.Builder {
	return automa.NewStepBuilder().WithId(CheckNodeExporterPortStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			v, err := checkNodeExporterPortVerdict(ctx, newReader())
			warning := nodeExporterPortWarning(v, err)
			if warning == "" {
				logx.As().Debug().Int("port", models.NodeExporterPort).
					Bool("firewallOn", v != nodeExporterPortFirewallOff).
					Msg("Host firewall does not block node-exporter's port")
				return automa.StepSuccessReport(stp.Id())
			}
			logx.As().Warn().Err(err).Msg(warning)
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				models.ReportMetaWarning: warning,
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking the host firewall for node-exporter's port")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Host firewall check failed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Host firewall checked for node-exporter's port")
		})
}
