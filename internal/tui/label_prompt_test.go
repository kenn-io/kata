package tui

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// labelPromptFixture builds a Model with an open label prompt and a
// pre-populated suggestion cache. Used by the interaction tests so
// they exercise key dispatch against a populated menu.
func labelPromptFixture() Model {
	pid := int64(7)
	m := Model{
		view:          viewDetail,
		scope:         scope{projectID: pid},
		projectLabels: newLabelCache(),
		toastNow:      func() time.Time { return time.Time{} },
	}
	m.detail.scopePID = pid
	m.detail.gen = 1
	m.detail.issue = &tuiclient.Issue{ProjectID: pid, UID: "01TEST-42aa", ShortID: "42aa", Status: "open"}
	m.projectLabels.byProject[pid] = labelCacheEntry{
		pid: pid, gen: 1,
		labels: []tuiclient.LabelCount{
			{Label: "alpha", Count: 5},
			{Label: "beta", Count: 3},
			{Label: "gamma", Count: 1},
		},
	}
	m.input = newPanelPrompt(inputLabelPrompt, formTarget{
		projectID: pid, issueShortID: "42aa", detailGen: 1,
	})
	return m
}

// assertHighlight fails the test unless the suggestion menu's
// highlight index matches want.
func assertHighlight(t *testing.T, m Model, want int) {
	t.Helper()
	if got := m.input.suggestHighlight; got != want {
		t.Fatalf("suggestHighlight = %d, want %d", got, want)
	}
}

// TestLabelPrompt_ArrowKeys_MoveHighlight_WithWrap: pressing ↓ four
// times wraps from index 0 → 1 → 2 → 0 (3 entries). Then ↑ wraps
// 0 → 2.
func TestLabelPrompt_ArrowKeys_MoveHighlight_WithWrap(t *testing.T) {
	m := labelPromptFixture()
	m = sendKey(m, tea.KeyDown)
	assertHighlight(t, m, 1)
	m = sendKey(m, tea.KeyDown)
	assertHighlight(t, m, 2)
	// Down wraps to 0.
	m = sendKey(m, tea.KeyDown)
	assertHighlight(t, m, 0)
	// Up wraps from 0 → 2.
	m = sendKey(m, tea.KeyUp)
	assertHighlight(t, m, 2)
}

// TestLabelPrompt_TabCompletesHighlightedSuggestion: with the
// highlight on entry index 1 (beta — second after sort), pressing
// Tab fills the buffer with "beta".
func TestLabelPrompt_TabCompletesHighlightedSuggestion(t *testing.T) {
	m := labelPromptFixture()
	// Move highlight to beta (sorted by count desc: alpha=5, beta=3,
	// gamma=1, so beta is index 1).
	m = sendKey(m, tea.KeyDown)
	m = sendKey(m, tea.KeyTab)
	if got := m.input.activeField().value(); got != "beta" {
		t.Fatalf("buffer = %q after tab on beta, want %q", got, "beta")
	}
}

// TestLabelPrompt_EmptyBuffer_ShowsTopProjectLabels: with an empty
// buffer, the suggestion source is unfiltered and the count-desc
// sort applies (alpha=5 first).
func TestLabelPrompt_EmptyBuffer_ShowsTopProjectLabels(t *testing.T) {
	m := labelPromptFixture()
	got := filterSuggestions(m.suggestionsForPrompt(m.input), "")
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[0].Label != "alpha" {
		t.Fatalf("first label = %q, want %q (count-desc sort)",
			got[0].Label, "alpha")
	}
}

// TestLabelPrompt_PrefixFilterCaseInsensitive: an "AL" prefix
// matches "alpha" but not "beta" (case-insensitive).
func TestLabelPrompt_PrefixFilterCaseInsensitive(t *testing.T) {
	m := labelPromptFixture()
	got := filterSuggestions(m.suggestionsForPrompt(m.input), "AL")
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1 for prefix AL", len(got))
	}
	if got[0].Label != "alpha" {
		t.Fatalf("got %q, want %q", got[0].Label, "alpha")
	}
}

// TestRemoveLabelPrompt_SourceIsAttachedLabelsNotProjectCache: the
// `-` prompt sources from dm.issue.Labels, NOT from the project
// cache. Even with a populated cache, the suggestion list reflects
// only what's currently attached.
func TestRemoveLabelPrompt_SourceIsAttachedLabelsNotProjectCache(t *testing.T) {
	m := labelPromptFixture()
	m.detail.issue.Labels = []string{"attached1", "attached2"}
	m.input = newPanelPrompt(inputRemoveLabelPrompt, formTarget{
		projectID: 7, issueShortID: "42aa",
	})
	got := m.suggestionsForPrompt(m.input)
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].Label != "attached1" || got[1].Label != "attached2" {
		t.Fatalf("got %+v, want attached1 + attached2", got)
	}
	// And the cache labels (alpha/beta/gamma) must not bleed in.
	for _, lc := range got {
		if lc.Label == "alpha" || lc.Label == "beta" {
			t.Fatalf("removeLabelPrompt source leaked project cache: %+v", got)
		}
	}
}

// TestLabelPrompt_EnterCommitsCurrentBuffer: pressing Enter with a
// free-typed buffer dispatches the label-add mutation and keeps the
// prompt open until its matching response succeeds.
func TestLabelPrompt_EnterCommitsCurrentBuffer(t *testing.T) {
	m := labelPromptFixture()
	m.api, _ = captureCreateIssue(t)
	m.input.activeField().setValue("al")
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	assertInputKind(t, m, inputLabelPrompt)
	m = sendKey(m, tea.KeyTab)
	m, _ = updateModel(m, tea.PasteMsg{Content: "different-label"})
	if got := m.input.activeField().value(); got != "al" {
		t.Fatalf("saving prompt changed its buffer to %q", got)
	}
	result := unwrapMutationCmd(t, cmd)
	if result.err != nil {
		t.Fatal(result.err)
	}
	// A queued navigation command can arrive after the prompt was submitted.
	jumped := m
	jumped.nextGen = jumped.detail.gen
	jumped, _ = updateModel(jumped, jumpDetailMsg{ref: "bbb2"})
	issue := testIssue("bbb2", withStatus("open"))
	jumped, _ = updateModel(jumped, detailFetchedMsg{gen: jumped.detail.gen, issue: &issue})
	jumped, _ = updateModel(jumped, result)
	if jumped.detail.status != "" {
		t.Fatalf("old prompt completion changed the new issue's status: %q", jumped.detail.status)
	}
	m, _ = updateModel(m, result)
	assertInputKind(t, m, inputNone)
}

// TestLabelPrompt_EscClosesPromptAndMenu: esc cancels the input,
// closing both the prompt and the menu.
func TestLabelPrompt_EscClosesPromptAndMenu(t *testing.T) {
	m := labelPromptFixture()
	nm := sendKey(m, tea.KeyEsc)
	assertInputKind(t, nm, inputNone)
}

// TestSuggestMenu_BodyKeepsFullHeight_AndChromeStaysAtBottom: when
// the menu is open, the detail body+tab area MUST keep its full
// vertical budget (no menuH subtraction). The menu OVERLAYS tab
// content; the info line stays at row height-2 and the footer at
// row height-1. Tightened from the prior "withMenu != noMenu" check
// (which only proved input.kind swapped the footer text) to assert
// the load-bearing layout invariant directly — paired with C1's
// TestSuggestMenu_InfoLineAndFooterStayAtBottom_WhenMenuOpen, which
// pins the same shape at the full Model.View() level.
func TestSuggestMenu_BodyKeepsFullHeight_AndChromeStaysAtBottom(t *testing.T) {
	defer snapshotInit(t)()
	m := labelPromptFixture()
	dm := m.detail
	dm.comments = []tuiclient.CommentEntry{
		{ID: 1, Author: "a", Body: "x"},
		{ID: 2, Author: "b", Body: "y"},
		{ID: 3, Author: "c", Body: "z"},
	}
	dm.activeTab = tabComments
	const h = 30
	withMenu := dm.View(120, h, m.chrome())
	noMenu := dm.View(120, h, viewChrome{})
	withLines := strings.Split(withMenu, "\n")
	noLines := strings.Split(noMenu, "\n")
	if len(withLines) != h || len(noLines) != h {
		t.Fatalf("dm.View row counts: withMenu=%d, noMenu=%d, want %d each",
			len(withLines), len(noLines), h)
	}
	// The activity rule must land at the same row in both renders —
	// the body+tab budget MUST not change when the menu is active.
	withRule := indexOf(withLines, "Activity")
	noRule := indexOf(noLines, "Activity")
	if withRule != noRule || withRule < 0 {
		t.Fatalf("activity rule moved with menu (withMenu row=%d, "+
			"noMenu row=%d) — the body must not shrink when menu opens",
			withRule, noRule)
	}
}

// indexOf returns the row index of the first line containing prefix,
// or -1 when not found.
func indexOf(lines []string, prefix string) int {
	for i, ln := range lines {
		if strings.Contains(ln, prefix) {
			return i
		}
	}
	return -1
}

func TestLabelPrompt_ShorterMenuHighlightsTabCompletion(t *testing.T) {
	applyColorMode(colorDark, true)
	defer applyDefaultColorMode()
	labels := []tuiclient.LabelCount{{Label: "apple"}, {Label: "apricot"}, {Label: "berry"}, {Label: "pear"}}

	for _, tc := range []struct {
		name string
		msg  func(int64) tea.Msg
	}{
		{"paste", func(int64) tea.Msg { return tea.PasteMsg{Content: "ap"} }},
		{"refresh", func(pid int64) tea.Msg { return labelsFetchedMsg{pid: pid, gen: 1, labels: labels[:2]} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := labelPromptFixture()
			pid := m.scope.projectID
			m.projectLabels.byProject[pid] = labelCacheEntry{pid: pid, gen: 1, labels: labels}
			m = sendKey(m, tea.KeyUp) // Select pear.
			m, _ = updateModel(m, tc.msg(pid))
			suggestions := filterSuggestions(m.suggestionsForPrompt(m.input), m.activeBuffer())
			rows, _ := suggestMenuRows(m.input, suggestions, m.cacheEntryForPrompt(m.input))
			if len(rows) != 2 || rows[1] != renderSuggestRow(labels[1], true) {
				t.Errorf("rows = %q, want apricot highlighted", rows)
			}
			m = sendKey(m, tea.KeyTab)
			if got := m.activeBuffer(); got != "apricot" {
				t.Fatalf("buffer = %q after tab, want apricot", got)
			}
		})
	}
}

// TestLabelPrompt_EnterAppliesArrowedSuggestion: Enter submits the
// label the arrows moved to, and the highlight follows that label when
// the list reorders. An edit, or an arrow pressed before the labels
// loaded, leaves Enter submitting the typed text.
func TestLabelPrompt_EnterAppliesArrowedSuggestion(t *testing.T) {
	down := tea.KeyPressMsg{Code: tea.KeyDown}
	for _, tc := range []struct {
		name    string
		kind    inputKind
		loading bool
		msgs    []tea.Msg
		row     int    // highlighted row before Enter, 0 to skip
		want    string // request sent on Enter, "" for none
	}{
		{name: "add", kind: inputLabelPrompt, msgs: []tea.Msg{down},
			want: `POST /api/v1/projects/7/issues/42aa/labels {"actor":"","label":"beta"}`},
		{name: "remove", kind: inputRemoveLabelPrompt, msgs: []tea.Msg{down},
			want: `DELETE /api/v1/projects/7/issues/42aa/labels/beta`},
		{name: "typed after arrow", kind: inputLabelPrompt,
			msgs: []tea.Msg{down, tea.PasteMsg{Content: "al"}},
			want: `POST /api/v1/projects/7/issues/42aa/labels {"actor":"","label":"al"}`},
		{name: "edited and erased back", kind: inputLabelPrompt,
			msgs: []tea.Msg{
				tea.PasteMsg{Content: "al"}, down, keyRune('x'),
				tea.KeyPressMsg{Code: tea.KeyBackspace},
			},
			want: `POST /api/v1/projects/7/issues/42aa/labels {"actor":"","label":"al"}`},
		{name: "add after labels reorder", kind: inputLabelPrompt,
			msgs: []tea.Msg{down, labelsFetchedMsg{pid: 7, gen: 1, labels: []tuiclient.LabelCount{
				{Label: "gamma", Count: 9}, {Label: "alpha", Count: 5}, {Label: "beta", Count: 3},
			}}},
			row:  2,
			want: `POST /api/v1/projects/7/issues/42aa/labels {"actor":"","label":"beta"}`},
		{name: "remove after task gains a label", kind: inputRemoveLabelPrompt,
			msgs: []tea.Msg{down, detailFetchedMsg{gen: 1, issue: &tuiclient.Issue{
				ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Status: "open",
				Labels: []string{"aaa", "alpha", "beta"},
			}}},
			row:  2,
			want: `DELETE /api/v1/projects/7/issues/42aa/labels/beta`},
		{name: "arrow while loading", kind: inputLabelPrompt, loading: true,
			msgs: []tea.Msg{down}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			m := labelPromptFixture()
			m.api = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				rec.record(r)
				respondJSON(t, w, map[string]any{"changed": true})
			})
			m.detail.issue.Labels = []string{"alpha", "beta"}
			m.input = newPanelPrompt(tc.kind, m.input.target)
			loaded := m.projectLabels.byProject[7]
			if tc.loading {
				m.projectLabels.byProject[7] = labelCacheEntry{pid: 7, fetching: true}
			}
			for _, key := range tc.msgs {
				m, _ = updateModel(m, key)
			}
			if tc.loading {
				m.projectLabels.byProject[7] = loaded
			}
			if tc.row > 0 {
				assert.Equal(t, tc.row, m.input.suggestHighlight)
			}
			_, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			if tc.want == "" {
				assert.Nil(t, cmd)
				return
			}
			unwrapMutationCmd(t, cmd)
			reqs := rec.all()
			require.Len(t, reqs, 1)
			got := reqs[0].method + " " + reqs[0].path
			if len(reqs[0].body) > 0 {
				got += " " + strings.TrimSpace(string(reqs[0].body))
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestLabelPrompt_EnterRefusesVanishedPick: when the arrowed label
// leaves the list, Enter sends nothing and the prompt stays open.
func TestLabelPrompt_EnterRefusesVanishedPick(t *testing.T) {
	down := tea.KeyPressMsg{Code: tea.KeyDown}
	listed := func(labels ...tuiclient.LabelCount) tea.Msg {
		return labelsFetchedMsg{pid: 7, gen: 1, labels: labels}
	}
	attached := func(labels ...string) tea.Msg {
		return detailFetchedMsg{gen: 1, issue: &tuiclient.Issue{
			ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Status: "open",
			Labels: labels,
		}}
	}
	for _, tc := range []struct {
		name string
		kind inputKind
		msgs []tea.Msg
	}{
		{name: "add, label gone", kind: inputLabelPrompt, msgs: []tea.Msg{
			tea.PasteMsg{Content: "b"}, down, listed(tuiclient.LabelCount{Label: "bravo", Count: 1}),
		}},
		{name: "add, empty refresh", kind: inputLabelPrompt, msgs: []tea.Msg{down, listed()}},
		{name: "add, failed refresh", kind: inputLabelPrompt, msgs: []tea.Msg{
			down, labelsFetchedMsg{pid: 7, gen: 1, err: errors.New("offline")},
		}},
		{name: "remove, label gone", kind: inputRemoveLabelPrompt, msgs: []tea.Msg{down, attached("alpha")}},
		{name: "remove, empty refresh", kind: inputRemoveLabelPrompt, msgs: []tea.Msg{down, attached()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := labelPromptFixture()
			m.detail.issue.Labels = []string{"alpha", "beta"}
			m.input = newPanelPrompt(tc.kind, m.input.target)
			for _, msg := range tc.msgs {
				m, _ = updateModel(m, msg)
			}
			m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			assert.Nil(t, cmd)
			assertInputKind(t, m, tc.kind)
			assert.Equal(t, "beta is no longer listed", m.input.err)
		})
	}
}

// TestLabelPrompt_TabAfterNarrowingAndWidening: a highlight past the
// end of a narrowed menu wraps as the edit is typed, so widening the
// menu again does not restore the old row.
func TestLabelPrompt_TabAfterNarrowingAndWidening(t *testing.T) {
	m := labelPromptFixture()
	m = sendKey(m, tea.KeyUp) // Select gamma.
	m, _ = updateModel(m, keyRune('a'))
	m = sendKey(m, tea.KeyBackspace)
	m = sendKey(m, tea.KeyTab)
	assert.Equal(t, "alpha", m.activeBuffer())
}
