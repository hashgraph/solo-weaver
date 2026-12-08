// SPDX-License-Identifier: Apache-2.0

package bll

import (
	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/drift"
)

// addDriftAdvice appends, after the out-of-band warnings, the lines naming the
// commands that repair them, from each managed component that has advice.
func addDriftAdvice(report *automa.Report, managed []Component, changes []drift.Change) {
	if len(changes) == 0 {
		return
	}
	var lines []string
	for _, c := range managed {
		if c.advise != nil {
			lines = append(lines, c.advise(changes)...)
		}
	}
	addWarnings(report, lines)
}
