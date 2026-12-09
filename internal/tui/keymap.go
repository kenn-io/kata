package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"
)

// keymap is the single source of truth for keybindings. The help view
// reads from this same value so rendered help stays in lockstep with
// what Update actually handles.
type keymap struct {
	Tabs                                                         key
	Help, Quit                                                   key
	Projects, Inbox, Daemons, Federation, Credentials, Attention key
	ToggleLayout                                                 key
	Up, Down, PageUp, PageDown, Home, End                        key
	ScrollUp, ScrollDown                                         key
	Open, NewIssue, NewChild, Search                             key
	ToggleIssueView                                              key
	ExpandCollapse, Expand, Collapse, ExpandAll                  key
	SortChildren                                                 key
	FilterStatus, FilterForm, ClearFilters, DaemonSearch         key
	Close, CloseWithEvidence, Reopen, Undo                       key
	SetDates, Delete, MoveIssue, SetRecurrence                   key
	NextTab, PrevTab, JumpRef, Back                              key
	EditBody, NewComment                                         key
	ReplyComment, NextCommentLink, PrevCommentLink               key
	SetParent, AddBlocker, AddLink                               key
	AddLabel, RemoveLabel, AssignOwner, ClearOwner               key
	TimedAssignment                                              key
	SetPriority                                                  key
	UploadAttachment, SaveAttachment, UnlinkAttachment           key
}

// key is a binding plus its human label. matches() compares against the
// canonical string Bubble Tea reports for a KeyMsg.
type key struct {
	Keys    []string
	Help    string
	Display string
}

// newKeymap returns the spec §7.3 bindings.
func newKeymap() keymap {
	return keymap{
		Tabs:         key{Keys: []string{"1", "2", "3", "4"}, Help: "switch tab (Tab/Shift+Tab in lists)", Display: "1-4"},
		Help:         key{Keys: []string{"?"}, Help: "help"},
		Quit:         key{Keys: []string{"q", "ctrl+c"}, Help: "quit"},
		Projects:     key{Keys: []string{"P"}, Help: "projects"},
		Inbox:        key{Keys: []string{"I"}, Help: "inbox"},
		Daemons:      key{Keys: []string{"D"}, Help: "daemons"},
		Federation:   key{Keys: []string{"F"}, Help: "federation"},
		Attention:    key{Keys: []string{"T"}, Help: "attention"},
		Credentials:  key{Keys: []string{"C"}, Help: "credentials"},
		ToggleLayout: key{Keys: []string{"L"}, Help: "toggle layout"},
		// Up/Down are the section-cursor bindings: in the detail view
		// they move the activity tab cursor or the children cursor.
		// ScrollUp/ScrollDown are the document-viewport scroll bindings:
		// in the detail view they slide the whole detail document one
		// line at a time. The list view binds both pairs to the same
		// cursor handler so existing j/k + arrow ergonomics survive.
		Up:         key{Keys: []string{"k"}, Help: "up"},
		Down:       key{Keys: []string{"j"}, Help: "down"},
		ScrollUp:   key{Keys: []string{"up", "ctrl+p"}, Help: "scroll up", Display: "up/C-p"},
		ScrollDown: key{Keys: []string{"down", "ctrl+n"}, Help: "scroll down", Display: "down/C-n"},
		PageUp:     key{Keys: []string{"pgup", "alt+v", "meta+v"}, Help: "page up", Display: "pgup/M-v"},
		PageDown:   key{Keys: []string{"pgdown", "ctrl+v"}, Help: "page down", Display: "pgdown/C-v"},
		Home:       key{Keys: []string{"g", "ctrl+alt+<", "ctrl+alt+shift+,", "ctrl+meta+<", "ctrl+shift+meta+,"}, Help: "first", Display: "g/C-M-<"},
		End:        key{Keys: []string{"G", "ctrl+alt+>", "ctrl+alt+shift+.", "ctrl+meta+>", "ctrl+shift+meta+."}, Help: "last", Display: "G/C-M->"},
		Open:       key{Keys: []string{"enter"}, Help: "open detail"},
		NewIssue:   key{Keys: []string{"n"}, Help: "new issue (form)"},
		NewChild:   key{Keys: []string{"N"}, Help: "new child"},
		ToggleIssueView: key{
			Keys: []string{"v"}, Help: "toggle flat/nested view",
		},
		// Bubble Tea v2 reports the space bar as "space" (v1 reported
		// a literal " ").
		ExpandCollapse: key{Keys: []string{"space"}, Help: "expand/collapse"},
		Expand:         key{Keys: []string{"right"}, Help: "expand"},
		Collapse:       key{Keys: []string{"left"}, Help: "collapse"},
		ExpandAll:      key{Keys: []string{"E"}, Help: "expand/collapse all"},
		SortChildren:   key{Keys: []string{"o"}, Help: "cycle child order"},
		Search:         key{Keys: []string{"/"}, Help: "search"},
		FilterStatus:   key{Keys: []string{"s"}, Help: "cycle status filter"},
		FilterForm:     key{Keys: []string{"f"}, Help: "filter (form)"},
		// Plan 8 commit 5a: the o key (filter by owner) was subsumed
		// by the f filter modal. The s/ /c keys stay as cheap paths
		// for common single-axis gestures (Q6 hybrid).
		// Label filter is intentionally absent from v1 of the modal:
		// the Issue projection drops Labels (Task 3 wire-vs-spec
		// adaptation #1), so a TUI label filter could not actually
		// narrow the displayed list. Plan 8 commit 5b will add the
		// daemon LabelsByIssues hook + the Labels axis.
		ClearFilters:      key{Keys: []string{"c"}, Help: "clear filters"},
		DaemonSearch:      key{Keys: []string{"ctrl+t"}, Help: "daemon search (in /)"},
		Close:             key{Keys: []string{"x"}, Help: "close"},
		CloseWithEvidence: key{Keys: []string{"V"}, Help: "close with evidence"},
		Reopen:            key{Keys: []string{"r"}, Help: "reopen"},
		Undo:              key{Keys: []string{"u"}, Help: "undo last issue action"},
		SetDates:          key{Keys: []string{"d"}, Help: "set dates"},
		Delete:            key{Keys: []string{"X"}, Help: "delete issue"},
		MoveIssue:         key{Keys: []string{"M"}, Help: "move to another project"},
		SetRecurrence:     key{Keys: []string{"O"}, Help: "set repeat"},
		NextTab:           key{Keys: []string{"tab", "ctrl+j"}, Help: "next tab", Display: "tab/C-j"},
		PrevTab:           key{Keys: []string{"shift+tab", "ctrl+k"}, Help: "prev tab", Display: "shift+tab/C-k"},
		JumpRef:           key{Keys: []string{"enter"}, Help: "jump to referenced issue"},
		Back:              key{Keys: []string{"esc", "backspace"}, Help: "back"},
		EditBody:          key{Keys: []string{"e"}, Help: "edit body"},
		NewComment:        key{Keys: []string{"c"}, Help: "new comment"},
		ReplyComment:      key{Keys: []string{"R"}, Help: "typed reply to selected comment"},
		NextCommentLink:   key{Keys: []string{"]"}, Help: "next comment link"},
		PrevCommentLink:   key{Keys: []string{"["}, Help: "previous comment link"},
		SetParent:         key{Keys: []string{"p"}, Help: "set parent"},
		AddBlocker:        key{Keys: []string{"b"}, Help: "add blocker"},
		AddLink:           key{Keys: []string{"l"}, Help: "add related"},
		AddLabel:          key{Keys: []string{"+"}, Help: "add label"},
		RemoveLabel:       key{Keys: []string{"-"}, Help: "remove label"},
		AssignOwner:       key{Keys: []string{"a"}, Help: "assign owner"},
		ClearOwner:        key{Keys: []string{"A"}, Help: "clear owner"},
		TimedAssignment:   key{Keys: []string{"t"}, Help: "timed assignment"},
		SetPriority:       key{Keys: []string{"!"}, Help: "set priority"},
		UploadAttachment:  key{Keys: []string{"U"}, Help: "upload attachment"},
		SaveAttachment:    key{Keys: []string{"w"}, Help: "save attachment to a file"},
		UnlinkAttachment:  key{Keys: []string{"delete", "backspace"}, Help: "unlink attachment"},
	}
}

// matches reports whether msg is one of k's bound keys.
func (k key) matches(msg tea.KeyPressMsg) bool {
	if msg.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModMeta) != 0 {
		return slices.Contains(k.Keys, msg.Keystroke())
	}
	return slices.Contains(k.Keys, msg.String())
}
