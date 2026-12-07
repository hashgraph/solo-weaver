// SPDX-License-Identifier: Apache-2.0

package drift

import (
	"strconv"

	"github.com/hashgraph/solo-weaver/internal/state"
)

// releaseInstalledField is the Field of a release that was installed or
// removed. A release uninstalled with its history kept counts as removed.
const releaseInstalledField = "installed"

type releaseField struct {
	name  string
	value func(state.HelmReleaseInfo) string
}

// releaseFields are the Helm release fields compared while the release is
// installed, in the order they are reported.
var releaseFields = []releaseField{
	{name: "version", value: func(r state.HelmReleaseInfo) string { return r.ChartVersion }},
	{name: "appVersion", value: func(r state.HelmReleaseInfo) string { return r.AppVersion }},
	{name: "namespace", value: func(r state.HelmReleaseInfo) string { return r.Namespace }},
	{name: "chartName", value: func(r state.HelmReleaseInfo) string { return r.ChartName }},
	{name: "status", value: func(r state.HelmReleaseInfo) string { return string(r.Status) }},
}

// Releases returns a producer that reports changes to the cluster's Helm
// releases recorded under the given catalog keys, in that order. Component is
// the key. A baseline with no releases was written before they were recorded,
// so it reports nothing. A cluster the checker could not read is reported once
// per key recorded as installed: the producer only warns, so a key recorded as
// absent stays silent.
func Releases(keys ...string) Producer {
	return func(baseline, live state.State) []Change {
		persisted := baseline.ClusterState.Releases
		if len(persisted) == 0 {
			return nil
		}
		var changes []Change
		for _, key := range keys {
			changes = append(changes, compareRelease(key, persisted[key], live.ClusterState.Releases[key],
				live.ClusterState.Unobserved)...)
		}
		return changes
	}
}

func compareRelease(key string, persisted, observed state.HelmReleaseInfo, unobserved bool) []Change {
	was, is := !persisted.Absent(), !observed.Absent()
	if unobserved {
		if !was {
			return nil
		}
		return []Change{{Component: key, Field: releaseInstalledField, Persisted: strconv.FormatBool(was), Unobserved: true}}
	}
	if was != is {
		return []Change{{Component: key, Field: releaseInstalledField,
			Persisted: strconv.FormatBool(was), Live: strconv.FormatBool(is), Removed: was}}
	}
	if !is {
		return nil
	}
	var changes []Change
	for _, f := range releaseFields {
		if p, o := f.value(persisted), f.value(observed); p != o {
			changes = append(changes, Change{Component: key, Field: f.name, Persisted: p, Live: o})
		}
	}
	return changes
}
