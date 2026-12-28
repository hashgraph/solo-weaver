// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// The files are requirements.rst at each Cilium release tag.
func TestParseCiliumRequirements_RealFiles(t *testing.T) {
	tests := []struct {
		version string
		want    software.KubernetesRange
	}{
		{"1.18.16", software.KubernetesRange{Min: "1.30", Max: "1.33"}},
		{"1.19.10", software.KubernetesRange{Min: "1.31", Max: "1.34"}},
		{"1.20.2", software.KubernetesRange{Min: "1.33", Max: "1.36"}},
		{"1.21.0-pre.5", software.KubernetesRange{Min: "1.34", Max: "1.37"}},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "cilium", "requirements-v"+tt.version+".rst"))
			require.NoError(t, err)
			got, err := parseCiliumRequirements(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func requirementsDoc(list ...string) string {
	return strings.Join(append([]string{
		"************",
		"Requirements",
		"************",
		"",
		"Kubernetes Version",
		"==================",
		"",
		"All Kubernetes versions listed are e2e tested.",
		"",
	}, append(list,
		"",
		"- :git-tree:`AKS <.github/actions/azure/k8s-versions.yaml>`",
		"",
		"System Requirements",
		"===================",
		"",
		"* 9.9",
	)...), "\n")
}

func TestParseCiliumRequirements(t *testing.T) {
	got, err := parseCiliumRequirements([]byte(requirementsDoc("* 1.36")))
	require.NoError(t, err)
	assert.Equal(t, software.KubernetesRange{Min: "1.36", Max: "1.36"}, got, "one minor")

	got, err = parseCiliumRequirements([]byte(strings.ReplaceAll(requirementsDoc("* 1.35", "* 1.36"), "\n", "\r\n")))
	require.NoError(t, err)
	assert.Equal(t, software.KubernetesRange{Min: "1.35", Max: "1.36"}, got, "CRLF line ends")
}

func TestParseCiliumRequirements_Rejects(t *testing.T) {
	tests := []struct {
		name, doc, want string
	}{
		{"empty input", "", `no "Kubernetes Version" heading`},
		{"heading without underline", "Kubernetes Version\n\n* 1.33\n", `no "Kubernetes Version" heading`},
		{"two headings", requirementsDoc("* 1.33") + "\nKubernetes Version\n==================\n", `a second "Kubernetes Version" heading`},
		{"empty list", requirementsDoc(), "no Kubernetes minors listed"},
		{"note on a minor", requirementsDoc("* 1.33 (beta)"), `"1.33 (beta)" is not MAJOR.MINOR`},
		{"patch", requirementsDoc("* 1.33.1"), "is not MAJOR.MINOR"},
		{"v prefix", requirementsDoc("* v1.33"), "is not MAJOR.MINOR"},
		{"nested bullet", requirementsDoc("* 1.33", "  * EKS only"), "is not MAJOR.MINOR"},
		{"gap", requirementsDoc("* 1.33", "* 1.35"), "1.35 follows 1.33"},
		{"descending", requirementsDoc("* 1.34", "* 1.33"), "1.33 follows 1.34"},
		{"duplicate", requirementsDoc("* 1.33", "* 1.33"), "1.33 follows 1.33"},
		{"two lists", requirementsDoc("* 1.33", "", "* 1.34"), "a second bullet list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseCiliumRequirements([]byte(tt.doc))
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "error type of %v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
