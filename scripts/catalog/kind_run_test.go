// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// kindFakes records every call, in order, into one log, so a test can check
// the order of cluster and chart operations together. fail makes the call
// with that exact log line fail.
type kindFakes struct {
	calls     []string
	fail      map[string]error
	image     bool     // the node image exists
	kindVer   string   // what `kind version` reports
	leftovers []string // what `kind get clusters` lists
}

func newKindFakes() *kindFakes {
	return &kindFakes{fail: map[string]error{}, kindVer: kindVersion}
}

func (f *kindFakes) call(format string, args ...any) error {
	c := fmt.Sprintf(format, args...)
	f.calls = append(f.calls, c)
	return f.fail[c]
}

func (f *kindFakes) version() (string, error) { return f.kindVer, f.fail["version"] }
func (f *kindFakes) list() ([]string, error)  { return f.leftovers, f.call("list") }
func (f *kindFakes) imageExists(image string) (bool, error) {
	return f.image, f.call("image-exists %s", image)
}
func (f *kindFakes) buildImage(image, kv string) error { return f.call("build %s %s", image, kv) }
func (f *kindFakes) create(name, image, _ string) error {
	return f.call("create %s %s", name, image)
}
func (f *kindFakes) delete(name, _ string) error { return f.call("delete %s", name) }

func (f *kindFakes) install(meta software.ChartMetadata, version, path string, opts *values.Options, _ time.Duration) error {
	return f.call("install %s %s %s %v", meta.Name, version, path, opts.Values)
}
func (f *kindFakes) upgrade(meta software.ChartMetadata, version, path string, opts *values.Options, reuse bool, _ time.Duration) error {
	return f.call("upgrade %s %s %s %v reuse=%t", meta.Name, version, path, opts.Values, reuse)
}
func (f *kindFakes) uninstall(meta software.ChartMetadata) error {
	return f.call("uninstall %s", meta.Name)
}
func (f *kindFakes) snapshot() (clusterSnapshot, error) {
	return clusterSnapshot{}, f.call("snapshot")
}
func (f *kindFakes) cleanup(clusterSnapshot, time.Duration) error { return f.call("cleanup") }
func (f *kindFakes) diagnose(ns string) []string                  { return []string{"pod x in " + ns + ": Pending"} }

func (f *kindFakes) source() chartSource {
	return chartSource{
		pull: func(c software.ChartMetadata, v string) (string, error) {
			return "/charts/" + c.Name + "-" + v, f.fail["pull "+c.Name+" "+v]
		},
		values: func(chart, v string) (*values.Options, bool, error) {
			if err := f.fail["values "+chart+" "+v]; err != nil {
				return nil, true, err
			}
			return &values.Options{Values: []string{"recipe=" + chart}}, true, nil
		},
		reusesRelease: func(chart string) bool { return chart == "alloy" },
	}
}

func (f *kindFakes) run(t *testing.T, cat *software.InfrastructureCatalog, plan kindPlan, keep bool) (string, error) {
	t.Helper()
	var out bytes.Buffer
	clock := time.Unix(0, 0)
	err := kindRun{
		cat:     cat,
		cluster: f,
		prefix:  defaultClusterPrefix,
		src:     f.source(),
		ops:     func(string) (chartOps, error) { return f, f.fail["connect"] },
		ciliumValues: func(host string) (*values.Options, error) {
			return &values.Options{Values: []string{"host=" + host}}, f.fail["cilium-values"]
		},
		workdir: t.TempDir(),
		timeout: time.Minute,
		keep:    keep,
		now:     func() time.Time { clock = clock.Add(time.Second); return clock },
		out:     &out,
	}.execute(plan, "v0.33.0")
	return out.String(), err
}

func fixturePlan(t *testing.T, minor string, isCRD func(string) bool, edits ...edit) (*software.InfrastructureCatalog, kindPlan) {
	t.Helper()
	cat := loadFixture(t, edits...)
	plan, err := planKind(cat, minor, allRecipes, isCRD)
	require.NoError(t, err)
	return cat, plan
}

const fixtureImage = "solo-weaver/kind-node:v1.35.1-kind-v0.33.0"

func TestKindRun_AllPass(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	out, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"image-exists " + fixtureImage,
		"build " + fixtureImage + " 1.35.1",
		"list",
		"create catalog-1-35-1 " + fixtureImage,
		"install cilium 1.20.2 /charts/cilium-1.20.2 [host=catalog-1-35-1-control-plane]",
		"snapshot",
		"install metallb 0.15.2 /charts/metallb-0.15.2 [recipe=metallb]",
		"upgrade metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb] reuse=false",
		"uninstall metallb",
		"cleanup",
		"install metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb]",
		"uninstall metallb",
		"cleanup",
		"delete catalog-1-35-1",
	}, f.calls)
	assert.Contains(t, out, "ok: metallb upgrade 0.16.1 (1s)\n")
	assert.Contains(t, out, "Kubernetes 1.35.1: 4 passed, 0 failed\n")
	assert.NotContains(t, out, "FAIL")
}

func TestKindRun_ImageAlreadyBuilt(t *testing.T) {
	f := newKindFakes()
	f.image = true
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	out, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(f.calls, "\n"), "build ")
	assert.Contains(t, out, "already built")
}

func TestKindRun_ImageCheckFails(t *testing.T) {
	f := newKindFakes()
	f.fail["image-exists "+fixtureImage] = errorx.ExternalError.New("docker down")
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	_, err := f.run(t, cat, plan, false)
	require.ErrorContains(t, err, "docker down")
	assert.Len(t, f.calls, 1)
}

func TestKindRun_BuildFailsNamesKindVersion(t *testing.T) {
	f := newKindFakes()
	f.fail["build "+fixtureImage+" 1.35.1"] = errorx.ExternalError.New("unsupported")
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	_, err := f.run(t, cat, plan, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kind v0.33.0 could not build a node image for Kubernetes 1.35.1")
	assert.Contains(t, err.Error(), "raise kindVersion in scripts/catalog/kind.go")
	assert.NotContains(t, strings.Join(f.calls, "\n"), "create")
}

func TestKindRun_ChartFailuresAreReportedAndTheRunGoesOn(t *testing.T) {
	tests := []struct {
		name      string
		fail      string
		want      string
		wantCalls []string // calls that must still happen
		noCalls   []string // calls that must not happen
	}{
		{
			name:      "install",
			fail:      "install metallb 0.15.2 /charts/metallb-0.15.2 [recipe=metallb]",
			want:      "metallb install 0.15.2: common.external_error: boom",
			wantCalls: []string{"install metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb]"},
			noCalls:   []string{"upgrade metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb] reuse=false"},
		},
		{
			name:      "upgrade",
			fail:      "upgrade metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb] reuse=false",
			want:      "metallb upgrade 0.16.1: common.external_error: boom",
			wantCalls: []string{"install metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb]"},
		},
		{
			name: "pull",
			fail: "pull metallb 0.15.2",
			want: "metallb install 0.15.2: pull: common.external_error: boom",
		},
		{
			name: "values",
			fail: "values metallb 0.16.1",
			want: "metallb upgrade 0.16.1: values: common.external_error: boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newKindFakes()
			f.fail[tt.fail] = errorx.ExternalError.New("boom")
			cat, plan := fixturePlan(t, "1.35", noCRDCharts)
			out, err := f.run(t, cat, plan, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "operation(s) failed on Kubernetes 1.35.1")
			assert.Contains(t, out, "FAIL: "+tt.want)
			assert.Contains(t, out, "pod x in metallb-system: Pending")
			calls := strings.Join(f.calls, "\n")
			for _, c := range tt.wantCalls {
				assert.Contains(t, calls, c)
			}
			for _, c := range tt.noCalls {
				assert.NotContains(t, calls, c)
			}
			assert.Equal(t, "delete catalog-1-35-1", f.calls[len(f.calls)-1], "the cluster is deleted")
			// Every case still cleans up after itself.
			assert.Equal(t, 2, strings.Count(calls, "cleanup"))
		})
	}
}

func TestKindRun_CleanupFailureStopsTheChartOnly(t *testing.T) {
	for _, fail := range []string{"uninstall metallb", "cleanup"} {
		t.Run(fail, func(t *testing.T) {
			f := newKindFakes()
			f.fail[fail] = errorx.ExternalError.New("stuck")
			cat, plan := fixturePlan(t, "1.35", noCRDCharts, addAlloy...)
			out, err := f.run(t, cat, plan, false)
			require.Error(t, err)
			calls := strings.Join(f.calls, "\n")
			assert.Contains(t, calls, "install alloy 1.4.0", "alloy ran before metallb")
			assert.NotContains(t, calls, "install metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb]\n", "metallb's later cases were stopped")
			assert.Contains(t, out, "FAIL: metallb: ")
			assert.Contains(t, out, "stuck")
		})
	}
}

func TestKindRun_SnapshotFailureSkipsTheChart(t *testing.T) {
	f := newKindFakes()
	f.fail["snapshot"] = errorx.ExternalError.New("api down")
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	out, err := f.run(t, cat, plan, false)
	require.Error(t, err)
	assert.Contains(t, out, "FAIL: metallb: snapshot before install: ")
	assert.NotContains(t, strings.Join(f.calls, "\n"), "install metallb")
}

func TestKindRun_CRDChartKeepsItsLastInstall(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.35", func(n string) bool { return n == "metallb" }, addAlloy...)
	_, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	calls := strings.Join(f.calls, "\n")
	assert.Contains(t, calls, "install metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb]\nsnapshot\ninstall alloy 1.4.0",
		"metallb's last install stays, and alloy runs after it")
	assert.Contains(t, calls, "upgrade metallb 0.16.1 /charts/metallb-0.16.1 [recipe=metallb] reuse=false\nuninstall metallb\ncleanup",
		"the upgrade case is still cleaned up")
}

func TestKindRun_ReuseValuesFollowsTheRecipe(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.35", noCRDCharts, append(addAlloy,
		edit{"cluster.yaml", "    1.4.0:\n", "    1.13.1:\n      algorithm: 'sha256'\n      checksum: 'a2'\n    1.4.0:\n"})...)
	_, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	assert.Contains(t, f.calls, "upgrade alloy 1.13.1 /charts/alloy-1.13.1 [recipe=alloy] reuse=true")
}

func TestKindRun_CiliumFailureStopsTheMinor(t *testing.T) {
	f := newKindFakes()
	f.fail["install cilium 1.19.10 /charts/cilium-1.19.10 [host=catalog-1-34-1-control-plane]"] = errorx.ExternalError.New("no CNI")
	cat, plan := fixturePlan(t, "1.34", noCRDCharts, addCilium)
	require.Len(t, plan.cilium, 3)
	out, err := f.run(t, cat, plan, false)
	require.Error(t, err)
	calls := strings.Join(f.calls, "\n")
	assert.NotContains(t, calls, "catalog-1-34-2", "no second cluster")
	assert.NotContains(t, calls, "metallb", "no charts")
	assert.Equal(t, "delete catalog-1-34-1", f.calls[len(f.calls)-1])
	assert.Contains(t, out, "FAIL: cilium install 1.19.10: common.external_error: no CNI")
	assert.Contains(t, out, "stopping: no working cluster for Kubernetes 1.34.2")
}

func TestKindRun_CiliumClustersInOrder(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.34", noCRDCharts, addCilium)
	_, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	var cilium []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "create ") || strings.HasPrefix(c, "delete ") || strings.Contains(c, " cilium ") {
			fields := strings.Fields(c)
			cilium = append(cilium, strings.Join(fields[:min(3, len(fields))], " "))
		}
	}
	assert.Equal(t, []string{
		"create catalog-1-34-1 " + "solo-weaver/kind-node:v1.34.2-kind-v0.33.0",
		"install cilium 1.19.10", "upgrade cilium 1.20.2", "delete catalog-1-34-1",
		"create catalog-1-34-2 " + "solo-weaver/kind-node:v1.34.2-kind-v0.33.0",
		"install cilium 1.20.2", "upgrade cilium 1.21.0", "delete catalog-1-34-2",
		"create catalog-1-34-3 " + "solo-weaver/kind-node:v1.34.2-kind-v0.33.0",
		"install cilium 1.21.0", "delete catalog-1-34-3",
	}, cilium)
	assert.NotContains(t, strings.Join(f.calls, "\n"), "reuse=true")
}

func TestKindRun_ClusterErrors(t *testing.T) {
	tests := []struct {
		name, fail, want string
	}{
		{"create", "create catalog-1-35-1 " + fixtureImage, "create cluster catalog-1-35-1"},
		{"connect", "connect", "boom"},
		{"cilium values", "cilium-values", "cilium values: common.external_error: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newKindFakes()
			f.fail[tt.fail] = errorx.ExternalError.New("boom")
			cat, plan := fixturePlan(t, "1.35", noCRDCharts)
			out, err := f.run(t, cat, plan, false)
			require.Error(t, err)
			assert.Contains(t, out, "FAIL: ")
			assert.Contains(t, out, tt.want)
			assert.NotContains(t, strings.Join(f.calls, "\n"), "metallb")
		})
	}
}

func TestKindRun_FinalDeleteFailureIsReported(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	deletes := 0
	ops := f
	runner := kindRun{
		cat: cat, prefix: defaultClusterPrefix, src: f.source(), workdir: t.TempDir(), timeout: time.Minute, now: time.Now,
		cluster: deleteFailsAfter{kindFakes: f, n: &deletes, after: 0},
		ops:     func(string) (chartOps, error) { return ops, nil },
		ciliumValues: func(string) (*values.Options, error) {
			return &values.Options{}, nil
		},
	}
	var out bytes.Buffer
	runner.out = &out
	err := runner.execute(plan, "v0.33.0")
	require.Error(t, err)
	assert.Contains(t, out.String(), "delete cluster catalog-1-35-1")
	assert.Contains(t, out.String(), "docker gone")
}

type deleteFailsAfter struct {
	*kindFakes
	n     *int
	after int
}

func (d deleteFailsAfter) delete(name, kubeconfig string) error {
	*d.n++
	if *d.n > d.after {
		return errorx.ExternalError.New("docker gone")
	}
	return d.kindFakes.delete(name, kubeconfig)
}

func TestKindRun_KeepLeavesTheLastCluster(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.34", noCRDCharts, addCilium)
	out, err := f.run(t, cat, plan, true)
	require.NoError(t, err)
	calls := strings.Join(f.calls, "\n")
	assert.Contains(t, calls, "delete catalog-1-34-2\ncreate catalog-1-34-3", "earlier clusters are still deleted")
	assert.NotEqual(t, "delete catalog-1-34-3", f.calls[len(f.calls)-1])
	assert.Contains(t, out, "kept cluster catalog-1-34-3")
}

func TestKindRun_NotesArePrinted(t *testing.T) {
	f := newKindFakes()
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	plan.notes = []string{"teleport-cluster-agent: skipped, no values recipe"}
	out, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	assert.Contains(t, out, "note: teleport-cluster-agent: skipped, no values recipe\n")
}

func TestKindClusterNameAndImage(t *testing.T) {
	assert.Equal(t, "catalog-1-36-2", kindClusterName("catalog", "1.36", 2))
	assert.Equal(t, "catalog-99-2-1-36-1", kindClusterName("catalog-99-2", "1.36", 1))
	assert.Equal(t, "solo-weaver/kind-node:v1.36.5-kind-v0.33.0", kindImage("1.36.5", "v0.33.0"))
}

func TestKindRun_DeletesLeftoversOfThisMinorOnly(t *testing.T) {
	f := newKindFakes()
	f.image = true
	f.leftovers = []string{"catalog-1-35-1", "catalog-1-35-7", "catalog-1-35-x", "catalog-1-350-1", "catalog-1-36-1", "catalog-9-1-35-1", "other"}
	cat, plan := fixturePlan(t, "1.35", noCRDCharts)
	out, err := f.run(t, cat, plan, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"image-exists " + fixtureImage, "list", "delete catalog-1-35-1", "delete catalog-1-35-7", "create catalog-1-35-1 " + fixtureImage}, f.calls[:5])
	assert.Contains(t, out, "deleting leftover cluster catalog-1-35-7\n")
}

func TestKindRun_LeftoverErrorsStopTheRun(t *testing.T) {
	for name, setup := range map[string]func(f *kindFakes){
		"list": func(f *kindFakes) { f.fail["list"] = errorx.ExternalError.New("docker down") },
		"delete": func(f *kindFakes) {
			f.leftovers = []string{"catalog-1-35-1"}
			f.fail["delete catalog-1-35-1"] = errorx.ExternalError.New("docker down")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKindFakes()
			setup(f)
			cat, plan := fixturePlan(t, "1.35", noCRDCharts)
			_, err := f.run(t, cat, plan, false)
			require.ErrorContains(t, err, "docker down")
			assert.NotContains(t, strings.Join(f.calls, "\n"), "create")
		})
	}
}
