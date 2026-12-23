// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLatestPatch(t *testing.T) {
	for _, raw := range []string{"v1.37.4\n", "  v1.37.4  ", "v1.37.0"} {
		got, err := parseLatestPatch([]byte(raw), "1.37")
		require.NoError(t, err, "%q", raw)
		assert.Contains(t, []string{"1.37.4", "1.37.0"}, got)
	}
	tests := []struct{ name, raw string }{
		{"empty", ""},
		{"whitespace only", " \n"},
		{"only v", "v"},
		{"two v", "vv1.37.4"},
		{"no v", "1.37.4"},
		{"no patch", "v1.37"},
		{"leading zero", "v1.37.04"},
		{"other minor", "v1.38.0"},
		{"pre-release", "v1.37.0-alpha.0"},
		{"build metadata", "v1.37.4+abc"},
		{"two lines", "v1.37.4\nv1.37.5"},
		{"xml body", "<?xml version=\"1.0\"?><Error><Code>NoSuchKey</Code></Error>"},
		{"not a number", "v1.37.x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseLatestPatch([]byte(tt.raw), "1.37")
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
		})
	}
}

func TestParseMinor(t *testing.T) {
	major, minor, err := parseMinor("1.37")
	require.NoError(t, err)
	assert.Equal(t, [2]uint64{1, 37}, [2]uint64{major, minor})
	for _, bad := range []string{"", "1", "1.37.0", "v1.37", "01.37", "1.037", "1.x", " 1.37", "1.37 ", "-1.37", "99999999999999999999.1"} {
		_, _, err := parseMinor(bad)
		require.Error(t, err, "%q", bad)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%q: %v", bad, err)
	}
	next, err := nextMinor("1.9")
	require.NoError(t, err)
	assert.Equal(t, "1.10", next)
	_, err = nextMinor("1.9.0")
	assert.Error(t, err)
}

func TestStrictVersion(t *testing.T) {
	for _, good := range []string{"0.0.0", "1.36.5", "10.200.3000"} {
		_, err := strictVersion(good)
		assert.NoError(t, err, good)
	}
	for _, bad := range []string{"", "1.16", "v0.16.1", "219", "1.36.5-rc.1", "1.36.5+b", "01.36.5", "1.36.05", " 1.36.5", "latest"} {
		_, err := strictVersion(bad)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%q: %v", bad, err)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{{"1.36.5", "1.36.10", -1}, {"1.36.10", "1.36.5", 1}, {"1.36.5", "1.36.5", 0}, {"1.9.0", "1.10.0", -1}} {
		got, err := compareVersions(tt.a, tt.b)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got, "%s vs %s", tt.a, tt.b)
	}
	_, err := compareVersions("1.36", "1.36.5")
	assert.Error(t, err)
	_, err = compareVersions("1.36.5", "v1.36.5")
	assert.Error(t, err)
}

func TestMinorsOf_IsStrict(t *testing.T) {
	got, err := minorsOf([]string{"1.35.1", "1.36.5", "1.35.2"})
	require.NoError(t, err)
	assert.Equal(t, []string{"1.35", "1.36"}, got)
	for _, bad := range badVersions {
		_, err := minorsOf([]string{"1.35.1", bad})
		assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%q: %v", bad, err)
	}
}

func TestReplaceVersion(t *testing.T) {
	tests := []struct{ in, old, new, want string }{
		{"    1.36.5:", "1.36.5", "1.37.4", "    1.37.4:"},
		{"# from https://dl.k8s.io/release/v1.36.5/bin/linux/amd64/kubelet.sha512", "1.36.5", "1.37.4", "# from https://dl.k8s.io/release/v1.37.4/bin/linux/amd64/kubelet.sha512"},
		{"cri-o.amd64.v1.36.7.tar.gz.sha256sum", "1.36.7", "1.37.5", "cri-o.amd64.v1.37.5.tar.gz.sha256sum"},
		{"1.36.50 and 11.36.5 and 1.36.5.1", "1.36.5", "X", "1.36.50 and 11.36.5 and 1.36.5.1"},
		{"kubernetes/release/v0.18.0", "1.36.5", "X", "kubernetes/release/v0.18.0"},
		{"# support for\n# 1.36. See", "1.36", "1.37", "# support for\n# 1.37. See"},
		{"- minor: '1.36'", "1.36", "1.37", "- minor: '1.37'"},
		{"1.36.5 keeps the minor 1.36 apart", "1.36", "1.37", "1.36.5 keeps the minor 1.37 apart"},
		{"a11.36 1.36", "1.36", "X", "a11.36 X"},
		{"unchanged", "", "X", "unchanged"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, replaceVersion(tt.in, tt.old, tt.new), tt.in)
	}
}
