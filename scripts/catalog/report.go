// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
)

// report is what a bump prints: what it changed, what it checked, the problems
// left and, last, the steps left for a person. Producers add lines in a fixed
// order, so the same inputs print the same report.
type report struct {
	title    string
	changed  []string
	sections []reportSection
	findings []finding
	notes    []string
	steps    []string
}

type reportSection struct {
	title string
	lines []string
}

func (r *report) section(title string, lines ...string) {
	r.sections = append(r.sections, reportSection{title: title, lines: lines})
}

func (r report) print(out io.Writer) {
	fmt.Fprintln(out, r.title)
	if len(r.changed) == 0 {
		fmt.Fprintln(out, "No change.")
	} else {
		printList(out, "Changed:", r.changed)
	}
	for _, s := range r.sections {
		printList(out, s.title+":", s.lines)
	}
	if len(r.findings) > 0 {
		lines := make([]string, 0, len(r.findings))
		for _, f := range r.findings {
			lines = append(lines, f.String())
		}
		printList(out, "Problems:", lines)
	}
	printList(out, "Notes:", r.notes)
	if len(r.steps) > 0 {
		fmt.Fprintln(out, "Steps left for a person:")
		for i, s := range r.steps {
			fmt.Fprintf(out, "  %d. %s\n", i+1, s)
		}
	}
}

func printList(out io.Writer, title string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(out, title)
	for _, l := range lines {
		fmt.Fprintln(out, "  "+l)
	}
}
