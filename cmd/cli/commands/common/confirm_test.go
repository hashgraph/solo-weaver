// SPDX-License-Identifier: Apache-2.0

package common

import (
	"testing"

	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// fakeStdinTerminal makes prompt.StdinIsTerminal answer terminal for the test.
func fakeStdinTerminal(t *testing.T, terminal bool) {
	t.Helper()
	orig := prompt.StdinIsTerminal
	prompt.StdinIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { prompt.StdinIsTerminal = orig })
}

func TestRefuseUnconfirmedJSON(t *testing.T) {
	tests := []struct {
		name     string
		force    bool
		output   string
		terminal bool
		refused  bool
	}{
		{name: "json on a terminal", output: "json", terminal: true, refused: true},
		{name: "json on a terminal with --force", force: true, output: "json", terminal: true},
		{name: "json without a terminal", output: "json"},
		{name: "json without a terminal with --force", force: true, output: "json"},
		{name: "text on a terminal", output: "text", terminal: true},
		{name: "text on a terminal with --force", force: true, output: "text", terminal: true},
		{name: "text without a terminal", output: "text"},
		{name: "text without a terminal with --force", force: true, output: "text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origOutput := OutputFormat
			t.Cleanup(func() { OutputFormat = origOutput })
			OutputFormat = tt.output
			fakeStdinTerminal(t, tt.terminal)

			err := refuseUnconfirmedJSON(tt.force)

			assert.Equal(t, tt.refused, err != nil, "err: %v", err)
		})
	}
}

// The refusal ignores ui.NonInteractive: root sets it for every JSON run, and an
// explicit --non-interactive does not stand in for --force.
func TestRefuseUnconfirmedJSON_IgnoresNonInteractive(t *testing.T) {
	origOutput, origNI := OutputFormat, ui.NonInteractive
	t.Cleanup(func() { OutputFormat, ui.NonInteractive = origOutput, origNI })
	OutputFormat, ui.NonInteractive = "json", true
	fakeStdinTerminal(t, true)

	assert.Error(t, refuseUnconfirmedJSON(false))
}

func TestRefuseUnconfirmedJSON_ErrorNamesForce(t *testing.T) {
	origOutput := OutputFormat
	t.Cleanup(func() { OutputFormat = origOutput })
	OutputFormat = "json"
	fakeStdinTerminal(t, true)

	err := refuseUnconfirmedJSON(false)

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.RejectedOperation), "type")
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "reason")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Pass --force to go on without the question."}, hints, "hint")
}

// A refused run is not asked; any other run asks exactly when prompt.ShouldPrompt says so.
func TestShouldConfirm(t *testing.T) {
	tests := []struct {
		name     string
		force    bool
		output   string
		terminal bool
		refused  bool
	}{
		{name: "json on a terminal", output: "json", terminal: true, refused: true},
		{name: "json on a terminal with --force", force: true, output: "json", terminal: true},
		{name: "json without a terminal", output: "json"},
		{name: "text on a terminal", output: "text", terminal: true},
		{name: "text on a terminal with --force", force: true, output: "text", terminal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origOutput := OutputFormat
			t.Cleanup(func() { OutputFormat = origOutput })
			OutputFormat = tt.output
			fakeStdinTerminal(t, tt.terminal)

			ask, err := ShouldConfirm(tt.force)

			if tt.refused {
				require.Error(t, err)
				assert.False(t, ask, "a refused run is not asked")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, prompt.ShouldPrompt(tt.force), ask)
		})
	}
}
