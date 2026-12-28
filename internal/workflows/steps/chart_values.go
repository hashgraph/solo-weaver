// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"slices"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli/values"
)

// ChartValues returns the Helm values a charts hop gives the named catalog
// chart at version. The bool is false when the chart has no recipe. A chart
// whose recipe reuses the release's values gets only the values its version
// needs on top of them.
func ChartValues(chart, version string) (*values.Options, bool, error) {
	if chart == "" || version == "" {
		return nil, false, errorx.IllegalArgument.New("chart %q and version %q must both be set", chart, version)
	}
	recipe, ok := chartRecipes[chart]
	if !ok {
		return nil, false, nil
	}
	v, err := recipe.values(version)
	if err != nil {
		return nil, true, err
	}
	return v, true, nil
}

// ChartReusesReleaseValues reports whether a charts hop keeps the values the
// chart's release was installed with, so ChartValues is only part of them.
func ChartReusesReleaseValues(chart string) bool {
	return chartRecipes[chart].reuse
}

// IsCRDChart reports whether chart holds CRDs that other charts use, so it
// must be installed or upgraded before them.
func IsCRDChart(chart string) bool {
	return slices.Contains(crdCharts, chart)
}
