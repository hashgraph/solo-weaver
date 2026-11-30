// SPDX-License-Identifier: Apache-2.0

package service

import (
	"strings"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	daemon "github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
)

// componentRequest is what install was asked for: the --components value, the
// --bn-orbit that lets install add a block-node block daemon.yaml does not have
// yet, the consensus-node kubeconfig path an added block must point at, and
// whether the file checked is a --from-config source.
type componentRequest struct {
	components   string
	bnOrbit      string
	cnKubeconfig string
	fromConfig   bool
}

// componentProblem is a component named in --components that install would
// not provision.
type componentProblem struct {
	name  string
	state string
	hints []string
}

// componentProblems returns the components req names that cfg, read from
// cfgPath, would leave unprovisioned. Block-node counts as provisioned under
// the gate buildComponentSpecs (internal/workflows/daemon.go) uses for its RBAC
// and kubeconfig. Consensus-node also needs a monitor, because the daemon
// builds no consensus-node component without one.
func componentProblems(cfgPath string, cfg daemon.DaemonConfig, req componentRequest) []componentProblem {
	cs := prompt.ParseComponentsFlag(req.components)
	var problems []componentProblem
	if cs.Has(prompt.ComponentConsensusNode) {
		if p, ok := consensusNodeProblem(cfgPath, cfg.Components.ConsensusNode, req); ok {
			problems = append(problems, p)
		}
	}
	if cs.Has(prompt.ComponentBlockNode) {
		if p, ok := blockNodeProblem(cfg.Components.BlockNode, req); ok {
			problems = append(problems, p)
		}
	}
	return problems
}

// consensusNodeProblem reports a consensus-node block that is missing, or
// present but not running. Install does not add or change a consensus-node
// block in an existing daemon.yaml, so the hints say how to edit it by hand.
func consensusNodeProblem(cfgPath string, cn *daemon.ConsensusNodeComponentConfig, req componentRequest) (componentProblem, bool) {
	p := componentProblem{name: prompt.ComponentConsensusNode}
	stop := "For consensus-node, stop the daemon: sudo solo-provisioner daemon service stop"
	install := "For consensus-node, then: sudo solo-provisioner daemon service install --components=consensus-node " +
		"(with any other flags you used)"
	start := " and start the daemon again: sudo solo-provisioner daemon service start"
	switch {
	case cn == nil:
		p.state = "absent"
		p.hints = []string{
			stop,
			"For consensus-node, add components.consensus_node to " + cfgPath + " with enabled: true, node_id, orbit, " +
				"kubeconfig: " + req.cnKubeconfig + ", and monitors.upgrade and monitors.migration: true",
			install,
			"For consensus-node, if that install fails, remove components.consensus_node from " + cfgPath + start,
		}
		return p, true
	case !cn.Enabled:
		p.state = "disabled"
	case !cn.Monitors.Upgrade && !cn.Monitors.Migration:
		p.state = "no monitors"
	default:
		return p, false
	}
	p.hints = []string{
		stop,
		"For consensus-node, set components.consensus_node.enabled: true, and monitors.upgrade or " +
			"monitors.migration: true, in " + cfgPath,
		install,
		"For consensus-node, if that install fails, undo the edit in " + cfgPath + start,
	}
	return p, true
}

// blockNodeProblem reports a block-node block that is missing without the
// --bn-orbit install needs to add it, or present but not provisioned.
func blockNodeProblem(bn *daemon.BlockNodeComponentConfig, req componentRequest) (componentProblem, bool) {
	if bn == nil {
		if req.bnOrbit != "" {
			return componentProblem{}, false
		}
		return componentProblem{
			name:  prompt.ComponentBlockNode,
			state: "absent",
			hints: []string{
				"For block-node, re-run with its namespace: " +
					"sudo solo-provisioner daemon service install --components=block-node --bn-orbit=<namespace>",
			},
		}, true
	}
	if bn.Enabled && bn.Monitors.TrafficShaper {
		return componentProblem{}, false
	}
	state := "disabled"
	if bn.Enabled {
		state = "traffic_shaper: false"
	}
	return componentProblem{
		name:  prompt.ComponentBlockNode,
		state: state,
		hints: []string{
			"For block-node, if the block node is installed: sudo solo-provisioner block node reconfigure --profile=<profile> --traffic-shaping-enabled",
			"For block-node, if it is not: sudo solo-provisioner block node install --profile=<profile> --traffic-shaping-enabled",
		},
	}, true
}

// precheckRequestedComponents fails when req names an unknown component, or a
// component an existing daemon.yaml at cfgPath would leave unprovisioned. It
// only reads the file. It skips the second check when the file is missing
// (install builds a new one, or reports a missing --from-config source) or
// malformed (resolveDaemonConfig reports it). A malformed --from-config source
// fails here, before install copies it into place.
func precheckRequestedComponents(cfgPath string, req componentRequest) error {
	if unknown := prompt.ParseComponentsFlag(req.components).Unknown(); len(unknown) > 0 {
		return errx.Decorate(
			errorx.IllegalArgument.New("unknown --components %s", strings.Join(unknown, ", ")),
			reasons.InvalidArgument,
			"Re-run with known names only: sudo solo-provisioner daemon service install --components=<one or more of "+
				prompt.KnownComponents().String()+"> (with any other flags you used)")
	}

	cfg, err := daemon.LoadDaemonConfig(cfgPath)
	if err != nil && req.fromConfig && !daemon.IsConfigNotFound(err) {
		// Install would copy this file over daemon.yaml before loading it, so
		// refuse it here, with or without --components.
		return errx.Decorate(
			errorx.IllegalArgument.Wrap(err, "--from-config %s is not a valid daemon config", cfgPath),
			reasons.InvalidArgument,
			"Fix "+cfgPath+", then re-run the same command")
	}
	if err != nil {
		logx.As().Debug().Err(err).Str("path", cfgPath).
			Msg("Skipping the requested-components check: daemon config not loaded")
		return nil
	}
	return componentProblemsError(cfgPath, cfg, req)
}

// componentProblemsError returns the error for the components req names that
// cfg, read from cfgPath, would leave unprovisioned, or nil when there are none.
func componentProblemsError(cfgPath string, cfg daemon.DaemonConfig, req componentRequest) error {
	problems := componentProblems(cfgPath, cfg, req)
	if len(problems) == 0 {
		return nil
	}

	names := make([]string, 0, len(problems))
	var hints []string
	for _, p := range problems {
		names = append(names, p.name+" ("+p.state+")")
		hints = append(hints, p.hints...)
	}
	if req.fromConfig {
		// The per-component hints are about the live daemon.yaml.
		hints = []string{"Fix " + cfgPath + " so it enables every component named in --components, " +
			"or drop those names from --components, then re-run the same command"}
	}
	return errx.Decorate(
		errorx.IllegalState.New("requested daemon components would not be provisioned from %s: %s",
			cfgPath, strings.Join(names, ", ")),
		reasons.PreconditionNotMet,
		hints...)
}
