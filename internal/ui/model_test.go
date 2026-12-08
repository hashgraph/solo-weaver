// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"io"
	"testing"
	"time"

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
