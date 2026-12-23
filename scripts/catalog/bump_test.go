// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// noNetwork fails a test that reaches any bump dependency.
func noNetwork(t *testing.T) bumpDeps {
	fail := func(string) ([]byte, error) { t.Fatal("fetched before the arguments were checked"); return nil, nil }
	return bumpDeps{
		kubernetesPatch:   fail,
		crioPatch:         fail,
		fillHostChecksums: func(string, string) error { t.Fatal("filled before the arguments were checked"); return nil },
		openCharts:        noCharts,
		chartDigest: func(software.ChartMetadata, string) (string, error) {
			t.Fatal("pulled a chart before the arguments were checked")
			return "", nil
		},
		ciliumRequirements: fail,
	}
}

// repoRootWith makes a working dir with go.mod and the fixture catalog at
// pkg/software/catalog, and changes into it.
func repoRootWith(t *testing.T) {
	src := fixtureWith(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, catalogDir), 0o755))
	files, err := filepath.Glob(filepath.Join(src, "*.yaml"))
	require.NoError(t, err)
	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, catalogDir, filepath.Base(f)), data, 0o644))
	}
	t.Chdir(root)
}

func TestRunBump_RejectsBadArguments(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no kind", nil, "no bump kind"},
		{"unknown kind", []string{"helm"}, `unknown bump kind "helm"`},
		{"no minor", []string{"kubernetes"}, "want one MINOR"},
		{"two minors", []string{"kubernetes", "1.36", "1.37"}, "want one MINOR"},
		{"dir flag", []string{"kubernetes", "-dir", "x", "1.36"}, "flag provided but not defined: -dir"},
		{"empty minor", []string{"kubernetes", ""}, "is not MAJOR.MINOR"},
		{"one part", []string{"kubernetes", "1"}, "is not MAJOR.MINOR"},
		{"patch", []string{"kubernetes", "1.36.0"}, "is not MAJOR.MINOR"},
		{"v prefix", []string{"kubernetes", "v1.36"}, "is not MAJOR.MINOR"},
		{"leading zero", []string{"kubernetes", "01.36"}, "is not MAJOR.MINOR"},
		{"letters", []string{"kubernetes", "1.x"}, "is not MAJOR.MINOR"},
		{"gap", []string{"kubernetes", "1.37"}, "not the next minor 1.36"},
		{"below the lowest", []string{"kubernetes", "1.33"}, "below the lowest catalog minor 1.34"},
		{"chart: no arguments", []string{"chart"}, "want NAME and VERSION"},
		{"chart: no version", []string{"chart", "metallb"}, "want NAME and VERSION"},
		{"chart: three arguments", []string{"chart", "metallb", "0.16.2", "0.16.3"}, "want NAME and VERSION"},
		{"chart: empty version", []string{"chart", "metallb", ""}, "is not MAJOR.MINOR.PATCH"},
		{"chart: v prefix", []string{"chart", "metallb", "v0.16.2"}, "is not MAJOR.MINOR.PATCH"},
		{"chart: minor only", []string{"chart", "metallb", "0.16"}, "is not MAJOR.MINOR.PATCH"},
		{"chart: pre-release", []string{"chart", "metallb", "0.16.2-rc.1"}, "is not MAJOR.MINOR.PATCH"},
		{"chart: leading zero", []string{"chart", "metallb", "0.016.2"}, "is not MAJOR.MINOR.PATCH"},
		{"chart: unknown", []string{"chart", "nginx", "1.0.0"}, `"nginx" is not a catalog chart; the charts are cilium, metallb`},
		{"chart: cilium", []string{"chart", "cilium", "1.20.3"}, "use task bump:cilium"},
		{"chart: solo-operator", []string{"chart", "solo-operator", "0.13.0"}, "use task bump:solo-operator"},
		{"cilium: no version", []string{"cilium"}, "want one VERSION"},
		{"cilium: two versions", []string{"cilium", "1.20.3", "1.20.4"}, "want one VERSION"},
		{"cilium: pre-release", []string{"cilium", "1.21.0-pre.5"}, "is not MAJOR.MINOR.PATCH"},
		{"cilium: v prefix", []string{"cilium", "v1.21.0"}, "is not MAJOR.MINOR.PATCH"},
		{"cilium: minor only", []string{"cilium", "1.21"}, "is not MAJOR.MINOR.PATCH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoRootWith(t)
			var out bytes.Buffer
			err := run(append([]string{"bump"}, tt.args...), &out, noCharts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
			assert.Empty(t, out.String())
		})
	}
}

// run's bump case uses the network deps, so these checks go through runBump
// with deps that fail the test if reached.
func TestRunBump_NeedsTheRepoRoot(t *testing.T) {
	t.Run("no go.mod", func(t *testing.T) {
		t.Chdir(t.TempDir())
		err := runBump([]string{"kubernetes", "1.36"}, &bytes.Buffer{}, noNetwork(t))
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
		assert.ErrorContains(t, err, "run from the repo root")
	})
	t.Run("no catalog dir", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644))
		t.Chdir(dir)
		err := runBump([]string{"kubernetes", "1.36"}, &bytes.Buffer{}, noNetwork(t))
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
		assert.ErrorContains(t, err, catalogDir+"; run from the repo root")
	})
	t.Run("catalog dir is a file", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg", "software"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, catalogDir), nil, 0o644))
		t.Chdir(dir)
		err := runBump([]string{"kubernetes", "1.36"}, &bytes.Buffer{}, noNetwork(t))
		assert.ErrorContains(t, err, "is not a directory")
	})
	t.Run("help", func(t *testing.T) {
		assert.NoError(t, runBump([]string{"kubernetes", "-h"}, &bytes.Buffer{}, noNetwork(t)))
	})
}

func TestRunBump_UsesTheCatalogUnderTheWorkingDir(t *testing.T) {
	f := newFakeBump(t, catalogDir)
	repoRootWith(t)
	f.crio["1.34"] = "v1.34.4\n"
	var out bytes.Buffer
	require.NoError(t, runBump([]string{"kubernetes", "1.34"}, &out, f.deps()), out.String())
	assert.Contains(t, out.String(), filepath.Join(catalogDir, "host-k8s-1.34.yaml")+": added cri-o 1.34.4")
	assert.Equal(t, []string{"cri-o 1.34.4"}, f.fills)
}

func TestFetchPatchFile_RejectsBadMinor(t *testing.T) {
	_, err := fetchPatchFile(kubernetesPatchURL, "1.37/../x")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
}

func TestReport_Print(t *testing.T) {
	r := report{title: "catalog bump kubernetes 1.37"}
	var out bytes.Buffer
	r.print(&out)
	assert.Equal(t, "catalog bump kubernetes 1.37\nNo change.\n", out.String())

	r.changed = []string{"a.yaml: new"}
	r.section("Checks", "x: ok")
	r.section("Empty")
	r.findings = []finding{{"chart", "x", "bad"}}
	r.notes = []string{"n"}
	r.steps = []string{"first", "second"}
	out.Reset()
	r.print(&out)
	assert.Equal(t, `catalog bump kubernetes 1.37
Changed:
  a.yaml: new
Checks:
  x: ok
Problems:
  chart: x: bad
Notes:
  n
Steps left for a person:
  1. first
  2. second
`, out.String())
}

func TestProposeMinimum(t *testing.T) {
	res := func(v, skipped string, problems ...string) chartResult {
		return chartResult{Chart: "metallb", Version: v, Minor: "1.37", Skipped: skipped, Problems: problems}
	}
	tests := []struct {
		name    string
		results []chartResult
		want    proposedMinimum
	}{
		{"nothing", nil, proposedMinimum{}},
		{"all pass", []chartResult{res("0.15.2", ""), res("0.16.1", "")}, proposedMinimum{Passing: []string{"0.15.2", "0.16.1"}}},
		{"old one fails", []chartResult{res("0.14.0", ""), res("0.15.2", "", "bad"), res("0.16.1", "")},
			proposedMinimum{Minimum: "0.16.1", Failing: []string{"0.15.2"}, Passing: []string{"0.14.0", "0.16.1"}}},
		{"the newest fails while an older one passes", []chartResult{res("0.16.1", ""), res("0.16.2", "", "bad")},
			proposedMinimum{Failing: []string{"0.16.2"}, Passing: []string{"0.16.1"}, NewestFails: true}},
		{"an old one and the newest fail, the middle passes", []chartResult{res("0.15.2", "", "bad"), res("0.16.1", ""), res("0.16.2", "", "bad")},
			proposedMinimum{Failing: []string{"0.15.2", "0.16.2"}, Passing: []string{"0.16.1"}, NewestFails: true}},
		{"every checked version fails", []chartResult{res("0.15.2", "", "bad"), res("0.16.1", "", "bad")},
			proposedMinimum{Failing: []string{"0.15.2", "0.16.1"}, NoneWorks: true}},
		{"skipped versions do not count", []chartResult{res("0.15.2", "", "bad"), res("0.16.0", "below the minimum"), res("0.16.1", "")},
			proposedMinimum{Minimum: "0.16.1", Failing: []string{"0.15.2"}, Passing: []string{"0.16.1"}}},
		{"all skipped", []chartResult{res("0.15.2", "not pulled")}, proposedMinimum{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := proposeMinimum(tt.results)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	_, err := proposeMinimum([]chartResult{res("0.15.2", ""), {Chart: "alloy", Version: "1.0.0", Minor: "1.37"}})
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
}

func TestChartResults_ScopedToMinors(t *testing.T) {
	cat := mustLoadDir(t, fixtureWith(t))
	results, findings, _ := chartResults(cat, newFakeSource().source(t), []string{"1.35"})
	assert.Empty(t, findings)
	require.NotEmpty(t, results)
	for _, r := range results {
		assert.Equal(t, "1.35", r.Minor)
		assert.Equal(t, "1.35.1", r.KubeVersion)
	}

	_, findings, _ = chartResults(cat, newFakeSource().source(t), []string{"1.40"})
	assert.Equal(t, []string{"chart: kubernetes: common.illegal_argument: minor 1.40 is not in the catalog"}, findingStrings(findings))
}

func TestChartResults_SkippedReasons(t *testing.T) {
	dir := fixtureWith(t, edit{"host-k8s-1.35.yaml", "charts: {}", "charts: {metallb: '0.16.1'}"})
	f := newFakeSource()
	delete(f.charts, "cilium 1.20.2")
	results, findings, _ := chartResults(mustLoadDir(t, dir), f.source(t), []string{"1.35"})
	assert.Equal(t, []string{"chart: cilium 1.20.2: pull: common.external_error: not found"}, findingStrings(findings))
	assert.Equal(t, []chartResult{
		{Chart: "cilium", Version: "1.20.2", Minor: "1.35", KubeVersion: "1.35.1", Skipped: "not pulled"},
		{Chart: "metallb", Version: "0.15.2", Minor: "1.35", KubeVersion: "1.35.1", Skipped: "below the 1.35 minimum 0.16.1"},
		{Chart: "metallb", Version: "0.16.1", Minor: "1.35", KubeVersion: "1.35.1"},
	}, results)
}

func mustLoadDir(t *testing.T, dir string) *software.InfrastructureCatalog {
	t.Helper()
	cat, err := software.LoadCatalogDir(dir)
	require.NoError(t, err)
	return cat
}
