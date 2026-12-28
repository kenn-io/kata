package tui

import (
	"net/http"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kit/tui/splitlayout"
)

func mouseLeftClick(x, y int) tea.MouseMsg {
	return tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft}
}

func mouseWheelDown() tea.MouseMsg {
	return mouseWheelDownAt(0)
}

func mouseWheelDownAt(x int) tea.MouseMsg {
	return tea.MouseWheelMsg{X: x, Button: tea.MouseWheelDown}
}

func mouseWheelUp() tea.MouseMsg {
	return tea.MouseWheelMsg{Button: tea.MouseWheelUp}
}

func TestViewMouseModeFollowsOption(t *testing.T) {
	without := initialModel(Options{}).View()
	if without.MouseMode != tea.MouseModeNone {
		t.Fatalf("mouse mode without opt-in = %v, want MouseModeNone", without.MouseMode)
	}
	with := initialModel(Options{Mouse: true}).View()
	if with.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("mouse mode with opt-in = %v, want MouseModeCellMotion", with.MouseMode)
	}
	if !with.AltScreen || !without.AltScreen {
		t.Fatal("TUI must always declare the alt screen on its View")
	}
}

func TestMouseDisabledIgnoresMouseMsg(t *testing.T) {
	m := resizeModel(newTestModel(), 120, 30)
	m.list.issues = makeTestIssues(3)
	m.list.cursor = 0

	nm, cmd := updateModel(m, mouseLeftClick(4, 6))
	if cmd != nil {
		t.Fatalf("disabled mouse returned cmd %T, want nil", cmd())
	}
	if nm.list.cursor != 0 {
		t.Fatalf("disabled mouse moved cursor to %d, want 0", nm.list.cursor)
	}
}

func TestMouseClickSelectsIssueListRow(t *testing.T) {
	m := resizeModel(newTestModel(), 120, 30)
	m.opts.Mouse = true
	m.list.issues = makeTestIssues(5)

	nm, cmd := updateModel(m, mouseLeftClick(4, 6)) // stacked list row 3: title, stats, header, rule, row0...
	if cmd != nil {
		t.Fatalf("single click returned cmd %T, want nil", cmd())
	}
	if nm.list.cursor != 2 || nm.list.selectedUID != "01TEST-r003" {
		t.Fatalf("cursor=%d selected=%q, want cursor=2 selected r003", nm.list.cursor, nm.list.selectedUID)
	}
}

func TestMouseSplitClickFirstIssueRowSelectsFirstVisibleRow(t *testing.T) {
	m := resizeModel(newTestModel(), 160, 30)
	m.opts.Mouse = true
	m.layout = splitlayout.Split
	m.list.issues = makeTestIssues(5)
	m.list.cursor = 0

	nm, _ := updateModel(m, mouseLeftClick(4, 4)) // title, pane border, table header, rule, first row
	if nm.list.cursor != 0 || nm.list.selectedUID != "01TEST-r001" {
		t.Fatalf("cursor=%d selected=%q, want first visible issue", nm.list.cursor, nm.list.selectedUID)
	}
}

func TestMouseFullScreenHelpIgnoresSplitPaneMouse(t *testing.T) {
	m := resizeModel(newTestModel(), 160, 30)
	m.opts.Mouse = true
	m.layout = splitlayout.Split
	m.view = viewHelp
	m.list.issues = makeTestIssues(5)
	m.list.cursor = 0

	nm, _ := updateModel(m, mouseWheelDownAt(4))
	if nm.list.cursor != 0 {
		t.Fatalf("help-view mouse wheel moved list cursor to %d, want no-op", nm.list.cursor)
	}
}

func TestMouseWheelScrollsIssueDetail(t *testing.T) {
	m := setupDetailScenario(t, 120, 30, "line\nline\nline\nline\nline\nline\nline\nline\nline\nline\nline\nline\nline\nline\nline\nTAIL")
	m.opts.Mouse = true
	m.detail.scroll = 0

	nm, _ := updateModel(m, mouseWheelDown())
	if nm.detail.scroll == 0 {
		t.Fatal("wheel down did not scroll detail body")
	}
	nm, _ = updateModel(nm, mouseWheelUp())
	if nm.detail.scroll != 0 {
		t.Fatalf("wheel up scroll=%d, want 0", nm.detail.scroll)
	}
}

func TestMouseClickSelectsProjectsRow(t *testing.T) {
	m := setupProjectsView(
		mockProject{ID: 1, Name: "alpha", Ident: "github.com/acme/alpha"},
		mockProject{ID: 2, Name: "beta", Ident: "github.com/acme/beta"},
	)
	m.opts.Mouse = true

	nm, cmd := updateModel(m, mouseLeftClick(2, 5)) // projects row after title/count/blank/header
	if cmd != nil {
		t.Fatalf("single click returned cmd %T, want nil", cmd())
	}
	if nm.projectsCursor != 1 {
		t.Fatalf("projectsCursor=%d, want first concrete project row", nm.projectsCursor)
	}
}

func TestMousePersistentSearch(t *testing.T) {
	for _, size := range [][2]int{{80, 2}, {80, 3}, {80, 4}, {80, 9}, {80, 40}, {160, 40}} {
		m := resizeModel(newTestModel(), size[0], size[1])
		m.opts.Mouse = true
		m.list.issues = makeTestIssues(5)
		m.list.cursor = 2
		m.list = m.list.syncSelection(m.list.visibleRows())
		original := m.list.selectedUID
		row := 1
		if m.layout == splitlayout.Split {
			row = 2
		}
		m, _ = updateModel(m, mouseLeftClick(0, row))
		if m.input.kind != inputSearchBar {
			t.Fatalf("%v: click did not open search", size)
		}
		m = sendRune(m, 'r')
		m = sendKey(m, tea.KeyDown)
		m, _ = updateModel(m, mouseLeftClick(4, row))
		if m.input.searchFocus != searchFocusQuery {
			t.Fatal("click did not refocus query")
		}
		m = sendKey(m, tea.KeyEscape)
		if m.list.selectedUID != original || m.list.filter.Search != "" || m.input.kind != inputNone {
			t.Fatalf("click recaptured search snapshot: selected=%s filter=%q", m.list.selectedUID, m.list.filter.Search)
		}
	}
}

func TestMouseSearchHitTargetsFollowRenderedHeaders(t *testing.T) {
	t.Run("healthy cron search row", func(t *testing.T) {
		m := resizeModel(newTestModel(), 120, 30)
		m.opts.Mouse = true
		m.view = viewCron
		m.cron.tab = cronJobs

		next, _ := updateModel(m, mouseLeftClick(0, 1))
		require.True(t, next.cron.filtering, "cron search is rendered on row 1 without a connection banner")
	})

	t.Run("issue search below connection attention row", func(t *testing.T) {
		m := resizeModel(newTestModel(), 120, 30)
		m.opts.Mouse = true
		m.layout = splitlayout.Stacked
		m.authCapabilitiesRequired = true
		m.authCapabilitiesReady = false
		require.Equal(t, 1, m.connectionHeaderRows())

		next, _ := updateModel(m, mouseLeftClick(0, 2))
		require.Equal(t, inputSearchBar, next.input.kind, "connection attention row shifts issue search down one row")
	})
}

func TestMouseSearchCancelsPendingPriority(t *testing.T) {
	m := resizeModel(newTestModel(), 80, 24)
	m.opts.Mouse = true
	m.api = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			respondJSON(t, w, map[string]any{"jobs": []any{}, "workflows": []any{}, "runs": []any{}})
			return
		}
		t.Errorf("tab navigation made an unexpected daemon request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	})
	m.authCapabilitiesRequired, m.authCapabilitiesReady = true, true
	m.activeAuth = tuiclient.AuthInfo{Kind: "none"}
	m.list.issues = makeTestIssues(2)
	m.list.issues[1].Title = "second"
	m.list = m.list.syncSelection(m.list.visibleRows())
	m = sendRune(m, '!')
	require.True(t, m.list.pendingPriority)

	m, _ = updateModel(m, mouseLeftClick(4, 1))
	if m.list.status != "" {
		t.Error("opening search kept the priority prompt")
	}
	m, _ = updateModel(m, tea.PasteMsg{Content: "second"})
	m = sendKey(m, tea.KeyEnter)
	m = sendKey(m, tea.KeyEnter)
	require.Equal(t, "01TEST-r002", m.list.selectedUID)
	require.Equal(t, inputNone, m.input.kind)

	m, cmd := updateModel(m, keyRune('2'))
	runCmd(cmd)
	require.Equal(t, viewCron, m.view, "2 must open Jobs instead of changing priority")
}

func TestMouseSearchVisibilityGuards(t *testing.T) {
	for _, state := range []string{"narrow", "modal", "input", "detail"} {
		t.Run(state, func(t *testing.T) {
			m := resizeModel(newTestModel(), 80, 24)
			m.opts.Mouse = true
			switch state {
			case "narrow":
				m = resizeModel(m, 79, 24)
			case "modal":
				m.modal = modalQuitConfirm
			case "input":
				m, _ = m.openInput(inputFilterForm)
			case "detail":
				m.view = viewDetail
			}
			next, _ := updateModel(m, mouseLeftClick(4, 1))
			if next.input.kind == inputSearchBar {
				t.Fatal("invisible or blocked search accepted click")
			}
		})
	}
}

func TestListNavigationCancelsPriority(t *testing.T) {
	for _, tc := range []struct {
		name   string
		msg    tea.Msg
		cursor int
	}{
		{"j", runeKey('j'), 1},
		{"down", tea.KeyPressMsg{Code: tea.KeyDown}, 1},
		{"click", mouseLeftClick(4, 5), 1},
		{"selected row", mouseLeftClick(4, 4), 0},
		{"wheel", mouseWheelDown(), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := resizeModel(newTestModel(), 120, 30)
			m.opts.Mouse = true
			m.list.issues = makeTestIssues(2)
			m = sendRune(m, '!')
			require.True(t, m.list.pendingPriority)

			hint := m.list.status
			m, _ = updateModel(m, tc.msg)
			require.Equal(t, tc.cursor, m.list.cursor)
			if tc.cursor == 0 {
				require.True(t, m.list.pendingPriority)
				require.Equal(t, hint, m.list.status)
				return
			}
			require.Empty(t, m.list.status)
			_, cmd := updateModel(m, runeKey('0'))
			require.Nil(t, cmd)
		})
	}
}
