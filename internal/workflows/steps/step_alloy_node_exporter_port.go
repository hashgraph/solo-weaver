// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/alloy"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/internal/network/nftexec"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

const CheckNodeExporterPortStepId = "check-node-exporter-port"

// firewallReader is the read-only part of the host firewall manager.
type firewallReader interface {
	IsActive(ctx context.Context) (bool, error)
	Table(ctx context.Context) (*firewall.Table, error)
}

// nftInstalled reports whether the nft binary exists. A var so tests can stub it.
var nftInstalled = func() bool { _, ok := nftexec.Binary(); return ok }

// hostFirewallReader treats a host without nft as having no host firewall:
// none can exist there, and running nft would only fail.
type hostFirewallReader struct{ firewallReader }

func (r hostFirewallReader) IsActive(ctx context.Context) (bool, error) {
	if !nftInstalled() {
		return false, nil
	}
	return r.firewallReader.IsActive(ctx)
}

func newFirewallReader() firewallReader {
	return hostFirewallReader{newFirewallManager(firewall.Config{})}
}

// alloyOnHostNetwork reports whether Alloy will run on the host network, which
// it does when a remote is on localhost. Its scrape of node-exporter then stays
// on the host and the firewall's loopback accept admits it.
func alloyOnHostNetwork() (bool, error) {
	cb, err := alloy.NewConfigBuilder(config.Get().Alloy, config.Get().Profile)
	if err != nil {
		return false, err
	}
	return cb.ShouldUseHostNetwork(), nil
}

// nodeExporterPortVerdict is whether the host firewall lets pods reach
// node-exporter's port, which Alloy scrapes from the pod network.
type nodeExporterPortVerdict int

const (
	// nodeExporterPortUnchecked: whether the firewall is on could not be read.
	nodeExporterPortUnchecked nodeExporterPortVerdict = iota
	// nodeExporterPortConfigUnreadable: the firewall is on, but its config
	// could not be read or holds an invalid port.
	nodeExporterPortConfigUnreadable
	// nodeExporterPortFirewallOff: no host firewall table in the kernel.
	nodeExporterPortFirewallOff
	// nodeExporterPortOpen: the in-cluster rule admits the port from the pod CIDR.
	nodeExporterPortOpen
	// nodeExporterPortNoPodCIDR: the in-cluster rule has no pod CIDR, so it is
	// not rendered and no pod reaches any host port.
	nodeExporterPortNoPodCIDR
	// nodeExporterPortClosed: the in-cluster ports do not cover the port.
	nodeExporterPortClosed
	// nodeExporterPortHostNetwork: Alloy runs on the host network, so the
	// firewall's in-cluster rule does not apply to its scrape.
	nodeExporterPortHostNetwork
)

// checkNodeExporterPortVerdict reads the host firewall. It never writes it.
// A non-nil error comes only with Unchecked or ConfigUnreadable and names the
// failed read.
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
		return nodeExporterPortConfigUnreadable, errorx.Decorate(err, "failed to read the host firewall config")
	}
	if len(t.InCluster.CIDRs) == 0 {
		return nodeExporterPortNoPodCIDR, nil
	}
	covered, err := firewall.PortsCover(t.InCluster.Ports, models.NodeExporterPort)
	if err != nil {
		return nodeExporterPortConfigUnreadable, errorx.Decorate(err, "failed to read the host firewall's in-cluster ports")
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
	case nodeExporterPortConfigUnreadable:
		return fmt.Sprintf("The host firewall is on, but node-exporter's port %d was not checked: %s. "+
			"See whether the port is open: `sudo nft list set %s in_cluster_ports`",
			port, doctor.OperatorMessage(err), firewall.TableName)
	default:
		return ""
	}
}

// checkNodeExporterPort warns when the host firewall is on and pods cannot
// reach node-exporter's port. Opening the port is the operator's step, so the
// check only reads the firewall and never fails the install.
func checkNodeExporterPort(newReader func() firewallReader, onHostNetwork func() (bool, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(CheckNodeExporterPortStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			var v nodeExporterPortVerdict
			var err error
			host, hostErr := onHostNetwork()
			if hostErr != nil {
				// preCheckAlloy has already rejected a config the builder
				// cannot read, so check the firewall rather than guess.
				logx.As().Debug().Err(hostErr).Msg("Could not tell whether Alloy runs on the host network")
			}
			if hostErr == nil && host {
				v = nodeExporterPortHostNetwork
			} else {
				v, err = checkNodeExporterPortVerdict(ctx, newReader())
			}
			warning := nodeExporterPortWarning(v, err)
			if warning == "" {
				logx.As().Debug().Int("port", models.NodeExporterPort).Int("verdict", int(v)).
					Msg("Host firewall check for node-exporter's port: nothing to do")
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
