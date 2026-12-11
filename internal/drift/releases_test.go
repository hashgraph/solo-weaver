// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package drift

import (
	"reflect"
	"testing"

	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
	htime "helm.sh/helm/v3/pkg/time"
)

// esoRelease gives every compared field a different value, so a field read
// from the wrong place shows.
func esoRelease() state.HelmReleaseInfo {
	return state.HelmReleaseInfo{
		Name: "external-secrets", ChartVersion: "0.10.0", AppVersion: "v0.10.2",
		Namespace: "eso-system", ChartName: "external-secrets-chart", Status: release.StatusDeployed,
	}
}

func withReleases(releases map[string]state.HelmReleaseInfo) state.State {
	s := state.State{}
	s.ClusterState.Releases = releases
	return s
}

func TestReleases_SameStateHasNoChanges(t *testing.T) {
	s := withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()})

	require.Empty(t, Releases("external-secrets")(s, s))
}

func TestReleases_ReportsEachChangedFieldSeparately(t *testing.T) {
	upgraded := esoRelease()
	upgraded.ChartVersion = "0.11.0"
	upgraded.Status = release.StatusFailed

	require.Equal(t, []Change{
		{Component: "external-secrets", Field: "version", Persisted: "0.10.0", Live: "0.11.0"},
		{Component: "external-secrets", Field: "status", Persisted: "deployed", Live: "failed"},
	}, Releases("external-secrets")(
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()}),
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": upgraded})))
}

func TestReleases_ReportsEachComparedField(t *testing.T) {
	for _, tc := range []struct {
		field, persisted, live string
		change                 func(*state.HelmReleaseInfo)
	}{
		{"version", "0.10.0", "0.11.0", func(r *state.HelmReleaseInfo) { r.ChartVersion = "0.11.0" }},
		{"appVersion", "v0.10.2", "v0.11.1", func(r *state.HelmReleaseInfo) { r.AppVersion = "v0.11.1" }},
		{"namespace", "eso-system", "other", func(r *state.HelmReleaseInfo) { r.Namespace = "other" }},
		{"chartName", "external-secrets-chart", "other-chart", func(r *state.HelmReleaseInfo) { r.ChartName = "other-chart" }},
		{"status", "deployed", "pending-upgrade", func(r *state.HelmReleaseInfo) { r.Status = release.StatusPendingUpgrade }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			changed := esoRelease()
			tc.change(&changed)

			require.Equal(t, []Change{
				{Component: "external-secrets", Field: tc.field, Persisted: tc.persisted, Live: tc.live},
			}, Releases("external-secrets")(
				withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()}),
				withReleases(map[string]state.HelmReleaseInfo{"external-secrets": changed})))
		})
	}
}

// A release gone from the cluster is reported once, on installed, and not on
// each of its fields. The checker records no releases at all when none is left.
func TestReleases_RemovalIsReportedAsInstalledOnly(t *testing.T) {
	baseline := withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()})
	removal := []Change{
		{Component: "external-secrets", Field: "installed", Persisted: "true", Live: "false", Removed: true},
	}

	require.Equal(t, removal, Releases("external-secrets")(baseline,
		withReleases(map[string]state.HelmReleaseInfo{"alloy": esoRelease()})))
	require.Equal(t, removal, Releases("external-secrets")(baseline, withReleases(nil)))
}

func TestReleases_HandInstallIsReportedAsInstalledOnly(t *testing.T) {
	require.Equal(t, []Change{
		{Component: "external-secrets", Field: "installed", Persisted: "false", Live: "true"},
	}, Releases("external-secrets")(
		withReleases(map[string]state.HelmReleaseInfo{"alloy": esoRelease()}),
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()})))
}

// helm uninstall --keep-history leaves the release listed as uninstalled: it
// counts as not installed.
func TestReleases_KeepHistoryUninstallIsARemoval(t *testing.T) {
	kept := esoRelease()
	kept.Status = release.StatusUninstalled
	installed := withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()})
	uninstalled := withReleases(map[string]state.HelmReleaseInfo{"external-secrets": kept})

	require.Equal(t, []Change{
		{Component: "external-secrets", Field: "installed", Persisted: "true", Live: "false", Removed: true},
	}, Releases("external-secrets")(installed, uninstalled))
	require.Equal(t, []Change{
		{Component: "external-secrets", Field: "installed", Persisted: "false", Live: "true"},
	}, Releases("external-secrets")(uninstalled, installed))
	require.Empty(t, Releases("external-secrets")(uninstalled, uninstalled))
}

// A cluster the checker could not read is reported once per release recorded
// as installed, with no live value. A key never recorded, or recorded as
// uninstalled, has nothing to compare and stays silent.
func TestReleases_UnreadClusterReportsEachRecordedKeyOnce(t *testing.T) {
	kept := esoRelease()
	kept.Status = release.StatusUninstalled
	baseline := withReleases(map[string]state.HelmReleaseInfo{"alloy": esoRelease(), "node-exporter": kept})
	unread := baseline
	unread.ClusterState.Unobserved = true

	require.Equal(t, []Change{
		{Component: "alloy", Field: "installed", Persisted: "true", Unobserved: true},
	}, Releases("alloy", "node-exporter", "prometheus-operator-crds")(baseline, unread))
}

// A state file written before releases were recorded has none: the first run
// on it must not report every live release as installed by hand.
func TestReleases_NeverRecordedHasNoChanges(t *testing.T) {
	live := withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()})
	unread := withReleases(nil)
	unread.ClusterState.Unobserved = true

	for name, tc := range map[string]struct{ baseline, live state.State }{
		"live release":    {baseline: withReleases(nil), live: live},
		"unread cluster":  {baseline: withReleases(nil), live: unread},
		"hand-written {}": {baseline: withReleases(map[string]state.HelmReleaseInfo{}), live: live},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, Releases("external-secrets")(tc.baseline, tc.live))
		})
	}
}

func TestReleases_IgnoresKeysItWasNotGiven(t *testing.T) {
	upgraded := esoRelease()
	upgraded.ChartVersion = "0.11.0"

	require.Empty(t, Releases("external-secrets")(
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease(), "cilium": esoRelease()}),
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease(), "cilium": upgraded})))
}

func TestReleases_ExcludedFieldsAreNotCompared(t *testing.T) {
	redeployed := esoRelease()
	redeployed.Name = "renamed"
	redeployed.ChartRef = "oci://example/external-secrets"
	redeployed.LastDeployed = htime.Now()

	require.Empty(t, Releases("external-secrets")(
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": esoRelease()}),
		withReleases(map[string]state.HelmReleaseInfo{"external-secrets": redeployed})))
}

func TestReleases_ReportsKeysInTheOrderGiven(t *testing.T) {
	baseline := withReleases(map[string]state.HelmReleaseInfo{"alloy": esoRelease(), "node-exporter": esoRelease()})

	require.Equal(t, []Change{
		{Component: "node-exporter", Field: "installed", Persisted: "true", Live: "false", Removed: true},
		{Component: "alloy", Field: "installed", Persisted: "true", Live: "false", Removed: true},
	}, Releases("node-exporter", "alloy")(baseline, withReleases(nil)))
}

// releasesNotCompared lists the HelmReleaseInfo keys the producer deliberately
// leaves out, with the reason.
var releasesNotCompared = map[string]string{
	"name":          "the checker finds a release by its name, so a renamed release reads as removed",
	"chartRef":      "comes from this binary's catalog, not from Helm",
	"firstDeployed": "timestamp",
	"lastDeployed":  "timestamp; changes on every upgrade, ours too",
	"deletedAt":     "set only on an uninstalled release, which is not compared",
}

// Fails when a field is added to HelmReleaseInfo without deciding whether drift
// detection compares it, or when a compared or excluded key no longer exists.
func TestReleases_EveryHelmReleaseInfoFieldIsComparedOrExplicitlyExcluded(t *testing.T) {
	compared := map[string]bool{}
	for _, f := range releaseFields {
		compared[f.name] = true
	}
	keys := map[string]bool{}
	for _, key := range yamlKeys(reflect.TypeFor[state.HelmReleaseInfo](), "") {
		keys[key] = true
		_, excluded := releasesNotCompared[key]
		require.Truef(t, compared[key] != excluded,
			"HelmReleaseInfo key %q must be either compared by the Releases producer or listed in releasesNotCompared", key)
	}
	for key := range compared {
		require.Truef(t, keys[key], "releaseFields compares %q, which is not a HelmReleaseInfo key", key)
	}
	for key := range releasesNotCompared {
		require.Truef(t, keys[key], "releasesNotCompared lists %q, which is not a HelmReleaseInfo key", key)
	}
}
