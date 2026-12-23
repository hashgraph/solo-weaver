// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli/values"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

const (
	// kindDiagnoseLimit caps the pods and events a failure report prints.
	kindDiagnoseLimit = 20
	// kindLogLines is how much of a restarted container's last log a failure
	// report prints.
	kindLogLines int64 = 20
	// kindMinWait is the least each readiness wait gets after Helm used most
	// of the step's timeout, so a check never times out without one look.
	kindMinWait = 5 * time.Second
)

// clusterOps installs charts with the Helm SDK and reads and cleans the
// cluster through the kube client.
type clusterOps struct {
	hm helm.Manager
	kc *kube.Client
	cs kubernetes.Interface // container logs, which the dynamic client cannot read
}

// newClusterOps connects to the cluster at kubeconfig.
func newClusterOps(kubeconfig string) (chartOps, error) {
	hm, err := helm.NewManager(helm.WithKubeconfig(kubeconfig))
	if err != nil {
		return nil, err
	}
	kc, err := kube.NewClient(kube.WithKubeconfig(kubeconfig))
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "load kubeconfig %s", kubeconfig)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "create a Kubernetes client")
	}
	return clusterOps{hm: hm, kc: kc, cs: cs}, nil
}

// install and upgrade give Helm's wait and waitReady one shared timeout, so
// a broken chart costs one timeout per step and the job's own limit is not
// hit before the summary prints.
func (c clusterOps) install(meta software.ChartMetadata, version, path string, opts *values.Options, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if _, err := c.hm.InstallChart(context.Background(), meta.Release, path, version, meta.Namespace, helm.InstallChartOptions{
		ValueOpts: opts, Wait: true, Timeout: timeout, CreateNamespace: true,
	}); err != nil {
		return err
	}
	return c.waitReady(meta.Namespace, deadline)
}

func (c clusterOps) upgrade(meta software.ChartMetadata, version, path string, opts *values.Options, reuse bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if _, err := c.hm.UpgradeChart(context.Background(), meta.Release, path, version, meta.Namespace, helm.UpgradeChartOptions{
		ValueOpts: opts, Wait: true, Timeout: timeout, ReuseValues: reuse,
	}); err != nil {
		return err
	}
	return c.waitReady(meta.Namespace, deadline)
}

// waitReady waits, until deadline, for every node to be Ready and every pod
// in namespace to be ready or finished. Helm's wait is not enough: it counts
// a DaemonSet as ready once desired minus maxUnavailable pods are, which on
// one node is none, so a crashing Cilium agent passes it.
func (c clusterOps) waitReady(namespace string, deadline time.Time) error {
	ctx := context.Background()
	left := func() time.Duration { return max(time.Until(deadline), kindMinWait) }
	if err := c.kc.WaitForResources(ctx, kube.KindNode, "", nodeReady, left(), kube.WaitOptions{}); err != nil {
		return errorx.Decorate(err, "the node is not Ready")
	}
	workloads := 0
	for _, kind := range []kube.ResourceKind{kube.KindDeployment, kube.KindDaemonSet, kube.KindStatefulSet} {
		list, err := c.kc.List(ctx, kind, namespace, kube.WaitOptions{})
		if err != nil {
			return errorx.ExternalError.Wrap(err, "list %s in %s", kind, namespace)
		}
		workloads += len(list.Items)
	}
	// A namespace with no workload, such as a CRD chart's, has no pods to wait for.
	if workloads == 0 {
		return nil
	}
	if err := c.kc.WaitForResources(ctx, kube.KindPod, namespace, podReadyOrDone, left(), kube.WaitOptions{}); err != nil {
		return errorx.Decorate(err, "pods in %s are not ready", namespace)
	}
	return nil
}

// nodeReady is a kube.CheckFunc for a node whose Ready condition is True.
func nodeReady(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := kube.IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return m["status"] == "True", nil
		}
	}
	return false, nil
}

// podReadyOrDone reports whether a pod no longer holds up the wait. A pod
// being deleted, such as the old pod of a rollout, is waited out: since
// Kubernetes 1.27 it can show phase Failed on its way out. A pod that ran to
// completion counts as done. Any other Failed pod, such as an evicted pod or
// a failed Job attempt, is left out: its controller makes a replacement,
// which is waited for. kube.IsPodReady would stop the wait on it instead.
func podReadyOrDone(obj *unstructured.Unstructured, err error) (bool, error) {
	if ok, err := kube.IsPresent(obj, err); !ok || err != nil {
		return ok, err
	}
	if obj.GetDeletionTimestamp() != nil {
		return false, nil
	}
	switch phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase"); phase {
	case "Succeeded", "Failed":
		return true, nil
	}
	return kube.IsPodReady(obj, nil)
}

// uninstall removes the release if there is one: a case whose pull or values
// failed never created it.
func (c clusterOps) uninstall(meta software.ChartMetadata) error {
	if _, err := c.hm.GetRelease(meta.Release, meta.Namespace); err != nil {
		if errorx.IsOfType(err, helm.ErrNotFound) {
			return nil
		}
		return err
	}
	return c.hm.UninstallChart(meta.Release, meta.Namespace)
}

func (c clusterOps) snapshot() (clusterSnapshot, error) {
	crds, err := c.names(kube.KindCRD)
	if err != nil {
		return clusterSnapshot{}, err
	}
	namespaces, err := c.names(kube.KindNamespace)
	if err != nil {
		return clusterSnapshot{}, err
	}
	return clusterSnapshot{crds: crds, namespaces: namespaces}, nil
}

// cleanup deletes the CRDs first, so their custom resources go before the
// namespaces that hold them.
func (c clusterOps) cleanup(before clusterSnapshot, timeout time.Duration) error {
	for _, step := range []struct {
		kind       kube.ResourceKind
		apiVersion string
		existed    map[string]bool
	}{
		{kube.KindCRD, "apiextensions.k8s.io/v1", before.crds},
		{kube.KindNamespace, "v1", before.namespaces},
	} {
		now, err := c.names(step.kind)
		if err != nil {
			return err
		}
		for _, name := range sortedKeys(now) {
			if step.existed[name] {
				continue
			}
			if _, err := c.kc.DeleteResource(context.Background(), step.apiVersion, step.kind.String(), "", name); err != nil {
				return err
			}
			opts := kube.WaitOptions{FieldSelector: "metadata.name=" + name}
			if err := c.kc.WaitForResourcesDeletion(context.Background(), step.kind, "", timeout, opts); err != nil {
				return errorx.Decorate(err, "%s %s", step.kind, name)
			}
		}
	}
	return nil
}

func (c clusterOps) names(kind kube.ResourceKind) (map[string]bool, error) {
	list, err := c.kc.List(context.Background(), kind, "", kube.WaitOptions{})
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "list %s", kind)
	}
	out := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		out[item.GetName()] = true
	}
	return out, nil
}

// diagnose lists the pods in namespace that are not running and ready, and
// the namespace's warning events.
func (c clusterOps) diagnose(namespace string) []string {
	var out []string
	pods, err := c.kc.List(context.Background(), kube.KindPod, namespace, kube.WaitOptions{})
	if err != nil {
		out = append(out, fmt.Sprintf("list pods in %s: %v", namespace, err))
	} else {
		for _, p := range pods.Items {
			if line, bad := podProblem(p); bad && len(out) < kindDiagnoseLimit {
				out = append(out, line)
			}
		}
		for _, p := range pods.Items {
			for _, container := range restartedContainers(p) {
				out = append(out, c.lastLog(namespace, p.GetName(), container)...)
			}
		}
	}
	events, err := c.kc.List(context.Background(), kube.KindEvent, namespace, kube.WaitOptions{FieldSelector: "type=Warning"})
	if err != nil {
		return append(out, fmt.Sprintf("list warning events in %s: %v", namespace, err))
	}
	items := events.Items
	if len(items) > kindDiagnoseLimit {
		items = items[len(items)-kindDiagnoseLimit:]
	}
	for _, e := range items {
		kind, _, _ := unstructured.NestedString(e.Object, "involvedObject", "kind")
		name, _, _ := unstructured.NestedString(e.Object, "involvedObject", "name")
		reason, _, _ := unstructured.NestedString(e.Object, "reason")
		msg, _, _ := unstructured.NestedString(e.Object, "message")
		out = append(out, fmt.Sprintf("event %s/%s: %s: %s", kind, name, reason, msg))
	}
	return out
}

// restartedContainers names the containers of p that have restarted, whose
// previous log says why.
func restartedContainers(p unstructured.Unstructured) []string {
	statuses, _, _ := unstructured.NestedSlice(p.Object, "status", "containerStatuses")
	var out []string
	for _, s := range statuses {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if n, _, _ := unstructured.NestedInt64(m, "restartCount"); n > 0 {
			name, _, _ := unstructured.NestedString(m, "name")
			out = append(out, name)
		}
	}
	return out
}

// lastLog returns the end of a restarted container's previous log, one line
// per log line.
func (c clusterOps) lastLog(namespace, pod, container string) []string {
	subject := fmt.Sprintf("log %s/%s", pod, container)
	tail := kindLogLines
	raw, err := c.cs.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container, Previous: true, TailLines: &tail,
	}).DoRaw(context.Background())
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", subject, err)}
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		out = append(out, subject+": "+line)
	}
	return out
}

// podProblem describes a pod that is not Succeeded, or not Running with every
// container ready.
func podProblem(p unstructured.Unstructured) (string, bool) {
	phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
	if phase == "Succeeded" {
		return "", false
	}
	statuses, _, _ := unstructured.NestedSlice(p.Object, "status", "containerStatuses")
	var waiting []string
	allReady := len(statuses) > 0
	for _, s := range statuses {
		m, ok := s.(map[string]any)
		if !ok {
			allReady = false
			continue
		}
		if ready, _, _ := unstructured.NestedBool(m, "ready"); !ready {
			allReady = false
		}
		if reason, ok, _ := unstructured.NestedString(m, "state", "waiting", "reason"); ok {
			name, _, _ := unstructured.NestedString(m, "name")
			waiting = append(waiting, name+" "+reason)
		}
	}
	if phase == "Running" && allReady {
		return "", false
	}
	line := fmt.Sprintf("pod %s: %s", p.GetName(), phase)
	if len(waiting) > 0 {
		line += fmt.Sprintf(" (waiting: %v)", waiting)
	}
	return line, true
}

// ciliumCLIValues are what `cilium install` and `cilium upgrade` add on a
// weaver host (cilium-cli install/helm.go). The chart's own default of two
// operators deadlocks an upgrade on one node: the new operator pod cannot
// get the old one's host port.
var ciliumCLIValues = []string{"operator.replicas=1"}

// writeCiliumValues renders weaver's Cilium values for an API server at host
// into workdir. An empty sandbox dir gives the kind node's standard CNI paths.
func writeCiliumValues(workdir, host string) (*values.Options, error) {
	rendered, err := software.RenderCiliumConfig(host, "")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(workdir, host+"-cilium-values.yaml")
	if err := os.WriteFile(path, []byte(rendered), 0o600); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "write %s", path)
	}
	return &values.Options{ValueFiles: []string{path}, Values: ciliumCLIValues}, nil
}
