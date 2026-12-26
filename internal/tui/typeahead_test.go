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

// runInOrder runs cmd and every command its messages lead to, in order.
func runInOrder(m Model, cmd tea.Cmd) Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	// tea.Sequence returns an unexported slice of commands.
	if cmds := reflect.ValueOf(msg); cmds.Kind() == reflect.Slice && cmds.Type().Elem() == reflect.TypeFor[tea.Cmd]() {
		for i := range cmds.Len() {
			m = runInOrder(m, cmds.Index(i).Interface().(tea.Cmd))
		}
		return m
	}
	m, next := updateModel(m, msg)
	return runInOrder(m, next)
}

// The daemon's answer to a prompt can arrive between any two letters. What is
// typed must do the same thing whenever that is.
func TestKeysTypedWhileAPromptSaves(t *testing.T) {
	press := func(m Model, keys ...tea.KeyPressMsg) Model {
		for _, key := range keys {
			var cmd tea.Cmd
			m, cmd = updateModel(m, key)
			m = runInOrder(m, cmd)
		}
		return m
	}
	text := func(s string) (keys []tea.KeyPressMsg) {
		for _, r := range s {
			keys = append(keys, keyRune(r))
		}
		return keys
	}
	enter, esc, save := tea.KeyPressMsg{Code: tea.KeyEnter}, tea.KeyPressMsg{Code: tea.KeyEsc}, ctrlKey('o')
	for _, tc := range []struct {
		name   string
		fail   bool
		typed  []tea.KeyPressMsg
		writes []string
	}{
		{name: "comment", typed: append(text("cfixed"), save), writes: []string{"labels", "comments fixed"}},
		{name: "second label", typed: append(text("+x"), enter), writes: []string{"labels", "labels"}},
		{name: "leave and close the next task", typed: append([]tea.KeyPressMsg{esc}, text("jx")...), writes: []string{"labels", "close r002"}},
		{name: "failed save", fail: true, typed: append(text("cfixed"), save), writes: []string{"labels"}},
	} {
		for before := range len(tc.typed) + 1 {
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
			m = resizeModel(m, 100, 30)
			m.list.issues = makeTestIssues(3)
			m.list = m.list.syncSelection(m.list.visibleRows())
			m = m.seedOpenDetail(m.list.issues[0])
			m.view = viewDetail

			m = press(m, text("+bug")...)
			m, answer := updateModel(m, enter)
			require.True(t, m.input.saving)
			m = press(m, tc.typed[:before]...)
			require.Empty(t, writes, "%s: %d keys before the answer", tc.name, before)
			m = runInOrder(m, answer)
			if tc.fail && before == 0 {
				continue // typing goes on in the open prompt, below the error
			}
			m = press(m, tc.typed[before:]...)

			require.Equal(t, tc.writes, writes, "%s: %d keys before the answer", tc.name, before)
			if tc.fail {
				require.Equal(t, inputLabelPrompt, m.input.kind)
				require.Equal(t, "bug", m.input.fieldValue(fieldPrompt))
				require.Contains(t, m.input.err, "label.add failed")
			}
		}
	}
}

// While an upload runs, q alone quits, but a q inside held text is a letter.
func TestQuitKeyInsideTextTypedDuringUpload(t *testing.T) {
	file := path.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0o600))
	m := attachmentModel(t, uploadServer(t, &recorder{}), 2048, true, tuiclient.AuthInfo{})
	m, answer := enterPath(t, m, 'U', file)
	require.True(t, m.input.saving)
	for _, r := range "cquick" {
		m = sendRune(m, r)
	}
	require.Equal(t, modalNone, m.modal)
	m = runInOrder(m, answer)
	require.Equal(t, inputCommentForm, m.input.kind)
	require.Equal(t, "quick", m.input.fieldValue(fieldComment))
}
