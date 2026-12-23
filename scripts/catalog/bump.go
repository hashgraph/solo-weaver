// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const bumpUsage = "usage: catalog bump kubernetes MINOR | catalog bump chart NAME VERSION | catalog bump cilium VERSION"

const (
	kubernetesPatchURL = "https://dl.k8s.io/release/stable-%s.txt"
	crioPatchURL       = "https://storage.googleapis.com/cri-o/latest-%s.txt"
	// The Kubernetes minors a Cilium release is tested on, at its tag.
	ciliumRequirementsURL = "https://raw.githubusercontent.com/cilium/cilium/v%s/Documentation/network/kubernetes/requirements.rst"
)

// bumpDeps is everything a bump reads or runs outside the catalog dir.
type bumpDeps struct {
	// kubernetesPatch and crioPatch return the upstream "latest patch" file of
	// a minor, such as "v1.37.4\n".
	kubernetesPatch func(minor string) ([]byte, error)
	crioPatch       func(minor string) ([]byte, error)
	// fillHostChecksums fills the empty checksums of one host version block.
	fillHostChecksums func(name, version string) error
	openCharts        sourceFactory
	// chartDigest returns what task chart-checksums prints for one chart
	// version: its digest and a newline.
	chartDigest func(c software.ChartMetadata, version string) (string, error)
	// ciliumRequirements returns Documentation/network/kubernetes/requirements.rst
	// at Cilium tag v<version>.
	ciliumRequirements func(version string) ([]byte, error)
}

// networkBumpDeps reads upstream over the network and fills checksums with
// scripts/host-checksums, run from the repo root.
func networkBumpDeps(openCharts sourceFactory) bumpDeps {
	return bumpDeps{
		kubernetesPatch:    func(minor string) ([]byte, error) { return fetchPatchFile(kubernetesPatchURL, minor) },
		crioPatch:          func(minor string) ([]byte, error) { return fetchPatchFile(crioPatchURL, minor) },
		fillHostChecksums:  runHostChecksums,
		openCharts:         openCharts,
		chartDigest:        runChartChecksums,
		ciliumRequirements: fetchCiliumRequirements,
	}
}

func fetchPatchFile(urlFormat, minor string) ([]byte, error) {
	if _, _, err := parseMinor(minor); err != nil {
		return nil, err
	}
	return getWithRetry(fmt.Sprintf(urlFormat, minor), swaggerAttempts, swaggerBackoff)
}

// runHostChecksums runs task host-checksums for one block. It must be a
// separate process: host-checksums downloads with the catalog embedded at
// build time, so only a fresh build sees the file the bump just wrote. Its
// output is progress, so it goes to stderr; the report goes to stdout.
func runHostChecksums(name, version string) error {
	cmd := exec.Command("go", "run", "./scripts/host-checksums", "-write", "-name", name, "-version", version)
	cmd.Dir = repoRoot
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return errorx.ExternalError.Wrap(err, "go run ./scripts/host-checksums -write -name %s -version %s", name, version)
	}
	return nil
}

// runChartChecksums runs task chart-checksums for one chart version and
// returns its stdout. Like host-checksums, it is the one place that computes a
// chart digest for the catalog; helm's progress goes to stderr.
func runChartChecksums(c software.ChartMetadata, version string) (string, error) {
	cmd := exec.Command("go", "run", "./scripts/chart-checksums", "-name", c.Name, "-version", version)
	cmd.Dir = repoRoot
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", errorx.ExternalError.Wrap(err, "go run ./scripts/chart-checksums -name %s -version %s", c.Name, version)
	}
	return out.String(), nil
}

func fetchCiliumRequirements(version string) ([]byte, error) {
	if _, err := strictVersion(version); err != nil {
		return nil, err
	}
	return getWithRetry(fmt.Sprintf(ciliumRequirementsURL, version), swaggerAttempts, swaggerBackoff)
}

// repoRoot is where a bump runs: host-checksums has no -dir and writes
// pkg/software/catalog under its working dir, so the bump uses the same one.
const repoRoot = "."

func runBump(args []string, out io.Writer, d bumpDeps) error {
	if len(args) == 0 {
		return errorx.IllegalArgument.New("no bump kind; %s", bumpUsage)
	}
	var nargs int
	var want string
	switch args[0] {
	case "kubernetes":
		nargs, want = 1, "one MINOR"
	case "chart":
		nargs, want = 2, "NAME and VERSION"
	case "cilium":
		nargs, want = 1, "one VERSION"
	default:
		return errorx.IllegalArgument.New("unknown bump kind %q; %s", args[0], bumpUsage)
	}
	flags := flag.NewFlagSet("bump "+args[0], flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errorx.IllegalArgument.Wrap(err, "%s", bumpUsage)
	}
	if flags.NArg() != nargs {
		return errorx.IllegalArgument.New("want %s, got %q; %s", want, flags.Args(), bumpUsage)
	}
	if err := requireRepoRoot(); err != nil {
		return err
	}
	switch args[0] {
	case "chart":
		return bumpChart(catalogDir, flags.Arg(0), flags.Arg(1), d, out)
	case "cilium":
		return bumpCilium(catalogDir, flags.Arg(0), d, out)
	}
	return bumpKubernetes(catalogDir, flags.Arg(0), d, out)
}

func requireRepoRoot() error {
	info, err := os.Stat("go.mod")
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "go.mod; run from the repo root")
	}
	if info.IsDir() {
		return errorx.IllegalArgument.New("go.mod is a directory; run from the repo root")
	}
	info, err = os.Stat(catalogDir)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "%s; run from the repo root", catalogDir)
	}
	if !info.IsDir() {
		return errorx.IllegalArgument.New("%s is not a directory; run from the repo root", catalogDir)
	}
	return nil
}
