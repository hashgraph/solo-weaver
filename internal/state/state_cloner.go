// SPDX-License-Identifier: Apache-2.0

package state

import (
	"maps"
	"slices"

	"github.com/hashgraph/solo-weaver/pkg/models"
)

// Clone creates a deep copy of SoftwareState
func (s *SoftwareState) Clone() (*SoftwareState, error) {
	var meta models.StringMap
	var err error
	if s.Metadata != nil {
		meta, err = s.Metadata.Clone()
		if err != nil {
			return nil, err
		}
	}
	return &SoftwareState{
		Name:       s.Name,
		Version:    s.Version,
		Installed:  s.Installed,
		Configured: s.Configured,
		Metadata:   meta,
		LastSync:   s.LastSync,
	}, nil
}

func (s *HardwareState) Clone() (*HardwareState, error) {
	var meta models.StringMap
	var err error
	if s.Metadata != nil {
		meta, err = s.Metadata.Clone()
		if err != nil {
			return nil, err
		}
	}

	return &HardwareState{
		Type:     s.Type,
		Info:     s.Info,
		Count:    s.Count,
		Size:     s.Size,
		Metadata: meta,
		LastSync: s.LastSync,
	}, nil
}

// Clone creates a deep copy of BlockNodeState
func (b *BlockNodeState) Clone() (*BlockNodeState, error) {
	clone := *b
	clone.MetalLBPool = clonePtr(b.MetalLBPool)
	if b.Shaping != nil {
		shaping := *b.Shaping
		if b.Shaping.ShapeOverrides != nil {
			shaping.ShapeOverrides = make(map[string]models.ShapeOverride, len(b.Shaping.ShapeOverrides))
			for class, override := range b.Shaping.ShapeOverrides {
				override.Prio = clonePtr(override.Prio)
				shaping.ShapeOverrides[class] = override
			}
		}
		clone.Shaping = &shaping
	}
	return &clone, nil
}

// clonePtr returns a pointer to a copy of *p, or nil for a nil p.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Clone creates a deep copy of ClusterNodeState
func (c *ClusterNodeState) Clone() (*ClusterNodeState, error) {
	var labels map[string]string
	if c.Labels != nil {
		labels = make(map[string]string, len(c.Labels))
		for k, v := range c.Labels {
			labels[k] = v
		}
	}
	var ann map[string]string
	if c.Annotations != nil {
		ann = make(map[string]string, len(c.Annotations))
		for k, v := range c.Annotations {
			ann[k] = v
		}
	}
	return &ClusterNodeState{
		Name:        c.Name,
		Role:        c.Role,
		Ready:       c.Ready,
		KubeletVer:  c.KubeletVer,
		Labels:      labels,
		Annotations: ann,
		LastSync:    c.LastSync,
	}, nil
}

// Clone creates a deep copy of HelmReleaseInfo
func (h *HelmReleaseInfo) Clone() (*HelmReleaseInfo, error) {
	c := *h
	return &c, nil
}

// Clone creates a deep copy of MachineState
func (m *MachineState) Clone() (*MachineState, error) {
	clone := MachineState{
		Profile:  m.Profile,
		LastSync: m.LastSync,
	}
	if m.Software != nil {
		clone.Software = make(map[string]SoftwareState, len(m.Software))
		for k, v := range m.Software {
			sc, err := v.Clone()
			if err != nil {
				return nil, err
			}

			clone.Software[k] = *sc
		}
	} else {
		clone.Software = make(map[string]SoftwareState)
	}

	if m.Hardware != nil {
		clone.Hardware = make(map[string]HardwareState, len(m.Hardware))
		for k, v := range m.Hardware {
			hc, err := v.Clone()
			if err != nil {
				return nil, err
			}

			clone.Hardware[k] = *hc
		}
	} else {
		clone.Hardware = make(map[string]HardwareState)
	}

	if m.Firewall != nil {
		clone.Firewall = m.Firewall.Clone()
	}
	if m.FirewallObserved != nil {
		clone.FirewallObserved = m.FirewallObserved.Clone()
	}

	return &clone, nil
}

// Clone creates a deep copy of HostFirewallObservation
func (o *HostFirewallObservation) Clone() *HostFirewallObservation {
	clone := *o
	if o.Fields != nil {
		clone.Fields = make([]HostFirewallFieldObservation, len(o.Fields))
		for i, f := range o.Fields {
			clone.Fields[i] = HostFirewallFieldObservation{
				Field:  f.Field,
				Config: slices.Clone(f.Config),
				Live:   slices.Clone(f.Live),
			}
		}
	}
	clone.Rules = slices.Clone(o.Rules)
	return &clone
}

// Clone creates a deep copy of HostFirewallState
func (f *HostFirewallState) Clone() *HostFirewallState {
	clone := *f
	clone.ManagementCIDRs = slices.Clone(f.ManagementCIDRs)
	clone.BlockedCIDRs = slices.Clone(f.BlockedCIDRs)
	clone.MgmtPorts = slices.Clone(f.MgmtPorts)
	clone.InClusterPorts = slices.Clone(f.InClusterPorts)
	return &clone
}

// Clone creates a deep copy of ConsensusNodeState
func (c *ConsensusNodeState) Clone() *ConsensusNodeState {
	clone := *c
	clone.ConfigHashes = maps.Clone(c.ConfigHashes)
	if c.ManagedSpec != nil {
		clone.ManagedSpec = c.ManagedSpec.Clone()
	}
	if c.ObservedShape != nil {
		clone.ObservedShape = c.ObservedShape.Clone()
	}
	return &clone
}

// Clone creates a deep copy of ConsensusNodeManagedSpec
func (m *ConsensusNodeManagedSpec) Clone() *ConsensusNodeManagedSpec {
	clone := *m
	clone.ImagePullSecrets.ByHost = maps.Clone(m.ImagePullSecrets.ByHost)
	clone.Volumes.Volumes = maps.Clone(m.Volumes.Volumes)
	return &clone
}

// Clone creates a deep copy of ConsensusNodeObservedShape
func (o *ConsensusNodeObservedShape) Clone() *ConsensusNodeObservedShape {
	clone := *o
	if o.Orbit != nil {
		orbit := o.Orbit.Clone()
		clone.Orbit = &orbit
	}
	clone.ImagePullSecrets.ByHost = maps.Clone(o.ImagePullSecrets.ByHost)
	clone.Volumes.Volumes = maps.Clone(o.Volumes.Volumes)
	clone.HostPathOwners = maps.Clone(o.HostPathOwners)
	return &clone
}

// Clone creates a deep copy of ClusterState
func (cs *ClusterState) Clone() (*ClusterState, error) {
	clone := *cs
	clone.Releases = maps.Clone(cs.Releases)
	return &clone, nil
}

// Clone creates a deep copy of State
func (s *State) Clone() (*State, error) {
	// MachineState requires a deep copy because it contains maps.
	ms, err := s.MachineState.Clone()
	if err != nil {
		return nil, err
	}

	cs, err := s.ClusterState.Clone()
	if err != nil {
		return nil, err
	}

	bs, err := s.BlockNodeState.Clone()
	if err != nil {
		return nil, err
	}

	var consensusNodes map[string]ConsensusNodeState
	if s.ConsensusNodes != nil {
		consensusNodes = make(map[string]ConsensusNodeState, len(s.ConsensusNodes))
		for k, v := range s.ConsensusNodes {
			consensusNodes[k] = *v.Clone()
		}
	}

	var consensusOrbits map[string]ConsensusOrbitState
	if s.ConsensusOrbits != nil {
		consensusOrbits = make(map[string]ConsensusOrbitState, len(s.ConsensusOrbits))
		for k, v := range s.ConsensusOrbits {
			consensusOrbits[k] = v.Clone()
		}
	}

	return &State{
		// Envelope fields
		Hash:      s.Hash,
		HashAlgo:  s.HashAlgo,
		StateFile: s.StateFile,
		LastSync:  s.LastSync,
		// Domain content
		StateRecord: StateRecord{
			MachineState:    *ms,
			ClusterState:    *cs,
			BlockNodeState:  *bs,
			ConsensusNodes:  consensusNodes,
			ConsensusOrbits: consensusOrbits,
			TeleportState:   s.TeleportState,
		},
	}, nil
}

// Clone returns a copy of the orbit that shares no slice with the original.
func (o ConsensusOrbitState) Clone() ConsensusOrbitState {
	if o.ExternalAddresses != nil {
		o.ExternalAddresses = append(make([]OrbitExternalAddress, 0, len(o.ExternalAddresses)), o.ExternalAddresses...)
	}
	return o
}
