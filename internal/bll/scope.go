// SPDX-License-Identifier: Apache-2.0

package bll

import (
	"context"

	"github.com/hashgraph/solo-weaver/internal/drift"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
)

// Component is one managed component of the system a handler can own. A handler
// declares the components it manages with WithManagedComponents; that single
// declaration scopes two things:
//
//   - drift detection — only the producers of managed components run, so a
//     command reports out-of-band drift for what it owns, not for everything.
//   - the state flush — internal/state.Writer.Commit writes only the
//     listed components' files; every other component's file is left
//     untouched (not read, not rewritten), so a command never rewrites state
//     it does not own.
//
// Scope governs the write, not the read: a handler may still read any
// component's live state during the in-memory refresh.
type Component struct {
	// id is the internal/state.ComponentID this component corresponds to on
	// disk, used to select which file(s) a flush writes and locks.
	id state.ComponentID
	// producer reports this component's out-of-band drift, or nil when the
	// component has no drift producer yet.
	producer drift.Producer
	// observe reads what the producer needs that the refresh does not, into
	// the pre-workflow state only; nil for most components.
	observe func(ctx context.Context, rt *rsl.RuntimeResolver, s *state.State)
	// advise names the commands that repair this component's changes among
	// the run's out-of-band changes; nil for most components.
	advise func(changes []drift.Change) []string
}

// The managed components. Each pairs a component's internal/state.ComponentID
// (the file a flush writes) with its drift producer, when it has one.
var (
	Cluster       = Component{id: state.ComponentCluster}
	BlockNode     = Component{id: state.ComponentBlockNode, producer: drift.BlockNode}
	ConsensusNode = Component{id: state.ComponentConsensus, producer: drift.ConsensusNode}
	Teleport      = Component{id: state.ComponentTeleport, producer: drift.Teleport}
	// Profile, Firewall and System are the host components: the deployment
	// profile, the host-firewall decision, and the host's installed software
	// and hardware. Only Firewall has a drift producer.
	Profile  = Component{id: state.ComponentProfile}
	Firewall = Component{id: state.ComponentFirewall, producer: drift.Firewall, observe: observeHostFirewall, advise: drift.FirewallAdvice}
	System   = Component{id: state.ComponentSystem}
)

// observeHostFirewall reads the host firewall for drift.Firewall. The refresh
// does not, so commands that don't own the firewall never run nft.
func observeHostFirewall(ctx context.Context, rt *rsl.RuntimeResolver, s *state.State) {
	s.MachineState.FirewallObserved = rt.ObserveHostFirewall(ctx)
}

// producersOf returns the drift producers of the managed components that have one.
func producersOf(managed []Component) []drift.Producer {
	producers := make([]drift.Producer, 0, len(managed))
	for _, c := range managed {
		if c.producer != nil {
			producers = append(producers, c.producer)
		}
	}
	return producers
}

// componentIDsOf returns the internal/state.ComponentID of every managed
// component, for selecting which files a flush writes.
func componentIDsOf(managed []Component) []state.ComponentID {
	ids := make([]state.ComponentID, len(managed))
	for i, c := range managed {
		ids[i] = c.id
	}
	return ids
}
