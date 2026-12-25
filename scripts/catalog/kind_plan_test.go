// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

func loadFixture(t *testing.T, edits ...edit) *software.InfrastructureCatalog {
	t.Helper()
	cat, err := software.LoadCatalogDir(fixtureWith(t, edits...))
	require.NoError(t, err)
	return cat
}

func allRecipes(name string) bool { return name != software.CiliumComponentName }
func noCRDCharts(string) bool     { return false }

// Extra catalog entries for the plan tests.
var (
	addAlloy = []edit{
		{"cluster.yaml", "cluster:\n", "cluster:\n\n- name: alloy\n  type: classic\n  repo: 'https://grafana.github.io/helm-charts'\n  chart: 'grafana/alloy'\n  namespace: 'grafana-alloy'\n  release: 'grafana-alloy'\n  versions:\n    1.4.0:\n      algorithm: 'sha256'\n      checksum: 'a1'\n"},
		{"defaults.yaml", "  metallb: \"0.16.1\"\n", "  metallb: \"0.16.1\"\n  alloy: \"1.4.0\"\n"},
	}
	addMetalLB017 = edit{"cluster.yaml", "    0.16.1:\n", "    0.17.0:\n      algorithm: 'sha256'\n      checksum: 'm3'\n    0.16.1:\n"}
	addCilium     = edit{"cilium.yaml", "    1.20.2:\n", "    1.19.10:\n      algorithm: 'sha256'\n      checksum: 'c0'\n      kubernetes: {min: '1.31', max: '1.34'}\n    1.21.0:\n      algorithm: 'sha256'\n      checksum: 'c2'\n      kubernetes: {min: '1.34', max: '1.37'}\n    1.20.2:\n"}
)

func TestKindMatrix(t *testing.T) {
	got, err := kindMatrix(loadFixture(t))
	require.NoError(t, err)
	assert.Equal(t, []kindMatrixEntry{{"1.34", "1.34.2"}, {"1.35", "1.35.1"}}, got)
}

func TestKindMatrix_NewestKubeletOfTheMinor(t *testing.T) {
	cat := loadFixture(t)
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	require.NoError(t, err)
	kubelet.Versions["1.35.10"] = kubelet.Versions["1.35.1"]
	kubelet.Versions["1.35.9"] = kubelet.Versions["1.35.1"]
	got, err := kindMatrix(cat)
	require.NoError(t, err)
	assert.Equal(t, "1.35.10", got[1].Kubernetes)
}

func TestKindMatrix_NoMinors(t *testing.T) {
	cat := loadFixture(t)
	cat.Kubernetes = nil
	_, err := kindMatrix(cat)
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), err)
}

func TestKindMatrix_MinorWithNoKubelet(t *testing.T) {
	cat := loadFixture(t)
	cat.Kubernetes = append(cat.Kubernetes, software.KubernetesMinor{Minor: "1.36"})
	_, err := kindMatrix(cat)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no kubelet version for minor 1.36")
}

func TestPlanKind_Fixture(t *testing.T) {
	plan, err := planKind(loadFixture(t), "1.35", allRecipes, noCRDCharts)
	require.NoError(t, err)
	assert.Equal(t, kindPlan{
		minor:      "1.35",
		kubernetes: "1.35.1",
		cilium:     []kindCase{{install: "1.20.2"}},
		charts: []kindChart{{name: "metallb", cases: []kindCase{
			{install: "0.15.2", upgradeTo: "0.16.1"},
			{install: "0.16.1"},
		}}},
	}, plan)
}

func TestPlanKind_MinimumDropsLowerVersions(t *testing.T) {
	cat := loadFixture(t, edit{"host-k8s-1.35.yaml", "charts: {}", "charts: {metallb: '0.16.1'}"})
	plan, err := planKind(cat, "1.35", allRecipes, noCRDCharts)
	require.NoError(t, err)
	assert.Equal(t, []kindChart{{name: "metallb", cases: []kindCase{{install: "0.16.1"}}}}, plan.charts)
}

func TestPlanKind_ChartsGetEveryPairCiliumOnlyConsecutive(t *testing.T) {
	plan, err := planKind(loadFixture(t, addMetalLB017, addCilium), "1.34", allRecipes, noCRDCharts)
	require.NoError(t, err)
	assert.Equal(t, []kindCase{
		{install: "1.19.10", upgradeTo: "1.20.2"},
		{install: "1.20.2", upgradeTo: "1.21.0"},
		{install: "1.21.0"},
	}, plan.cilium)
	assert.Equal(t, []kindCase{
		{install: "0.15.2", upgradeTo: "0.16.1"},
		{install: "0.15.2", upgradeTo: "0.17.0"},
		{install: "0.16.1", upgradeTo: "0.17.0"},
		{install: "0.17.0"},
	}, plan.charts[0].cases)
}

func TestPlanKind_CiliumRangeLimitsVersions(t *testing.T) {
	plan, err := planKind(loadFixture(t, addCilium), "1.35", allRecipes, noCRDCharts)
	require.NoError(t, err)
	assert.Equal(t, []kindCase{{install: "1.20.2", upgradeTo: "1.21.0"}, {install: "1.21.0"}}, plan.cilium)
}

func TestPlanKind_Order(t *testing.T) {
	cat := loadFixture(t, addAlloy...)

	plan, err := planKind(cat, "1.35", allRecipes, noCRDCharts)
	require.NoError(t, err)
	require.Len(t, plan.charts, 2)
	assert.Equal(t, "alloy", plan.charts[0].name)
	assert.Equal(t, "metallb", plan.charts[1].name)

	plan, err = planKind(cat, "1.35", allRecipes, func(n string) bool { return n == "metallb" })
	require.NoError(t, err)
	assert.Equal(t, kindChart{name: "metallb", keep: true, cases: []kindCase{
		{install: "0.15.2", upgradeTo: "0.16.1"},
		{install: "0.16.1"},
	}}, plan.charts[0])
	assert.Equal(t, "alloy", plan.charts[1].name)
	assert.False(t, plan.charts[1].keep)
}

func TestPlanKind_NoRecipeIsANote(t *testing.T) {
	plan, err := planKind(loadFixture(t), "1.35", func(string) bool { return false }, noCRDCharts)
	require.NoError(t, err)
	assert.Empty(t, plan.charts)
	assert.Equal(t, []string{"metallb: skipped, no values recipe"}, plan.notes)
	assert.NotEmpty(t, plan.cilium, "cilium runs without a recipe")
}

func TestPlanKind_NoAllowedVersionIsANote(t *testing.T) {
	cat := loadFixture(t)
	cat.Kubernetes[1].Charts = map[string]software.Version{"metallb": "9.0.0"}
	plan, err := planKind(cat, "1.35", allRecipes, noCRDCharts)
	require.NoError(t, err)
	assert.Empty(t, plan.charts)
	assert.Equal(t, []string{"metallb: skipped, no version allowed on 1.35"}, plan.notes)
}

func TestPlanKind_Errors(t *testing.T) {
	tests := []struct {
		name    string
		minor   string
		edits   []edit
		mutate  func(*software.InfrastructureCatalog)
		errType *errorx.Type
		want    string
	}{
		{name: "empty minor", minor: "", errType: errorx.IllegalArgument, want: "a Kubernetes minor is required"},
		{name: "major only", minor: "1", errType: errorx.IllegalArgument, want: "must be MAJOR.MINOR"},
		{name: "a patch", minor: "1.35.1", errType: errorx.IllegalArgument, want: "must be MAJOR.MINOR"},
		{name: "not a number", minor: "1.x", errType: errorx.IllegalArgument, want: "must be MAJOR.MINOR"},
		{name: "not in the catalog", minor: "1.37", errType: errorx.IllegalArgument, want: "Kubernetes minor 1.37 is not in the catalog; it has 1.34, 1.35"},
		{
			name: "a minor with no kubelet", minor: "1.36", errType: errorx.IllegalState, want: "no kubelet version for minor 1.36",
			mutate: func(c *software.InfrastructureCatalog) {
				c.Kubernetes = append(c.Kubernetes, software.KubernetesMinor{Minor: "1.36"})
			},
		},
		{
			name: "no cilium allows the minor", minor: "1.34", errType: errorx.IllegalState, want: "no cilium version allows Kubernetes 1.34",
			edits: []edit{{"cilium.yaml", "{min: '1.33', max: '1.36'}", "{min: '1.35', max: '1.36'}"}},
		},
		{
			name: "a chart version that is not semver", minor: "1.35", errType: errorx.IllegalFormat, want: `metallb version "latest" is not semver`,
			edits: []edit{{"cluster.yaml", "    0.16.1:\n", "    latest:\n      algorithm: 'sha256'\n      checksum: 'm3'\n    0.16.1:\n"}},
		},
		{
			name: "a minimum that is not semver", minor: "1.35", errType: errorx.IllegalFormat, want: "metallb minimum latest",
			mutate: func(c *software.InfrastructureCatalog) {
				c.Kubernetes[1].Charts = map[string]software.Version{"metallb": "latest"}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat := loadFixture(t, tt.edits...)
			if tt.mutate != nil {
				tt.mutate(cat)
			}
			_, err := planKind(cat, tt.minor, allRecipes, noCRDCharts)
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, tt.errType), err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestPlanKind_NoCiliumChart(t *testing.T) {
	dir := fixtureWith(t, edit{"defaults.yaml", "  cilium: \"1.20.2\"\n", ""})
	require.NoError(t, os.Remove(filepath.Join(dir, "cilium.yaml")))
	cat, err := software.LoadCatalogDir(dir)
	require.NoError(t, err)
	_, err = planKind(cat, "1.35", allRecipes, noCRDCharts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the catalog has no cilium chart")
}

func TestPairCases_OneVersion(t *testing.T) {
	assert.Equal(t, []kindCase{{install: "1.0.0"}}, pairCases([]string{"1.0.0"}))
}

func TestCiliumCases(t *testing.T) {
	tests := []struct {
		name     string
		versions []string
		want     []kindCase
	}{
		{"one version", []string{"1.20.2"}, []kindCase{{install: "1.20.2"}}},
		{
			"one patch per minor", []string{"1.19.10", "1.20.2", "1.21.0"},
			[]kindCase{{"1.19.10", "1.20.2"}, {"1.20.2", "1.21.0"}, {install: "1.21.0"}},
		},
		{
			"two patches of a minor: the planner moves to the newest patch", []string{"1.19.10", "1.20.2", "1.20.3", "1.21.0"},
			[]kindCase{{"1.19.10", "1.20.3"}, {"1.20.2", "1.20.3"}, {"1.20.3", "1.21.0"}, {install: "1.21.0"}},
		},
		{
			"two patches of the last minor", []string{"1.20.2", "1.20.3"},
			[]kindCase{{"1.20.2", "1.20.3"}, {install: "1.20.3"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ciliumCases(tt.versions)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCiliumCases_NotSemver(t *testing.T) {
	_, err := ciliumCases([]string{"latest"})
	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), err)
}

func TestKindCaseString(t *testing.T) {
	assert.Equal(t, "install 1.0.0", kindCase{install: "1.0.0"}.String())
	assert.Equal(t, "install 1.0.0, upgrade to 1.1.0", kindCase{install: "1.0.0", upgradeTo: "1.1.0"}.String())
}
