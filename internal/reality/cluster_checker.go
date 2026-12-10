// SPDX-License-Identifier: Apache-2.0

package reality

import (
	"context"
	"errors"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/internal/cilium"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/state"
	helm2 "github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/software"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/release"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CiliumReleaseKey is the ClusterState.Releases key of the Cilium agent.
const CiliumReleaseKey = software.CiliumComponentName

// clusterChartsRecordedElsewhere are catalog charts ClusterState.Releases
// leaves out.
var clusterChartsRecordedElsewhere = []string{
	"teleport-cluster-agent", // recorded in TeleportState.ClusterAgent
	"solo-operator",          // not recorded in any state file yet
}

// ManagedRelease identifies one Helm release recorded in ClusterState.Releases.
type ManagedRelease struct {
	Key       string
	Release   string
	Namespace string
	Chart     string // the chart's name, as Helm reports it
	ChartRef  string // the catalog chart reference, e.g. metallb/metallb
}

// NodeInfo is what a node reports it runs.
type NodeInfo struct {
	Name                    string
	KubeletVersion          string
	ContainerRuntimeVersion string
	// UpgradeCordoned is set when the node carries the upgrade's cordon mark.
	UpgradeCordoned bool
}

// ClusterReader reads the live cluster facts recorded beside the Helm releases.
type ClusterReader interface {
	Nodes(ctx context.Context) ([]NodeInfo, error)
	// CiliumAgentVersion returns false when the agent DaemonSet does not exist.
	CiliumAgentVersion(ctx context.Context) (string, bool, error)
}

// clusterChecker probes the Kubernetes cluster and returns a ClusterState.
// It depends only on a ClusterProbe, a Helm factory and a ClusterReader
// factory (all injectable) and retrieveClusterInfo.
type clusterChecker struct {
	sm        state.Manager
	newHelm   func() (HelmManager, error)
	newReader func() (ClusterReader, error)
	probe     ClusterProbe
}

// retrieveClusterInfo is a package var so tests can read a cluster without a
// live API server.
var retrieveClusterInfo = kube.RetrieveClusterInfo

// NewClusterChecker constructs a clusterChecker. NewCheckers passes the
// production factories and probe; in tests pass fakes.
func NewClusterChecker(
	sm state.Manager,
	newHelm func() (HelmManager, error),
	newReader func() (ClusterReader, error),
	probe ClusterProbe,
) (Checker[state.ClusterState], error) {
	return &clusterChecker{sm: sm, newHelm: newHelm, newReader: newReader, probe: probe}, nil
}

// NewLiveClusterChecker is the cluster checker with the production clients and
// cluster probe, for a command that records the cluster without the full set
// of checkers.
func NewLiveClusterChecker(sm state.Manager) Checker[state.ClusterState] {
	return &clusterChecker{
		sm:        sm,
		newHelm:   func() (HelmManager, error) { return helm2.NewManager() },
		newReader: newKubeClusterReader,
		probe:     probeCluster,
	}
}

// RefreshState returns the live cluster when it can read all of it: the
// cluster info, the managed chart releases, the node and the Cilium agent.
// Otherwise it returns the recorded cluster unchanged, so every writer that
// commits the result keeps the record instead of saving the cluster as gone.
// The recorded cluster is marked Unobserved when a kubeconfig exists, since
// the cluster may still be there; with no kubeconfig there is no cluster to
// read. A cluster it cannot read is never an error: a returned error is an
// internal fault.
func (c *clusterChecker) RefreshState(ctx context.Context) (state.ClusterState, error) {
	r := c.probe()
	if !r.Observed() {
		if r.Configured() {
			logx.As().Warn().Msg("Kubernetes API server did not respond; keeping the recorded cluster")
		} else {
			logx.As().Debug().Msg("No kubeconfig on this host; keeping the recorded cluster")
		}
		return c.recorded(r.Configured())
	}

	releases, err := c.listReleases()
	if err != nil {
		logx.As().Warn().Err(err).Msg("Failed to read the cluster chart releases; keeping the recorded cluster")
		return c.recorded(true)
	}

	clusterInfo, err := retrieveClusterInfo()
	if err != nil {
		logx.As().Warn().Err(err).Msg("Failed to retrieve cluster info; keeping the recorded cluster")
		return c.recorded(true)
	}

	cs := state.NewClusterState()
	cs.Releases = releases
	cs.Initialize(clusterInfo)

	if err := c.readCluster(ctx, &cs); err != nil {
		logx.As().Warn().Err(err).Msg("Failed to read the cluster nodes or the Cilium agent; keeping the recorded cluster")
		return c.recorded(true)
	}

	logx.As().Debug().Any("clusterState", cs).Msg("Refreshed cluster state")

	return cs, nil
}

// recorded returns a copy of the recorded cluster, marked unobserved as told.
func (c *clusterChecker) recorded(unobserved bool) (state.ClusterState, error) {
	persisted := c.sm.State().ClusterState
	cs, err := persisted.Clone()
	if err != nil {
		return state.ClusterState{}, err
	}
	cs.Unobserved = unobserved
	return *cs, nil
}

// readCluster sets the node and Cilium agent facts of cs. It reads both and
// returns every failure, so the log names each read that failed. A cluster
// reporting no nodes counts as a failed read: a working cluster has one. On an
// error it leaves each fact it could not read as it was.
func (c *clusterChecker) readCluster(ctx context.Context, cs *state.ClusterState) error {
	r, err := c.newReader()
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create kube client")
	}

	var errs []error

	nodes, err := r.Nodes(ctx)
	switch {
	case err != nil:
		errs = append(errs, errorx.IllegalState.Wrap(err, "failed to read the nodes"))
	case len(nodes) == 0:
		errs = append(errs, errorx.IllegalState.New("the cluster reports no nodes"))
	default:
		node := hostNode(nodes)
		cs.KubeletVersion = strings.TrimPrefix(node.KubeletVersion, "v")
		cs.ContainerRuntimeVersion = node.ContainerRuntimeVersion
		cs.NodeCount = len(nodes)
		cs.UpgradeCordoned = node.UpgradeCordoned
	}

	agent, found, err := r.CiliumAgentVersion(ctx)
	if err != nil {
		errs = append(errs, errorx.IllegalState.Wrap(err, "failed to read the Cilium agent"))
	} else {
		cs.CiliumAgentVersion = ""
		if found {
			cs.CiliumAgentVersion = agent
		}
	}

	return errors.Join(errs...)
}

// hostNode returns the node named after this host, or the first node: the
// provisioner creates single-node clusters, so the choice only matters when
// someone joined more nodes by hand. nodes must not be empty.
func hostNode(nodes []NodeInfo) NodeInfo {
	host, err := os.Hostname()
	if err == nil {
		for _, n := range nodes {
			if n.Name == host {
				return n
			}
		}
	}
	logx.As().Debug().Str("host", host).Str("node", nodes[0].Name).Int("nodes", len(nodes)).
		Msg("No node is named after this host; recording the first node")
	return nodes[0]
}

// listReleases reads the release of every managed chart from Helm. A chart
// with no release gets no key. A release in any state is recorded with its
// status, so a failed or pending one stays visible to the upgrade resolver.
func (c *clusterChecker) listReleases() (map[string]state.HelmReleaseInfo, error) {
	managed, err := ManagedReleases()
	if err != nil {
		return nil, err
	}

	hm, err := c.newHelm()
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to create helm manager")
	}

	all, err := hm.ListAll()
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to list helm releases")
	}

	out := map[string]state.HelmReleaseInfo{}
	for _, m := range managed {
		if rel := findRelease(all, m); rel != nil {
			out[m.Key] = releaseInfo(rel, m)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ManagedReleases lists the releases ClusterState.Releases records: every
// catalog chart not recorded elsewhere, the Cilium agent included.
func ManagedReleases() ([]ManagedRelease, error) {
	catalog, err := software.LoadInfrastructureCatalog()
	if err != nil {
		return nil, err
	}

	var out []ManagedRelease
	for _, ch := range catalog.Cluster {
		if slices.Contains(clusterChartsRecordedElsewhere, ch.Name) {
			continue
		}
		out = append(out, ManagedRelease{Key: ch.Name, Release: ch.Release, Namespace: ch.Namespace, Chart: path.Base(ch.Chart), ChartRef: ch.Chart})
	}
	return out, nil
}

// findRelease returns m's release in its catalog namespace. Failing that, it
// returns the only release with m's name and chart in any namespace, because
// some charts can be installed elsewhere (eso operator install --namespace).
// It returns nil when there is none, or more than one elsewhere.
func findRelease(releases []*release.Release, m ManagedRelease) *release.Release {
	var elsewhere []*release.Release
	for _, rel := range releases {
		if rel == nil || rel.Info == nil || rel.Name != m.Release {
			continue
		}
		if rel.Namespace == m.Namespace {
			return rel
		}
		if rel.Chart != nil && rel.Chart.Metadata != nil && rel.Chart.Metadata.Name == m.Chart {
			elsewhere = append(elsewhere, rel)
		}
	}
	if len(elsewhere) == 1 {
		return elsewhere[0]
	}
	return nil
}

// releaseInfo records rel. Helm does not keep the chart reference, so it comes
// from the catalog, and only when rel runs the catalog's chart: a release of
// another chart under the same name (the Bitnami node-exporter) must not look
// like the catalog's.
func releaseInfo(rel *release.Release, m ManagedRelease) state.HelmReleaseInfo {
	info := state.HelmReleaseInfo{
		Name:          rel.Name,
		Namespace:     rel.Namespace,
		Status:        rel.Info.Status,
		FirstDeployed: rel.Info.FirstDeployed,
		LastDeployed:  rel.Info.LastDeployed,
		DeletedAt:     rel.Info.Deleted,
	}
	if rel.Chart != nil && rel.Chart.Metadata != nil {
		info.ChartName = rel.Chart.Metadata.Name
		info.ChartVersion = rel.Chart.Metadata.Version
		info.AppVersion = rel.Chart.Metadata.AppVersion
	}
	if info.ChartName == m.Chart {
		info.ChartRef = m.ChartRef
	}
	return info
}

// kubeClusterReader is the production ClusterReader.
type kubeClusterReader struct{ kc *kube.Client }

func newKubeClusterReader() (ClusterReader, error) {
	kc, err := kube.NewClient()
	if err != nil {
		return nil, err
	}
	return kubeClusterReader{kc: kc}, nil
}

func (r kubeClusterReader) Nodes(ctx context.Context) ([]NodeInfo, error) {
	list, err := r.kc.List(ctx, kube.KindNode, "", kube.WaitOptions{})
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to list nodes")
	}
	nodes := make([]NodeInfo, 0, len(list.Items))
	for _, item := range list.Items {
		n, err := nodeInfoOf(item)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// nodeInfoOf reads what a Node object reports. Only the upgrade's own mark
// counts as its cordon; a cordon without it is the operator's.
func nodeInfoOf(item unstructured.Unstructured) (NodeInfo, error) {
	kubelet, err := nodeInfoField(item.Object, "kubeletVersion")
	if err != nil {
		return NodeInfo{}, errorx.IllegalFormat.Wrap(err, "node %s", item.GetName())
	}
	runtime, err := nodeInfoField(item.Object, "containerRuntimeVersion")
	if err != nil {
		return NodeInfo{}, errorx.IllegalFormat.Wrap(err, "node %s", item.GetName())
	}
	return NodeInfo{
		Name:                    item.GetName(),
		KubeletVersion:          kubelet,
		ContainerRuntimeVersion: runtime,
		UpgradeCordoned:         item.GetAnnotations()[kube.UpgradeCordonAnnotation] == "true",
	}, nil
}

// nodeInfoField reads status.nodeInfo.<field>, failing when it is missing or
// empty so the caller keeps the recorded value.
func nodeInfoField(obj map[string]any, field string) (string, error) {
	v, found, err := unstructured.NestedString(obj, "status", "nodeInfo", field)
	if err != nil {
		return "", err
	}
	if !found || v == "" {
		return "", errorx.IllegalFormat.New("status.nodeInfo.%s is not set", field)
	}
	return v, nil
}

func (r kubeClusterReader) CiliumAgentVersion(ctx context.Context) (string, bool, error) {
	return cilium.FindAgentVersion(ctx, r.kc.Dyn)
}
