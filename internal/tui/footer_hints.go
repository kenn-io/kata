package tui

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"go.kenn.io/kit/tui/helplayout"
	"go.kenn.io/kit/tui/helprender"
	"go.kenn.io/kit/tui/splitlayout"
)

func (m Model) helpRows() [][]helplayout.HelpItem {
	if m.modal != modalNone {
		return modalHelpRows(m.modal, m.move.step())
	}
	if m.input.kind != inputNone {
		return inputHelpRows(m.input, m.daemonSearchHint())
	}
	if m.layout == splitlayout.Split {
		return m.splitHelpRows()
	}
	switch m.view {
	case viewDetail:
		return m.detail.detailHelpRows(m.deleteHidden(), m.writesHidden())
	case viewList:
		return m.list.queueHelpRows(m.deleteHidden(), m.moveHidden(), m.writesHidden())
	case viewCredentials:
		return credentialsHelpRows()
	}
	return globalHelpRows()
}

func (m Model) queueHelpRows() [][]helplayout.HelpItem {
	if m.modal != modalNone {
		return modalHelpRows(m.modal, m.move.step())
	}
	if m.input.kind != inputNone {
		return inputHelpRows(m.input, m.daemonSearchHint())
	}
	return m.list.queueHelpRows(m.deleteHidden(), m.moveHidden(), m.writesHidden())
}

func (m Model) detailHelpRows() [][]helplayout.HelpItem {
	if m.modal != modalNone {
		return modalHelpRows(m.modal, m.move.step())
	}
	if m.input.kind != inputNone {
		return inputHelpRows(m.input, m.daemonSearchHint())
	}
	return m.detail.detailHelpRows(m.deleteHidden(), m.writesHidden())
}

func (m Model) splitHelpRows() [][]helplayout.HelpItem {
	if m.modal != modalNone {
		return modalHelpRows(m.modal, m.move.step())
	}
	if m.input.kind != inputNone {
		return inputHelpRows(m.input, m.daemonSearchHint())
	}
	if m.focus == focusDetail {
		return m.detail.detailHelpRows(m.deleteHidden(), m.writesHidden())
	}
	return m.list.queueHelpRows(m.deleteHidden(), m.moveHidden(), m.writesHidden())
}

func listHelpRows(lm listModel, chrome viewChrome) [][]helplayout.HelpItem {
	if chrome.modal != modalNone {
		return modalHelpRows(chrome.modal, chrome.moveStep)
	}
	if chrome.input.kind != inputNone {
		return inputHelpRows(chrome.input, chrome.daemonSearch)
	}
	return appendUndoHint(lm.queueHelpRows(chrome.deleteHidden, chrome.moveHidden, chrome.writesHidden), chrome.undoAvailable && !chrome.writesHidden)
}

func detailHelpRows(dm detailModel, chrome viewChrome) [][]helplayout.HelpItem {
	if chrome.modal != modalNone {
		return modalHelpRows(chrome.modal, chrome.moveStep)
	}
	if chrome.input.kind != inputNone {
		return inputHelpRows(chrome.input, chrome.daemonSearch)
	}
	return appendUndoHint(dm.detailHelpRows(chrome.deleteHidden, chrome.writesHidden), chrome.undoAvailable && !chrome.writesHidden)
}

func appendUndoHint(rows [][]helplayout.HelpItem, available bool) [][]helplayout.HelpItem {
	if !available || len(rows) == 0 {
		return rows
	}
	out := make([][]helplayout.HelpItem, len(rows))
	copy(out, rows)
	out[0] = append(slices.Clone(rows[0]), helplayout.HelpItem{Key: "u", Description: "undo"})
	return out
}

func inputHelpRows(input inputState, daemon daemonSearchHint) [][]helplayout.HelpItem {
	if input.kind == inputSearchBar && input.searchFocus == searchFocusResults {
		row := []helplayout.HelpItem{
			{Key: "↑↓", Description: "move"},
			{Key: "enter", Description: "apply"},
			{Key: "esc", Description: "query"},
			{Key: "/", Description: "query"},
		}
		return [][]helplayout.HelpItem{withDaemonSearchHint(row, daemon)}
	}
	if input.kind == inputSearchBar {
		row := []helplayout.HelpItem{
			{Key: "↑↓/enter", Description: "results"},
			{Key: "esc", Description: "cancel"},
			{Key: "ctrl+u", Description: "clear"},
		}
		return [][]helplayout.HelpItem{withDaemonSearchHint(row, daemon)}
	}
	kind := input.kind
	switch {
	case kind.isPanelPrompt():
		if input.saving {
			return nil
		}
		return [][]helplayout.HelpItem{{
			{Key: "enter", Description: "commit"},
			{Key: "esc", Description: "cancel"},
		}}
	case kind == inputFilterForm:
		return [][]helplayout.HelpItem{{
			{Key: "ctrl+o", Description: "apply"},
			{Key: "esc", Description: "cancel"},
			{Key: "ctrl+r", Description: "reset"},
		}}
	case kind == inputDeleteForm:
		if input.saving {
			return nil
		}
		return [][]helplayout.HelpItem{{
			{Key: "enter", Description: "delete"},
			{Key: "esc", Description: "cancel"},
		}}
	case kind == inputDatesForm || kind == inputRecurrenceForm:
		return [][]helplayout.HelpItem{saveCancelFieldControls()}
	case kind == inputNewIssueForm:
		return [][]helplayout.HelpItem{{
			{Key: "ctrl+o", Description: "create"},
			{Key: "esc", Description: "cancel"},
			{Key: "tab", Description: "field"},
			{Key: "ctrl+e", Description: "editor"},
		}}
	case kind.isCenteredForm():
		return [][]helplayout.HelpItem{{
			{Key: "ctrl+o", Description: "save"},
			{Key: "esc", Description: "cancel"},
			{Key: "ctrl+e", Description: "editor"},
		}}
	}
	return nil
}

func withDaemonSearchHint(row []helplayout.HelpItem, daemon daemonSearchHint) []helplayout.HelpItem {
	if !daemon.available {
		return row
	}
	return append(row, daemon.helpItem())
}

func saveCancelFieldControls() []helplayout.HelpItem {
	return []helplayout.HelpItem{
		{Key: "ctrl+o", Description: "save"},
		{Key: "esc", Description: "cancel"},
		{Key: "tab", Description: "field"},
	}
}

func (lm listModel) queueHelpRows(hideDelete, hideMove, hideWrites bool) [][]helplayout.HelpItem {
	row, ok := lm.targetQueueRow()
	items := []helplayout.HelpItem{
		{Key: "↑↓", Description: "move"},
		{Key: "↵", Description: "open"},
	}
	if lm.inboxOnly {
		items = append(items, helplayout.HelpItem{Key: "esc", Description: "back"})
	}
	if ok && row.hasChildren {
		items = append(items, helplayout.HelpItem{Key: "space", Description: "expand"})
	}
	if lm.viewMode != issueListViewFlat && len(lm.expandableKeys()) > 0 {
		items = append(items, helplayout.HelpItem{Key: "E", Description: "all"})
	}
	if !hideWrites {
		items = append(items, helplayout.HelpItem{Key: "n", Description: "new"})
	}
	if ok && !hideWrites {
		items = append(items, helplayout.HelpItem{Key: "N", Description: "child"})
	}
	items = append(items,
		helplayout.HelpItem{Key: "/", Description: "search"},
		helplayout.HelpItem{Key: "f", Description: "filter"},
	)
	// The Inbox fetch carries Status=open, so there is no status axis
	// to cycle — don't advertise one.
	if !lm.inboxOnly {
		items = append(items, helplayout.HelpItem{Key: "s", Description: "status"})
	}
	items = append(items,
		helplayout.HelpItem{Key: "v", Description: "view"},
		helplayout.HelpItem{Key: "o", Description: "order"},
		helplayout.HelpItem{Key: "c", Description: "clear"},
	)
	if !hideWrites {
		items = append(items,
			helplayout.HelpItem{Key: "x", Description: "close"},
			helplayout.HelpItem{Key: "d", Description: "dates"},
		)
	}
	if ok && !hideDelete {
		items = append(items, helplayout.HelpItem{Key: "X", Description: "delete"})
	}
	if ok && !hideMove {
		items = append(items, helplayout.HelpItem{Key: "M", Description: "move"})
	}
	if !hideWrites {
		items = append(items, helplayout.HelpItem{Key: "!", Description: "priority"})
	}
	items = append(items,
		helplayout.HelpItem{Key: "D", Description: "daemons"},
		helplayout.HelpItem{Key: "F", Description: "federation"},
		helplayout.HelpItem{Key: "C", Description: "credentials"},
		helplayout.HelpItem{Key: "L", Description: "layout"},
		helplayout.HelpItem{Key: "?", Description: "help"},
		helplayout.HelpItem{Key: "q", Description: "quit"},
	)
	return [][]helplayout.HelpItem{items}
}

// detailWriteKeys are the detail actions that change the issue; credentials
// that cannot write do not see them.
var detailWriteKeys = map[string]bool{
	"e": true, "c": true, "+": true, "-": true, "a": true, "A": true, "t": true,
	"x": true, "r": true, "d": true, "O": true, "p": true, "b": true, "l": true,
	"!": true, "N": true, "U": true,
}

// detailHelpRows is the persistent footer for the detail view. The
// detail surface is action-rich (edit/comment/label/owner/parent/
// blocker/link/close/reopen) and the user explicitly asked for the
// footer to be comprehensive — every key handled by the detail
// view's Update loop appears here so the user is never stranded
// looking for an action. The footer adapter wraps the row
// across multiple lines when the terminal is too narrow.
//
// Children focus swaps the navigation header (↑↓ child / ↵ open
// child / N new child / p parent) but keeps the same action surface
// because the same mutations apply to the parent issue regardless
// of which section the cursor is on.
func (dm detailModel) detailHelpRows(hideDelete, hideWrites bool) [][]helplayout.HelpItem {
	actions := []helplayout.HelpItem{
		{Key: "e", Description: "edit"},
		{Key: "c", Description: "comment"},
		{Key: "+", Description: "label"},
		{Key: "-", Description: "unlabel"},
		{Key: "a", Description: "owner"},
		{Key: "A", Description: "unassign"},
		{Key: "t", Description: "timed"},
		{Key: "x", Description: "close"},
		{Key: "r", Description: "reopen"},
		{Key: "d", Description: "dates"},
		{Key: "O", Description: "repeat"},
		{Key: "p", Description: "parent"},
		{Key: "b", Description: "block"},
		{Key: "l", Description: "related"},
		{Key: "!", Description: "priority"},
		{Key: "D", Description: "daemons"},
		{Key: "F", Description: "federation"},
		{Key: "C", Description: "credentials"},
		{Key: "N", Description: "child"},
		{Key: "L", Description: "layout"},
		{Key: "esc", Description: "back"},
		{Key: "?", Description: "help"},
		{Key: "q", Description: "quit"},
	}
	if !hideDelete && dm.issue != nil {
		dates := slices.IndexFunc(actions, func(item helplayout.HelpItem) bool { return item.Key == "d" })
		actions = slices.Insert(actions, dates+1, helplayout.HelpItem{Key: "X", Description: "delete"})
	}
	if dm.attachmentsEnabled {
		related := slices.IndexFunc(actions, func(item helplayout.HelpItem) bool { return item.Key == "l" })
		actions = slices.Insert(actions, related+1, helplayout.HelpItem{Key: "U", Description: "attach"})
	}
	if hideWrites {
		actions = slices.DeleteFunc(actions, func(item helplayout.HelpItem) bool {
			return detailWriteKeys[item.Key]
		})
	}
	if _, ok := dm.focusedAttachment(); ok {
		nav := []helplayout.HelpItem{
			{Key: "↑↓", Description: "scroll"},
			{Key: "j/k", Description: "attachment"},
			{Key: "w", Description: "save"},
			{Key: "del/⌫", Description: "unlink"},
			{Key: "↹", Description: "section"},
			{Key: "pgup/pgdn", Description: "page"},
		}
		if hideWrites {
			nav = slices.DeleteFunc(nav, func(item helplayout.HelpItem) bool { return item.Key == "del/⌫" })
		}
		return [][]helplayout.HelpItem{append(nav, actions...)}
	}
	if dm.detailFocus == focusChildren && len(dm.children) > 0 {
		nav := []helplayout.HelpItem{
			{Key: "↑↓", Description: "scroll"},
			{Key: "j/k", Description: "child"},
			{Key: "↵", Description: "open child"},
			{Key: "↹", Description: "section"},
			{Key: "pgup/pgdn", Description: "page"},
		}
		return [][]helplayout.HelpItem{append(nav, actions...)}
	}
	nav := []helplayout.HelpItem{
		{Key: "↑↓", Description: "scroll"},
		{Key: "j/k", Description: "row"},
		{Key: "↹", Description: "section"},
		{Key: "↵", Description: "open"},
		{Key: "pgup/pgdn", Description: "page"},
	}
	return [][]helplayout.HelpItem{append(nav, actions...)}
}

// modalHelpRows is the footer of an open confirmation. step picks the Move
// form's, because enter does something different in each, and nothing is
// offered while its request is in flight.
func modalHelpRows(kind modalKind, step moveStep) [][]helplayout.HelpItem {
	switch kind {
	case modalQuitConfirm:
		return [][]helplayout.HelpItem{{
			{Key: "y", Description: "confirm"},
			{Key: "n/esc", Description: "cancel"},
		}}
	case modalUnlinkAttachment:
		return [][]helplayout.HelpItem{{
			{Key: "y", Description: "unlink"},
			{Key: "n/esc", Description: "cancel"},
		}}
	case modalReplaceParent:
		return [][]helplayout.HelpItem{{
			{Key: "y", Description: "replace"},
			{Key: "n/esc", Description: "cancel"},
		}}
	case modalReopenBacklog:
		return [][]helplayout.HelpItem{{
			{Key: "y", Description: "reopen"},
			{Key: "n/esc", Description: "cancel"},
		}}
	case modalMoveIssue:
		if step == moveSending {
			return nil
		}
		if step == movePreviewing {
			return [][]helplayout.HelpItem{{
				{Key: "enter", Description: "move"},
				{Key: "esc", Description: "back"},
			}}
		}
		return [][]helplayout.HelpItem{{
			{Key: "↑↓", Description: "choose"},
			{Key: "enter", Description: "preview"},
			{Key: "esc", Description: "cancel"},
		}}
	case modalDiscardComment, modalDiscardNewIssue, modalDiscardEdit, modalDiscardCronJob:
		return [][]helplayout.HelpItem{{
			{Key: "y", Description: "discard"},
			{Key: "n/esc", Description: "keep editing"},
		}}
	}
	return nil
}

// modalFirstHelpRows is for views that cannot hold the Move form.
func modalFirstHelpRows(kind modalKind, fallback [][]helplayout.HelpItem) [][]helplayout.HelpItem {
	if kind != modalNone {
		return modalHelpRows(kind, movePicking)
	}
	return fallback
}

func renderAuxiliaryFooter(m Model, ordinary string) string {
	if rows := modalFirstHelpRows(m.modal, nil); rows != nil {
		return renderFooterHelpTable(rows, m.width)
	}
	return subtleStyle.Render(ordinary)
}

func globalHelpRows() [][]helplayout.HelpItem {
	return [][]helplayout.HelpItem{{
		{Key: "?", Description: "help"},
		{Key: "q", Description: "quit"},
	}}
}

func renderFooterHelpTable(rows [][]helplayout.HelpItem, width int) string {
	innerWidth := titleBarInnerWidth(width)
	body := helprender.RenderHelpTable(
		convertAndReflowHelpRows(rows, innerWidth),
		helprender.Styles{
			Key:         helpKeyStyle,
			Description: helpDescStyle,
			BorderColor: lipgloss.LightDark(activeHasDarkBackground)(
				lipgloss.Color("248"), lipgloss.Color("242")),
		},
	)
	if body == "" {
		return footerBarStyle.Render(padToWidth("", innerWidth))
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		lines[i] = footerBarStyle.Render(padToWidth(line, innerWidth))
	}
	return strings.Join(lines, "\n")
}

func helpLines(rows [][]helplayout.HelpItem, width int) int {
	innerWidth := titleBarInnerWidth(width)
	lines := len(convertAndReflowHelpRows(rows, innerWidth))
	if lines < 1 {
		return 1
	}
	return lines
}

func convertAndReflowHelpRows(
	rows [][]helplayout.HelpItem,
	width int,
) [][]helplayout.HelpItem {
	return helplayout.ReflowRows(rows, width, helprender.ColumnGap)
}

func (m Model) activeModalHelpRows() [][]helplayout.HelpItem {
	if m.modal != modalCronAction {
		return modalHelpRows(m.modal, m.move.step())
	}
	switch a := m.cron.action; {
	case a.request():
		return [][]helplayout.HelpItem{{{Key: "y", Description: "send/retry"}, {Key: "n/esc", Description: "dismiss"}}}
	case a.archiving():
		return [][]helplayout.HelpItem{{{Key: "y", Description: a.dialogVerbLower()}, {Key: "n/esc", Description: "cancel"}}}
	case a.allowDiscard:
		return [][]helplayout.HelpItem{{{Key: "y", Description: "resume"}, {Key: "d", Description: "discard missed"}, {Key: "n/esc", Description: "cancel"}}}
	}
	return [][]helplayout.HelpItem{{{Key: "y", Description: "resume"}, {Key: "n/esc", Description: "cancel"}}}
}
