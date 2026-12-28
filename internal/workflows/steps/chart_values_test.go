// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

func TestChartValues_EveryRecipeAtEveryCatalogVersion(t *testing.T) {
	cat, err := software.LoadInfrastructureCatalog()
	require.NoError(t, err)
	for chart := range chartRecipes {
		meta, err := cat.GetClusterComponent(chart)
		require.NoError(t, err)
		for version := range meta.Versions {
			t.Run(chart+"-"+string(version), func(t *testing.T) {
				v, ok, err := ChartValues(chart, string(version))
				require.NoError(t, err)
				assert.True(t, ok)
				assert.NotNil(t, v)
			})
		}
	}
}

func TestChartValues_RecipeErrorIsReturned(t *testing.T) {
	_, ok, err := ChartValues("alloy", "0.0.1")
	assert.True(t, ok)
	assert.Error(t, err)
}

func TestChartValues_NoRecipe(t *testing.T) {
	v, ok, err := ChartValues("teleport-cluster-agent", "18.11.3")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Nil(t, v)
}

func TestChartValues_RejectsEmptyArguments(t *testing.T) {
	for _, args := range [][2]string{{"", "1.0.0"}, {"metallb", ""}} {
		_, _, err := ChartValues(args[0], args[1])
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", args)
	}
}

func TestChartReusesReleaseValues(t *testing.T) {
	assert.True(t, ChartReusesReleaseValues("alloy"))
	assert.False(t, ChartReusesReleaseValues("metallb"))
	assert.False(t, ChartReusesReleaseValues("teleport-cluster-agent"))
}

func TestIsCRDChart(t *testing.T) {
	assert.True(t, IsCRDChart("prometheus-operator-crds"))
	assert.False(t, IsCRDChart("node-exporter"))
	assert.False(t, IsCRDChart(""))
}
