package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/mattn/go-runewidth"
	"go.kenn.io/kit/tui/termtext"
)

// renderInputBar formats the inline command bar as a bordered box.
// Used by the M3a above-the-table layout; search now uses the
// stats line via renderInfoBar instead. Kept for any caller that
// wants the heavier bordered presentation.
//
//nolint:unused // superseded by renderInfoBar in M3.5
func renderInputBar(s inputState, width int) string {
	if width < 10 {
		width = 10
	}
	box := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(panelActiveBorder).
		Width(width). // border-box in v2: side borders count toward width
		Padding(0, 1)
	var body string
	if field := s.activeField(); field != nil {
		body = sanitizeForDisplay(field.input.View())
	}
	rendered := box.Render(body)
	// Embed the title in the top border via a manual overlay: lipgloss
	// doesn't expose a "title in border" primitive yet, so prepend a
	// labeled top line and let the box's own top border act as the
	// underline.
	title := titleStyle.Render(" " + s.title + " ")
	return title + "\n" + rendered
}

// renderPanelPrompt is the M3b bordered panel-prompt shell. M3.5
// moved panel prompts to the info line via renderInfoPrompt for a
// lighter footprint; this stays for any caller wanting the heavier
// bordered presentation.
//
//nolint:unused // superseded by renderInfoPrompt in M3.5
func renderPanelPrompt(s inputState, width int) string {
	if width < 10 {
		width = 10
	}
	box := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(panelActiveBorder).
		Width(width).
		Padding(0, 1)
	var body string
	if field := s.activeField(); field != nil {
		body = sanitizeForDisplay(field.input.View())
	}
	rendered := box.Render(body)
	title := titleStyle.Render(" " + s.title + " ")
	return title + "\n" + rendered
}

// renderCenteredForm is the centered modal panel for any centered
// form: bordered title strip, body, footer hint inside the box.
// Sized to ~70% of the terminal (capped to 100x24 lines so wide
// windows don't get a stretched form). Composed inline by Model.View
// via overlayModal so the form sits on top of the underlying view's
// background.
//
// Render-time sanitization is applied to the title and footer text
// (trusted package strings, but cheap and consistent) and the
// textarea's view delegates to bubbles' own input-side Sanitize so
// any pasted ANSI sequence is dropped before it reaches the buffer.
// Mutation payloads read the field value untouched — only the
// display layer applies sanitization.
//
// Dispatches on s.kind: the multi-field new-issue form has its own
// renderer that lays out four labeled fields stacked vertically;
// single-field forms (edit-body, comment) keep the M4 layout. Plan 8
// commit 5a added the filter modal, which is multi-field but uses a
// radio for the Status axis instead of a textinput.
func renderCenteredForm(s inputState, width, height int, now time.Time) string {
	if width < formMinWidth || height < formMinHeight {
		return renderTinyFormFallback(s, width)
	}
	innerW := formInnerWidth(width)
	innerH := formInnerHeight(height)
	switch s.kind {
	case inputNewIssueForm:
		return renderNewIssueForm(s, innerW, innerH)
	case inputFilterForm:
		return renderFilterForm(s, innerW)
	case inputCloseForm:
		return renderCloseForm(s, innerW, innerH)
	case inputDatesForm:
		return renderDatesForm(s, innerW, now)
	case inputDeleteForm:
		return renderDeleteForm(s, innerW)
	case inputRecurrenceForm:
		return renderRecurrenceForm(s, min(innerW, width-4), height, now)
	}
	return renderSingleFieldForm(s, innerW, innerH)
}

func renderCloseForm(s inputState, innerW, innerH int) string {
	footer := renderFormFooter(s, innerW, s.activeFieldIs(fieldCloseMessage))
	// The attachment selector is always a label and one row, so it costs a
	// constant; the message box gives up those rows to keep the footer.
	// Without attachments the message keeps three rows.
	reserved, floor := closeFormFixedRows, 3
	if s.field(fieldCloseAttachment) != nil {
		reserved, floor = closeFormFixedRows+closeAttachmentRows, 1
	}
	messageRows := max(innerH-reserved, floor)
	statusLine, extra := wrapFormStatus(s, innerW, messageRows-floor)
	messageRows -= extra
	if message := s.field(fieldCloseMessage); message != nil {
		message.area.SetWidth(innerW - 2)
		message.area.SetHeight(messageRows)
	}
	parts := []string{titleStyle.Render(s.title)}
	for idx := range s.fields {
		if s.fields[idx].id == fieldCloseAttachment {
			parts = append(parts, renderAttachmentSelector(s, idx, innerW))
			continue
		}
		parts = append(parts, renderNewIssueField(s, idx, innerW))
	}
	if statusLine != "" {
		parts = append(parts, statusLine)
	}
	parts = append(parts, footer)
	return modalBoxStyle.Width(innerW+2).Padding(0, 1).Render(strings.Join(parts, "\n"))
}

// closeFormFixedRows is what the close form spends outside the message
// box: border, title, the other fields' labels and rows, the status line and
// the footer. closeAttachmentRows is the attachment selector's label and row.
const (
	closeFormFixedRows  = 10
	closeAttachmentRows = 2
)

// renderAttachmentSelector shows the attachment evidence field as one row:
// "none", or the chosen attachment as "name · N bytes (k of n)" with the name
// cut so the row fits the form whatever the name's length.
func renderAttachmentSelector(s inputState, idx, innerW int) string {
	f := &s.fields[idx]
	label := subtleStyle.Render(f.label)
	if idx == s.active {
		label = titleStyle.Render(f.label)
	}
	// The box's border and padding leave innerW-2 cells, as the message box uses.
	rowW := innerW - 2
	row := "none"
	if i := f.radio.index; i > 0 && i <= len(s.attachments) {
		a := s.attachments[i-1]
		tail := fmt.Sprintf(" · %d bytes (%d of %d)", a.Ref.Size, i, len(s.attachments))
		row = runewidth.Truncate(sanitizeForLine(a.Ref.Name), max(rowW-runewidth.StringWidth(tail), 1), "…") + tail
	}
	return label + "\n" + runewidth.Truncate(row, rowW, "…")
}

// renderFilterForm lays out the four filter axes: Status (radio),
// Owner (textinput), Search (textinput), Labels (textinput, comma-
// separated). No body field, so the form reads compactly — title
// strip, four labeled rows, footer hint inside the panel. ctrl+r is
// added to the footer hint so the reset gesture is discoverable;
// ctrl+e is omitted (no $EDITOR for this form). Plan 8 commit 5b
// added the Labels row.
func renderFilterForm(s inputState, innerW int) string {
	statusLine := renderFormStatus(s)
	footer := renderFilterFormFooter(s)
	parts := []string{titleStyle.Render(s.title)}
	for idx := range s.fields {
		parts = append(parts, renderFilterField(s, idx, innerW))
	}
	if statusLine != "" {
		parts = append(parts, statusLine)
	}
	parts = append(parts, footer)
	// Lip Gloss v2 sizes border-box: +2 keeps the interior at innerW,
	// matching the v1 layout where the border sat outside the width.
	return modalBoxStyle.Width(innerW+2).Padding(0, 1).Render(strings.Join(parts, "\n"))
}

// renderFilterField renders one row of the filter form: bold label
// when active, the field's view beneath. Status field renders the
// radio glyphs; Owner/Search render the textinput view (resized to
// the inner width).
func renderFilterField(s inputState, idx, innerW int) string {
	f := &s.fields[idx]
	label := f.label
	if idx == s.active {
		label = titleStyle.Render(label)
	} else {
		label = subtleStyle.Render(label)
	}
	var view string
	if f.kind == fieldRadio {
		view = renderRadio(f.radio, idx == s.active)
	} else {
		f.input.SetWidth(innerW - 2)
		view = f.input.View()
	}
	return label + "\n" + view
}

// renderRadio formats the radio choices as a single line. The
// selected choice gets a filled glyph; the others get empty. Under
// KATA_COLOR_MODE=none we fall back to ASCII so the snapshot
// fixtures stay deterministic across UTF-8-aware terminals. The
// active form field gets a bolded label upstream; we don't bold the
// choices themselves so the row reads like a single statement.
func renderRadio(r radioField, _ bool) string {
	filled, empty := radioGlyphs()
	parts := make([]string, len(r.choices))
	for i, c := range r.choices {
		glyph := empty
		if i == r.index {
			glyph = filled
		}
		parts[i] = glyph + " " + c
	}
	return strings.Join(parts, "   ")
}

// radioGlyphs returns the (filled, empty) glyph pair for radio
// rendering. ASCII fallback under KATA_COLOR_MODE=none keeps the
// snapshot bytes deterministic on terminals whose default font may
// or may not include the ◉/◯ codepoints.
func radioGlyphs() (string, string) {
	if resolveColorMode() == colorNone {
		return "[X]", "[ ]"
	}
	return "◉", "○"
}

// renderFilterFormFooter is the footer hint for the filter form.
// ctrl+e is intentionally absent (this form has no body field). The
// reset gesture (ctrl+r) is surfaced so users can clear all axes
// without leaving the form.
func renderFilterFormFooter(s inputState) string {
	if s.saving {
		return statusStyle.Render("saving…")
	}
	hint := "ctrl+o apply · esc cancel · tab next · ctrl+r reset"
	return subtleStyle.Render(hint)
}

// renderSingleFieldForm renders the M4 single-textarea forms
// (inputBodyEditForm, inputCommentForm). Title strip on top, the
// active textarea filling the interior, optional status line, footer
// hint at the bottom.
func renderSingleFieldForm(s inputState, innerW, innerH int) string {
	f := s.activeField()
	if f == nil {
		return ""
	}
	footer := renderFormFooter(s, innerW, true /* allowEditor */)
	rows := innerH - 2 // title + footer
	statusLine, extra := wrapFormStatus(s, innerW, rows-4)
	if statusLine != "" {
		rows -= 1 + extra
	}
	f.area.SetWidth(innerW - 2)
	f.area.SetHeight(rows)
	body := f.area.View()
	parts := []string{
		titleStyle.Render(s.title),
		body,
	}
	if statusLine != "" {
		parts = append(parts, statusLine)
	}
	parts = append(parts, footer)
	// Lip Gloss v2 sizes border-box: +2 keeps the interior at innerW,
	// matching the v1 layout where the border sat outside the width.
	return modalBoxStyle.Width(innerW+2).Padding(0, 1).Render(strings.Join(parts, "\n"))
}

// renderNewIssueForm lays out the fields of the multi-field new-issue
// form. Body gets the remaining vertical slack; the other fields are
// single-line. Each field is preceded by a label cell; the active
// field's label renders bold so the user can tell which field has
// focus.
//
// The footer hint flips ctrl+e to "(body only)" when a single-line
// field has focus so the user understands the editor handoff is
// gated to the body textarea.
func renderNewIssueForm(s inputState, innerW, innerH int) string {
	footer := renderFormFooter(s, innerW, s.activeFieldIs(fieldBody))
	// Reserve title (1) + footer (1) + status (0 or 1) + one label
	// per field + one row for every single-line field. Body gets the
	// remaining height.
	singleLineRows := len(s.fields) - 1
	reserved := 1 + 1 + len(s.fields) + singleLineRows
	statusLine, extra := wrapFormStatus(s, innerW, innerH-reserved-4)
	if statusLine != "" {
		reserved += 1 + extra
	}
	bodyRows := max(innerH-reserved, 3)
	// Reserve the modal's horizontal padding, matching single-line fields.
	if body := s.field(fieldBody); body != nil {
		body.area.SetWidth(innerW - 2)
		body.area.SetHeight(bodyRows)
	}
	parts := []string{titleStyle.Render(s.title)}
	for idx := range s.fields {
		parts = append(parts, renderNewIssueField(s, idx, innerW))
	}
	if statusLine != "" {
		parts = append(parts, statusLine)
	}
	parts = append(parts, footer)
	// Lip Gloss v2 sizes border-box: +2 keeps the interior at innerW,
	// matching the v1 layout where the border sat outside the width.
	return modalBoxStyle.Width(innerW+2).Padding(0, 1).Render(strings.Join(parts, "\n"))
}

// renderNewIssueField renders one labeled field row. The label is
// bold when the field has focus; the field's bubbles view is
// rendered beneath the label. Single-line fields render on a single
// row; multi-line fields render with whatever height the textarea
// was set to in renderNewIssueForm.
func renderNewIssueField(s inputState, idx, innerW int) string {
	f := &s.fields[idx]
	label := f.label
	if f.required {
		label += " *"
	}
	if idx == s.active {
		label = titleStyle.Render(label)
	} else {
		label = subtleStyle.Render(label)
	}
	switch f.kind {
	case fieldMultiLine:
		return label + "\n" + f.area.View()
	case fieldRadio:
		return label + "\n" + renderRadio(f.radio, idx == s.active)
	default:
		f.input.SetWidth(innerW - 2)
		f.input.SetCursor(f.input.Position())
		return label + "\n" + f.input.View()
	}
}

// renderFormFooter is the footer-hint row inside the panel. While
// saving=true the hint flips to a single "saving…" cell so the user
// sees they should wait. allowEditor=false suppresses the ctrl+e
// hint with a "(body only)" parenthetical, used by the new-issue
// form when a single-line field has focus.
func renderFormFooter(s inputState, innerW int, allowEditor bool) string {
	hint := "ctrl+o save · esc cancel · ctrl+e $EDITOR"
	if !allowEditor {
		hint = "ctrl+o save · esc cancel · tab next · ctrl+e (body only)"
	}
	return renderFormFooterHint(s, innerW, hint)
}

func renderFormFooterHint(s inputState, innerW int, hint string) string {
	if s.saving {
		return statusStyle.Render("saving…")
	}
	if len(hint) > innerW {
		hint = "ctrl+o save · esc cancel"
	}
	return subtleStyle.Render(hint)
}

// renderFormStatus surfaces in-form errors (editor cancel / error,
// empty-comment block on commit), or why the focused text can't be edited
// here. Empty when no status to show. The form reserves one row for it.
func renderFormStatus(s inputState) string {
	if s.err == "" {
		if f := s.activeField(); !s.saving && f != nil && f.long != "" {
			return errorStyle.Render(longTextMessage)
		}
		return ""
	}
	return errorStyle.Render(sanitizeProseLine(strings.Join(strings.Fields(s.err), " ")))
}

// wrapFormStatus wraps the status to the form's width. It may use the reserved
// row and spare more, which the text box gives up so that the key hints stay
// visible. It returns the text and how many spare rows it used.
func wrapFormStatus(s inputState, innerW, spare int) (string, int) {
	lines := termtext.Wrap(renderFormStatus(s), innerW-2)
	if rows := 1 + max(spare, 0); len(lines) > rows {
		lines = lines[:rows]
		lines[rows-1] = errorStyle.Render(truncate(termtext.StripANSI(lines[rows-1])+"…", innerW-2))
	}
	return strings.Join(lines, "\n"), max(len(lines)-1, 0)
}

// renderTinyFormFallback is the degraded render for terminals smaller
// than the form's minimum size. Just dumps the textarea so the user
// can still type; no border / no centering. Useful in narrow CI
// terminals or test fixtures.
func renderTinyFormFallback(s inputState, width int) string {
	f := s.activeField()
	if f == nil {
		return ""
	}
	shown := f.value()
	if f.kind == fieldMultiLine {
		shown = f.area.Value() // value restores raw tabs and CRs.
	}
	status := renderFormStatus(s)
	if status != "" {
		status += "\n"
	}
	return strings.Join(termtext.Wrap(sanitizeForLine(s.title), max(width, 1)), "\n") + "\n" + status + strings.Join(termtext.Wrap(shown, max(width, 1)), "\n")
}

// formInnerWidth picks the centered form's interior width. ~70% of
// terminal width, capped at 100 cells so a 200-cell window doesn't
// produce a stretched-out modal that's hard to read.
func formInnerWidth(width int) int {
	w := max(min(width*7/10, 100), formMinWidth)
	return w
}

// formInnerHeight picks the centered form's interior height. Caps
// at 24 rows so the modal is roughly screen-sized, not full-screen.
func formInnerHeight(height int) int {
	h := max(min(height*7/10, 24), formMinHeight)
	return h
}
