// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const chartDigestAlgorithm = "sha256"

// chartDigestRE is the form task chart-checksums prints: a bare lowercase hex
// SHA256, the form the catalog stores.
var chartDigestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// chartBump is one version of one catalog chart to add.
type chartBump struct {
	meta    *software.ChartMetadata
	version string
	digest  string
	// kubernetes is the tested Kubernetes range; only Cilium versions have one.
	kubernetes *software.KubernetesRange
	// added is set when this run wrote the version.
	added bool
}

// bumpChart adds version of the catalog chart name with its digest, then runs
// the catalog checks and the chart's checks on every catalog Kubernetes minor,
// and prints a report. A version already in the catalog with the same digest
// changes nothing; with another digest it is an error. It fails when the report
// lists a problem; the file it wrote stays, so a re-run carries on.
func bumpChart(dir, name, version string, d bumpDeps, out io.Writer) error {
	if _, err := strictVersion(version); err != nil {
		return errorx.IllegalArgument.Wrap(err, "chart version")
	}
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "the catalog in %s does not load; fix it first (task catalog:check)", dir)
	}
	meta, err := chartToBump(cat, name)
	if err != nil {
		return err
	}
	b := chartBump{meta: meta, version: version}
	if b.digest, err = fetchChartDigest(d, meta, version); err != nil {
		return err
	}
	r := report{title: fmt.Sprintf("catalog bump chart %s %s", name, version)}
	if err := addChartVersion(dir, &b, &r); err != nil {
		return err
	}
	return finishChartBump(dir, b, d, &r, out)
}

// bumpCilium is bumpChart for Cilium, whose versions also carry the Kubernetes
// minors they are tested on. When the newest patch on the default's minor is
// newer than the default and passes the chart checks, it also moves the
// default to it.
func bumpCilium(dir, version string, d bumpDeps, out io.Writer) error {
	if _, err := strictVersion(version); err != nil {
		return errorx.IllegalArgument.Wrap(err, "Cilium version")
	}
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "the catalog in %s does not load; fix it first (task catalog:check)", dir)
	}
	meta, err := cat.GetClusterComponent(software.CiliumComponentName)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "the catalog has no %s chart", software.CiliumComponentName)
	}
	raw, err := d.ciliumRequirements(version)
	if err != nil {
		return errorx.ExternalError.Wrap(err, "read requirements.rst at Cilium v%s", version)
	}
	k, err := parseCiliumRequirements(raw)
	if err != nil {
		return errorx.IllegalFormat.Wrap(err, "requirements.rst at Cilium v%s; add the version by hand", version)
	}
	b := chartBump{meta: meta, version: version, kubernetes: &k}
	if b.digest, err = fetchChartDigest(d, meta, version); err != nil {
		return err
	}
	r := report{title: "catalog bump cilium " + version}
	if err := addChartVersion(dir, &b, &r); err != nil {
		return err
	}
	return finishChartBump(dir, b, d, &r, out)
}

// chartToBump returns the catalog chart name for bump chart. Charts with their
// own bump, and charts whose versions record a Kubernetes range it cannot
// know, are refused.
func chartToBump(cat *software.InfrastructureCatalog, name string) (*software.ChartMetadata, error) {
	switch name {
	case software.CiliumComponentName:
		return nil, errorx.IllegalArgument.New("use task bump:cilium -- VERSION: a Cilium version also needs its Kubernetes range")
	case software.SoloOperatorComponentName:
		return nil, errorx.IllegalArgument.New("use task bump:solo-operator VERSION=X.Y.Z: the solo-operator version must equal deps.SOLO_OPERATOR_VERSION")
	}
	meta, err := cat.GetClusterComponent(name)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "%q is not a catalog chart; the charts are %s", name, strings.Join(sortedClusterNames(cat), ", "))
	}
	for _, v := range sortedVersions(meta.Versions) {
		if meta.Versions[software.Version(v)].Kubernetes != nil {
			return nil, errorx.IllegalArgument.New("%s %s records a Kubernetes range, which bump:chart cannot know; add the version by hand", name, v)
		}
	}
	return meta, nil
}

func fetchChartDigest(d bumpDeps, meta *software.ChartMetadata, version string) (string, error) {
	raw, err := d.chartDigest(*meta, version)
	if err != nil {
		if meta.Type == software.ChartTypeOCI {
			return "", errorx.ExternalError.Wrap(err, "digest of %s %s; a chart on a private registry needs task registry:login:ghcr first", meta.Name, version)
		}
		return "", errorx.ExternalError.Wrap(err, "digest of %s %s", meta.Name, version)
	}
	digest := strings.TrimSuffix(raw, "\n")
	if !chartDigestRE.MatchString(digest) {
		return "", errorx.IllegalFormat.New("digest of %s %s is %q, not one line of 64 lowercase hex digits", meta.Name, version, truncate(raw))
	}
	return digest, nil
}

// addChartVersion writes b's version block into the file that lists the chart,
// unless the catalog already has it. A listed version must have b's digest and
// range: a different one is an error, never an overwrite.
func addChartVersion(dir string, b *chartBump, r *report) error {
	if cv, ok := b.meta.Versions[software.Version(b.version)]; ok {
		if cv.Algorithm != chartDigestAlgorithm || cv.Value != b.digest {
			return errorx.IllegalState.New("the catalog has %s %s with %s %s, but upstream gives sha256 %s; not overwritten. Check whether the chart was published again before changing it by hand",
				b.meta.Name, b.version, cv.Algorithm, cv.Value, b.digest)
		}
		if b.kubernetes != nil && (cv.Kubernetes == nil || *cv.Kubernetes != *b.kubernetes) {
			return errorx.IllegalState.New("the catalog has %s %s with Kubernetes %s, but requirements.rst at v%s lists %s to %s; not overwritten",
				b.meta.Name, b.version, rangeString(cv.Kubernetes), b.version, b.kubernetes.Min, b.kubernetes.Max)
		}
		return nil
	}
	file, data, blocks, err := chartFile(dir, b.meta.Name)
	if err != nil {
		return err
	}
	edited, err := insertChartVersion(data, blocks, *b)
	if err != nil {
		return errorx.IllegalFormat.Wrap(err, "%s", file)
	}
	written, err := writeCatalogFiles(dir, map[string][]byte{file: edited})
	if err != nil {
		return err
	}
	if len(written) == 0 {
		return errorx.IllegalState.New("%s %s is not in the catalog, but adding it left %s unchanged", b.meta.Name, b.version, file)
	}
	b.added = true
	r.changed = append(r.changed, fmt.Sprintf("%s: added %s %s", filepath.Join(dir, file), b.meta.Name, b.version))
	return nil
}

func rangeString(k *software.KubernetesRange) string {
	if k == nil {
		return "no range"
	}
	return k.Min + " to " + k.Max
}

// chartFile returns the one component file that lists chart under cluster:,
// with its content and the chart's version blocks.
func chartFile(dir, chart string) (string, []byte, []versionBlock, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return "", nil, nil, errorx.ExternalError.Wrap(err, "list %s", dir)
	}
	slices.Sort(files)
	var found []string
	var data []byte
	for _, f := range files {
		name := filepath.Base(f)
		if name == defaultsFile {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			return "", nil, nil, errorx.ExternalError.Wrap(err, "read %s", f)
		}
		names, err := componentNames(raw, sectionCluster)
		if err != nil {
			return "", nil, nil, errorx.IllegalFormat.Wrap(err, "%s", name)
		}
		if slices.Contains(names, chart) {
			found = append(found, name)
			data = raw
		}
	}
	switch len(found) {
	case 0:
		return "", nil, nil, errorx.IllegalState.New("no file in %s lists chart %s under cluster:", dir, chart)
	case 1:
	default:
		return "", nil, nil, errorx.IllegalState.New("%s list chart %s; add the version by hand to the right one", strings.Join(found, " and "), chart)
	}
	blocks, err := versionBlocks(data, sectionCluster, chart)
	if err != nil {
		return "", nil, nil, errorx.IllegalFormat.Wrap(err, "%s", found[0])
	}
	if len(blocks) == 0 {
		return "", nil, nil, errorx.IllegalState.New("%s lists chart %s with no versions", found[0], chart)
	}
	return found[0], data, blocks, nil
}

// insertChartVersion returns data with b's version block after the highest
// version below it, or before the lowest, so the versions stay ascending. The
// block is indented like the first existing one.
func insertChartVersion(data []byte, blocks []versionBlock, b chartBump) ([]byte, error) {
	lines := splitLines(data)
	first := blocks[0]
	keyIndent := indent(lines[first.Key])
	fieldIndent := -1
	for _, l := range lines[first.Key+1 : first.End] {
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(strings.TrimSpace(l), "#") {
			fieldIndent = indent(l)
			break
		}
	}
	if fieldIndent <= keyIndent {
		return nil, errorx.IllegalFormat.New("%s %s has no field indented under its key", b.meta.Name, first.Version)
	}
	key, field := strings.Repeat(" ", keyIndent), strings.Repeat(" ", fieldIndent)
	var text bytes.Buffer
	fmt.Fprintf(&text, "%s%s:\n", key, b.version)
	fmt.Fprintf(&text, "%salgorithm: '%s'\n", field, chartDigestAlgorithm)
	fmt.Fprintf(&text, "%schecksum: '%s'\n", field, b.digest)
	if b.kubernetes != nil {
		fmt.Fprintf(&text, "%skubernetes: {min: '%s', max: '%s'}\n", field, b.kubernetes.Min, b.kubernetes.Max)
	}

	var below, lowest *versionBlock
	for i := range blocks {
		c, err := compareVersions(blocks[i].Version, b.version)
		if err != nil {
			return nil, err
		}
		if c < 0 {
			if below == nil {
				below = &blocks[i]
			} else if c2, err := compareVersions(blocks[i].Version, below.Version); err != nil {
				return nil, err
			} else if c2 > 0 {
				below = &blocks[i]
			}
		}
		if lowest == nil {
			lowest = &blocks[i]
		} else if c2, err := compareVersions(blocks[i].Version, lowest.Version); err != nil {
			return nil, err
		} else if c2 < 0 {
			lowest = &blocks[i]
		}
	}
	if below != nil {
		return insertAfter(data, *below, text.Bytes())
	}
	var out bytes.Buffer
	for _, l := range lines[:lowest.Start] {
		out.WriteString(l + "\n")
	}
	out.Write(text.Bytes())
	out.WriteString(strings.Join(lines[lowest.Start:], "\n"))
	return out.Bytes(), nil
}

// moveCiliumDefault moves the default Cilium to the newest catalog patch of its
// minor when passed says that patch passed the chart checks. The upgrade
// planner takes the newest Cilium of each minor as its rung (MatrixFromCatalog),
// so a newer patch left beside the default would make upgrades and new installs
// disagree. A patch that failed stays out of the default, with a step. A new
// minor stays a person's call. It returns the change made and the step left.
func moveCiliumDefault(dir string, passed map[string]bool) (string, string, error) {
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return "", "", errorx.IllegalState.Wrap(err, "load %s", dir)
	}
	cilium, err := cat.GetClusterComponent(software.CiliumComponentName)
	if err != nil {
		return "", "", err
	}
	def := string(cilium.Default)
	defMinor, err := minorOf(def)
	if err != nil {
		return "", "", errorx.IllegalFormat.Wrap(err, "the default %s", software.CiliumComponentName)
	}
	newest := newestOfMinor(cilium, defMinor)
	if newest == def {
		return "", "", nil
	}
	if !passed[newest] {
		return "", fmt.Sprintf("Cilium %s is the newest %s patch, so upgrades go to it, but it did not pass the chart checks above, so the default stays %s. Fix or drop %s; once it passes, run task bump:cilium -- %s again to move the default.",
			newest, defMinor, def, newest, newest), nil
	}
	data, err := os.ReadFile(filepath.Join(dir, defaultsFile))
	if err != nil {
		return "", "", errorx.ExternalError.Wrap(err, "read %s", defaultsFile)
	}
	edited, err := setDefault(data, sectionCluster, software.CiliumComponentName, newest)
	if err != nil {
		return "", "", err
	}
	written, err := writeCatalogFiles(dir, map[string][]byte{defaultsFile: edited})
	if err != nil {
		return "", "", err
	}
	if len(written) == 0 {
		return "", "", errorx.IllegalState.New("moving the %s default from %s to %s left %s unchanged", software.CiliumComponentName, def, newest, defaultsFile)
	}
	return fmt.Sprintf("%s %s -> %s", software.CiliumComponentName, def, newest), "", nil
}

// finishChartBump runs the catalog checks and b's chart checks, adds the steps
// left for a person, and prints the report.
func finishChartBump(dir string, b chartBump, d bumpDeps, r *report, out io.Writer) error {
	r.findings = append(r.findings, checkCatalog(dir)...)
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		// checkCatalog has reported it as a load finding.
		r.print(out)
		return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
	}
	minimumSteps, passed := chartBumpChecks(r, cat, dir, b, d.openCharts)
	if b.kubernetes != nil {
		moved, step, err := moveCiliumDefault(dir, passed)
		if err != nil {
			r.findings = append(r.findings, finding{checkDefaults, defaultsFile, err.Error()})
		}
		if moved != "" {
			r.changed = append(r.changed, fmt.Sprintf("%s: %s", filepath.Join(dir, defaultsFile), moved))
			if cat, err = software.LoadCatalogDir(dir); err != nil {
				r.findings = append(r.findings, finding{checkLoad, dir, err.Error()})
				r.print(out)
				return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
			}
		}
		if step != "" {
			r.steps = append(r.steps, step)
		}
		r.steps = append(r.steps, ciliumBumpSteps(r, cat, b)...)
	} else {
		r.steps = append(r.steps, chartBumpSteps(r, cat, b)...)
	}
	r.steps = append(r.steps, minimumSteps...)
	if len(r.changed) > 0 || len(r.findings) > 0 {
		r.steps = append(r.steps, "Review the diff, then run task catalog:check -- -charts, task lint and the unit tests. Update tests that pin catalog versions, such as TestMatrixFromCatalog.")
	}
	r.print(out)
	if len(r.findings) > 0 {
		return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
	}
	return nil
}

// chartBumpChecks runs the chart checks on every catalog minor and keeps those
// of b's chart: each minor's results, the minors b's version works on, and the
// minimums they suggest. It returns the steps for chart minimums, and the
// versions of the chart that passed: checked on at least one minor, with no
// problem on any and no finding of their own, such as a failed pull.
func chartBumpChecks(r *report, cat *software.InfrastructureCatalog, dir string, b chartBump, open sourceFactory) ([]string, map[string]bool) {
	passed := map[string]bool{}
	src, cleanup, err := open()
	if err != nil {
		r.findings = append(r.findings, finding{checkChart, "source", err.Error()})
		return nil, passed
	}
	defer cleanup()
	name := b.meta.Name
	results, findings, notes := chartResults(cat, src, nil)
	for _, f := range findings {
		if f.subject == name || strings.HasPrefix(f.subject, name+" ") || f.subject == "kubernetes" || strings.HasPrefix(f.subject, "kubernetes ") {
			r.findings = append(r.findings, f)
		}
	}
	for _, n := range notes {
		if strings.HasPrefix(n, name+":") {
			r.notes = append(r.notes, n)
		}
	}

	byMinor := map[string][]chartResult{}
	var minors []string
	for _, res := range results {
		if res.Chart != name {
			continue
		}
		if _, ok := byMinor[res.Minor]; !ok {
			minors = append(minors, res.Minor)
		}
		byMinor[res.Minor] = append(byMinor[res.Minor], res)
	}
	var mine []chartResult
	for _, m := range minors {
		mine = append(mine, byMinor[m]...)
	}
	r.findings = append(r.findings, resultFindings(mine)...)
	failed := map[string]bool{}
	for _, f := range findings {
		if v, ok := strings.CutPrefix(f.subject, name+" "); ok {
			failed[v] = true
		}
	}
	for _, res := range mine {
		switch {
		case len(res.Problems) > 0:
			failed[res.Version] = true
		case res.Skipped == "":
			passed[res.Version] = true
		}
	}
	for v := range failed {
		delete(passed, v)
	}
	if len(minors) == 0 {
		return nil, passed
	}

	var lines, works []string
	for _, m := range minors {
		var parts []string
		for _, res := range byMinor[m] {
			status := "ok"
			switch {
			case res.Skipped != "":
				status = "skipped, " + res.Skipped
			case len(res.Problems) > 0:
				status = strings.Join(res.Problems, "; ")
			}
			parts = append(parts, res.Version+" "+status)
			if res.Version == b.version && res.Skipped == "" && len(res.Problems) == 0 {
				works = append(works, m)
			}
		}
		lines = append(lines, fmt.Sprintf("%s (%s): %s", m, byMinor[m][0].KubeVersion, strings.Join(parts, "; ")))
	}
	r.section(name+" on each Kubernetes minor", lines...)
	if len(works) == 0 {
		works = []string{"no catalog minor"}
	}
	r.section(fmt.Sprintf("%s %s works on", name, b.version), strings.Join(works, ", "))

	files, err := minorFiles(dir)
	if err != nil {
		r.findings = append(r.findings, finding{checkChart, name, err.Error()})
		return nil, passed
	}
	minimums := map[string]software.Version{}
	for _, k := range cat.Kubernetes {
		if v, ok := k.Charts[name]; ok {
			minimums[k.Minor] = v
		}
	}
	var proposals, steps []string
	for _, m := range minors {
		p, err := proposeMinimum(byMinor[m])
		if err != nil {
			r.findings = append(r.findings, finding{checkChart, name, err.Error()})
			continue
		}
		current := string(minimums[m])
		switch {
		case p.NewestFails:
			newest := p.Failing[len(p.Failing)-1]
			proposals = append(proposals, fmt.Sprintf("%s: no minimum fits; the newest checked version %s fails, while %s pass", m, newest, strings.Join(p.Passing, ", ")))
			steps = append(steps, fmt.Sprintf("%s %s fails on %s while %s pass there. A minimum cannot leave out a version above it: fix or drop %s before it is used on %s.",
				name, newest, m, strings.Join(p.Passing, ", "), newest, m))
		case p.NoneWorks:
			proposals = append(proposals, fmt.Sprintf("%s: none; every checked version fails (%s)", m, strings.Join(p.Failing, ", ")))
			steps = append(steps, fmt.Sprintf("No catalog version of %s passes on %s (failing: %s). Add a newer one (task bump:chart) and set it as the %s minimum in %s.",
				name, m, strings.Join(p.Failing, ", "), m, files[m]))
		case p.Minimum != "" && p.Minimum != current:
			proposals = append(proposals, fmt.Sprintf("%s: '%s' (fails: %s)", m, p.Minimum, strings.Join(p.Failing, ", ")))
			steps = append(steps, fmt.Sprintf("Set the %s minimum for %s to '%s' under charts: in %s.", name, m, p.Minimum, files[m]))
		case current != "":
			proposals = append(proposals, fmt.Sprintf("%s: '%s', as written", m, current))
		}
	}
	if len(proposals) > 0 {
		r.section("Chart minimums for "+name, proposals...)
	}
	return steps, passed
}

// chartBumpSteps are the steps no check can do for a chart version other than
// the default. They depend on the catalog, not on what this run wrote, so a
// re-run lists them until a person moves the default.
func chartBumpSteps(r *report, cat *software.InfrastructureCatalog, b chartBump) []string {
	name, v := b.meta.Name, b.version
	def := string(b.meta.Default)
	c, err := compareVersions(v, def)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, name, err.Error()})
		return nil
	}
	switch {
	case c == 0:
		return nil
	case c < 0:
		if b.added {
			return []string{fmt.Sprintf("Read the %s %s release notes for changes our values must override.", name, v)}
		}
		return nil
	}
	return []string{
		fmt.Sprintf("Read the %s release notes from %s (the default) to %s for new defaults our values must override.", name, def, v),
		fmt.Sprintf("Install and upgrade %s %s on a cluster: rendering does not catch what only the API server rejects.", name, v),
		fmt.Sprintf("To make %s the default, set %s to \"%s\" under cluster: in %s. It must meet the %s minimum of the default Kubernetes minor%s.", v, name, v, defaultsFile, name, defaultMinorSuffix(r, cat)),
	}
}

// ciliumBumpSteps are the steps for a Cilium version. A patch on the default's
// minor is the default already (moveCiliumDefault). A higher minor keeps its
// steps until a person makes it the default; a lower one only changes the
// upgrade rung of clusters on that minor.
func ciliumBumpSteps(r *report, cat *software.InfrastructureCatalog, b chartBump) []string {
	v := b.version
	minor, err := minorOf(v)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, software.CiliumComponentName, err.Error()})
		return nil
	}
	cilium, err := cat.GetClusterComponent(software.CiliumComponentName)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, software.CiliumComponentName, err.Error()})
		return nil
	}
	def := string(cilium.Default)
	defMinor, err := minorOf(def)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, software.CiliumComponentName, err.Error()})
		return nil
	}
	notes := fmt.Sprintf("Read the Cilium %s release notes at https://github.com/cilium/cilium/releases/tag/v%s.", v, v)
	above, err := minorLess(defMinor, minor)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, software.CiliumComponentName, err.Error()})
		return nil
	}
	if !above {
		if minor != defMinor {
			r.notes = append(r.notes, fmt.Sprintf("cilium: clusters upgrading on Cilium %s now go to %s, the newest patch of that minor.", minor, newestOfMinor(cilium, minor)))
		}
		if b.added {
			return []string{notes}
		}
		return nil
	}

	var steps []string
	if newCiliumMinor(cilium, minor, v) {
		steps = append(steps, ciliumCLIStep(r, cat, minor))
	}
	steps = append(steps,
		fmt.Sprintf("Read the upgrade notes at https://docs.cilium.io/en/v%s/operations/upgrade/ and %s", minor, strings.TrimPrefix(notes, "Read ")),
		fmt.Sprintf("Install Cilium %s and upgrade to it from %s on a cluster.", v, def),
		fmt.Sprintf("To make %s the default, set %s to \"%s\" under cluster: in %s. Its range %s must include the default Kubernetes minor%s.",
			v, software.CiliumComponentName, v, defaultsFile, rangeString(b.kubernetes), defaultMinorSuffix(r, cat)),
	)
	return steps
}

// newCiliumMinor reports whether no catalog Cilium other than v is on minor.
func newCiliumMinor(cilium *software.ChartMetadata, minor, v string) bool {
	for _, other := range sortedVersions(cilium.Versions) {
		if other != v && strings.HasPrefix(other, minor+".") {
			return false
		}
	}
	return true
}

// newestOfMinor returns the newest version of c on minor, or "" if none.
func newestOfMinor(c *software.ChartMetadata, minor string) string {
	newest := ""
	for _, v := range sortedVersions(c.Versions) {
		if strings.HasPrefix(v, minor+".") {
			newest = v
		}
	}
	return newest
}

// ciliumCLIStep asks a person to check the cilium CLI: kube cluster upgrade
// runs cilium upgrade with the host default, and cilium-cli publishes no
// machine-readable list of the Cilium versions it supports.
func ciliumCLIStep(r *report, cat *software.InfrastructureCatalog, minor string) string {
	cli := "default"
	if a, err := cat.GetHostArtifact(software.CiliumBinaryName); err != nil {
		r.notes = append(r.notes, "could not read the cilium CLI default: "+err.Error())
	} else {
		cli = string(a.Default)
	}
	return fmt.Sprintf("Cilium %s is new to the catalog. kube cluster upgrade runs cilium upgrade with the cilium CLI %s, the host default in %s. Check that it supports Cilium %s: https://github.com/cilium/cilium-cli/releases. If not, add a newer cilium CLI to host-tools.yaml and run task host-checksums -- -write.",
		minor, cli, defaultsFile, minor)
}

// defaultMinorSuffix returns " (<minor>)" for the default kubelet's minor, or
// "" with a note when it cannot be read.
func defaultMinorSuffix(r *report, cat *software.InfrastructureCatalog) string {
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	if err != nil {
		r.notes = append(r.notes, "could not read the default Kubernetes minor: "+err.Error())
		return ""
	}
	m, err := minorOf(string(kubelet.Default))
	if err != nil {
		r.notes = append(r.notes, "could not read the default Kubernetes minor: "+err.Error())
		return ""
	}
	return " (" + m + ")"
}
