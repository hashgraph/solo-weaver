// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/golang/mock/gomock"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// fakeNode is a single-node cluster that reacts to the hop's actions: the
// apply moves the control plane, the installers move the binaries, and a
// kubelet (re)start brings the node up on the installed binaries.
type fakeNode struct {
	to            string
	health        kubeHealth
	binaries      map[string]string
	events        []string
	registry      string
	failOn        map[string]error // event -> error returned once
	kubeletStalls bool             // the kubelet never comes back Ready
	settling      int              // reads during which the scheduler is not Ready
	apiDown       int              // reads that fail before the API server answers
	cordonFails   bool             // every uncordon fails
	crioStates    []string         // cri-o's ActiveState per read; active once empty
}

func healthyNode(kubeVersion, crio string) kubeHealth {
	return kubeHealth{
		APIServer: kubeVersion, Nodes: 1, Node: "node1", Ready: true,
		Kubelet: kubeVersion, Runtime: "cri-o://" + crio,
		ControlPlane: map[string]staticPod{
			"kube-apiserver":          {Version: kubeVersion, Ready: true},
			"kube-controller-manager": {Version: kubeVersion, Ready: true},
			"kube-scheduler":          {Version: kubeVersion, Ready: true},
			"etcd":                    {Version: "3.5.21-0", Ready: true},
		},
	}
}

func (f *fakeNode) event(e string) error {
	f.events = append(f.events, e)
	if err, ok := f.failOn[e]; ok {
		delete(f.failOn, e)
		return err
	}
	return nil
}

func (f *fakeNode) kubeletUp() {
	if f.kubeletStalls {
		return
	}
	f.health.Ready = true
	f.health.Kubelet = f.binaries[software.KubeletBinaryName]
	f.health.Runtime = "cri-o://" + f.binaries[software.CrioArtifactName]
}

func newFakeNode(t *testing.T, kubeVersion, crio, to string) *fakeNode {
	t.Helper()
	f := &fakeNode{
		to:     to,
		health: healthyNode(kubeVersion, crio),
		binaries: map[string]string{
			software.KubeadmBinaryName: kubeVersion, software.KubeletBinaryName: kubeVersion,
			software.KubectlBinaryName: kubeVersion, software.CrioArtifactName: crio,
		},
		failOn: map[string]error{},
	}

	origHealth, origCordon, origStop, origStart, origRestart, origReload := readKubeHealth, setNodeCordon, stopService, startService, restartService, daemonReload
	origAside, origRegistries, origPoll, origTimeout, origInstallers, origRegistry := moveCrioAside, installRegistries, kubePollInterval, kubeHealthTimeout, kubeHopInstallers, containerRegistryOf
	origStartTimeout := kubeStartTimeout
	origQueue, origState, origHostname := queueStart, serviceActiveState, hostname
	origCrioTimeout, origCordonTimeout, origProgress := kubeCrioStartTimeout, kubeRecoverCordonTimeout, kubeProgressInterval
	origQuick := kubeRecoverQuickTimeout
	origIdentify, origScript, origVerify, origProc := identifyInstalledVersions, runHopCommand, verifyExecutables, procDir
	t.Cleanup(func() {
		readKubeHealth, setNodeCordon, stopService, startService, restartService, daemonReload = origHealth, origCordon, origStop, origStart, origRestart, origReload
		moveCrioAside, installRegistries, kubePollInterval, kubeHealthTimeout, kubeHopInstallers, containerRegistryOf = origAside, origRegistries, origPoll, origTimeout, origInstallers, origRegistry
		identifyInstalledVersions, runHopCommand, verifyExecutables, procDir = origIdentify, origScript, origVerify, origProc
		kubeStartTimeout = origStartTimeout
		queueStart, serviceActiveState, hostname = origQueue, origState, origHostname
		kubeCrioStartTimeout, kubeRecoverCordonTimeout, kubeProgressInterval = origCrioTimeout, origCordonTimeout, origProgress
		kubeRecoverQuickTimeout = origQuick
	})

	readKubeHealth = func(context.Context, *kube.Client) (kubeHealth, error) {
		if f.apiDown > 0 {
			f.apiDown--
			return kubeHealth{}, assert.AnError
		}
		h := f.health
		h.ControlPlane = maps.Clone(f.health.ControlPlane)
		if f.settling > 0 {
			f.settling--
			p := h.ControlPlane["kube-scheduler"]
			p.Ready = false
			h.ControlPlane["kube-scheduler"] = p
		}
		return h, nil
	}
	setNodeCordon = func(_ context.Context, _ *kube.Client, node string, cordon bool) error {
		name := "uncordon " + node
		if cordon {
			name = "cordon " + node
		}
		if !cordon && f.cordonFails {
			f.events = append(f.events, name)
			return assert.AnError
		}
		if err := f.event(name); err != nil {
			return err
		}
		f.health.Unschedulable, f.health.OurCordon = cordon, cordon
		return nil
	}
	stopService = func(_ context.Context, svc string) error {
		if svc == software.KubeletServiceName {
			f.health.Ready = false
		}
		return f.event("stop " + svc)
	}
	startService = func(_ context.Context, svc string) error {
		if svc == software.KubeletServiceName {
			f.kubeletUp()
		}
		return f.event("start " + svc)
	}
	queueStart = startService
	serviceActiveState = func(context.Context, string) (string, error) {
		if len(f.crioStates) == 0 {
			return "active", nil
		}
		st := f.crioStates[0]
		f.crioStates = f.crioStates[1:]
		return st, nil
	}
	hostname = func() (string, error) { return "host1", nil }
	restartService = func(_ context.Context, svc string) error {
		if svc == software.KubeletServiceName {
			f.kubeletUp()
		}
		return f.event("restart " + svc)
	}
	daemonReload = func(context.Context) error { return f.event("daemon-reload") }
	moveCrioAside = func(string) (func() error, func() error, error) {
		if err := f.event("move cri-o release aside"); err != nil {
			return nil, nil, err
		}
		return func() error { return f.event("restore cri-o release") }, func() error { return f.event("settle cri-o release") }, nil
	}
	installRegistries = func(reg string) error { return f.event("registries " + reg) }
	containerRegistryOf = func() string { return f.registry }
	kubePollInterval, kubeHealthTimeout, kubeStartTimeout = time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	kubeCrioStartTimeout, kubeRecoverCordonTimeout, kubeProgressInterval = 50*time.Millisecond, 50*time.Millisecond, time.Millisecond
	kubeRecoverQuickTimeout = 5 * time.Millisecond

	identifyInstalledVersions = func(name string) ([]string, error) { return []string{f.binaries[name]}, nil }
	verifyExecutables = func(string) error { return nil }
	procDir = t.TempDir()
	runHopCommand = func(script, output string) error {
		if output != hopOutputPath(kubeadmUpgradeOutput) {
			return fmt.Errorf("output to %s", output)
		}
		if err := f.event("run " + script); err != nil {
			return automa.StepExecutionError.Wrap(err, "command failed")
		}
		f.health.APIServer = f.to
		for _, c := range controlPlaneComponents {
			f.health.ControlPlane[c] = staticPod{Version: f.to, Ready: true}
		}
		return nil
	}

	ctrl := gomock.NewController(t)
	kubeHopInstallers = func(kubeVersion, crioVersion string) []kubeHopArtifact {
		out := defaultKubeHopInstallers(kubeVersion, crioVersion)
		for i := range out {
			name, version := out[i].name, out[i].version
			out[i].provider = func(...software.InstallerOption) (software.Software, error) {
				m := software.NewMockSoftware(ctrl)
				for _, phase := range []struct {
					call *gomock.Call
					name string
				}{
					{m.EXPECT().Download(), "download"},
					{m.EXPECT().Extract(), "extract"},
					{m.EXPECT().Install(), "install"},
					{m.EXPECT().Configure(), "configure"},
				} {
					ev := phase.name + " " + name
					phase.call.DoAndReturn(func() error {
						if err := f.event(ev); err != nil {
							return err
						}
						if strings.HasPrefix(ev, "install ") {
							f.binaries[name] = version
						}
						return nil
					}).AnyTimes()
				}
				m.EXPECT().Cleanup().AnyTimes()
				return m, nil
			}
		}
		return out
	}
	return f
}

func kubeHopRun(t *testing.T, from, to, crio string) []*automa.Report {
	t.Helper()
	return runSteps(t, KubernetesHopSteps(from, to, crio, func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil }))
}

func requireAllSucceeded(t *testing.T, reports []*automa.Report) {
	t.Helper()
	require.Len(t, reports, 12)
	for _, r := range reports {
		require.NoError(t, r.Error, r.Id)
		assert.NotEqual(t, automa.StatusFailed, r.Status, r.Id)
	}
}

var nodeSwap = []string{
	"stop kubelet", "stop crio",
	"download cri-o", "extract cri-o", "move cri-o release aside", "install cri-o", "configure cri-o", "settle cri-o release",
	"download kubelet", "install kubelet", "configure kubelet",
	"download kubectl", "install kubectl", "configure kubectl",
	"daemon-reload", "start crio", "restart kubelet",
}

func TestKubernetesHop_MinorHop(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	requireAllSucceeded(t, reports)
	want := []string{
		"download kubeadm", "download cri-o", "download kubelet", "download kubectl",
		"download kubeadm", "install kubeadm", "configure kubeadm",
		"run " + kubeadmUpgradeApplyCommand("1.34.13"),
		"cordon node1",
	}
	want = append(want, nodeSwap...)
	want = append(want, "uncordon node1")
	assert.Equal(t, want, f.events)
	assert.Empty(t, f.health.problems("1.34.13", "1.34.15"))
	assert.False(t, f.health.Unschedulable)
}

// What records the hop's binaries reads this list, so it names every artifact
// the hop installs, under its record key.
func TestKubernetesHostArtifacts_AreTheOnesTheHopInstalls(t *testing.T) {
	var installed []string
	for _, a := range defaultKubeHopInstallers("1.34.13", "1.34.15") {
		installed = append(installed, a.name)
	}
	var listed []string
	for _, a := range KubernetesHostArtifacts() {
		listed = append(listed, a.Name)
	}
	assert.Equal(t, installed, listed)
	assert.Contains(t, KubernetesHostArtifacts(), KubernetesHostArtifact{Name: software.CrioArtifactName, RecordKey: software.CrioBinaryName})
}

func TestKubeadmUpgradeApplyCommand(t *testing.T) {
	assert.Equal(t, "sudo /opt/solo/weaver/sandbox/bin/kubeadm upgrade apply v1.34.13 --yes --v=3", kubeadmUpgradeApplyCommand("1.34.13"))
}

func TestKubernetesHop_DoneHopChangesNothing(t *testing.T) {
	f := newFakeNode(t, "1.34.13", "1.34.15", "1.34.13")

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	require.Len(t, reports, 12)
	for _, r := range reports {
		want := automa.StatusSkipped
		if r.Id == "wait-kubernetes-healthy" {
			want = automa.StatusSuccess // the health gate still passes
		}
		assert.Equal(t, want, r.Status, r.Id)
	}
	assert.Empty(t, f.events)
}

func TestKubernetesHop_ResumeSkipsTheApply(t *testing.T) {
	f := newFakeNode(t, "1.34.13", "1.34.15", "1.35.10")
	f.health = healthyNode("1.35.10", "1.34.15")
	f.health.Kubelet = "1.34.13"
	f.binaries[software.KubeadmBinaryName] = "1.35.10"

	reports := kubeHopRun(t, "1.34.13", "1.35.10", "1.35.11")

	requireAllSucceeded(t, reports)
	want := []string{"download cri-o", "download kubelet", "download kubectl", "cordon node1"}
	want = append(want, nodeSwap...)
	want = append(want, "uncordon node1")
	assert.Equal(t, want, f.events)
	assert.Empty(t, f.health.problems("1.35.10", "1.35.11"))
}

func TestKubernetesHop_UnhealthyBeforeChangesNothing(t *testing.T) {
	for name, edit := range map[string]func(*kubeHealth){
		"node not Ready":  func(h *kubeHealth) { h.Ready = false },
		"kube-proxy":      func(h *kubeHealth) { h.KubeProxy = true },
		"two nodes":       func(h *kubeHealth) { h.Nodes = 2 },
		"elsewhere":       func(h *kubeHealth) { h.APIServer = "1.32.9" },
		"scheduler down":  func(h *kubeHealth) { h.ControlPlane["kube-scheduler"] = staticPod{Version: "1.33.13"} },
		"etcd missing":    func(h *kubeHealth) { delete(h.ControlPlane, "etcd") },
		"kubelet unknown": func(h *kubeHealth) { h.Kubelet = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
			edit(&f.health)

			reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

			require.Len(t, reports, 1)
			assert.Equal(t, automa.StatusFailed, reports[0].Status)
			assert.Contains(t, reports[0].Error.Error(), "cannot start the 1.33.13 -> 1.34.13 upgrade")
			assert.Empty(t, f.events)
		})
	}
}

func TestKubernetesHop_WaitsForASettlingControlPlane(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.settling = 3

	requireAllSucceeded(t, kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15"))
	assert.Equal(t, 0, f.settling)
}

func TestKubernetesHop_FailedDownloadChangesNothing(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.failOn["download kubelet"] = assert.AnError

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	require.Len(t, reports, 2)
	assert.Equal(t, automa.StatusFailed, reports[1].Status)
	assert.Contains(t, reports[1].Error.Error(), assert.AnError.Error())
	assert.Equal(t, []string{"download kubeadm", "download cri-o", "download kubelet"}, f.events)
	assert.Equal(t, "1.33.13", f.binaries[software.KubeadmBinaryName])
	assert.Equal(t, "1.33.13", f.health.APIServer)
}

func TestKubernetesHop_FailedApplyStopsBeforeTheNode(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.failOn["run "+kubeadmUpgradeApplyCommand("1.34.13")] = assert.AnError

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	require.Len(t, reports, 4)
	assert.Equal(t, automa.StatusFailed, reports[3].Status)
	assert.Contains(t, reports[3].Error.Error(), "kubeadm upgrade apply 1.34.13 failed")
	hints, _ := errx.Hints(reports[3].Error)
	assert.Contains(t, strings.Join(hints, "\n"), hopOutputPath(kubeadmUpgradeOutput))
	assert.NotContains(t, f.events, "cordon node1")
	assert.NotContains(t, f.events, "stop kubelet")
}

func TestKubernetesHop_ApplyWithNoOutputFileDidNotRun(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	runHopCommand = func(string, string) error {
		return errorx.ExternalError.New("could not create the directory for the output")
	}

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	require.Len(t, reports, 4)
	assert.Equal(t, automa.StatusFailed, reports[3].Status)
	assert.NotContains(t, reports[3].Error.Error(), "kubeadm upgrade apply 1.34.13 failed")
	hints, _ := errx.Hints(reports[3].Error)
	assert.Contains(t, strings.Join(hints, "\n"), "The command did not run")
	assert.NotContains(t, f.events, "cordon node1")
}

// A failed cri-o install puts the previous release back, so recovery can
// start cri-o again.
func TestKubernetesHop_FailedCrioInstallPutsTheReleaseBack(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.failOn["install cri-o"] = assert.AnError

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	last := reports[len(reports)-1]
	assert.Equal(t, "upgrade-"+software.CrioArtifactName, last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	reason, _ := errx.ReasonOf(last.Error)
	assert.Equal(t, ReasonHostCommandFailed, reason)
	i := slicesIndex(f.events, "install cri-o")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "restore cri-o release", f.events[i+1])
	assert.NotContains(t, f.events, "settle cri-o release")
}

// An apply that stopped after the API server moved runs again: the other
// control-plane components are still on the start version.
func TestKubernetesHop_PartlyAppliedControlPlaneIsAppliedAgain(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.health.APIServer = "1.34.13"
	f.health.ControlPlane["kube-apiserver"] = staticPod{Version: "1.34.13", Ready: true}
	f.binaries[software.KubeadmBinaryName] = "1.34.13"

	requireAllSucceeded(t, kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15"))

	assert.Contains(t, f.events, "run "+kubeadmUpgradeApplyCommand("1.34.13"))
}

func TestHostBinaryAt_MissingBinariesAreNotAtTheVersion(t *testing.T) {
	orig := identifyInstalledVersions
	t.Cleanup(func() { identifyInstalledVersions = orig })
	identifyInstalledVersions = func(string) ([]string, error) {
		return nil, software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/crio")
	}

	at, err := HostBinaryAt(software.CrioArtifactName, "1.34.15")

	require.NoError(t, err)
	assert.False(t, at)
}

func TestKubernetesHop_ApplyRefusesAKubeadmThatIsNotTheTarget(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	all := KubernetesHopSteps("1.33.13", "1.34.13", "1.34.15", func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil })
	for _, r := range runSteps(t, all[:3]) { // check, download, upgrade kubeadm
		require.Equal(t, automa.StatusSuccess, r.Status, r.Id)
	}
	f.binaries[software.KubeadmBinaryName] = "1.33.13" // replaced after its upgrade step

	reports := runSteps(t, all[3:4])

	require.Len(t, reports, 1)
	assert.Equal(t, automa.StatusFailed, reports[0].Status)
	assert.Contains(t, reports[0].Error.Error(), "the installed kubeadm is not the catalog's 1.34.13")
	assert.NotContains(t, f.events, "run "+kubeadmUpgradeApplyCommand("1.34.13"))
}

func TestKubernetesHop_RerunFinishesAStoppedHop(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.failOn["install kubelet"] = assert.AnError

	first := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")
	require.Equal(t, automa.StatusFailed, first[len(first)-1].Status)
	// What the workflow's failure handler does: the old kubelet runs again on
	// the new cri-o, and the hop's cordon stays until the re-run lifts it.
	startService(context.Background(), software.CrioServiceName)    //nolint:errcheck
	startService(context.Background(), software.KubeletServiceName) //nolint:errcheck
	f.events = nil

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	requireAllSucceeded(t, reports)
	assert.Equal(t, []string{
		"download kubelet", "download kubectl",
		"stop kubelet", "stop crio",
		"download kubelet", "install kubelet", "configure kubelet",
		"download kubectl", "install kubectl", "configure kubectl",
		"daemon-reload", "start crio", "restart kubelet",
		"uncordon node1",
	}, f.events, "no second apply, cordon or cri-o install")
	assert.Empty(t, f.health.problems("1.34.13", "1.34.15"))
}

func TestKubernetesHop_OperatorCordonIsKept(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.health.Unschedulable = true

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	requireAllSucceeded(t, reports)
	assert.NotContains(t, f.events, "cordon node1")
	assert.NotContains(t, f.events, "uncordon node1")
	assert.True(t, f.health.Unschedulable)
}

func TestKubernetesHop_RestoresTheProxyRegistries(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.registry = "localhost:5050"

	requireAllSucceeded(t, kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15"))

	i := slicesIndex(f.events, "registries localhost:5050")
	require.GreaterOrEqual(t, i, 0)
	assert.Less(t, slicesIndex(f.events, "install cri-o"), i)
	assert.Less(t, i, slicesIndex(f.events, "start crio"))
}

func slicesIndex(s []string, v string) int {
	for i, e := range s {
		if e == v {
			return i
		}
	}
	return -1
}

func TestKubernetesHop_UnhealthyAfterFails(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.kubeletStalls = true

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	last := reports[len(reports)-1]
	assert.Equal(t, "wait-kubernetes-healthy", last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	assert.Contains(t, last.Error.Error(), "Kubernetes 1.34.13 is not healthy after")
	assert.True(t, f.health.OurCordon, "the cordon is lifted by the failure handler, not here")
}

// hopReport is a failed hop's report with steps id -> status.
func hopReport(steps ...any) *automa.Report {
	r := &automa.Report{Id: "kubernetes-hop", Status: automa.StatusFailed}
	for i := 0; i < len(steps); i += 2 {
		r.StepReports = append(r.StepReports, &automa.Report{Id: steps[i].(string), Status: steps[i+1].(automa.TypeStatus)})
	}
	return r
}

// swapFailed is a hop that failed after it cordoned the node and stopped its services.
var swapFailed = hopReport("check-kubernetes-healthy", automa.StatusSuccess, stepCordonNode, automa.StatusSuccess,
	stepStopServices, automa.StatusSuccess, "wait-kubernetes-healthy", automa.StatusFailed)

func TestRecoverKubernetesHop(t *testing.T) {
	client := func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil }

	t.Run("lifts the hop's cordon", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.False(t, f.health.Unschedulable)
		assert.Empty(t, hints)
	})
	t.Run("a cri-o start slower than the handler still starts the kubelet", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true
		f.apiDown = 10                         // cri-o removes every pod; the API server is back only after it
		kubeRecoverCordonTimeout = time.Minute // the API server's return ends the wait, not the limit
		queueStart = func(_ context.Context, svc string) error {
			return f.event("queue " + svc) // returns at once, as systemd's queue does
		}

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "queue crio", "queue kubelet", "uncordon node1"}, f.events)
		assert.False(t, f.health.Unschedulable)
		assert.Empty(t, hints)
	})
	t.Run("a hop stopped before it changed anything is left alone", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true // left by an earlier run
		stopped := hopReport("check-kubernetes-healthy", automa.StatusFailed)
		stopped.StepReports[0].Error = errx.Decorate(ErrStoppedBeforeChange.New("stopped on request"),
			reasons.PreconditionNotMet, "Run the command again to continue the upgrade")

		hints := RecoverKubernetesHop(context.Background(), client, stopped)

		assert.Empty(t, f.events)
		assert.Empty(t, hints)
		assert.True(t, f.health.OurCordon)
	})
	t.Run("the cordon has a time limit of its own", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true
		kubeRecoverCordonTimeout = 200 * time.Millisecond
		queueStart = func(_ context.Context, svc string) error {
			time.Sleep(300 * time.Millisecond) // longer than the cordon's limit
			return f.event("start " + svc)
		}
		f.apiDown = 3

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.Empty(t, hints)
	})
	t.Run("the API server never answers", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.OurCordon = true
		f.apiDown = 1 << 30

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet"}, f.events)
		assert.Equal(t, []string{
			"Check cri-o and the kubelet: sudo systemctl status crio kubelet",
			"Once the API server answers, if the node is still cordoned for the upgrade: " +
				"sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon host1",
		}, hints)
		assert.True(t, f.health.OurCordon, "the mark stays")
	})
	t.Run("the cordon cannot be lifted", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true
		f.cordonFails = true
		kubeRecoverCordonTimeout = time.Minute // the rejections end the wait, not the limit

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{
			"Check cri-o and the kubelet: sudo systemctl status crio kubelet",
			"Uncordon the node by hand: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon node1",
		}, hints)
		assert.True(t, f.health.OurCordon, "the mark stays")
		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1", "uncordon node1", "uncordon node1"}, f.events)
	})
	t.Run("a hop that did not change the node reads the cluster once", func(t *testing.T) {
		for name, report := range map[string]*automa.Report{
			"failed before the cordon": hopReport("check-kubernetes-healthy", automa.StatusFailed),
			"failed after the uncordon": hopReport(stepCordonNode, automa.StatusSuccess, stepStopServices, automa.StatusSuccess,
				stepUncordonNode, automa.StatusSuccess, "wait-cluster-readable", automa.StatusFailed),
		} {
			t.Run(name, func(t *testing.T) {
				f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
				f.apiDown = 1 << 30
				kubeRecoverCordonTimeout = time.Minute // must not be waited for

				start := time.Now()
				hints := RecoverKubernetesHop(context.Background(), client, report)

				assert.Less(t, time.Since(start), 5*time.Second)
				assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet"}, f.events)
				assert.Empty(t, hints)
			})
		}
	})
	t.Run("a hop that did not change the node still lifts a marked cordon it finds", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable, f.health.OurCordon = true, true

		hints := RecoverKubernetesHop(context.Background(), client, hopReport("check-kubernetes-healthy", automa.StatusFailed))

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.Empty(t, hints)
	})
	t.Run("runs when the hop was cancelled", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.OurCordon = true
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		queue := queueStart
		queueStart = func(ctx context.Context, svc string) error {
			require.NoError(t, ctx.Err(), "recovery must not use the cancelled context")
			return queue(ctx, svc)
		}

		hints := RecoverKubernetesHop(ctx, client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.Empty(t, hints)
	})
	t.Run("puts back the pull-through cache's registries.conf", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.registry = "localhost:5050"

		RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"registries localhost:5050", "daemon-reload", "start crio", "start kubelet"}, f.events)
	})
	t.Run("keeps an operator's cordon", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.Unschedulable = true

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet"}, f.events)
		assert.True(t, f.health.Unschedulable)
		assert.Empty(t, hints)
	})
	t.Run("a start that cannot be queued does not stop the rest", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.health.OurCordon = true
		f.failOn["start crio"] = assert.AnError

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.Equal(t, []string{StartNodeServicesHint}, hints)
	})
	t.Run("a failed reload is named", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		f.failOn["daemon-reload"] = assert.AnError

		hints := RecoverKubernetesHop(context.Background(), client, swapFailed)

		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet"}, f.events)
		assert.Equal(t, []string{"Reload systemd: sudo systemctl daemon-reload"}, hints)
	})
}

func TestKubernetesHop_WaitsForASlowCrio(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	// A stale failed from an earlier start, then the new minor removing pods.
	f.crioStates = []string{"failed", "activating", "activating", "activating"}

	reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

	requireAllSucceeded(t, reports)
	assert.Empty(t, f.crioStates, "the step read cri-o's state until it was active")
}

func TestKubernetesHop_CrioThatDoesNotStartFails(t *testing.T) {
	for _, tc := range []struct {
		name, state, want string
	}{
		{name: "failed", state: "failed", want: "crio did not start: it is failed"},
		{name: "inactive", state: "inactive", want: "crio did not start: it is inactive"},
		{name: "never active", state: "activating", want: "crio is not active after 50ms: it is activating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
			f.crioStates = make([]string, 1<<16)
			for i := range f.crioStates {
				f.crioStates[i] = tc.state
			}

			reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

			last := reports[len(reports)-1]
			assert.Equal(t, "start-node-services", last.Id)
			require.Error(t, last.Error)
			assert.Contains(t, last.Error.Error(), tc.want)
			hints, _ := errx.Hints(last.Error)
			assert.Equal(t, []string{"Check cri-o: sudo systemctl status crio; sudo journalctl -u crio"}, hints)
			assert.NotContains(t, f.events, "restart kubelet")
		})
	}
}

func TestWaitServiceActive_StoppedWaiting(t *testing.T) {
	newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	serviceActiveState = func(context.Context, string) (string, error) { return "activating", nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := waitServiceActive(ctx, "crio", time.Minute)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped waiting for crio to start")
	assert.NotContains(t, err.Error(), "not active after")
}

func TestKubeHealth_Problems(t *testing.T) {
	assert.Empty(t, healthyNode("1.34.13", "1.34.15").problems("1.34.13", "1.34.15"))

	h := healthyNode("1.34.13", "1.34.15")
	h.KubeProxy = true
	h.Runtime = "cri-o://1.33.13"
	h.ControlPlane["kube-controller-manager"] = staticPod{Version: "1.33.13", Ready: true}
	assert.ElementsMatch(t, []string{
		"a kube-proxy DaemonSet exists, but the cluster runs Cilium without kube-proxy",
		`the runtime is "cri-o://1.33.13", not cri-o://1.34.15`,
		`kube-controller-manager runs "1.33.13", not 1.34.13`,
	}, h.problems("1.34.13", "1.34.15"))

	start := healthyNode("1.34.13", "1.34.15")
	start.Kubelet = "1.33.13"
	assert.Empty(t, start.startProblems("1.33.13", "1.34.13"), "a hop stopped after the apply can run again")
}

func TestKubernetesHop_FinishesAnInterruptedHop(t *testing.T) {
	for name, unschedulable := range map[string]bool{
		"the node is still cordoned":    true,
		"an operator lifted the cordon": false, // the mark stays until the hop lifts it
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeNode(t, "1.34.13", "1.34.15", "1.34.13")
			f.health.Unschedulable, f.health.OurCordon = unschedulable, true

			reports := kubeHopRun(t, "1.34.13", "1.34.13", "1.34.15")

			requireAllSucceeded(t, reports)
			assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events,
				"no stop, swap, apply or restart: only the start and the uncordon act")
			assert.False(t, f.health.Unschedulable)
			assert.False(t, f.health.OurCordon)
		})
	}
}

// kubeHopWorkflowRun runs the hop's steps as a workflow, which calls each
// step's prepare, as the real hop does.
func kubeHopWorkflowRun(t *testing.T, ctx context.Context, from, to, crio string) *automa.Report {
	t.Helper()
	wf, err := automa.NewWorkflowBuilder().WithId("kubernetes-hop").WithExecutionMode(automa.StopOnError).
		Steps(KubernetesHopSteps(from, to, crio, func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil })...).
		Build()
	require.NoError(t, err)
	return wf.Execute(ctx)
}

// lastStep is the report of the last step that ran.
func lastStep(t *testing.T, report *automa.Report) *automa.Report {
	t.Helper()
	require.NotEmpty(t, report.StepReports)
	return report.StepReports[len(report.StepReports)-1]
}

func TestKubernetesHop_StopStartsNoOtherStep(t *testing.T) {
	client := func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil }

	t.Run("after the services stopped", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := stopService
		stopService = func(c context.Context, svc string) error {
			err := stop(c, svc)
			if svc == software.CrioServiceName {
				cancel() // the stop arrives while cri-o stops
			}
			return err
		}

		report := kubeHopWorkflowRun(t, ctx, "1.33.13", "1.34.13", "1.34.15")

		require.Equal(t, automa.StatusFailed, report.Status)
		assert.Equal(t, "stop crio", f.events[len(f.events)-1], "the running step finishes; no other starts")
		failed := lastStep(t, report)
		assert.Equal(t, "upgrade-"+software.CrioArtifactName, failed.Id)
		assert.ErrorContains(t, failed.Error, "the run was stopped")

		// The workflow's failure handler gets this report: the hop stopped the
		// services, so it starts them and lifts the cordon.
		f.events = nil
		RecoverKubernetesHop(ctx, client, report)
		assert.Equal(t, []string{"daemon-reload", "start crio", "start kubelet", "uncordon node1"}, f.events)
		assert.False(t, f.health.Unschedulable)
	})
	t.Run("before the cordon", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the stop arrives before the hop starts a step

		report := kubeHopWorkflowRun(t, ctx, "1.33.13", "1.34.13", "1.34.15")

		require.Equal(t, automa.StatusFailed, report.Status)
		assert.Empty(t, f.events)
		require.Len(t, report.StepReports, 1)
		assert.ErrorContains(t, report.StepReports[0].Error, "the run was stopped")

		RecoverKubernetesHop(ctx, client, report)
		assert.NotContains(t, f.events, "uncordon node1")
		assert.False(t, f.health.Unschedulable, "the hop never cordoned the node")
	})
}

// The first Ctrl-C ends the pre-check's wait: the hop has changed nothing yet.
// Only a 401 ends the wait at once: a control plane that has just started can
// answer 403 or 404 for a while.
func TestKubernetesHop_PreCheckReadErrors(t *testing.T) {
	nodes := schema.GroupResource{Resource: "nodes"}
	t.Run("unauthorized refuses at once", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		kubeStartTimeout = time.Hour
		reads := 0
		readKubeHealth = func(context.Context, *kube.Client) (kubeHealth, error) {
			reads++
			return kubeHealth{}, errorx.ExternalError.Wrap(kerrors.NewUnauthorized("the token has expired"), "failed to list nodes")
		}

		reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
		assert.Equal(t, 2, reads, "no wait")
		reason, _ := errx.ReasonOf(reports[0].Error)
		assert.Equal(t, reasons.K8sAPIFailed, reason)
		assert.Empty(t, f.events)
	})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"forbidden", kerrors.NewForbidden(nodes, "", errors.New("RBAC is not ready"))},
		{"not found", kerrors.NewNotFound(nodes, "")},
	} {
		t.Run(tc.name+" waits", func(t *testing.T) {
			newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
			kubeStartTimeout = time.Minute
			failures := 2 // the done check and the first wait
			read := readKubeHealth
			readKubeHealth = func(ctx context.Context, k *kube.Client) (kubeHealth, error) {
				if failures > 0 {
					failures--
					return kubeHealth{}, errorx.ExternalError.Wrap(tc.err, "failed to list nodes")
				}
				return read(ctx, k)
			}

			requireAllSucceeded(t, kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15"))
		})
	}
	t.Run("an empty error is not ready", func(t *testing.T) {
		f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
		readKubeHealth = func(context.Context, *kube.Client) (kubeHealth, error) { return kubeHealth{}, errors.New("") }

		reports := kubeHopRun(t, "1.33.13", "1.34.13", "1.34.15")

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
		assert.Empty(t, f.events)
	})
}

func TestKubernetesHop_StopRequestWhileWaitingToStart(t *testing.T) {
	f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
	f.apiDown = 1 << 20
	kubeStartTimeout = time.Hour
	details := captureStepDetails(t)
	asked := 0 // the stop arrives after the first wait
	ctx := WithStopRequest(context.Background(), func() bool { asked++; return asked > 1 })

	report := kubeHopWorkflowRun(t, ctx, "1.33.13", "1.34.13", "1.34.15")

	require.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, f.events, "nothing changed")
	failed := lastStep(t, report)
	assert.Equal(t, "check-kubernetes-healthy", failed.Id)
	assert.True(t, errorx.IsOfType(failed.Error, ErrStoppedBeforeChange), "%v", failed.Error)
	assert.ErrorContains(t, failed.Error, "Kubernetes was not changed")
	assert.Contains(t, strings.Join(*details, "\n"), "waiting for the cluster to be ready: ")
}

// A command left by a stopped run keeps running in its own session; the hop
// waits for it instead of starting a second change on top of it.
func TestKubernetesHop_RefusesWhileAnUpgradeCommandRuns(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"kubeadm", []string{"sudo", "/opt/solo/weaver/sandbox/bin/kubeadm", "upgrade", "apply", "v1.34.13"}, "'kubeadm upgrade apply' is still running as pid 4242"},
		{"cilium", []string{"/opt/solo/weaver/sandbox/bin/cilium", "upgrade", "--version", "1.20.2"}, "'cilium upgrade' is still running as pid 4242"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNode(t, "1.33.13", "1.33.13", "1.34.13")
			fakeProc(t, map[int][]string{4242: tc.args})

			report := kubeHopWorkflowRun(t, context.Background(), "1.33.13", "1.34.13", "1.34.15")

			require.Equal(t, automa.StatusFailed, report.Status)
			assert.Empty(t, f.events, "nothing changed")
			failed := lastStep(t, report)
			assert.Equal(t, "check-kubernetes-healthy", failed.Id)
			assert.ErrorContains(t, failed.Error, tc.want)
		})
	}
}

func TestKubernetesHop_AppliesInItsOwnSession(t *testing.T) {
	assert.Equal(t, reflect.ValueOf(runInOwnSession).Pointer(), reflect.ValueOf(runHopCommand).Pointer())
}
