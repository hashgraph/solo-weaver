// SPDX-License-Identifier: Apache-2.0

// chart-checksums recomputes the integrity values stored in the catalog files
// under pkg/software/catalog/, in cluster:*.versions.
//
// For classic charts it prints the SHA256 of the chart .tgz fetched with
// `helm pull`. For OCI charts it prints the OCI manifest digest reported
// by `helm pull`.
//
// The chart list and version list are read from the catalog itself, so
// every version recorded under each cluster: entry is regenerated on
// every run. To add a chart or bump a version, edit the catalog and
// re-run this program.
//
// Invoke via the Taskfile:
//
//	task chart-checksums
//
// With -name and -version it prints only the digest of that one chart version,
// which need not be in the catalog yet; task bump:chart and task bump:cilium
// use this to get a digest before they write the version.
//
// Requires `helm` on PATH.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/joomcode/errorx"
	"gopkg.in/yaml.v3"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// catalogDir holds the on-disk catalog files the -write mode rewrites. The tool
// runs from the repo root via the Taskfile, so a repo-relative path is correct.
const catalogDir = "pkg/software/catalog"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type options struct {
	write         bool
	name, version string
}

// strictVersionRE is MAJOR.MINOR.PATCH, the only form catalog chart versions use.
var strictVersionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func parseFlags(args []string) (options, error) {
	var o options
	flags := flag.NewFlagSet("chart-checksums", flag.ContinueOnError)
	flags.BoolVar(&o.write, "write", false,
		"rewrite the checksum values in "+catalogDir+" in place (default: print only)")
	flags.StringVar(&o.name, "name", "", "print only the digest of this catalog chart at -version")
	flags.StringVar(&o.version, "version", "", "the version for -name; it need not be in the catalog")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, err
		}
		return options{}, errorx.IllegalArgument.Wrap(err, "parse flags")
	}
	switch {
	case flags.NArg() > 0:
		return options{}, errorx.IllegalArgument.New("unexpected arguments %q", flags.Args())
	case (o.name == "") != (o.version == ""):
		return options{}, errorx.IllegalArgument.New("-name and -version go together")
	case o.name != "" && o.write:
		return options{}, errorx.IllegalArgument.New("-write rewrites every version; it does not take -name")
	case o.version != "" && !strictVersionRE.MatchString(o.version):
		return options{}, errorx.IllegalArgument.New("-version %q is not MAJOR.MINOR.PATCH", o.version)
	}
	return o, nil
}

func run() error {
	o, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	if _, err := exec.LookPath("helm"); err != nil {
		return fmt.Errorf("'helm' is required on PATH: %w", err)
	}

	catalog, err := software.LoadInfrastructureCatalog()
	if err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}

	workdir, err := os.MkdirTemp("", "chart-checksums-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workdir)

	h, err := newHelmRunner(workdir)
	if err != nil {
		return err
	}

	if o.name != "" {
		return printDigest(h, catalog, o.name, o.version, os.Stdout)
	}

	if err := h.configureClassicRepos(catalog.Cluster); err != nil {
		return err
	}

	// digests[chartName][version] = hex digest, collected for the optional -write pass.
	digests := map[string]map[string]string{}
	record := func(name, version, digest string) {
		if digests[name] == nil {
			digests[name] = map[string]string{}
		}
		digests[name][version] = digest
		printRow(name, version, digest)
	}

	fmt.Println()
	fmt.Println("=== Classic charts (SHA256 of .tgz) ===")
	for _, chart := range catalog.Cluster {
		if chart.Type != software.ChartTypeClassic {
			continue
		}
		for version := range chart.Versions {
			digest, err := h.classicDigest(chart.Chart, string(version))
			if err != nil {
				return fmt.Errorf("classic %s %s: %w", chart.Name, version, err)
			}
			record(chart.Name, string(version), digest)
		}
	}

	fmt.Println()
	fmt.Println("=== OCI charts (manifest digest) ===")
	for _, chart := range catalog.Cluster {
		if chart.Type != software.ChartTypeOCI {
			continue
		}
		for version := range chart.Versions {
			digest, err := h.ociDigest(chart.Chart, string(version))
			if err != nil {
				return fmt.Errorf("oci %s %s: %w", chart.Name, version, err)
			}
			record(chart.Name, string(version), digest)
		}
	}

	if o.write {
		files, err := filepath.Glob(filepath.Join(catalogDir, "*.yaml"))
		if err != nil {
			return errorx.ExternalError.Wrap(err, "list %s", catalogDir)
		}
		for _, file := range files {
			changed, err := writeChecksums(file, digests)
			if err != nil {
				return errorx.ExternalError.Wrap(err, "write %s", file)
			}
			if changed {
				fmt.Fprintf(os.Stderr, "\n✓ Wrote checksums into %s\n", file)
			}
		}
	}

	return nil
}

// printDigest writes only the digest of one version of a catalog chart to out,
// so a caller can read it; helm's progress goes to stderr.
func printDigest(h *helmRunner, catalog *software.InfrastructureCatalog, name, version string, out io.Writer) error {
	chart, err := catalog.GetClusterComponent(name)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "chart %q", name)
	}
	var digest string
	switch chart.Type {
	case software.ChartTypeClassic:
		if err := h.configureClassicRepos([]software.ChartMetadata{*chart}); err != nil {
			return err
		}
		digest, err = h.classicDigest(chart.Chart, version)
	case software.ChartTypeOCI:
		digest, err = h.ociDigest(chart.Chart, version)
	default:
		return errorx.IllegalState.New("chart %s has type %q", name, chart.Type)
	}
	if err != nil {
		return errorx.ExternalError.Wrap(err, "%s %s %s", chart.Type, name, version)
	}
	_, err = fmt.Fprintln(out, digest)
	return err
}

// Version-key lines under a chart's `versions:` map always start with a digit
// (e.g. "0.6.0:", "18.6.4:"); no structural key we track (name/type/algorithm/
// checksum/versions) does — so this reliably distinguishes a version key from the
// fields nested under it.
var (
	catalogChartRE    = regexp.MustCompile(`^\s*-\s*name:\s*(\S+)`)
	catalogVersionRE  = regexp.MustCompile(`^\s+([0-9][^:]*?):\s*$`)
	catalogChecksumRE = regexp.MustCompile(`^(\s*checksum:\s*).*$`)
)

// writeChecksums rewrites the `checksum:` values in the catalog file in place,
// preserving all other content (comments, ordering, quoting style). It scans line
// by line, tracking the current chart (from `- name:`) and version (from the
// digit-leading version key), and replaces a `checksum:` line with the freshly
// computed digest for that (chart, version). Lines for charts/versions not in
// digests are left untouched. After writing, it re-parses the file to fail loudly
// rather than leave a corrupt catalog on disk. It reports whether the file changed;
// an unchanged file is not rewritten.
func writeChecksums(path string, digests map[string]map[string]string) (bool, error) {
	orig, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}

	lines := strings.Split(string(orig), "\n")
	var curChart, curVersion string
	for i, line := range lines {
		if m := catalogChartRE.FindStringSubmatch(line); m != nil {
			curChart = m[1]
			curVersion = ""
			continue
		}
		if m := catalogVersionRE.FindStringSubmatch(line); m != nil {
			curVersion = strings.TrimSpace(m[1])
			continue
		}
		if m := catalogChecksumRE.FindStringSubmatch(line); m != nil {
			if byVer, ok := digests[curChart]; ok {
				if digest, ok := byVer[curVersion]; ok {
					lines[i] = fmt.Sprintf("%s'%s'", m[1], digest)
				}
			}
		}
	}

	out := []byte(strings.Join(lines, "\n"))
	if bytes.Equal(out, orig) {
		return false, nil
	}

	// Safety: never leave a catalog on disk that no longer parses as YAML.
	var probe map[string]any
	if err := yaml.Unmarshal(out, &probe); err != nil {
		return false, errorx.IllegalFormat.Wrap(err, "refusing to write — result does not parse as YAML")
	}

	return true, os.WriteFile(path, out, 0o644)
}

// helmRunner wraps a workdir-scoped helm environment. Setting
// HELM_CONFIG_HOME / HELM_CACHE_HOME / HELM_DATA_HOME under workdir means
// every `helm repo add` and `helm pull` mutates only the temporary tree
// — the developer's global repositories.yaml (typically under
// ~/Library/Preferences/helm on macOS or ~/.config/helm on Linux) is
// untouched, so we never overwrite an alias they already use locally and
// nothing is left behind when workdir is removed.
type helmRunner struct {
	workdir string
	env     []string
}

func newHelmRunner(workdir string) (*helmRunner, error) {
	configHome := filepath.Join(workdir, "helm-config")
	cacheHome := filepath.Join(workdir, "helm-cache")
	dataHome := filepath.Join(workdir, "helm-data")
	for _, d := range []string{configHome, cacheHome, dataHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	env := append(os.Environ(),
		"HELM_CONFIG_HOME="+configHome,
		"HELM_CACHE_HOME="+cacheHome,
		"HELM_DATA_HOME="+dataHome,
		"HELM_REPOSITORY_CONFIG="+filepath.Join(configHome, "repositories.yaml"),
		"HELM_REPOSITORY_CACHE="+filepath.Join(cacheHome, "repository"),
	)
	// Reuse the caller's OCI registry auth (from `helm registry login`) instead of
	// the temp-scoped, empty one — otherwise private charts fail with 401. We scope
	// only the repo config to the temp dir; registry credentials stay shared.
	if reg := defaultRegistryConfig(); reg != "" {
		env = append(env, "HELM_REGISTRY_CONFIG="+reg)
	}
	return &helmRunner{workdir: workdir, env: env}, nil
}

// defaultRegistryConfig returns the caller's real Helm OCI registry credentials
// file (where `helm registry login` writes), by asking helm with the unscoped
// environment. Empty if it cannot be determined.
func defaultRegistryConfig() string {
	out, err := exec.Command("helm", "env").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "HELM_REGISTRY_CONFIG="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

func (h *helmRunner) command(args ...string) *exec.Cmd {
	cmd := exec.Command("helm", args...)
	cmd.Dir = h.workdir
	cmd.Env = h.env
	return cmd
}

// runChecked invokes helm with the workdir-scoped environment, captures
// combined output, and returns any non-zero exit as an error that also
// includes the captured output. Errors from helm — bad alias, network
// failures, signature mismatches — are surfaced rather than silently
// swallowed.
func (h *helmRunner) runChecked(args ...string) error {
	cmd := h.command(args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("helm %s: %w\n%s",
			strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// configureClassicRepos invokes `helm repo add --force-update` for every
// distinct (alias, repo URL) pair declared under cluster: entries of type
// classic, then runs `helm repo update`. Two catalog entries that share
// an alias but disagree on the repo URL are reported as a catalog bug
// before any network call. `--force-update` is defensive: the sandboxed
// config starts empty but this keeps the helper correct even if a future
// caller points HELM_REPOSITORY_CONFIG at a pre-populated file.
func (h *helmRunner) configureClassicRepos(charts []software.ChartMetadata) error {
	fmt.Fprintln(os.Stderr, "Configuring classic Helm repositories (scoped to a temp dir)...")
	aliasToRepo := map[string]string{}
	for _, c := range charts {
		if c.Type != software.ChartTypeClassic {
			continue
		}
		alias, _, _ := strings.Cut(c.Chart, "/")
		if existing, ok := aliasToRepo[alias]; ok {
			if existing != c.Repo {
				return fmt.Errorf(
					"catalog conflict: cluster alias %q is declared with both %q and %q "+
						"— rename one of the charts so each alias resolves to a single repo URL",
					alias, existing, c.Repo)
			}
			continue
		}
		aliasToRepo[alias] = c.Repo
		if err := h.runChecked("repo", "add", "--force-update", alias, c.Repo); err != nil {
			return err
		}
	}
	if err := h.runChecked("repo", "update"); err != nil {
		return err
	}
	return nil
}

// classicDigest pulls a classic chart and returns the SHA256 of the
// resulting .tgz archive. Helm names the archive after the last path
// segment of the chart reference (e.g. `helm pull foo/bar/baz`
// produces `baz-<version>.tgz`), so we use path.Base — not the first
// `strings.Cut` segment — to derive the filename. `path.Base` is
// preferable to `filepath.Base` here because chart references use
// forward slashes regardless of OS.
func (h *helmRunner) classicDigest(chartRef, version string) (string, error) {
	if err := h.runChecked("pull", chartRef, "--version", version); err != nil {
		return "", err
	}
	tgz := filepath.Join(h.workdir, fmt.Sprintf("%s-%s.tgz", path.Base(chartRef), version))
	return sha256File(tgz)
}

var ociDigestRE = regexp.MustCompile(`Digest:\s*sha256:([a-f0-9]{64})`)

// ociDigest pulls an OCI chart and returns the manifest digest reported
// by `helm pull` on stdout.
func (h *helmRunner) ociDigest(chartRef, version string) (string, error) {
	cmd := h.command("pull", chartRef, "--version", version)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("helm pull: %w: %s", err, out.String())
	}
	m := ociDigestRE.FindSubmatch(out.Bytes())
	if m == nil {
		return "", fmt.Errorf("no Digest line in helm pull output:\n%s", out.String())
	}
	return string(m[1]), nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func printRow(name, version, digest string) {
	fmt.Printf("%-32s %s\n", fmt.Sprintf("%s (%s)", name, version), digest)
}
