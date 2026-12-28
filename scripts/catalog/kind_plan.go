// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/semver"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// kindMatrixEntry is one job of the CI matrix: a catalog Kubernetes minor and
// its newest catalog kubelet, the version the job's kind node runs.
type kindMatrixEntry struct {
	Minor      string `json:"minor"`
	Kubernetes string `json:"kubernetes"`
}

// kindMatrix returns one entry per catalog Kubernetes minor, ascending.
func kindMatrix(cat *software.InfrastructureCatalog) ([]kindMatrixEntry, error) {
	minors := sortedMinors(cat)
	if len(minors) == 0 {
		return nil, errorx.IllegalState.New("the catalog has no kubernetes: minors")
	}
	out := make([]kindMatrixEntry, 0, len(minors))
	for _, k := range minors {
		kubelets, err := kubeletsOf(cat, k.Minor)
		if err != nil {
			return nil, err
		}
		out = append(out, kindMatrixEntry{Minor: k.Minor, Kubernetes: kubelets[len(kubelets)-1]})
	}
	return out, nil
}

// kindCase is one fresh install, then an upgrade when upgradeTo is set.
type kindCase struct {
	install, upgradeTo string
}

func (c kindCase) String() string {
	if c.upgradeTo == "" {
		return "install " + c.install
	}
	return fmt.Sprintf("install %s, upgrade to %s", c.install, c.upgradeTo)
}

// kindChart is the cases for one chart, in order. A CRD chart keeps its last
// install, so the charts after it can use its CRDs.
type kindChart struct {
	name  string
	cases []kindCase
	keep  bool
}

// kindPlan is everything one minor's job installs. Each Cilium case runs on a
// new cluster; the charts run on the cluster of the last one.
type kindPlan struct {
	minor, kubernetes string
	cilium            []kindCase
	charts            []kindChart
	notes             []string
}

// planKind builds the plan for minor from the catalog. Cilium gets each
// version fresh and each upgrade the upgrade planner makes (see ciliumCases).
// Every other chart with a recipe gets each
// version fresh and every upgrade from a lower allowed version to a higher
// one, since the planner moves a chart straight to its target.
func planKind(cat *software.InfrastructureCatalog, minor string, hasRecipe, isCRDChart func(string) bool) (kindPlan, error) {
	if err := validateMinor(minor); err != nil {
		return kindPlan{}, err
	}
	var k *software.KubernetesMinor
	var known []string
	for _, m := range sortedMinors(cat) {
		known = append(known, m.Minor)
		if m.Minor == minor {
			k = &m
		}
	}
	if k == nil {
		return kindPlan{}, errorx.IllegalArgument.New("Kubernetes minor %s is not in the catalog; it has %s", minor, strings.Join(known, ", "))
	}
	kubelets, err := kubeletsOf(cat, minor)
	if err != nil {
		return kindPlan{}, err
	}
	plan := kindPlan{minor: minor, kubernetes: kubelets[len(kubelets)-1]}

	var crd, rest []kindChart
	for _, name := range sortedClusterNames(cat) {
		meta, err := cat.GetClusterComponent(name)
		if err != nil {
			return kindPlan{}, err
		}
		versions, err := allowedSemverVersions(meta, *k)
		if err != nil {
			return kindPlan{}, err
		}
		switch {
		case name == software.CiliumComponentName:
			if len(versions) == 0 {
				return kindPlan{}, errorx.IllegalState.New("no cilium version allows Kubernetes %s, so the cluster has no CNI", minor)
			}
			if plan.cilium, err = ciliumCases(versions); err != nil {
				return kindPlan{}, err
			}
		case !hasRecipe(name):
			plan.notes = append(plan.notes, name+": skipped, no values recipe")
		case len(versions) == 0:
			plan.notes = append(plan.notes, fmt.Sprintf("%s: skipped, no version allowed on %s", name, minor))
		case isCRDChart(name):
			crd = append(crd, kindChart{name: name, cases: pairCases(versions), keep: true})
		default:
			rest = append(rest, kindChart{name: name, cases: pairCases(versions)})
		}
	}
	if plan.cilium == nil {
		return kindPlan{}, errorx.IllegalState.New("the catalog has no %s chart, so the cluster has no CNI", software.CiliumComponentName)
	}
	plan.charts = append(crd, rest...)
	return plan, nil
}

// allowedSemverVersions is allowedVersions, but a version that is not semver
// is an error instead of being left out.
func allowedSemverVersions(meta *software.ChartMetadata, k software.KubernetesMinor) ([]string, error) {
	for _, v := range sortedVersions(meta.Versions) {
		if _, err := semver.NewSemver(v); err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "%s version %q is not semver", meta.Name, v)
		}
	}
	return allowedVersions(meta, k)
}

// ciliumCases follows the upgrade planner's Cilium walk: an older patch goes
// to the newest patch of its minor, and a minor's newest patch goes to the
// next minor's newest patch. The newest version is installed only. versions
// are ascending.
func ciliumCases(versions []string) ([]kindCase, error) {
	var minors []string
	minorOf := map[string]string{}
	newest := map[string]string{}
	for _, v := range versions {
		m, err := minorsOf([]string{v})
		if err != nil {
			return nil, err
		}
		minorOf[v] = m[0]
		if _, ok := newest[m[0]]; !ok {
			minors = append(minors, m[0])
		}
		newest[m[0]] = v
	}
	out := make([]kindCase, 0, len(versions))
	for _, v := range versions {
		m := minorOf[v]
		c := kindCase{install: v}
		if v != newest[m] {
			c.upgradeTo = newest[m]
		} else if i := slices.Index(minors, m); i+1 < len(minors) {
			c.upgradeTo = newest[minors[i+1]]
		}
		out = append(out, c)
	}
	return out, nil
}

// pairCases installs each version and upgrades it to each higher one, then
// installs the highest version only.
func pairCases(versions []string) []kindCase {
	var out []kindCase
	for i, from := range versions {
		for _, to := range versions[i+1:] {
			out = append(out, kindCase{install: from, upgradeTo: to})
		}
	}
	return append(out, kindCase{install: versions[len(versions)-1]})
}

// validateMinor accepts a Kubernetes minor such as "1.36".
func validateMinor(minor string) error {
	if minor == "" {
		return errorx.IllegalArgument.New("a Kubernetes minor is required, such as 1.36")
	}
	if strings.Count(minor, ".") != 1 {
		return errorx.IllegalArgument.New("Kubernetes minor %q must be MAJOR.MINOR, such as 1.36", minor)
	}
	if _, err := semver.NewSemver(minor + ".0"); err != nil {
		return errorx.IllegalArgument.Wrap(err, "Kubernetes minor %q must be MAJOR.MINOR, such as 1.36", minor)
	}
	return nil
}
