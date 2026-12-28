// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/semver"
)

// pkg/semver accepts "", "1.16", "219" and "v0.16.1" and strips every leading
// "v", so it orders versions here but does not validate them.
var (
	strictVersionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	strictMinorRE   = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
)

// strictVersion parses v, which must be exactly MAJOR.MINOR.PATCH.
func strictVersion(v string) (semver.Semver, error) {
	if !strictVersionRE.MatchString(v) {
		return semver.Semver{}, errorx.IllegalFormat.New("version %q is not MAJOR.MINOR.PATCH", v)
	}
	return semver.NewSemver(v)
}

// minorOf returns the MAJOR.MINOR of a strict version.
func minorOf(v string) (string, error) {
	if _, err := strictVersion(v); err != nil {
		return "", err
	}
	return v[:strings.LastIndex(v, ".")], nil
}

// parseMinor splits a MAJOR.MINOR string.
func parseMinor(m string) (major, minor uint64, err error) {
	parts := strictMinorRE.FindStringSubmatch(m)
	if parts == nil {
		return 0, 0, errorx.IllegalArgument.New("minor %q is not MAJOR.MINOR, e.g. 1.37", m)
	}
	major, err = strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0, 0, errorx.IllegalArgument.Wrap(err, "minor %q", m)
	}
	minor, err = strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return 0, 0, errorx.IllegalArgument.Wrap(err, "minor %q", m)
	}
	return major, minor, nil
}

// nextMinor returns the minor after m, e.g. 1.37 after 1.36.
func nextMinor(m string) (string, error) {
	major, minor, err := parseMinor(m)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%d", major, minor+1), nil
}

// compareVersions orders two strict versions: -1, 0 or 1.
func compareVersions(a, b string) (int, error) {
	va, err := strictVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := strictVersion(b)
	if err != nil {
		return 0, err
	}
	switch {
	case va.LessThan(vb):
		return -1, nil
	case va.GreaterThan(vb):
		return 1, nil
	}
	return 0, nil
}

// parseLatestPatch reads an upstream "latest patch" file such as
// dl.k8s.io/release/stable-1.37.txt: one line "v1.37.4". It returns the
// version without the "v", and rejects a pre-release or another minor.
func parseLatestPatch(raw []byte, minor string) (string, error) {
	text := strings.TrimSpace(string(raw))
	v, ok := strings.CutPrefix(text, "v")
	if !ok {
		return "", errorx.IllegalFormat.New("latest patch %q does not start with v", truncate(text))
	}
	got, err := minorOf(v)
	if err != nil {
		return "", errorx.IllegalFormat.Wrap(err, "latest patch %q", truncate(text))
	}
	if got != minor {
		return "", errorx.IllegalFormat.New("latest patch %s is not on minor %s", v, minor)
	}
	return v, nil
}

// replaceVersion replaces each whole occurrence of old in s with new. An
// occurrence is whole when no digit or dot comes right before it, and no digit
// and no dot plus digit right after: 1.36.5 matches in v1.36.5.tar.gz and 1.36
// in "for 1.36. See", but neither matches in 1.36.50 or 11.36.5.
func replaceVersion(s, old, new string) string {
	if old == "" {
		return s
	}
	var b strings.Builder
	done := 0 // s[:done] is already in b
	for from := 0; ; {
		i := strings.Index(s[from:], old)
		if i < 0 {
			b.WriteString(s[done:])
			return b.String()
		}
		start := from + i
		end := start + len(old)
		if !wholeAt(s, start, end) {
			from = start + 1
			continue
		}
		b.WriteString(s[done:start])
		b.WriteString(new)
		done, from = end, end
	}
}

func wholeAt(s string, start, end int) bool {
	if start > 0 && (isDigit(s[start-1]) || s[start-1] == '.') {
		return false
	}
	if end < len(s) && isDigit(s[end]) {
		return false
	}
	if end+1 < len(s) && s[end] == '.' && isDigit(s[end+1]) {
		return false
	}
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func truncate(s string) string {
	const max = 40
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
