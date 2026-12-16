// SPDX-License-Identifier: Apache-2.0

// catalog checks the infrastructure catalog in pkg/software/catalog/ for the
// steps of docs/dev/catalog-updates.md that a person can miss.
//
//	task catalog:check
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
)

const catalogDir = "pkg/software/catalog"

const usage = "usage: catalog check [-dir DIR]"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errorx.IllegalArgument.New("no subcommand; %s", usage)
	}
	switch args[0] {
	case "check":
		flags := flag.NewFlagSet("check", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		dir := flags.String("dir", catalogDir, "catalog directory")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return errorx.IllegalArgument.Wrap(err, "%s", usage)
		}
		if flags.NArg() > 0 {
			return errorx.IllegalArgument.New("unexpected arguments %q; %s", flags.Args(), usage)
		}
		return runCheck(*dir, out)
	default:
		return errorx.IllegalArgument.New("unknown subcommand %q; %s", args[0], usage)
	}
}

func runCheck(dir string, out io.Writer) error {
	info, err := os.Stat(dir)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "catalog directory %s; run from the repo root", dir)
	}
	if !info.IsDir() {
		return errorx.IllegalArgument.New("%s is not a directory", dir)
	}

	findings := checkCatalog(dir)
	for _, f := range findings {
		fmt.Fprintln(out, f)
	}
	if len(findings) > 0 {
		return errorx.IllegalState.New("%d catalog problem(s) in %s; see docs/dev/catalog-updates.md", len(findings), dir)
	}
	fmt.Fprintf(out, "ok: no catalog problems in %s\n", dir)
	return nil
}
