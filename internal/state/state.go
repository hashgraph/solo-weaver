// SPDX-License-Identifier: Apache-2.0

package state

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"helm.sh/helm/v3/pkg/release"
	htime "helm.sh/helm/v3/pkg/time"
)

const ModelVersion = "v2" // State model version (from v0.14.0) — increment on breaking changes requiring migration
const StateFileName = "state.yaml"

// State is the on-disk envelope.  Envelope fields (Hash, HashAlgo, StateFile,
// LastSync) are bookkeeping metadata that never participate in hashing.
//
// StateRecord is serialised as a nested "state" object so the envelope/content
// split is immediately visible to anyone reading the YAML or JSON file:
//
//	hash: "e3b0c4..."
//	hashAlgo: sha256
//	lastSync: "2026-03-17T..."
//	state:
//	  machineState:
//	    profile: mainnet
//	    ...
//	  clusterState: ...
//	  blockNodeState: ...
//
// Go field promotion still applies — all StateRecord fields (MachineState,
// ClusterState, …) are accessible directly as state.MachineState,
// state.ClusterState, etc. without going through state.StateRecord.
type State struct {
	// Envelope — excluded from hash; never add domain data here
	Hash      string     `yaml:"hash,omitempty"     json:"hash,omitempty"`     // digest of StateRecord
	HashAlgo  string     `yaml:"hashAlgo,omitempty" json:"hashAlgo,omitempty"` // algorithm used for Hash (e.g. "sha256")
	StateFile string     `yaml:"-"                  json:"-"`                  // path to the state file on disk; never persisted
	LastSync  htime.Time `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was flushed to disk

	// Domain content — serialised as a nested "state" object for readability.
	// The named YAML/JSON tag does not affect Go field promotion: state.MachineState,
	// state.ClusterState, etc. all still resolve directly.
	StateRecord `yaml:"state" json:"state"`
}

// StateRecord holds all provisioning domain data — the fields that participate
// in the content hash. Add new domain fields here, never directly to State.
//
// Envelope fields (Hash, HashAlgo, StateFile, LastSync) live in State and are
// intentionally excluded from hashing because they are bookkeeping metadata,
// not provisioning state.
type StateRecord struct {
	MachineState    MachineState                   `yaml:"machineState" json:"machineState"`
	ClusterState    ClusterState                   `yaml:"clusterState" json:"clusterState"`
	BlockNodeState  BlockNodeState                 `yaml:"blockNodeState" json:"blockNodeState"`
	ConsensusNodes  map[string]ConsensusNodeState  `yaml:"consensusNodes,omitempty" json:"consensusNodes,omitempty"`
	ConsensusOrbits map[string]ConsensusOrbitState `yaml:"consensusOrbits,omitempty" json:"consensusOrbits,omitempty"`
	TeleportState   TeleportState                  `yaml:"teleportState" json:"teleportState"`
}

// Hashable returns the canonical input for the content hash: the domain
// StateRecord with every piece of bookkeeping metadata stripped. Only
// provisioning/domain data participates in the hash, so metadata that changes
// without the provisioning intent changing never reads as a state change and
// never trips the per-file optimistic-concurrency check in prepareComponentFlush.
//
// Bookkeeping metadata excluded from the content hash:
//
//   - Envelope fields on State — Hash, HashAlgo, StateFile, LastSync — are
//     excluded structurally, by returning only StateRecord (the envelope never
//     reaches this value).
//   - Reconciliation timestamps inside StateRecord, zeroed below: the top-level
//     MachineState/ClusterState/BlockNodeState/TeleportState LastSync; every
//     MachineState.Software and MachineState.Hardware entry's LastSync; and every
//     ConsensusNodes entry's LastSync plus its ConfigHashes' LastUpdate. These
//     advance on every reconciliation cycle and carry no provisioning meaning.
//
// When adding a field: domain/provisioning data goes in StateRecord (hashed);
// bookkeeping metadata (timestamps, digests, paths, provenance) goes in the
// envelope on State or is zeroed here. A field that changes on every write but
// is not a provisioning change must not be hashed — otherwise every write churns
// the hash and makes concurrent writers to the same file collide. That is why
// the former LastAction pointer was dropped from State in favour of the
// append-only action_history.yaml; see issue #1242.
//
// Note: We don't want to use pointer receiver here because we don't need to modify the original state instance.
func (s State) Hashable() StateRecord {
	r := s.StateRecord

	// Zero sub-state reconciliation timestamps
	r.MachineState.LastSync = htime.Time{}
	r.ClusterState.LastSync = htime.Time{}
	r.BlockNodeState.LastSync = htime.Time{}
	r.TeleportState.LastSync = htime.Time{}

	// ConsensusNodes map — copy before mutation to avoid aliasing the original
	if len(r.ConsensusNodes) > 0 {
		cn := make(map[string]ConsensusNodeState, len(r.ConsensusNodes))
		for k, v := range r.ConsensusNodes {
			v.LastSync = htime.Time{}
			if len(v.ConfigHashes) > 0 {
				ch := make(map[string]ConfigHashEntry, len(v.ConfigHashes))
				for ck, cv := range v.ConfigHashes {
					cv.LastUpdate = htime.Time{}
					ch[ck] = cv
				}
				v.ConfigHashes = ch
			}
			cn[k] = v
		}
		r.ConsensusNodes = cn
	}

	// Software map — copy before mutation to avoid aliasing the original
	if len(r.MachineState.Software) > 0 {
		sw := make(map[string]SoftwareState, len(r.MachineState.Software))
		for k, v := range r.MachineState.Software {
			v.LastSync = htime.Time{}
			sw[k] = v
		}
		r.MachineState.Software = sw
	}

	// Hardware map — same copy-before-mutation pattern
	if len(r.MachineState.Hardware) > 0 {
		hw := make(map[string]HardwareState, len(r.MachineState.Hardware))
		for k, v := range r.MachineState.Hardware {
			v.LastSync = htime.Time{}
			hw[k] = v
		}
		r.MachineState.Hardware = hw
	}

	return r
}

type ActionHistory struct {
	Intent    models.Intent `yaml:"intent" json:"intent"` // e.g. "weaver block node init"
	Inputs    any           `yaml:"inputs" json:"inputs"` // inputs used for this intent; any marshallable value is accepted (e.g. models.UserInputs[T])
	Timestamp htime.Time    `yaml:"timestamp" json:"timestamp"`
	// Outcome is what the action did. Entries written before it existed have none.
	Outcome Outcome `yaml:"outcome" json:"outcome"`
	// NotPersisted is set only when a state file the action meant to write did
	// not land, so persisted state does not reflect what the action did.
	NotPersisted bool `yaml:"notPersisted,omitempty" json:"notPersisted,omitempty"`
	// Error is why the action failed or its state did not land, as the operator
	// sees it; Reason is the reason code attached to that error.
	Error  string      `yaml:"error,omitempty" json:"error,omitempty"`
	Reason errx.Reason `yaml:"reason,omitempty" json:"reason,omitempty"`
	// Components names the state files whose content this action changed,
	// created or removed. The latest entry naming X is the action that last
	// changed X. Entries written before the machine component was split name
	// machine.
	Components []ChangedFile `yaml:"components,omitempty" json:"components,omitempty"`
	// OwnedDrift lists the out-of-band changes to the action's owned components
	// that it ran over.
	OwnedDrift []OwnedDriftRecord `yaml:"ownedDrift,omitempty" json:"ownedDrift,omitempty"`
}

// Outcome is what an action did.
type Outcome string

const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeFailed    Outcome = "failed"
)

// OwnedDriftRecord is one owned out-of-band change an action ran over.
type OwnedDriftRecord struct {
	Component string `yaml:"component" json:"component"`
	Field     string `yaml:"field" json:"field"`
	Persisted string `yaml:"persisted" json:"persisted"`
	// Live is the out-of-band value the action found.
	Live string `yaml:"live" json:"live"`
	// DestroyAllowed is set when the guard let the run go ahead over a change
	// its action destroys, before the workflow ran.
	DestroyAllowed bool `yaml:"destroyAllowed" json:"destroyAllowed"`
	// Destroyed is set when the run was allowed to destroy the change and its
	// own read after the workflow no longer finds it. A run can fail and still
	// have removed it. The read matches the same field with the same live
	// value, so a second hand change to that field during the run would also
	// read as destroyed.
	Destroyed bool `yaml:"destroyed" json:"destroyed"`
	// Unconfirmed is set when the run was allowed to destroy the change but
	// could not read the part afterwards, so Destroyed is unknown.
	Unconfirmed bool `yaml:"unconfirmed,omitempty" json:"unconfirmed,omitempty"`
	// Unobserved is set when the run could not read the live value, so Live is
	// empty. The drift guard stops a run that would destroy such a change, so
	// DestroyAllowed is never set with it.
	Unobserved bool `yaml:"unobserved,omitempty" json:"unobserved,omitempty"`
}

// ProvisionerInfo describes a solo-provisioner binary, as recorded in
// provisioner.yaml.
type ProvisionerInfo struct {
	Version    string `yaml:"version" json:"version"`
	Commit     string `yaml:"commit" json:"commit"`
	GoVersion  string `yaml:"goversion" json:"goversion"`
	Executable string `yaml:"executable" json:"executable"` // location of the executable
	// StateVersion is the state model version (ModelVersion) this binary writes.
	StateVersion string `yaml:"stateVersion,omitempty" json:"stateVersion,omitempty"`
}

type MachineState struct {
	Profile  string                   `yaml:"profile,omitempty" json:"profile,omitempty"` // deployment profile (e.g. "mainnet", "testnet", "local")
	Software map[string]SoftwareState `yaml:"software" json:"software"`
	Hardware map[string]HardwareState `yaml:"hardware" json:"hardware"` // e.g. CPU, RAM, Disk info
	// Firewall records the last-resolved host-firewall configuration so
	// reconfigure/upgrade can re-assert the inet weaver-host-firewall table (especially after a
	// disable→re-enable) without the operator re-supplying --mgmt-cidrs. It is
	// host-scoped — it lives here, not on BlockNodeState, so it survives a
	// block-node uninstall. Nil means "never configured" (old state files, or a
	// host this tool never managed the firewall on). See HostFirewallState.
	Firewall *HostFirewallState `yaml:"firewall,omitempty" json:"firewall,omitempty"`
	LastSync htime.Time         `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
	// FirewallObserved is the host firewall as a run found it before its
	// workflow, for the drift producer. Never saved: Firewall stays the
	// operator's decision. Nil when nothing read it.
	FirewallObserved *HostFirewallObservation `yaml:"-" json:"-"`
}

// HostFirewallObservation is what the host firewall reader found on the host.
type HostFirewallObservation struct {
	// Unobserved is set when the table could not be read; TablePresent and the
	// content are then unknown, while ConfigPresent says whether a table is
	// expected.
	Unobserved bool
	// TablePresent reports whether the host firewall table is live.
	TablePresent bool
	// ConfigPresent reports whether the host has a firewall config the table
	// is expected from.
	ConfigPresent bool
	// ConfigUnreadable is set when the firewall config exists but could not be
	// read, so the content was not compared.
	ConfigUnreadable bool
	// Fields pairs each compared part of the firewall config with the live
	// table, equal or not; empty when either is missing.
	Fields []HostFirewallFieldObservation
	// Rules lists each allow rule the firewall config or the live table holds,
	// by name. A rule's fields are in Fields only while it is in both.
	Rules []HostFirewallRuleObservation
}

// HostFirewallRuleObservation is one allow rule and where it was found.
type HostFirewallRuleObservation struct {
	Name     string
	InConfig bool
	Live     bool
}

// HostFirewallFieldObservation is one part of the firewall config and the live
// table's counterpart, both normalized and sorted so that equal means unchanged.
// They hold addresses.
type HostFirewallFieldObservation struct {
	// Field is the config key path, such as "configFile.mgmt.cidrs".
	Field  string
	Config []string
	Live   []string
}

// HostFirewallState is the persisted record of the operator's last-chosen host
// firewall configuration. It mirrors the operator-supplied fields of
// models.HostConfig and is populated from the resolved effective config on
// install/reconfigure; it is read back as a fallback below explicit flags/config
// when the operator does not re-supply the values.
//
// Disabled carries the last enable/disable decision (negative polarity so the
// zero value means "enabled", matching HostConfig.Disabled). It is kept in sync
// on every install/reconfigure. The CIDR/port content is updated only when the
// firewall is enabled with a non-empty allowlist — a disable (or an enable with
// an empty allowlist) flips Disabled but preserves the stored content, so a
// later bare re-enable restores the last-known-good allowlist rather than
// skipping with the SSH-lockout guard. upgrade reads Disabled to decide whether
// to re-assert (enabled) or skip (disabled) the firewall.
type HostFirewallState struct {
	Disabled        bool     `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	ManagementCIDRs []string `yaml:"managementCidrs,omitempty" json:"managementCidrs,omitempty"`
	BlockedCIDRs    []string `yaml:"blockedCidrs,omitempty" json:"blockedCidrs,omitempty"`
	MgmtPorts       []int    `yaml:"mgmtPorts,omitempty" json:"mgmtPorts,omitempty"`
	PodCIDR         string   `yaml:"podCidr,omitempty" json:"podCidr,omitempty"`
	InClusterPorts  []int    `yaml:"inClusterPorts,omitempty" json:"inClusterPorts,omitempty"`
}

type SoftwareState struct {
	Name       string           `yaml:"name" json:"name"`
	Version    string           `yaml:"version" json:"version"`
	Installed  bool             `yaml:"installed" json:"installed"`
	Configured bool             `yaml:"configured" json:"configured"`
	Metadata   models.StringMap `yaml:"metadata,omitempty" json:"metadata,omitempty"`
	LastSync   htime.Time       `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
}

type HardwareState struct {
	Type     string           `yaml:"type" json:"type"`                       // e.g. "CPU", "RAM", "Disk"
	Info     string           `yaml:"info" json:"info"`                       // e.g. "Intel i7", "16GB", "1TB SSD"
	Count    int              `yaml:"count,omitempty" json:"count,omitempty"` // e.g. number of CPUs
	Size     string           `yaml:"size,omitempty" json:"size,omitempty"`   // e.g. size for RAM or Disk
	Metadata models.StringMap `yaml:"metadata,omitempty" json:"metadata,omitempty"`
	LastSync htime.Time       `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
}

// The values of BlockNodeState.ServiceTopology.
const (
	// ServiceTopologySingle: the main service carries the external IP.
	ServiceTopologySingle = "single"
	// ServiceTopologySplit: the chart's own loadBalancer block renders a
	// separate external service, and the main service stays ClusterIP.
	ServiceTopologySplit = "split"
)

type BlockNodeState struct {
	ReleaseInfo       HelmReleaseInfo         `yaml:",inline" json:",inline"`
	Storage           models.BlockNodeStorage `yaml:"storage" json:"storage"`
	HistoricRetention string                  `yaml:"historicRetention,omitempty" json:"historicRetention,omitempty"`
	RecentRetention   string                  `yaml:"recentRetention,omitempty" json:"recentRetention,omitempty"`
	PluginPreset      string                  `yaml:"pluginPreset,omitempty" json:"pluginPreset,omitempty"`
	PluginList        string                  `yaml:"pluginList,omitempty" json:"pluginList,omitempty"`
	// ServiceTopology is how the release exposes the block node, read back from
	// its values: ServiceTopologySingle or ServiceTopologySplit. Empty means
	// unknown: a state file written before this field existed.
	ServiceTopology string `yaml:"serviceTopology,omitempty" json:"serviceTopology,omitempty"`
	// MetalLBPool is whether the service that carries the external IP has a
	// MetalLB address-pool annotation, read back from the release values. Nil
	// means unknown, as for ServiceTopology.
	MetalLBPool *bool `yaml:"metallbPool,omitempty" json:"metallbPool,omitempty"`
	// TrafficShapingEnabled records the install/reconfigure decision, which cannot
	// be recovered from the Helm release or the live cluster. A missing key reads
	// as off, so a lost record never turns shaping on. No omitempty: the key is
	// always written, which is what stops migration_traffic_shaping_enabled_v1
	// from re-applying to a state file this CLI wrote.
	TrafficShapingEnabled bool `yaml:"trafficShapingEnabled" json:"trafficShapingEnabled"`
	// TrafficShapingCleanupPending marks a node where an older upgrade may have
	// turned shaping on with no recorded decision. The next upgrade removes any
	// such shaping; install and reconfigure clear the mark.
	TrafficShapingCleanupPending bool `yaml:"trafficShapingCleanupPending,omitempty" json:"trafficShapingCleanupPending,omitempty"`
	// Shaping records the last-resolved traffic-shaping content (egress NIC, link
	// rate, per-class overrides) that cannot be recovered from the Helm release or
	// the live cluster. It is written on install/reconfigure when traffic shaping is
	// enabled, and read back on upgrade/reconfigure so the tc steps re-assert the
	// operator's original NIC/rate/overrides instead of falling back to auto-detect.
	// Nil means "never set" (old state files, or a node installed without shaping).
	Shaping  *ShapingState `yaml:"shaping,omitempty" json:"shaping,omitempty"`
	LastSync htime.Time    `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
	// Unobserved is set by a refresh that had a kubeconfig but no usable answer
	// from the cluster, and kept the recorded state instead. It is never written
	// to disk or hashed.
	Unobserved bool `yaml:"-" json:"-"`
}

// ShapingState is the persisted record of the traffic-shaping content bundle.
// The enable/disable decision lives separately on
// BlockNodeState.TrafficShapingEnabled; this holds only the values needed to
// reproduce the shaping when it is enabled.
type ShapingState struct {
	EgressInterface string                          `yaml:"egressInterface,omitempty" json:"egressInterface,omitempty"`
	LinkRate        string                          `yaml:"linkRate,omitempty" json:"linkRate,omitempty"`
	ShapeOverrides  map[string]models.ShapeOverride `yaml:"shapeOverrides,omitempty" json:"shapeOverrides,omitempty"`
}

// ConfigHashEntry records the SHA-256 hash of a config CR's content along with
// the source it was resolved from and the timestamp of the last update. This
// helps diagnose why a hash changed (e.g. deployment package was updated vs
// embedded default changed across versions).
type ConfigHashEntry struct {
	Hash       string     `yaml:"hash" json:"hash"`
	Source     string     `yaml:"source" json:"source"`
	LastUpdate htime.Time `yaml:"lastUpdate" json:"lastUpdate"`
}

// ConsensusNodeState represents the persisted state of a single consensus node.
type ConsensusNodeState struct {
	Namespace      string                     `yaml:"namespace" json:"namespace"`
	OrbitName      string                     `yaml:"orbitName" json:"orbitName"`
	NodeId         int64                      `yaml:"nodeId" json:"nodeId"`
	AccountId      string                     `yaml:"accountId" json:"accountId"`
	Weight         int                        `yaml:"weight" json:"weight"`
	ImageRepo      string                     `yaml:"imageRepo" json:"imageRepo"`
	ImageTag       string                     `yaml:"imageTag" json:"imageTag"`
	LedgerId       string                     `yaml:"ledgerId" json:"ledgerId"`
	ChainId        string                     `yaml:"chainId,omitempty" json:"chainId,omitempty"`
	DeploymentPkg  string                     `yaml:"deploymentPackageDir,omitempty" json:"deploymentPackageDir,omitempty"`
	GrpcTlsSecret  string                     `yaml:"grpcTlsSecret,omitempty" json:"grpcTlsSecret,omitempty"`
	SigningSecret  string                     `yaml:"signingSecret,omitempty" json:"signingSecret,omitempty"`
	AdminKeySecret string                     `yaml:"adminKeySecret,omitempty" json:"adminKeySecret,omitempty"`
	ConfigHashes   map[string]ConfigHashEntry `yaml:"configHashes,omitempty" json:"configHashes,omitempty"`

	// ManagedSpec records the deliberate install-time shape of the ConsensusCapsule
	// beyond identity (sizing, JVM, images, volume backing, mode). A pointer so old
	// state files (written before this field existed) load as nil rather than an
	// empty shape. Populated at install; it is the baseline for drift detection,
	// disaster-recovery reinstall, and migration adopt — resolving the node's
	// intended shape instead of falling back to compiled-in defaults.
	ManagedSpec *ConsensusNodeManagedSpec `yaml:"managedSpec,omitempty" json:"managedSpec,omitempty"`

	// ObservedShape is the managed-spec-equivalent read from the live cluster
	// during a reality refresh. It is never persisted — it exists only so the
	// drift producer can compare ManagedSpec (what weaver set) against what the
	// cluster actually has, without re-reading the CRDs.
	ObservedShape *ConsensusNodeObservedShape `yaml:"-" json:"-"`

	LastSync htime.Time `yaml:"lastSync,omitempty" json:"lastSync,omitempty"`
}

// ConsensusNodeObservedShape holds the managed-shape fields read from a live
// ConsensusCapsule (and its Orbit) during a reality refresh. String fields use
// empty = absent from the capsule (compared, so a deleted field is drift); the
// whole shape is left nil when the capsule could not be read. Boolean and
// composite fields use a *Set companion to distinguish "not observed" from a real
// zero value.
// Not persisted; populated transiently by the reality checker for drift
// detection.
type ConsensusNodeObservedShape struct {
	ContainerName string
	CPULimit      string
	CPURequest    string
	MemoryLimit   string
	MemoryRequest string
	JavaHeapMin   string
	JavaHeapMax   string
	JavaOpts      string
	UCImageRepo   string
	UCImageTag    string
	StartPolicy   string
	// StartPolicySet is false when the startPolicy read failed; drift skips it then.
	StartPolicySet bool

	// Orbit is the node's Orbit as read from the cluster (an Orbit-level fact
	// reached via the node's OrbitName); nil when it could not be read. The drift
	// producer compares it once per Orbit against ConsensusOrbitState, not per node.
	Orbit *ConsensusOrbitState

	Volumes    models.ConsensusVolumeConfig
	VolumesSet bool

	ImagePullSecrets    models.PullSecretSelector
	ImagePullSecretsSet bool

	// HostPathOwners is the on-disk owner of each hostpath-backed volume directory,
	// keyed by volume name. Host-side readback (not capsule state); volumes whose
	// directory could not be stat'ed are omitted.
	HostPathOwners map[string]HostPathOwner
}

// HostPathOwner is the uid/gid owning a hostPath directory on the node.
type HostPathOwner struct {
	UID int
	GID int
}

// ConsensusNodeManagedSpec is the portion of a ConsensusCapsule's spec that weaver
// deliberately sets at install time, beyond the node's identity. It is the desired
// (managed) shape — the `.spec` half of the Kubernetes spec/status split — as
// opposed to the observed snapshots the other `…State` types hold. Persisting it
// lets a later re-apply, drift check, DR reinstall, or migration adopt resolve
// the node's intended shape rather than resetting unset fields to defaults.
type ConsensusNodeManagedSpec struct {
	ContainerName    string                       `yaml:"containerName,omitempty" json:"containerName,omitempty"`
	CPULimit         string                       `yaml:"cpuLimit,omitempty" json:"cpuLimit,omitempty"`
	CPURequest       string                       `yaml:"cpuRequest,omitempty" json:"cpuRequest,omitempty"`
	MemoryLimit      string                       `yaml:"memoryLimit,omitempty" json:"memoryLimit,omitempty"`
	MemoryRequest    string                       `yaml:"memoryRequest,omitempty" json:"memoryRequest,omitempty"`
	JavaHeapMin      string                       `yaml:"javaHeapMin,omitempty" json:"javaHeapMin,omitempty"`
	JavaHeapMax      string                       `yaml:"javaHeapMax,omitempty" json:"javaHeapMax,omitempty"`
	JavaOpts         string                       `yaml:"javaOpts,omitempty" json:"javaOpts,omitempty"`
	UCImageRepo      string                       `yaml:"ucImageRepo,omitempty" json:"ucImageRepo,omitempty"`
	UCImageTag       string                       `yaml:"ucImageTag,omitempty" json:"ucImageTag,omitempty"`
	ImagePullSecrets models.PullSecretSelector    `yaml:"imagePullSecrets,omitempty" json:"imagePullSecrets,omitempty"`
	Volumes          models.ConsensusVolumeConfig `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	HostPathUID      int                          `yaml:"hostPathUid,omitempty" json:"hostPathUid,omitempty"`
	HostPathGID      int                          `yaml:"hostPathGid,omitempty" json:"hostPathGid,omitempty"`
	StartPolicy      string                       `yaml:"startPolicy,omitempty" json:"startPolicy,omitempty"`
}

// Hash returns a stable SHA-256 fingerprint of the managed shape. Returns "" for
// a nil receiver (a nil pointer wrapped in an interface would otherwise hash as
// JSON "null"). Delegates to SpecHash so every component hashes identically.
func (m *ConsensusNodeManagedSpec) Hash() string {
	if m == nil {
		return ""
	}
	return SpecHash(m)
}

// SpecHash returns a stable SHA-256 fingerprint of v, for recording a managed
// component's desired shape so a later run can detect out-of-band drift.
// encoding/json emits struct fields in declaration order and map keys sorted, so
// the output is deterministic for a given value. Component-agnostic by design:
// each component's ManagedSpec (consensus today; block/relay/mirror later) hashes
// the same way without a shared "managed" god-struct. Returns "" when v is nil or
// cannot be marshalled.
func SpecHash(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}

// ClusterNodeState represents a single Kubernetes node summary.
type ClusterNodeState struct {
	Name        string           `yaml:"name" json:"name"`
	Role        string           `yaml:"role" json:"role"` // e.g. "master", "worker"
	Ready       bool             `yaml:"ready" json:"ready"`
	KubeletVer  string           `yaml:"kubeletVersion" json:"kubeletVersion"`
	Labels      models.StringMap `yaml:"labels,omitempty" json:"labels,omitempty"`
	Annotations models.StringMap `yaml:"annotations,omitempty" json:"annotations,omitempty"`
	LastSync    htime.Time       `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
}

// HelmReleaseInfo captures minimal status for a Helm release managed by the system.
//
// Breaking change introduced in ModelVersion v2 (released with v0.14.0):
//   - yaml:"version"   now stores the Helm chart version (was app version in v1).
//   - yaml:"appVersion" is new; stores the app version (was yaml:"version" in v1).
//   - yaml:"deletedAt" renamed from yaml:"deleted" in v1.
//   - yaml:"status"    gained an explicit YAML tag (was JSON-only in v1).
type HelmReleaseInfo struct {
	Name         string         `yaml:"name"             json:"name"`
	ChartVersion string         `yaml:"version"          json:"version"`    // Helm chart version; yaml key "version" preserved for on-disk compatibility
	AppVersion   string         `yaml:"appVersion"       json:"appVersion"` // version of the application packaged inside the chart (Metadata.AppVersion)
	Namespace    string         `yaml:"namespace"        json:"namespace"`
	ChartRef     string         `yaml:"chartRef"         json:"chartRef"` // e.g. "oci://ghcr.io/hedera/solo-weaver-block-node" needs to match deployed chart
	ChartName    string         `yaml:"chartName"        json:"chartName"`
	Status       release.Status `yaml:"status,omitempty" json:"status,omitempty"` // current state of the release
	// FirstDeployed is when the release was first deployed.
	FirstDeployed htime.Time `yaml:"firstDeployed,omitempty" json:"first_deployed,omitempty"`
	// LastDeployed is when the release was last deployed.
	LastDeployed htime.Time `yaml:"lastDeployed,omitempty" json:"last_deployed,omitempty"`
	// DeletedAt tracks when this release was deleted.
	DeletedAt htime.Time `yaml:"deletedAt,omitempty" json:"deletedAt,omitempty"`
}

// Installed reports whether the release exists in a state Helm can upgrade from.
// A failed revision counts: Helm upgrades from it.
func (r HelmReleaseInfo) Installed() bool {
	return r.Status == release.StatusDeployed || r.Status == release.StatusFailed
}

// Absent reports whether no release exists. NewBlockNodeState marks a missing
// release as StatusUnknown.
func (r HelmReleaseInfo) Absent() bool {
	switch r.Status {
	case "", release.StatusUnknown, release.StatusUninstalled:
		return true
	}
	return false
}

// ClusterState represents the persisted state of a Kubernetes cluster.
type ClusterState struct {
	models.ClusterInfo
	Created bool `yaml:"created" json:"created"` // whether the cluster was created by the provisioner
	// KubeletVersion and ContainerRuntimeVersion are what the node reports it
	// runs, which can differ from the binaries on the host until the kubelet
	// restarts. NodeCount is how many nodes the API server lists; the
	// provisioner only creates single-node clusters.
	KubeletVersion          string `yaml:"kubeletVersion,omitempty" json:"kubeletVersion,omitempty"`
	ContainerRuntimeVersion string `yaml:"containerRuntimeVersion,omitempty" json:"containerRuntimeVersion,omitempty"`
	NodeCount               int    `yaml:"nodeCount,omitempty" json:"nodeCount,omitempty"`
	// CiliumAgentVersion is the release version of the running cilium-agent
	// image; Releases["cilium"] holds the chart version.
	CiliumAgentVersion string `yaml:"ciliumAgentVersion,omitempty" json:"ciliumAgentVersion,omitempty"`
	// Releases records the Helm release of each cluster chart the provisioner
	// manages, keyed by its catalog name, plus the Cilium agent under "cilium".
	// The block node and the Teleport cluster agent are recorded in their own
	// sections; the solo-operator is not recorded yet. A chart with no release
	// has no key. A state file written before this field existed reads as
	// nothing recorded; the next refresh of a reachable cluster fills it.
	Releases map[string]HelmReleaseInfo `yaml:"releases,omitempty" json:"releases,omitempty"`
	LastSync htime.Time                 `yaml:"lastSync,omitempty" json:"lastSync,omitempty"` // last time state was reconciled
	// Unobserved is set by a refresh that could not read all of the live
	// cluster and kept the recorded one; a writer then keeps the recorded
	// cluster. Never written or hashed.
	Unobserved bool `yaml:"-" json:"-"`
	// UpgradeCordoned is set by a refresh that found the upgrade's cordon mark
	// on the node. The node holds the fact, so it is never written or hashed.
	UpgradeCordoned bool `yaml:"-" json:"-"`
}

// TeleportState represents the persisted state of Teleport agents.
type TeleportState struct {
	NodeAgent    TeleportNodeAgentState    `yaml:"nodeAgent" json:"nodeAgent"`
	ClusterAgent TeleportClusterAgentState `yaml:"clusterAgent" json:"clusterAgent"`
	LastSync     htime.Time                `yaml:"lastSync,omitempty" json:"lastSync,omitempty"`
}

// TeleportNodeAgentState represents the persisted state of the Teleport node agent (binary-based).
type TeleportNodeAgentState struct {
	Installed  bool   `yaml:"installed" json:"installed"`
	Configured bool   `yaml:"configured" json:"configured"`
	Version    string `yaml:"version,omitempty" json:"version,omitempty"`
	// Unobserved is set by a refresh that could not read the agent and kept
	// its recorded state instead. It is never written to disk or hashed.
	Unobserved bool `yaml:"-" json:"-"`
}

// TeleportClusterAgentState represents the persisted state of the Teleport cluster agent (Helm-based).
type TeleportClusterAgentState struct {
	Installed    bool   `yaml:"installed" json:"installed"`
	Release      string `yaml:"release,omitempty" json:"release,omitempty"`
	Namespace    string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	ChartVersion string `yaml:"chartVersion,omitempty" json:"chartVersion,omitempty"`
	// Unobserved is set by a refresh that could not read the agent and kept
	// its recorded state instead. It is never written to disk or hashed.
	Unobserved bool `yaml:"-" json:"-"`
}

func (cs *ClusterState) Initialize(clusterInfo *models.ClusterInfo) {
	if clusterInfo == nil {
		return
	}
	cs.ClusterInfo = *clusterInfo
	cs.Created = true
	cs.LastSync = htime.Now()
}

// NewState creates a new State instance with default values
// It does not load any persisted state from disk.
func NewState(stateFile string) State {
	p := models.Paths().Clone()

	if stateFile == "" {
		stateFile = path.Join(p.StateDir, StateFileName)
	}

	return State{
		// Envelope fields
		StateFile: stateFile,
		LastSync:  htime.Time{},
		// Domain content
		StateRecord: StateRecord{
			MachineState:   NewMachineState(),
			ClusterState:   NewClusterState(),
			BlockNodeState: NewBlockNodeState(),
		},
	}
}

func NewMachineState() MachineState {
	return MachineState{
		Software: make(map[string]SoftwareState),
		Hardware: make(map[string]HardwareState),
	}
}

func NewClusterState() ClusterState {
	return ClusterState{
		Created:  false,
		LastSync: htime.Time{},
	}
}

func NewBlockNodeState() BlockNodeState {
	return BlockNodeState{
		ReleaseInfo: HelmReleaseInfo{
			Status: release.StatusUnknown,
		},
	}
}
