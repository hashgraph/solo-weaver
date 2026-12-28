// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/joomcode/errorx"
	"gopkg.in/yaml.v3"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const (
	checkFill     = "fill"
	checkDefaults = "defaults"
)

// minorFileFormat names the file a bump writes for a new Kubernetes minor.
const minorFileFormat = "host-k8s-%s.yaml"

// minorTarget says where a bump of one Kubernetes minor writes.
type minorTarget struct {
	minor string
	file  string // base name of the minor's file
	isNew bool
	// prevMinor and prevFile are the minor below a new one and its file, which
	// the new file is copied from.
	prevMinor, prevFile string
}

// bumpKubernetes adds the latest Kubernetes and cri-o patch of minor to the
// catalog in dir: a new host-k8s-<minor>.yaml for the next minor, or new
// version blocks in an existing minor's file. It then fills the checksums,
// moves the host defaults on that minor to its newest patch, runs the catalog
// and chart checks, and prints a report. It fails when the report lists a
// problem; the files it wrote stay, so a re-run carries on.
func bumpKubernetes(dir, minor string, d bumpDeps, out io.Writer) error {
	if _, _, err := parseMinor(minor); err != nil {
		return err
	}
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "the catalog in %s does not load; fix it first (task catalog:check)", dir)
	}
	t, err := targetFor(dir, cat, minor)
	if err != nil {
		return err
	}
	kube, err := fetchLatestPatch(d.kubernetesPatch, minor, "Kubernetes")
	if err != nil {
		return err
	}
	crio, err := fetchLatestPatch(d.crioPatch, minor, software.CrioArtifactName)
	if err != nil {
		return err
	}
	patches := map[string]string{
		software.KubeletArtifactName: kube,
		software.KubeadmBinaryName:   kube,
		software.KubectlBinaryName:   kube,
		software.CrioArtifactName:    crio,
	}

	var data []byte
	var added []string
	if t.isNew {
		data, added, err = newMinorFile(dir, t, patches)
	} else {
		data, added, err = addPatches(dir, t, patches)
	}
	if err != nil {
		return err
	}

	r := report{title: "catalog bump kubernetes " + minor}
	written, err := writeCatalogFiles(dir, map[string][]byte{t.file: data})
	if err != nil {
		return err
	}
	if len(written) > 0 {
		what := "added " + strings.Join(added, ", ")
		if t.isNew {
			what = "new file: " + strings.Join(added, ", ")
		}
		r.changed = append(r.changed, fmt.Sprintf("%s: %s", filepath.Join(dir, t.file), what))
	}

	filled, fillFindings := fillEmptyBlocks(dir, t.file, d.fillHostChecksums)
	if len(filled) > 0 {
		r.changed = append(r.changed, "checksums filled: "+strings.Join(filled, ", "))
	}
	r.findings = append(r.findings, fillFindings...)

	cat, err = software.LoadCatalogDir(dir)
	if err != nil {
		r.findings = append(r.findings, checkCatalog(dir)...) // reports the load failure
		r.print(out)
		return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
	}
	before := len(r.findings)
	minimumSteps := reportChartChecks(&r, cat, t, d.openCharts)
	chartsPass := len(r.findings) == before
	defaultSteps := moveDefaultsIfChecked(&r, dir, t, len(fillFindings) == 0, chartsPass)

	r.findings = append(r.findings, checkCatalog(dir)...)
	if cat, err = software.LoadCatalogDir(dir); err != nil {
		r.print(out) // checkCatalog has just reported it as a load finding
		return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
	}
	r.steps = append(r.steps, defaultSteps...)
	r.steps = append(r.steps, ciliumSteps(&r, cat, t)...)
	r.steps = append(r.steps, minimumSteps...)
	r.steps = append(r.steps, personSteps(&r, cat, t, kube, crio, union(added, filled))...)
	r.steps = append(r.steps, otherMinorSteps(&r, cat, minor, d)...)
	if len(r.changed) > 0 || len(r.findings) > 0 {
		r.steps = append(r.steps, "Review the diff, then run task catalog:check -- -charts, task lint and the unit tests. Update tests that pin catalog versions, such as TestMatrixFromCatalog.")
	}

	r.print(out)
	if len(r.findings) > 0 {
		return errorx.IllegalState.New("%d problem(s) after the bump; see the report", len(r.findings))
	}
	return nil
}

// targetFor finds the file of minor, or, for the minor after the highest
// catalog minor, the file to copy it from. Any other minor is refused, since
// the upgrade ladder has no gaps.
func targetFor(dir string, cat *software.InfrastructureCatalog, minor string) (minorTarget, error) {
	byMinor, err := minorFiles(dir)
	if err != nil {
		return minorTarget{}, err
	}
	minors := catalogMinors(cat)
	if len(minors) == 0 {
		return minorTarget{}, errorx.IllegalState.New("the catalog in %s lists no Kubernetes minor", dir)
	}
	if file, ok := byMinor[minor]; ok {
		return minorTarget{minor: minor, file: file}, nil
	}
	if slices.Contains(minors, minor) {
		return minorTarget{}, errorx.IllegalState.New("minor %s is in the catalog but in no file's kubernetes: list", minor)
	}
	highest := minors[len(minors)-1]
	next, err := nextMinor(highest)
	if err != nil {
		return minorTarget{}, err
	}
	if minor != next {
		lower, err := minorLess(minor, minors[0])
		if err != nil {
			return minorTarget{}, err
		}
		if lower {
			return minorTarget{}, errorx.IllegalArgument.New("minor %s is below the lowest catalog minor %s", minor, minors[0])
		}
		return minorTarget{}, errorx.IllegalArgument.New("minor %s is not in the catalog and is not the next minor %s; the upgrade ladder cannot skip a minor", minor, next)
	}
	prevFile, ok := byMinor[highest]
	if !ok {
		return minorTarget{}, errorx.IllegalState.New("minor %s is in the catalog but in no file's kubernetes: list", highest)
	}
	file := fmt.Sprintf(minorFileFormat, minor)
	if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
		return minorTarget{}, errorx.IllegalState.New("%s exists but does not list minor %s under kubernetes:", file, minor)
	} else if !os.IsNotExist(err) {
		return minorTarget{}, errorx.ExternalError.Wrap(err, "stat %s", file)
	}
	return minorTarget{minor: minor, file: file, isNew: true, prevMinor: highest, prevFile: prevFile}, nil
}

// minorFiles maps each minor a component file lists under kubernetes: to the
// file. A file must list at most one minor, since a bump edits a minor's file
// as a whole.
func minorFiles(dir string) (map[string]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "list %s", dir)
	}
	slices.Sort(files)
	out := map[string]string{}
	for _, f := range files {
		name := filepath.Base(f)
		if name == defaultsFile {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, errorx.ExternalError.Wrap(err, "read %s", f)
		}
		minors, err := kubernetesMinors(data)
		if err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "%s", name)
		}
		if len(minors) > 1 {
			return nil, errorx.IllegalFormat.New("%s lists %d minors under kubernetes:; a bump needs one minor per file", name, len(minors))
		}
		for m := range minors {
			out[m] = name
		}
	}
	return out, nil
}

func catalogMinors(cat *software.InfrastructureCatalog) []string {
	var out []string
	for _, k := range sortedMinors(cat) {
		out = append(out, k.Minor)
	}
	return out
}

func minorLess(a, b string) (bool, error) {
	aMajor, aMinor, err := parseMinor(a)
	if err != nil {
		return false, err
	}
	bMajor, bMinor, err := parseMinor(b)
	if err != nil {
		return false, err
	}
	return aMajor < bMajor || (aMajor == bMajor && aMinor < bMinor), nil
}

func fetchLatestPatch(fetch func(string) ([]byte, error), minor, what string) (string, error) {
	raw, err := fetch(minor)
	if err != nil {
		return "", errorx.ExternalError.Wrap(err, "latest %s patch of %s", what, minor)
	}
	return parseLatestPatch(raw, minor)
}

// patchOf returns the upstream patch a host component of a minor's file
// follows: Kubernetes for kubelet, kubeadm and kubectl, cri-o for cri-o.
func patchOf(patches map[string]string, component string) (string, error) {
	v, ok := patches[component]
	if !ok {
		return "", errorx.IllegalFormat.New("host component %s has no upstream patch source; a minor's file holds only %s",
			component, strings.Join(sortedKeys(patches), ", "))
	}
	return v, nil
}

// addPatches adds a block for each component of the minor's file whose
// upstream patch is newer than its newest block. An upstream patch older than
// the catalog's is an error, and nothing is written.
func addPatches(dir string, t minorTarget, patches map[string]string) ([]byte, []string, error) {
	data, err := os.ReadFile(filepath.Join(dir, t.file))
	if err != nil {
		return nil, nil, errorx.ExternalError.Wrap(err, "read %s", t.file)
	}
	components, err := componentNames(data, sectionHost)
	if err != nil {
		return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.file)
	}
	before := data
	var added []string
	for _, name := range components {
		patch, err := patchOf(patches, name)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.file)
		}
		blocks, err := blocksOn(data, t, name)
		if err != nil {
			return nil, nil, err
		}
		newest, last, err := newestAndLast(blocks)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s %s", t.file, name)
		}
		cmp, err := compareVersions(patch, newest.Version)
		if err != nil {
			return nil, nil, err
		}
		if cmp < 0 {
			return nil, nil, errorx.IllegalState.New("upstream's latest %s patch %s is older than the catalog's %s; nothing written", name, patch, newest.Version)
		}
		if cmp == 0 {
			continue
		}
		clone, err := cloneBlock(data, newest, patch)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s %s", t.file, name)
		}
		if data, err = insertAfter(data, last, clone); err != nil {
			return nil, nil, err
		}
		added = append(added, name+" "+patch)
	}
	if err := onlyAddsVersions(before, data); err != nil {
		return nil, nil, errorx.IllegalState.Wrap(err, "%s: refusing the edit; nothing written", t.file)
	}
	return data, added, nil
}

// onlyAddsVersions checks that every host version in before parses to the same
// value in after. The text edits must only add blocks, and the loader accepts
// a block cut short, such as an empty archives:, so the check is done here.
func onlyAddsVersions(before, after []byte) error {
	old, err := hostVersions(before)
	if err != nil {
		return err
	}
	edited, err := hostVersions(after)
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(old) {
		for _, v := range sortedKeys(old[name]) {
			if !reflect.DeepEqual(old[name][v], edited[name][v]) {
				return errorx.IllegalState.New("the edit changes %s %s", name, v)
			}
		}
	}
	return nil
}

// hostVersions decodes the version entries of each host component.
func hostVersions(data []byte) (map[string]map[string]any, error) {
	var doc struct {
		Host []struct {
			Name     string         `yaml:"name"`
			Versions map[string]any `yaml:"versions"`
		} `yaml:"host"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, errorx.IllegalFormat.Wrap(err, "parse host versions")
	}
	out := map[string]map[string]any{}
	for _, h := range doc.Host {
		out[h.Name] = h.Versions
	}
	return out, nil
}

// newMinorFile copies the previous minor's file for t.minor: the header and
// the kubernetes: entry name the new minor, with the previous minor's chart
// minimums kept, and each host component has one block, the newest of the
// previous minor renamed to the new patch, with empty checksums.
func newMinorFile(dir string, t minorTarget, patches map[string]string) ([]byte, []string, error) {
	data, err := os.ReadFile(filepath.Join(dir, t.prevFile))
	if err != nil {
		return nil, nil, errorx.ExternalError.Wrap(err, "read %s", t.prevFile)
	}
	keys, err := topLevelKeys(data)
	if err != nil {
		return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.prevFile)
	}
	for _, k := range keys {
		if k != "kubernetes" && k != sectionHost {
			return nil, nil, errorx.IllegalFormat.New("%s has a %s: section; a minor's file holds only kubernetes: and host:", t.prevFile, k)
		}
	}
	minors, err := kubernetesMinors(data)
	if err != nil {
		return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.prevFile)
	}
	minorLine, ok := minors[t.prevMinor]
	if !ok || len(minors) != 1 {
		return nil, nil, errorx.IllegalFormat.New("%s must list only minor %s under kubernetes:", t.prevFile, t.prevMinor)
	}

	lines := splitLines(data)
	for i := 0; i < len(lines) && !isTopLevelKey(lines[i]); i++ {
		lines[i] = replaceVersion(lines[i], t.prevMinor, t.minor)
	}
	renamed := replaceVersion(lines[minorLine], t.prevMinor, t.minor)
	if renamed == lines[minorLine] {
		return nil, nil, errorx.IllegalFormat.New("%s line %d: minor %s not found", t.prevFile, minorLine+1, t.prevMinor)
	}
	lines[minorLine] = renamed
	data = []byte(strings.Join(lines, "\n"))

	components, err := componentNames(data, sectionHost)
	if err != nil {
		return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.prevFile)
	}
	prev := minorTarget{minor: t.prevMinor, file: t.prevFile}
	var added []string
	for _, name := range components {
		patch, err := patchOf(patches, name)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s", t.prevFile)
		}
		blocks, err := blocksOn(data, prev, name)
		if err != nil {
			return nil, nil, err
		}
		newest, _, err := newestAndLast(blocks)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s %s", t.prevFile, name)
		}
		clone, err := cloneBlock(data, newest, patch)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s %s", t.prevFile, name)
		}
		lines := splitLines(data)
		first, end := blocks[0].Start, blocks[len(blocks)-1].End
		var b strings.Builder
		for _, l := range lines[:first] {
			b.WriteString(l + "\n")
		}
		b.Write(clone)
		b.WriteString(strings.Join(lines[end:], "\n"))
		data = []byte(b.String())
		added = append(added, name+" "+patch)
	}

	// Check the result here rather than trust the text edits above.
	got, err := kubernetesMinors(data)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := got[t.minor]; !ok || len(got) != 1 {
		return nil, nil, errorx.IllegalState.New("the new %s does not list only minor %s", t.file, t.minor)
	}
	for _, name := range components {
		blocks, err := versionBlocks(data, sectionHost, name)
		if err != nil {
			return nil, nil, err
		}
		if len(blocks) != 1 || blocks[0].Version != patches[name] {
			return nil, nil, errorx.IllegalState.New("the new %s does not hold exactly %s %s", t.file, name, patches[name])
		}
	}
	return data, added, nil
}

// union returns a followed by the items of b it lacks.
func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func isTopLevelKey(line string) bool {
	return line != "" && line[0] != ' ' && line[0] != '#' && line[0] != '-' && strings.Contains(line, ":")
}

// blocksOn returns the blocks of a host component in t's file, each of which
// must be a version of t's minor.
func blocksOn(data []byte, t minorTarget, name string) ([]versionBlock, error) {
	blocks, err := versionBlocks(data, sectionHost, name)
	if err != nil {
		return nil, errorx.IllegalFormat.Wrap(err, "%s", t.file)
	}
	if len(blocks) == 0 {
		return nil, errorx.IllegalFormat.New("%s lists no version of %s", t.file, name)
	}
	for _, b := range blocks {
		m, err := minorOf(b.Version)
		if err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "%s %s", t.file, name)
		}
		if m != t.minor {
			return nil, errorx.IllegalFormat.New("%s lists %s %s, which is not on minor %s", t.file, name, b.Version, t.minor)
		}
	}
	return blocks, nil
}

// newestAndLast returns the block with the highest version and the block that
// ends last in the file.
func newestAndLast(blocks []versionBlock) (versionBlock, versionBlock, error) {
	newest, last := blocks[0], blocks[0]
	for _, b := range blocks[1:] {
		cmp, err := compareVersions(b.Version, newest.Version)
		if err != nil {
			return versionBlock{}, versionBlock{}, err
		}
		if cmp > 0 {
			newest = b
		}
		if b.End > last.End {
			last = b
		}
	}
	return newest, last, nil
}

// fillEmptyBlocks runs fill for every block of file that has an empty checksum,
// not only the blocks this run added, so a stopped run finishes on a re-run.
// Each failure, and each block still empty after its fill claimed success, is
// a finding.
func fillEmptyBlocks(dir, file string, fill func(name, version string) error) ([]string, []finding) {
	pending, err := emptyBlocks(dir, file)
	if err != nil {
		return nil, []finding{{checkFill, file, err.Error()}}
	}
	var filled []string
	var findings []finding
	failed := map[string]bool{}
	for _, p := range pending {
		if err := fill(p[0], p[1]); err != nil {
			findings = append(findings, finding{checkFill, p[0] + " " + p[1], err.Error()})
			failed[p[0]+" "+p[1]] = true
			continue
		}
		filled = append(filled, p[0]+" "+p[1])
	}
	if len(filled) == 0 {
		return nil, findings
	}
	still, err := emptyBlocks(dir, file)
	if err != nil {
		return filled, append(findings, finding{checkFill, file, err.Error()})
	}
	for _, p := range still {
		if !failed[p[0]+" "+p[1]] {
			findings = append(findings, finding{checkFill, p[0] + " " + p[1], "still has an empty checksum after task host-checksums -write"})
			filled = slices.DeleteFunc(filled, func(s string) bool { return s == p[0]+" "+p[1] })
		}
	}
	return filled, findings
}

// emptyBlocks lists the (component, version) blocks of file with an empty
// checksum, in file order.
func emptyBlocks(dir, file string) ([][2]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "read %s", file)
	}
	components, err := componentNames(data, sectionHost)
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for _, name := range components {
		blocks, err := versionBlocks(data, sectionHost, name)
		if err != nil {
			return nil, err
		}
		for _, b := range blocks {
			if hasEmptyChecksum(data, b) {
				out = append(out, [2]string{name, b.Version})
			}
		}
	}
	return out, nil
}

// moveDefaultsIfChecked moves the defaults on t's minor to its newest patch
// only when every checksum is filled and the chart checks on that patch pass,
// so a patch known to be bad never becomes the default. Otherwise the defaults
// stay, the planner keeps reporting that the default is not its minor's
// newest patch, and the returned step says what to fix before a re-run moves
// them.
func moveDefaultsIfChecked(r *report, dir string, t minorTarget, filled, chartsPass bool) []string {
	updated, moved, err := planDefaults(dir, t)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, defaultsFile, err.Error()})
		return nil
	}
	if len(moved) == 0 {
		return nil
	}
	rerun := fmt.Sprintf("re-run task bump:kubernetes -- %s to move them", t.minor)
	switch {
	case !filled:
		return []string{fmt.Sprintf("Fix the fill problems above, then %s. The defaults stay until every checksum is filled: %s.",
			rerun, strings.Join(moved, ", "))}
	case !chartsPass:
		return []string{fmt.Sprintf("The newest %s patch fails the chart checks above: fix or drop it, then %s. The defaults stay until then: %s.",
			t.minor, rerun, strings.Join(moved, ", "))}
	}
	if _, err := writeCatalogFiles(dir, map[string][]byte{defaultsFile: updated}); err != nil {
		r.findings = append(r.findings, finding{checkDefaults, defaultsFile, err.Error()})
		return nil
	}
	r.changed = append(r.changed, fmt.Sprintf("%s: %s", filepath.Join(dir, defaultsFile), strings.Join(moved, ", ")))
	return nil
}

// planDefaults returns defaults.yaml with the default of each host component
// of t's file that is on t's minor set to the newest catalog patch of that
// minor, and the moves made. The upgrade planner needs the default Kubernetes
// version to be its minor's newest patch. A default on another minor is left
// alone.
func planDefaults(dir string, t minorTarget) ([]byte, []string, error) {
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, t.file))
	if err != nil {
		return nil, nil, errorx.ExternalError.Wrap(err, "read %s", t.file)
	}
	components, err := componentNames(data, sectionHost)
	if err != nil {
		return nil, nil, err
	}
	defaults, err := os.ReadFile(filepath.Join(dir, defaultsFile))
	if err != nil {
		return nil, nil, errorx.ExternalError.Wrap(err, "read %s", defaultsFile)
	}
	updated := defaults
	var moved []string
	for _, name := range components {
		artifact, err := cat.GetHostArtifact(name)
		if err != nil {
			return nil, nil, err
		}
		def := string(artifact.Default)
		m, err := minorOf(def)
		if err != nil {
			return nil, nil, errorx.IllegalFormat.Wrap(err, "%s default", name)
		}
		if m != t.minor {
			continue
		}
		newest, err := newestOn(artifact, t.minor)
		if err != nil {
			return nil, nil, err
		}
		if newest == def {
			continue
		}
		if updated, err = setDefault(updated, sectionHost, name, newest); err != nil {
			return nil, nil, err
		}
		moved = append(moved, fmt.Sprintf("%s %s -> %s", name, def, newest))
	}
	return updated, moved, nil
}

// newestOn returns the newest version of a host artifact on minor.
func newestOn(artifact *software.ArtifactMetadata, minor string) (string, error) {
	var on []string
	for _, v := range sortedVersions(artifact.Versions) {
		m, err := minorOf(v)
		if err != nil {
			return "", errorx.IllegalFormat.Wrap(err, "%s", artifact.Name)
		}
		if m == minor {
			on = append(on, v)
		}
	}
	if len(on) == 0 {
		return "", errorx.IllegalState.New("%s has no version on minor %s", artifact.Name, minor)
	}
	return on[len(on)-1], nil
}

// reportChartChecks runs the chart checks on t's minor, adds their results and
// problems to r, and returns the steps for chart minimums.
func reportChartChecks(r *report, cat *software.InfrastructureCatalog, t minorTarget, open sourceFactory) []string {
	src, cleanup, err := open()
	if err != nil {
		r.findings = append(r.findings, finding{checkChart, "source", err.Error()})
		return nil
	}
	defer cleanup()
	results, findings, notes := chartResults(cat, src, []string{t.minor})
	r.findings = append(r.findings, findings...)
	r.findings = append(r.findings, resultFindings(results)...)
	r.notes = append(r.notes, notes...)
	if len(results) == 0 {
		return nil
	}

	lines := make([]string, 0, len(results))
	for _, res := range results {
		status := "ok"
		switch {
		case res.Skipped != "":
			status = "skipped, " + res.Skipped
		case len(res.Problems) > 0:
			status = strings.Join(res.Problems, "; ")
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s", res.Chart, res.Version, status))
	}
	r.section("Chart checks on Kubernetes "+results[0].KubeVersion, lines...)

	minimums := map[string]software.Version{}
	for _, k := range cat.Kubernetes {
		if k.Minor == t.minor {
			minimums = k.Charts
		}
	}
	var proposals, steps []string
	for _, chart := range sortedClusterNames(cat) {
		var mine []chartResult
		for _, res := range results {
			if res.Chart == chart {
				mine = append(mine, res)
			}
		}
		if len(mine) == 0 {
			continue
		}
		p, err := proposeMinimum(mine)
		if err != nil {
			r.findings = append(r.findings, finding{checkChart, chart, err.Error()})
			continue
		}
		current := string(minimums[chart])
		switch {
		case p.NoneWorks:
			proposals = append(proposals, fmt.Sprintf("%s: none; every checked version from %s fails", chart, p.Failing[0]))
			steps = append(steps, fmt.Sprintf("No catalog version of %s passes on %s (failing: %s). Add a newer one (task bump:chart) and set it as the %s minimum in %s.",
				chart, t.minor, strings.Join(p.Failing, ", "), t.minor, t.file))
		case p.NewestFails:
			newest := p.Failing[len(p.Failing)-1]
			passing := strings.Join(p.Passing, ", ")
			proposals = append(proposals, fmt.Sprintf("%s: no minimum fits; the newest checked version %s fails, while %s pass", chart, newest, passing))
			steps = append(steps, fmt.Sprintf("%s %s fails on %s while %s pass there. A minimum cannot leave out a version above it: fix or drop %s before it is used on %s.",
				chart, newest, t.minor, passing, newest, t.minor))
		case p.Minimum != "" && p.Minimum != current:
			proposals = append(proposals, fmt.Sprintf("%s: '%s' (fails: %s)", chart, p.Minimum, strings.Join(p.Failing, ", ")))
			steps = append(steps, fmt.Sprintf("Set the %s minimum for %s to '%s' under charts: in %s.", chart, t.minor, p.Minimum, t.file))
		case current != "":
			proposals = append(proposals, fmt.Sprintf("%s: '%s', as written", chart, current))
		}
	}
	if t.isNew && len(minimums) > 0 {
		proposals = append(proposals, fmt.Sprintf("the minimums were copied from %s; versions below them were not checked", t.prevMinor))
	}
	if len(proposals) > 0 {
		r.section("Chart minimums for "+t.minor, proposals...)
	}
	return steps
}

// ciliumSteps adds a step when no catalog Cilium version supports both t's
// minor and the one below it, so clusters cannot upgrade to it.
func ciliumSteps(r *report, cat *software.InfrastructureCatalog, t minorTarget) []string {
	minors := catalogMinors(cat)
	i := slices.Index(minors, t.minor)
	if i < 1 {
		return nil
	}
	prev := minors[i-1]
	cilium, err := cat.GetClusterComponent(software.CiliumComponentName)
	if err != nil {
		r.findings = append(r.findings, finding{checkLadder, software.CiliumComponentName, err.Error()})
		return nil
	}
	versions := sortedVersions(cilium.Versions)
	for _, v := range versions {
		if k := cilium.Versions[software.Version(v)].Kubernetes; k != nil && minorWithin(prev, k.Min, k.Max) && minorWithin(t.minor, k.Min, k.Max) {
			return nil
		}
	}
	newest := versions[len(versions)-1]
	step := fmt.Sprintf("Add a Cilium version whose tested range covers Kubernetes %s and %s (task bump:cilium).", prev, t.minor)
	k := cilium.Versions[software.Version(newest)].Kubernetes
	if k == nil {
		return []string{step}
	}
	step += fmt.Sprintf(" The newest catalog Cilium, %s, supports %s to %s", newest, k.Min, k.Max)
	if lower, err := minorLess(k.Max, t.minor); err != nil {
		r.findings = append(r.findings, finding{checkLadder, software.CiliumComponentName + " " + newest, err.Error()})
	} else if lower {
		if m, err := minorOf(newest); err != nil {
			r.findings = append(r.findings, finding{checkLadder, software.CiliumComponentName + " " + newest, err.Error()})
		} else if next, err := nextMinor(m); err != nil {
			r.findings = append(r.findings, finding{checkLadder, software.CiliumComponentName + " " + newest, err.Error()})
		} else {
			step += fmt.Sprintf(", so this needs Cilium %s or later", next)
		}
	}
	return []string{step + "."}
}

// personSteps are the steps no check can do: reading notes, a real cluster,
// and choosing the default. A minor above the default minor keeps its steps on
// every run until a person makes it the default, so a re-run after a stopped
// one still lists them. Otherwise the notes cover the blocks this run added or
// filled.
func personSteps(r *report, cat *software.InfrastructureCatalog, t minorTarget, kube, crio string, newBlocks []string) []string {
	var steps []string
	above, err := aboveDefaultMinor(cat, t.minor)
	if err != nil {
		r.findings = append(r.findings, finding{checkDefaults, software.KubeletArtifactName, err.Error()})
	}
	if above {
		copied := ""
		if t.isNew {
			copied = ", copied from " + t.prevMinor + ","
		}
		steps = append(steps,
			fmt.Sprintf("Review the charts: minimums in %s%s against the chart checks above.", t.file, copied),
			fmt.Sprintf("Read the Urgent Upgrade Notes in https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-%s.md and the cri-o v%s release notes at https://github.com/cri-o/cri-o/releases/tag/v%s.", t.minor, crio, crio),
			fmt.Sprintf("Install and upgrade every chart on a %s cluster: rendering does not catch what only the API server rejects.", t.minor),
			fmt.Sprintf("To make %s the default, set cri-o to \"%s\" and kubelet, kubeadm and kubectl to \"%s\" in %s, and raise each chart default to at least its %s minimum.", t.minor, crio, kube, defaultsFile, t.minor),
		)
		return steps
	}
	var notes []string
	for _, a := range newBlocks {
		name, v, _ := strings.Cut(a, " ")
		switch name {
		case software.CrioArtifactName:
			notes = append(notes, fmt.Sprintf("the cri-o v%s release notes at https://github.com/cri-o/cri-o/releases/tag/v%s", v, v))
		case software.KubeletArtifactName:
			notes = append(notes, fmt.Sprintf("the v%s section of https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-%s.md", v, t.minor))
		}
	}
	notes = slices.Compact(notes)
	if len(notes) > 0 {
		steps = append(steps, "Read "+strings.Join(notes, " and ")+".")
	}
	return steps
}

// aboveDefaultMinor reports whether minor is above the default kubelet's minor.
func aboveDefaultMinor(cat *software.InfrastructureCatalog, minor string) (bool, error) {
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	if err != nil {
		return false, err
	}
	def, err := minorOf(string(kubelet.Default))
	if err != nil {
		return false, errorx.IllegalFormat.Wrap(err, "kubelet default")
	}
	return minorLess(def, minor)
}

// otherMinorSteps lists the other catalog minors with a newer upstream patch:
// a fix usually lands on every supported minor, and a bump does one. A failed
// read is a note that names the minor.
func otherMinorSteps(r *report, cat *software.InfrastructureCatalog, minor string, d bumpDeps) []string {
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	if err != nil {
		r.notes = append(r.notes, "could not check the other minors for newer patches: "+err.Error())
		return nil
	}
	crio, err := cat.GetHostArtifact(software.CrioArtifactName)
	if err != nil {
		r.notes = append(r.notes, "could not check the other minors for newer patches: "+err.Error())
		return nil
	}
	var newer []string
	for _, m := range catalogMinors(cat) {
		if m == minor {
			continue
		}
		var parts []string
		for _, c := range []struct {
			what     string
			fetch    func(string) ([]byte, error)
			artifact *software.ArtifactMetadata
		}{
			{"Kubernetes", d.kubernetesPatch, kubelet},
			{software.CrioArtifactName, d.crioPatch, crio},
		} {
			upstream, err := fetchLatestPatch(c.fetch, m, c.what)
			if err != nil {
				r.notes = append(r.notes, fmt.Sprintf("could not check %s %s for a newer patch: %s", c.what, m, err.Error()))
				continue
			}
			have, err := newestOn(c.artifact, m)
			if err != nil {
				r.notes = append(r.notes, fmt.Sprintf("could not check %s %s for a newer patch: %s", c.what, m, err.Error()))
				continue
			}
			cmp, err := compareVersions(upstream, have)
			if err != nil {
				r.notes = append(r.notes, fmt.Sprintf("could not check %s %s for a newer patch: %s", c.what, m, err.Error()))
				continue
			}
			if cmp > 0 {
				parts = append(parts, fmt.Sprintf("%s %s", c.what, upstream))
			}
		}
		if len(parts) > 0 {
			newer = append(newer, fmt.Sprintf("%s (%s)", m, strings.Join(parts, ", ")))
		}
	}
	if len(newer) == 0 {
		return nil
	}
	return []string{"Other minors have newer patches upstream: " + strings.Join(newer, "; ") + ". Run task bump:kubernetes -- <minor> for each that needs it."}
}
