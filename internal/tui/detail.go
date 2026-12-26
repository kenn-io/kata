package tui

import (
	"context"
	"slices"
	"time"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/tui/tuiclient"

	tea "charm.land/bubbletea/v2"
)

// detailTab names which sub-tab the detail view is rendering.
type detailTab int

const (
	tabComments detailTab = iota
	tabEvents
	tabLinks
)

// detailTabCount is the modulus for the tab cycle.
const detailTabCount = 3

type detailFocus int

const (
	focusActivity detailFocus = iota
	focusChildren
	focusAttachments
)

// detailNavCap caps the nav stack at 1 prior entry — current + prior =
// 2 levels per the plan's "2-element stack." Jumping from level 2 is
// a no-op; Esc still pops back to level 1.
const detailNavCap = 1

type uidDisplayFormat int

const (
	uidDisplayNone uidDisplayFormat = iota
	uidDisplayShort
	uidDisplayFull
)

// detailAPI is the subset of *Client the detail view needs. Mirrors
// listAPI so detail_test.go can drive Update with a fake. ref is a
// short_id, qualified short_id, or 26-char ULID — the daemon's path
// resolver and issue-filtered history query accept all three.
type detailAPI interface {
	GetIssueDetail(ctx context.Context, projectID int64, ref string) (*tuiclient.IssueDetail, error)
	ListComments(ctx context.Context, projectID int64, ref string) ([]tuiclient.CommentEntry, error)
	ListEvents(ctx context.Context, projectID int64, ref string) ([]tuiclient.EventLogEntry, error)
	ListLinks(ctx context.Context, projectID int64, ref string) ([]tuiclient.LinkEntry, error)
	Close(ctx context.Context, projectID int64, ref, actor string) (*tuiclient.MutationResp, error)
	AddLabel(
		ctx context.Context, projectID int64, ref, label, actor string,
	) (*tuiclient.MutationResp, error)
	RemoveLabel(
		ctx context.Context, projectID int64, ref, label, actor string,
	) (*tuiclient.MutationResp, error)
	Assign(
		ctx context.Context, projectID int64, ref, owner, actor string,
	) (*tuiclient.MutationResp, error)
	ClaimTimedAssignment(
		ctx context.Context, projectID int64, ref, actor string, ttl time.Duration,
	) (*tuiclient.MutationResp, error)
	SetPriority(
		ctx context.Context, projectID int64, ref string, priority *int64, actor string,
	) (*tuiclient.MutationResp, error)
	AddLink(
		ctx context.Context, projectID int64, ref string, body tuiclient.LinkBody, actor string,
	) (*tuiclient.MutationResp, error)
	EditBody(
		ctx context.Context, projectID int64, ref, body, actor string, expectedContentRevision *int64,
	) (*tuiclient.MutationResp, error)
	AddComment(
		ctx context.Context, projectID int64, ref, body, actor, idempotencyKey string,
	) (*tuiclient.MutationResp, error)
}

// detailModel owns detail-view state. activeTab + tabCursor address
// the highlighted row; navStack holds the prior detailModel so Esc
// pops back to the issue the user jumped from. scopePID and scope-
// flags carry the project_id used for jump fetches. modal/status/actor
// support the Task 9 mutation path: modal is the inline label/owner/
// link prompt, status is the one-shot toast text (Task 12 will swap to
// timed expiry), and actor is the user identity threaded into mutations.
//
// gen is the detail-open generation: it increments every time the user
// opens or jumps to a different issue. Every async fetch and detail-
// originated mutation captures the current gen at dispatch time, and
// applyFetched/applyMutation discard messages whose gen no longer
// matches so an in-flight response cannot pollute a different issue.
//
// commentsLoading / eventsLoading / linksLoading and their per-tab
// error siblings drive the per-tab placeholders ("(loading...)" /
// "comments: <err>") so the user can tell whether an empty tab is the
// daemon still working or a real failure they should react to.
type detailModel struct {
	reads *detailReadBatch
	// readRef is the ref the current reads target. It lets a pane restart
	// reads before its first issue response, such as a pending link jump.
	readRef       string
	issue         *tuiclient.Issue
	parent        *tuiclient.IssueRef
	children      []tuiclient.Issue
	recurrence    *recurrenceclient.View
	recurrenceErr error
	detailFocus   detailFocus
	loading       bool
	bodyLoadErr   bool
	err           error
	gen           int64
	fetchSeq      detailFetchSequences
	activeTab     detailTab
	scroll        int // unified viewport offset in document lines
	tabCursor     int // active-tab row cursor
	childCursor   int
	// attachmentsEnabled mirrors the daemon capability, set by Model. While
	// false the Attachments section does not exist for this model.
	attachmentsEnabled bool
	attachmentCursor   int
	comments           []tuiclient.CommentEntry
	commentLinkCursor  int
	selectedCommentUID string
	events             []tuiclient.EventLogEntry
	links              []tuiclient.LinkEntry
	commentsLoading    bool
	eventsLoading      bool
	linksLoading       bool
	commentsErr        error
	eventsErr          error
	linksErr           error
	navStack           []detailModel
	scopePID           int64
	allProjects        bool
	actor              string
	status             string
	// tabExplicit tracks whether the user has manually selected the
	// active activity tab. False on a fresh detail open; flipped to
	// true the first time the tab cycler runs. applyFetched uses this
	// to auto-pick the first non-empty activity tab on initial load
	// (so a Comments(0)+Events(N) issue lands on Events) without
	// stomping a user choice when a late-arriving fetch resolves.
	tabExplicit bool
	// lastTermWidth / lastTermHeight cache the most recent terminal
	// dimensions seen by Model.routeTopLevel's WindowSizeMsg handler.
	// viewportDims reads them to compute the visible-row count for
	// page-step sizing and reveal-cursor math, and to clamp dm.scroll
	// against the document's rendered max start so overscrolling past
	// EOF can't let the offset grow unbounded.
	lastTermWidth  int
	lastTermHeight int
	// lastDetail* caches the actual detail viewport when the model can compute
	// it (notably split-pane mode, where the detail pane is narrower/shorter
	// than the terminal). When unset, viewport math falls back to the
	// stacked full-terminal calculation.
	lastDetailWidth  int
	lastDetailHeight int
	lastDetailSplit  bool
	uidFormat        uidDisplayFormat
	// footer mirrors the Model's footer inputs, refreshed before and after
	// every Update, so stacked viewport math counts the footer the view draws.
	footer detailFooter
	// dm.modal was removed in M3b — the M3a/b input infrastructure on
	// Model.input owns inline label/owner/link prompts now.
}

type detailFetchSequences struct {
	issue    uint64
	comments uint64
	events   uint64
	links    uint64
}

// newDetailModel returns a zeroed detailModel.
func newDetailModel() detailModel { return detailModel{reads: &detailReadBatch{}} }

// cloneDetailModel returns a snapshot that shares no mutable issue, slice, or
// event-payload state with dm. Error values are retained by interface because
// detail errors are immutable once installed.
func cloneDetailModel(dm detailModel) detailModel {
	cloned := dm
	cloned.reads = &detailReadBatch{canceled: dm.reads != nil && dm.reads.canceled}
	cloned.issue = cloneIssue(dm.issue)
	if dm.parent != nil {
		parent := *dm.parent
		cloned.parent = &parent
	}
	cloned.children = cloneIssues(dm.children)
	cloned.comments = append([]tuiclient.CommentEntry(nil), dm.comments...)
	cloned.events = cloneEventLogEntries(dm.events)
	cloned.links = append([]tuiclient.LinkEntry(nil), dm.links...)
	if dm.navStack != nil {
		cloned.navStack = make([]detailModel, len(dm.navStack))
		for i := range dm.navStack {
			cloned.navStack[i] = cloneDetailModel(dm.navStack[i])
		}
	}
	return cloned
}

// invalidated retains navigation state while fetched relations wait for a refetch.
func (dm detailModel) invalidated() detailModel {
	if dm.issue == nil {
		return dm
	}
	dm.cancelReads()
	dm.parent, dm.children, dm.comments, dm.events, dm.links = nil, nil, nil, nil, nil
	dm.loading, dm.commentsLoading, dm.eventsLoading, dm.linksLoading = true, true, true, true
	dm.bodyLoadErr = false
	return dm
}

func cloneIssue(issue *tuiclient.Issue) *tuiclient.Issue {
	if issue == nil {
		return nil
	}
	cloned := *issue
	cloned.ClosedReason = cloneString(issue.ClosedReason)
	cloned.Owner = cloneString(issue.Owner)
	cloned.ClosedAt = cloneTime(issue.ClosedAt)
	cloned.DeletedAt = cloneTime(issue.DeletedAt)
	cloned.Labels = append([]string(nil), issue.Labels...)
	if issue.Parent != nil {
		parent := *issue.Parent
		cloned.Parent = &parent
	}
	if issue.ChildCounts != nil {
		counts := *issue.ChildCounts
		cloned.ChildCounts = &counts
	}
	cloned.Blocks = append([]tuiclient.LinkPeer(nil), issue.Blocks...)
	cloned.BlockedBy = append([]tuiclient.LinkPeer(nil), issue.BlockedBy...)
	cloned.Related = append([]tuiclient.LinkPeer(nil), issue.Related...)
	if issue.Priority != nil {
		priority := *issue.Priority
		cloned.Priority = &priority
	}
	return &cloned
}

func cloneIssues(issues []tuiclient.Issue) []tuiclient.Issue {
	if issues == nil {
		return nil
	}
	cloned := make([]tuiclient.Issue, len(issues))
	for i := range issues {
		cloned[i] = *cloneIssue(&issues[i])
	}
	return cloned
}

func cloneEventLogEntries(events []tuiclient.EventLogEntry) []tuiclient.EventLogEntry {
	if events == nil {
		return nil
	}
	cloned := make([]tuiclient.EventLogEntry, len(events))
	for i, event := range events {
		cloned[i] = event
		cloned[i].IssueShortID = cloneString(event.IssueShortID)
		cloned[i].RelatedIssueShortID = cloneString(event.RelatedIssueShortID)
		cloned[i].Payload = cloneEventPayload(event.Payload)
	}
	return cloned
}

func cloneEventPayload(payload map[string]any) map[string]any {
	if payload == nil {
		return nil
	}
	cloned := make(map[string]any, len(payload))
	for key, value := range payload {
		cloned[key] = cloneEventPayloadValue(value)
	}
	return cloned
}

func cloneEventPayloadValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneEventPayload(value)
	case []any:
		cloned := make([]any, len(value))
		for i := range value {
			cloned[i] = cloneEventPayloadValue(value[i])
		}
		return cloned
	default:
		return value
	}
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// Update routes detail-view messages: keys and the four fetch results.
// After M3b the dm.modal in-place input was retired; the panel-local
// prompt lives on Model.input and is dispatched at the Model level,
// so dm.Update no longer has a "modal active" branch.
func (dm detailModel) Update(msg tea.Msg, km keymap, api detailAPI) (detailModel, tea.Cmd) {
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		return dm.handleKey(m, km, api)
	case mutationDoneMsg:
		return dm.applyMutation(m, api)
	case detailFetchedMsg, commentsFetchedMsg, eventsFetchedMsg, linksFetchedMsg:
		return dm.applyFetched(msg), nil
	}
	return dm, nil
}

// applyFetched seeds dm with the payload from one of the four fetched-
// messages. Per-tab errors land on dm.commentsErr/eventsErr/linksErr
// so the user can tell which tab failed; the detail-issue error still
// rides dm.err because it gates the entire view. Messages whose gen
// does not match dm.gen are dropped so an in-flight fetch cannot
// pollute a different issue after Esc + reopen or an Enter-jump to a
// referenced issue.
//
// After per-tab payloads land, autoSelectActivityTab promotes the
// active tab to the first non-empty one — but only when the user has
// not yet picked a tab manually (dm.tabExplicit). This keeps the
// initial-load Comments(0) → Events(N) jump from pulling focus away
// once the user has cycled tabs themselves.
func (dm detailModel) applyFetched(msg tea.Msg) detailModel {
	dm, _ = dm.applyFetchedIfFresh(msg)
	return dm
}

const bodyNotLoadedStatus = "description not loaded yet"

// applyFetchedIfFresh applies a generation-matched result only when no newer
// request for the same component has already completed. requestSeq is assigned
// when a real fetch command is created; zero remains accepted for synthetic
// internal messages and focused model tests that do not represent overlapping
// requests.
func (dm detailModel) applyFetchedIfFresh(msg tea.Msg) (detailModel, bool) {
	if !dm.acceptReadResult(msg) {
		return dm, false
	}
	switch m := msg.(type) {
	case detailFetchedMsg:
		if m.gen != dm.gen || detailFetchResultIsOlder(m.requestSeq, dm.fetchSeq.issue) {
			return dm, false
		}
		dm.fetchSeq.issue = newestDetailFetchSeq(dm.fetchSeq.issue, m.requestSeq)
		dm.loading = false
		selectedAttachment := dm.selectedAttachmentID()
		if m.issue != nil {
			dm.issue = m.issue
			dm.recurrence = m.recurrence
			dm.recurrenceErr = m.recurrenceErr
			if (!m.issue.BodyOmitted || m.issue.Body != "") && dm.status == statusStyle.Render(bodyNotLoadedStatus) {
				dm.status = ""
			}
		}
		dm.parent = m.parent
		dm.children = m.children
		dm = dm.clampChildFocus().keepAttachmentCursor(selectedAttachment)
		dm.bodyLoadErr = m.err != nil
		dm.err = mergeErr(dm.err, m.err)
	case commentsFetchedMsg:
		if m.gen != dm.gen || detailFetchResultIsOlder(m.requestSeq, dm.fetchSeq.comments) {
			return dm, false
		}
		dm.fetchSeq.comments = newestDetailFetchSeq(dm.fetchSeq.comments, m.requestSeq)
		dm.commentsLoading = false
		selectedUID := ""
		if dm.activeTab == tabComments && dm.tabCursor >= 0 && dm.tabCursor < len(dm.comments) {
			selectedUID = dm.comments[dm.tabCursor].UID
		}
		wasVisible := false
		if dm.issue != nil && selectedUID != "" && dm.detailFocus == focusActivity && dm.selectedCommentUID == "" {
			if width, visible, ok := dm.viewportDims(); ok {
				_, anchors := dm.detailDocumentLines(width, dm.scrollChrome())
				wasVisible = anchors.tabCursor >= dm.scroll && anchors.tabCursor < dm.scroll+visible
			}
		}
		dm.comments = threadOrder(m.comments)
		selectedFound := false
		if selectedUID != "" && m.err == nil {
			if index := slices.IndexFunc(dm.comments, func(c tuiclient.CommentEntry) bool { return c.UID == selectedUID }); index >= 0 {
				dm.tabCursor = index
				selectedFound = true
			}
		}
		dm.commentsErr = m.err
		dm = dm.autoSelectActivityTab()
		if wasVisible && selectedFound {
			dm = dm.revealCursor()
		}
	case eventsFetchedMsg:
		if m.gen != dm.gen || detailFetchResultIsOlder(m.requestSeq, dm.fetchSeq.events) {
			return dm, false
		}
		dm.fetchSeq.events = newestDetailFetchSeq(dm.fetchSeq.events, m.requestSeq)
		dm.eventsLoading = false
		dm.events = m.events
		dm.eventsErr = m.err
		dm = dm.autoSelectActivityTab()
	case linksFetchedMsg:
		if m.gen != dm.gen || detailFetchResultIsOlder(m.requestSeq, dm.fetchSeq.links) {
			return dm, false
		}
		dm.fetchSeq.links = newestDetailFetchSeq(dm.fetchSeq.links, m.requestSeq)
		dm.linksLoading = false
		dm.links = m.links
		dm.linksErr = m.err
		dm = dm.autoSelectActivityTab()
	default:
		return dm, false
	}
	return dm.applyPendingCommentNavigation(), true
}

func (dm detailModel) applyPendingCommentNavigation() detailModel {
	if dm.selectedCommentUID == "" || dm.issue == nil || dm.loading || dm.commentsLoading || dm.commentsErr != nil {
		return dm
	}
	for i, comment := range dm.comments {
		if comment.UID != dm.selectedCommentUID {
			continue
		}
		dm.tabCursor = i
		dm.activeTab = tabComments
		dm.tabExplicit = true
		dm.detailFocus = focusActivity
		dm = dm.revealCursor()
		break
	}
	dm.selectedCommentUID = ""
	return dm
}

func detailFetchResultIsOlder(requestSeq, appliedSeq uint64) bool {
	return requestSeq != 0 && requestSeq < appliedSeq
}

func newestDetailFetchSeq(appliedSeq, requestSeq uint64) uint64 {
	if requestSeq > appliedSeq {
		return requestSeq
	}
	return appliedSeq
}

// autoSelectActivityTab picks the first non-empty activity tab the
// first time fetches resolve, in order Comments → Events → Links. It
// is a no-op once the user has cycled tabs (dm.tabExplicit) so an
// in-flight fetch cannot yank focus off the user's choice. When all
// tabs are empty the active tab keeps its default so the placeholder
// strip (`[ Comments (0) ]`) still reads naturally. The tabCursor
// resets only when the active tab actually changes — an unrelated
// late fetch (e.g., links arriving after the user already scrolled
// the comments tab) must not pull the cursor back to the top
// (roborev #17155 finding 3).
func (dm detailModel) autoSelectActivityTab() detailModel {
	if dm.tabExplicit {
		return dm
	}
	prev := dm.activeTab
	switch {
	case len(dm.comments) > 0:
		dm.activeTab = tabComments
	case len(dm.events) > 0:
		dm.activeTab = tabEvents
	case len(dm.links) > 0:
		dm.activeTab = tabLinks
	}
	if dm.activeTab != prev {
		dm.tabCursor = 0
	}
	return dm
}

// mergeErr keeps the last non-nil error so a successful fetch on one
// tab does not clear an earlier failure on another. Today only the
// detail-issue fetch path uses this; the per-tab errors live on their
// own dm fields.
func mergeErr(prev, next error) error {
	if next != nil {
		return next
	}
	return prev
}

// handleKey dispatches detail bindings. The function is intentionally a
// thin router: navigation keys live here directly, mutation keys defer
// to handleMutationKey so the cyclomatic budget (≤8) holds.
func (dm detailModel) handleKey(
	msg tea.KeyPressMsg, km keymap, api detailAPI,
) (detailModel, tea.Cmd) {
	if next, cmd, ok := dm.handleNavKey(msg, km, api); ok {
		return next, cmd
	}
	if next, cmd, ok := dm.handleMutationKey(msg, km, api); ok {
		return next, cmd
	}
	return dm, nil
}

// handleNavKey processes the navigation/cursor/scroll/tab bindings.
// Returns ok=true when the key was consumed; handleKey forwards to
// handleMutationKey otherwise.
//
// PageUp/PageDown are the dedicated body-scroll keys: they always
// move dm.scroll regardless of focus, so a long issue body can be
// skimmed even while the cursor is on a populated activity tab or
// the children list. j/k stays bound to the focused section's cursor
// (tab cursor in activity, child cursor in children) — without a
// dedicated key the body scroll path was unreachable in practice
// because the events tab almost always has at least one row.
func (dm detailModel) handleNavKey(
	msg tea.KeyPressMsg, km keymap, api detailAPI,
) (detailModel, tea.Cmd, bool) {
	switch {
	case (km.PrevCommentLink.matches(msg) || km.NextCommentLink.matches(msg)) && dm.activeTab == tabComments && dm.detailFocus == focusActivity:
		if km.PrevCommentLink.matches(msg) {
			dm.commentLinkCursor--
		} else {
			dm.commentLinkCursor++
		}
		return dm, nil, true
	case km.NextTab.matches(msg):
		return dm.cycleDetailFocus(1).revealCursor(), nil, true
	case km.PrevTab.matches(msg):
		return dm.cycleDetailFocus(-1).revealCursor(), nil, true
	case km.PageUp.matches(msg):
		return dm.pageScrollUp(), nil, true
	case km.PageDown.matches(msg):
		return dm.pageScrollDown(), nil, true
	case km.Home.matches(msg):
		dm.scroll = 0
		return dm, nil, true
	case km.End.matches(msg):
		return dm.scrollViewportToEnd(), nil, true
	case km.ScrollUp.matches(msg):
		return dm.scrollViewportBy(-1), nil, true
	case km.ScrollDown.matches(msg):
		return dm.scrollViewportBy(1), nil, true
	case km.Up.matches(msg):
		next, moved := dm.handleUp()
		if moved {
			next = next.revealCursor()
		}
		return next, nil, true
	case km.Down.matches(msg):
		next, moved := dm.handleDown()
		if moved {
			next = next.revealCursor()
		}
		return next, nil, true
	case km.Open.matches(msg):
		next, cmd := dm.handleEnter(api)
		return next, cmd, true
	case km.Back.matches(msg):
		next, cmd := dm.handleBack()
		if next.gen != dm.gen && api != nil {
			cmd = next.refetch(api)
		}
		return next, cmd, true
	default:
		return dm, nil, false
	}
}

// scrollViewportBy slides the detail viewport `delta` rows. Negative
// scrolls up, positive down. The result is clamped to [0, maxStart]
// against the unified document the renderer will draw.
func (dm detailModel) scrollViewportBy(delta int) detailModel {
	width, visible, ok := dm.viewportDims()
	dm.scroll += delta
	if dm.scroll < 0 {
		dm.scroll = 0
	}
	if !ok {
		return dm
	}
	docLines, _ := dm.detailDocumentLines(width, dm.scrollChrome())
	if maxStart := viewportMaxStart(len(docLines), visible); dm.scroll > maxStart {
		dm.scroll = maxStart
	}
	return dm
}

// scrollViewportToEnd uses the same document and visible-row calculation as
// incremental scrolling, so a boundary key lands on the final rendered page.
func (dm detailModel) scrollViewportToEnd() detailModel {
	width, visible, ok := dm.viewportDims()
	if !ok {
		return dm
	}
	docLines, _ := dm.detailDocumentLines(width, dm.scrollChrome())
	dm.scroll = viewportMaxStart(len(docLines), visible)
	return dm
}

// pageScrollUp / pageScrollDown step by one viewport-minus-overlap so
// PgUp/PgDn jump a page while keeping a couple of rows of context
// across the seam. Falls back to a fixed step when terminal dimensions
// haven't been observed yet (cold start before the first WindowSizeMsg).
func (dm detailModel) pageScrollUp() detailModel {
	return dm.scrollViewportBy(-dm.pageStep())
}

func (dm detailModel) pageScrollDown() detailModel {
	return dm.scrollViewportBy(dm.pageStep())
}

// detailPageOverlap is the row count kept visible across a page step
// so the user retains context. Same intent as a "less"-style page key.
const detailPageOverlap = 2

// detailFallbackPageStep is the page size used when terminal
// dimensions are unknown (initial dispatch before WindowSizeMsg).
const detailFallbackPageStep = 8

func (dm detailModel) pageStep() int {
	_, visible, ok := dm.viewportDims()
	if !ok || visible <= detailPageOverlap {
		return detailFallbackPageStep
	}
	return visible - detailPageOverlap
}

// viewportDims returns the width and visible-row count of the detail
// document viewport using the most recent terminal dimensions seen by
// Update. In split mode the cached lastDetailWidth/Height already
// record the pane's inner area; in stacked mode visible rows equal
// terminal height minus the title bar, info line, and footer.
func (dm detailModel) viewportDims() (width, visible int, ok bool) {
	if dm.lastDetailSplit && dm.lastDetailWidth > 0 && dm.lastDetailHeight > 0 {
		return dm.lastDetailWidth, dm.lastDetailHeight, true
	}
	if dm.lastTermWidth <= 0 || dm.lastTermHeight <= 0 {
		return 0, 0, false
	}
	if dm.lastTermHeight < listMinHeight {
		return dm.lastTermWidth, max(dm.lastTermHeight-1, 0), true
	}
	helpRows := detailHelpRows(dm, dm.scrollChrome())
	footerLines := helpLines(helpRows, dm.lastTermWidth)
	visible = max(dm.lastTermHeight-2-1-footerLines, 1)
	return dm.lastTermWidth, visible, true
}

// scrollChrome returns the chrome subset that affects document line
// count (notably the all-projects metadata row). It carries the same
// scope identity the View call sees so scroll math doesn't drift from
// the rendered layout.
func (dm detailModel) scrollChrome() viewChrome {
	return viewChrome{scope: scope{
		allProjects: dm.allProjects,
		projectID:   dm.scopePID,
	}, deleteHidden: dm.footer.deleteHidden, writesHidden: dm.footer.writesHidden, undoAvailable: dm.footer.undoAvailable}
}

// detailFooter is the Model state that decides which hints the detail footer
// draws.
type detailFooter struct {
	deleteHidden, writesHidden, undoAvailable bool
}

// revealCursor scrolls the viewport so the focused section's cursor
// (children or active activity tab) is visible. A no-op when the
// cursor is already in the window or terminal dims aren't known yet.
// Called after Tab/section-cursor moves so the user always sees the
// row they're acting on.
func (dm detailModel) revealCursor() detailModel {
	width, visible, ok := dm.viewportDims()
	if !ok {
		return dm
	}
	docLines, anchors := dm.detailDocumentLines(width, dm.scrollChrome())
	row := -1
	switch dm.detailFocus {
	case focusChildren:
		row = anchors.childCursor
	case focusAttachments:
		row = anchors.attachmentCursor
	case focusActivity:
		row = anchors.tabCursor
		// When the active tab has no entries yet (loading / error /
		// empty placeholder), pin the activity header to the top of
		// the viewport so the user knows where focus landed.
		if row < 0 && anchors.activity >= 0 {
			row = anchors.activity - 1
		}
	}
	if row < 0 {
		return dm
	}
	dm.scroll = scrollToReveal(dm.scroll, row, visible, len(docLines))
	return dm
}

// handleUp moves the section cursor (children or active activity tab)
// up by one. When there is no section cursor — no children and no
// activity rows — j/k spills to viewport scroll so the binding never
// feels dead. The bool return reports whether a section cursor moved
// (or stayed put on a populated section); false means the call
// scrolled the viewport instead. handleNavKey uses that signal to
// skip revealCursor on the scroll path — otherwise revealCursor would
// pin the activity header back into view and undo the scroll.
// ↑/↓ have their own scroll handlers wired in handleNavKey.
func (dm detailModel) handleUp() (detailModel, bool) {
	if dm.detailFocus == focusAttachments {
		if dm.attachmentCursor > 0 {
			dm.attachmentCursor--
		}
		return dm, true
	}
	if dm.detailFocus == focusChildren {
		if dm.childCursor > 0 {
			dm.childCursor--
		}
		return dm, true
	}
	if dm.activeRowCount() > 0 {
		if dm.tabCursor > 0 {
			dm.tabCursor--
		}
		return dm, true
	}
	return dm.scrollViewportBy(-1), false
}

// handleDown moves the section cursor down by one. Clamps at the last
// row; spills to viewport scroll when there is no section cursor —
// see handleUp for the rationale and the bool return contract.
func (dm detailModel) handleDown() (detailModel, bool) {
	if dm.detailFocus == focusAttachments {
		if dm.attachmentCursor < len(dm.attachmentRows())-1 {
			dm.attachmentCursor++
		}
		return dm, true
	}
	if dm.detailFocus == focusChildren {
		if dm.childCursor < len(dm.children)-1 {
			dm.childCursor++
		}
		return dm, true
	}
	if n := dm.activeRowCount(); n > 0 {
		if dm.tabCursor < n-1 {
			dm.tabCursor++
		}
		return dm, true
	}
	return dm.scrollViewportBy(1), false
}

// handleBack pops one level off the nav stack if non-empty, otherwise
// returns popDetailCmd so the top-level Model reverts to viewList.
func (dm detailModel) handleBack() (detailModel, tea.Cmd) {
	if len(dm.navStack) == 0 {
		return dm, popDetailCmd()
	}
	dm.cancelReads()
	prev := cloneDetailModel(dm.navStack[len(dm.navStack)-1])
	prev.navStack = dm.navStack[:len(dm.navStack)-1]
	return prev, nil
}

// handleEnter dispatches the Enter-jump on events/links tabs. The
// comments tab does not navigate. No-op when the api is unwired, the
// stack is at cap, or there is no jump target under the cursor.
//
// Rather than building the new detailModel here, handleEnter emits
// jumpDetailMsg so the top-level Model can allocate the new gen from
// its monotonic m.nextGen counter — see Model.handleJumpDetail. dm is
// returned unchanged because the navStack push and gen advance happen
// at the Model level when it consumes jumpDetailMsg.
func (dm detailModel) handleEnter(api detailAPI) (detailModel, tea.Cmd) {
	if dm.detailFocus == focusAttachments {
		return dm, nil
	}
	if api == nil || len(dm.navStack) >= detailNavCap {
		return dm, nil
	}
	if dm.detailFocus == focusChildren {
		if dm.childCursor < 0 || dm.childCursor >= len(dm.children) {
			return dm, nil
		}
		// A child carries its own numeric project_id (hydrated
		// cross-project on the show response), so route the jump to that
		// project — a child in another project must not resolve under the
		// current parent's project.
		child := dm.children[dm.childCursor]
		return dm, jumpDetailCmd(jumpTargetRef{projectID: child.ProjectID, ref: child.ShortID})
	}
	target, ok := dm.jumpTarget()
	if !ok {
		return dm, nil
	}
	return dm, jumpDetailCmd(target)
}

type detailFocusSlot struct {
	focus detailFocus
	tab   detailTab
}

func (dm detailModel) cycleDetailFocus(delta int) detailModel {
	slots := dm.detailFocusSlots()
	if len(slots) == 0 {
		return dm
	}
	idx := dm.currentFocusSlotIndex(slots)
	if idx < 0 {
		// Focus rests on no stop (the initial activity focus before any
		// activity renders): move onto the first or last stop in render order.
		idx = -1
		if delta < 0 {
			idx = len(slots)
		}
	}
	idx = (idx + delta + len(slots)) % len(slots)
	slot := slots[idx]
	dm.detailFocus = slot.focus
	if slot.focus == focusActivity {
		dm.activeTab = slot.tab
		dm.tabCursor = 0
		dm.tabExplicit = true
	} else {
		dm.childCursor = clampInt(dm.childCursor, 0, len(dm.children)-1)
		dm = dm.clampAttachmentFocus()
	}
	return dm
}

// detailFocusSlots enumerates the focus stops Tab can land on. Children
// slot only appears when there are children; activity slots only appear
// when the activity section is rendered (hasActivity() — covers loaded
// data, in-flight fetches, and errors). Without this gate, a children-
// only issue could Tab into invisible activity states and the cursor
// would silently disappear (roborev #17131 finding 4).
func (dm detailModel) detailFocusSlots() []detailFocusSlot {
	slots := make([]detailFocusSlot, 0, 5)
	if dm.HasAttachments() {
		slots = append(slots, detailFocusSlot{focus: focusAttachments})
	}
	if len(dm.children) > 0 {
		slots = append(slots, detailFocusSlot{focus: focusChildren})
	}
	if dm.hasActivity() {
		slots = append(slots,
			detailFocusSlot{focus: focusActivity, tab: tabComments},
			detailFocusSlot{focus: focusActivity, tab: tabEvents},
			detailFocusSlot{focus: focusActivity, tab: tabLinks},
		)
	}
	return slots
}

func (dm detailModel) currentFocusSlotIndex(slots []detailFocusSlot) int {
	for i, slot := range slots {
		if slot.focus == focusChildren && dm.detailFocus == focusChildren {
			return i
		}
		if slot.focus == focusAttachments && dm.detailFocus == focusAttachments {
			return i
		}
		if slot.focus == focusActivity && dm.detailFocus == focusActivity && slot.tab == dm.activeTab {
			return i
		}
	}
	return -1
}

func (dm detailModel) clampChildFocus() detailModel {
	if len(dm.children) == 0 {
		dm.childCursor = 0
		if dm.detailFocus == focusChildren {
			dm.detailFocus = focusActivity
		}
		return dm
	}
	dm.childCursor = clampInt(dm.childCursor, 0, len(dm.children)-1)
	return dm
}

func clampInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// jumpDetailCmd emits a jumpDetailMsg so Model.handleJumpDetail can
// perform the actual jump (with a fresh monotonic gen). Splitting the
// emit off handleEnter keeps the cmd shape obvious in tests.
func jumpDetailCmd(target jumpTargetRef) tea.Cmd {
	return func() tea.Msg {
		return jumpDetailMsg{
			ref:         target.ref,
			projectID:   target.projectID,
			projectName: target.projectName,
			commentUID:  target.commentUID,
		}
	}
}

// jumpTargetRef identifies a jump destination: the project the target
// lives in (projectID for children, projectName for link peers; both zero
// / empty means "the current detail project") and the ref to resolve
// under that project.
type jumpTargetRef struct {
	projectID   int64
	projectName string
	ref         string
	commentUID  string
}

// jumpTarget returns the destination to jump to from the active tab +
// cursor. Comments tab never jumps. Events tab reads the payload's peer
// short_id (to_short_id / issue_short_id), which is a current-project ref.
// Links tab reads the link's To peer, or the From peer when the link is
// incoming (the link's To side is the current issue) so Enter takes the
// user to the other end of the relation — carrying that peer's project so
// a cross-project link resolves under the peer's own project.
func (dm detailModel) jumpTarget() (jumpTargetRef, bool) {
	current := ""
	currentUID := ""
	if dm.issue != nil {
		current = dm.issue.ShortID
		currentUID = dm.issue.UID
	}
	switch dm.activeTab {
	case tabComments:
		links := dm.commentLinks()
		if len(links) == 0 {
			return jumpTargetRef{}, false
		}
		index := ((dm.commentLinkCursor % len(links)) + len(links)) % len(links)
		link := links[index]
		return jumpTargetRef{ref: link.IssueUID, projectID: link.ProjectID, commentUID: link.UID}, true
	case tabEvents:
		target, ok := eventJumpTarget(dm.events, dm.tabCursor)
		if !ok || target == "" || (current != "" && target == current) {
			return jumpTargetRef{}, false
		}
		return jumpTargetRef{ref: target}, true
	case tabLinks:
		return linkJumpTarget(dm.links, dm.tabCursor, current, currentUID)
	}
	return jumpTargetRef{}, false
}

// activeRowCount is the row count for the active tab.
func (dm detailModel) activeRowCount() int {
	switch dm.activeTab {
	case tabComments:
		return len(dm.comments)
	case tabEvents:
		return len(dm.events)
	case tabLinks:
		return len(dm.links)
	}
	return 0
}

// activeChunks returns the chunk list for the current active tab,
// dispatching to the per-tab chunk builders so the chunks ARE the
// renderable content (cursor markers and styled headers included).
// detailDocumentLines uses these directly — eliminating the second
// markdown pass that the previous implementation paid via
// renderActiveTabFull on top of activeChunks.
//
// width is the rendered width of the tab pane (the same width passed
// to the per-tab renderers).
func (dm detailModel) activeChunks(width int) []entryChunk {
	switch dm.activeTab {
	case tabComments:
		return commentChunks(dm.comments, width, dm.tabCursor,
			tabState{loading: dm.commentsLoading, err: dm.commentsErr, commentLinkCursor: dm.commentLinkCursor})
	case tabEvents:
		return eventChunks(dm.events, width, dm.tabCursor,
			tabState{loading: dm.eventsLoading, err: dm.eventsErr, attachments: dm.currentAttachments()})
	case tabLinks:
		return linkChunks(dm.links, width, dm.tabCursor,
			tabState{loading: dm.linksLoading, err: dm.linksErr})
	}
	return nil
}

// popDetailCmd emits popDetailMsg so the top-level Model reverts to
// viewList. listModel is held by value so its cursor and filter state
// survive the round trip untouched.
func popDetailCmd() tea.Cmd {
	return func() tea.Msg { return popDetailMsg{} }
}

// detailProjectID picks the project_id to fetch under. In all-projects
// scope, we use issue.ProjectID (the issue carries it on the wire); in
// single-project scope we use sc.projectID. Zero issue.ProjectID falls
// back to sc so fixtures that omit ProjectID still work.
func detailProjectID(iss tuiclient.Issue, sc scope) int64 {
	if sc.allProjects && iss.ProjectID != 0 {
		return iss.ProjectID
	}
	return sc.projectID
}

func (dm detailModel) commentLinks() []commentref.Link {
	if dm.tabCursor < 0 || dm.tabCursor >= len(dm.comments) {
		return nil
	}
	c := dm.comments[dm.tabCursor]
	links := []commentref.Link{}
	if c.Reply != nil && c.Reply.IssueUID != "" && c.Reply.UID != "" {
		links = append(links, *c.Reply)
	}
	for _, r := range c.Backlinks {
		if r.IssueUID != "" && r.UID != "" {
			links = append(links, r)
		}
	}
	return links
}

// currentAttachments is the open issue's attachment references by ID, nil
// while the issue is not loaded.
func (dm detailModel) currentAttachments() map[string]metadata.Attachment {
	if dm.issue == nil {
		return nil
	}
	return dm.issue.AttachmentRefs()
}
