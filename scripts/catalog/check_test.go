// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureDir = "testdata/catalog"

// edit replaces old with new in one fixture file. The test fails if old is not
// there, so a stale edit cannot pass silently.
type edit struct{ file, old, new string }

// fixtureWith copies the fixture catalog to a temp dir and applies the edits.
func fixtureWith(t *testing.T, edits ...edit) string {
	t.Helper()
	dir := t.TempDir()
	files, err := filepath.Glob(filepath.Join(fixtureDir, "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(f)), data, 0o644))
	}
	for _, e := range edits {
		path := filepath.Join(dir, e.file)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Contains(t, string(data), e.old, "edit of %s", e.file)
		require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(data), e.old, e.new)), 0o644))
	}
	return dir
}

func findingStrings(findings []finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.String())
	}
	return out
}

func TestCheckCatalog_FixturePasses(t *testing.T) {
	assert.Empty(t, checkCatalog(fixtureWith(t)))
}

func TestCheckCatalog_RepoCatalogPasses(t *testing.T) {
	assert.Empty(t, findingStrings(checkCatalog(filepath.Join("..", "..", catalogDir))))
}

func TestCheckCatalog_Findings(t *testing.T) {
	tests := []struct {
		name  string
		edits []edit
		want  []string
	}{
		{
			name:  "empty binary checksum",
			edits: []edit{{"host-k8s-1.35.yaml", "checksum: 'kubectl-1.35.1'", "checksum: ''"}},
			want: []string{
				"host-checksum: kubectl 1.35.1: binary kubectl linux/amd64: " + emptyChecksumHint,
			},
		},
		{
			name:  "empty archive checksum",
			edits: []edit{{"host-k8s-1.34.yaml", "checksum: 'crio-archive-1.34.3'", "checksum: ''"}},
			want: []string{
				"host-checksum: cri-o 1.34.3: archive cri-o.{{.ARCH}}.v{{.VERSION}}.tar.gz linux/amd64: " + emptyChecksumHint,
			},
		},
		{
			name:  "empty config checksum",
			edits: []edit{{"host-k8s-1.34.yaml", "checksum: 'kubelet-service'", "checksum: ''"}},
			want: []string{
				"host-checksum: kubelet 1.34.2: config kubelet.service: " + emptyChecksumHint,
			},
		},
		{
			name: "kubeadm version differs from kubelet",
			edits: []edit{{"host-k8s-1.34.yaml",
				"- name: kubeadm\n  versions:\n    1.34.2:",
				"- name: kubeadm\n  versions:\n    1.34.9:"}},
			want: []string{
				"kubernetes-tools: kubeadm: no version 1.34.2, which kubelet lists",
				"kubernetes-tools: kubeadm: version 1.34.9 is not a kubelet version",
			},
		},
		{
			name: "kubectl missing a kubelet version",
			edits: []edit{{"host-k8s-1.34.yaml",
				"- name: kubectl\n  versions:\n    1.34.2:",
				"- name: kubectl\n  versions:\n    1.35.0:"}},
			want: []string{
				"kubernetes-tools: kubectl: no version 1.34.2, which kubelet lists",
				"kubernetes-tools: kubectl: version 1.35.0 is not a kubelet version",
			},
		},
		{
			name: "missing checksum key",
			edits: []edit{{"host-k8s-1.35.yaml",
				"algorithm: 'sha512'\n              checksum: 'kubectl-1.35.1'",
				"algorithm: 'sha512'"}},
			want: []string{"host-checksum: kubectl 1.35.1: binary kubectl linux/amd64: " + emptyChecksumHint},
		},
		{
			name: "unsupported host algorithm",
			edits: []edit{
				{"host-k8s-1.35.yaml", "algorithm: 'sha512'\n              checksum: 'kubectl-1.35.1'", "algorithm: ''\n              checksum: 'kubectl-1.35.1'"},
				{"host-k8s-1.34.yaml", "algorithm: 'sha512'\n          checksum: 'kubelet-service'", "algorithm: 'sha1'\n          checksum: 'kubelet-service'"},
			},
			want: []string{
				`host-checksum: kubelet 1.34.2: config kubelet.service: unsupported algorithm "sha1"`,
				`host-checksum: kubectl 1.35.1: binary kubectl linux/amd64: unsupported algorithm ""`,
			},
		},
		{
			name:  "kubeadm default differs from kubelet",
			edits: []edit{{"defaults.yaml", `kubeadm: "1.35.1"`, `kubeadm: "1.34.2"`}},
			want:  []string{"kubernetes-tools: kubeadm: default 1.34.2 differs from the kubelet default 1.35.1"},
		},
		{
			name:  "cri-o default on another minor",
			edits: []edit{{"defaults.yaml", `cri-o: "1.35.2"`, `cri-o: "1.34.3"`}},
			want:  []string{"kubernetes-tools: cri-o: default 1.34.3 is not on the kubelet default's minor (1.35.1)"},
		},
		{
			name:  "cri-o missing a kubelet minor",
			edits: []edit{{"host-k8s-1.34.yaml", "    1.34.3:", "    1.35.3:"}},
			want:  []string{"kubernetes-tools: cri-o: no 1.34 version, which kubelet has"},
		},
		{
			name: "no cilium covers an upgrade step below the default",
			edits: []edit{
				{"cilium.yaml", "kubernetes: {min: '1.33', max: '1.36'}", "kubernetes: {min: '1.35', max: '1.36'}"},
			},
			want: []string{
				"upgrade-ladder: catalog: common.illegal_format: no Cilium rung supports both Kubernetes 1.34 and 1.35",
			},
		},
		{
			name: "no cilium covers a step above the default",
			edits: []edit{
				{"cilium.yaml", "kubernetes: {min: '1.33', max: '1.36'}", "kubernetes: {min: '1.33', max: '1.35'}"},
				{"host-k8s-1.34.yaml", "1.34", "1.36"},
			},
			want: []string{
				"upgrade-ladder: up to 1.36.2: common.illegal_format: no Cilium rung supports both Kubernetes 1.35 and 1.36",
			},
		},
		{
			name:  "gap between minors",
			edits: []edit{{"host-k8s-1.34.yaml", "1.34", "1.33"}},
			want: []string{
				"upgrade-ladder: catalog: common.illegal_format: Kubernetes rung 1.35.1 does not follow 1.33.2",
			},
		},
		{
			name: "independent checks each report",
			edits: []edit{
				{"host-k8s-1.35.yaml", "checksum: 'kubectl-1.35.1'", "checksum: ''"},
				{"host-k8s-1.34.yaml", "    1.34.3:", "    1.35.3:"},
			},
			want: []string{
				"host-checksum: kubectl 1.35.1: binary kubectl linux/amd64: " + emptyChecksumHint,
				"kubernetes-tools: cri-o: no 1.34 version, which kubelet has",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, findingStrings(checkCatalog(fixtureWith(t, tt.edits...))))
		})
	}
}

// The loader's own rules surface as one load finding, and nothing else runs.
func TestCheckCatalog_LoadFailure(t *testing.T) {
	dir := fixtureWith(t, edit{"host-k8s-1.35.yaml", "- minor: '1.35'\n  charts: {}\n", ""})
	findings := checkCatalog(dir)
	require.Len(t, findings, 1)
	assert.Equal(t, checkLoad, findings[0].check)
	assert.Contains(t, findings[0].message, "kubelet has 1.35 versions but no kubernetes entry lists minor 1.35")
}

func TestCheckCatalog_EmptyChartChecksumFailsLoad(t *testing.T) {
	dir := fixtureWith(t, edit{"cluster.yaml", "checksum: 'm1'", "checksum: ''"})
	findings := checkCatalog(dir)
	require.Len(t, findings, 1)
	assert.Equal(t, checkLoad, findings[0].check)
	assert.Contains(t, findings[0].message, "version 0.15.2: empty checksum")
}

func TestCheckCatalog_IsDeterministic(t *testing.T) {
	dir := fixtureWith(t,
		edit{"host-k8s-1.35.yaml", "checksum: 'kubectl-1.35.1'", "checksum: ''"},
		edit{"host-k8s-1.35.yaml", "checksum: 'kubeadm-1.35.1'", "checksum: ''"},
		edit{"host-k8s-1.34.yaml", "checksum: 'crio-1.34.3'", "checksum: ''"},
	)
	first := findingStrings(checkCatalog(dir))
	require.Len(t, first, 3)
	for range 5 {
		assert.Equal(t, first, findingStrings(checkCatalog(dir)))
	}
}

func TestRun_Check(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run([]string{"check", "-dir", fixtureWith(t)}, &out, noCharts))
	assert.Contains(t, out.String(), "ok: no catalog problems in ")

	out.Reset()
	dir := fixtureWith(t, edit{"host-k8s-1.35.yaml", "checksum: 'kubectl-1.35.1'", "checksum: ''"})
	err := run([]string{"check", "-dir", dir}, &out, noCharts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 catalog problem(s)")
	assert.Contains(t, out.String(), "host-checksum: kubectl 1.35.1")
}

func TestRun_HelpIsNotAnError(t *testing.T) {
	assert.NoError(t, run([]string{"check", "-h"}, &bytes.Buffer{}, noCharts))
}

func TestRun_RejectsBadArguments(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file.yaml")
	require.NoError(t, os.WriteFile(notADir, nil, 0o644))

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no subcommand", nil, "no subcommand"},
		{"unknown subcommand", []string{"bump"}, `unknown subcommand "bump"`},
		{"unknown flag", []string{"check", "-x"}, "usage: catalog check"},
		{"extra argument", []string{"check", "1.36"}, "unexpected arguments"},
		{"missing dir", []string{"check", "-dir", filepath.Join(t.TempDir(), "nope")}, "run from the repo root"},
		{"dir is a file", []string{"check", "-dir", notADir}, "is not a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run(tt.args, &bytes.Buffer{}, noCharts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
