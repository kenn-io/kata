package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"
)

// replayHeldMsg asks Update to use the next held key.
type replayHeldMsg struct{}

func replayHeld() tea.Msg { return replayHeldMsg{} }

// holdsKeys reports whether keys pressed during a save wait for the answer.
// Pressing Enter ends these short inputs, so what follows is meant for the
// page. A long form still shows its text while it saves, so typing there may
// be more of that text.
func (k inputKind) holdsKeys() bool {
	return k.isPanelPrompt() || k == inputDatesForm || k == inputRecurrenceForm
}

// holdInput keeps a key or paste that arrives before the page it is meant for
// is ready: while a short input saves, or while earlier held keys are in use.
// Dropping it would leave the letters after it to run as commands.
func (m Model) holdInput(msg tea.Msg) (Model, bool) {
	if m.input.failedMidTyping && !m.input.saving {
		return m.ignoreMidTyping(msg)
	}
	replaying := len(m.heldInput) > 0
	if !replaying && (!m.input.saving || !m.input.kind.holdsKeys() || m.modal != modalNone) {
		return m, false
	}
	switch msg := msg.(type) {
	case tea.MouseMsg:
		// A click must not move the selection under a held key.
		return m, true
	case tea.PasteMsg:
	case tea.KeyPressMsg:
		if replaying {
			if msg.String() == "ctrl+c" {
				m.heldInput = nil
				return m, false
			}
		} else if m.savingInputHandles(msg) {
			return m, false
		}
	default:
		return m, false
	}
	if replaying {
		m.heldInput = append(slices.Clip(m.heldInput), msg)
	} else {
		m.input.held = append(slices.Clip(m.input.held), msg)
	}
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

// savingInputHandles reports whether a saving input answers the key itself:
// Esc leaves a form or stops a transfer, and a transfer can be quit.
func (m Model) savingInputHandles(msg tea.KeyPressMsg) bool {
	if !isAttachmentPrompt(m.input.kind) {
		return msg.String() == "esc" && m.input.kind.isCenteredForm()
	}
	switch msg.String() {
	case "esc", "ctrl+c":
		return true
	}
	// After other keys, the quit key is a letter in what the user types.
	return m.keymap.Quit.matches(msg) && len(m.input.held) == 0
}

// dropHeldKeys discards the held keys after a failed save. The input stays open
// with the error, and they were not meant for it.
func (m Model) dropHeldKeys() Model {
	m.input.failedMidTyping = len(m.input.held)+len(m.heldInput) > 0
	m.input.held, m.heldInput = nil, nil
	return m
}

// releaseHeldKeys hands the keys a finished save held to the page, ahead of
// any typed after them. Input that is already in use continues by itself.
func (m Model) releaseHeldKeys(held []tea.Msg) (Model, tea.Cmd) {
	if len(held) == 0 {
		return m, nil
	}
	inUse := len(m.heldInput) > 0
	m.heldInput = slices.Concat(held, m.heldInput)
	if inUse {
		return m, nil
	}
	return m, replayHeld
}

// useHeldKey sends the oldest held key through Update as if it was pressed
// now. A key that opened no input may act through its command, such as Esc
// leaving the page, so the next key waits until that command is done.
func (m Model) useHeldKey() (tea.Model, tea.Cmd) {
	if len(m.heldInput) == 0 {
		return m, nil
	}
	key, rest := m.heldInput[0], m.heldInput[1:]
	m.heldInput = nil
	next, cmd := m.Update(key)
	if len(rest) == 0 {
		return next, cmd
	}
	m = next.(Model)
	m.heldInput = rest
	if m.input.kind == inputNone {
		return m, tea.Sequence(cmd, replayHeld)
	}
	return m, tea.Batch(cmd, replayHeld)
}
