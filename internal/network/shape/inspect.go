// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/joomcode/errorx"
)

// TrunkClassID is the class every per-class lane hangs off; its counters are
// the total traffic through a lane tree.
const TrunkClassID = "1:1"

// FilterParents are the only tc filter attach points HTB consults in weaver's
// tree. Cilium's clsact filters live elsewhere and are expected.
var FilterParents = []string{"1:", "1:1"}

// LaneTree is one device carrying weaver's `root handle 1: htb` qdisc.
type LaneTree struct {
	Dev string
	// DefaultClass is the class unstamped traffic lands in, "" if unknown.
	DefaultClass string
}

// ClassNameForID returns the class name for a tc classid such as "1:40".
func ClassNameForID(classID string) (string, bool) {
	minor, ok := strings.CutPrefix(classID, "1:")
	if !ok {
		return "", false
	}
	for name, c := range classInfoMap {
		if c.Minor == minor {
			return name, true
		}
	}
	return "", false
}

// laneQdiscJSON is the subset of `tc -j qdisc show` (all devices) read here.
type laneQdiscJSON struct {
	tcQdiscJSON
	Dev     string `json:"dev"`
	Options struct {
		Default json.RawMessage `json:"default"`
	} `json:"options"`
}

// tcQdiscJSON is the subset of `tc -j qdisc show` output the probe reads.
// iproute2 emits "root": true or "parent", never "root": false.
type tcQdiscJSON struct {
	Kind   string `json:"kind"`
	Handle string `json:"handle"`
	Parent string `json:"parent"`
	Root   *bool  `json:"root"`
}

// isWeaverRoot reports whether this entry is weaver's `root handle 1: htb`
// qdisc, not a foreign hierarchy's child HTB that happens to reuse handle 1:.
func (q tcQdiscJSON) isWeaverRoot() bool {
	if q.Kind != "htb" || strings.TrimSuffix(q.Handle, ":") != "1" {
		return false
	}
	if q.Parent != "" {
		return false
	}
	// A missing "root" is tolerated for iproute2 builds that omit the field.
	return q.Root == nil || *q.Root
}

// isWeaverLeaf reports whether this entry is the fq_codel weaver hangs under
// one of its classes, e.g. `parent 1:30 handle 130:`.
func (q tcQdiscJSON) isWeaverLeaf() bool {
	if q.Kind != "fq_codel" {
		return false
	}
	name, ok := ClassNameForID(q.Parent)
	return ok && strings.TrimSuffix(q.Handle, ":") == classInfoMap[name].Handle
}

// parseLaneTrees returns the devices in `tc -j qdisc show` output that carry
// weaver's lane tree, sorted by name. Handle 1: alone is common, so the device
// must also carry a weaver leaf qdisc.
func parseLaneTrees(out []byte) ([]LaneTree, error) {
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, errorx.ExternalError.New("tc -j qdisc show produced no output")
	}
	var raw []laneQdiscJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to parse tc qdisc JSON")
	}
	hasLeaf := map[string]bool{}
	for _, q := range raw {
		if q.isWeaverLeaf() {
			hasLeaf[q.Dev] = true
		}
	}
	var trees []LaneTree
	for _, q := range raw {
		if q.Dev == "" || !q.isWeaverRoot() || !hasLeaf[q.Dev] {
			continue
		}
		t := LaneTree{Dev: q.Dev}
		if minor, ok := htbDefaultMinor(q.Options.Default); ok {
			t.DefaultClass, _ = ClassNameForID("1:" + minor)
		}
		trees = append(trees, t)
	}
	slices.SortFunc(trees, func(a, b LaneTree) int { return strings.Compare(a.Dev, b.Dev) })
	return trees, nil
}

// htbDefaultMinor decodes HTB's `default` option, which iproute2 prints as a
// hex string ("0x30") or, on older builds, as a number.
func htbDefaultMinor(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		v, err := strconv.ParseUint(s, 0, 32)
		if err != nil {
			return "", false
		}
		return strconv.FormatUint(v, 16), true
	}
	var n uint64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatUint(n, 16), true
	}
	return "", false
}

// tcFilterJSON is the subset of `tc -j filter show` output read here.
type tcFilterJSON struct {
	Kind     string `json:"kind"`
	Protocol string `json:"protocol"`
	Pref     uint32 `json:"pref"`
}

// parseFilters describes every filter in `tc -j filter show ... parent <p>`
// output, one line per (pref, protocol, kind). Empty output means none.
func parseFilters(out []byte, parent string) ([]string, error) {
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var raw []tcFilterJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to parse tc filter JSON for parent %s", parent)
	}
	var descs []string
	for _, f := range raw {
		if f.Kind == "" {
			continue
		}
		d := fmt.Sprintf("parent %s pref %d protocol %s kind %s", parent, f.Pref, f.Protocol, f.Kind)
		if !slices.Contains(descs, d) {
			descs = append(descs, d)
		}
	}
	return descs, nil
}

// tcClassJSON is the subset of one `tc -s -j class show` entry read here.
// iproute2 nests a class's counters under "stats".
type tcClassJSON struct {
	Kind   string `json:"class"`
	Handle string `json:"handle"`
	Stats  *struct {
		Bytes      uint64 `json:"bytes"`
		Packets    uint64 `json:"packets"`
		Drops      uint64 `json:"drops"`
		Overlimits uint64 `json:"overlimits"`
	} `json:"stats"`
}

// tcSentLine is the counters line of a class in tc's text output.
var tcSentLine = regexp.MustCompile(`^\s*Sent (\d+) bytes (\d+) pkt \(dropped (\d+), overlimits (\d+)`)

// parseClassStats reads the HTB class counters from `tc -s -j class show dev
// <dev>`, keyed by handle. iproute2 6.2.0 added JSON to `tc class show`; older
// releases print text even with -j, so the output's first byte picks the form.
// Child classes of the leaf qdiscs carry no HTB counters and are left out.
func parseClassStats(out []byte, dev string) (map[string]ClassStat, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return parseClassStatsJSON(trimmed, dev)
	}
	return parseClassStatsText(out, dev)
}

func parseClassStatsJSON(out []byte, dev string) (map[string]ClassStat, error) {
	var raw []tcClassJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to parse tc class stats JSON for dev %s", dev)
	}
	stats := map[string]ClassStat{}
	for _, c := range raw {
		if c.Kind != "htb" {
			continue
		}
		if c.Handle == "" || c.Stats == nil {
			return nil, errorx.ExternalError.New("tc class %q on dev %s has no handle or no counters", c.Handle, dev)
		}
		stats[c.Handle] = ClassStat{
			ClassID:    c.Handle,
			Bytes:      c.Stats.Bytes,
			Packets:    c.Stats.Packets,
			Drops:      c.Stats.Drops,
			Overlimits: c.Stats.Overlimits,
		}
	}
	return stats, nil
}

// parseClassStatsText reads tc's text form: each class starts at a column-0
// `class <kind> <handle>` line, and its `Sent` line follows. An HTB class
// without one is an error, so a child's line is never taken for its parent's.
func parseClassStatsText(out []byte, dev string) (map[string]ClassStat, error) {
	stats := map[string]ClassStat{}
	sawClass := false
	pending := "" // the HTB class whose counters line is still to come
	next := ""    // the line after pending's header, quoted if no counters line follows
	for line := range strings.Lines(string(out)) {
		if rest, ok := strings.CutPrefix(line, "class "); ok {
			if pending != "" {
				if next == "" {
					next = firstLine([]byte(line))
				}
				return nil, errNoCountersLine(pending, dev, next)
			}
			sawClass = true
			pending, next = "", ""
			if f := strings.Fields(rest); len(f) >= 2 && f[0] == "htb" {
				pending = f[1]
			}
			continue
		}
		if pending != "" && next == "" {
			next = firstLine([]byte(strings.TrimRight(line, "\n")))
		}
		m := tcSentLine.FindStringSubmatch(line)
		if pending == "" || m == nil {
			continue
		}
		s, err := classStatFromSent(pending, m[1:])
		if err != nil {
			return nil, errorx.ExternalError.Wrap(err, "failed to read the counters of tc class %s on dev %s", pending, dev)
		}
		stats[pending] = s
		pending = ""
	}
	if pending != "" {
		return nil, errNoCountersLine(pending, dev, next)
	}
	if !sawClass && len(bytes.TrimSpace(out)) > 0 {
		return nil, errorx.ExternalError.New("tc class show for dev %s printed no class: %q", dev, firstLine(out))
	}
	return stats, nil
}

// classStatFromSent builds a ClassStat from the bytes, packets, dropped and
// overlimits fields of a `Sent` line.
func classStatFromSent(handle string, fields []string) (ClassStat, error) {
	var n [4]uint64
	for i := range n {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return ClassStat{}, err
		}
		n[i] = v
	}
	return ClassStat{ClassID: handle, Bytes: n[0], Packets: n[1], Drops: n[2], Overlimits: n[3]}, nil
}

func errNoCountersLine(handle, dev, next string) error {
	return errorx.ExternalError.New("tc class %s on dev %s has no counters line; next line: %q", handle, dev, next)
}

// firstLine returns the first line of out, cut to 120 bytes, for an error message.
func firstLine(out []byte) string {
	line, _, _ := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
	if len(line) > 120 {
		line = line[:120]
	}
	return string(line)
}
