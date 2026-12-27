package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"
)

// holdsKeys reports whether keys pressed during a save wait for the answer.
// Pressing Enter ends these short inputs, so what follows is meant for the
// page. A long form still shows its text while it saves, so typing there may
// be more of that text.
func (k inputKind) holdsKeys() bool {
	return k.isPanelPrompt() || k == inputDatesForm || k == inputRecurrenceForm
}

// holdInput keeps a key or paste that arrives while a short input saves.
// Dropping it would leave the letters after it to run as commands.
func (m Model) holdInput(msg tea.Msg) (Model, bool) {
	if m.input.failedMidTyping && !m.input.saving {
		return m.ignoreMidTyping(msg)
	}
	if !m.input.saving || !m.input.kind.holdsKeys() || m.modal != modalNone {
		return m, false
	}
	switch msg := msg.(type) {
	case tea.PasteMsg:
	case tea.KeyPressMsg:
		if isAttachmentPrompt(m.input.kind) {
			switch {
			case msg.String() == "esc":
				m.input.held = nil // what follows is meant for the page
				return m, false
			case msg.String() == "ctrl+c", m.keymap.Quit.matches(msg) && len(m.input.held) == 0:
				// After other keys, the quit key is a letter in a text.
				return m, false
			}
		}
	default:
		return m, false
	}
	m.input.held = append(slices.Clip(m.input.held), msg)
	return m, true
}

// ignoreMidTyping drops the rest of a text whose beginning was dropped by a
// failed save, so it neither changes the input nor hides the error. The first
// key that is not text, such as Enter, Esc or Backspace, ends this.
func (m Model) ignoreMidTyping(msg tea.Msg) (Model, bool) {
	switch msg := msg.(type) {
	case tea.PasteMsg:
		return m, true
	case tea.KeyPressMsg:
		save := msg.String() == "ctrl+o" || msg.String() == "ctrl+s"
		if msg.Text != "" || save && m.input.kind.isPanelPrompt() {
			return m, true
		}
		m.input.failedMidTyping = false
	}
	return m, false
}

// replayHeld uses the held keys as if they were typed now, all in one update,
// so no key typed later can overtake them and none waits for a command.
func (m Model) replayHeld(held []tea.Msg, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	for _, msg := range held {
		m.replaying = true
		next, more := m.Update(msg)
		m, cmd = next.(Model), tea.Batch(cmd, more)
	}
	m.replaying = false
	return m, cmd
}

func sendMsg(msg tea.Msg) tea.Cmd { return func() tea.Msg { return msg } }

// openAtOnce acts on the prompt or task a held list or detail key opens or
// leaves, in place of cmd. Its message would arrive after the next held key.
func (m Model) openAtOnce(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	msg := m.list.opens
	if msg == nil {
		msg = m.detail.opens
	}
	m.list.opens, m.detail.opens = nil, nil
	if msg == nil || !m.replaying {
		return m, cmd
	}
	return m.update(stampConnGen(msg, m.connGen))
}
