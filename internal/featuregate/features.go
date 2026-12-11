// SPDX-License-Identifier: Apache-2.0

// Package featuregate is solo-provisioner's thin adapter over
// github.com/automa-saga/gatekit. It owns the concrete feature catalog, the
// activation-version axis, and the wiring of the operator-facing opt-ins
// (--experimental, SOLO_PROVISIONER_ENABLE_<FEATURE>) into gatekit's gate.
//
// SPIKE (epic #1275): this is Layer 1 only — a version-keyed + maturity gate.
// There is no finalize, no state-backed activation axis, and no migration
// gating here yet; those are Layer 2 and remain the epic's later tickets. The
// VersionSource is a constant for now (see CurrentActivationVersion).
package featuregate

import gatekit "github.com/automa-saga/gatekit"

// Feature constants. A feature names a gated *behavior*, namespaced by the command
// area it lives under — not a command itself. A stable (GA) capability has no entry:
// nothing branches on it, so there is nothing to gate.
const (
	// ConsensusNodeOperatorManaged gates consensus-node lifecycle via solo-operator
	// against the legacy path.
	ConsensusNodeOperatorManaged gatekit.Feature = "ConsensusNodeOperatorManaged"

	// KubeClusterUpgrade gates the Kubernetes cluster upgrade ladder
	// (`kube cluster upgrade`), still experimental.
	KubeClusterUpgrade gatekit.Feature = "KubeClusterUpgrade"

	// BlockNodeOperatorManaged gates block-node lifecycle via solo-operator (HelmCapsule)
	// against the direct-Helm path, which stays the default.
	BlockNodeOperatorManaged gatekit.Feature = "BlockNodeOperatorManaged"

	// Not yet in main — uncommented by their implementing PR (see registry.go):
	//   ConsensusNodeMigrationSoak (`consensus migration soak` watcher).
	//   SelfUpgrade (paired CLI/daemon self-upgrade, #500).
	// ConsensusNodeMigrationSoak gatekit.Feature = "ConsensusNodeMigrationSoak"
	// SelfUpgrade                gatekit.Feature = "SelfUpgrade"
)

// MaturityOf returns the maturity of the spec in force at CurrentActivationVersion — the
// last spec with ActiveFrom <= current, the same rule gatekit resolves Enabled by — or
// empty if the feature is not in the catalog. A feature whose specs are all in the future
// is reported Alpha (dormant), so its command stays hidden and refused until it activates.
// It is static (registry-derived), so labelling can read it without building a gate.
func MaturityOf(f gatekit.Feature) gatekit.Maturity {
	return maturityIn(Catalog(), f, CurrentActivationVersion)
}

func maturityIn(reg gatekit.Registry, f gatekit.Feature, v gatekit.Activation) gatekit.Maturity {
	def, ok := reg[f]
	if !ok || len(def.Specs) == 0 {
		return ""
	}
	m := gatekit.Alpha // nothing active yet
	for _, s := range def.Specs {
		if s.ActiveFrom <= v {
			m = s.Maturity
		}
	}
	return m
}

// CurrentActivationVersion is the activation version in force for this binary —
// the cursor that decides which specs are live. Everything with
// ActiveFrom <= this value and a default-on, opted-in spec resolves on.
//
// It is a coordination counter, not a roadmap: today it is 1 (the GA floor), and
// alpha dev gates live here too rather than at a future version, because solo does
// not need rolling-upgrade coordinated activation (see docs/dev/feature-gates.md).
// It advances only for a compatibility change that cannot safely coexist with its
// off state across a rolling upgrade.
//
// SPIKE: this is a constant. Layer 2 replaces it with a state-backed,
// finalize-advanced VersionSource (RSL effective-value layer).
const CurrentActivationVersion gatekit.Activation = 1

// SupportWindow is the support window W for the activation axis: how many prior
// activation versions this binary still supports in addition to the max
// (gatekit WithSupportWindow; see docs/dev/feature-gates.md). It is the single
// source of truth for W — the gate (New) and the registry lints (Lint, Baseline)
// MUST use the same value, or the lints check a different window than the gate
// enforces. W=1 is the strict N/N+1 window.
const SupportWindow = 1
