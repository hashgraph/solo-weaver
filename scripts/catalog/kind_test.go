// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/cli/values"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// fakeKindDeps wires kindFakes into runKind. opened reports whether the chart
// source was opened.
func fakeKindDeps(f *kindFakes, opened *bool) kindDeps {
	return kindDeps{
		openCharts: func() (chartSource, func(), error) {
			*opened = true
			return f.source(), func() {}, nil
		},
		newCluster: func(string, io.Writer) (kindCluster, error) { return f, f.fail["new-cluster"] },
		ops:        func(string) (chartOps, error) { return f, nil },
		ciliumValues: func(_, host string) (*values.Options, error) {
			return &values.Options{Values: []string{"host=" + host}}, nil
		},
		now: time.Now,
	}
}

func TestRunKind_Matrix(t *testing.T) {
	var out bytes.Buffer
	opened := false
	require.NoError(t, runKind([]string{"matrix", "-dir", fixtureDir}, &out, fakeKindDeps(newKindFakes(), &opened)))
	assert.Equal(t, `{"include":[{"minor":"1.34","kubernetes":"1.34.2"},{"minor":"1.35","kubernetes":"1.35.1"}]}`+"\n", out.String())
	assert.False(t, opened, "matrix needs no network")
}

func TestRun_KindDispatch(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run([]string{"kind", "matrix", "-dir", fixtureDir}, &out, noCharts))
	assert.Contains(t, out.String(), `"minor":"1.35"`)
}

func TestRunKind_Run(t *testing.T) {
	f := newKindFakes()
	var out bytes.Buffer
	opened := false
	err := runKind([]string{"run", "-dir", fixtureDir, "-minor", "1.35"}, &out, fakeKindDeps(f, &opened))
	require.NoError(t, err)
	assert.True(t, opened)
	assert.Contains(t, out.String(), "plan for Kubernetes 1.35.1:\n  cluster 1: cilium install 1.20.2\n  metallb: install 0.15.2, upgrade to 0.16.1; install 0.16.1\n")
	assert.Contains(t, out.String(), "Kubernetes 1.35.1: 4 passed, 0 failed")
}

func TestRunKind_KindVersionMismatch(t *testing.T) {
	f := newKindFakes()
	f.kindVer = "v0.32.0"
	opened := false
	err := runKind([]string{"run", "-dir", fixtureDir, "-minor", "1.35"}, io.Discard, fakeKindDeps(f, &opened))
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), err)
	assert.Contains(t, err.Error(), "kind on PATH is v0.32.0, but v0.33.0 is required")
	assert.False(t, opened)
	assert.Empty(t, f.calls)
}

func TestRunKind_SetupErrors(t *testing.T) {
	for _, key := range []string{"new-cluster", "version"} {
		t.Run(key, func(t *testing.T) {
			f := newKindFakes()
			f.fail[key] = errorx.ExternalError.New("no kind")
			opened := false
			err := runKind([]string{"run", "-dir", fixtureDir, "-minor", "1.35"}, io.Discard, fakeKindDeps(f, &opened))
			require.ErrorContains(t, err, "no kind")
			assert.False(t, opened)
		})
	}
}

func TestRunKind_OpenChartsError(t *testing.T) {
	f := newKindFakes()
	deps := fakeKindDeps(f, new(bool))
	deps.openCharts = func() (chartSource, func(), error) {
		return chartSource{}, nil, errorx.ExternalError.New("no network")
	}
	err := runKind([]string{"run", "-dir", fixtureDir, "-minor", "1.35"}, io.Discard, deps)
	require.ErrorContains(t, err, "no network")
	assert.Empty(t, f.calls)
}

func TestRunKind_InvalidArguments(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	run := func(args ...string) []string { return append([]string{"run", "-dir", fixtureDir}, args...) }
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no subcommand", nil, "no kind subcommand"},
		{"unknown subcommand", []string{"apply"}, `unknown kind subcommand "apply"`},
		{"matrix extra argument", []string{"matrix", "1.35"}, "unexpected arguments"},
		{"matrix unknown flag", []string{"matrix", "-minor", "1.35"}, "flag provided but not defined"},
		{"matrix missing dir", []string{"matrix", "-dir", "nope"}, "catalog directory nope"},
		{"matrix dir is a file", []string{"matrix", "-dir", file}, "is not a directory"},
		{"run missing minor", run(), "a Kubernetes minor is required"},
		{"run bad minor", run("-minor", "1.35.1"), "must be MAJOR.MINOR"},
		{"run unknown minor", run("-minor", "1.99"), "not in the catalog"},
		{"run empty cluster prefix", run("-minor", "1.35", "-cluster-prefix", ""), `-cluster-prefix "" must be`},
		{"run upper-case cluster prefix", run("-minor", "1.35", "-cluster-prefix", "Catalog"), `-cluster-prefix "Catalog" must be`},
		{"run cluster prefix ending in a dash", run("-minor", "1.35", "-cluster-prefix", "catalog-"), `-cluster-prefix "catalog-" must be`},
		{"run cluster prefix too long", run("-minor", "1.35", "-cluster-prefix", strings.Repeat("a", 41)), "must be 1 to 40"},
		{"version extra argument", []string{"version", "x"}, "unexpected arguments"},
		{"run zero timeout", run("-minor", "1.35", "-timeout", "0s"), "-timeout 0s must be positive"},
		{"run negative timeout", run("-minor", "1.35", "-timeout", "-1m"), "-timeout -1m0s must be positive"},
		{"run bad timeout", run("-minor", "1.35", "-timeout", "soon"), "invalid value"},
		{"run extra argument", run("-minor", "1.35", "now"), "unexpected arguments"},
		{"run missing dir", []string{"run", "-dir", "nope", "-minor", "1.35"}, "catalog directory nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newKindFakes()
			opened := false
			err := runKind(tt.args, io.Discard, fakeKindDeps(f, &opened))
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), err)
			assert.Contains(t, err.Error(), tt.want)
			assert.False(t, opened)
			assert.Empty(t, f.calls)
		})
	}
}

func TestRunKind_Version(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, runKind([]string{"version"}, &out, fakeKindDeps(newKindFakes(), new(bool))))
	assert.Equal(t, kindVersion+"\n", out.String())
}

func TestRunKind_ClusterPrefix(t *testing.T) {
	f := newKindFakes()
	err := runKind([]string{"run", "-dir", fixtureDir, "-minor", "1.35", "-cluster-prefix", "catalog-123-1"}, io.Discard, fakeKindDeps(f, new(bool)))
	require.NoError(t, err)
	assert.Contains(t, f.calls, "create catalog-123-1-1-35-1 solo-weaver/kind-node:v1.35.1-kind-v0.33.0")
}

func TestRunKind_Help(t *testing.T) {
	for _, verb := range []string{"matrix", "version", "run"} {
		require.NoError(t, runKind([]string{verb, "-h"}, io.Discard, fakeKindDeps(newKindFakes(), new(bool))))
	}
}

func TestParseKindVersion(t *testing.T) {
	v, err := parseKindVersion("kind v0.33.0 go1.25.0 linux/amd64\n")
	require.NoError(t, err)
	assert.Equal(t, "v0.33.0", v)

	for _, bad := range []string{"", "kind", "kind 0.33.0", "kubectl v1.36.0"} {
		_, err := parseKindVersion(bad)
		require.Error(t, err, bad)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), err)
	}
}

func TestPodProblem(t *testing.T) {
	pod := func(phase string, statuses ...any) unstructured.Unstructured {
		u := unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"phase": phase}}}
		u.SetName("p")
		if statuses != nil {
			require.NoError(t, unstructured.SetNestedSlice(u.Object, statuses, "status", "containerStatuses"))
		}
		return u
	}
	ready := map[string]any{"name": "c", "ready": true}
	crash := map[string]any{"name": "c", "ready": false, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}

	_, bad := podProblem(pod("Running", ready))
	assert.False(t, bad)
	_, bad = podProblem(pod("Succeeded"))
	assert.False(t, bad)

	line, bad := podProblem(pod("Running", crash))
	assert.True(t, bad)
	assert.Equal(t, "pod p: Running (waiting: [c CrashLoopBackOff])", line)

	line, bad = podProblem(pod("Pending"))
	assert.True(t, bad)
	assert.Equal(t, "pod p: Pending", line)

	_, bad = podProblem(pod("Running", "not a map"))
	assert.True(t, bad, "a status it cannot read is not ready")
}

func TestWriteCiliumValues(t *testing.T) {
	dir := t.TempDir()
	opts, err := writeCiliumValues(dir, "catalog-1-36-1-control-plane")
	require.NoError(t, err)
	require.Len(t, opts.ValueFiles, 1)
	assert.Equal(t, []string{"operator.replicas=1"}, opts.Values)
	raw, err := os.ReadFile(opts.ValueFiles[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), "k8sServiceHost: catalog-1-36-1-control-plane")
	assert.Contains(t, string(raw), "binPath: /opt/cni/bin")

	_, err = writeCiliumValues(dir, "")
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), err)
}

func TestLastLines(t *testing.T) {
	assert.Equal(t, "c\nd", lastLines("a\nb\n\nc\nd\n", 2))
	assert.Equal(t, "a", lastLines("a\n", 5))
	assert.Equal(t, "", lastLines("", 5))
}

func TestClusterOpsUninstall(t *testing.T) {
	meta := software.ChartMetadata{Name: "metallb", Release: "metallb", Namespace: "metallb-system"}
	tests := []struct {
		name      string
		getErr    error
		uninstall bool
		wantErr   string
	}{
		{name: "no release, nothing to do", getErr: helm.ErrNotFound.New("gone")},
		{name: "a release is uninstalled", uninstall: true},
		{name: "a lookup error is returned", getErr: errorx.InternalError.New("api down"), wantErr: "api down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hm := helm.NewMockManager(gomock.NewController(t))
			hm.EXPECT().GetRelease("metallb", "metallb-system").Return(nil, tt.getErr)
			if tt.uninstall {
				hm.EXPECT().UninstallChart("metallb", "metallb-system").Return(nil)
			}
			err := clusterOps{hm: hm}.uninstall(meta)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNodeReady(t *testing.T) {
	node := func(conditions ...any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		require.NoError(t, unstructured.SetNestedSlice(u.Object, conditions, "status", "conditions"))
		return u
	}
	ok, err := nodeReady(node(map[string]any{"type": "MemoryPressure", "status": "False"}, map[string]any{"type": "Ready", "status": "True"}), nil)
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = nodeReady(node(map[string]any{"type": "Ready", "status": "False"}), nil)
	require.NoError(t, err)
	assert.False(t, ok, "a NotReady node, such as one with no CNI")

	ok, err = nodeReady(node(), nil)
	require.NoError(t, err)
	assert.False(t, ok, "no Ready condition yet")

	_, err = nodeReady(nil, errorx.ExternalError.New("api down"))
	require.ErrorContains(t, err, "api down")
}

func TestPodReadyOrDone(t *testing.T) {
	pod := func(phase string, ready bool) *unstructured.Unstructured {
		status := "False"
		if ready {
			status = "True"
		}
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"phase":      phase,
			"conditions": []any{map[string]any{"type": "Ready", "status": status}},
		}}}
	}
	for _, tt := range []struct {
		name  string
		pod   *unstructured.Unstructured
		ready bool
	}{
		{"running and ready", pod("Running", true), true},
		{"finished job", pod("Succeeded", false), true},
		{"running, not ready", pod("Running", false), false},
		{"pending", pod("Pending", false), false},
		{"failed and not being deleted, such as evicted", pod("Failed", false), true},
		{"being deleted, though ready", deleting(pod("Running", true)), false},
		{"being deleted, phase Failed", deleting(pod("Failed", false)), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := podReadyOrDone(tt.pod, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.ready, ok)
		})
	}
	_, err := podReadyOrDone(nil, errorx.ExternalError.New("api down"))
	require.ErrorContains(t, err, "api down")
}

func deleting(u *unstructured.Unstructured) *unstructured.Unstructured {
	now := metav1.Now()
	u.SetDeletionTimestamp(&now)
	return u
}

func TestRestartedContainersAndLastLog(t *testing.T) {
	p := unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"containerStatuses": []any{
		map[string]any{"name": "cilium-agent", "restartCount": int64(3)},
		map[string]any{"name": "sidecar", "restartCount": int64(0)},
	}}}}
	assert.Equal(t, []string{"cilium-agent"}, restartedContainers(p))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-x", Namespace: "kube-system"}}
	ops := clusterOps{cs: k8sfake.NewSimpleClientset(pod)}
	assert.Equal(t, []string{"log cilium-x/cilium-agent: fake logs"}, ops.lastLog("kube-system", "cilium-x", "cilium-agent"))
}
