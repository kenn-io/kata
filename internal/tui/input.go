package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// inputKind discriminates which input shell is active. Plan 7 §"Input
// shell taxonomy": three shells (inline command bar, panel-local
// prompt, centered form) backed by one shared component family.
//
// M3a implements only inputSearchBar (the inline command bar; the
// matching owner bar was retired in Plan 8 commit 5a when the `o`
// key was subsumed by the centered filter modal). M3b adds the
// panel-local prompt kinds; M4 adds the centered form kinds.
type inputKind int

const (
	inputNone inputKind = iota
	inputSearchBar
	inputLabelPrompt            // detail `+` — add label
	inputRemoveLabelPrompt      // detail `-` — remove label
	inputOwnerPrompt            // detail `a` — assign owner
	inputAssignmentTTLPrompt    // detail `t` — start or renew a timed assignment
	inputParentPrompt           // detail `p` — set parent
	inputBlockerPrompt          // detail `b` — add blocker
	inputLinkPrompt             // detail `l` — add related link
	inputPriorityPrompt         // detail `!` — set priority (0..4 or '-' to clear)
	inputAttachmentUploadPrompt // detail `U` — path of the file to attach
	inputAttachmentSavePrompt   // detail `w` — path to save the focused attachment to
	inputNewIssueForm           // list `n` — multi-field modal: Title/Body/Labels/Owner
	inputBodyEditForm           // detail `e` — centered multi-line body editor
	inputCommentForm            // detail `c` — centered multi-line comment editor
	inputFilterForm             // list `f` — multi-axis filter modal: Status/Owner/Search
	inputCloseForm              // list/detail `x` — authenticated close message + evidence
	inputDatesForm              // list/detail `d` — Scheduled and Deadline dates
	inputDeleteForm             // list or detail `X` — typed <project>#<id> confirmation
	inputRecurrenceForm         // detail `O` — Rule, Start and Zone of a recurrence
)

type searchFocus int

const (
	searchFocusQuery searchFocus = iota
	searchFocusResults
)

// isPanelPrompt reports whether a kind is one of the M3b panel-local
// prompt kinds (anchored to the bottom of the detail pane).
func (k inputKind) isPanelPrompt() bool {
	switch k {
	case inputLabelPrompt, inputRemoveLabelPrompt, inputOwnerPrompt, inputAssignmentTTLPrompt,
		inputParentPrompt, inputBlockerPrompt, inputLinkPrompt,
		inputPriorityPrompt, inputAttachmentUploadPrompt, inputAttachmentSavePrompt:
		return true
	}
	return false
}

// isCommandBar reports whether a kind is one of the M3a inline
// command bar kinds (replaces the chip strip). Plan 8 commit 5a
// retired the owner bar; only the search bar remains.
func (k inputKind) isCommandBar() bool {
	return k == inputSearchBar
}

// isCenteredForm reports whether a kind is one of the centered form
// kinds (multi-line textarea, ctrl+o commit with ctrl+s compatibility,
// esc cancel, ctrl+e
// $EDITOR escape hatch). M4 introduced edit-body and comment;
// Plan 8 commit 4 added the multi-field new-issue form; Plan 8
// commit 5a added the filter modal. The filter modal renders via
// the centered overlay but its commit path is filter-apply, not
// mutation-dispatch — see Model.commitInput for the explicit early
// branch that keeps it out of commitFormInput.
func (k inputKind) isCenteredForm() bool {
	switch k {
	case inputBodyEditForm, inputCommentForm, inputNewIssueForm, inputFilterForm, inputCloseForm, inputDatesForm, inputDeleteForm, inputRecurrenceForm:
		return true
	}
	return false
}

// fieldKind picks the bubbles component backing an inputField.
type fieldKind int

const (
	fieldSingleLine fieldKind = iota
	fieldMultiLine
	fieldRadio // Plan 8 commit 5a — finite-choice axis (e.g. Status all/open/closed)
)

// fieldID is a form field's stable identity. Forms are built in a fixed
// order (tab cycling and every rendered layout depend on it) but are READ
// by identity, so a schema change — reordering, adding an axis, re-backing
// a field with a different fieldKind — cannot silently retarget a commit.
//
// fieldNone is the zero value and never matches: a field that forgets to
// declare an id is unreachable by lookup rather than aliasing whichever
// field happens to be declared first.
type fieldID int

const (
	fieldNone fieldID = iota
	fieldTitle
	fieldBody
	fieldLabels
	fieldOwner
	fieldParent
	fieldStatus
	fieldDate
	fieldSearch
	fieldComment
	fieldPrompt
	fieldCloseReason
	fieldCloseMessage
	fieldEvidenceType
	fieldEvidenceValue
	fieldCloseAttachment
	fieldScheduled
	fieldDeadline
	fieldConfirm
	fieldRule
	fieldStart
	fieldZone
)

// radioField backs a fieldRadio inputField: a finite set of choices
// and the index of the currently-selected one. Used by the filter
// modal's Status axis (all/open/closed) where free-form text would
// be a worse fit than a discrete cycle. set("") falls back to the
// first choice so callers don't have to special-case "no value yet".
type radioField struct {
	choices []string
	index   int
}

// value returns the currently-selected choice, or "" when no choices
// are configured (defensive — every constructor seeds at least one).
func (r radioField) value() string {
	if len(r.choices) == 0 {
		return ""
	}
	idx := r.index
	if idx < 0 || idx >= len(r.choices) {
		idx = 0
	}
	return r.choices[idx]
}

// set positions the radio on s. Empty string and unknown values pin
// to index 0 — Status="" historically means "all", which is the
// expected first choice.
func (r *radioField) set(s string) {
	for i, c := range r.choices {
		if c == s {
			r.index = i
			return
		}
	}
	r.index = 0
}

// cycle advances by delta with wrap. delta=+1 is the space key's
// "next" gesture; ←/→ pass +1/-1 directly. Empty choice list is a
// no-op so callers don't have to guard.
func (r *radioField) cycle(delta int) {
	n := len(r.choices)
	if n == 0 {
		return
	}
	r.index = ((r.index+delta)%n + n) % n
}

// inputField is one editable field on an input. Bars and prompts have
// a single field; centered forms have two or more. The bubbles models
// are populated based on kind — never both at once.
//
// label appears above each field in the multi-field new-issue form;
// required gates whether commit can proceed when the field is blank
// (Title is the only required field today). Bars and prompts that
// only ever show one field leave both empty.
//
// The radio member backs fieldRadio kinds (Plan 8 commit 5a — Status
// axis on the filter modal); the bubbles models stay zero-valued.
type inputField struct {
	id       fieldID
	label    string
	kind     fieldKind
	input    textinput.Model // populated when kind == fieldSingleLine
	area     textarea.Model  // populated when kind == fieldMultiLine
	radio    radioField      // populated when kind == fieldRadio
	required bool
	locked   bool
	// Bubbles expands tabs and breaks on CR and LF separately, so a body is
	// edited with tabMark for tabs and bare LF, and value restores both.
	tabMark string
	crlf    bool
	// long is the whole text when it has more lines than area can hold. The
	// area then only shows its start, and $EDITOR is the way to change it.
	long string
}

// areaMaxLines is the most lines a bubbles textarea holds. It drops the rest
// of any longer text without an error, and its limit is not exported.
const areaMaxLines = 10_000

// longPreviewLines is how much of a longer text the area shows. It fills the
// tallest form.
const longPreviewLines = 100

// Both messages fit on one row of the narrowest centered form.
const (
	longTextMessage  = "Over 10,000 lines: ctrl+e to edit"
	longPasteMessage = "Not pasted, over 10,000 lines: ctrl+e"
)

// lineBreaks counts the line breaks a textarea makes of s: CR and LF each
// start a new line.
func lineBreaks(s string) int {
	return strings.Count(s, "\n") + strings.Count(s, "\r")
}

// value returns the current text from whichever bubbles model backs f.
func (f *inputField) value() string {
	switch f.kind {
	case fieldMultiLine:
		if f.long != "" {
			return f.long
		}
		s := f.area.Value()
		if f.tabMark != "" {
			s = strings.ReplaceAll(s, f.tabMark, "\t")
		}
		if f.crlf {
			s = strings.ReplaceAll(s, "\n", "\r\n")
		}
		return s
	case fieldRadio:
		return f.radio.value()
	}
	return f.input.Value()
}

// fieldByID returns a pointer INTO fields for the field carrying id, or
// nil when the form has no such field. The pointer is load-bearing: the
// key-routing paths write the mutated field back with
// s.fields[s.active] = *f, and a value-returning accessor would silently
// drop those mutations.
func fieldByID(fields []inputField, id fieldID) *inputField {
	if id == fieldNone {
		return nil
	}
	for i := range fields {
		if fields[i].id == id {
			return &fields[i]
		}
	}
	return nil
}

// fieldValueByID reads a field's text through inputField.value(), so the
// caller never has to know which bubbles component backs it. A missing
// field reads as "" — one uniform degradation instead of the per-form
// arity guards that used to no-op a commit or paint a blank overlay.
func fieldValueByID(fields []inputField, id fieldID) string {
	if f := fieldByID(fields, id); f != nil {
		return f.value()
	}
	return ""
}

func (s *inputState) field(id fieldID) *inputField {
	if s == nil {
		return nil
	}
	return fieldByID(s.fields, id)
}

func (s *inputState) fieldValue(id fieldID) string {
	if s == nil {
		return ""
	}
	return fieldValueByID(s.fields, id)
}

// activeFieldIs reports whether the focused field carries id. Replaces the
// `s.active == <magic index>` comparisons in the ctrl+e and enter gates.
func (s *inputState) activeFieldIs(id fieldID) bool {
	if id == fieldNone {
		return false
	}
	f := s.activeField()
	return f != nil && f.id == id
}

// setValue mirrors a string into whichever bubbles model backs f.
// Used by the $EDITOR escape hatch (M4) when handing a buffer back to
// a multi-line field on resume; for fieldRadio this positions the
// radio on the matching choice (or first choice on no match).
func (f *inputField) setValue(s string) {
	switch f.kind {
	case fieldMultiLine:
		f.area.Reset()
		f.crlf, f.tabMark, f.long = false, "", ""
		if f.id == fieldBody {
			// Show tabs with a symbol the body doesn't already use.
			for _, mark := range []string{"⇥", "↹", "␉"} {
				if !strings.Contains(s, mark) {
					f.tabMark = mark
					break
				}
			}
		}
		text := f.encode(s)
		if lineBreaks(text) >= areaMaxLines {
			// The area redraws every line it holds, and only the first
			// screen of a text that can't be edited here ever shows.
			f.long = s
			lines := strings.SplitN(strings.ReplaceAll(text, "\r", "\n"), "\n", longPreviewLines+1)
			text = strings.Join(lines[:longPreviewLines], "\n")
		}
		f.area.SetValue(text)
		if f.long != "" {
			f.area.MoveToBegin()
		}
	case fieldRadio:
		f.radio.set(s)
	default:
		f.input.SetValue(s)
	}
}

// encode converts body text to the form the textarea holds. A body with no
// line breaks yet takes the line endings of the text added to it.
func (f *inputField) encode(s string) string {
	if f.id != fieldBody {
		return s
	}
	if strings.Contains(s, "\r\n") && !strings.Contains(f.area.Value(), "\n") {
		f.crlf = true
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if f.tabMark != "" {
		s = strings.ReplaceAll(s, "\t", f.tabMark)
	}
	return s
}

// encodePaste applies encode to a paste before the textarea normalizes it. It
// reports false, and leaves f as it was, for a paste the textarea would cut.
func (f *inputField) encodePaste(msg tea.Msg) (tea.Msg, bool) {
	paste, ok := msg.(tea.PasteMsg)
	if !ok {
		return msg, true
	}
	crlf := f.crlf
	paste.Content = f.encode(paste.Content)
	if f.area.LineCount()+lineBreaks(paste.Content) > areaMaxLines {
		f.crlf = crlf
		return nil, false
	}
	return paste, true
}

// focus / blur delegate to the bubbles model so cursor visibility +
// key dispatch flip correctly when the active field changes. Used by
// the new-issue form when tab cycles fields between Title, Body,
// Labels, and Owner. fieldRadio carries no bubbles cursor (the
// rendered glyph is the focus indicator) so focus/blur are no-ops.
func (f *inputField) focus() tea.Cmd {
	switch f.kind {
	case fieldMultiLine:
		return f.area.Focus()
	case fieldRadio:
		return nil
	}
	return f.input.Focus()
}

func (f *inputField) blur() {
	switch f.kind {
	case fieldMultiLine:
		f.area.Blur()
	case fieldRadio:
		// no-op
	default:
		f.input.Blur()
	}
}

// inputState carries every active-input case. The renderer dispatches
// on kind to pick the chrome (bar / prompt / form). The data path is
// uniform — caller drives keys through Update; on actionCommit it
// reads field values and dispatches the mutation; on actionCancel it
// discards and restores any pre-open snapshot.
//
// preFilter snapshots the filter when a command bar opens.
// preListSelection additionally snapshots the highlighted row
// for a search bar, so cancel can revert every live-applied search
// change without leaving cursor and stable identity out of sync.
// restoreSplitDetail records whether that search has owned a populated split
// detail pane, whose hidden state must follow the restored selection even if
// the terminal becomes stacked before cancel. preSplitDetail is a deep copy
// of the detail model the search first inherited, when one existed.
// preSplitDetailCaptured distinguishes an intentionally captured nil detail
// from a search that has not entered split layout yet.
//
// initialFieldValues is the normalized at-open baseline for new-issue, body
// and close forms, including the prefilled Parent value in the new-child flow.
// It lets Esc distinguish user edits from constructor-provided state. target / err /
// saving / formGen are populated for centered-form and panel-prompt kinds.
// target carries the issue context so a stale
// editor return / label-suggestion fetch cannot land on the wrong
// issue; formGen is the per-form monotonic ID (assigned by
// Model.openInput at form-open time) used to reject stale
// editorReturnedMsg whose form has since closed or re-opened.
//
// suggestHighlight / suggestScroll back the autocomplete menu on the
// `+` and `-` panel prompts. highlight is the index of the selected
// suggestion (cycles 0..N-1 with wrap on ↑↓); scroll is the first
// visible row in the menu when the entry list overflows the menu's
// height. Both are zero on every non-suggesting input kind.
type inputState struct {
	kind                   inputKind
	searchFocus            searchFocus
	searchSubmitted        bool
	title                  string
	fields                 []inputField
	active                 int
	err                    string
	saving                 bool
	held                   []tea.Msg // keys and pastes that wait for this save; see holdInput
	failedMidTyping        bool      // the save failed with keys held; see ignoreMidTyping
	initialFieldValues     []string
	preFilter              tuiclient.ListFilter
	preRanked              rankedSearch
	preListSelection       listSelectionSnapshot
	restoreSplitDetail     bool
	preSplitDetail         *detailModel
	preSplitDetailCaptured bool
	target                 formTarget
	// replaceParent and replaceRevision are the parent and issue revision
	// the parent prompt's confirmation was shown for.
	replaceParent    string
	replaceRevision  int64
	formGen          int64
	attachments      []tuiclient.CloseAttachment // close form: the issue's attachments, in radio order after "none"
	dates            datesFormState
	del              deleteFormState
	recurrence       recurrenceFormState
	suggestHighlight int
	suggestScroll    int
	// suggestPicked is the label ↑/↓ moved to, cleared when the buffer
	// changes. While set, the highlight follows it and Enter submits it,
	// or refuses once it leaves the list.
	suggestPicked string
}

type listSelectionSnapshot struct {
	cursor            int
	windowStart       int
	selectedUID       string
	selectedProjectID int64
}

// formTarget carries the issue identity a centered form is acting
// on. Threaded into the form when it opens, into the editor handoff
// (so the return can be matched against the still-open form), and
// into the mutation dispatch (so a stale response on the daemon
// side can be discarded against detail.gen). projectID is zero and
// issueShortID is empty for forms that don't yet have a target
// (none today, but the shape leaves room for forward-looking
// shells).
type formTarget struct {
	issueUID       string
	replyUID       string
	replyKind      string
	forceReply     bool
	idempotencyKey string
	submittedTitle string
	submittedBody  string
	submittedKind  string
	projectID      int64
	issueShortID   string
	detailGen      int64
	origin         string
	// contentRevision is the issue content_revision the body editor opened
	// at; the save is refused if a title or body edit landed since.
	contentRevision int64
	// attachmentID names the attachment a save prompt writes out.
	attachmentID string
}

// inputAction names what the caller should do after Update. Actions
// drive the Model-level handler, not the input itself.
type inputAction int

const (
	actionNone inputAction = iota
	actionCommit
	actionCancel
	// actionEditorHandoff: a centered form requested the $EDITOR
	// escape hatch (ctrl+e). Model-level handler launches editorCmd
	// with the form's current buffer and formGen tag; the resulting
	// editorReturnedMsg writes the content back into the form.
	actionEditorHandoff
)

// activeField returns a pointer to the currently-focused field so
// callers can read its value or mutate it (e.g. ctrl+e handoff).
func (s *inputState) activeField() *inputField {
	if s == nil || len(s.fields) == 0 {
		return nil
	}
	idx := s.active
	if idx < 0 || idx >= len(s.fields) {
		idx = 0
	}
	return &s.fields[idx]
}

func (s *inputState) hasCommentDraft() bool {
	if s == nil || s.kind != inputCommentForm {
		return false
	}
	f := s.activeField()
	return f != nil && strings.TrimSpace(f.value()) != ""
}

// normalizedFieldValues trims the values, except a description: a change of its
// indentation changes what it shows.
func normalizedFieldValues(kind inputKind, fields []inputField) []string {
	values := make([]string, len(fields))
	for i := range fields {
		values[i] = fields[i].value()
		if kind != inputBodyEditForm {
			values[i] = strings.TrimSpace(values[i])
		}
	}
	return values
}

func (s *inputState) hasNewIssueDraft() bool {
	return s != nil && s.kind == inputNewIssueForm && s.fieldsChanged()
}

func (s *inputState) hasBodyOrCloseDraft() bool {
	return s != nil && (s.kind == inputBodyEditForm || s.kind == inputCloseForm) && s.fieldsChanged()
}

func (s *inputState) fieldsChanged() bool {
	return !slices.Equal(normalizedFieldValues(s.kind, s.fields), s.initialFieldValues)
}

// Update routes a key into the active field and reports the action
// the caller should take. Centered forms route differently from bars
// and prompts: ctrl+o is the canonical commit key, with ctrl+s retained
// for compatibility (Enter inserts a newline into the textarea);
// ctrl+e requests the $EDITOR escape hatch; saving=true blocks duplicate
// commits while a mutation is in flight.
//
// Label-prompt kinds (`+` / `-`) intercept ↑/↓/⇥ BEFORE delegating to
// the textinput so the autocomplete menu's highlight cursor moves
// (and ⇥ completes) without the keys reaching bubbles' own input
// handler — bubbles would otherwise interpret arrow keys as intra-
// buffer cursor motion, which makes no sense for a single-line cell.
// The Update path returns actionNone for those keys; the caller's
// suggestion source (m.suggestionsForPrompt) is consulted at render
// time to project the new highlight.
func (s inputState) Update(msg tea.KeyPressMsg) (inputState, inputAction) {
	if s.kind.isCenteredForm() {
		return s.updateForm(msg)
	}
	switch msg.String() {
	case "enter":
		return s, actionCommit
	case "esc":
		return s, actionCancel
	case "ctrl+u":
		if f := s.activeField(); f != nil {
			f.setValue("")
		}
		s.suggestPicked = ""
		return s, actionNone
	}
	if isLabelPromptKind(s.kind) {
		if next, handled := s.handleSuggestKey(msg); handled {
			return next, actionNone
		}
	}
	return s.delegateToField(msg)
}

// isLabelPromptKind reports whether kind is one of the autocomplete-
// backed panel-prompt kinds (`+` add label, `-` remove label).
func isLabelPromptKind(k inputKind) bool {
	return k == inputLabelPrompt || k == inputRemoveLabelPrompt
}

// handleSuggestKey dispatches the navigation keys that the suggestion
// menu owns: ↑/↓ move the highlight (with wrap), ⇥ completes the
// active buffer to the highlighted suggestion's label. Returns
// handled=true when the key was consumed by the menu so the caller
// knows not to forward it to the textinput (which would otherwise
// move the buffer cursor or insert a tab character).
//
// The actual suggestion list isn't on inputState — it's recomputed at
// render time from m.suggestionsForPrompt — so handleSuggestKey only
// adjusts the highlight index. Callers wrap the index modulo the
// projected list length when they read it; we don't need to know the
// length here. ⇥ is a no-op when the buffer is empty (no completion
// target candidate yet); the renderer surfaces the suggestion list
// either way.
func (s inputState) handleSuggestKey(msg tea.KeyPressMsg) (inputState, bool) {
	switch msg.String() {
	case "up":
		s.suggestHighlight--
		return s, true
	case "down":
		s.suggestHighlight++
		return s, true
	case "tab":
		// Tab completion of the buffer happens at the Model layer
		// where the suggestion list (LabelCount slice) is in scope.
		// Here we just signal "handled" so the textinput doesn't
		// receive the tab keystroke. The completion itself lives in
		// Model.completeFromSuggestion (called from routeInputKey).
		return s, true
	}
	return s, false
}

// updateForm is the Update path for centered forms. ctrl+o is the canonical
// commit key, with ctrl+s retained for compatibility (Model-level handler
// validates kind-specific empty rules); esc cancels; ctrl+e hands off
// to $EDITOR (gated to the body field on multi-field forms so the user
// does not get $EDITOR for a one-line owner string); tab/shift+tab cycle
// fields with wrap on multi-field
// forms; enter on a single-line field advances to the next field
// rather than committing (commit is ctrl+o, with ctrl+s compatibility).
//
// On single-field forms (edit-body, comment) tab and shift+tab fall
// through to the textarea so the user can still indent. The Body
// field on the multi-field form does the same — multi-line content
// can use tab natively. The cycling only triggers for the single-line
// fields on a multi-field form.
//
// While saving=true, ctrl+o and ctrl+s are absorbed (no duplicate dispatches).
//
// The filter form (Plan 8 commit 5a) honors ctrl+r as a reset gesture
// (zeros every field; preFilter intact for esc) and routes ←/→/space
// through the radio when the Status field is active.
func (s inputState) updateForm(msg tea.KeyPressMsg) (inputState, inputAction) {
	if s.err == longPasteMessage {
		s.err = "" // ctrl+e works only in the field that refused the paste
	}
	if next, action, handled := s.handleFormControlKey(msg); handled {
		return next, action
	}
	if next, handled := s.handleFormNavKey(msg); handled {
		return next, actionNone
	}
	if next, handled := s.handleLockedFieldKey(msg); handled {
		return next, actionNone
	}
	if next, handled := s.handleRadioKey(msg); handled {
		return next, actionNone
	}
	return s.delegateToField(msg)
}

// handleFormControlKey handles the action-emitting key family
// (canonical ctrl+o, compatible ctrl+s, esc, ctrl+e, ctrl+r).
// handled=true means the key was
// consumed (the action may still be actionNone for absorbed gestures
// like ctrl+r and the saving=true commit gate).
func (s inputState) handleFormControlKey(
	msg tea.KeyPressMsg,
) (inputState, inputAction, bool) {
	switch msg.String() {
	case "enter":
		// The Delete form has one field, so enter has no next field to go to:
		// it commits, and the commit does nothing until the text matches.
		if s.kind != inputDeleteForm {
			return s, actionNone, false
		}
		if s.saving {
			return s, actionNone, true
		}
		return s, actionCommit, true
	case "ctrl+o", "ctrl+s":
		if s.saving {
			return s, actionNone, true
		}
		return s, actionCommit, true
	case "esc":
		return s, actionCancel, true
	case "ctrl+e":
		if !s.ctrlEAllowed() {
			return s, actionNone, true
		}
		return s, actionEditorHandoff, true
	case "ctrl+r":
		if s.kind == inputFilterForm {
			return s.resetFilterFields(), actionNone, true
		}
	}
	return s, actionNone, false
}

// handleFormNavKey handles tab / shift+tab / enter for field cycling.
// Returns handled=true when the key was consumed by the navigation
// layer; otherwise the caller falls through to the next handler.
func (s inputState) handleFormNavKey(msg tea.KeyPressMsg) (inputState, bool) {
	switch msg.String() {
	case "tab":
		if s.shouldCycleFields() {
			return s.advanceField(1), true
		}
	case "shift+tab":
		if s.shouldCycleFields() {
			return s.advanceField(-1), true
		}
	case "enter":
		if s.shouldAdvanceOnEnter() {
			return s.advanceField(1), true
		}
	}
	return s, false
}

// handleRadioKey routes ←/→/space into the active radio field. Used
// only when the active field is fieldRadio; other fields fall through
// so arrow keys move the textinput cursor and space inserts a literal
// space character. handled=true means the key was consumed.
func (s inputState) handleRadioKey(msg tea.KeyPressMsg) (inputState, bool) {
	f := s.activeField()
	if f == nil || f.kind != fieldRadio {
		return s, false
	}
	switch msg.String() {
	case "left":
		f.radio.cycle(-1)
	case "right", "space":
		f.radio.cycle(1)
	default:
		return s, false
	}
	s.fields[s.active] = *f
	return s.syncCloseAttachmentField(), true
}

func (s inputState) handleLockedFieldKey(msg tea.KeyPressMsg) (inputState, bool) {
	f := s.activeField()
	if f == nil || !f.locked {
		return s, false
	}
	switch msg.String() {
	case "backspace", "delete", "ctrl+u":
		f.setValue("")
		f.locked = false
		s.fields[s.active] = *f
	}
	return s, true
}

// resetFilterFields zeroes every filter-form field to its empty value.
// preFilter stays intact so a subsequent esc still restores the
// at-open snapshot — ctrl+r is a "start over inside the form" gesture,
// not "discard the form." Plan 8 commit 5b: now resets the Labels
// field as well (4th field).
func (s inputState) resetFilterFields() inputState {
	if s.kind != inputFilterForm {
		return s
	}
	// "all" is the Status radio's first choice; setValue pins an unknown
	// value to index 0, so this is also the safe reset for any future
	// choice list.
	if f := s.field(fieldStatus); f != nil {
		f.setValue("all")
	}
	if f := s.field(fieldDate); f != nil {
		f.setValue("any")
	}
	for _, id := range []fieldID{fieldOwner, fieldSearch, fieldLabels} {
		if f := s.field(id); f != nil {
			f.setValue("")
		}
	}
	return s
}

// ctrlEAllowed reports whether the current form should treat ctrl+e
// as an $EDITOR handoff. Single-field forms (edit-body, comment) are
// always allowed; the multi-field new-issue form only honors ctrl+e
// when the body textarea owns focus; the filter form has no body
// field at all so $EDITOR is never offered.
func (s inputState) ctrlEAllowed() bool {
	switch s.kind {
	case inputFilterForm, inputDatesForm, inputDeleteForm, inputRecurrenceForm:
		return false
	case inputNewIssueForm:
		return s.activeFieldIs(fieldBody)
	case inputCloseForm:
		return s.activeFieldIs(fieldCloseMessage)
	}
	return true
}

// shouldCycleFields reports whether tab/shift+tab on this form should
// advance to the next field rather than insert a literal tab. The
// multi-field new-issue form cycles, and so does the filter form
// (Status/Owner/Search). Single-field forms let tab fall through to
// the textarea so users can indent body text.
func (s inputState) shouldCycleFields() bool {
	if len(s.fields) <= 1 {
		return false
	}
	return s.kind == inputNewIssueForm || s.kind == inputFilterForm || s.kind == inputCloseForm || s.kind == inputDatesForm || s.kind == inputRecurrenceForm
}

// shouldAdvanceOnEnter reports whether enter on the active single-
// line field should advance to the next field. The body field on the
// new-issue form stays as a newline-insert (textarea native
// behavior); other fields treat enter as "next field." Commit is
// reserved for canonical ctrl+o, with ctrl+s compatibility. The filter
// form has no multi-line field, so every field advances on enter.
func (s inputState) shouldAdvanceOnEnter() bool {
	if len(s.fields) <= 1 {
		return false
	}
	switch s.kind {
	case inputFilterForm, inputCloseForm, inputDatesForm, inputRecurrenceForm:
		return true
	case inputNewIssueForm:
		return !s.activeFieldIs(fieldBody)
	}
	return false
}

// advanceField cycles s.active by delta with wrap. Blurs the
// previously-focused field and focuses the new one so the bubbles
// cursor renders on the active field only. The Focus() tea.Cmd is
// discarded — we don't drive cursor blink from the form.
func (s inputState) advanceField(delta int) inputState {
	if len(s.fields) == 0 {
		return s
	}
	s.fields[s.active].blur()
	n := len(s.fields)
	s.active = ((s.active+delta)%n + n) % n
	_ = s.fields[s.active].focus()
	return s
}

// delegateToField forwards a message into the active field's bubbles
// model so paste, cursor motion, backspace, arrow keys all work. It
// accepts tea.Msg (not just key presses) because Bubble Tea v2
// delivers pastes as tea.PasteMsg, which the bubbles models ingest
// directly. fieldRadio carries no bubbles model (the navigation/
// cycling keys are intercepted upstream by handleRadioKey) so the
// call is a no-op for that kind.
func (s inputState) delegateToField(msg tea.Msg) (inputState, inputAction) {
	f := s.activeField()
	if f == nil || f.locked {
		return s, actionNone
	}
	switch f.kind {
	case fieldMultiLine:
		if f.long != "" {
			return s, actionNone
		}
		input, fits := f.encodePaste(msg)
		if !fits {
			s.err = longPasteMessage
			return s, actionNone
		}
		if s.err == longPasteMessage {
			s.err = "" // this paste fits
		}
		var cmd tea.Cmd
		f.area, cmd = f.area.Update(input)
		_ = cmd
	case fieldRadio:
		// no bubbles model to delegate to.
		return s, actionNone
	default:
		before := f.input.Value()
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(msg)
		_ = cmd
		if f.input.Value() != before {
			s.suggestPicked = ""
		}
	}
	s.fields[s.active] = *f
	return s, actionNone
}

// newSearchBar constructs the inline command bar for `/` (search).
// preFilter snapshots the caller's current filter so a cancel can
// revert. The bar text input has no placeholder — empty bar reads as
// "type to search."
func newSearchBar(current tuiclient.ListFilter) inputState {
	ti := textinput.New()
	ti.SetValue(current.Search)
	ti.Focus()
	ti.Prompt = ""
	return inputState{
		kind:      inputSearchBar,
		title:     "search",
		fields:    []inputField{{id: fieldSearch, kind: fieldSingleLine, input: ti}},
		preFilter: current,
	}
}

// newPanelPrompt constructs an M3b panel-local prompt for kind. The
// title carries the issue context so the user sees "add label to #42"
// in the prompt's border. target carries projectID + issueNumber +
// detailGen so the autocomplete dispatch (label suggestions) and any
// future stale-response checks can scope themselves to the right
// issue.
func newPanelPrompt(kind inputKind, target formTarget) inputState {
	ti := textinput.New()
	ti.Focus()
	ti.Prompt = ""
	return inputState{
		kind:   kind,
		title:  panelPromptTitle(kind, target.issueShortID),
		fields: []inputField{{id: fieldPrompt, kind: fieldSingleLine, input: ti}},
		target: target,
	}
}

// panelPromptTitle is the verbal label that appears in the prompt
// border. Mirrors the modalLabel mapping from the now-retired
// modal.go but reads as a sentence ("add label to #abc4") rather
// than a CLI-style colon prefix.
func panelPromptTitle(kind inputKind, ref string) string {
	switch kind {
	case inputLabelPrompt:
		return fmt.Sprintf("add label to #%s", ref)
	case inputRemoveLabelPrompt:
		return fmt.Sprintf("remove label from #%s", ref)
	case inputOwnerPrompt:
		return fmt.Sprintf("assign #%s to", ref)
	case inputAssignmentTTLPrompt:
		return fmt.Sprintf("assignment duration for #%s (1m..24h, e.g. 1h)", ref)
	case inputParentPrompt:
		return fmt.Sprintf("set parent of #%s", ref)
	case inputBlockerPrompt:
		return fmt.Sprintf("add blocker to #%s", ref)
	case inputLinkPrompt:
		return fmt.Sprintf("add related link to #%s", ref)
	case inputPriorityPrompt:
		return fmt.Sprintf("set priority of #%s (0..4 or '-')", ref)
	case inputAttachmentUploadPrompt:
		return fmt.Sprintf("attach file to #%s (path)", ref)
	case inputAttachmentSavePrompt:
		return fmt.Sprintf("save attachment of #%s to (path)", ref)
	}
	return ""
}

// formMinHeight / formMinWidth are the smallest terminal cells we'll
// open a centered form on. Below either, the form falls back to a
// degraded inline render via renderTinyFormFallback.
const (
	formMinHeight = 12
	formMinWidth  = 40
)

// newBodyEditForm constructs the centered multi-line editor opened by
// `e` on the detail view. current pre-fills the textarea with the
// existing body so the user starts on top of what's there. esc
// closes the form (returns to detail); ctrl+o dispatches EditBody
// (ctrl+s remains compatible);
// ctrl+e suspends to $EDITOR.
func newBodyEditForm(target formTarget, current string) inputState {
	s := inputState{
		kind:   inputBodyEditForm,
		title:  fmt.Sprintf("edit body of #%s", target.issueShortID),
		fields: []inputField{newFormTextarea(fieldBody, current)},
		target: target,
	}
	s.initialFieldValues = normalizedFieldValues(s.kind, s.fields)
	return s
}

// newCommentForm is the centered multi-line comment editor opened
// by `c` on the detail view. esc cancels (no comment posted);
// ctrl+o dispatches AddComment (ctrl+s remains compatible); empty content
// blocks commit per the kind-specific gate (comments must have content;
// clearing a body is legitimate but posting an empty comment is not).
func newCommentForm(target formTarget) inputState {
	title := fmt.Sprintf("comment on #%s", target.issueShortID)
	if target.replyUID != "" {
		title = fmt.Sprintf("%s reply on #%s (Ctrl+r changes kind)", target.replyKind, target.issueShortID)
	}
	return inputState{
		kind:   inputCommentForm,
		title:  title,
		fields: []inputField{newFormTextarea(fieldComment, "")},
		target: target,
	}
}

var closeReasonChoices = []string{"done", "wontfix", "duplicate", "superseded", "audit-no-change"}

var closeEvidenceTypeChoices = []string{
	"commit", "pr", "test", "reviewed-paths", "external",
	"no-change-audit", "duplicate-of", "superseded-by",
}

func newCloseForm(target formTarget, attachments []tuiclient.CloseAttachment) inputState {
	message := newFormTextarea(fieldCloseMessage, "")
	message.label = "Completion message"
	message.required = true
	reason := inputField{
		id: fieldCloseReason, label: "Reason", kind: fieldRadio,
		radio: radioField{choices: closeReasonChoices},
	}
	evidenceType := inputField{
		id: fieldEvidenceType, label: "Evidence type", kind: fieldRadio,
		radio: radioField{choices: closeEvidenceTypeChoices},
	}
	evidenceValue := textinput.New()
	evidenceValue.Prompt = ""
	s := inputState{
		kind:  inputCloseForm,
		title: fmt.Sprintf("complete #%s", target.issueShortID),
		fields: []inputField{
			reason,
			message,
			evidenceType,
			{id: fieldEvidenceValue, label: "Evidence value", kind: fieldSingleLine, input: evidenceValue, required: true},
		},
		target:      target,
		attachments: attachments,
	}.syncCloseAttachmentField()
	s.initialFieldValues = normalizedFieldValues(s.kind, s.fields)
	return s
}

// newFormTextarea builds the bubbles textarea backing a centered
// form's only field. Pre-filled with current; focused so the cursor
// renders immediately; soft-wrap on so long lines fold inside the
// modal panel instead of horizontal-scrolling.
func newFormTextarea(id fieldID, current string) inputField {
	ta := textarea.New()
	ta.Focus()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	f := inputField{id: id, kind: fieldMultiLine, area: ta}
	f.setValue(current)
	return f
}

// filterFormStatusChoices is the canonical Status-axis choice list for
// the filter modal. "all" maps to ListFilter.Status="" on commit so
// the wire stays the same; the surface form uses the verbal "all" so
// the radio reads naturally.
var filterFormStatusChoices = []string{"all", "open", "closed"}

// filterFormDateChoices are the Date radio's choices. "any" maps to
// ListFilter.Date="" on commit, like "all" does for Status.
var filterFormDateChoices = []string{"any", dateToday, dateScheduled}

// newFilterForm constructs the centered multi-axis filter modal opened
// by `f` on the list view. Plan 8 commit 5a shipped Status/Owner/Search;
// commit 5b adds the Labels axis (any-of semantics), and a trailing Date
// radio (any/today/scheduled) narrows by the rows' resolved dates. Axes:
//   - Status: tri-state radio (all/open/closed) — pre-positioned on
//     current.Status (empty maps to "all"). Omitted in Inbox scope:
//     the Inbox fetch is already pinned to open issues, so the form
//     keeps only Owner/Search/Labels there.
//   - Owner: single-line textinput, pre-filled from current.Owner.
//   - Search: single-line textinput, pre-filled from current.Search.
//   - Labels: single-line comma-separated textinput, pre-filled from
//     current.Labels (joined with ", ").
//
// Commit applies the form's fields to the list; Esc discards the draft.
// Model.commitInput routes this form through commitFilterForm.
//
// The Labels field is comma-separated text (mirrors the new-issue
// form's Labels field). Wiring an autocomplete suggestion menu inside
// the form is deferred to a follow-up — the suggestion-menu render
// path currently anchors on the detail view's panel, and overlaying it
// inside a centered form would require a second anchoring strategy.
// In all-projects scope the field already falls back to free-typed
// text (no project label cache to source from); the deferral keeps
// the same shape for the single-project case until the overlay
// rework lands.
func newFilterForm(current tuiclient.ListFilter, sc scope) inputState {
	var fields []inputField
	// The Inbox fetch carries Status=open (queueFetchFilterForScope),
	// so the Status axis has nothing to offer there; the form stays
	// available for the owner/search/labels axes.
	if !sc.inbox {
		status := inputField{
			id:    fieldStatus,
			label: "Status",
			kind:  fieldRadio,
			radio: radioField{choices: filterFormStatusChoices},
		}
		status.radio.set(current.Status)
		fields = append(fields, status)
	}
	owner := textinput.New()
	owner.SetValue(current.Owner)
	owner.Prompt = ""
	owner.Blur()
	search := textinput.New()
	search.SetValue(current.Search)
	search.Prompt = ""
	search.Blur()
	labels := textinput.New()
	labels.SetValue(joinLabelsForFilterForm(current.Labels))
	labels.Prompt = ""
	labels.Blur()
	fields = append(fields,
		inputField{id: fieldOwner, kind: fieldSingleLine, input: owner, label: "Owner"},
		inputField{id: fieldSearch, kind: fieldSingleLine, input: search, label: "Search"},
		inputField{id: fieldLabels, kind: fieldSingleLine, input: labels, label: "Labels"},
	)
	date := inputField{
		id:    fieldDate,
		label: "Date",
		kind:  fieldRadio,
		radio: radioField{choices: filterFormDateChoices},
	}
	date.radio.set(current.Date)
	fields = append(fields, date)
	return inputState{
		kind:   inputFilterForm,
		title:  "filter",
		fields: fields,
	}
}

// joinLabelsForFilterForm flattens a Labels slice into the
// comma-separated form the filter form's Labels field expects. nil and
// empty slice both produce "". Used to pre-fill the field on open so a
// re-open sees the labels the user previously committed.
func joinLabelsForFilterForm(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	return strings.Join(labels, ", ")
}

// newNewIssueForm constructs the multi-field modal opened by `n` on
// the list view. Title is required and focused on open; Body is the
// only multi-line field (so ctrl+e for $EDITOR escape only fires when
// it owns focus); Labels accepts a comma-separated string normalized
// at commit time; Owner is a single-line textinput, nil-on-wire when
// blank. tab cycles fields with wrap; ctrl+o commits (ctrl+s remains
// compatible); esc cancels.
func newNewIssueForm() inputState {
	s := newNewIssueFormBase("new issue")
	s.initialFieldValues = normalizedFieldValues(s.kind, s.fields)
	return s
}

func newNewIssueFormWithParent(parentShortID string) inputState {
	s := newNewIssueFormBase("new child issue")
	if f := s.field(fieldParent); f != nil {
		f.setValue(parentShortID)
		f.locked = true
	}
	s.initialFieldValues = normalizedFieldValues(s.kind, s.fields)
	return s
}

func newNewIssueFormBase(title string) inputState {
	ti := textinput.New()
	ti.Prompt = ""
	body := newFormTextarea(fieldBody, "")
	body.label = "Body"
	body.blur()
	labels := textinput.New()
	labels.Prompt = ""
	labels.Blur()
	owner := textinput.New()
	owner.Prompt = ""
	owner.Blur()
	parent := textinput.New()
	parent.Prompt = ""
	parent.Blur()
	ti.Focus()
	return inputState{
		kind:  inputNewIssueForm,
		title: title,
		fields: []inputField{
			{id: fieldTitle, kind: fieldSingleLine, input: ti, label: "Title", required: true},
			body,
			{id: fieldLabels, kind: fieldSingleLine, input: labels, label: "Labels"},
			{id: fieldOwner, kind: fieldSingleLine, input: owner, label: "Owner"},
			{id: fieldParent, kind: fieldSingleLine, input: parent, label: "Parent"},
		},
	}
}
