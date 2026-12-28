// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/joomcode/errorx"
)

const bumpUsage = "usage: catalog bump kubernetes MINOR"

const (
	kubernetesPatchURL = "https://dl.k8s.io/release/stable-%s.txt"
	crioPatchURL       = "https://storage.googleapis.com/cri-o/latest-%s.txt"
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
}

// networkBumpDeps reads upstream over the network and fills checksums with
// scripts/host-checksums, run from the repo root.
func networkBumpDeps(openCharts sourceFactory) bumpDeps {
	return bumpDeps{
		kubernetesPatch:   func(minor string) ([]byte, error) { return fetchPatchFile(kubernetesPatchURL, minor) },
		crioPatch:         func(minor string) ([]byte, error) { return fetchPatchFile(crioPatchURL, minor) },
		fillHostChecksums: runHostChecksums,
		openCharts:        openCharts,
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

// repoRoot is where a bump runs: host-checksums has no -dir and writes
// pkg/software/catalog under its working dir, so the bump uses the same one.
const repoRoot = "."

func runBump(args []string, out io.Writer, d bumpDeps) error {
	if len(args) == 0 {
		return errorx.IllegalArgument.New("no bump kind; %s", bumpUsage)
	}
	switch args[0] {
	case "kubernetes":
		flags := flag.NewFlagSet("bump kubernetes", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return errorx.IllegalArgument.Wrap(err, "%s", bumpUsage)
		}
		if flags.NArg() != 1 {
			return errorx.IllegalArgument.New("want one MINOR, got %q; %s", flags.Args(), bumpUsage)
		}
		if err := requireRepoRoot(); err != nil {
			return err
		}
		return bumpKubernetes(catalogDir, flags.Arg(0), d, out)
	default:
		return errorx.IllegalArgument.New("unknown bump kind %q; %s", args[0], bumpUsage)
	}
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
