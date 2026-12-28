// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

const ciliumRequirementsHeading = "Kubernetes Version"

// parseCiliumRequirements reads the tested Kubernetes minors from Cilium's
// Documentation/network/kubernetes/requirements.rst: the bullet list under the
// "Kubernetes Version" heading. The list must be one run of MAJOR.MINOR
// bullets, ascending with no gap, since a range cannot record a hole.
func parseCiliumRequirements(raw []byte) (software.KubernetesRange, error) {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	start := -1
	for i := 0; i+1 < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != ciliumRequirementsHeading || !isAdornment(lines[i+1]) {
			continue
		}
		if start >= 0 {
			return software.KubernetesRange{}, errorx.IllegalFormat.New("line %d: a second %q heading", i+1, ciliumRequirementsHeading)
		}
		start = i + 2
	}
	if start < 0 {
		return software.KubernetesRange{}, errorx.IllegalFormat.New("no %q heading", ciliumRequirementsHeading)
	}

	var minors []string
	ended := false
	for i := start; i < len(lines) && !isAdornment(lines[i]); i++ {
		item, ok := strings.CutPrefix(strings.TrimLeft(lines[i], " "), "* ")
		if !ok {
			ended = len(minors) > 0
			continue
		}
		if ended {
			return software.KubernetesRange{}, errorx.IllegalFormat.New("line %d: a second bullet list under %q", i+1, ciliumRequirementsHeading)
		}
		item = strings.TrimSpace(item)
		if _, _, err := parseMinor(item); err != nil {
			return software.KubernetesRange{}, errorx.IllegalFormat.Wrap(err, "line %d", i+1)
		}
		if n := len(minors); n > 0 {
			want, err := nextMinor(minors[n-1])
			if err != nil {
				return software.KubernetesRange{}, errorx.IllegalFormat.Wrap(err, "line %d", i)
			}
			if item != want {
				return software.KubernetesRange{}, errorx.IllegalFormat.New("line %d: %s follows %s; the list must go up one minor at a time", i+1, item, minors[n-1])
			}
		}
		minors = append(minors, item)
	}
	if len(minors) == 0 {
		return software.KubernetesRange{}, errorx.IllegalFormat.New("no Kubernetes minors listed under %q", ciliumRequirementsHeading)
	}
	return software.KubernetesRange{Min: minors[0], Max: minors[len(minors)-1]}, nil
}

// isAdornment reports a reStructuredText section adornment: one punctuation
// character repeated, at least three times, from the first column.
func isAdornment(line string) bool {
	line = strings.TrimRight(line, " ")
	if len(line) < 3 || !strings.ContainsRune("=-~^*+#\"'`:.", rune(line[0])) {
		return false
	}
	return strings.Count(line, line[:1]) == len(line)
}
