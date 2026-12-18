// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"io"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctrlC = tea.KeyMsg{Type: tea.KeyCtrlC}

func TestModel_CtrlCQuitsWithoutAnInterrupt(t *testing.T) {
	m, cmd := NewModel().Update(ctrlC)

	require.NotNil(t, cmd)
	assert.Equal(t, tea.QuitMsg{}, cmd())
	assert.True(t, m.(Model).quitting)
}

func TestModel_CtrlCGoesToTheInterrupt(t *testing.T) {
	calls := 0
	m := NewModel().WithInterrupt(func() { calls++ })

	next, cmd := m.Update(ctrlC)

	assert.Equal(t, 0, calls, "the interrupt runs off the event loop")
	require.NotNil(t, cmd)
	assert.Nil(t, cmd(), "the TUI keeps running until the workflow ends")
	assert.Equal(t, 1, calls)
	assert.False(t, next.(Model).quitting)
}

// The log hook sends every log line to the program. An interrupt that logs
// from inside Update would block the event loop for good.
func TestModel_CtrlCInterruptThatLogsDoesNotBlockTheTUI(t *testing.T) {
	var p *tea.Program
	logged := make(chan struct{})
	m := NewModel().WithInterrupt(func() {
		p.Send(StepDetailMsg{Detail: "Interrupted"})
		close(logged)
	})
	p = tea.NewProgram(m, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutSignalHandler())
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()

	p.Send(ctrlC)
	select {
	case <-logged:
	case <-time.After(5 * time.Second):
		p.Kill()
		t.Fatal("the TUI's event loop blocked on the interrupt")
	}
	p.Quit()
	require.NoError(t, <-done)
}

func TestModel_ShowsTheLatestInterrupt(t *testing.T) {
	m := tea.Model(NewModel())
	m, _ = m.Update(InterruptMsg{Level: 2, Text: "stopping now"})
	m, _ = m.Update(InterruptMsg{Level: 1, Text: "finishing the step"}) // arrived late

	view := m.View()
	assert.Contains(t, view, "stopping now")
	assert.NotContains(t, view, "finishing the step")
}

// A command that runs its workflow as one named phase, such as a cluster
// upgrade hop, leaves the phase's name and duration in the final view.
func TestModel_FinishedPhaseStaysInTheFinalView(t *testing.T) {
	orig := VerboseLevel
	t.Cleanup(func() { VerboseLevel = orig })
	VerboseLevel = 0

	var m tea.Model = NewModel()
	for _, msg := range []tea.Msg{
		PhaseStartedMsg{ID: "kubernetes-hop", Name: "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)"},
		StepStartedMsg{ID: "record-state", Name: "Recording state"},
		StepDoneMsg{ID: "record-state", Name: "Recording state", Status: automa.StatusSuccess, Duration: time.Second},
		PhaseDoneMsg{ID: "kubernetes-hop", Status: automa.StatusSuccess, Duration: 527 * time.Second},
		WorkflowDoneMsg{},
	} {
		m, _ = m.Update(msg)
	}

	view := m.View()
	assert.Contains(t, view, "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)")
	assert.Contains(t, view, "(8m47s)")
	assert.NotContains(t, view, "Recording state", "a finished phase folds its steps")
}

func TestModel_RunningPhaseWithoutStepEventsShowsNoBar(t *testing.T) {
	orig := VerboseLevel
	t.Cleanup(func() { VerboseLevel = orig })
	VerboseLevel = 0

	var m tea.Model = NewModel()
	for _, msg := range []tea.Msg{
		PhaseStartedMsg{ID: "kubernetes-hop", Name: "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)"},
		StepDetailMsg{Detail: "Upgrading the control plane"},
	} {
		m, _ = m.Update(msg)
	}

	view := m.View()
	assert.Contains(t, view, "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)")
	assert.Contains(t, view, "Upgrading the control plane")
	assert.NotContains(t, view, "%", "no progress bar before the first step event")
	assert.Contains(t, view, "(0s)")
}

func TestModel_RunningPhaseShowsTheBarOnceAStepHasFinished(t *testing.T) {
	orig := VerboseLevel
	t.Cleanup(func() { VerboseLevel = orig })
	VerboseLevel = 0

	var m tea.Model = NewModel()
	for _, msg := range []tea.Msg{
		PhaseStartedMsg{ID: "kubernetes-hop", Name: "Upgrade kubernetes 1.33.13 -> 1.34.13 (minor)"},
		StepStartedMsg{ID: "nodes-ready", Name: "Checking nodes are ready"},
		StepDoneMsg{ID: "nodes-ready", Name: "Checking nodes are ready", Status: automa.StatusSuccess, Duration: time.Second},
		StepStartedMsg{ID: "cluster-readable", Name: "Reading the cluster"},
	} {
		m, _ = m.Update(msg)
	}

	view := m.View()
	assert.Contains(t, view, "3%")
	assert.Contains(t, view, "Reading the cluster")
}

func TestModel_PhaseEndClearsTheLiveDetail(t *testing.T) {
	orig := VerboseLevel
	t.Cleanup(func() { VerboseLevel = orig })
	VerboseLevel = 0

	for _, end := range []tea.Msg{
		PhaseDoneMsg{ID: "cilium-hop", Status: automa.StatusSuccess, Duration: time.Minute},
		PhaseFailedMsg{ID: "cilium-hop", ErrMsg: "cilium did not become healthy"},
	} {
		var m tea.Model = NewModel()
		for _, msg := range []tea.Msg{
			PhaseStartedMsg{ID: "cilium-hop", Name: "Upgrade cilium 1.18.1 -> 1.18.16 (patch)"},
			StepDetailMsg{Detail: "waiting for Cilium to be healthy (12s of 5m0s)"},
			end,
		} {
			m, _ = m.Update(msg)
		}
		assert.NotContains(t, m.View(), "waiting for Cilium", "after %T", end)
	}
}
