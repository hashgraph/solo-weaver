// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLaneTrees_KeepsOnlyWeaverRoots(t *testing.T) {
	out := []byte(`[
		{"kind":"htb","handle":"1:","dev":"lxc1234","root":true,"options":{"r2q":10,"default":"0x30"}},
		{"kind":"fq_codel","handle":"130:","dev":"lxc1234","parent":"1:30"},
		{"kind":"htb","handle":"1:","dev":"eth0","root":true,"options":{"default":96}},
		{"kind":"fq_codel","handle":"160:","dev":"eth0","parent":"1:60"},
		{"kind":"htb","handle":"8001:","dev":"eth1","root":true},
		{"kind":"htb","handle":"1:","dev":"eth2","parent":"8001:1"},
		{"kind":"clsact","handle":"ffff:","dev":"eth0","parent":"ffff:fff1"},
		{"kind":"noqueue","handle":"0:","dev":"lo","root":true}
	]`)

	trees, err := parseLaneTrees(out)
	require.NoError(t, err)
	assert.Equal(t, []LaneTree{
		{Dev: "eth0", DefaultClass: "reserve-egress"},
		{Dev: "lxc1234", DefaultClass: "reserve-ingress"},
	}, trees)
}

func TestParseLaneTrees_EmptyOutputIsAnError(t *testing.T) {
	_, err := parseLaneTrees([]byte("  \n"))
	require.Error(t, err, "empty output must not read as 'no lane trees'")
}

func TestParseLaneTrees_UnknownDefaultIsEmpty(t *testing.T) {
	trees, err := parseLaneTrees([]byte(`[
		{"kind":"htb","handle":"1:","dev":"eth1","root":true,"options":{"default":"0x99"}},
		{"kind":"fq_codel","handle":"140:","dev":"eth1","parent":"1:40"}
	]`))
	require.NoError(t, err)
	assert.Equal(t, []LaneTree{{Dev: "eth1"}}, trees)
}

func TestParseLaneTrees_ForeignTreeIsNotWeavers(t *testing.T) {
	trees, err := parseLaneTrees([]byte(`[
		{"kind":"htb","handle":"1:","dev":"eth1","root":true,"options":{"default":"0x30"}},
		{"kind":"fq_codel","handle":"8002:","dev":"eth1","parent":"1:30"},
		{"kind":"htb","handle":"1:","dev":"eth2","root":true,"options":{"default":"0x10"}},
		{"kind":"sfq","handle":"110:","dev":"eth2","parent":"1:10"},
		{"kind":"htb","handle":"1:","dev":"eth3","root":true,"options":{"default":"0x30"}},
		{"kind":"fq_codel","handle":"130:","dev":"eth4","parent":"1:30"}
	]`))
	require.NoError(t, err)
	assert.Empty(t, trees, "a tree is weaver's only with a weaver leaf qdisc on the same device")
}

func TestParseFilters_DescribesEachFilterOnce(t *testing.T) {
	// tc prints a header entry and one per handle for the same filter.
	out := []byte(`[
		{"parent":"1:","protocol":"ip","pref":49152,"kind":"u32","chain":0},
		{"parent":"1:","protocol":"ip","pref":49152,"kind":"u32","chain":0,"options":{"fh":"800:"}},
		{"parent":"1:","protocol":"all","pref":1,"kind":"fw","chain":0}
	]`)

	descs, err := parseFilters(out, "1:")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"parent 1: pref 49152 protocol ip kind u32",
		"parent 1: pref 1 protocol all kind fw",
	}, descs)
}

func TestParseFilters_NoneIsEmpty(t *testing.T) {
	for _, out := range []string{"", "[]"} {
		descs, err := parseFilters([]byte(out), "1:1")
		require.NoError(t, err)
		assert.Empty(t, descs)
	}
	_, err := parseFilters([]byte("garbage"), "1:")
	require.Error(t, err)
}

// The testdata files are `tc -s -j class show` captured on weaver's lane tree
// with traffic queued in 1:30, so the leaf qdisc also dumps per-flow child
// classes. iproute2 6.1.0 ignores -j for classes and prints text; 6.15.0
// prints JSON. Both must read as the same HTB counters.
func TestParseClassStats_ReadsTextAndJSONAlike(t *testing.T) {
	want := map[string]ClassStat{
		"1:1":  {ClassID: "1:1", Bytes: 30038, Packets: 39},
		"1:10": {ClassID: "1:10", Bytes: 17714, Packets: 17},
		"1:20": {ClassID: "1:20", Bytes: 5778, Packets: 9},
		"1:30": {ClassID: "1:30", Bytes: 6546, Packets: 13, Overlimits: 1},
	}
	for _, file := range []string{"tc-class-iproute2-6.1.0-backlog.txt", "tc-class-iproute2-6.15.0-backlog.json"} {
		t.Run(file, func(t *testing.T) {
			stats, err := parseClassStats(readTestdata(t, file), "v0")
			require.NoError(t, err)
			assert.Equal(t, want, stats)
		})
	}
}

func TestParseClassStats_QuietTreeReadsTheSameInBothForms(t *testing.T) {
	text, err := parseClassStats(readTestdata(t, "tc-class-iproute2-6.1.0.txt"), "v0")
	require.NoError(t, err)
	jsonForm, err := parseClassStats(readTestdata(t, "tc-class-iproute2-6.15.0.json"), "v0")
	require.NoError(t, err)

	assert.Len(t, text, 4)
	assert.Equal(t, text, jsonForm)
}

func TestParseClassStats_NoClassesIsEmpty(t *testing.T) {
	// iproute2 6.1.0 prints nothing for a device without classes, 6.15.0 prints [].
	for _, out := range []string{"", "[]\n", " \n"} {
		stats, err := parseClassStats([]byte(out), "v0")
		require.NoError(t, err, "%q", out)
		assert.Equal(t, map[string]ClassStat{}, stats, "%q", out)
	}
}

func TestParseClassStats_ReadsOnlyTheHTBCountersLine(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want ClassStat
	}{
		"a child class's drops stay with the child": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 8Kbit ceil 8Kbit burst 1601b cburst 1601b \n" +
				" Sent 6546 bytes 13 pkt (dropped 0, overlimits 1 requeues 0) \n" +
				"class fq_codel 130:2 parent 130: \n" +
				" (dropped 7, overlimits 9 requeues 0) \n" +
				"  deficit 1514 count 0 lastcount 0 ldelay 3us\n",
			want: ClassStat{ClassID: "1:30", Bytes: 6546, Packets: 13, Overlimits: 1},
		},
		"an offload counters line is not the class total": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 1Gbit ceil 10Gbit \n" +
				" Sent 100 bytes 2 pkt (dropped 0, overlimits 0 requeues 0) \n" +
				" Sent software 100 bytes 2 pkt\n" +
				" Sent hardware 5 bytes 1 pkt\n",
			want: ClassStat{ClassID: "1:30", Bytes: 100, Packets: 2},
		},
		"byte counts past 32 bits": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 1Gbit ceil 10Gbit \n" +
				" Sent 9606720176 bytes 6553600 pkt (dropped 3, overlimits 4 requeues 0) \n",
			want: ClassStat{ClassID: "1:30", Bytes: 9606720176, Packets: 6553600, Drops: 3, Overlimits: 4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			stats, err := parseClassStats([]byte(tc.out), "v0")
			require.NoError(t, err)
			assert.Equal(t, map[string]ClassStat{"1:30": tc.want}, stats)
		})
	}
}

// Output that cannot be read must fail, never read as zero counters: a lane
// reading zero under rising rule counters is judged broken.
func TestParseClassStats_RefusesWhatItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		says []string // what the error must name, beyond the device
	}{
		"htb class without a counters line": {
			out: "class htb 1:10 parent 1:1 leaf 110: prio 1 rate 6Gbit ceil 10Gbit \n" +
				" backlog 0b 0p requeues 0\n",
			says: []string{"1:10", `"backlog 0b 0p requeues 0"`},
		},
		"htb class whose only counters line belongs to a child": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 8Kbit \n" +
				"class sfq 130:15 parent 130: \n" +
				" (dropped 0, overlimits 0 requeues 0) \n",
			says: []string{"1:30", `"class sfq 130:15 parent 130:"`},
		},
		"counters line in a shape this parser does not read": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 1Gbit \n" +
				" Sent 100 bytes 2 pkts (drops 0)\n",
			says: []string{"1:30", `"Sent 100 bytes 2 pkts (drops 0)"`},
		},
		"counter past 64 bits": {
			out: "class htb 1:30 parent 1:1 leaf 130: prio 3 rate 1Gbit \n" +
				" Sent 99999999999999999999 bytes 1 pkt (dropped 0, overlimits 0 requeues 0) \n",
			says: []string{"1:30"},
		},
		"text without a class line": {
			out:  "Error: something tc printed instead\n",
			says: []string{`"Error: something tc printed instead"`},
		},
		"truncated JSON":                {out: `[{"class":"htb","handle":"1:1","stats":{"bytes":1`},
		"JSON htb class without stats":  {out: `[{"class":"htb","handle":"1:1","root":true,"rate":1250000000}]`, says: []string{"1:1"}},
		"JSON htb class without handle": {out: `[{"class":"htb","stats":{"bytes":1,"packets":1,"drops":0,"overlimits":0}}]`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseClassStats([]byte(tc.out), "v0")
			require.Error(t, err)
			for _, want := range append([]string{"v0"}, tc.says...) {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "without -s", "the runner always passes -s")
		})
	}
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

func TestClassNameForID(t *testing.T) {
	name, ok := ClassNameForID("1:40")
	assert.True(t, ok)
	assert.Equal(t, "partner", name)
	for _, id := range []string{TrunkClassID, "2:40", "1:99", ""} {
		_, ok := ClassNameForID(id)
		assert.False(t, ok, id)
	}
}
