// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/proxy"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
	sysos "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// StartNodeServicesHint tells an operator how to start cri-o and the kubelet.
const StartNodeServicesHint = "Start cri-o and the kubelet: sudo systemctl start crio kubelet"

const checkNodeServicesHint = "Check cri-o and the kubelet: sudo systemctl status crio kubelet"

// uncordonHint tells an operator how to lift the upgrade cordon on node.
func uncordonHint(node string) string {
	return "Uncordon the node by hand: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon " + node
}

// IDs of the hop's steps that change the node.
const (
	stepCordonNode   = "cordon-node"
	stepStopServices = "stop-node-services"
	stepUncordonNode = "uncordon-node"
)

// controlPlaneComponents run at the Kubernetes version; etcd has its own.
var controlPlaneComponents = []string{"kube-apiserver", "kube-controller-manager", "kube-scheduler"}

// Seams so tests run without a cluster, systemd or kubeadm.
var (
	readKubeHealth     = defaultReadKubeHealth
	setNodeCordon      = defaultSetNodeCordon
	stopService        = sysos.StopService
	startService       = sysos.StartService
	queueStart         = sysos.StartServiceNoBlock
	serviceActiveState = sysos.ServiceActiveState
	restartService     = sysos.RestartService
	daemonReload       = sysos.DaemonReload
	moveCrioAside      = software.MoveCrioReleaseAside
	installRegistries  = proxy.InstallRegistriesConf
	hostname           = os.Hostname
	kubeHealthTimeout  = 5 * time.Minute
	kubeStartTimeout   = 2 * time.Minute
	// A new cri-o minor removes every pod as it starts; 7.5 minutes was seen
	// on a small test VM.
	kubeCrioStartTimeout     = 15 * time.Minute
	kubeRecoverCordonTimeout = 10 * time.Minute
	// One read of the cluster: readKubeHealth gives the API server 10s.
	kubeRecoverQuickTimeout = 15 * time.Second
	// A patch the API server keeps rejecting is not retried for the whole limit.
	kubeUncordonAttempts = 3
	kubePollInterval     = 5 * time.Second
	kubeProgressInterval = 30 * time.Second
	kubeHopInstallers    = defaultKubeHopInstallers
	containerRegistryOf  = func() string { return config.Get().Proxy.ContainerRegistryProxy }
)

// kubeHopArtifact is one host artifact the hop moves. recordKey is its key in
// the recorded software state.
type kubeHopArtifact struct {
	name      string
	recordKey string
	version   string
	archived  bool
	provider  func(opts ...software.InstallerOption) (software.Software, error)
}

func defaultKubeHopInstallers(kube, crio string) []kubeHopArtifact {
	return []kubeHopArtifact{
		{software.KubeadmBinaryName, software.KubeadmBinaryName, kube, false, software.NewKubeadmInstaller},
		{software.CrioArtifactName, software.CrioBinaryName, crio, true, software.NewCrioInstaller},
		{software.KubeletBinaryName, software.KubeletBinaryName, kube, false, software.NewKubeletInstaller},
		{software.KubectlBinaryName, software.KubectlBinaryName, kube, false, software.NewKubectlInstaller},
	}
}

// KubernetesHostArtifact is a host artifact a Kubernetes hop moves: its
// catalog name and its key in the recorded software state.
type KubernetesHostArtifact struct {
	Name, RecordKey string
}

// KubernetesHostArtifacts are the host artifacts a Kubernetes hop moves, so
// what records them follows the hop.
func KubernetesHostArtifacts() []KubernetesHostArtifact {
	all := defaultKubeHopInstallers("", "")
	out := make([]KubernetesHostArtifact, len(all))
	for i, a := range all {
		out[i] = KubernetesHostArtifact{Name: a.name, RecordKey: a.recordKey}
	}
	return out
}

// kubeHop holds what the steps of one Kubernetes hop share.
type kubeHop struct {
	from, to, crio string
	newClient      kube.ClientProviderFromContext
	artifacts      []kubeHopArtifact
}

func (h *kubeHop) artifact(name string) kubeHopArtifact {
	for _, a := range h.artifacts {
		if a.name == name {
			return a
		}
	}
	panic("unknown hop artifact " + name)
}

// KubernetesHopSteps move a single-node kubeadm cluster from one Kubernetes
// version to the next, with cri-o on the target minor: check health, download
// everything, upgrade kubeadm and run `kubeadm upgrade apply`, cordon, swap
// cri-o, the kubelet and kubectl, wait for health, uncordon. Each step checks
// the live state first, so a re-run finishes a hop that stopped part way and
// a done hop changes nothing. A resume hop is the same steps: the control plane
// is already at the target, so the apply skips.
func KubernetesHopSteps(from, to, crio string, newClient kube.ClientProviderFromContext) []automa.Builder {
	h := &kubeHop{from: from, to: to, crio: crio, newClient: newClient, artifacts: kubeHopInstallers(to, crio)}
	return []automa.Builder{
		h.checkHealthyBefore(),
		h.download(),
		h.upgradeArtifact(software.KubeadmBinaryName),
		h.apply(),
		h.cordon(),
		h.stopNodeServices(),
		h.upgradeArtifact(software.CrioArtifactName),
		h.upgradeArtifact(software.KubeletBinaryName),
		h.upgradeArtifact(software.KubectlBinaryName),
		h.startNodeServices(),
		h.waitHealthy(),
		h.uncordon(),
	}
}

// RecoverKubernetesHop is run when a hop fails: it puts back a configured
// pull-through cache's registries.conf, has systemd start cri-o and the
// kubelet, and lifts the hop's cordon, so the node keeps running what it has.
// The starts are queued, not waited for: a new cri-o minor can take many
// minutes to start, systemd finishes the starts even if the CLI exits, and
// crio.service orders itself before the kubelet, so the kubelet starts once
// cri-o is up. When report shows the hop left the node
// changed, the cordon is lifted on a time limit of its own; otherwise one read
// is enough. Each part is best effort and logged, and it runs even when the
// hop's context was cancelled. It returns hints for what it could not finish,
// or nil. A hop stopped on request before it changed anything is left alone.
func RecoverKubernetesHop(ctx context.Context, newClient kube.ClientProviderFromContext, report *automa.Report) []string {
	if errorx.IsOfType(doctor.DeepestFailureError(report), ErrStoppedBeforeChange) {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	var hints []string
	if reg := containerRegistryOf(); reg != "" {
		if err := installRegistries(reg); err != nil {
			logx.As().Warn().Err(err).Msg("Could not put back the pull-through cache's registries.conf after the failed hop")
		}
	}
	if err := daemonReload(ctx); err != nil {
		logx.As().Warn().Err(err).Msg("Could not reload systemd after the failed hop")
		hints = append(hints, "Reload systemd: sudo systemctl daemon-reload")
	}
	logx.As().Info().Msg("Starting cri-o and the kubelet after the failed hop")
	queued := true
	for _, svc := range []string{software.CrioServiceName, software.KubeletServiceName} {
		if err := queueStart(ctx, svc); err != nil {
			logx.As().Warn().Err(err).Str("service", svc).Msg("Could not start the service after the failed hop")
			queued = false
		}
	}
	if !queued {
		hints = append(hints, StartNodeServicesHint)
	}

	if !hopLeftNodeChanged(report) {
		if _, _, err := liftUpgradeCordon(ctx, newClient, kubeRecoverQuickTimeout); err != nil {
			logx.As().Debug().Err(err).Msg("Could not read the cluster after the failed hop; the hop did not change the node")
		}
		return hints
	}
	node, answered, err := liftUpgradeCordon(ctx, newClient, kubeRecoverCordonTimeout)
	if err == nil {
		return hints
	}
	logx.As().Warn().Err(err).Str("node", node).Msg("Could not lift the upgrade cordon after the failed hop")
	if node == "" {
		if node, err = hostname(); err != nil {
			node = "<node>"
		}
	}
	hints = append(hints, checkNodeServicesHint)
	if answered {
		return append(hints, uncordonHint(node))
	}
	return append(hints, "Once the API server answers, if the node is still cordoned for the upgrade: "+
		"sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon "+node)
}

// hopLeftNodeChanged reports whether the hop got to cordon the node or stop
// its services and did not lift its cordon again.
func hopLeftNodeChanged(report *automa.Report) bool {
	if report == nil {
		return true
	}
	reached, lifted := false, false
	for _, sr := range report.StepReports {
		if sr == nil {
			continue
		}
		switch sr.Id {
		case stepCordonNode, stepStopServices:
			reached = true
		case stepUncordonNode:
			lifted = sr.Status == automa.StatusSuccess || sr.Status == automa.StatusSkipped
		}
	}
	return reached && !lifted
}

// liftUpgradeCordon waits up to timeout for the API server, then lifts the
// hop's cordon if the node carries it. It returns the node's name once read,
// whether the node was ever read, and the last error when it gave up.
func liftUpgradeCordon(ctx context.Context, newClient kube.ClientProviderFromContext, timeout time.Duration) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	lastProgress := start
	var node string
	var answered bool
	rejected := 0
	for {
		err := func() error {
			k, err := newClient(ctx)
			if err != nil {
				return err
			}
			health, err := readKubeHealth(ctx, k)
			if err != nil {
				return err
			}
			node, answered = health.Node, true
			if !health.OurCordon {
				return nil
			}
			if err := setNodeCordon(ctx, k, node, false); err != nil {
				rejected++
				return err
			}
			logx.As().Info().Str("node", node).Msg("Lifted the upgrade cordon after the failed hop")
			return nil
		}()
		if err == nil {
			return node, answered, nil
		}
		if rejected >= kubeUncordonAttempts {
			return node, answered, err
		}
		logx.As().Debug().Err(err).Msg("The cluster is not back yet after the failed hop")
		if time.Since(lastProgress) >= kubeProgressInterval {
			lastProgress = time.Now()
			logx.As().Info().Msgf("Waiting for the API server to lift the upgrade cordon (%s of %s)",
				time.Since(start).Round(time.Second), timeout)
		}
		select {
		case <-ctx.Done():
			return node, answered, errorx.IllegalState.Wrap(err, "the cordon was not lifted within %s", timeout)
		case <-time.After(kubePollInterval):
		}
	}
}

// waitServiceActive waits up to timeout for svc to be active. A unit that ends
// failed or inactive stops the wait; any other state, or a failed read, waits
// on.
func waitServiceActive(parent context.Context, svc string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	start := time.Now()
	lastProgress := start
	var state string
	var err error
	for {
		state, err = serviceActiveState(ctx, svc)
		switch {
		case err == nil && state == "active":
			return nil
		// Until systemd runs the queued job the unit can still show the state
		// before it, so failed and inactive count after one interval.
		case err == nil && (state == "failed" || state == "inactive") && time.Since(start) >= kubePollInterval:
			return errorx.IllegalState.New("%s did not start: it is %s", svc, state)
		}
		if time.Since(lastProgress) >= kubeProgressInterval {
			lastProgress = time.Now()
			logx.As().Info().Msgf("Waiting for %s to start (%s of %s)", svc, time.Since(start).Round(time.Second), timeout)
		}
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return errorx.IllegalState.Wrap(parent.Err(), "stopped waiting for %s to start", svc)
			}
			if err != nil {
				return errorx.IllegalState.Wrap(err, "%s is not active after %s", svc, timeout)
			}
			return errorx.IllegalState.New("%s is not active after %s: it is %s", svc, timeout, state)
		case <-time.After(kubePollInterval):
		}
	}
}

// controlPlaneAt reports whether every control-plane component runs version.
func controlPlaneAt(k kubeHealth, version string) bool {
	for _, c := range controlPlaneComponents {
		if p, ok := k.ControlPlane[c]; !ok || p.Version != version {
			return false
		}
	}
	return true
}

// staticPod is one control-plane pod.
type staticPod struct {
	Version string // from the image tag, without the leading v
	Ready   bool
}

// kubeHealth is what the hop reads from the cluster.
type kubeHealth struct {
	APIServer     string
	Nodes         int
	Node          string
	Ready         bool
	Unschedulable bool
	OurCordon     bool
	Kubelet       string
	Runtime       string // as the node reports it, e.g. cri-o://1.34.15
	ControlPlane  map[string]staticPod
	KubeProxy     bool
}

func (k kubeHealth) common() []string {
	var out []string
	if k.Nodes != 1 {
		out = append(out, fmt.Sprintf("the cluster has %d nodes; upgrades support one", k.Nodes))
	}
	if !k.Ready {
		out = append(out, "the node is not Ready")
	}
	if k.KubeProxy {
		out = append(out, "a kube-proxy DaemonSet exists, but the cluster runs Cilium without kube-proxy")
	}
	if _, ok := k.ControlPlane["etcd"]; !ok {
		out = append(out, "no etcd pod")
	} else if !k.ControlPlane["etcd"].Ready {
		out = append(out, "etcd is not Ready")
	}
	return out
}

// startProblems lists why the cluster cannot start the hop: it must be
// healthy, with the control plane and the kubelet each at the start or the
// target, so a hop that stopped part way can run again.
func (k kubeHealth) startProblems(from, to string) []string {
	out := k.common()
	at := func(v string) bool { return v == from || v == to }
	if !at(k.APIServer) {
		out = append(out, fmt.Sprintf("the API server runs %q, not %s or %s", k.APIServer, from, to))
	}
	if !at(k.Kubelet) {
		out = append(out, fmt.Sprintf("the kubelet runs %q, not %s or %s", k.Kubelet, from, to))
	}
	for _, c := range controlPlaneComponents {
		p, ok := k.ControlPlane[c]
		switch {
		case !ok:
			out = append(out, "no "+c+" pod")
		case !p.Ready:
			out = append(out, c+" is not Ready")
		case !at(p.Version):
			out = append(out, fmt.Sprintf("%s runs %q, not %s or %s", c, p.Version, from, to))
		}
	}
	return out
}

// problems lists why the cluster is not a healthy cluster on kube with cri-o
// at crio.
func (k kubeHealth) problems(kubeVersion, crio string) []string {
	out := k.common()
	if k.APIServer != kubeVersion {
		out = append(out, fmt.Sprintf("the API server runs %q, not %s", k.APIServer, kubeVersion))
	}
	if k.Kubelet != kubeVersion {
		out = append(out, fmt.Sprintf("the kubelet runs %q, not %s", k.Kubelet, kubeVersion))
	}
	if want := "cri-o://" + crio; k.Runtime != want {
		out = append(out, fmt.Sprintf("the runtime is %q, not %s", k.Runtime, want))
	}
	for _, c := range controlPlaneComponents {
		p, ok := k.ControlPlane[c]
		switch {
		case !ok:
			out = append(out, "no "+c+" pod")
		case p.Version != kubeVersion:
			out = append(out, fmt.Sprintf("%s runs %q, not %s", c, p.Version, kubeVersion))
		case !p.Ready:
			out = append(out, c+" is not Ready")
		}
	}
	return out
}

func defaultReadKubeHealth(ctx context.Context, k *kube.Client) (kubeHealth, error) {
	h := kubeHealth{ControlPlane: map[string]staticPod{}}
	v, err := kube.ServerVersion(10 * time.Second)
	if err != nil {
		return h, err
	}
	h.APIServer = strings.TrimPrefix(v, "v")

	nodes, err := k.List(ctx, kube.KindNode, "", kube.WaitOptions{})
	if err != nil {
		return h, errorx.ExternalError.Wrap(err, "failed to list nodes")
	}
	h.Nodes = len(nodes.Items)
	if h.Nodes > 0 {
		n := nodes.Items[0].Object
		h.Node = nodes.Items[0].GetName()
		h.Ready = conditionTrue(n, "Ready")
		h.Unschedulable, _, _ = unstructured.NestedBool(n, "spec", "unschedulable")
		h.OurCordon = nodes.Items[0].GetAnnotations()[kube.UpgradeCordonAnnotation] == "true"
		kubelet, _, _ := unstructured.NestedString(n, "status", "nodeInfo", "kubeletVersion")
		h.Kubelet = strings.TrimPrefix(kubelet, "v")
		h.Runtime, _, _ = unstructured.NestedString(n, "status", "nodeInfo", "containerRuntimeVersion")
	}

	pods, err := k.List(ctx, kube.KindPod, "kube-system", kube.WaitOptions{LabelSelector: "tier=control-plane"})
	if err != nil {
		return h, errorx.ExternalError.Wrap(err, "failed to list the control-plane pods")
	}
	for _, p := range pods.Items {
		component := p.GetLabels()["component"]
		containers, _, _ := unstructured.NestedSlice(p.Object, "spec", "containers")
		var image string
		if len(containers) > 0 {
			if c, ok := containers[0].(map[string]any); ok {
				image, _ = c["image"].(string)
			}
		}
		version := ""
		if i := strings.LastIndex(image, ":"); i >= 0 {
			version = strings.TrimPrefix(image[i+1:], "v")
		}
		h.ControlPlane[component] = staticPod{Version: version, Ready: conditionTrue(p.Object, "Ready")}
	}

	h.KubeProxy, err = k.ResourceExists(ctx, "apps/v1", "DaemonSet", "kube-system", "kube-proxy")
	return h, err
}

func conditionTrue(obj map[string]any, kind string) bool {
	conditions, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if ok && m["type"] == kind {
			return m["status"] == "True"
		}
	}
	return false
}

func defaultSetNodeCordon(ctx context.Context, k *kube.Client, node string, cordon bool) error {
	var unschedulable, mark any
	if cordon {
		unschedulable, mark = true, "true"
	}
	patch, err := json.Marshal(map[string]any{
		"spec":     map[string]any{"unschedulable": unschedulable},
		"metadata": map[string]any{"annotations": map[string]any{kube.UpgradeCordonAnnotation: mark}},
	})
	if err != nil {
		return errorx.InternalError.Wrap(err, "failed to build the cordon patch")
	}
	_, err = k.Dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).
		Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return errorx.ExternalError.Wrap(err, "failed to patch node %s", node)
	}
	return nil
}

func (h *kubeHop) client(ctx context.Context, stp automa.Step) (*kube.Client, *automa.Report) {
	k, err := h.newClient(ctx)
	if err != nil {
		return nil, automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.K8sAPIFailed,
			"Check that the admin kubeconfig works: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes")))
	}
	return k, nil
}

// done reports whether the cluster already runs the target, healthy, with
// every host binary at the target and no cordon of ours left.
func (h *kubeHop) done(ctx context.Context, k *kube.Client) bool {
	health, err := readKubeHealth(ctx, k)
	if err != nil || len(health.problems(h.to, h.crio)) > 0 || health.OurCordon {
		return false
	}
	for _, a := range h.artifacts {
		if at, err := HostBinaryAt(a.name, a.version); err != nil || !at {
			return false
		}
	}
	return true
}

func (h *kubeHop) skipDone(ctx context.Context, stp automa.Step) *automa.Report {
	k, rpt := h.client(ctx, stp)
	if rpt != nil {
		return rpt
	}
	if h.done(ctx, k) {
		return automa.SkippedReport(stp, automa.WithDetail("Kubernetes already runs "+h.to))
	}
	return nil
}

func detail(msg string) func(context.Context, automa.Step) (context.Context, error) {
	return func(ctx context.Context, stp automa.Step) (context.Context, error) {
		if err := notStopped(ctx); err != nil {
			return ctx, err
		}
		notify.As().StepDetail(ctx, stp, msg)
		return ctx, nil
	}
}

// notStopped fails a step's prepare once ctx is cancelled. automa starts the
// next step even then, and after a stop no step may start another change.
func notStopped(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return errx.Decorate(errorx.RejectedOperation.Wrap(ctx.Err(), "not started: the run was stopped"),
		reasons.PreconditionNotMet, "Run the command again to finish the upgrade.")
}

// checkHealthyBefore waits a little for the cluster to be ready to start,
// since a re-run can follow a control plane that has just restarted.
func (h *kubeHop) checkHealthyBefore() automa.Builder {
	return automa.NewStepBuilder().WithId("check-kubernetes-healthy").
		WithPrepare(detail("checking the cluster before the upgrade...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if err := noHopCommandRunning(); err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			if done, _ := boundedCheck(ctx, func(ctx context.Context) (bool, error) { return h.done(ctx, k), nil }); done {
				return automa.SkippedReport(stp, automa.WithDetail("Kubernetes already runs "+h.to))
			}
			var last error
			outcome, err := waitUntil(ctx, stp, waitSpec{
				what: "the cluster to be ready", timeout: kubeStartTimeout, interval: kubePollInterval, beforeChange: true,
			}, func(ctx context.Context) (string, error) {
				health, err := readKubeHealth(ctx, k)
				if err != nil {
					// Only a 401 ends the wait: a control plane that has just
					// started can answer 403 or 404 until its caches fill.
					if kube.InChain(err, kerrors.IsUnauthorized) {
						return "", errx.Decorate(err, reasons.K8sAPIFailed,
							"Check that the admin kubeconfig works: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes")
					}
					last = err
					return readFailed(err), nil
				}
				p := health.startProblems(h.from, h.to)
				if len(p) == 0 {
					return "", nil
				}
				last = errorx.IllegalState.New("the cluster cannot start the %s -> %s upgrade: %s", h.from, h.to, strings.Join(p, "; "))
				return strings.Join(p, "; "), nil
			})
			switch outcome {
			case waitReady:
				return automa.SuccessReport(stp)
			case waitFailed:
				return automa.FailureReport(stp, automa.WithError(err))
			case waitStopRequested:
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					ErrStoppedBeforeChange.New("stopped on request while waiting for the cluster; Kubernetes was not changed"),
					reasons.PreconditionNotMet, "Run the command again to continue the upgrade")))
			case waitCancelled:
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(ctx.Err(), "stopped waiting for the cluster"), reasons.PreconditionNotMet,
					"Check the node: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes,pods -n kube-system -o wide",
					"Run the upgrade again; it continues from where the node is")))
			}
			return automa.FailureReport(stp, automa.WithError(errx.Decorate(last, reasons.PreconditionNotMet,
				"Check the node and the control plane: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes,pods -n kube-system -o wide",
				"Fix the cluster before upgrading it")))
		})
}

// download fetches and verifies every target artifact before anything
// changes, so a network or checksum failure leaves the cluster as it was.
func (h *kubeHop) download() automa.Builder {
	return automa.NewStepBuilder().WithId("download-kubernetes-binaries").
		WithPrepare(detail("downloading Kubernetes " + h.to + " and cri-o " + h.crio + "...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if rpt := h.skipDone(ctx, stp); rpt != nil {
				return rpt
			}
			for _, a := range h.artifacts {
				at, err := HostBinaryAt(a.name, a.version)
				if err != nil {
					return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.IntegrityCheckFailed,
						fmt.Sprintf("Check the %s binaries in the sandbox bin directory", a.name))))
				}
				if at {
					continue
				}
				installer, err := a.provider(software.WithVersion(a.version))
				if err == nil {
					err = installer.Download()
				}
				if err != nil {
					return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.DownloadFailed,
						fmt.Sprintf("Check that the host can download %s %s, then re-run the upgrade; nothing was changed", a.name, a.version))))
				}
			}
			return automa.SuccessReport(stp)
		})
}

func (h *kubeHop) upgradeArtifact(name string) automa.Builder {
	a := h.artifact(name)
	var aside moveAside
	if name == software.CrioArtifactName {
		// Install keeps config files that exist, so the previous release's
		// files are moved aside for the new release's to be laid down.
		aside = func() (func() error, func() error, error) {
			return moveCrioAside(software.CrioReleaseBackupDir(h.crio))
		}
	}
	return upgradeHostBinary(a.name, a.version, a.archived, a.provider, aside)
}

// apply runs `kubeadm upgrade apply`. kubeadm backs up the static pod
// manifests and etcd and rolls its own change back when the apply fails.
func (h *kubeHop) apply() automa.Builder {
	return automa.NewStepBuilder().WithId("kubeadm-upgrade-apply").
		WithPrepare(detail("upgrading the control plane to " + h.to + "...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			health, err := readKubeHealth(ctx, k)
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.K8sAPIFailed,
					"Check the API server: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz")))
			}
			// An apply that stopped part way can leave the API server on the
			// target and the other components behind, so all of them are checked.
			if controlPlaneAt(health, h.to) {
				return automa.SkippedReport(stp, automa.WithDetail("the control plane already runs "+h.to))
			}
			// The recorded kubeadm version is the old one until the hop is
			// recorded, so the binary is checked against the target instead.
			at, err := HostBinaryAt(software.KubeadmBinaryName, h.to)
			if err == nil && !at {
				err = errorx.IllegalState.New("the installed kubeadm is not the catalog's %s", h.to)
			}
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.IntegrityCheckFailed,
					fmt.Sprintf("Check %s/kubeadm; re-run the upgrade to install kubeadm %s again", models.Paths().SandboxBinDir, h.to))))
			}
			cmd := kubeadmUpgradeApplyCommand(h.to)
			if _, err := runHopScript([]string{cmd}, ""); err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "kubeadm upgrade apply %s failed; kubeadm rolls back its own failed apply", h.to),
					ReasonHostCommandFailed,
					"Check the control plane: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system get pods -l tier=control-plane",
					"Check kubeadm's output above, fix the cause, then re-run the upgrade")))
			}
			return automa.SuccessReport(stp, automa.WithDetail("the control plane runs "+h.to))
		})
}

func kubeadmUpgradeApplyCommand(version string) string {
	return fmt.Sprintf("sudo %s/kubeadm upgrade apply v%s --yes --v=3", models.Paths().SandboxBinDir, version)
}

// cordon stops new pods landing on the node while the kubelet and cri-o
// restart. The node is not drained: on one node evicted pods have nowhere to
// go. Running containers survive the restarts, except on a new cri-o minor:
// cri-o then removes every pod as it starts, and the kubelet creates them again.
func (h *kubeHop) cordon() automa.Builder {
	return automa.NewStepBuilder().WithId(stepCordonNode).
		WithPrepare(detail("cordoning the node...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			health, err := readKubeHealth(ctx, k)
			if err == nil && len(health.problems(h.to, h.crio)) == 0 {
				return automa.SkippedReport(stp, automa.WithDetail("the node already runs "+h.to))
			}
			if err == nil && health.Unschedulable {
				return automa.SkippedReport(stp, automa.WithDetail("the node is already cordoned"))
			}
			if err == nil {
				err = setNodeCordon(ctx, k, health.Node, true)
			}
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.K8sAPIFailed,
					"Check the node: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes")))
			}
			return automa.SuccessReport(stp)
		})
}

// nodeAtTarget reports whether cri-o and the kubelet need no change: their
// binaries are the target and the node reports running them.
func (h *kubeHop) nodeAtTarget(ctx context.Context, k *kube.Client) bool {
	health, err := readKubeHealth(ctx, k)
	if err != nil || health.Kubelet != h.to || health.Runtime != "cri-o://"+h.crio {
		return false
	}
	for _, name := range []string{software.CrioArtifactName, software.KubeletBinaryName} {
		a := h.artifact(name)
		if at, err := HostBinaryAt(a.name, a.version); err != nil || !at {
			return false
		}
	}
	return true
}

func (h *kubeHop) stopNodeServices() automa.Builder {
	return automa.NewStepBuilder().WithId(stepStopServices).
		WithPrepare(detail("stopping the kubelet and cri-o...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			if h.nodeAtTarget(ctx, k) {
				return automa.SkippedReport(stp, automa.WithDetail("cri-o and the kubelet already run the target"))
			}
			// The kubelet goes first: it must not find cri-o gone. Running
			// containers keep running through both stops.
			for _, svc := range []string{software.KubeletServiceName, software.CrioServiceName} {
				if err := stopService(ctx, svc); err != nil {
					return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, ReasonHostCommandFailed,
						"Check the service: sudo systemctl status "+svc)))
				}
			}
			return automa.SuccessReport(stp)
		})
}

func (h *kubeHop) startNodeServices() automa.Builder {
	return automa.NewStepBuilder().WithId("start-node-services").
		WithPrepare(detail("starting cri-o and the kubelet...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			if rpt := h.skipDone(ctx, stp); rpt != nil {
				return rpt
			}
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			// The cri-o install puts back the release's registries.conf; a
			// configured pull-through cache needs ours again.
			if reg := containerRegistryOf(); reg != "" {
				if err := installRegistries(reg); err != nil {
					return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, ReasonHostCommandFailed,
						fmt.Sprintf("Check that %s/etc/containers/registries.conf.d is writable, then run the upgrade again", models.Paths().SandboxDir))))
				}
			}
			if err := daemonReload(ctx); err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, ReasonHostCommandFailed,
					"Run: sudo systemctl daemon-reload")))
			}
			// Queued, then waited for on a limit of its own: a new cri-o minor
			// removes every pod as it starts, longer than one systemd call waits.
			err := queueStart(ctx, software.CrioServiceName)
			if err == nil {
				err = waitServiceActive(ctx, software.CrioServiceName, kubeCrioStartTimeout)
			}
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, ReasonHostCommandFailed,
					"Check cri-o: sudo systemctl status crio; sudo journalctl -u crio")))
			}
			// A kubelet already on the target is only started, so a re-run does
			// not restart it.
			kubelet := restartService
			if h.nodeAtTarget(ctx, k) {
				kubelet = startService
			}
			if err := kubelet(ctx, software.KubeletServiceName); err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, ReasonHostCommandFailed,
					"Check the kubelet: sudo systemctl status kubelet; sudo journalctl -u kubelet")))
			}
			return automa.SuccessReport(stp)
		})
}

func (h *kubeHop) waitHealthy() automa.Builder {
	return automa.NewStepBuilder().WithId("wait-kubernetes-healthy").
		WithPrepare(detail("waiting for Kubernetes " + h.to + " to be healthy...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			deadline := time.Now().Add(kubeHealthTimeout)
			var last []string
			for {
				health, err := readKubeHealth(ctx, k)
				if err != nil {
					last = []string{err.Error()}
				} else if last = health.problems(h.to, h.crio); len(last) == 0 {
					return automa.SuccessReport(stp, automa.WithDetail("Kubernetes "+h.to+" is healthy"))
				}
				if time.Now().After(deadline) {
					break
				}
				select {
				case <-ctx.Done():
					return automa.FailureReport(stp, automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(ctx.Err(), "stopped waiting for the cluster"), reasons.PreconditionNotMet,
						"Check the node: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes,pods -n kube-system -o wide",
						"Run the upgrade again; it continues from where the node is")))
				case <-time.After(kubePollInterval):
				}
			}
			slices.Sort(last)
			return automa.FailureReport(stp, automa.WithError(errx.Decorate(
				errorx.IllegalState.New("Kubernetes %s is not healthy after %s: %s", h.to, kubeHealthTimeout, strings.Join(last, "; ")),
				reasons.PreconditionNotMet,
				"Check the node and the control plane: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes,pods -n kube-system -o wide",
				"Check the services: sudo journalctl -u kubelet -u crio --since -15m")))
		})
}

func (h *kubeHop) uncordon() automa.Builder {
	return automa.NewStepBuilder().WithId(stepUncordonNode).
		WithPrepare(detail("uncordoning the node...")).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, rpt := h.client(ctx, stp)
			if rpt != nil {
				return rpt
			}
			health, err := readKubeHealth(ctx, k)
			if err == nil && !health.OurCordon {
				return automa.SkippedReport(stp, automa.WithDetail("the upgrade did not cordon the node"))
			}
			if err == nil {
				err = setNodeCordon(ctx, k, health.Node, false)
			}
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err, reasons.K8sAPIFailed,
					uncordonHint(health.Node))))
			}
			return automa.SuccessReport(stp)
		})
}
