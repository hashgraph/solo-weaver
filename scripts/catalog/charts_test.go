// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// noCharts fails any test that reaches the chart source without -charts.
func noCharts() (chartSource, func(), error) {
	return chartSource{}, nil, errorx.IllegalState.New("chart source opened without -charts")
}

var baseAPIs = []string{
	"v1/ConfigMap",
	"apps/v1/Deployment",
	"batch/v1/Job",
	"policy/v1/Eviction",
	"policy/v1/PodDisruptionBudget",
	"apiextensions.k8s.io/v1/CustomResourceDefinition",
}

// swaggerJSON builds a swagger.json listing the given "group/version/Kind"
// types ("v1/Kind" for core), plus a meta type listed under a removed group.
func swaggerJSON(t *testing.T, gvks ...string) []byte {
	t.Helper()
	type gvk struct {
		Group   string `json:"group"`
		Version string `json:"version"`
		Kind    string `json:"kind"`
	}
	type def struct {
		GVK []gvk `json:"x-kubernetes-group-version-kind"`
	}
	defs := map[string]def{
		"io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions": {GVK: []gvk{{"extensions", "v1beta1", "DeleteOptions"}}},
	}
	for _, s := range gvks {
		parts := strings.Split(s, "/")
		g := gvk{Version: parts[0], Kind: parts[1]}
		if len(parts) == 3 {
			g = gvk{parts[0], parts[1], parts[2]}
		}
		defs["io.k8s.test."+s] = def{GVK: []gvk{g}}
	}
	raw, err := json.Marshal(map[string]any{"definitions": defs})
	require.NoError(t, err)
	return raw
}

// fakeSource serves local test charts: charts maps "name version" to a dir
// under testdata/charts.
type fakeSource struct {
	root    string // absolute testdata/charts, so a test may change dir
	charts  map[string]string
	swagger map[string][]byte // by kube version; missing means baseAPIs
	values  map[string]error  // by chart name; an entry makes values fail
	reuses  map[string]bool   // by chart name
}

func newFakeSource() *fakeSource {
	root, err := filepath.Abs(filepath.Join("testdata", "charts"))
	if err != nil {
		panic(err)
	}
	return &fakeSource{root: root, charts: map[string]string{
		"metallb 0.15.2": "good",
		"metallb 0.16.1": "good",
		"cilium 1.20.2":  "good",
	}}
}

func (f *fakeSource) source(t *testing.T) chartSource {
	return chartSource{
		pull: func(c software.ChartMetadata, version string) (string, error) {
			dir, ok := f.charts[c.Name+" "+version]
			if !ok {
				return "", errorx.ExternalError.New("not found")
			}
			return filepath.Join(f.root, dir), nil
		},
		swagger: func(kubeVersion string) ([]byte, error) {
			if raw, ok := f.swagger[kubeVersion]; ok {
				if raw == nil {
					return nil, errorx.ExternalError.New("404 Not Found")
				}
				return raw, nil
			}
			return swaggerJSON(t, baseAPIs...), nil
		},
		values: func(chart, version string) (*values.Options, bool, error) {
			if err := f.values[chart]; err != nil {
				return nil, chart != "cilium", err
			}
			if chart == "cilium" {
				return nil, false, nil
			}
			return &values.Options{Values: []string{"replicas=2"}}, true, nil
		},
		reusesRelease: func(chart string) bool { return f.reuses[chart] },
	}
}

func chartCheck(t *testing.T, dir string, f *fakeSource) ([]string, []string) {
	t.Helper()
	cat, err := software.LoadCatalogDir(dir)
	require.NoError(t, err)
	findings, notes := checkCharts(cat, f.source(t))
	return findingStrings(findings), notes
}

func TestCheckCharts_FixturePasses(t *testing.T) {
	findings, notes := chartCheck(t, fixtureWith(t), newFakeSource())
	assert.Empty(t, findings)
	assert.Equal(t, []string{"cilium: not rendered, no values recipe; kubeVersion checked only"}, notes)
}

func TestCheckCharts_Findings(t *testing.T) {
	tests := []struct {
		name  string
		edits []edit
		setup func(t *testing.T, f *fakeSource)
		want  []string
	}{
		{
			name:  "removed built-in API",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.16.1"] = "removed-api" },
			want: []string{
				"chart: metallb 0.16.1 on 1.34.2: renders extensions/v1beta1 Ingress, which Kubernetes 1.34.2 does not serve",
				"chart: metallb 0.16.1 on 1.35.1: renders extensions/v1beta1 Ingress, which Kubernetes 1.35.1 does not serve",
			},
		},
		{
			name: "templates see the minor's own API list",
			setup: func(t *testing.T, f *fakeSource) {
				f.charts["metallb 0.16.1"] = "capabilities"
				without := slices.DeleteFunc(slices.Clone(baseAPIs), func(s string) bool { return s == "policy/v1/PodDisruptionBudget" })
				f.swagger = map[string][]byte{"1.34.2": swaggerJSON(t, without...)}
			},
			want: []string{
				"chart: metallb 0.16.1 on 1.34.2: renders policy/v1beta1 PodDisruptionBudget, which Kubernetes 1.34.2 does not serve",
			},
		},
		{
			name:  "kubeVersion excludes a minor",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.15.2"] = "old-kube" },
			want:  []string{`chart: metallb 0.15.2 on 1.35.1: Chart.yaml kubeVersion "<1.35.0-0" excludes 1.35.1`},
		},
		{
			name: "kubeVersion is checked against every kubelet patch of a minor",
			edits: []edit{{"host-k8s-1.35.yaml",
				"- name: kubelet\n  versions:\n",
				"- name: kubelet\n  versions:\n    1.35.0:\n      binaries: []\n"}},
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.15.2"] = "old-kube" },
			want:  []string{`chart: metallb 0.15.2 on 1.35.1: Chart.yaml kubeVersion "<1.35.0-0" excludes 1.35.0, 1.35.1`},
		},
		{
			name:  "kubeVersion is checked for a chart with no recipe",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["cilium 1.20.2"] = "old-kube" },
			want:  []string{`chart: cilium 1.20.2 on 1.35.1: Chart.yaml kubeVersion "<1.35.0-0" excludes 1.35.1`},
		},
		{
			name:  "a chart with no recipe is not rendered",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["cilium 1.20.2"] = "removed-api" },
		},
		{
			name:  "versions below a minor's minimum are skipped",
			edits: []edit{{"host-k8s-1.35.yaml", "charts: {}", "charts: {metallb: '0.16.1'}"}},
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.15.2"] = "removed-api" },
			want: []string{
				"chart: metallb 0.15.2 on 1.34.2: renders extensions/v1beta1 Ingress, which Kubernetes 1.34.2 does not serve",
			},
		},
		{
			name: "a version is skipped on minors outside its Kubernetes range",
			edits: []edit{{"cilium.yaml",
				"      kubernetes: {min: '1.33', max: '1.36'}\n",
				"      kubernetes: {min: '1.33', max: '1.36'}\n    1.19.0:\n      algorithm: 'sha256'\n      checksum: 'c0'\n      kubernetes: {min: '1.31', max: '1.34'}\n"}},
			setup: func(_ *testing.T, f *fakeSource) { f.charts["cilium 1.19.0"] = "old-kube" },
		},
		{
			name:  "templates render in an upgrade",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.16.1"] = "upgrade-only" },
			want: []string{
				"chart: metallb 0.16.1 on 1.34.2: renders extensions/v1beta1 Ingress, which Kubernetes 1.34.2 does not serve",
				"chart: metallb 0.16.1 on 1.35.1: renders extensions/v1beta1 Ingress, which Kubernetes 1.35.1 does not serve",
			},
		},
		{
			name:  "the items of a list are checked, not the list",
			setup: func(_ *testing.T, f *fakeSource) { f.charts["metallb 0.16.1"] = "list" },
			want: []string{
				"chart: metallb 0.16.1 on 1.34.2: renders extensions/v1beta1 Ingress, which Kubernetes 1.34.2 does not serve",
				"chart: metallb 0.16.1 on 1.35.1: renders extensions/v1beta1 Ingress, which Kubernetes 1.35.1 does not serve",
			},
		},
		{
			name: "a values error for a chart with no recipe",
			setup: func(_ *testing.T, f *fakeSource) {
				f.values = map[string]error{"cilium": errorx.IllegalArgument.New("bad version")}
			},
			want: []string{
				"chart: cilium: values: common.illegal_argument: bad version",
				"chart: cilium 1.20.2 on 1.34.2: values: common.illegal_argument: bad version",
				"chart: cilium 1.20.2 on 1.35.1: values: common.illegal_argument: bad version",
			},
		},
		{
			name:  "pull failure",
			setup: func(_ *testing.T, f *fakeSource) { delete(f.charts, "metallb 0.15.2") },
			want:  []string{"chart: metallb 0.15.2: pull: common.external_error: not found"},
		},
		{
			name:  "swagger failure",
			setup: func(_ *testing.T, f *fakeSource) { f.swagger = map[string][]byte{"1.35.1": nil} },
			want:  []string{"chart: kubernetes 1.35.1: swagger: common.external_error: 404 Not Found"},
		},
		{
			name: "garbled swagger",
			setup: func(_ *testing.T, f *fakeSource) {
				f.swagger = map[string][]byte{"1.35.1": []byte(`{"definitions":{}}`)}
			},
			want: []string{"chart: kubernetes 1.35.1: swagger: common.illegal_format: swagger.json lists no API kinds"},
		},
		{
			name: "values failure",
			setup: func(_ *testing.T, f *fakeSource) {
				f.values = map[string]error{"metallb": errorx.IllegalArgument.New("no values for 0.16.1")}
			},
			want: []string{
				"chart: metallb 0.15.2 on 1.34.2: values: common.illegal_argument: no values for 0.16.1",
				"chart: metallb 0.16.1 on 1.34.2: values: common.illegal_argument: no values for 0.16.1",
				"chart: metallb 0.15.2 on 1.35.1: values: common.illegal_argument: no values for 0.16.1",
				"chart: metallb 0.16.1 on 1.35.1: values: common.illegal_argument: no values for 0.16.1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeSource()
			if tt.setup != nil {
				tt.setup(t, f)
			}
			findings, _ := chartCheck(t, fixtureWith(t, tt.edits...), f)
			if len(tt.want) == 0 {
				assert.Empty(t, findings)
				return
			}
			assert.Equal(t, tt.want, findings)
		})
	}
}

// pkg/semver accepts all of these, so the checks must not rely on it.
var badVersions = []string{"latest", "", "1.16", "v0.16.1"}

func TestCheckCharts_VersionKeyMustBeStrict(t *testing.T) {
	for _, bad := range badVersions {
		t.Run(bad, func(t *testing.T) {
			dir := fixtureWith(t,
				edit{"cluster.yaml", "    0.16.1:\n", "    '" + bad + "':\n      algorithm: 'sha256'\n      checksum: 'm3'\n    0.16.1:\n"},
				edit{"host-k8s-1.35.yaml", "charts: {}", "charts: {metallb: '0.16.1'}"},
			)
			findings, _ := chartCheck(t, dir, newFakeSource())
			assert.Equal(t, []string{
				fmt.Sprintf("chart: metallb %s: common.illegal_format: version %q is not MAJOR.MINOR.PATCH", bad, bad),
			}, findings)
		})
	}
}

func TestCheckCharts_MinimumMustBeStrict(t *testing.T) {
	for _, bad := range badVersions {
		t.Run(bad, func(t *testing.T) {
			dir := fixtureWith(t,
				edit{"cluster.yaml", "    0.16.1:\n", "    '" + bad + "':\n      algorithm: 'sha256'\n      checksum: 'm3'\n    0.16.1:\n"},
				edit{"host-k8s-1.34.yaml", "charts: {}", "charts: {metallb: '" + bad + "'}"},
			)
			findings, _ := chartCheck(t, dir, newFakeSource())
			assert.Equal(t, []string{
				fmt.Sprintf("chart: metallb %s: common.illegal_format: version %q is not MAJOR.MINOR.PATCH", bad, bad),
				fmt.Sprintf("chart: kubernetes 1.34: common.illegal_format: metallb minimum %s, cause: common.illegal_format: version %q is not MAJOR.MINOR.PATCH", bad, bad),
			}, findings)

			cat, err := software.LoadCatalogDir(dir)
			require.NoError(t, err)
			meta, err := cat.GetClusterComponent("metallb")
			require.NoError(t, err)
			_, err = allowedVersions(meta, software.KubernetesMinor{Minor: "1.34", Charts: map[string]software.Version{"metallb": software.Version(bad)}})
			assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
		})
	}
}

func TestCheckCharts_NotesAChartThatReusesReleaseValues(t *testing.T) {
	f := newFakeSource()
	f.reuses = map[string]bool{"metallb": true}
	_, notes := chartCheck(t, fixtureWith(t), f)
	assert.Equal(t, []string{
		"cilium: not rendered, no values recipe; kubeVersion checked only",
		"metallb: rendered with its version's values only; an upgrade also keeps the release's install values",
	}, notes)
}

func TestCheckCharts_RenderFailure(t *testing.T) {
	f := newFakeSource()
	f.charts["metallb 0.16.1"] = "bad-template"
	findings, _ := chartCheck(t, fixtureWith(t), f)
	require.Len(t, findings, 2)
	for _, s := range findings {
		assert.Contains(t, s, "render: ")
		assert.Contains(t, s, "speaker.secret is required")
	}
}

func TestCheckCharts_MissingSubchart(t *testing.T) {
	f := newFakeSource()
	f.charts["metallb 0.16.1"] = "missing-dep"
	findings, _ := chartCheck(t, fixtureWith(t), f)
	require.Len(t, findings, 2)
	for _, s := range findings {
		assert.Contains(t, s, "render: ")
		assert.Contains(t, s, "missing in charts/ directory: sub")
	}
}

func TestMinorWithin(t *testing.T) {
	assert.True(t, minorWithin("1.33", "1.33", "1.36"))
	assert.True(t, minorWithin("1.36", "1.33", "1.36"))
	assert.False(t, minorWithin("1.32", "1.33", "1.36"))
	assert.False(t, minorWithin("1.37", "1.33", "1.36"))
	assert.False(t, minorWithin("bad", "1.33", "1.36"))
}

func TestCheckCharts_IsDeterministic(t *testing.T) {
	f := newFakeSource()
	f.charts["metallb 0.15.2"] = "removed-api"
	f.charts["metallb 0.16.1"] = "old-kube"
	dir := fixtureWith(t)
	first, _ := chartCheck(t, dir, f)
	require.Len(t, first, 3)
	for range 3 {
		again, _ := chartCheck(t, dir, f)
		assert.Equal(t, first, again)
	}
}

func TestParseServedAPIs(t *testing.T) {
	apis, err := parseServedAPIs(swaggerJSON(t, baseAPIs...))
	require.NoError(t, err)
	assert.True(t, apis.versions.Has("apps/v1"))
	assert.True(t, apis.versions.Has("apps/v1/Deployment"))
	assert.True(t, apis.versions.Has("v1/ConfigMap"))
	assert.False(t, apis.versions.Has("extensions/v1beta1"), "meta types must not add groups")

	withOff, err := parseServedAPIs(swaggerJSON(t, "apps/v1/Deployment", "resource.k8s.io/v1beta2/DeviceClass", "storage.k8s.io/v1alpha1/VolumeAttributesClass"))
	require.NoError(t, err)
	assert.False(t, withOff.versions.Has("resource.k8s.io/v1beta2"), "beta APIs are off by default")
	assert.False(t, withOff.versions.Has("storage.k8s.io/v1alpha1"), "alpha APIs are off by default")
	assert.False(t, withOff.serves("resource.k8s.io/v1beta2", "DeviceClass"))

	_, err = parseServedAPIs([]byte("not json"))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat))
	_, err = parseServedAPIs([]byte(`{"definitions":{}}`))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat))
}

func TestServedAPIs_Serves(t *testing.T) {
	apis, err := parseServedAPIs(swaggerJSON(t, baseAPIs...))
	require.NoError(t, err)
	tests := []struct {
		apiVersion, kind string
		want             bool
	}{
		{"v1", "ConfigMap", true},
		{"v1", "PodSecurityPolicy", false},
		{"apps/v1", "Deployment", true},
		{"apps/v1beta2", "Deployment", false},
		{"policy/v1beta1", "PodDisruptionBudget", false},
		{"extensions/v1beta1", "Ingress", false},         // removed group, no dot
		{"example.com/v1", "Widget", true},               // CRD group
		{"settings.k8s.io/v1alpha1", "PodPreset", false}, // removed group with a dot
		{"apiextensions.k8s.io/v1beta1", "CustomResourceDefinition", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, apis.serves(tt.apiVersion, tt.kind), "%s %s", tt.apiVersion, tt.kind)
	}
}

func TestRun_Charts(t *testing.T) {
	f := newFakeSource()
	f.charts["metallb 0.16.1"] = "removed-api"
	opened, closed := false, false
	open := func() (chartSource, func(), error) {
		opened = true
		return f.source(t), func() { closed = true }, nil
	}
	var out bytes.Buffer
	err := run([]string{"check", "-charts", "-dir", fixtureWith(t)}, &out, open)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 catalog problem(s)")
	assert.Contains(t, out.String(), "chart: metallb 0.16.1 on 1.34.2: renders extensions/v1beta1 Ingress")
	assert.Contains(t, out.String(), "note: cilium: not rendered")
	assert.True(t, opened)
	assert.True(t, closed)

	failing := func() (chartSource, func(), error) {
		return chartSource{}, nil, errorx.ExternalError.New("no temp dir")
	}
	err = run([]string{"check", "-charts", "-dir", fixtureWith(t)}, &out, failing)
	assert.ErrorContains(t, err, "no temp dir")
}

func TestRun_ChartsSkippedWhenCatalogDoesNotLoad(t *testing.T) {
	open := func() (chartSource, func(), error) {
		return chartSource{}, func() {}, nil // a zero source panics if used
	}
	dir := fixtureWith(t, edit{"host-k8s-1.34.yaml", "- minor: '1.34'\n  charts: {}\n", ""})
	var out bytes.Buffer
	err := run([]string{"check", "-charts", "-dir", dir}, &out, open)
	require.Error(t, err)
	assert.Contains(t, out.String(), "load: ")
}
