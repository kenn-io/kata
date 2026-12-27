package tui

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kit/tui/splitlayout"
)

func TestCenteredForm_TextareaWrapsWithinPadding(t *testing.T) {
	defer snapshotInit(t)()
	const body = "Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore et dolore magna aliqua."
	for _, tt := range []struct {
		name  string
		form  inputState
		field fieldID
	}{
		{"new issue", newNewIssueForm(), fieldBody},
		{"edit body", newBodyEditForm(formTarget{}, ""), fieldBody},
		{"comment", newCommentForm(formTarget{}), fieldComment},
		{"completion", newCloseForm(formTarget{}, nil), fieldCloseMessage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := focusNewIssueField(tt.form, tt.field)
			// Size the textarea before pasting, as the initial form render does.
			_ = renderCenteredForm(s, 160, 40, time.Time{})
			s, _ = s.delegateToField(tea.PasteMsg{Content: body})
			view := stripANSI(renderCenteredForm(s, 160, 40, time.Time{}))
			// A second wrap by the modal used to leave "labore" on its own row.
			if !strings.Contains(view, "labore et dolore magna aliqua.") {
				t.Fatalf("modal rewrapped the textarea's continuation line:\n%s", view)
			}
		})
	}
}

func TestFormCommitKeys_CtrlOCanonical_CtrlSCompatible(t *testing.T) {
	for _, kind := range []inputKind{
		inputBodyEditForm,
		inputCommentForm,
		inputNewIssueForm,
		inputFilterForm,
	} {
		for _, key := range []rune{'o', 's'} {
			t.Run(fmt.Sprintf("kind-%d/ctrl-%c", kind, key), func(t *testing.T) {
				s := inputState{kind: kind}
				_, action := s.Update(tea.KeyPressMsg{Code: key, Mod: tea.ModCtrl})
				if action != actionCommit {
					t.Fatalf("action = %v, want actionCommit", action)
				}

				s.saving = true
				_, action = s.Update(tea.KeyPressMsg{Code: key, Mod: tea.ModCtrl})
				if action != actionNone {
					t.Fatalf("saving action = %v, want actionNone", action)
				}
			})
		}
	}
}

// captureCreateIssue stands up a test client whose handler records the
// request path and replies with a minimal successful CreateIssue
// payload. Returns the client and a pointer the caller dereferences
// after the dispatch to inspect the request URL.
func captureCreateIssue(t *testing.T) (*tuiclient.Client, *string) {
	t.Helper()
	var gotPath string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			// A guarded body save reads the daemon version first.
			respondJSON(t, w, map[string]any{"ok": true, "api_schema_version": "0.53.0"})
			return
		}
		gotPath = r.URL.Path
		respondJSON(t, w, map[string]any{
			"issue":   map[string]any{"number": 1, "title": "hi", "status": "open"},
			"changed": true,
		})
	})
	return c, &gotPath
}

// unwrapMutationCmd evaluates cmd, asserts the result is a
// mutationDoneMsg with no err, and returns it. Fails the test with a
// useful message on any mismatch.
func unwrapMutationCmd(t *testing.T, cmd tea.Cmd) mutationDoneMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected mutation cmd, got nil")
	}
	msg := cmd()
	mut, ok := msg.(mutationDoneMsg)
	if !ok {
		t.Fatalf("cmd returned %T, want mutationDoneMsg", msg)
	}
	return mut
}

// errStub is a minimal error type for tests that need a non-nil error
// of a known string. Re-introduced here after the editor-test cleanup
// in commit 2 removed the original detail_editor_test.go declaration.
type errStub string

func (e errStub) Error() string { return string(e) }

// TestInputState_FieldValueReadsThroughValueAccessor pins the contract
// the positional reads currently bypass: a field is found by identity,
// and its text comes from inputField.value() — so the backing bubbles
// component (textinput / textarea / radio) is the field's business, not
// the caller's. The fieldMultiLine swap below is the exact failure mode
// the old fields[1].input.Value() reads hid: it compiled and returned "".
func TestInputState_FieldValueReadsThroughValueAccessor(t *testing.T) {
	s := newFilterForm(tuiclient.ListFilter{Status: "open", Owner: "avery"}, scope{})

	if got := s.fieldValue(fieldStatus); got != "open" {
		t.Errorf("fieldValue(fieldStatus) = %q, want open", got)
	}
	if got := s.fieldValue(fieldOwner); got != "avery" {
		t.Errorf("fieldValue(fieldOwner) = %q, want avery", got)
	}

	// Re-back Owner with a textarea. Identity is unchanged, so lookup must
	// still find it and value() must still read it.
	owner := s.field(fieldOwner)
	if owner == nil {
		t.Fatal("field(fieldOwner) = nil on a filter form")
	}
	ta := textarea.New()
	ta.SetValue("river")
	*owner = inputField{id: fieldOwner, kind: fieldMultiLine, area: ta, label: "Owner"}

	if got := s.fieldValue(fieldOwner); got != "river" {
		t.Errorf("fieldValue(fieldOwner) after kind swap = %q, want river", got)
	}
	if s.field(fieldBody) != nil {
		t.Error("field(fieldBody) on a filter form must be nil; the form has no body")
	}
}

// TestInputState_FieldLookupIgnoresUnsetIdentity: hand-built fixtures
// (and any future field that forgets its id) must not be reachable by
// lookup, or field(fieldNone) would return whichever field was declared
// first and silently commit its value under the wrong axis.
func TestInputState_FieldLookupIgnoresUnsetIdentity(t *testing.T) {
	ti := textinput.New()
	ti.SetValue("unnamed")
	s := inputState{kind: inputFilterForm, fields: []inputField{{kind: fieldSingleLine, input: ti}}}

	if f := s.field(fieldNone); f != nil {
		t.Error("field(fieldNone) must never match a field")
	}
	if got := s.fieldValue(fieldOwner); got != "" {
		t.Errorf("fieldValue on a form with no owner field = %q, want empty", got)
	}
}

// TestInputState_ActiveFieldIsFollowsIdentity: the active-field predicate
// must track the field under the cursor rather than the old positional
// body-index comparison.
func TestInputState_ActiveFieldIsFollowsIdentity(t *testing.T) {
	s := newNewIssueForm()

	if !s.activeFieldIs(fieldTitle) {
		t.Error("a freshly opened new-issue form must start on Title")
	}
	s = s.advanceField(1)
	if !s.activeFieldIs(fieldBody) {
		t.Error("tab from Title must land on Body")
	}
	if s.activeFieldIs(fieldTitle) {
		t.Error("activeFieldIs(fieldTitle) must be false once Body has focus")
	}
}

// TestDetail_EKey_OpensBodyEditForm: pressing `e` from the detail
// view opens the centered body editor pre-filled with the issue
// body. Replaces the old shell-out-to-$EDITOR path.
func TestDetail_EKey_OpensBodyEditForm(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	out, _ := m.Update(runeKey('e'))
	nm := out.(Model)
	if nm.input.kind != inputBodyEditForm {
		t.Fatalf("e did not open body edit form; kind = %v", nm.input.kind)
	}
	if got := nm.input.activeField().value(); got != "current body" {
		t.Fatalf("textarea = %q, want %q (pre-fill from issue)",
			got, "current body")
	}
}

// TestDetail_CKey_OpensCommentForm: pressing `c` from the detail
// view opens the centered comment editor empty. Replaces the old
// shell-out-to-$EDITOR path.
func TestDetail_CKey_OpensCommentForm(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	out, _ := m.Update(runeKey('c'))
	nm := out.(Model)
	if nm.input.kind != inputCommentForm {
		t.Fatalf("c did not open comment form; kind = %v", nm.input.kind)
	}
	if got := nm.input.activeField().value(); got != "" {
		t.Fatalf("textarea = %q, want empty", got)
	}
}

// TestDetail_FormKeys_NoIssue_NoOp: `e`/`c` while no issue is open
// (loading state) must not open a form.
func TestDetail_FormKeys_NoIssue_NoOp(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	m.detail.issue = nil
	for _, k := range []rune{'e', 'c'} {
		out, _ := m.Update(runeKey(k))
		nm := out.(Model)
		if nm.input.kind != inputNone {
			t.Fatalf("%q opened a form with no issue: %v", k, nm.input.kind)
		}
	}
}

func TestDetail_EditBodyIgnoredWhileBodyOmitted(t *testing.T) {
	t.Run("blocks edit while omitted and clears notice when detail arrives", func(t *testing.T) {
		m := formFixture()
		m.view = viewDetail
		m.detail.gen = 1
		m.detail.issue = &tuiclient.Issue{ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Title: "fix bug", BodyOmitted: true}

		out, _ := m.Update(runeKey('e'))
		nm := out.(Model)
		if nm.input.kind != inputNone {
			t.Fatalf("e opened body editor while body omitted: %v", nm.input.kind)
		}
		if got := stripANSI(nm.detail.status); got != "description not loaded yet" {
			t.Fatalf("detail.status = %q, want %q", got, "description not loaded yet")
		}

		out, _ = nm.Update(detailFetchedMsg{
			gen:   1,
			issue: &tuiclient.Issue{ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Title: "fix bug", Body: "real description"},
		})
		nm = out.(Model)
		if nm.detail.status != "" {
			t.Fatalf("detail.status = %q, want empty after full detail arrives", stripANSI(nm.detail.status))
		}

		out, _ = nm.Update(runeKey('e'))
		nm = out.(Model)
		if nm.input.kind != inputBodyEditForm {
			t.Fatalf("e did not open body editor after full issue arrived: %v", nm.input.kind)
		}
		if got := nm.input.activeField().value(); got != "real description" {
			t.Fatalf("body editor value = %q, want %q", got, "real description")
		}
	})

	t.Run("preserves unrelated status message", func(t *testing.T) {
		m := formFixture()
		m.view = viewDetail
		m.detail.gen = 1
		m.detail.issue = &tuiclient.Issue{ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Title: "fix bug", BodyOmitted: true}
		m.detail.status = statusStyle.Render("closed #42aa")

		out, _ := m.Update(detailFetchedMsg{
			gen:   1,
			issue: &tuiclient.Issue{ProjectID: 7, UID: "01TEST-42aa", ShortID: "42aa", Title: "fix bug", Body: "real description"},
		})
		nm := out.(Model)
		if got := stripANSI(nm.detail.status); got != "closed #42aa" {
			t.Fatalf("detail.status = %q, want %q preserved", got, "closed #42aa")
		}
	})
}

// TestRouteFormMutation_Success_ClosesFormAndDispatchesToDetail: a
// successful form-side mutationDoneMsg closes the form (input clears)
// and re-classifies as origin=detail so the existing detail
// applyMutation logic refreshes the body / comments.
func TestRouteFormMutation_Success_ClosesFormAndDispatchesToDetail(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	m = m.openBodyEditForm()
	m.input.saving = true // simulate in-flight
	mut := mutationDoneMsg{
		origin: "form", kind: "form.body.edit", formGen: m.input.formGen,
		resp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01TEST-42aa", ShortID: "42aa", Body: "new body"}},
	}
	out, _ := m.Update(mut)
	nm := out.(Model)
	if nm.input.kind != inputNone {
		t.Fatalf("form did not close on success; kind = %v", nm.input.kind)
	}
}

// TestRouteFormMutation_Error_KeepsFormAndShowsError: a form-side
// mutation error leaves the form open and surfaces the error on
// the form's err line; saving=false so the user can retry.
func TestRouteFormMutation_Error_KeepsFormAndShowsError(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	m = m.openBodyEditForm()
	m.input.saving = true
	mut := mutationDoneMsg{
		origin: "form", kind: "form.body.edit", formGen: m.input.formGen,
		err: errStub("daemon 500"),
	}
	out, _ := m.Update(mut)
	nm := out.(Model)
	if nm.input.kind != inputBodyEditForm {
		t.Fatalf("form closed on error; kind = %v", nm.input.kind)
	}
	if nm.input.saving {
		t.Fatal("saving flag stayed true after error; user can't retry")
	}
	if !strings.Contains(nm.input.err, "daemon 500") {
		t.Fatalf("err = %q, want it to contain the error message", nm.input.err)
	}
}

// formFixture returns a Model with an open detail issue so the M4
// form-open helpers can resolve a target. issueNumber=42 / projectID=7
// matches the existing test fixtures.
func formFixture() Model {
	return Model{
		view:   viewList,
		keymap: newKeymap(),
		list:   listModel{actor: "tester"},
		scope:  scope{projectID: 7, projectName: "kata"},
		detail: detailModel{
			issue:    &tuiclient.Issue{UID: "01TEST-42aa", ShortID: "42aa", Title: "fix bug", Body: "current body"},
			scopePID: 7,
			gen:      1,
		},
		cache: newIssueCache(),
	}
}

// TestForm_OpenBodyEditForm_AllocatesFreshFormGen: every open
// increments nextFormGen so a stale handoff from a prior form is
// rejected. Reopening an edit form must produce a higher formGen.
func TestForm_OpenBodyEditForm_AllocatesFreshFormGen(t *testing.T) {
	m := formFixture()
	m1 := m.openBodyEditForm()
	if m1.input.kind != inputBodyEditForm {
		t.Fatalf("kind = %v, want inputBodyEditForm", m1.input.kind)
	}
	if m1.input.formGen == 0 {
		t.Fatal("formGen = 0; want monotonic positive")
	}
	if m1.input.target.issueShortID != "42aa" {
		t.Fatalf("target issueShortID = %q, want 42aa", m1.input.target.issueShortID)
	}
	if got := m1.input.activeField().value(); got != "current body" {
		t.Fatalf("textarea = %q, want %q (pre-fill from issue body)",
			got, "current body")
	}
	m2 := m1.openBodyEditForm()
	if m2.input.formGen <= m1.input.formGen {
		t.Fatalf("formGen did not advance: %d -> %d",
			m1.input.formGen, m2.input.formGen)
	}
}

// TestForm_OpenCommentForm_StartsEmpty: comment form opens with an
// empty textarea (no template), pre-allocated formGen, target locked
// to the open issue.
func TestForm_OpenCommentForm_StartsEmpty(t *testing.T) {
	m := formFixture()
	m1 := m.openCommentForm()
	if m1.input.kind != inputCommentForm {
		t.Fatalf("kind = %v, want inputCommentForm", m1.input.kind)
	}
	if got := m1.input.activeField().value(); got != "" {
		t.Fatalf("textarea = %q, want empty", got)
	}
	if m1.input.target.issueShortID != "42aa" {
		t.Fatalf("target issueShortID = %q, want 42aa", m1.input.target.issueShortID)
	}
}

// TestForm_CtrlO_OnEmptyComment_BlocksAndShowsError: ctrl+o on an
// empty comment form must NOT dispatch AddComment; the form stays
// open with an error message. Distinguishes from body edit, where
// empty content is legitimate.
func TestForm_CtrlO_OnEmptyComment_BlocksAndShowsError(t *testing.T) {
	m := formFixture()
	m = m.openCommentForm()
	out, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	nm := out.(Model)
	if cmd != nil {
		t.Fatalf("empty comment dispatched cmd %T; want nil", cmd)
	}
	if nm.input.kind != inputCommentForm {
		t.Fatalf("form closed on empty commit; kind = %v", nm.input.kind)
	}
	if nm.input.err == "" {
		t.Fatal("expected in-form error on empty commit")
	}
}

// TestForm_CtrlO_OnEmptyBodyEdit_AllowedToCommit: clearing a body
// is legitimate; ctrl+o on an empty body edit form must dispatch
// EditBody with body="" — no in-form error.
func TestForm_CtrlO_OnEmptyBodyEdit_AllowedToCommit(t *testing.T) {
	m := formFixture()
	m = m.openBodyEditForm()
	// Clear the textarea (it pre-filled with the existing body).
	m.input.activeField().setValue("")
	m.input.fields[m.input.active] = *m.input.activeField()
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("empty body edit must dispatch EditBody (clearing is legitimate)")
	}
}

// bodyEditRecorder records the content revision each body save names.
type bodyEditRecorder struct {
	KataAPI
	expected []*int64
}

func (r *bodyEditRecorder) EditBody(_ context.Context, _ int64, _, _, _ string, expected *int64) (*tuiclient.MutationResp, error) {
	r.expected = append(r.expected, expected)
	return &tuiclient.MutationResp{}, nil
}

func TestForm_BodyEdit_KeepsTabsAndLineEndings(t *testing.T) {
	for _, tc := range []struct{ body, shown, saved string }{
		{"a:\r\n\tgo build\r\n    note", "a:\n⇥go build\n    note", "\ta:\r\n\tgo build\r\n    note"},
		{"one\r\ntwo\nend", "one\ntwo\nend", "\tone\r\ntwo\r\nend"},
		{"key ⇥\tx", "key ⇥↹x", "⇥key ⇥\tx"},
	} {
		m := formFixture()
		api := &undoTestAPI{}
		m.api = api
		m.detail.issue.Body = tc.body
		m = m.openBodyEditForm()
		area := &m.input.fields[0].area
		require.Equal(t, tc.shown, area.Value())
		area.MoveToBegin()
		typed, _ := m.Update(tea.KeyPressMsg{Code: '⇥', Text: "⇥"})
		_, cmd := typed.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		cmd()
		require.Equal(t, []string{"body " + tc.saved}, api.writes)
	}
}

func TestForm_Body_PasteKeepsTabsAndLineEndings(t *testing.T) {
	const paste = "target:\r\n\tgo build"
	for _, tc := range []struct{ body, saved string }{
		{"", paste},
		{"end", paste + "end"},
		{"a\nb", "target:\n\tgo builda\nb"},
		{"a\r\nb", paste + "a\r\nb"},
	} {
		m := formFixture()
		api := &undoTestAPI{}
		m.api = api
		m.detail.issue.Body = tc.body
		m = m.openBodyEditForm()
		m.input.fields[0].area.MoveToBegin()
		pasted, _ := m.Update(tea.PasteMsg{Content: paste})
		_, cmd := pasted.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		cmd()
		require.Equal(t, []string{"body " + tc.saved}, api.writes)
	}

	s := focusNewIssueField(newNewIssueForm(), fieldBody)
	s, _ = s.delegateToField(tea.PasteMsg{Content: paste})
	require.Equal(t, paste, s.fieldValue(fieldBody))
}

// TestForm_BodyEdit_SendsContentRevisionItOpenedAt: the body editor
// dispatches the save with the content_revision the detail pane held when
// the form opened, including 0, so a title or body edit that lands while
// the form is open is refused instead of overwritten.
func TestForm_BodyEdit_SendsContentRevisionItOpenedAt(t *testing.T) {
	for _, opened := range []int64{0, 4} {
		m := formFixture()
		api := &bodyEditRecorder{}
		m.api = api
		m.detail.issue.ContentRevision = opened
		m = m.openBodyEditForm()
		// Another editor moves the shown issue on while the form is open.
		m.detail.issue.ContentRevision = opened + 3
		_, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		if cmd == nil {
			t.Fatal("ctrl+o on the body form must dispatch EditBody")
		}
		cmd()
		if len(api.expected) != 1 {
			t.Fatalf("EditBody calls = %d, want 1", len(api.expected))
		}
		if api.expected[0] == nil || *api.expected[0] != opened {
			t.Fatalf("expected content revision = %v, want %d", api.expected[0], opened)
		}
	}
}

// TestRouteFormMutation_BodyEditRefused_KeepsTextAndExplains: a 412 from the
// daemon leaves the editor open with the typed text, says nothing was saved,
// and re-enables the form.
func TestRouteFormMutation_BodyEditRefused_KeepsTextAndExplains(t *testing.T) {
	m := formFixture()
	m.view = viewDetail
	m = m.openBodyEditForm()
	const draft = "my unsaved draft, distinct from the stored body"
	m.input.activeField().setValue(draft)
	m.input.fields[m.input.active] = *m.input.activeField()
	m.input.saving = true
	out, _ := m.Update(mutationDoneMsg{
		origin: "form", kind: "form.body.edit", formGen: m.input.formGen,
		err: &tuiclient.APIError{Status: http.StatusPreconditionFailed, Code: "revision_conflict", Message: "issue content revision is 3"},
	})
	nm := out.(Model)
	if nm.input.kind != inputBodyEditForm {
		t.Fatalf("form closed on a refused save; kind = %v", nm.input.kind)
	}
	if nm.input.saving {
		t.Fatal("saving still set after a refused save")
	}
	if nm.input.err != bodyEditConflictMessage {
		t.Fatalf("err = %q, want %q", nm.input.err, bodyEditConflictMessage)
	}
	if got := nm.input.activeField().value(); got != draft {
		t.Fatalf("typed text = %q, want the draft %q kept", got, draft)
	}
}

// TestForm_CtrlO_SetsSavingGate: the first ctrl+o flips saving=true
// and a duplicate ctrl+o while saving is absorbed (no second cmd).
// Regression for the "duplicate ctrl+o issues two mutations" race.
func TestForm_CtrlO_SetsSavingGate(t *testing.T) {
	m := formFixture()
	m = m.openCommentForm()
	m.input.activeField().setValue("hello")
	m.input.fields[m.input.active] = *m.input.activeField()
	out, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	nm := out.(Model)
	if cmd == nil {
		t.Fatal("first ctrl+o should dispatch AddComment")
	}
	if !nm.input.saving {
		t.Fatal("saving flag not set after first ctrl+o")
	}
	// Duplicate ctrl+o while saving must be a no-op.
	out2, cmd2 := nm.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	nm2 := out2.(Model)
	if cmd2 != nil {
		t.Fatalf("duplicate ctrl+o dispatched cmd %T; want nil (saving gate)", cmd2)
	}
	if !nm2.input.saving {
		t.Fatal("saving flag cleared by duplicate ctrl+o; should still be set")
	}
}

func TestForm_IgnoresEditsWhileSaving(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(Model) Model
	}{
		{"comment", Model.openCommentForm},
		{"description", Model.openBodyEditForm},
		{"new issue", func(m Model) Model {
			m.input = focusNewIssueField(newNewIssueForm(), fieldBody)
			m.input.field(fieldTitle).setValue("Issue title")
			return m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.open(formFixture())
			m.input.activeField().setValue("draft")
			m, cmd := stepModel(m, ctrlKey('o'))
			if cmd == nil || !m.input.saving {
				t.Fatal("expected save to start")
			}
			if rows := inputHelpRows(m.input, daemonSearchHint{}); len(rows) != 0 {
				t.Errorf("unexpected hints while saving: %v", rows)
			}
			if _, cmd := stepModel(m, ctrlKey('e')); cmd != nil {
				t.Error("ctrl+e requested editor while saving")
			}
			for _, msg := range []tea.Msg{
				runeKey('x'),
				tea.PasteMsg{Content: "more text"},
			} {
				m, _ = stepModel(m, msg)
				if got := m.input.activeField().value(); got != "draft" {
					t.Errorf("after %T while saving, got %q, want unchanged draft", msg, got)
				}
			}
		})
	}
}

func TestCommentForm_EscEmptyClosesImmediately(t *testing.T) {
	m := formFixture().openCommentForm()
	out, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	nm := out.(Model)
	if nm.input.kind != inputNone || nm.modal != modalNone || cmd != nil {
		t.Fatalf("empty cancel = input %v modal %v cmd %T", nm.input.kind, nm.modal, cmd)
	}
}

func TestCommentForm_EscWhitespaceOnlyClosesImmediately(t *testing.T) {
	m := formFixture().openCommentForm()
	m.input.activeField().setValue(" \t\n")
	out, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	nm := out.(Model)
	if nm.input.kind != inputNone || nm.modal != modalNone || cmd != nil {
		t.Fatalf("whitespace cancel = input %v modal %v cmd %T", nm.input.kind, nm.modal, cmd)
	}
}

func TestCommentForm_EscDirtyRequiresConfirmation(t *testing.T) {
	m := formFixture().openCommentForm()
	m.input.activeField().setValue("draft comment")
	out, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	nm := out.(Model)
	if cmd != nil || nm.modal != modalDiscardComment {
		t.Fatalf("dirty cancel = modal %v cmd %T", nm.modal, cmd)
	}
	if got := nm.input.activeField().value(); got != "draft comment" {
		t.Fatalf("draft = %q, want preserved", got)
	}
}

func TestCommentForm_EscWhileSavingIsAbsorbed(t *testing.T) {
	m := formFixture().openCommentForm()
	m.input.activeField().setValue("draft comment")

	out, saveCmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	saving := out.(Model)
	if saveCmd == nil || !saving.input.saving {
		t.Fatalf("save dispatch = cmd %T saving %v", saveCmd, saving.input.saving)
	}
	before := saving.input

	out, cancelCmd := saving.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	nm := out.(Model)
	if cancelCmd != nil || nm.modal != modalNone || nm.input.kind != inputCommentForm {
		t.Fatalf("saving cancel = input %v modal %v cmd %T", nm.input.kind, nm.modal, cancelCmd)
	}
	if !nm.input.saving || nm.input.activeField().value() != "draft comment" ||
		nm.input.active != before.active || nm.input.target != before.target ||
		nm.input.formGen != before.formGen {
		t.Fatal("saving cancel changed the installed comment form state")
	}
}

func TestCommentDiscardModal_CancelPreservesDraft(t *testing.T) {
	for _, msg := range []tea.KeyPressMsg{
		runeKey('n'),
		{Code: tea.KeyEsc},
	} {
		m := formFixture().openCommentForm()
		m.input.activeField().setValue("draft comment")
		m.modal = modalDiscardComment
		before := m.input
		beforeArea := before.activeField().area
		out, cmd := m.Update(msg)
		nm := out.(Model)
		if cmd != nil || nm.modal != modalNone || nm.input.kind != inputCommentForm {
			t.Fatalf("cancel = input %v modal %v cmd %T", nm.input.kind, nm.modal, cmd)
		}
		afterArea := nm.input.activeField().area
		if afterArea.Value() != beforeArea.Value() ||
			afterArea.Line() != beforeArea.Line() ||
			afterArea.Column() != beforeArea.Column() ||
			afterArea.ScrollYOffset() != beforeArea.ScrollYOffset() ||
			nm.input.active != before.active ||
			nm.input.target != before.target ||
			nm.input.formGen != before.formGen {
			t.Fatal("cancel changed the installed comment form state")
		}
	}
}

func TestCommentDiscardModal_ConfirmClearsDraft(t *testing.T) {
	m := formFixture().openCommentForm()
	m.input.activeField().setValue("draft comment")
	m.modal = modalDiscardComment
	out, cmd := m.Update(runeKey('y'))
	nm := out.(Model)
	if cmd != nil || nm.modal != modalNone || nm.input.kind != inputNone {
		t.Fatalf("confirm = input %v modal %v cmd %T", nm.input.kind, nm.modal, cmd)
	}
}

// A comment whose answer is lost may be saved already, so an unchanged retry
// must carry the same key and a changed one must not.
func TestCommentForm_RetryAfterLostAnswerReusesKey(t *testing.T) {
	api := &fakeDetailAPI{mutationErr: context.DeadlineExceeded}
	m := formFixture().openCommentForm()
	m.input.activeField().setValue("hello")
	save := func(m Model) Model {
		m, _ = m.commitFormInput(inputCommentForm)
		result := dispatchFormAddComment(api, m.input.target, m.input.fieldValue(fieldComment), "alice", m.input.formGen)()
		m, _ = updateModel(m, result)
		require.Contains(t, m.input.err, "may already be saved")
		return m
	}
	m = save(save(m))
	m.input.activeField().setValue("hello again")
	save(m)

	require.Len(t, api.commentKeys, 3)
	require.NotEmpty(t, api.commentKeys[0])
	require.Equal(t, api.commentKeys[0], api.commentKeys[1])
	require.NotEqual(t, api.commentKeys[0], api.commentKeys[2])
}

// Indentation decides whether Markdown shows a code block.
func TestBodyEditForm_EscAsksAfterIndentationChange(t *testing.T) {
	m := formFixture().openBodyEditForm()
	m.input.activeField().setValue("    current body")
	m = sendKey(m, tea.KeyEsc)
	require.Equal(t, modalDiscardEdit, m.modal)
	require.Equal(t, "    current body", m.input.fieldValue(fieldBody))
}

func TestCommentDiscardModal_AbsorbsOtherKeys(t *testing.T) {
	m := formFixture().openCommentForm()
	m.input.activeField().setValue("draft comment")
	m.modal = modalDiscardComment
	out, cmd := m.Update(runeKey('j'))
	nm := out.(Model)
	if cmd != nil || nm.modal != modalDiscardComment ||
		nm.input.activeField().value() != "draft comment" {
		t.Fatal("unrelated key escaped discard modal")
	}
}

// TestForm_CtrlE_RequestsEditorHandoff_TaggedWithFormGen: ctrl+e on
// a form returns an editor cmd. The editor cmd is opaque to the
// test (it shells out to $EDITOR) but the form's formGen rides
// through editorCmd into the eventual editorReturnedMsg, which we
// validate via the return-routing tests below.
func TestForm_CtrlE_RequestsEditorHandoff_TaggedWithFormGen(t *testing.T) {
	m := formFixture()
	m = m.openBodyEditForm()
	formGenAtOpen := m.input.formGen
	out, cmd := m.Update(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl})
	nm := out.(Model)
	if cmd == nil {
		t.Fatal("ctrl+e produced no cmd; expected editor handoff")
	}
	// Form must stay open during the editor session — the writeback
	// will re-populate the textarea on return.
	if nm.input.kind != inputBodyEditForm {
		t.Fatalf("form closed on ctrl+e; kind = %v", nm.input.kind)
	}
	if nm.input.formGen != formGenAtOpen {
		t.Fatalf("formGen mutated by ctrl+e: %d -> %d",
			formGenAtOpen, nm.input.formGen)
	}
}

// TestForm_EditorReturn_MatchingFormGen_WritesBackToTextarea: a
// successful editor return whose formGen matches the active form
// repopulates the textarea with the returned content.
func TestForm_EditorReturn_MatchingFormGen_WritesBackToTextarea(t *testing.T) {
	m := formFixture()
	m = m.openBodyEditForm()
	gen := m.input.formGen
	out, _ := m.Update(editorReturnedMsg{
		kind: "edit", content: "edited via vim", formGen: gen,
	})
	nm := out.(Model)
	if got := nm.input.activeField().value(); got != "edited via vim" {
		t.Fatalf("textarea = %q, want %q (writeback)", got, "edited via vim")
	}
	if nm.input.err != "" {
		t.Fatalf("err = %q, want empty after successful return", nm.input.err)
	}
}

// TestForm_EditorReturn_StaleFormGen_DropsContent: an editor return
// whose formGen doesn't match the currently-open form (because the
// form was closed and re-opened in the meantime) is silently
// discarded. The current form's textarea is unchanged. Regression
// for the stale-handoff race class.
func TestForm_EditorReturn_StaleFormGen_DropsContent(t *testing.T) {
	m := formFixture()
	m = m.openCommentForm()
	staleGen := m.input.formGen
	// Close (esc) and re-open — new formGen.
	out, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = out.(Model)
	m = m.openCommentForm()
	m.input.activeField().setValue("typed in fresh form")
	m.input.fields[m.input.active] = *m.input.activeField()
	freshGen := m.input.formGen
	if freshGen == staleGen {
		t.Fatal("formGen did not advance between forms; test is moot")
	}
	// Stale return arrives, tagged with the old formGen.
	out, _ = m.Update(editorReturnedMsg{
		kind: "comment", content: "stale content from old editor", formGen: staleGen,
	})
	nm := out.(Model)
	if got := nm.input.activeField().value(); got != "typed in fresh form" {
		t.Fatalf("textarea = %q, want %q (stale return must not write)",
			got, "typed in fresh form")
	}
}

// TestForm_EditorReturn_NoActiveForm_DropsContent: editor return
// arrives with formGen=N but no form is active. Must not panic, must
// not change anything.
func TestForm_EditorReturn_NoActiveForm_DropsContent(t *testing.T) {
	m := formFixture()
	out, cmd := m.Update(editorReturnedMsg{
		kind: "edit", content: "x", formGen: 999,
	})
	nm := out.(Model)
	if nm.input.kind != inputNone {
		t.Fatalf("orphan return opened a form: %v", nm.input.kind)
	}
	if cmd != nil {
		t.Fatalf("orphan return dispatched cmd %T", cmd)
	}
}

// TestForm_EditorReturn_WithError_KeepsBufferAndShowsStatus: the
// editor exited with an error (non-zero exit, tmpfile read fail).
// The form stays open with its previous buffer intact and the err
// surfaces on the form's status line.
func TestForm_EditorReturn_WithError_KeepsBufferAndShowsStatus(t *testing.T) {
	m := formFixture()
	m = m.openBodyEditForm()
	gen := m.input.formGen
	originalBuffer := m.input.activeField().value()
	out, _ := m.Update(editorReturnedMsg{
		kind: "edit", err: errStub("editor exit 1"), formGen: gen,
	})
	nm := out.(Model)
	if got := nm.input.activeField().value(); got != originalBuffer {
		t.Fatalf("textarea changed on editor error: %q vs %q",
			got, originalBuffer)
	}
	if !strings.Contains(nm.input.err, "editor") {
		t.Fatalf("err = %q, want editor-prefixed message", nm.input.err)
	}
}

// TestForm_LegacyEditorReturn_FormGenZero_DoesNotRouteToFormPath:
// editor returns with formGen=0 are the legacy detail-side shell-
// out path and must NOT touch m.input.
func TestForm_LegacyEditorReturn_FormGenZero_DoesNotRouteToFormPath(t *testing.T) {
	m := formFixture()
	m = m.openBodyEditForm()
	originalBuffer := m.input.activeField().value()
	// formGen=0 → must skip routeEditorReturn entirely.
	_, _ = m.Update(editorReturnedMsg{
		kind: "edit", content: "should not reach form", formGen: 0,
	})
	// The form's buffer is unchanged because the return wasn't routed
	// to the form path.
	if got := m.input.activeField().value(); got != originalBuffer {
		t.Fatalf("legacy return wrote into form: %q", got)
	}
}

// TestOpenBodyEditForm_UsesDetailScopePID pins that the form built
// when pressing 'e' on a detail opened from all-projects scope
// targets the issue's actual project (m.detail.scopePID), not
// m.scope.projectID — which is 0 in all-projects scope. Without
// this, save dispatches would post to /api/v1/projects/0/...
func TestOpenBodyEditForm_UsesDetailScopePID(t *testing.T) {
	m := formFixture()
	m.scope = scope{allProjects: true} // m.scope.projectID == 0
	m.detail.scopePID = 42
	m.detail.issue = &tuiclient.Issue{UID: "01TEST-7bb", ShortID: "7bb", Body: "old"}

	out := m.openBodyEditForm()
	if out.input.kind != inputBodyEditForm {
		t.Fatalf("input kind = %v, want inputBodyEditForm", out.input.kind)
	}
	if got := out.input.target.projectID; got != 42 {
		t.Fatalf("target.projectID = %d, want 42 (m.detail.scopePID)", got)
	}
	if got := out.input.target.issueShortID; got != "7bb" {
		t.Fatalf("target.issueShortID = %q, want 7bb", got)
	}
}

// TestOpenCommentForm_UsesDetailScopePID — same pattern for the
// comment form opened by 'c' on a detail in all-projects scope.
func TestOpenCommentForm_UsesDetailScopePID(t *testing.T) {
	m := formFixture()
	m.scope = scope{allProjects: true}
	m.detail.scopePID = 42
	m.detail.issue = &tuiclient.Issue{UID: "01TEST-7bb", ShortID: "7bb"}

	out := m.openCommentForm()
	if out.input.kind != inputCommentForm {
		t.Fatalf("input kind = %v, want inputCommentForm", out.input.kind)
	}
	if got := out.input.target.projectID; got != 42 {
		t.Fatalf("target.projectID = %d, want 42 (m.detail.scopePID)", got)
	}
	if got := out.input.target.issueShortID; got != "7bb" {
		t.Fatalf("target.issueShortID = %q, want 7bb", got)
	}
}

// TestCommitNewIssueForm_SplitLayoutFocusDetail_UsesDetailScopePID
// pins the split-layout fix: when the user presses N from a detail
// pane that's focused in split mode (m.layout == splitlayout.Split,
// m.focus == focusDetail), m.view is still viewList. The earlier
// guard switched to m.detail.scopePID only when m.view == viewDetail,
// which missed this case and dispatched a CreateIssue against
// m.scope.projectID == 0 in all-projects scope. The fix uses
// detailIsActive() so split + focusDetail also routes through
// m.detail.scopePID. Regression for roborev job 17575.
func TestCommitNewIssueForm_SplitLayoutFocusDetail_UsesDetailScopePID(t *testing.T) {
	api, gotPath := captureCreateIssue(t)
	m := Model{
		api:    api,
		view:   viewList,
		layout: splitlayout.Split,
		focus:  focusDetail,
		keymap: newKeymap(),
		list:   listModel{actor: "tester"},
		scope:  scope{allProjects: true},
		detail: detailModel{
			issue:    &tuiclient.Issue{UID: "01TEST-7bb", ShortID: "7bb"},
			scopePID: 42,
		},
		cache: newIssueCache(),
	}
	if !m.detailIsActive() {
		t.Fatalf("setup: detailIsActive=false in split+focusDetail; test would not exercise the gate")
	}
	m, _ = m.openInput(inputNewIssueForm)
	if m.input.kind != inputNewIssueForm {
		t.Fatalf("openInput did not produce inputNewIssueForm; got %v", m.input.kind)
	}
	m.input.fields[0].input.SetValue("hi")

	_, cmd := m.commitNewIssueForm(false)
	mut := unwrapMutationCmd(t, cmd)
	if mut.err != nil {
		t.Fatalf("CreateIssue dispatch failed: %v (path=%q)", mut.err, *gotPath)
	}
	if !strings.Contains(*gotPath, "/api/v1/projects/42/issues") {
		t.Fatalf("URL path = %q, want /api/v1/projects/42/issues "+
			"(split+focusDetail must use m.detail.scopePID, not m.scope.projectID=0)",
			*gotPath)
	}
}

// TestCommitNewIssueForm_StackedViewDetail_UsesDetailScopePID pins
// the original (pre-split) contract: from stacked viewDetail in
// all-projects scope, the create-issue dispatch targets the issue's
// project (m.detail.scopePID), not m.scope.projectID==0. The
// detailIsActive() switch must keep this path working.
func TestCommitNewIssueForm_StackedViewDetail_UsesDetailScopePID(t *testing.T) {
	api, gotPath := captureCreateIssue(t)
	m := Model{
		api:    api,
		view:   viewDetail,
		layout: splitlayout.Stacked,
		keymap: newKeymap(),
		list:   listModel{actor: "tester"},
		scope:  scope{allProjects: true},
		detail: detailModel{
			issue:    &tuiclient.Issue{UID: "01TEST-7bb", ShortID: "7bb"},
			scopePID: 42,
		},
		cache: newIssueCache(),
	}
	m, _ = m.openInput(inputNewIssueForm)
	m.input.fields[0].input.SetValue("hi")

	_, cmd := m.commitNewIssueForm(false)
	mut := unwrapMutationCmd(t, cmd)
	if mut.err != nil {
		t.Fatalf("CreateIssue dispatch failed: %v (path=%q)", mut.err, *gotPath)
	}
	if !strings.Contains(*gotPath, "/api/v1/projects/42/issues") {
		t.Fatalf("URL path = %q, want /api/v1/projects/42/issues", *gotPath)
	}
}

// TestForm_LongTextIsNeverSavedShortened: the textarea drops every line past
// its limit without an error, so the form has to notice for it.
func TestForm_LongTextIsNeverSavedShortened(t *testing.T) {
	full := strings.Repeat("a\n", 9_999) + "end" // the most lines the textarea holds
	long := "a\n" + full
	save := func(t *testing.T, m Model) []string {
		t.Helper()
		api := &undoTestAPI{}
		m.api = api
		m, cmd := updateModel(m, tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		require.NotNil(t, cmd)
		require.NotContains(t, renderFormStatus(m.input), longTextMessage)
		cmd()
		return api.writes
	}
	open := func(body string) Model {
		m := formFixture()
		m.detail.issue.Body = body
		return m.openBodyEditForm()
	}
	typeX := tea.KeyPressMsg{Code: 'x', Text: "x"}

	t.Run("text that fits is edited in place", func(t *testing.T) {
		m, _ := updateModel(open(full), typeX)
		require.Equal(t, []string{"body " + full + "x"}, save(t, m))
	})
	t.Run("opened", func(t *testing.T) {
		m, _ := updateModel(open(long), typeX)
		m, _ = updateModel(m, tea.PasteMsg{Content: "x"})
		require.Contains(t, renderFormStatus(m.input), longTextMessage)
		require.Equal(t, []string{"body " + long}, save(t, m))

		// A bare CR starts a new line in the textarea too.
		carriageReturns := strings.ReplaceAll(long, "\n", "\r")
		require.Equal(t, []string{"body " + carriageReturns}, save(t, open(carriageReturns)))
	})
	t.Run("returned from the external editor", func(t *testing.T) {
		m := open("short")
		m, _ = updateModel(m, editorReturnedMsg{formGen: m.input.formGen, content: long})
		require.Contains(t, renderFormStatus(m.input), longTextMessage)
		require.Equal(t, []string{"body " + long}, save(t, m))

		m, _ = updateModel(m, editorReturnedMsg{formGen: m.input.formGen, content: "short"})
		m, _ = updateModel(m, typeX)
		require.Empty(t, renderFormStatus(m.input))
		require.Equal(t, []string{"body shortx"}, save(t, m))
	})
	t.Run("pasted", func(t *testing.T) {
		m, _ := updateModel(open("draft"), tea.PasteMsg{Content: strings.ReplaceAll(long, "\n", "\r\n")})
		require.Contains(t, renderFormStatus(m.input), longPasteMessage)
		require.Equal(t, []string{"body draft"}, save(t, m))

		m, _ = updateModel(m, tea.PasteMsg{Content: "\n" + strings.TrimPrefix(full, "a\n")})
		require.Empty(t, renderFormStatus(m.input))
		require.Equal(t, []string{"body draft\n" + strings.TrimPrefix(full, "a\n")}, save(t, m))
	})
}
