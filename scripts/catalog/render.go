// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/joomcode/errorx"
	"gopkg.in/yaml.v3"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/cli/values"
	"helm.sh/helm/v3/pkg/getter"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
)

// removedGroups are built-in groups that Kubernetes removed outright, so no
// swagger.json the catalog can name lists them. Without them, a dotted group
// missing from swagger.json would pass as a CRD group.
var removedGroups = []string{"auditregistration.k8s.io", "settings.k8s.io"}

// servedAPIs is what one Kubernetes release serves, read from its swagger.json.
type servedAPIs struct {
	kinds  map[string]bool // "group/version/Kind"; core is "v1/Kind"
	groups map[string]bool // "" is core
	// versions is the list Helm gives templates as .Capabilities.APIVersions.
	versions chartutil.VersionSet
}

// parseServedAPIs reads the group, version and kind of every built-in type a
// default API server serves. swagger.json is built with every API turned on,
// but alpha APIs are always off by default, and so is every beta API added
// since Kubernetes 1.24, so both are skipped. meta.k8s.io types such as
// DeleteOptions are listed under every group, so they are skipped too.
func parseServedAPIs(raw []byte) (servedAPIs, error) {
	var doc struct {
		Definitions map[string]struct {
			GVK []struct {
				Group   string `json:"group"`
				Version string `json:"version"`
				Kind    string `json:"kind"`
			} `json:"x-kubernetes-group-version-kind"`
		} `json:"definitions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return servedAPIs{}, errorx.IllegalFormat.Wrap(err, "parse swagger.json")
	}
	apis := servedAPIs{kinds: map[string]bool{}, groups: map[string]bool{}}
	for _, g := range removedGroups {
		apis.groups[g] = true
	}
	gvs := map[string]bool{}
	for name, def := range doc.Definitions {
		if strings.HasPrefix(name, "io.k8s.apimachinery.pkg.apis.meta.") {
			continue
		}
		for _, g := range def.GVK {
			apis.groups[g.Group] = true // a built-in group even when all its versions are off
			if strings.Contains(g.Version, "alpha") || strings.Contains(g.Version, "beta") {
				continue
			}
			gv := groupVersion(g.Group, g.Version)
			apis.kinds[gv+"/"+g.Kind] = true
			gvs[gv] = true
		}
	}
	if len(apis.kinds) == 0 {
		return servedAPIs{}, errorx.IllegalFormat.New("swagger.json lists no API kinds")
	}
	for k := range apis.kinds {
		apis.versions = append(apis.versions, k)
	}
	for gv := range gvs {
		apis.versions = append(apis.versions, gv)
	}
	slices.Sort(apis.versions)
	return apis, nil
}

func groupVersion(group, version string) string {
	if group == "" {
		return version
	}
	return group + "/" + version
}

// serves reports whether an object of apiVersion and kind can be applied. A
// group Kubernetes does not list is taken to come from a CRD, unless it has no
// dot: CRD groups always have one, so a dotless group is a removed built-in.
func (a servedAPIs) serves(apiVersion, kind string) bool {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		group = ""
	}
	if !a.groups[group] && strings.Contains(group, ".") {
		return true
	}
	return a.kinds[apiVersion+"/"+kind]
}

type object struct {
	apiVersion, kind string
}

// renderChart renders ch the way `helm template --is-upgrade` does, with the
// given Kubernetes version and API list in place of the client's defaults, and
// returns every object it renders, hooks and CRDs included.
func renderChart(ch *chart.Chart, opts *values.Options, namespace, release, kubeVersion string, apis chartutil.VersionSet) ([]object, error) {
	// Install.Run renders without a missing subchart; the charts hop refuses one.
	if deps := ch.Metadata.Dependencies; deps != nil {
		if err := action.CheckDependencies(ch, deps); err != nil {
			return nil, errorx.IllegalState.Wrap(err, "chart dependencies")
		}
	}
	vals, err := opts.MergeValues(getter.All(cli.New()))
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "merge values")
	}
	kv, err := chartutil.ParseKubeVersion(kubeVersion)
	if err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "kube version %q", kubeVersion)
	}
	caps := chartutil.DefaultCapabilities.Copy()
	caps.KubeVersion = *kv
	caps.APIVersions = apis

	mem := driver.NewMemory()
	mem.SetNamespace(namespace)
	// Not ClientOnly: client-only mode appends the API list to the Helm
	// client's own, which would show templates APIs this release lacks. A
	// client-side dry run with a fake cluster uses the capabilities as given.
	cfg := &action.Configuration{
		Capabilities: caps,
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Releases:     storage.Init(mem),
		Log:          func(string, ...interface{}) {},
	}
	install := action.NewInstall(cfg)
	install.DryRun = true
	install.DryRunOption = "client"
	install.Replace = true
	install.IncludeCRDs = true
	install.IsUpgrade = true // the charts hop upgrades
	install.ReleaseName = release
	install.Namespace = namespace

	rel, err := install.Run(ch, vals)
	if err != nil {
		return nil, err
	}
	manifests := []string{rel.Manifest}
	for _, h := range rel.Hooks {
		manifests = append(manifests, h.Manifest)
	}
	var objects []object
	for _, m := range manifests {
		dec := yaml.NewDecoder(strings.NewReader(m))
		for {
			var doc manifestObject
			err := dec.Decode(&doc)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, errorx.IllegalFormat.Wrap(err, "parse rendered manifest")
			}
			objects = doc.flatten(objects)
		}
	}
	return objects, nil
}

type manifestObject struct {
	APIVersion string           `yaml:"apiVersion"`
	Kind       string           `yaml:"kind"`
	Items      []manifestObject `yaml:"items"`
}

// flatten appends o to out, or its items when o is a list: Helm applies a
// list's items, not the list.
func (o manifestObject) flatten(out []object) []object {
	if o.Kind == "" {
		return out
	}
	if strings.HasSuffix(o.Kind, "List") && o.Items != nil {
		for _, item := range o.Items {
			out = item.flatten(out)
		}
		return out
	}
	return append(out, object{o.APIVersion, o.Kind})
}
