// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// chartFake serves chart digests and Cilium requirements without the network.
type chartFake struct {
	t   *testing.T
	dir string
	// digests by "<chart> <version>"; a missing one is the sha256 of that key.
	digests      map[string]string
	digestErr    error
	requirements map[string]string // by Cilium version; missing is a 404
	charts       *fakeSource
	pulls        []string
}

func newChartFake(t *testing.T, edits ...edit) *chartFake {
	return &chartFake{
		t:            t,
		dir:          fixtureWith(t, edits...),
		digests:      map[string]string{},
		requirements: map[string]string{},
		charts:       newFakeSource(),
	}
}

func fakeDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (f *chartFake) deps() bumpDeps {
	return bumpDeps{
		openCharts: func() (chartSource, func(), error) { return f.charts.source(f.t), func() {}, nil },
		chartDigest: func(c software.ChartMetadata, version string) (string, error) {
			key := c.Name + " " + version
			f.pulls = append(f.pulls, key)
			if f.digestErr != nil {
				return "", f.digestErr
			}
			if d, ok := f.digests[key]; ok {
				return d, nil
			}
			return fakeDigest(key) + "\n", nil
		},
		ciliumRequirements: func(version string) ([]byte, error) {
			doc, ok := f.requirements[version]
			if !ok {
				return nil, errorx.ExternalError.New("get requirements.rst v%s: 404 Not Found", version)
			}
			return []byte(doc), nil
		},
	}
}

func (f *chartFake) chart(name, version string) (string, error) {
	var out bytes.Buffer
	err := bumpChart(f.dir, name, version, f.deps(), &out)
	return out.String(), err
}

func (f *chartFake) cilium(version string) (string, error) {
	var out bytes.Buffer
	err := bumpCilium(f.dir, version, f.deps(), &out)
	return out.String(), err
}

func versionKeys(t *testing.T, dir, file, chart string) []string {
	t.Helper()
	blocks, err := versionBlocks([]byte(readFile(t, filepath.Join(dir, file))), sectionCluster, chart)
	require.NoError(t, err)
	var keys []string
	for _, b := range blocks {
		keys = append(keys, b.Version)
	}
	return keys
}

func TestBumpChart_AddsVersion(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "good"
	before := readFile(t, filepath.Join(f.dir, "cluster.yaml"))

	out, err := f.chart("metallb", "0.16.2")
	require.NoError(t, err, out)

	want := strings.Replace(before, "      checksum: 'm2'\n",
		"      checksum: 'm2'\n    0.16.2:\n      algorithm: 'sha256'\n      checksum: '"+fakeDigest("metallb 0.16.2")+"'\n", 1)
	assert.Equal(t, want, readFile(t, filepath.Join(f.dir, "cluster.yaml")))
	assert.Equal(t, []string{"metallb 0.16.2"}, f.pulls)

	for _, line := range []string{
		"catalog bump chart metallb 0.16.2\nChanged:\n  " + filepath.Join(f.dir, "cluster.yaml") + ": added metallb 0.16.2\n",
		"metallb on each Kubernetes minor:\n  1.34 (1.34.2): 0.15.2 ok; 0.16.1 ok; 0.16.2 ok\n  1.35 (1.35.1): 0.15.2 ok; 0.16.1 ok; 0.16.2 ok\n",
		"metallb 0.16.2 works on:\n  1.34, 1.35\n",
		`To make 0.16.2 the default, set metallb to "0.16.2" under cluster: in defaults.yaml. It must meet the metallb minimum of the default Kubernetes minor (1.35).`,
		"Read the metallb release notes from 0.16.1 (the default) to 0.16.2",
		"Review the diff",
	} {
		assert.Contains(t, out, line)
	}
	assert.NotContains(t, out, "Problems:")
}

func TestBumpChart_RerunChangesNothing(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "good"
	_, err := f.chart("metallb", "0.16.2")
	require.NoError(t, err)
	before := modTimes(t, f.dir)

	out, err := f.chart("metallb", "0.16.2")
	require.NoError(t, err, out)
	assert.Equal(t, before, modTimes(t, f.dir))
	assert.Contains(t, out, "No change.")
	assert.NotContains(t, out, "Review the diff")
	// The default step stays until a person moves the default.
	assert.Contains(t, out, `To make 0.16.2 the default`)
}

func TestBumpChart_KeepsVersionsAscending(t *testing.T) {
	tests := []struct {
		version string
		want    []string
	}{
		{"0.16.0", []string{"0.15.2", "0.16.0", "0.16.1"}},
		{"0.14.0", []string{"0.14.0", "0.15.2", "0.16.1"}},
		{"1.0.0", []string{"0.15.2", "0.16.1", "1.0.0"}},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			f := newChartFake(t)
			f.charts.charts["metallb "+tt.version] = "good"
			out, err := f.chart("metallb", tt.version)
			require.NoError(t, err, out)
			assert.Equal(t, tt.want, versionKeys(t, f.dir, "cluster.yaml", "metallb"))
			_, err = software.LoadCatalogDir(f.dir)
			require.NoError(t, err)
		})
	}
}

func TestBumpChart_OlderThanTheDefault(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.14.0"] = "good"
	out, err := f.chart("metallb", "0.14.0")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Read the metallb 0.14.0 release notes")
	assert.NotContains(t, out, "To make 0.14.0 the default")

	out, err = f.chart("metallb", "0.14.0")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Steps left for a person", "a re-run of a version below the default has no step")
}

func TestBumpChart_ListedWithAnotherDigest(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "good"
	_, err := f.chart("metallb", "0.16.2")
	require.NoError(t, err)
	before := modTimes(t, f.dir)

	f.digests["metallb 0.16.2"] = strings.Repeat("a", 64)
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
	assert.ErrorContains(t, err, "upstream gives sha256 "+strings.Repeat("a", 64)+"; not overwritten")
	assert.Empty(t, out)
	assert.Equal(t, before, modTimes(t, f.dir))
}

func TestBumpChart_Refuses(t *testing.T) {
	ranged := edit{"cluster.yaml", "      checksum: 'm1'\n", "      checksum: 'm1'\n      kubernetes: {min: '1.30', max: '1.35'}\n"}
	tests := []struct {
		name, chart, version string
		edits                []edit
		want                 string
	}{
		{"cilium", "cilium", "1.20.3", nil, "use task bump:cilium"},
		{"solo-operator", "solo-operator", "0.13.0", nil, "use task bump:solo-operator"},
		{"unknown chart", "nginx", "1.0.0", nil, `"nginx" is not a catalog chart; the charts are cilium, metallb`},
		{"empty name", "", "1.0.0", nil, `"" is not a catalog chart`},
		{"a version with a range", "metallb", "0.16.2", []edit{ranged}, "metallb 0.15.2 records a Kubernetes range"},
		{"empty version", "metallb", "", nil, "is not MAJOR.MINOR.PATCH"},
		{"v prefix", "metallb", "v0.16.2", nil, "is not MAJOR.MINOR.PATCH"},
		{"pre-release", "metallb", "0.16.2-rc.1", nil, "is not MAJOR.MINOR.PATCH"},
		{"leading zero", "metallb", "0.16.02", nil, "is not MAJOR.MINOR.PATCH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newChartFake(t, tt.edits...)
			before := modTimes(t, f.dir)
			out, err := f.chart(tt.chart, tt.version)
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
			assert.ErrorContains(t, err, tt.want)
			assert.Empty(t, out)
			assert.Empty(t, f.pulls, "no digest before the arguments pass")
			assert.Equal(t, before, modTimes(t, f.dir))
		})
	}
}

func TestBumpChart_CatalogDoesNotLoad(t *testing.T) {
	f := newChartFake(t, edit{"defaults.yaml", `metallb: "0.16.1"`, `metallb: "9.9.9"`})
	_, err := f.chart("metallb", "0.16.2")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
	assert.ErrorContains(t, err, "does not load")
	assert.Empty(t, f.pulls)
}

func TestBumpChart_BadDigest(t *testing.T) {
	tests := []struct {
		name, digest string
	}{
		{"empty", ""},
		{"short", strings.Repeat("a", 63) + "\n"},
		{"upper case", strings.Repeat("A", 64) + "\n"},
		{"sha256 prefix", "sha256:" + strings.Repeat("a", 64) + "\n"},
		{"two lines", strings.Repeat("a", 64) + "\n" + strings.Repeat("b", 64) + "\n"},
		{"trailing space", strings.Repeat("a", 64) + " \n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newChartFake(t)
			f.digests["metallb 0.16.2"] = tt.digest
			before := modTimes(t, f.dir)
			_, err := f.chart("metallb", "0.16.2")
			assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
			assert.ErrorContains(t, err, "not one line of 64 lowercase hex digits")
			assert.Equal(t, before, modTimes(t, f.dir))
		})
	}
}

func TestBumpChart_DigestFails(t *testing.T) {
	f := newChartFake(t)
	f.digestErr = errorx.ExternalError.New("helm pull: 404")
	before := modTimes(t, f.dir)
	_, err := f.chart("metallb", "0.16.2")
	assert.True(t, errorx.IsOfType(err, errorx.ExternalError), "%v", err)
	assert.ErrorContains(t, err, "digest of metallb 0.16.2")
	assert.NotContains(t, err.Error(), "registry:login", "a classic chart gets no registry hint")
	assert.Equal(t, before, modTimes(t, f.dir))
}

func TestFetchChartDigest_PrivateRegistryHint(t *testing.T) {
	f := newChartFake(t)
	f.digestErr = errorx.ExternalError.New("401 Unauthorized")
	meta := &software.ChartMetadata{Name: "solo-operator", Type: software.ChartTypeOCI, Chart: "oci://ghcr.io/x/y"}
	_, err := fetchChartDigest(f.deps(), meta, "0.13.0")
	assert.ErrorContains(t, err, "a chart on a private registry needs task registry:login:ghcr first")
}

func TestBumpChart_ChartCheckProblems(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.15.2"] = "removed-api"
	f.charts.charts["metallb 0.16.2"] = "good"
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
	assert.Contains(t, out, "Problems:\n  chart: metallb 0.15.2 on 1.34.2: renders")
	assert.Contains(t, out, "Chart minimums for metallb:\n  1.34: '0.16.1' (fails: 0.15.2)\n  1.35: '0.16.1' (fails: 0.15.2)\n")
	assert.Contains(t, out, "Set the metallb minimum for 1.34 to '0.16.1' under charts: in host-k8s-1.34.yaml.")
	assert.Contains(t, versionKeys(t, f.dir, "cluster.yaml", "metallb"), "0.16.2", "the written version stays")
}

func TestBumpChart_OtherChartsProblemsAreNotItsOwn(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "good"
	delete(f.charts.charts, "cilium 1.20.2") // its pull fails
	out, err := f.chart("metallb", "0.16.2")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "cilium")
}

func TestBumpChart_NewVersionNotPulled(t *testing.T) {
	f := newChartFake(t) // the chart source has no metallb 0.16.2
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.Contains(t, out, "chart: metallb 0.16.2: pull: common.external_error: not found")
	assert.Contains(t, out, "metallb 0.16.2 works on:\n  no catalog minor\n")
}

const ciliumCLI = `# SPDX-License-Identifier: Apache-2.0

host:

- name: cilium
  versions:
    0.20.1:
      binaries:
        - name: 'cilium'
          url: 'https://example.com/cilium-{{.VERSION}}'
          linux:
            amd64:
              algorithm: 'sha256'
              checksum: 'cli'
`

func newCiliumFake(t *testing.T) *chartFake {
	f := newChartFake(t, edit{"defaults.yaml", "host:\n", "host:\n  cilium: \"0.20.1\"\n"})
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "host-tools.yaml"), []byte(ciliumCLI), 0o644))
	f.requirements["1.20.3"] = requirementsDoc("* 1.33", "* 1.34", "* 1.35", "* 1.36")
	f.requirements["1.21.0"] = requirementsDoc("* 1.34", "* 1.35", "* 1.36", "* 1.37")
	f.requirements["1.19.5"] = requirementsDoc("* 1.31", "* 1.32", "* 1.33", "* 1.34")
	for _, v := range []string{"1.20.3", "1.21.0", "1.19.5"} {
		f.charts.charts["cilium "+v] = "good"
	}
	return f
}

func ciliumDefault(t *testing.T, dir string) string {
	t.Helper()
	cat, err := software.LoadCatalogDir(dir)
	require.NoError(t, err)
	c, err := cat.GetClusterComponent(software.CiliumComponentName)
	require.NoError(t, err)
	return string(c.Default)
}

func TestBumpCilium_NewMinor(t *testing.T) {
	f := newCiliumFake(t)
	before := readFile(t, filepath.Join(f.dir, defaultsFile))
	out, err := f.cilium("1.21.0")
	require.NoError(t, err, out)

	assert.Contains(t, readFile(t, filepath.Join(f.dir, "cilium.yaml")),
		"      kubernetes: {min: '1.33', max: '1.36'}\n    1.21.0:\n      algorithm: 'sha256'\n      checksum: '"+fakeDigest("cilium 1.21.0")+"'\n      kubernetes: {min: '1.34', max: '1.37'}\n")
	assert.Equal(t, before, readFile(t, filepath.Join(f.dir, defaultsFile)), "a new minor leaves the default alone")
	for _, line := range []string{
		"cilium on each Kubernetes minor:\n  1.34 (1.34.2): 1.20.2 ok; 1.21.0 ok\n",
		"Cilium 1.21 is new to the catalog. kube cluster upgrade runs cilium upgrade with the cilium CLI 0.20.1",
		"https://docs.cilium.io/en/v1.21/operations/upgrade/",
		`To make 1.21.0 the default, set cilium to "1.21.0" under cluster: in defaults.yaml. Its range 1.34 to 1.37 must include the default Kubernetes minor (1.35).`,
	} {
		assert.Contains(t, out, line)
	}

	// A re-run changes nothing and keeps the steps.
	snapshot := modTimes(t, f.dir)
	out, err = f.cilium("1.21.0")
	require.NoError(t, err, out)
	assert.Equal(t, snapshot, modTimes(t, f.dir))
	assert.Contains(t, out, "No change.")
	assert.Contains(t, out, "Cilium 1.21 is new to the catalog")
}

func TestBumpCilium_PatchOnTheDefaultMinorMovesTheDefault(t *testing.T) {
	f := newCiliumFake(t)
	out, err := f.cilium("1.20.3")
	require.NoError(t, err, out)
	assert.Equal(t, "1.20.3", ciliumDefault(t, f.dir))
	assert.Contains(t, out, filepath.Join(f.dir, defaultsFile)+": cilium 1.20.2 -> 1.20.3")
	assert.Contains(t, readFile(t, filepath.Join(f.dir, defaultsFile)), `cilium: "1.20.3"`, "quoting kept")
	assert.NotContains(t, out, "is new to the catalog")

	snapshot := modTimes(t, f.dir)
	out, err = f.cilium("1.20.3")
	require.NoError(t, err, out)
	assert.Equal(t, snapshot, modTimes(t, f.dir))
	assert.Contains(t, out, "No change.")
}

func TestBumpCilium_StoppedBeforeTheDefaultMoved(t *testing.T) {
	f := newCiliumFake(t)
	defaults := readFile(t, filepath.Join(f.dir, defaultsFile))
	_, err := f.cilium("1.20.3")
	require.NoError(t, err)
	// As if the run stopped after writing cilium.yaml.
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, defaultsFile), []byte(defaults), 0o644))

	out, err := f.cilium("1.20.3")
	require.NoError(t, err, out)
	assert.Equal(t, "1.20.3", ciliumDefault(t, f.dir))
	assert.Contains(t, out, "Changed:\n  "+filepath.Join(f.dir, defaultsFile)+": cilium 1.20.2 -> 1.20.3\n")
	assert.NotContains(t, out, "added cilium")
}

func TestBumpCilium_LowerMinorLeavesTheDefault(t *testing.T) {
	f := newCiliumFake(t)
	out, err := f.cilium("1.19.5")
	require.NoError(t, err, out)
	assert.Equal(t, "1.20.2", ciliumDefault(t, f.dir))
	assert.Equal(t, []string{"1.19.5", "1.20.2"}, versionKeys(t, f.dir, "cilium.yaml", "cilium"))
	assert.Contains(t, out, "cilium: clusters upgrading on Cilium 1.19 now go to 1.19.5")
	assert.NotContains(t, out, "To make 1.19.5 the default")
}

func TestBumpCilium_ListedWithAnotherRangeOrDigest(t *testing.T) {
	t.Run("range", func(t *testing.T) {
		f := newCiliumFake(t)
		_, err := f.cilium("1.20.3")
		require.NoError(t, err)
		snapshot := modTimes(t, f.dir)
		f.requirements["1.20.3"] = requirementsDoc("* 1.34", "* 1.35", "* 1.36")
		_, err = f.cilium("1.20.3")
		assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
		assert.ErrorContains(t, err, "with Kubernetes 1.33 to 1.36, but requirements.rst at v1.20.3 lists 1.34 to 1.36; not overwritten")
		assert.Equal(t, snapshot, modTimes(t, f.dir))
	})
	t.Run("digest", func(t *testing.T) {
		f := newCiliumFake(t)
		f.digests["cilium 1.20.2"] = strings.Repeat("b", 64)
		f.requirements["1.20.2"] = f.requirements["1.20.3"]
		snapshot := modTimes(t, f.dir)
		_, err := f.cilium("1.20.2")
		assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
		assert.ErrorContains(t, err, "the catalog has cilium 1.20.2 with sha256 c1")
		assert.Equal(t, snapshot, modTimes(t, f.dir))
	})
}

func TestBumpCilium_RequirementsFail(t *testing.T) {
	tests := []struct {
		name, version, doc, want string
		typ                      *errorx.Type
	}{
		{"no tag", "1.22.0", "", "read requirements.rst at Cilium v1.22.0", errorx.ExternalError},
		{"bad list", "1.20.3", requirementsDoc("* 1.33", "* 1.35"), "1.35 follows 1.33", errorx.IllegalFormat},
		{"no section", "1.20.3", "Requirements\n============\n", `no "Kubernetes Version" heading`, errorx.IllegalFormat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCiliumFake(t)
			if tt.doc != "" {
				f.requirements[tt.version] = tt.doc
			}
			snapshot := modTimes(t, f.dir)
			_, err := f.cilium(tt.version)
			assert.True(t, errorx.IsOfType(err, tt.typ), "%v", err)
			assert.ErrorContains(t, err, tt.want)
			assert.Empty(t, f.pulls, "no digest before the range is read")
			assert.Equal(t, snapshot, modTimes(t, f.dir))
		})
	}
}

// The block has the form task chart-checksums -write rewrites: a version key
// line, then single-quoted algorithm and checksum lines.
func TestInsertChartVersion_Format(t *testing.T) {
	data := []byte("cluster:\n- name: x\n  versions:\n    1.0.0:\n      algorithm: 'sha256'\n      checksum: 'a'\n")
	blocks, err := versionBlocks(data, sectionCluster, "x")
	require.NoError(t, err)
	got, err := insertChartVersion(data, blocks, chartBump{meta: &software.ChartMetadata{Name: "x"}, version: "1.1.0", digest: "d"})
	require.NoError(t, err)
	assert.Equal(t, "cluster:\n- name: x\n  versions:\n    1.0.0:\n      algorithm: 'sha256'\n      checksum: 'a'\n    1.1.0:\n      algorithm: 'sha256'\n      checksum: 'd'\n", string(got))
}

func TestBumpChart_NewVersionFailsWhereOlderOnesPass(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "removed-api"
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.Contains(t, out, "1.34: no minimum fits; the newest checked version 0.16.2 fails, while 0.15.2, 0.16.1 pass")
	assert.Contains(t, out, "metallb 0.16.2 fails on 1.34 while 0.15.2, 0.16.1 pass there. A minimum cannot leave out a version above it")
	assert.Contains(t, out, "metallb 0.16.2 works on:\n  no catalog minor\n")
	assert.NotContains(t, out, "No catalog version of metallb passes")
	assert.NotContains(t, out, "none; every checked version")
}

func TestBumpChart_NoVersionPasses(t *testing.T) {
	f := newChartFake(t)
	for _, v := range []string{"0.15.2", "0.16.1", "0.16.2"} {
		f.charts.charts["metallb "+v] = "removed-api"
	}
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.Contains(t, out, "1.34: none; every checked version fails (0.15.2, 0.16.1, 0.16.2)")
	assert.Contains(t, out, "No catalog version of metallb passes on 1.34 (failing: 0.15.2, 0.16.1, 0.16.2).")
}

// A failure that stops a whole minor from being checked belongs to every
// chart's bump, not only to the chart it was found on.
func TestBumpChart_KeepsMinorWideProblems(t *testing.T) {
	f := newChartFake(t)
	f.charts.charts["metallb 0.16.2"] = "good"
	f.charts.swagger = map[string][]byte{"1.34.2": nil} // a 404
	out, err := f.chart("metallb", "0.16.2")
	require.Error(t, err)
	assert.Contains(t, out, "chart: kubernetes 1.34.2: swagger: common.external_error: 404 Not Found")
	assert.Contains(t, out, "metallb 0.16.2 works on:\n  1.35\n")
}

func TestBumpCilium_FailingPatchDoesNotMoveTheDefault(t *testing.T) {
	tests := []struct {
		name  string
		chart string // the fake chart for cilium 1.20.3; "" means its pull fails
	}{
		{"kubeVersion excludes a minor", "old-kube"},
		{"pull fails", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCiliumFake(t)
			if tt.chart == "" {
				delete(f.charts.charts, "cilium 1.20.3")
			} else {
				f.charts.charts["cilium 1.20.3"] = tt.chart
			}
			defaults := readFile(t, filepath.Join(f.dir, defaultsFile))
			out, err := f.cilium("1.20.3")
			require.Error(t, err)
			assert.Equal(t, defaults, readFile(t, filepath.Join(f.dir, defaultsFile)))
			assert.Equal(t, "1.20.2", ciliumDefault(t, f.dir))
			assert.Contains(t, out, "Cilium 1.20.3 is the newest 1.20 patch, so upgrades go to it, but it did not pass the chart checks above, so the default stays 1.20.2.")
			assert.NotContains(t, out, "cilium 1.20.2 -> 1.20.3")

			// Once it passes, a re-run moves the default.
			f.charts.charts["cilium 1.20.3"] = "good"
			out, err = f.cilium("1.20.3")
			require.NoError(t, err, out)
			assert.Equal(t, "1.20.3", ciliumDefault(t, f.dir))
			assert.Contains(t, out, "Changed:\n  "+filepath.Join(f.dir, defaultsFile)+": cilium 1.20.2 -> 1.20.3\n")
		})
	}
}

func TestBumpCilium_NoChartSourceDoesNotMoveTheDefault(t *testing.T) {
	f := newCiliumFake(t)
	d := f.deps()
	d.openCharts = func() (chartSource, func(), error) { return chartSource{}, nil, errorx.ExternalError.New("no helm") }
	var out bytes.Buffer
	err := bumpCilium(f.dir, "1.20.3", d, &out)
	require.Error(t, err)
	assert.Equal(t, "1.20.2", ciliumDefault(t, f.dir))
	assert.Contains(t, out.String(), "chart: source: common.external_error: no helm")
	assert.Contains(t, out.String(), "the default stays 1.20.2")
}

// A comment above the next version stays with it, and one inside a version
// stays inside that version.
func TestInsertChartVersion_KeepsComments(t *testing.T) {
	data := []byte(strings.Join([]string{
		"cluster:",
		"- name: x",
		"  versions:",
		"    1.0.0:",
		"      algorithm: 'sha256'",
		"      # pinned for the 1.33 hosts",
		"      checksum: 'a'",
		"",
		"    # the release for 1.36",
		"    2.0.0:",
		"      algorithm: 'sha256'",
		"      checksum: 'b'",
		"",
	}, "\n"))
	blocks, err := versionBlocks(data, sectionCluster, "x")
	require.NoError(t, err)
	got, err := insertChartVersion(data, blocks, chartBump{meta: &software.ChartMetadata{Name: "x"}, version: "1.1.0", digest: "d"})
	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		"cluster:",
		"- name: x",
		"  versions:",
		"    1.0.0:",
		"      algorithm: 'sha256'",
		"      # pinned for the 1.33 hosts",
		"      checksum: 'a'",
		"    1.1.0:",
		"      algorithm: 'sha256'",
		"      checksum: 'd'",
		"",
		"    # the release for 1.36",
		"    2.0.0:",
		"      algorithm: 'sha256'",
		"      checksum: 'b'",
		"",
	}, "\n"), string(got))
}
