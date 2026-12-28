// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

const kindUsage = "usage: catalog kind matrix [-dir DIR] | catalog kind version | catalog kind run -minor MINOR [-dir DIR] [-timeout DURATION] [-cluster-prefix PREFIX] [-keep]"

// kindVersion is the kind release `kind run` requires. The node images it
// builds depend on it. task catalog:kind:install and CI read it from
// `catalog kind version`, so this is the only place to change it.
const kindVersion = "v0.33.0"

// defaultClusterPrefix starts every cluster name. CI adds its run ID, so two
// runs on one Docker host never share a cluster.
const defaultClusterPrefix = "catalog"

// clusterPrefixPattern keeps a cluster name valid for kind and Docker.
var clusterPrefixPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// kindDeps is what `catalog kind run` needs from outside, so tests run with
// no kind, Docker, cluster or network.
type kindDeps struct {
	openCharts   sourceFactory
	newCluster   func(workdir string, log io.Writer) (kindCluster, error)
	ops          func(kubeconfig string) (chartOps, error)
	ciliumValues func(workdir, host string) (*values.Options, error)
	now          func() time.Time
}

func defaultKindDeps(openCharts sourceFactory) kindDeps {
	return kindDeps{
		openCharts:   openCharts,
		newCluster:   newKindCLI,
		ops:          newClusterOps,
		ciliumValues: writeCiliumValues,
		now:          time.Now,
	}
}

// runKind runs `catalog kind matrix` or `catalog kind run`.
func runKind(args []string, out io.Writer, deps kindDeps) error {
	if len(args) == 0 {
		return errorx.IllegalArgument.New("no kind subcommand; %s", kindUsage)
	}
	switch args[0] {
	case "matrix":
		flags := flag.NewFlagSet("kind matrix", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		dir := flags.String("dir", catalogDir, "catalog directory")
		if done, err := parseKindFlags(flags, args[1:]); done || err != nil {
			return err
		}
		return runKindMatrix(*dir, out)
	case "version":
		flags := flag.NewFlagSet("kind version", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		if done, err := parseKindFlags(flags, args[1:]); done || err != nil {
			return err
		}
		fmt.Fprintln(out, kindVersion)
		return nil
	case "run":
		flags := flag.NewFlagSet("kind run", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		dir := flags.String("dir", catalogDir, "catalog directory")
		minor := flags.String("minor", "", "catalog Kubernetes minor to test, such as 1.36")
		timeout := flags.Duration("timeout", helm.DefaultTimeout, "how long each install, upgrade or clean-up may wait")
		prefix := flags.String("cluster-prefix", defaultClusterPrefix, "start of every cluster name; lowercase letters, digits and dashes")
		keep := flags.Bool("keep", false, "keep the last cluster for debugging")
		if done, err := parseKindFlags(flags, args[1:]); done || err != nil {
			return err
		}
		if *timeout <= 0 {
			return errorx.IllegalArgument.New("-timeout %s must be positive; %s", *timeout, kindUsage)
		}
		if !clusterPrefixPattern.MatchString(*prefix) {
			return errorx.IllegalArgument.New("-cluster-prefix %q must be 1 to 40 lowercase letters, digits and dashes, and start and end with a letter or digit; %s", *prefix, kindUsage)
		}
		return runKindMinor(kindOptions{dir: *dir, minor: *minor, kindVersion: kindVersion, clusterPrefix: *prefix, timeout: *timeout, keep: *keep}, out, deps)
	default:
		return errorx.IllegalArgument.New("unknown kind subcommand %q; %s", args[0], kindUsage)
	}
}

// parseKindFlags reports done when -h was asked for.
func parseKindFlags(flags *flag.FlagSet, args []string) (bool, error) {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, errorx.IllegalArgument.Wrap(err, "%s", kindUsage)
	}
	if flags.NArg() > 0 {
		return true, errorx.IllegalArgument.New("unexpected arguments %q; %s", flags.Args(), kindUsage)
	}
	return false, nil
}

func loadCatalog(dir string) (*software.InfrastructureCatalog, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "catalog directory %s; run from the repo root", dir)
	}
	if !info.IsDir() {
		return nil, errorx.IllegalArgument.New("%s is not a directory", dir)
	}
	return software.LoadCatalogDir(dir)
}

// runKindMatrix prints the GitHub Actions matrix: one entry per minor.
func runKindMatrix(dir string, out io.Writer) error {
	cat, err := loadCatalog(dir)
	if err != nil {
		return err
	}
	entries, err := kindMatrix(cat)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(struct {
		Include []kindMatrixEntry `json:"include"`
	}{entries})
	if err != nil {
		return errorx.InternalError.Wrap(err, "encode the matrix")
	}
	fmt.Fprintln(out, string(raw))
	return nil
}

type kindOptions struct {
	dir, minor, kindVersion, clusterPrefix string
	timeout                                time.Duration
	keep                                   bool
}

// runKindMinor installs and upgrades every chart version allowed on one
// minor, on kind clusters it creates and deletes.
func runKindMinor(o kindOptions, out io.Writer, deps kindDeps) error {
	cat, err := loadCatalog(o.dir)
	if err != nil {
		return err
	}
	plan, err := planKind(cat, o.minor, steps.ChartHasRecipe, steps.IsCRDChart)
	if err != nil {
		return err
	}
	printKindPlan(plan, out)

	workdir, err := os.MkdirTemp("", "catalog-kind-")
	if err != nil {
		return errorx.ExternalError.Wrap(err, "create a temp dir")
	}
	defer func() { _ = os.RemoveAll(workdir) }()

	cluster, err := deps.newCluster(workdir, out)
	if err != nil {
		return err
	}
	have, err := cluster.version()
	if err != nil {
		return err
	}
	if have != o.kindVersion {
		return errorx.IllegalState.New("kind on PATH is %s, but %s is required; run task catalog:kind:install", have, o.kindVersion)
	}

	src, cleanup, err := deps.openCharts()
	if err != nil {
		return err
	}
	defer cleanup()

	return kindRun{
		cat:          cat,
		cluster:      cluster,
		prefix:       o.clusterPrefix,
		src:          src,
		ops:          deps.ops,
		ciliumValues: func(host string) (*values.Options, error) { return deps.ciliumValues(workdir, host) },
		workdir:      workdir,
		timeout:      o.timeout,
		keep:         o.keep,
		now:          deps.now,
		out:          out,
	}.execute(plan, o.kindVersion)
}

func printKindPlan(plan kindPlan, out io.Writer) {
	fmt.Fprintf(out, "plan for Kubernetes %s:\n", plan.kubernetes)
	for i, c := range plan.cilium {
		fmt.Fprintf(out, "  cluster %d: cilium %s\n", i+1, c)
	}
	for _, ch := range plan.charts {
		cases := make([]string, 0, len(ch.cases))
		for _, c := range ch.cases {
			cases = append(cases, c.String())
		}
		fmt.Fprintf(out, "  %s: %s\n", ch.name, strings.Join(cases, "; "))
	}
}
