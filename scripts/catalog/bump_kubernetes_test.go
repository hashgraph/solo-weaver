// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// fakeBump serves upstream patches by minor and fills checksums in dir the way
// task host-checksums does, without the network.
type fakeBump struct {
	t        *testing.T
	dir      string
	kube     map[string]string // minor -> body of stable-<minor>.txt
	crio     map[string]string
	fetchErr map[string]error // "kube 1.36" or "crio 1.36"
	fillErr  error
	// fillNoop makes a fill report success without filling.
	fillNoop bool
	fills    []string
	charts   *fakeSource
}

func newFakeBump(t *testing.T, dir string) *fakeBump {
	return &fakeBump{
		t:        t,
		dir:      dir,
		kube:     map[string]string{"1.34": "v1.34.2\n", "1.35": "v1.35.1\n"},
		crio:     map[string]string{"1.34": "v1.34.3\n", "1.35": "v1.35.2\n"},
		fetchErr: map[string]error{},
		charts:   newFakeSource(),
	}
}

func (f *fakeBump) deps() bumpDeps {
	fetch := func(kind string, bodies map[string]string) func(string) ([]byte, error) {
		return func(minor string) ([]byte, error) {
			if err := f.fetchErr[kind+" "+minor]; err != nil {
				return nil, err
			}
			body, ok := bodies[minor]
			if !ok {
				return nil, errorx.ExternalError.New("get %s %s: 404 Not Found", kind, minor)
			}
			return []byte(body), nil
		}
	}
	return bumpDeps{
		kubernetesPatch:   fetch("kube", f.kube),
		crioPatch:         fetch("crio", f.crio),
		fillHostChecksums: f.fill,
		openCharts: func() (chartSource, func(), error) {
			return f.charts.source(f.t), func() {}, nil
		},
	}
}

// fill writes '<name>-<version>' into every empty checksum of the block.
func (f *fakeBump) fill(name, version string) error {
	f.fills = append(f.fills, name+" "+version)
	if f.fillErr != nil {
		return f.fillErr
	}
	if f.fillNoop {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(f.dir, "host-k8s-*.yaml"))
	require.NoError(f.t, err)
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(f.t, err)
		blocks, err := versionBlocks(data, sectionHost, name)
		require.NoError(f.t, err)
		for _, b := range blocks {
			if b.Version != version {
				continue
			}
			lines := splitLines(data)
			for i := b.Key; i < b.End; i++ {
				lines[i] = strings.Replace(lines[i], "checksum: ''", fmt.Sprintf("checksum: '%s-%s'", name, version), 1)
			}
			require.NoError(f.t, os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o644))
			return nil
		}
	}
	f.t.Fatalf("fill: no block %s %s", name, version)
	return nil
}

func (f *fakeBump) run(minor string) (string, error) {
	var out bytes.Buffer
	err := bumpKubernetes(f.dir, minor, f.deps(), &out)
	return out.String(), err
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func blankChecksums(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = checksumValueRE.ReplaceAllString(l, "${1}''${2}")
	}
	return strings.Join(lines, "\n")
}

// modTimes records each catalog file's content and modification time.
func modTimes(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range files {
		info, err := os.Stat(f)
		require.NoError(t, err)
		out[filepath.Base(f)] = info.ModTime().String() + "\n" + readFile(t, f)
	}
	return out
}

func TestBumpKubernetes_NewMinor(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.36"] = "v1.36.4\n"
	f.crio["1.36"] = "v1.36.5\n"
	defaults := readFile(t, filepath.Join(dir, defaultsFile))

	out, err := f.run("1.36")
	require.NoError(t, err, out)

	golden := readFile(t, filepath.Join("testdata", "bump", "host-k8s-1.36.yaml"))
	got := readFile(t, filepath.Join(dir, "host-k8s-1.36.yaml"))
	assert.Equal(t, golden, blankChecksums(got), "file layout")
	for _, want := range []string{"checksum: 'cri-o-1.36.5'", "checksum: 'kubelet-1.36.4'", "checksum: 'kubeadm-1.36.4'", "checksum: 'kubectl-1.36.4'"} {
		assert.Contains(t, got, want)
	}
	assert.Equal(t, []string{"cri-o 1.36.5", "kubelet 1.36.4", "kubeadm 1.36.4", "kubectl 1.36.4"}, f.fills)
	assert.Equal(t, defaults, readFile(t, filepath.Join(dir, defaultsFile)), "a new minor does not move the defaults")
	assert.Contains(t, out, "host-k8s-1.36.yaml: new file: cri-o 1.36.5, kubelet 1.36.4, kubeadm 1.36.4, kubectl 1.36.4")
	assert.Contains(t, out, "Chart checks on Kubernetes 1.36.4:\n  cilium 1.20.2: ok\n  metallb 0.15.2: ok\n  metallb 0.16.1: ok\n")
	assert.Contains(t, out, `To make 1.36 the default, set cri-o to "1.36.5" and kubelet, kubeadm and kubectl to "1.36.4"`)
	assert.Contains(t, out, "CHANGELOG-1.36.md")
	assert.NotContains(t, out, "Problems:")
	assert.Empty(t, findingStrings(checkCatalog(dir)))
}

func TestBumpKubernetes_ReRunChangesNothing(t *testing.T) {
	for _, minor := range []string{"1.36", "1.35"} {
		t.Run(minor, func(t *testing.T) {
			dir := fixtureWith(t)
			f := newFakeBump(t, dir)
			f.kube["1.36"], f.crio["1.36"] = "v1.36.4\n", "v1.36.5\n"
			f.kube["1.35"] = "v1.35.3\n"
			first, err := f.run(minor)
			require.NoError(t, err, first)
			require.NotEmpty(t, f.fills)

			before := modTimes(t, dir)
			f.fills = nil
			out, err := f.run(minor)
			require.NoError(t, err, out)
			assert.Empty(t, f.fills, "nothing to fill")
			assert.Equal(t, before, modTimes(t, dir), "no file rewritten")
			assert.Contains(t, out, "No change.")
			assert.NotContains(t, out, "Review the diff")
			if minor == "1.36" {
				assert.Contains(t, out, "Review the charts: minimums in host-k8s-1.36.yaml against", "steps stay until 1.36 is the default")
				assert.Contains(t, out, `To make 1.36 the default`)
			} else {
				assert.NotContains(t, out, "To make")
			}

			again, err := f.run(minor)
			require.NoError(t, err)
			assert.Equal(t, out, again, "the report is deterministic")
		})
	}
}

func TestBumpKubernetes_NewMinorWithoutCilium(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.36"], f.crio["1.36"] = "v1.36.4\n", "v1.36.5\n"
	f.kube["1.37"], f.crio["1.37"] = "v1.37.4\n", "v1.37.5\n"
	out, err := f.run("1.36")
	require.NoError(t, err, out)

	out, err = f.run("1.37")
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState))
	assert.FileExists(t, filepath.Join(dir, "host-k8s-1.37.yaml"), "the file stays for a re-run")
	assert.Contains(t, out, "upgrade-ladder: up to 1.37.4: common.illegal_format: no Cilium rung supports both Kubernetes 1.36 and 1.37")
	assert.Contains(t, out, "1. Add a Cilium version whose tested range covers Kubernetes 1.36 and 1.37 (task bump:cilium). "+
		"The newest catalog Cilium, 1.20.2, supports 1.33 to 1.36, so this needs Cilium 1.21 or later.")
	assert.Contains(t, out, "cilium 1.20.2: skipped, its Kubernetes range 1.33 to 1.36 leaves out 1.37")
}

func TestBumpKubernetes_PatchOnDefaultMinorMovesDefaults(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.35"] = "v1.35.3\n"
	f.crio["1.35"] = "v1.35.4\n"
	before := readFile(t, filepath.Join(dir, "host-k8s-1.35.yaml"))

	out, err := f.run("1.35")
	require.NoError(t, err, out)

	got := readFile(t, filepath.Join(dir, "host-k8s-1.35.yaml"))
	for _, name := range []string{"cri-o", "kubelet", "kubeadm", "kubectl"} {
		blocks, err := versionBlocks([]byte(got), sectionHost, name)
		require.NoError(t, err)
		require.Len(t, blocks, 2, name)
	}
	without := []byte(got)
	for _, name := range []string{"cri-o", "kubelet", "kubeadm", "kubectl"} {
		blocks, err := versionBlocks(without, sectionHost, name)
		require.NoError(t, err)
		b := blocks[1]
		lines := splitLines(without)
		without = []byte(strings.Join(append(lines[:b.Start:b.Start], lines[b.End:]...), "\n"))
	}
	assert.Equal(t, before, string(without), "only the new blocks are added")
	assert.Contains(t, got, "    1.35.1:\n      binaries:\n        - name: 'kubelet'", "the old patch stays")
	assert.Equal(t, `# SPDX-License-Identifier: Apache-2.0

host:
  cri-o: "1.35.4"
  kubelet: "1.35.3"
  kubeadm: "1.35.3"
  kubectl: "1.35.3"

cluster:
  cilium: "1.20.2"
  metallb: "0.16.1"
`, readFile(t, filepath.Join(dir, defaultsFile)))
	assert.Contains(t, out, "defaults.yaml: cri-o 1.35.2 -> 1.35.4, kubelet 1.35.1 -> 1.35.3, kubeadm 1.35.1 -> 1.35.3, kubectl 1.35.1 -> 1.35.3")
	assert.Contains(t, out, "host-k8s-1.35.yaml: added cri-o 1.35.4, kubelet 1.35.3, kubeadm 1.35.3, kubectl 1.35.3")
	assert.Contains(t, out, "Read the cri-o v1.35.4 release notes")
	assert.Empty(t, findingStrings(checkCatalog(dir)))
}

func TestBumpKubernetes_CrioPatchOnOtherMinor(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.crio["1.34"] = "v1.34.4\n"
	defaults := readFile(t, filepath.Join(dir, defaultsFile))

	out, err := f.run("1.34")
	require.NoError(t, err, out)
	assert.Equal(t, []string{"cri-o 1.34.4"}, f.fills)
	assert.Equal(t, defaults, readFile(t, filepath.Join(dir, defaultsFile)), "1.34 is not the default minor")
	assert.Contains(t, out, "host-k8s-1.34.yaml: added cri-o 1.34.4\n")
}

func TestBumpKubernetes_RefusesWithoutWriting(t *testing.T) {
	tests := []struct {
		name  string
		minor string
		setup func(f *fakeBump)
		want  string
		typ   *errorx.Type
	}{
		{"upstream older than the catalog", "1.35", func(f *fakeBump) { f.kube["1.35"] = "v1.35.0\n" },
			"upstream's latest kubelet patch 1.35.0 is older than the catalog's 1.35.1", errorx.IllegalState},
		{"cri-o not released", "1.36", func(f *fakeBump) { f.kube["1.36"] = "v1.36.0\n" },
			"latest cri-o patch of 1.36", errorx.ExternalError},
		{"kubernetes fetch fails", "1.36", func(f *fakeBump) { f.fetchErr["kube 1.36"] = errorx.ExternalError.New("503") },
			"latest Kubernetes patch of 1.36", errorx.ExternalError},
		{"pre-release", "1.36", func(f *fakeBump) { f.kube["1.36"], f.crio["1.36"] = "v1.36.0-rc.1\n", "v1.36.0\n" },
			"is not MAJOR.MINOR.PATCH", errorx.IllegalFormat},
		{"another minor", "1.36", func(f *fakeBump) { f.kube["1.36"], f.crio["1.36"] = "v1.37.0\n", "v1.36.0\n" },
			"latest patch 1.37.0 is not on minor 1.36", errorx.IllegalFormat},
		{"gap", "1.37", nil, "not the next minor 1.36", errorx.IllegalArgument},
		{"below the lowest", "1.33", nil, "below the lowest catalog minor 1.34", errorx.IllegalArgument},
		{"bad minor", "1.36.0", nil, "is not MAJOR.MINOR", errorx.IllegalArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fixtureWith(t)
			f := newFakeBump(t, dir)
			if tt.setup != nil {
				tt.setup(f)
			}
			before := modTimes(t, dir)
			out, err := f.run(tt.minor)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.True(t, errorx.IsOfType(err, tt.typ), "%v", err)
			assert.Empty(t, out, "no report for a refused bump")
			assert.Empty(t, f.fills)
			assert.Equal(t, before, modTimes(t, dir))
		})
	}
}

func TestBumpKubernetes_RefusesAFileLayoutItCannotEdit(t *testing.T) {
	tests := []struct {
		name  string
		minor string
		edits []edit
		want  string
	}{
		{"new minor's file name is taken", "1.36", nil, "host-k8s-1.36.yaml exists but does not list minor 1.36"},
		{"unknown host component", "1.35", []edit{
			{"host-k8s-1.35.yaml", "- name: kubectl\n", "- name: tool\n  versions:\n    1.0.0:\n      binaries: []\n\n- name: kubectl\n"},
			{"defaults.yaml", "host:\n", "host:\n  tool: \"1.0.0\"\n"},
		}, "host component tool has no upstream patch source"},
		{"block on another minor", "1.35", []edit{
			{"host-k8s-1.35.yaml", "- name: kubectl\n  versions:\n", "- name: kubectl\n  versions:\n    1.34.9:\n      binaries: []\n"},
		}, "host-k8s-1.35.yaml lists kubectl 1.34.9, which is not on minor 1.35"},
		{"two minors in one file", "1.35", []edit{
			{"host-k8s-1.35.yaml", "- minor: '1.35'\n  charts: {}\n", "- minor: '1.35'\n  charts: {}\n- minor: '1.34'\n  charts: {}\n"},
			{"host-k8s-1.34.yaml", "- minor: '1.34'\n  charts: {}\n", ""},
		}, "host-k8s-1.35.yaml lists 2 minors under kubernetes:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fixtureWith(t, tt.edits...)
			if tt.name == "new minor's file name is taken" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "host-k8s-1.36.yaml"), []byte("host: []\n"), 0o644))
			}
			f := newFakeBump(t, dir)
			f.kube["1.35"], f.kube["1.36"], f.crio["1.36"] = "v1.35.3\n", "v1.36.0\n", "v1.36.0\n"
			before := modTimes(t, dir)
			_, err := f.run(tt.minor)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Equal(t, before, modTimes(t, dir))
		})
	}
}

func TestBumpKubernetes_FillFailureIsReportedAndResumes(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.35"] = "v1.35.3\n"
	f.fillErr = errorx.ExternalError.New("download failed")
	defaults := readFile(t, filepath.Join(dir, defaultsFile))

	out, err := f.run("1.35")
	require.Error(t, err)
	assert.Contains(t, out, "fill: kubelet 1.35.3: common.external_error: download failed")
	assert.Contains(t, out, "host-checksum: kubelet 1.35.3")
	assert.NotContains(t, out, "checksums filled")
	assert.Equal(t, defaults, readFile(t, filepath.Join(dir, defaultsFile)), "defaults wait for the checksums")
	assert.Contains(t, out, "Fix the fill problems above, then re-run task bump:kubernetes -- 1.35 to move them. The defaults stay until every checksum is filled: kubelet 1.35.1 -> 1.35.3")

	f.fillErr = nil
	f.fills = nil
	out, err = f.run("1.35")
	require.NoError(t, err, out)
	assert.Equal(t, []string{"kubelet 1.35.3", "kubeadm 1.35.3", "kubectl 1.35.3"}, f.fills)
	assert.Contains(t, out, "checksums filled: kubelet 1.35.3, kubeadm 1.35.3, kubectl 1.35.3")
	assert.Contains(t, readFile(t, filepath.Join(dir, defaultsFile)), `kubelet: "1.35.3"`)
}

// A stopped new-minor run leaves the file with empty checksums; the re-run
// fills them and still lists the new minor's steps.
func TestBumpKubernetes_ResumedNewMinorKeepsItsSteps(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.36"], f.crio["1.36"] = "v1.36.4\n", "v1.36.5\n"
	f.fillErr = errorx.ExternalError.New("interrupted")
	_, err := f.run("1.36")
	require.Error(t, err)

	f.fillErr, f.fills = nil, nil
	out, err := f.run("1.36")
	require.NoError(t, err, out)
	assert.Equal(t, []string{"cri-o 1.36.5", "kubelet 1.36.4", "kubeadm 1.36.4", "kubectl 1.36.4"}, f.fills)
	assert.NotContains(t, out, "new file")
	assert.Contains(t, out, "Read the Urgent Upgrade Notes in https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-1.36.md")
	assert.Contains(t, out, `To make 1.36 the default, set cri-o to "1.36.5"`)
}

func TestBumpKubernetes_CommentAtColumn0InsideABlock(t *testing.T) {
	dir := fixtureWith(t, edit{"host-k8s-1.35.yaml", "    1.35.2:\n      archives:\n", "    1.35.2:\n      archives:\n# note\n"})
	before := readFile(t, filepath.Join(dir, "host-k8s-1.35.yaml"))
	f := newFakeBump(t, dir)
	f.crio["1.35"] = "v1.35.4\n"
	out, err := f.run("1.35")
	require.NoError(t, err, out)

	got := readFile(t, filepath.Join(dir, "host-k8s-1.35.yaml"))
	old, err := hostVersions([]byte(before))
	require.NoError(t, err)
	now, err := hostVersions([]byte(got))
	require.NoError(t, err)
	assert.Equal(t, old["cri-o"]["1.35.2"], now["cri-o"]["1.35.2"], "the old block is whole")
	assert.Contains(t, got, "    1.35.4:\n      archives:\n# note\n        - name: 'cri-o.{{.ARCH}}.v{{.VERSION}}.tar.gz'", "the clone has the whole block")
	assert.Contains(t, got, "checksum: 'cri-o-1.35.4'")
	assert.Equal(t, []string{"cri-o 1.35.4"}, f.fills)
}

// The defaults move to a new patch only after the chart checks pass on it;
// a re-run after the fix moves them.
func TestBumpKubernetes_DefaultsWaitForTheChartChecks(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.35"] = "v1.35.3\n"
	f.charts.swagger = map[string][]byte{"1.35.3": swaggerJSON(t, "v1/ConfigMap")}
	defaults := readFile(t, filepath.Join(dir, defaultsFile))

	out, err := f.run("1.35")
	require.Error(t, err)
	assert.Equal(t, defaults, readFile(t, filepath.Join(dir, defaultsFile)), "a patch that fails the chart checks is not made the default")
	assert.Contains(t, out, "on 1.35.3: renders apps/v1 Deployment, which Kubernetes 1.35.3 does not serve")
	assert.Contains(t, out, "upgrade-ladder: catalog: common.illegal_format: default Kubernetes 1.35.1 is not the rung of its minor")
	assert.Contains(t, out, "The newest 1.35 patch fails the chart checks above: fix or drop it, then re-run task bump:kubernetes -- 1.35 to move them. "+
		"The defaults stay until then: kubelet 1.35.1 -> 1.35.3, kubeadm 1.35.1 -> 1.35.3, kubectl 1.35.1 -> 1.35.3.")
	assert.NotContains(t, out, "defaults.yaml:")

	f.charts.swagger = nil
	out, err = f.run("1.35")
	require.NoError(t, err, out)
	assert.Contains(t, out, "defaults.yaml: kubelet 1.35.1 -> 1.35.3, kubeadm 1.35.1 -> 1.35.3, kubectl 1.35.1 -> 1.35.3")
	assert.Contains(t, readFile(t, filepath.Join(dir, defaultsFile)), `kubelet: "1.35.3"`)
}

func TestBumpKubernetes_FillThatLeavesAnEmptyChecksumFails(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.crio["1.34"] = "v1.34.4\n"
	f.fillNoop = true
	out, err := f.run("1.34")
	require.Error(t, err)
	assert.Contains(t, out, "fill: cri-o 1.34.4: still has an empty checksum after task host-checksums -write")
	assert.NotContains(t, out, "checksums filled")
}

func TestBumpKubernetes_ListsOtherMinorsWithNewerPatches(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.34"] = "v1.34.5\n"
	f.fetchErr["crio 1.34"] = errorx.ExternalError.New("timeout")
	out, err := f.run("1.35")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Other minors have newer patches upstream: 1.34 (Kubernetes 1.34.5). Run task bump:kubernetes -- <minor>")
	assert.Contains(t, out, "could not check cri-o 1.34 for a newer patch: common.external_error: latest cri-o patch of 1.34, cause: common.external_error: timeout")
}

func TestBumpKubernetes_ChartProblemsAndMinimums(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.36"], f.crio["1.36"] = "v1.36.4\n", "v1.36.5\n"
	f.charts.swagger = map[string][]byte{}
	f.charts.charts["metallb 0.15.2"] = "removed-api"
	out, err := f.run("1.36")
	require.Error(t, err)
	assert.Contains(t, out, "metallb 0.15.2: renders extensions/v1beta1 Ingress, which Kubernetes 1.36.4 does not serve")
	assert.Contains(t, out, "Chart minimums for 1.36:\n  metallb: '0.16.1' (fails: 0.15.2)\n")
	assert.Contains(t, out, "Set the metallb minimum for 1.36 to '0.16.1' under charts: in host-k8s-1.36.yaml.")

	f.charts.charts["metallb 0.16.1"] = "removed-api"
	out, err = f.run("1.36")
	require.Error(t, err)
	assert.Contains(t, out, "No catalog version of metallb passes on 1.36 (failing: 0.15.2, 0.16.1). Add a newer one (task bump:chart)")
}

// A minimum is a floor, so a failing newest version cannot be left out by one,
// even when older versions pass.
func TestBumpKubernetes_NewestChartVersionFailsWhileOlderPass(t *testing.T) {
	tests := []struct {
		name    string
		failing []string
		passing string
	}{
		{"only the newest fails", []string{"0.16.2"}, "0.15.2, 0.16.1"},
		{"an old one and the newest fail", []string{"0.15.2", "0.16.2"}, "0.16.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fixtureWith(t, edit{"cluster.yaml", "      checksum: 'm2'\n", "      checksum: 'm2'\n    0.16.2:\n      algorithm: 'sha256'\n      checksum: 'm4'\n"})
			f := newFakeBump(t, dir)
			f.kube["1.36"], f.crio["1.36"] = "v1.36.4\n", "v1.36.5\n"
			f.charts.charts["metallb 0.16.2"] = "good"
			for _, v := range tt.failing {
				f.charts.charts["metallb "+v] = "removed-api"
			}
			out, err := f.run("1.36")
			require.Error(t, err)
			assert.Contains(t, out, "metallb: no minimum fits; the newest checked version 0.16.2 fails, while "+tt.passing+" pass")
			assert.Contains(t, out, "metallb 0.16.2 fails on 1.36 while "+tt.passing+" pass there. A minimum cannot leave out a version above it: fix or drop 0.16.2 before it is used on 1.36.")
			assert.NotContains(t, out, "No catalog version of metallb")
			assert.NotContains(t, out, "Set the metallb minimum")
		})
	}
}

func TestBumpKubernetes_ChartSourceFailureIsAProblem(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	d := f.deps()
	d.openCharts = func() (chartSource, func(), error) {
		return chartSource{}, nil, errorx.ExternalError.New("no temp dir")
	}
	var out bytes.Buffer
	err := bumpKubernetes(dir, "1.35", d, &out)
	require.Error(t, err)
	assert.Contains(t, out.String(), "chart: source: common.external_error: no temp dir")
}

// newestBlocksOnly drops every host version block but the newest of each
// component, the way a new minor's file is built.
func newestBlocksOnly(t *testing.T, data []byte) []byte {
	t.Helper()
	components, err := componentNames(data, sectionHost)
	require.NoError(t, err)
	for _, name := range components {
		blocks, err := versionBlocks(data, sectionHost, name)
		require.NoError(t, err)
		newest, _, err := newestAndLast(blocks)
		require.NoError(t, err)
		for i := len(blocks) - 1; i >= 0; i-- {
			if blocks[i].Version == newest.Version {
				continue
			}
			lines := splitLines(data)
			data = []byte(strings.Join(append(lines[:blocks[i].Start:blocks[i].Start], lines[blocks[i].End:]...), "\n"))
		}
	}
	return data
}

// The new minor's file is the previous one with only versions, checksums, the
// header and the minor changed; the chart minimums and their comments stay.
func TestNewMinorFile_RealCatalog(t *testing.T) {
	testNewMinorFile(t, filepath.Join("..", "..", catalogDir))
}

// After a patch bump the highest minor's file has two blocks per component;
// the new minor's file still copies only the newest.
func TestNewMinorFile_AfterAPatchBump(t *testing.T) {
	dir := fixtureWith(t)
	f := newFakeBump(t, dir)
	f.kube["1.35"], f.crio["1.35"] = "v1.35.3\n", "v1.35.4\n"
	out, err := f.run("1.35")
	require.NoError(t, err, out)
	testNewMinorFile(t, dir)
}

func testNewMinorFile(t *testing.T, src string) {
	t.Helper()
	dir := t.TempDir()
	files, err := filepath.Glob(filepath.Join(src, "*.yaml"))
	require.NoError(t, err)
	for _, file := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(file)), []byte(readFile(t, file)), 0o644))
	}
	byMinor, err := minorFiles(dir)
	require.NoError(t, err)
	cat, err := software.LoadCatalogDir(dir)
	require.NoError(t, err)
	minors := catalogMinors(cat)
	prev := minors[len(minors)-1]
	next, err := nextMinor(prev)
	require.NoError(t, err)
	target := minorTarget{minor: next, file: fmt.Sprintf(minorFileFormat, next), isNew: true, prevMinor: prev, prevFile: byMinor[prev]}
	patches := map[string]string{"cri-o": next + ".5", "kubelet": next + ".4", "kubeadm": next + ".4", "kubectl": next + ".4"}

	data, added, err := newMinorFile(dir, target, patches)
	require.NoError(t, err)
	assert.Equal(t, []string{"cri-o " + next + ".5", "kubelet " + next + ".4", "kubeadm " + next + ".4", "kubectl " + next + ".4"}, added)

	oldLines := splitLines(newestBlocksOnly(t, []byte(readFile(t, filepath.Join(dir, byMinor[prev])))))
	newLines := splitLines(data)
	require.Len(t, newLines, len(oldLines), "one block per component, as the newest of %s", byMinor[prev])
	for i := range oldLines {
		if oldLines[i] == newLines[i] {
			continue
		}
		switch {
		case strings.Contains(newLines[i], "checksum: ''"):
		case strings.Contains(newLines[i], next+".4") || strings.Contains(newLines[i], next+".5"):
		case strings.Contains(newLines[i], next) && (strings.HasPrefix(newLines[i], "#") || strings.Contains(newLines[i], "minor:")):
		default:
			t.Errorf("line %d changed unexpectedly:\n  %s\n  %s", i+1, oldLines[i], newLines[i])
		}
	}
	assert.NotContains(t, string(data), prev+".", "no %s version left", prev)
	assert.Contains(t, string(data), "- minor: '"+next+"'")

	require.NoError(t, os.WriteFile(filepath.Join(dir, target.file), data, 0o644))
	_, err = software.LoadCatalogDir(dir)
	assert.NoError(t, err, "the new file loads with empty checksums")
}
