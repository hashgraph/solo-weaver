// SPDX-License-Identifier: Apache-2.0

// Package clusterupgrade turns the live shape of a cluster into the ordered
// list of upgrade hops that takes it to its target. The plan is never stored:
// it is recomputed from the shape on every call, so a run that stops halfway
// resumes from wherever the cluster is.
package clusterupgrade

type HopKind string

const (
	// KindStructural replaces a chart the catalog no longer manages under its
	// release name. It runs before the version ladder.
	KindStructural HopKind = "structural"
	KindCilium     HopKind = "cilium"
	KindKubernetes HopKind = "kubernetes"
	KindCharts     HopKind = "charts"
)

type HopStep string

const (
	StepPatch HopStep = "patch"
	StepMinor HopStep = "minor"
	// StepResume finishes a Kubernetes hop that moved the control plane but
	// not the kubelet. With From == To only the hop's cordon is left to lift.
	StepResume HopStep = "resume"
	// StepReplace swaps a chart for another chart under the same release.
	StepReplace HopStep = "replace"
	// StepMigrate moves a chart across a major that changes its CRD API.
	StepMigrate HopStep = "migrate"
	// StepCoupled bumps the charts the next Kubernetes minor needs.
	StepCoupled HopStep = "coupled"
	// StepRefresh moves every remaining chart to its catalog default.
	StepRefresh HopStep = "refresh"
)

// Hop is one step of a plan. Component is "kubernetes", "cilium" or a chart
// name; it is empty for a charts hop, whose versions are in Charts. Kubernetes
// is set on a coupled charts hop: the minor that needs the bumps.
type Hop struct {
	Kind       HopKind     `json:"kind"`
	Step       HopStep     `json:"step"`
	Component  string      `json:"component,omitempty"`
	From       string      `json:"from,omitempty"`
	To         string      `json:"to,omitempty"`
	Kubernetes string      `json:"kubernetes,omitempty"`
	Charts     []ChartBump `json:"charts,omitempty"`
}

type ChartBump struct {
	Chart string `json:"chart"`
	From  string `json:"from"`
	To    string `json:"to"`
}

type Target struct {
	Kubernetes string `json:"kubernetes"`
	Cilium     string `json:"cilium,omitempty"`
}

type BlockerCode string

const (
	BlockerNotObserved         BlockerCode = "not-observed"
	BlockerMultipleNodes       BlockerCode = "multiple-nodes"
	BlockerKubernetesUnknown   BlockerCode = "kubernetes-unknown"
	BlockerKubernetesNotLadder BlockerCode = "kubernetes-not-in-ladder"
	BlockerKubeletSkew         BlockerCode = "kubelet-skew"
	BlockerCiliumUnknown       BlockerCode = "cilium-unknown"
	BlockerCiliumMismatch      BlockerCode = "cilium-mismatch"
	BlockerCiliumNotLadder     BlockerCode = "cilium-not-in-ladder"
	BlockerUnsupportedPairing  BlockerCode = "unsupported-pairing"
	BlockerChartUnknown        BlockerCode = "chart-unknown"
	BlockerNoMigration         BlockerCode = "no-migration"
	BlockerReleaseNotDeployed  BlockerCode = "release-not-deployed"
)

// Blocker is a reason the cluster cannot be planned. It is data, not an
// error, so a caller can show every blocker at once.
type Blocker struct {
	Code      BlockerCode `json:"code"`
	Component string      `json:"component,omitempty"`
	Detail    string      `json:"detail"`
}

// Plan is the ordered hops to Target. A plan with blockers has no hops.
type Plan struct {
	Target   Target    `json:"target"`
	Hops     []Hop     `json:"hops"`
	Blockers []Blocker `json:"blockers,omitempty"`
}

type Options struct {
	// To bounds the Kubernetes target: a minor such as "1.35" means its rung,
	// a version such as "1.35.10" must be that rung. Empty means the default.
	To string
}
