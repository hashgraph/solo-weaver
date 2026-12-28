// SPDX-License-Identifier: Apache-2.0

// catalog checks the infrastructure catalog in pkg/software/catalog/ for the
// steps of docs/dev/catalog-updates.md that a person can miss.
//
//	task catalog:check            # offline checks
//	task catalog:check -- -charts # also pull and render every chart
//	task bump:kubernetes -- 1.37  # add a minor, or the latest patch of one
//	task bump:chart -- metallb 0.16.2  # add a chart version with its digest
//	task bump:cilium -- 1.21.0         # add a Cilium version with its digest and range
//
// It reads the files on disk, not the catalog embedded at build time, so it
// sees an edited file without a rebuild.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const catalogDir = "pkg/software/catalog"

const usage = "usage: catalog check [-dir DIR] [-charts] | catalog bump kubernetes MINOR | catalog bump chart NAME VERSION | catalog bump cilium VERSION"

func main() {
	if err := run(os.Args[1:], os.Stdout, networkChartSource); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// sourceFactory opens a chart source; the returned func releases it.
type sourceFactory func() (chartSource, func(), error)

func networkChartSource() (chartSource, func(), error) {
	workdir, err := os.MkdirTemp("", "catalog-charts-")
	if err != nil {
		return chartSource{}, nil, errorx.ExternalError.Wrap(err, "create a temp dir")
	}
	cleanup := func() { _ = os.RemoveAll(workdir) }
	src, err := newChartSource(workdir)
	if err != nil {
		cleanup()
		return chartSource{}, nil, err
	}
	return src, cleanup, nil
}

func run(args []string, out io.Writer, openCharts sourceFactory) error {
	if len(args) == 0 {
		return errorx.IllegalArgument.New("no subcommand; %s", usage)
	}
	switch args[0] {
	case "check":
		flags := flag.NewFlagSet("check", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		dir := flags.String("dir", catalogDir, "catalog directory")
		charts := flags.Bool("charts", false, "also pull every chart version and check it on every Kubernetes minor (needs the network)")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return errorx.IllegalArgument.Wrap(err, "%s", usage)
		}
		if flags.NArg() > 0 {
			return errorx.IllegalArgument.New("unexpected arguments %q; %s", flags.Args(), usage)
		}
		if !*charts {
			return runCheck(*dir, nil, out)
		}
		src, cleanup, err := openCharts()
		if err != nil {
			return err
		}
		defer cleanup()
		return runCheck(*dir, &src, out)
	case "bump":
		return runBump(args[1:], out, networkBumpDeps(openCharts))
	default:
		return errorx.IllegalArgument.New("unknown subcommand %q; %s", args[0], usage)
	}
}

// runCheck runs the offline checks and, when charts is set, the chart checks.
func runCheck(dir string, charts *chartSource, out io.Writer) error {
	info, err := os.Stat(dir)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "catalog directory %s; run from the repo root", dir)
	}
	if !info.IsDir() {
		return errorx.IllegalArgument.New("%s is not a directory", dir)
	}

	findings := checkCatalog(dir)
	var notes []string
	if charts != nil {
		// A catalog that does not load is already a finding.
		if cat, err := software.LoadCatalogDir(dir); err == nil {
			chartFindings, chartNotes := checkCharts(cat, *charts)
			findings = append(findings, chartFindings...)
			notes = chartNotes
		}
	}
	for _, f := range findings {
		fmt.Fprintln(out, f)
	}
	for _, n := range notes {
		fmt.Fprintln(out, "note:", n)
	}
	if len(findings) > 0 {
		return errorx.IllegalState.New("%d catalog problem(s) in %s; see docs/dev/catalog-updates.md", len(findings), dir)
	}
	fmt.Fprintf(out, "ok: no catalog problems in %s\n", dir)
	return nil
}
