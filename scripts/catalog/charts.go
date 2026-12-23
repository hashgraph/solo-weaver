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

// chartResult is the outcome of one chart version on one Kubernetes minor.
// Skipped says why it was not checked; otherwise Problems lists what failed,
// and none means it passed.
type chartResult struct {
	Chart, Version, Minor string
	// KubeVersion is the newest catalog kubelet of the minor, which the chart
	// is rendered against.
	KubeVersion string
	Skipped     string
	Problems    []string
}

// checkCharts checks every chart version on every Kubernetes minor that allows
// it: the chart's kubeVersion must accept the minor's catalog kubelet, and a
// chart with a values recipe must render without an API the minor does not
// serve. A chart with no recipe gets the kubeVersion check only; the returned
// notes name it.
func checkCharts(cat *software.InfrastructureCatalog, src chartSource) ([]finding, []string) {
	results, findings, notes := chartResults(cat, src, nil)
	return append(findings, resultFindings(results)...), notes
}

// resultFindings turns the checked results that have problems into findings.
func resultFindings(results []chartResult) []finding {
	var findings []finding
	for _, r := range results {
		if r.Skipped != "" {
			continue
		}
		subject := fmt.Sprintf("%s %s on %s", r.Chart, r.Version, r.KubeVersion)
		for _, msg := range r.Problems {
			findings = append(findings, finding{checkChart, subject, msg})
		}
	}
	return findings
}

// chartResults checks every chart version on each of minors, or on every
// catalog minor when minors is nil, and returns one result per chart, version
// and minor, ordered by minor, chart and version. Every version is pulled once
// first, so a pull or digest failure is found even for a version no minor
// allows. Failures that stop a whole chart or minor from being checked are
// returned as findings; notes name the charts checked only in part.
func chartResults(cat *software.InfrastructureCatalog, src chartSource, minors []string) ([]chartResult, []finding, []string) {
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
			if _, err := strictVersion(v); err != nil {
				findings = append(findings, finding{checkChart, name + " " + v, err.Error()})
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

	scope, err := minorsInScope(cat, minors)
	if err != nil {
		return nil, append(findings, finding{checkChart, "kubernetes", err.Error()}), notes
	}
	var results []chartResult
	for _, k := range scope {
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
			versions, err := versionsOn(meta, k)
			if err != nil {
				findings = append(findings, finding{checkChart, "kubernetes " + k.Minor, err.Error()})
				continue
			}
			for _, v := range versions {
				r := chartResult{Chart: name, Version: v.version, Minor: k.Minor, KubeVersion: kubeVersion, Skipped: v.skipped}
				if r.Skipped == "" {
					if path, ok := pulled[name+" "+v.version]; ok {
						r.Problems = checkChartOn(*meta, v.version, path, kubelets, apis, src)
					} else {
						r.Skipped = "not pulled" // the pull is reported above
					}
				}
				results = append(results, r)
			}
		}
	}
	return results, findings, notes
}

// minorsInScope returns the catalog minors named in minors, ascending, or
// every catalog minor when minors is nil. A name the catalog lacks is an error.
func minorsInScope(cat *software.InfrastructureCatalog, minors []string) ([]software.KubernetesMinor, error) {
	all := sortedMinors(cat)
	if minors == nil {
		return all, nil
	}
	var out []software.KubernetesMinor
	for _, k := range all {
		if slices.Contains(minors, k.Minor) {
			out = append(out, k)
		}
	}
	for _, m := range minors {
		if !slices.ContainsFunc(out, func(k software.KubernetesMinor) bool { return k.Minor == m }) {
			return nil, errorx.IllegalArgument.New("minor %s is not in the catalog", m)
		}
	}
	return out, nil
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
// A chart k does not name has no minimum.
func allowedVersions(meta *software.ChartMetadata, k software.KubernetesMinor) ([]string, error) {
	versions, err := versionsOn(meta, k)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range versions {
		if v.skipped == "" {
			out = append(out, v.version)
		}
	}
	return out, nil
}

// versionOn is one chart version on one minor; skipped says why minor k does
// not allow it.
type versionOn struct {
	version, skipped string
}

// versionsOn lists every version of a chart, ascending, with why minor k does
// not allow it: a version that is not MAJOR.MINOR.PATCH (chartResults reports
// it too), one below k's minimum, or one whose own Kubernetes range leaves k out.
func versionsOn(meta *software.ChartMetadata, k software.KubernetesMinor) ([]versionOn, error) {
	var floor *semver.Semver
	if minimum, ok := k.Charts[meta.Name]; ok {
		f, err := strictVersion(string(minimum))
		if err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "%s minimum %s", meta.Name, minimum)
		}
		floor = &f
	}
	var out []versionOn
	for _, v := range sortedVersions(meta.Versions) {
		on := versionOn{version: v}
		sv, err := strictVersion(v)
		switch {
		case err != nil:
			on.skipped = "version is not MAJOR.MINOR.PATCH"
		case floor != nil && !sv.GreaterOrEqual(*floor):
			on.skipped = fmt.Sprintf("below the %s minimum %s", k.Minor, k.Charts[meta.Name])
		default:
			if r := meta.Versions[software.Version(v)].Kubernetes; r != nil && !minorWithin(k.Minor, r.Min, r.Max) {
				on.skipped = fmt.Sprintf("its Kubernetes range %s to %s leaves out %s", r.Min, r.Max, k.Minor)
			}
		}
		out = append(out, on)
	}
	return out, nil
}

// proposedMinimum is what the chart check suggests as one chart's minimum on
// one minor.
type proposedMinimum struct {
	// Minimum is the lowest checked version above every failing one; empty
	// when nothing failed or the newest checked version fails.
	Minimum string
	// Failing and Passing are the checked versions with and without problems,
	// ascending.
	Failing, Passing []string
	// NewestFails is set when the newest checked version fails while an older
	// one passes: a minimum is a floor, so no minimum can leave it out.
	NewestFails bool
	// NoneWorks is set when every checked version fails.
	NoneWorks bool
}

// proposeMinimum reads the results of one chart on one minor, in ascending
// version order. Skipped versions do not count either way.
func proposeMinimum(results []chartResult) (proposedMinimum, error) {
	var p proposedMinimum
	var checked []chartResult
	for i, r := range results {
		if i > 0 && (r.Chart != results[0].Chart || r.Minor != results[0].Minor) {
			return p, errorx.IllegalArgument.New("results mix %s on %s with %s on %s", results[0].Chart, results[0].Minor, r.Chart, r.Minor)
		}
		if r.Skipped == "" {
			checked = append(checked, r)
		}
	}
	last := -1
	for i, r := range checked {
		if len(r.Problems) > 0 {
			p.Failing = append(p.Failing, r.Version)
			last = i
		} else {
			p.Passing = append(p.Passing, r.Version)
		}
	}
	switch {
	case last < 0:
	case len(p.Passing) == 0:
		p.NoneWorks = true
	case last == len(checked)-1:
		p.NewestFails = true
	default:
		p.Minimum = checked[last+1].Version
	}
	return p, nil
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
