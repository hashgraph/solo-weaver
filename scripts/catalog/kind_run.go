// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const (
	kindImageRepo = "solo-weaver/kind-node"
	// kindControlPlaneSuffix is what kind appends to a cluster name for its
	// control-plane node; other containers on the kind network resolve it.
	kindControlPlaneSuffix = "-control-plane"
)

// kindCluster creates and deletes kind clusters. Delete of a missing cluster
// is not an error.
type kindCluster interface {
	version() (string, error)
	list() ([]string, error)
	imageExists(image string) (bool, error)
	buildImage(image, kubeVersion string) error
	create(name, image, kubeconfig string) error
	delete(name, kubeconfig string) error
}

// chartOps installs and removes charts on one cluster.
type chartOps interface {
	install(meta software.ChartMetadata, version, path string, opts *values.Options, timeout time.Duration) error
	upgrade(meta software.ChartMetadata, version, path string, opts *values.Options, reuse bool, timeout time.Duration) error
	uninstall(meta software.ChartMetadata) error
	// snapshot names the CRDs and namespaces that exist now.
	snapshot() (clusterSnapshot, error)
	// cleanup deletes the CRDs and namespaces that are not in before, and
	// waits until they are gone.
	cleanup(before clusterSnapshot, timeout time.Duration) error
	// diagnose describes what is not ready in namespace, for a failure report.
	diagnose(namespace string) []string
}

type clusterSnapshot struct {
	crds, namespaces map[string]bool
}

// kindRun holds what a run needs from outside.
type kindRun struct {
	cat     *software.InfrastructureCatalog
	cluster kindCluster
	prefix  string // start of every cluster name
	src     chartSource
	// ops connects to the cluster whose kubeconfig is at path.
	ops func(kubeconfig string) (chartOps, error)
	// ciliumValues returns the Cilium values for an API server at host.
	ciliumValues func(host string) (*values.Options, error)
	workdir      string
	timeout      time.Duration
	keep         bool
	now          func() time.Time
	out          io.Writer
}

// kindReport counts the operations of a run and prints each failure when it
// happens.
type kindReport struct {
	out      io.Writer
	passed   int
	failures []string
}

func (r *kindReport) fail(msg string) {
	r.failures = append(r.failures, msg)
	fmt.Fprintln(r.out, "FAIL:", msg)
}

func kindClusterName(prefix, minor string, n int) string {
	return fmt.Sprintf("%s%d", kindClusterStem(prefix, minor), n)
}

// kindClusterStem is the start of every cluster name of one minor's run.
func kindClusterStem(prefix, minor string) string {
	return fmt.Sprintf("%s-%s-", prefix, strings.ReplaceAll(minor, ".", "-"))
}

// deleteLeftovers deletes the clusters a stopped run of this minor left,
// including ones a run with more Cilium versions created.
func (r kindRun) deleteLeftovers(minor string) error {
	names, err := r.cluster.list()
	if err != nil {
		return errorx.ExternalError.Wrap(err, "list kind clusters")
	}
	stem := kindClusterStem(r.prefix, minor)
	for _, name := range names {
		n, ok := strings.CutPrefix(name, stem)
		if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
			continue
		}
		fmt.Fprintf(r.out, "deleting leftover cluster %s\n", name)
		if err := r.cluster.delete(name, filepath.Join(r.workdir, name+".kubeconfig")); err != nil {
			return errorx.ExternalError.Wrap(err, "delete leftover cluster %s", name)
		}
	}
	return nil
}

func kindImage(kubeVersion, kindVersion string) string {
	return fmt.Sprintf("%s:v%s-kind-%s", kindImageRepo, kubeVersion, kindVersion)
}

// execute runs plan and returns an error when any operation failed. Every
// cluster it creates is deleted before it returns, except the last one when
// keep is set.
func (r kindRun) execute(plan kindPlan, kindVersion string) error {
	image := kindImage(plan.kubernetes, kindVersion)
	exists, err := r.cluster.imageExists(image)
	if err != nil {
		return err
	}
	if exists {
		fmt.Fprintf(r.out, "node image %s already built\n", image)
	} else {
		fmt.Fprintf(r.out, "building node image %s\n", image)
		if err := r.cluster.buildImage(image, plan.kubernetes); err != nil {
			return errorx.ExternalError.Wrap(err, "kind %s could not build a node image for Kubernetes %s; if kind does not support this minor yet, raise kindVersion in scripts/catalog/kind.go", kindVersion, plan.kubernetes)
		}
	}

	if err := r.deleteLeftovers(plan.minor); err != nil {
		return err
	}
	rep := kindReport{out: r.out}
	for i, c := range plan.cilium {
		last := i == len(plan.cilium)-1
		name := kindClusterName(r.prefix, plan.minor, i+1)
		ciliumOK := false
		err := r.onCluster(name, image, last, func(ops chartOps) {
			ciliumOK = r.runCilium(ops, name, c, &rep)
			if ciliumOK && last {
				r.runCharts(ops, plan, &rep)
			}
		})
		if err != nil {
			rep.fail(err.Error())
		}
		if err != nil || !ciliumOK {
			fmt.Fprintf(r.out, "stopping: no working cluster for Kubernetes %s\n", plan.kubernetes)
			break
		}
	}

	for _, n := range plan.notes {
		fmt.Fprintln(r.out, "note:", n)
	}
	fmt.Fprintf(r.out, "Kubernetes %s: %d passed, %d failed\n", plan.kubernetes, rep.passed, len(rep.failures))
	if len(rep.failures) > 0 {
		for _, f := range rep.failures {
			fmt.Fprintln(r.out, "  -", f)
		}
		return errorx.IllegalState.New("%d operation(s) failed on Kubernetes %s", len(rep.failures), plan.kubernetes)
	}
	return nil
}

// onCluster creates cluster name, runs fn on it, then deletes it unless keep
// is set and this is the last cluster.
func (r kindRun) onCluster(name, image string, last bool, fn func(chartOps)) (err error) {
	kubeconfig := filepath.Join(r.workdir, name+".kubeconfig")
	fmt.Fprintf(r.out, "creating cluster %s\n", name)
	if err := r.cluster.create(name, image, kubeconfig); err != nil {
		return errorx.ExternalError.Wrap(err, "create cluster %s", name)
	}
	defer func() {
		if r.keep && last {
			fmt.Fprintf(r.out, "kept cluster %s; get its kubeconfig with: kind export kubeconfig --name %s\n", name, name)
			return
		}
		if derr := r.cluster.delete(name, kubeconfig); derr != nil {
			derr = errorx.ExternalError.Wrap(derr, "delete cluster %s", name)
			err = errors.Join(err, derr)
		}
	}()
	ops, err := r.ops(kubeconfig)
	if err != nil {
		return err
	}
	fn(ops)
	return nil
}

// runCilium runs one Cilium case and reports whether the cluster's CNI works.
func (r kindRun) runCilium(ops chartOps, host string, c kindCase, rep *kindReport) bool {
	meta, err := r.chart(software.CiliumComponentName)
	if err != nil {
		rep.fail(err.Error())
		return false
	}
	opts, err := r.ciliumValues(host + kindControlPlaneSuffix)
	if err != nil {
		rep.fail("cilium values: " + err.Error())
		return false
	}
	valuesFor := func(string) (*values.Options, error) { return opts, nil }
	if !r.step(ops, rep, meta, "install", c.install, valuesFor, false) {
		return false
	}
	if c.upgradeTo == "" {
		return true
	}
	return r.step(ops, rep, meta, "upgrade", c.upgradeTo, valuesFor, false)
}

// runCharts runs every chart's cases. A failed chart does not stop the
// others; its leftovers are cleaned up before the next chart.
func (r kindRun) runCharts(ops chartOps, plan kindPlan, rep *kindReport) {
	for _, ch := range plan.charts {
		meta, err := r.chart(ch.name)
		if err != nil {
			rep.fail(err.Error())
			continue
		}
		valuesFor := func(v string) (*values.Options, error) {
			opts, ok, err := r.src.values(ch.name, v)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errorx.IllegalState.New("%s has no values recipe", ch.name)
			}
			return opts, nil
		}
		reuse := r.src.reusesRelease(ch.name)
		before, err := ops.snapshot()
		if err != nil {
			rep.fail(fmt.Sprintf("%s: snapshot before install: %v", ch.name, err))
			continue
		}
		for i, c := range ch.cases {
			ok := r.step(ops, rep, meta, "install", c.install, valuesFor, false)
			if ok && c.upgradeTo != "" {
				r.step(ops, rep, meta, "upgrade", c.upgradeTo, valuesFor, reuse)
			}
			if ok && ch.keep && i == len(ch.cases)-1 {
				continue
			}
			if !r.clean(ops, rep, meta, before) {
				// Later cases would not start from a clean cluster.
				break
			}
		}
	}
}

// step pulls version, runs one install or upgrade and records the result.
func (r kindRun) step(ops chartOps, rep *kindReport, meta software.ChartMetadata, action, version string, valuesFor func(string) (*values.Options, error), reuse bool) bool {
	subject := fmt.Sprintf("%s %s %s", meta.Name, action, version)
	failed := func(what string, err error) bool {
		rep.fail(subject + ": " + what + err.Error())
		for _, d := range ops.diagnose(meta.Namespace) {
			fmt.Fprintln(r.out, "  ", d)
		}
		return false
	}
	path, err := r.src.pull(meta, version)
	if err != nil {
		return failed("pull: ", err)
	}
	opts, err := valuesFor(version)
	if err != nil {
		return failed("values: ", err)
	}
	start := r.now()
	if action == "install" {
		err = ops.install(meta, version, path, opts, r.timeout)
	} else {
		err = ops.upgrade(meta, version, path, opts, reuse, r.timeout)
	}
	if err != nil {
		return failed("", err)
	}
	rep.passed++
	fmt.Fprintf(r.out, "ok: %s (%s)\n", subject, r.now().Sub(start).Round(time.Second))
	return true
}

// clean uninstalls the chart and removes what it left behind.
func (r kindRun) clean(ops chartOps, rep *kindReport, meta software.ChartMetadata, before clusterSnapshot) bool {
	if err := ops.uninstall(meta); err != nil {
		rep.fail(fmt.Sprintf("%s: uninstall: %v", meta.Name, err))
		return false
	}
	if err := ops.cleanup(before, r.timeout); err != nil {
		rep.fail(fmt.Sprintf("%s: clean up: %v", meta.Name, err))
		return false
	}
	return true
}

func (r kindRun) chart(name string) (software.ChartMetadata, error) {
	meta, err := r.cat.GetClusterComponent(name)
	if err != nil {
		return software.ChartMetadata{}, err
	}
	return *meta, nil
}
