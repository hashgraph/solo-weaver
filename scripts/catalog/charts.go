// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/pkg/semver"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

const checkChart = "chart"

// chartSource is everything the chart checks read from outside the catalog.
type chartSource struct {
	// pull returns the local path of a chart version whose digest matches the catalog.
	pull func(c software.ChartMetadata, version string) (string, error)
	// swagger returns api/openapi-spec/swagger.json at a Kubernetes release.
	swagger func(kubeVersion string) ([]byte, error)
	// values returns the values a charts hop gives a chart; false means it has no recipe.
	values func(chart, version string) (*values.Options, bool, error)
	// reusesRelease reports a chart whose hop keeps its release's install values.
	reusesRelease func(chart string) bool
}

// checkCharts checks every chart version on every Kubernetes minor that allows
// it: the chart's kubeVersion must accept the minor's catalog kubelet, and a
// chart with a values recipe must render without an API the minor does not
// serve. A chart with no recipe gets the kubeVersion check only; the returned
// notes name it.
func checkCharts(cat *software.InfrastructureCatalog, src chartSource) ([]finding, []string) {
	var findings []finding
	pulled := map[string]string{}
	var notes []string
	for _, name := range sortedClusterNames(cat) {
		meta, err := cat.GetClusterComponent(name)
		if err != nil {
			findings = append(findings, finding{checkChart, name, err.Error()})
			continue
		}
		for _, v := range sortedVersions(meta.Versions) {
			// The loader does not parse chart version keys.
			if _, err := semver.NewSemver(v); err != nil {
				findings = append(findings, finding{checkChart, name + " " + v, "version is not semver: " + err.Error()})
				continue
			}
			path, err := src.pull(*meta, v)
			if err != nil {
				findings = append(findings, finding{checkChart, name + " " + v, "pull: " + err.Error()})
				continue
			}
			pulled[name+" "+v] = path
		}
		// A recipe's error for one version is reported per minor below.
		_, hasRecipe, err := src.values(name, string(meta.Default))
		switch {
		case err != nil && !hasRecipe:
			findings = append(findings, finding{checkChart, name, "values: " + err.Error()})
		case !hasRecipe:
			notes = append(notes, name+": not rendered, no values recipe; kubeVersion checked only")
		}
		if src.reusesRelease(name) {
			notes = append(notes, name+": rendered with its version's values only; an upgrade also keeps the release's install values")
		}
	}

	for _, k := range sortedMinors(cat) {
		kubelets, err := kubeletsOf(cat, k.Minor)
		if err != nil {
			findings = append(findings, finding{checkChart, "kubernetes " + k.Minor, err.Error()})
			continue
		}
		kubeVersion := kubelets[len(kubelets)-1]
		raw, err := src.swagger(kubeVersion)
		if err != nil {
			findings = append(findings, finding{checkChart, "kubernetes " + kubeVersion, "swagger: " + err.Error()})
			continue
		}
		apis, err := parseServedAPIs(raw)
		if err != nil {
			findings = append(findings, finding{checkChart, "kubernetes " + kubeVersion, "swagger: " + err.Error()})
			continue
		}
		for _, name := range sortedClusterNames(cat) {
			meta, err := cat.GetClusterComponent(name)
			if err != nil {
				continue // reported above
			}
			versions, err := allowedVersions(meta, k)
			if err != nil {
				findings = append(findings, finding{checkChart, "kubernetes " + k.Minor, err.Error()})
				continue
			}
			for _, v := range versions {
				path, ok := pulled[name+" "+v]
				if !ok {
					continue // reported above
				}
				subject := fmt.Sprintf("%s %s on %s", name, v, kubeVersion)
				for _, msg := range checkChartOn(*meta, v, path, kubelets, apis, src) {
					findings = append(findings, finding{checkChart, subject, msg})
				}
			}
		}
	}
	return findings, notes
}

// checkChartOn checks one chart version on one minor. kubelets are the minor's
// catalog kubelet versions, ascending; the newest is the one rendered against.
func checkChartOn(meta software.ChartMetadata, version, path string, kubelets []string, apis servedAPIs, src chartSource) []string {
	ch, err := loader.Load(path)
	if err != nil {
		return []string{"load: " + err.Error()}
	}
	if c := ch.Metadata.KubeVersion; c != "" {
		var excluded []string
		for _, k := range kubelets {
			if !chartutil.IsCompatibleRange(c, k) {
				excluded = append(excluded, k)
			}
		}
		if len(excluded) > 0 {
			return []string{fmt.Sprintf("Chart.yaml kubeVersion %q excludes %s", c, strings.Join(excluded, ", "))}
		}
	}
	kubeVersion := kubelets[len(kubelets)-1]
	opts, ok, err := src.values(meta.Name, version)
	if err != nil {
		return []string{"values: " + err.Error()}
	}
	if !ok {
		return nil
	}
	objects, err := renderChart(ch, opts, meta.Namespace, meta.Release, kubeVersion, apis.versions)
	if err != nil {
		return []string{"render: " + err.Error()}
	}
	var msgs []string
	for _, o := range objects {
		if !apis.serves(o.apiVersion, o.kind) {
			msgs = append(msgs, fmt.Sprintf("renders %s %s, which Kubernetes %s does not serve", o.apiVersion, o.kind, kubeVersion))
		}
	}
	slices.Sort(msgs)
	return slices.Compact(msgs)
}

// allowedVersions are the chart versions at or above minor k's minimum whose
// own Kubernetes range, where the catalog records one, includes k; ascending.
// A chart k does not name has no minimum. Versions that are not semver are
// left out; checkCharts reports them.
func allowedVersions(meta *software.ChartMetadata, k software.KubernetesMinor) ([]string, error) {
	var floor *semver.Semver
	if minimum, ok := k.Charts[meta.Name]; ok {
		f, err := semver.NewSemver(string(minimum))
		if err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "%s minimum %s", meta.Name, minimum)
		}
		floor = &f
	}
	var out []string
	for _, v := range sortedVersions(meta.Versions) {
		sv, err := semver.NewSemver(v)
		if err != nil || (floor != nil && !sv.GreaterOrEqual(*floor)) {
			continue
		}
		if r := meta.Versions[software.Version(v)].Kubernetes; r != nil && !minorWithin(k.Minor, r.Min, r.Max) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// minorWithin reports whether minor is in the inclusive range lo to hi. The
// loader rejects malformed minors, so a parse error means no.
func minorWithin(minor, lo, hi string) bool {
	m, errM := semver.NewSemver(minor + ".0")
	l, errL := semver.NewSemver(lo + ".0")
	h, errH := semver.NewSemver(hi + ".0")
	if errM != nil || errL != nil || errH != nil {
		return false
	}
	return m.GreaterOrEqual(l) && m.LessOrEqual(h)
}

// kubeletsOf returns the catalog kubelet versions of minor, ascending.
func kubeletsOf(cat *software.InfrastructureCatalog, minor string) ([]string, error) {
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range sortedVersions(kubelet.Versions) {
		if strings.HasPrefix(v, minor+".") {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, errorx.IllegalState.New("no kubelet version for minor %s", minor)
	}
	return out, nil
}

// sortedMinors returns the catalog's Kubernetes minors in ascending order.
func sortedMinors(cat *software.InfrastructureCatalog) []software.KubernetesMinor {
	byMinor := map[string]software.KubernetesMinor{}
	minors := make([]string, 0, len(cat.Kubernetes))
	for _, k := range cat.Kubernetes {
		byMinor[k.Minor] = k
		minors = append(minors, k.Minor)
	}
	semver.SortStrings(minors)
	out := make([]software.KubernetesMinor, 0, len(minors))
	for _, m := range minors {
		out = append(out, byMinor[m])
	}
	return out
}

func sortedClusterNames(cat *software.InfrastructureCatalog) []string {
	names := slices.Clone(cat.ClusterNames())
	slices.Sort(names)
	return names
}
