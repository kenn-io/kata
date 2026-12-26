package tui

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"path"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// runCmds runs cmd and every command its messages lead to. A sequence keeps its
// order. The commands of a batch may finish in any order; last reverses it.
func runCmds(m Model, cmd tea.Cmd, last bool) Model {
	return (&cmdRunner{last: last}).run(m, cmd)
}

// cmdRunner is runCmds with one key pressed after that many messages.
type cmdRunner struct {
	last  bool
	key   tea.KeyPressMsg
	after int
}

func (r *cmdRunner) run(m Model, cmd tea.Cmd) Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	cmds := reflect.ValueOf(msg)
	// tea.Sequence returns an unexported slice of commands.
	if cmds.Kind() == reflect.Slice && cmds.Type().Elem() == reflect.TypeFor[tea.Cmd]() {
		_, batch := msg.(tea.BatchMsg)
		for i := range cmds.Len() {
			if batch && r.last {
				i = cmds.Len() - 1 - i
			}
			m = r.run(m, cmds.Index(i).Interface().(tea.Cmd))
		}
		return m
	}
	m, next := updateModel(m, msg)
	if r.after--; r.after == 0 {
		var more tea.Cmd
		m, more = updateModel(m, r.key)
		next = tea.Batch(next, more)
	}
	return r.run(m, next)
}

// The daemon's answer to a save can arrive between any two keys, and one more
// key can arrive before the page has acted on it. What is typed must do the
// same thing whenever that is.
func TestKeysTypedDuringASave(t *testing.T) {
	text := func(s string) (keys []tea.KeyPressMsg) {
		for _, r := range s {
			keys = append(keys, keyRune(r))
		}
		return keys
	}
	enter, esc, save := tea.KeyPressMsg{Code: tea.KeyEnter}, tea.KeyPressMsg{Code: tea.KeyEsc}, ctrlKey('o')
	leave := append([]tea.KeyPressMsg{esc}, text("jx")...)
	for _, tc := range []struct {
		name   string
		dates  bool
		fail   bool
		typed  []tea.KeyPressMsg
		writes []string
	}{
		{name: "comment", typed: append(text("cfixed"), save), writes: []string{"labels", "comments fixed"}},
		{name: "second label", typed: append(text("+x"), enter), writes: []string{"labels", "labels"}},
		{name: "leave and close the next task", typed: leave, writes: []string{"labels", "close r002"}},
		{name: "leave after dates", dates: true, typed: leave, writes: []string{"metadata", "close r002"}},
		{name: "failed save", fail: true, typed: append(text("cfixed"), save), writes: []string{"labels"}},
	} {
		check := func(before, early int, last bool) {
			var writes []string
			m := newTestModel()
			m.api = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				var body struct {
					Body string `json:"body"`
				}
				_ = json.UnmarshalRead(r.Body, &body)
				write := strings.TrimSpace(path.Base(r.URL.Path) + " " + body.Body)
				if write == "close" {
					write += " " + path.Base(strings.TrimSuffix(r.URL.Path, "/actions/close"))
				}
				writes = append(writes, write)
				if tc.fail {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				respondJSON(t, w, map[string]any{"changed": true})
			})
			press := func(m Model, keys ...tea.KeyPressMsg) Model {
				for _, key := range keys {
					var cmd tea.Cmd
					m, cmd = updateModel(m, key)
					m = runCmds(m, cmd, last)
				}
				return m
			}
			m = resizeModel(m, 100, 30)
			m.list.issues = makeTestIssues(3)
			m.list = m.list.syncSelection(m.list.visibleRows())
			m = m.seedOpenDetail(m.list.issues[0])
			m.view = viewDetail

			commit := enter
			if tc.dates {
				m, commit = press(m, text("d+3d")...), save
			} else {
				m = press(m, text("+bug")...)
			}
			m, request := updateModel(m, commit)
			require.True(t, m.input.saving, m.input.err)
			m = press(m, tc.typed[:before]...)
			require.Empty(t, writes)
			if tc.fail && before == 0 {
				return // typing goes on in the open prompt, below the error
			}
			rest := tc.typed[before:]
			answer := cmdRunner{last: last}
			if early > 0 && len(rest) > 0 {
				answer.key, answer.after = rest[0], early
			}
			m = answer.run(m, request)
			if early > 0 && answer.after <= 0 && len(rest) > 0 {
				rest = rest[1:]
			}
			m = press(m, rest...)

			require.Equal(t, tc.writes, writes, "%s: %d keys before the answer, early key after %d messages, last=%t", tc.name, before, early, last)
			if tc.fail {
				require.Equal(t, inputLabelPrompt, m.input.kind)
				require.Equal(t, "bug", m.input.fieldValue(fieldPrompt))
				require.Contains(t, m.input.err, "label.add failed")
			}
		}
		for before := range len(tc.typed) + 1 {
			for early := range 4 {
				check(before, early, false)
				check(before, early, true)
			}
		}
	}
}

// While an upload runs, q alone quits, but a q inside held text is a letter.
// Esc stops the upload and drops what was typed before it.
func TestTextTypedDuringUpload(t *testing.T) {
	file := path.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0o600))
	for _, cancel := range []bool{false, true} {
		m := attachmentModel(t, uploadServer(t, &recorder{}), 2048, true, tuiclient.AuthInfo{})
		m, answer := enterPath(t, m, 'U', file)
		require.True(t, m.input.saving)
		if cancel {
			m = sendKey(sendRune(m, 'x'), tea.KeyEsc)
		}
		for _, r := range "cquick" {
			m = sendRune(m, r)
		}
		require.Equal(t, modalNone, m.modal)
		m = runCmds(m, answer, false)
		require.Equal(t, inputCommentForm, m.input.kind)
		require.Equal(t, "quick", m.input.fieldValue(fieldComment))
	}
}
