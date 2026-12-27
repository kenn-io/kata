package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kit/tui/splitlayout"
)

type viewID int

const (
	viewList viewID = iota
	viewDetail
	viewHelp
	viewEmpty
	viewProjects
	viewDaemons
	viewFederation
	viewCredentials
	viewAttention
	viewCron
)

// Model is the top-level Bubble Tea model. Sub-views are embedded by
// value so Update can mutate them in place without indirection. The
// detail sub-view is held by value (not pointer) so its scroll/tab
// state lives across opens of the same issue, and so popDetailMsg
// returns to a list whose cursor and filters are unchanged.
//
// SSE state lives on the parent model so the consumer goroutine has a
// fixed channel to push into and the detail/list sub-views can route
// invalidation. sseCh bridges the long-lived goroutine into the TEA
// loop via waitForSSE; sseStatus drives the status-bar reconnect
// indicator; pendingRefetch coalesces bursts of events into a single
// 150ms-debounced list refetch; cache holds the current list snapshot
// so a stale-mark + clean refetch can short-circuit redundant work.
//
// toastNow is a clock injection point: production uses time.Now, tests
// replace it to drive deterministic toast expiry.
type Model struct {
	telemetry        *tuiclient.TelemetryGate
	searchQuery      string
	searchCounted    string
	telemetryScreen  string
	telemetryConnGen uint64
	telemetryDay     string
	opts             Options
	api              KataAPI
	scope            scope
	view             viewID
	prevView         viewID
	width            int
	height           int
	// Track the rendered alert height across time-driven credential expiry.
	connectionRows      int
	keymap              keymap
	cron                cronState
	list                listModel
	inboxReturn         *inboxReturnState
	inboxAttempt        uint64
	scopeGen            uint64
	inboxPending        bool
	detail              detailModel
	sseCh               chan tea.Msg
	sseStatus           sseConnState
	pendingRefetch      bool
	connGen             uint64
	dateFilterCheckGen  uint64
	daemonSwitchAttempt uint64
	sseRestart          func(daemonConnection, uint64, chan tea.Msg) tea.Cmd
	// projectsStale flags that the projects table needs a refetch. Set by
	// the SSE event router when an event's project_id matches a row in
	// m.projectsByID and viewProjects is the active view. Cleared when the
	// debounced fetchProjectsWithStats lands. Spec §6.3.
	projectsStale bool
	// projectsGen increments on every stale-flip from an SSE event. The
	// fetchProjectsWithStats cmd captures the generation at dispatch time
	// so the projectsLoadedMsg handler can detect whether a newer event
	// arrived while the response was in flight, and only clear stale when
	// the response covers the latest generation. Spec §6.3.
	projectsGen uint64
	// projectsRefetchPending coalesces stale-flips inside the 500ms window
	// so a burst of SSE events produces exactly one refetch.
	projectsRefetchPending bool
	cache                  *issueCache
	toast                  *toast
	toastNow               func() time.Time
	// nextGen is the monotonic detail-open generation counter. Every
	// open or jump allocates a fresh value via ++ so a fetch in flight
	// from a previously-jumped issue cannot match a newly-opened issue
	// that happens to occupy the smaller-gen snapshot's place after a
	// handleBack restoration. Detail-side fetches and mutations carry
	// the gen at dispatch time; applyFetched/applyMutation drop
	// messages whose gen no longer matches dm.gen.
	nextGen int64
	// input is the active inline command bar / panel-local prompt /
	// centered form. inputNone means no input is open and global keys
	// route normally. While an input is open, all non-Quit keys go to
	// the input's bubbles model; canQuit() gates global keys.
	input     inputState
	replaying bool // held keys are in use; see replayHeld
	// modal is the active centered confirm/info overlay (quit confirm or
	// dirty-draft discard confirm; future plans may add others).
	// modalNone is the quiescent state. While a modal is open it
	// owns key dispatch — `y`/`n`/`esc` route through it instead of
	// reaching list/detail handlers.
	modal modalKind
	// nextFormGen is the monotonic centered-form ID counter. Every
	// open of an M4 centered form (body editor / comment) allocates
	// a fresh value via ++. The form's formGen rides with the
	// $EDITOR handoff so a stale editorReturnedMsg arriving after
	// the form was closed (or re-opened against a different issue)
	// is rejected before its content can land in a different form's
	// textarea.
	nextFormGen int64
	// projectLabels caches per-project label aggregates feeding the
	// `+` suggestion menu. Each entry carries its own dispatch
	// generation so a slow ListLabels response can't clobber a newer
	// dispatch's state — see label_cache.go for the gen-stamping
	// rationale. SSE issue.labeled / issue.unlabeled events
	// invalidate per-project entries so the menu re-fetches when the
	// daemon writes new label rows.
	projectLabels *labelCache
	// nextLabelsGen is the monotonic counter behind projectLabels.
	// Bumped at dispatch time (NOT at response time) so the cache's
	// entry.gen is the load-bearing identifier for staleness — the
	// HTTP request reads the just-bumped value, the response carries
	// it back, and handleLabelsFetched compares msg.gen >= entry.gen
	// to decide whether to apply the result.
	nextLabelsGen int64
	// projectsByID maps project_id → display name for the all-projects
	// list view. Populated at boot and after project.* SSE events so
	// list rows in all-projects scope can prefix the title with the
	// owning project's name. Stays nil-safe — a missing entry renders
	// as a numeric "[#N]" prefix instead of crashing.
	projectsByID map[int64]string
	// projectUIDByID maps project_id → project UID alongside projectsByID.
	// The federation enroll flow compares these against a hub project's UID
	// to recognize a rejoin (a local project that previously left the hub
	// project's federation still shares its UID). nil-safe like projectsByID.
	projectUIDByID map[int64]string
	// projectStats is the per-project aggregate cache populated by
	// fetchProjectsWithStats. nil-safe: viewProjects renders rows for
	// projects in projectsByID even if their stats haven't loaded yet.
	projectStats map[int64]tuiclient.ProjectStatsSummary
	// projectIdentByID is retained as a per-project auxiliary label map for the
	// projects view. It currently mirrors project names for compatibility with
	// existing view plumbing.
	projectIdentByID map[int64]string
	// projectsCursor is the highlighted row in viewProjects. Reset when
	// transitioning into the view; preserved across re-renders.
	projectsCursor int
	activeDaemon   daemonTarget
	daemonTargets  []daemonTarget
	daemonCursor   int
	// federation is every field the federation views own; see
	// federationState in federation_view.go.
	federation  federationState
	credentials credentialAuditState
	attention   attentionState
	// layout is the EFFECTIVE rendered layout — what the View functions
	// actually draw. Re-evaluated on every WindowSizeMsg via
	// resolveLayout, which consults preferredLayout + layoutLocked +
	// splitlayout.PickLayout. See layout.go.
	layout splitlayout.Mode
	// preferredLayout is the user's stated intent (set on every
	// toggleLayout). Only consulted when layoutLocked is true; without
	// the lock, layout follows splitlayout.PickLayout's auto-pick. Tracked
	// separately from m.layout so a transient narrow resize that
	// degrades a locked split to stacked does NOT erase the split
	// preference — once the terminal is wide enough again, layout
	// returns to split (roborev #17173 finding 1).
	preferredLayout splitlayout.Mode
	// layoutLocked is set when the user explicitly toggles the layout
	// via the ToggleLayout key (default: L). While locked, WindowSizeMsg
	// honors preferredLayout instead of re-running splitlayout.PickLayout —
	// except that an outright too-narrow terminal still degrades to
	// stacked so split never renders unusable UI.
	layoutLocked bool
	// focus names which pane owns key dispatch in split layout. In
	// stacked layout m.view is authoritative; m.focus is only
	// consulted when m.layout == splitlayout.Split. Default focusList.
	focus focusPane
	// nextDetailFollowGen is the monotonic generation counter behind
	// the M6 split-mode detail-follows-cursor debounce. Every cursor
	// change in the list pane bumps this gen; the 75ms-debounced
	// detailFollowTickMsg carries the gen at dispatch time so a
	// stale tick (one whose gen < the current value) drops cleanly
	// without firing a fetch the user no longer wants.
	nextDetailFollowGen int64
	// Defer list-follow while an input still owns the current detail issue.
	pendingDetailFollow bool
	uidFormat           uidDisplayFormat
	// Completion and mutation policy comes from initial /instance discovery.
	closeRequiresEvidence    bool
	issueScoped              bool
	scopedWritable           bool
	authCapabilitiesReady    bool
	attachmentsEnabled       bool
	unlinkPrompt             *unlinkPrompt
	transfer                 *attachmentTransfer
	transfers                *transferTracker
	authCapabilitiesRequired bool
	tokenAuditRead           bool
	activeAuth               tuiclient.AuthInfo
	activeAuthError          string
	activeAuthRejected       bool
	undoHistory              undoHistory
	undoInFlight             bool
	undoCloseEntryID         uint64
	reopenPrompt             *reopenPrompt
	reopenLookupPending      bool
	move                     moveState
	mutationEpoch            uint64
	// daemonSearch is the ctrl+t toggle: the search bar asks the daemon for
	// ranked results instead of filtering the loaded rows. It lasts for the
	// session and only takes effect while one project is in scope.
	daemonSearch bool
	// nextSearchReq numbers daemon searches so only the newest answer lands;
	// searchTickGen does the same for the typing-pause timer.
	nextSearchReq int64
	searchTickGen int64
}

// initialModel constructs the root Bubble Tea model. Style vars are
// populated up front (dark palette assumed) so unit tests that bypass
// Run still see live styles; in colorAuto mode Init asks the terminal
// for its background color through the event loop and Update restyles
// when the answer lands.
//
// sseCh is allocated buffered (16) so a brief stall in Update does not
// block the SSE goroutine on its forwardFrame send. cache is allocated
// here rather than on first event so the SSE-driven invalidation never
// has to nil-check it.
func initialModel(opts Options) Model {
	applyDefaultColorMode()
	lm := newListModel()
	lm.actor = resolveTUIActor()
	if opts.Limit != nil {
		lm.limitSet = true
		lm.limit = *opts.Limit
	}
	uidFormat := parseUIDDisplayFormat(opts.DisplayUIDFormat)
	return Model{
		opts:                  opts,
		telemetry:             tuiclient.NewTelemetryGate(),
		view:                  viewList,
		keymap:                newKeymap(),
		list:                  lm,
		detail:                newDetailModel(),
		sseCh:                 make(chan tea.Msg, 16),
		sseStatus:             sseConnected,
		cache:                 newIssueCache(),
		toastNow:              time.Now,
		projectLabels:         newLabelCache(),
		authCapabilitiesReady: true,
		projectsByID:          map[int64]string{},
		projectStats:          map[int64]tuiclient.ProjectStatsSummary{},
		projectIdentByID:      map[int64]string{},
		layout:                splitlayout.Stacked,
		focus:                 focusList,
		uidFormat:             uidFormat}
}

// resolveTUIActor mirrors cmd/kata's actor precedence without --as or the
// final git lookup: KATA_AUTHOR > USER > anonymous.
func resolveTUIActor() string {
	if v := os.Getenv("KATA_AUTHOR"); v != "" {
		return v
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return "anonymous"
}

// Init dispatches the initial fetch unless boot landed on the empty
// state or no client is wired (the latter happens in unit tests that
// drive the model directly via teatest.NewTestModel and feed
// initialFetchMsg by hand). The list view sets loading=true at
// construction so the spinner shows until initialFetchMsg arrives.
//
// waitForSSE is registered alongside fetchInitial so the SSE goroutine
// (spawned by Run after this Init returns) has a reader the moment its
// first frame is ready. The reader is replenished on every SSE message
// in Update so the channel is continuously drained.
func (m Model) Init() tea.Cmd {
	// Bracketed paste is on by default in Bubble Tea v2; pastes arrive
	// as tea.PasteMsg and routeTopLevel forwards them to the active
	// input, so no explicit enable command is needed anymore.
	//
	// In colorAuto mode, ask the terminal for its background color
	// through the event loop — the v2 replacement for the v1-era
	// blocking OSC probe at boot. Update restyles when the
	// tea.BackgroundColorMsg answer lands.
	cmds := []tea.Cmd{m.waitForSSE(), dayTick()}
	if m.api != nil {
		// Init runs once per launch; daemon switches and reconnects never reach it.
		cmds = append(cmds, m.fetchAuthCapabilities(), m.reportAppOpened())
	}
	if activeColorMode == colorAuto {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	switch {
	case m.view == viewEmpty || m.api == nil:
	case m.view == viewProjects:
		// Boot landed on viewProjects (cwd unresolved + ≥1 project). The
		// stats cache is already seeded by buildRunModel; skip fetchInitial
		// (which would hit /api/v1/projects/0/issues with empty scope) and
		// just drive SSE plus the projects-stats refetch on next event.
		cmds = append(cmds, m.fetchProjects())
	default:
		cmds = append(cmds, m.fetchInitial(), m.fetchProjects())
		if m.view == viewDetail && m.detail.issue != nil {
			cmds = append(cmds, m.fetchOpenDetail())
		}
	}
	return tea.Batch(cmds...)
}

// waitForSSE is the bridge from the SSE goroutine into the TEA loop. It
// returns a tea.Cmd that blocks on the next message in m.sseCh. tea.Cmds
// are one-shot, so every Update branch that consumes an SSE message
// returns waitForSSE() again to keep the bridge alive. A nil sseCh
// (zeroed Model in tests that bypass initialModel) is treated as a
// terminating bridge so unit tests don't deadlock waiting on a channel
// that will never see a write.
func (m Model) waitForSSE() tea.Cmd {
	if m.sseCh == nil {
		return nil
	}
	ch := m.sseCh
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

// fetchProjects loads /api/v1/projects into projectsByID so the
// all-projects list view can label each row with its owning project.
// Errors degrade gracefully — rows render with a numeric "[#N]" prefix
// when the map is missing the entry.
func (m Model) fetchProjects() tea.Cmd {
	api := m.api
	connGen := m.connGen
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		summaries, err := api.ListProjects(ctx)
		if err != nil {
			return projectsLoadedMsg{connGen: connGen, err: err}
		}
		out := make(map[int64]string, len(summaries))
		uids := make(map[int64]string, len(summaries))
		for _, p := range summaries {
			out[p.ID] = p.Name
			uids[p.ID] = p.UID
		}
		// uids must ride alongside projects: the federation enroll flow reads
		// projectUIDByID to detect a rejoin (a local UID-holder). Without it the
		// boot/refresh path leaves the UID cache stale and rejoin silently
		// degrades to history-rewriting adoption.
		return projectsLoadedMsg{connGen: connGen, projects: out, uids: uids}
	}
}

func (m Model) resetListModel() listModel {
	lm := newListModel()
	lm.actor = m.list.actor
	lm.limitSet = m.list.limitSet
	lm.limit = m.list.limit
	return lm
}

// fetchInitial returns a command that issues the first list fetch. The
// scope drives whether this is single-project or cross-project. The
// 5s ceiling matches the daemon's typical p95 list latency.
//
// dispatchKey captures the scope/filter the request was sent under;
// populateCache drops the response if the user has changed scope or
// filter since dispatch so a slow initial fetch can't clobber a fresh
// post-toggle list.
func (m Model) fetchInitial() tea.Cmd {
	api, sc, filter := m.api, m.scope, m.list.queueFetchFilterForScope(m.scope)
	connGen := m.connGen
	epoch := m.mutationEpoch
	dispatchKey := cacheKey{
		allProjects: sc.allProjects, scopeGen: sc.scopeGen, projectID: sc.projectID, limit: filter.Limit,
	}
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		var (
			issues []tuiclient.Issue
			err    error
		)
		if sc.allProjects {
			issues, err = api.ListAllIssues(ctx, filter)
		} else {
			issues, err = api.ListIssues(ctx, sc.projectID, filter)
		}
		return initialFetchMsg{connGen: connGen, epoch: epoch, epochSet: true, dispatchKey: dispatchKey, issues: issues, err: err}
	}
}

// Update routes messages to the active sub-view. Quit is handled at the
// top level so it works from every view, EXCEPT while a list-view inline
// prompt or a detail-view modal is active: typing 'q' into a prompt or
// modal must reach the buffer instead of quitting. The same gate applies
// to ?, R, and any future global key.
//
// openDetailMsg / popDetailMsg are intercepted before the per-view
// dispatch because the view switch lives at this level. The detail
// sub-model is reset on open so a new issue starts at scroll=0 with the
// comments tab — but the list sub-model is untouched on pop, preserving
// the user's cursor and filter state across the round trip.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, held := m.holdInput(msg)
	if held {
		return m, nil
	}
	previousCron := m
	previousReads := m.detail.reads
	previousDetailNavDepth := len(m.detail.navStack)
	previousConn, previousScope := m.connGen, m.scopeGen
	m.detail.footer = m.detailFooter()
	next, cmd := m.update(msg)
	m = next.(Model).syncDaemonSearch().followPickedSuggestion()
	m.cancelOrphanedTransfer()
	m.detail.footer = m.detailFooter()
	if m.detail.attachmentsEnabled != m.attachmentsEnabled {
		// Detail models are created and restored in many places; this applies
		// the capability only when one of them disagrees with it.
		m.detail = m.detail.withAttachmentsEnabled(m.attachmentsEnabled)
	}
	if rows := m.connectionHeaderRows(); rows != m.connectionRows {
		m.connectionRows = rows
		m.detail = m.applyDetailViewportCache(m.detail)
		m = m.applyListViewportCache()
	} else if len(m.detail.navStack) < previousDetailNavDepth {
		// Back restores a saved detail model whose viewport cache may
		// predate connection or terminal changes made while its child was open.
		m.detail = m.applyDetailViewportCache(m.detail)
	}
	query := strings.TrimSpace(m.list.filter.Search)
	if query != m.searchQuery {
		m.searchQuery = ""
	}
	if query != m.searchCounted {
		m.searchCounted = ""
	}
	if m.pendingDetailFollow && m.input.kind == inputNone && m.layout == splitlayout.Split {
		m.pendingDetailFollow = false
		if len(m.detail.navStack) == 0 {
			m, cmd = m.followSearchResultIfNeeded(cmd)
		}
	}
	visit := false
	switch msg.(type) {
	case tea.KeyPressMsg, tea.FocusMsg:
		visit = true
	}
	if previousReads != nil && (previousReads != m.detail.reads || previousConn != m.connGen || previousScope != m.scopeGen) {
		previousReads.stop()
	}
	cmd = combineCmds(cmd, m.finishDetailRefresh())
	var cronCmd tea.Cmd
	m, cronCmd = m.cronSync()
	m = m.cronKeepJobRunSelection(previousCron)
	cmd = combineCmds(cmd, cronCmd)
	screenCmd := m.screenViewCommand(visit)
	return m, tea.Batch(cmd, screenCmd)
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if checked, ok := msg.(dateFilterCheckedMsg); ok {
		if m.isCurrentDateFilterCheck(checked) && checked.err != nil {
			m.list.status = checked.err.Error()
		}
		return m, nil
	}
	m = m.syncSearchDetailSnapshot(msg)
	if mut, ok := msg.(mutationDoneMsg); ok {
		m = m.syncAttentionReturnMutation(mut)
	}
	if next, cmd, ok := m.routeTopLevel(msg); ok {
		return next, cmd
	}
	if next, cmd, ok := m.routeSSE(msg); ok {
		return next, cmd
	}
	if next, cmd, ok := m.routeDaemonSearch(msg); ok {
		return next, cmd
	}
	var postFetchCmd tea.Cmd
	switch msg.(type) {
	case initialFetchMsg, refetchedMsg:
		if m.staleConnResult(msg) {
			return m, nil
		}
		if m.isStaleListFetch(msg) {
			dispatchKey, _, _ := fetchPayload(msg)
			if cacheKeysEqual(dispatchKey, m.currentCacheKey()) {
				return m, m.fetchInitial()
			}
			return m, nil
		}
		prevPID, prevUID, prevHas := highlightedIdentity(m.list)
		m = m.populateCache(msg)
		if _, isInitial := msg.(initialFetchMsg); isInitial && !prevHas {
			m, postFetchCmd = m.maybeBootstrapSplitDetail()
		} else {
			m, postFetchCmd = m.reconcileSplitDetailAfterRefetch(prevPID, prevUID, prevHas)
		}
	}
	if mut, ok := msg.(mutationDoneMsg); ok {
		m = m.recordUndoAttempt(mut)
		if m.staleConnMsg(mut.connGen) {
			return m, nil
		}
		if mut.origin == "move" {
			return m.handleMoveDone(mut)
		}
		return m.routeMutation(mut)
	}
	if done, ok := msg.(undoDoneMsg); ok {
		return m.handleUndoDone(done)
	}
	if backlog, ok := msg.(reopenBacklogMsg); ok {
		return m.handleReopenBacklog(backlog)
	}
	if projects, ok := msg.(moveProjectsMsg); ok {
		return m.handleMoveProjects(projects), nil
	}
	if preview, ok := msg.(movePreviewMsg); ok {
		return m.handleMovePreview(preview), nil
	}
	// Editor returns from a centered form's ctrl+e handoff land here
	// before dispatchToView so the writeback can hit m.input. formGen=0
	// (legacy detail-side shell-out) falls through to detail.Update.
	if er, ok := msg.(editorReturnedMsg); ok && er.formGen != 0 {
		next, cmd := m.routeEditorReturn(er)
		return next, cmd
	}
	// Label-cache responses route back into the cache before any view
	// gets a shot at them. The handler is pure state — no command —
	// so we fall through to dispatchToView for any unhandled message
	// shape after.
	if lf, ok := msg.(labelsFetchedMsg); ok {
		if m.staleConnMsg(lf.connGen) {
			return m, nil
		}
		m = m.handleLabelsFetched(lf)
		return m, nil
	}
	if pl, ok := msg.(projectsLoadedMsg); ok {
		if m.staleConnMsg(pl.connGen) {
			return m, nil
		}
		// Drop stale responses entirely (success OR error). A pre-
		// invalidation fetch (older gen) must not overwrite maps already
		// updated by a newer in-flight or completed fetch, AND its error
		// must not surface as a toast over fresh data — otherwise the
		// table reverts to stale data or the user sees a misleading
		// "failed to load" while the visible table is current. Only
		// newer fetches (gen > current, impossible) or current-gen
		// fetches apply. Spec §6.3.
		if pl.gen != m.projectsGen {
			return m, nil
		}
		if pl.err != nil {
			m.toast = &toast{
				text:      "failed to load projects: " + pl.err.Error(),
				level:     toastError,
				expiresAt: m.toastNow().Add(toastNoBindingTTL),
			}
			return m, toastExpireCmd(toastNoBindingTTL)
		}
		// Rows sort by latest activity, so remember the highlighted project
		// before the new data moves it.
		highlightedID, _, highlighted := m.selectedProjectsViewProject()
		if pl.projects != nil {
			m.projectsByID = pl.projects
		}
		if pl.uids != nil {
			m.projectUIDByID = pl.uids
		}
		if pl.idents != nil {
			m.projectIdentByID = pl.idents
		}
		if pl.stats != nil {
			m.projectStats = pl.stats
			// Stats successfully landed for the current generation;
			// consume the stale flag so a debounce timer already in
			// flight doesn't trigger a redundant refetch. A failed fetch
			// (pl.err != nil above) returns earlier and preserves the
			// flag.
			m.projectsStale = false
		}
		// A project that is gone (e.g. archived on another client) puts the
		// highlight on "All projects", so Enter can't open its neighbor.
		if highlighted {
			rows := projectsRows(m.projectsByID, m.projectIdentByID, m.projectStats)
			m.projectsCursor = cursorForScope(rows, scope{projectID: highlightedID})
		}
		return m, nil
	}
	if inbox, ok := msg.(inboxProjectLoadedMsg); ok {
		return m.handleInboxProjectLoaded(inbox)
	}
	if fl, ok := msg.(federationLoadedMsg); ok {
		next := m.handleFederationLoaded(fl)
		return next, nil
	}
	if fs, ok := msg.(federationSpokesLoadedMsg); ok {
		return m.handleFederationSpokesLoaded(fs), nil
	}
	if fn, ok := msg.(federationSpokeNamedMsg); ok {
		return m.handleFederationSpokeNamed(fn), nil
	}
	if fhp, ok := msg.(federationHubProjectsLoadedMsg); ok {
		next := m.handleFederationHubProjectsLoaded(fhp)
		return next, nil
	}
	if fer, ok := msg.(federationEnrollResultMsg); ok {
		next, cmd := m.handleFederationEnrollResult(fer)
		return next, cmd
	}
	if flr, ok := msg.(federationLeaveResultMsg); ok {
		next, cmd := m.handleFederationLeaveResult(flr)
		return next, cmd
	}
	if _, ok := msg.(projectsDebounceFireMsg); ok {
		m.projectsRefetchPending = false
		if m.view == viewProjects && m.projectsStale {
			return m, m.fetchProjectsWithStats()
		}
		return m, nil
	}
	if sw, ok := msg.(daemonSwitchResultMsg); ok {
		next, cmd := m.handleDaemonSwitchResult(sw)
		return next, cmd
	}
	if capabilities, ok := msg.(authCapabilitiesMsg); ok {
		return m.handleAuthCapabilities(capabilities)
	}
	if expired, ok := msg.(activeCredentialExpiredMsg); ok {
		if expired.connGen == m.connGen && m.activeAuth.ExpiresAt != nil &&
			m.activeAuth.ExpiresAt.Equal(expired.expiresAt) && !m.toastNow().Before(expired.expiresAt) {
			m.authCapabilitiesReady = false
			m.input = inputState{}
			m = m.closeReplaceParentConfirm()
		}
		return m, nil
	}
	if cleared, ok := msg.(attentionClearedMsg); ok {
		return m.handleAttentionCleared(cleared)
	}
	if loaded, ok := msg.(attentionLoadedMsg); ok {
		return m.handleAttentionLoaded(loaded)
	}
	if loaded, ok := msg.(credentialsLoadedMsg); ok {
		return m.handleCredentialsLoaded(loaded)
	}
	if tick, ok := msg.(credentialsRefreshTickMsg); ok {
		return m.handleCredentialsRefreshTick(tick)
	}
	next, cmd := m.dispatchToView(msg)
	if _, ok := msg.(tea.KeyPressMsg); ok {
		next, cmd = next.(Model).openAtOnce(cmd)
	}
	switch msg.(type) {
	case initialFetchMsg, refetchedMsg:
		settled, report := next.(Model).settleSearch()
		next, cmd = settled, combineCmds(cmd, report)
	}
	if postFetchCmd == nil {
		return next, cmd
	}
	if cmd == nil {
		return next, postFetchCmd
	}
	return next, tea.Batch(cmd, postFetchCmd)
}

// reconcileSplitDetailAfterRefetch applies the same detail-follows-selection
// invariant as keyboard navigation when an accepted list response moves the
// highlighted issue. Empty results clear the detail pane and invalidate any
// debounce tick for the departed issue. Keep independent detail navigation.
func (m Model) reconcileSplitDetailAfterRefetch(
	prevPID int64, prevUID string, prevHas bool,
) (Model, tea.Cmd) {
	if m.attention.returnToAttention || m.layout != splitlayout.Split || len(m.detail.navStack) > 0 ||
		(m.input.kind == inputSearchBar && m.input.searchFocus != searchFocusResults) {
		return m, nil
	}
	newPID, newUID, newHas := highlightedIdentity(m.list)
	if prevHas == newHas && prevPID == newPID && prevUID == newUID {
		return m, nil
	}
	if m.input.kind != inputNone && m.input.kind != inputSearchBar {
		m.pendingDetailFollow = true
		return m, nil
	}
	if !newHas {
		m.nextDetailFollowGen++
		m.detail = m.applyDetailViewportCache(newDetailModel())
		return m, nil
	}
	return m.scheduleDetailFollow()
}

// maybeBootstrapSplitDetail auto-loads the highlighted list row into the
// detail pane after the initial fetch lands in split layout with no
// detail issue pinned yet. scheduleDetailFollow only fires from
// cursor-motion otherwise, so without this hook the right-hand pane
// stays empty on launch until the user nudges j/k.
func (m Model) maybeBootstrapSplitDetail() (Model, tea.Cmd) {
	if m.layout != splitlayout.Split {
		return m, nil
	}
	if m.detail.issue != nil {
		if m.detail.reads != nil && m.detail.reads.canceled {
			cmd := m.detail.refetch(m.api)
			return m, cmd
		}
		return m, nil
	}
	return m.scheduleDetailFollow()
}

// isStaleListFetch reports whether a list-fetch message was dispatched
// under a scope/filter that no longer matches the current state. Stale
// fetches are dropped before reaching populateCache or dispatchToView
// so the cache/list aren't churned by a slow reply that the user has
// already moved past.
func (m Model) isStaleListFetch(msg tea.Msg) bool {
	switch fetched := msg.(type) {
	case initialFetchMsg:
		if fetched.epochSet && fetched.epoch < m.mutationEpoch {
			return true
		}
	case refetchedMsg:
		if fetched.epochSet && fetched.epoch < m.mutationEpoch {
			return true
		}
	}
	dispatchKey, _, _ := fetchPayload(msg)
	return !cacheKeysEqual(dispatchKey, m.currentCacheKey())
}

// routeMutation dispatches a mutationDoneMsg to the view that
// originated the mutation, with a gen-aware path for detail
// completions that arrive after the user opened a different issue.
//
// Three cases:
//
//  1. origin=list, view!=viewList → apply directly to listModel so
//     the list status/refetch fires even though the user is in
//     detail view now.
//  2. origin=detail, mut.gen != m.detail.gen → the user opened or
//     followed a *different* detail generation between dispatch and
//     arrival. dm.applyMutation would silently drop the message and
//     leave the list cache stale. Mark the cache stale regardless of
//     which pane now owns focus.
//  3. origin=detail, inactive pane, matching gen → apply directly
//     to dm so its status and component refetch still land.
//
// Without case (2), a "close issue A in detail → jump to issue B
// before the close completes" sequence would update neither A's UI
// (it's gone) nor any cache, and the list rows would stay stale
// until an unrelated SSE event happened to refresh them.
func (m Model) routeMutation(mut mutationDoneMsg) (tea.Model, tea.Cmd) {
	if mut.origin == "form" && (mut.kind == "attachment.add" || mut.kind == "attachment.save") {
		return m.routeAttachmentTransferResult(mut)
	}
	if mut.origin == "form" {
		return m.routeFormMutation(mut)
	}
	// listIsActive / detailIsActive abstract over stacked vs. split
	// layout so the origin↔active-pane match is correct in both
	// modes. In split layout both panes are visible, but only the
	// focused pane owns key dispatch — so a mutation whose origin
	// pane isn't the focused pane still applies directly (case 1/2).
	if mut.origin == "list" && !m.listIsActive() {
		var cmd tea.Cmd
		m.list, cmd = m.list.applyMutation(mut, m.api, m.scope)
		return m, withConnGen(cmd, m.connGen)
	}
	if mut.origin == "detail" {
		if mut.gen != m.detail.gen {
			// Stale-to-current-detail: the original UI is gone but
			// the underlying data still changed. Mark the list cache
			// stale and schedule a debounced refetch so the rows the
			// original mutation touched repopulate without waiting
			// for SSE (roborev #102 finding 1 follow-up).
			if m.cache != nil {
				m.cache.markStale()
			}
			if !m.pendingRefetch && m.api != nil {
				m.pendingRefetch = true
				return m, debouncedRefetch(refetchDebounce)
			}
			return m, nil
		}
		if !m.detailIsActive() {
			var cmd tea.Cmd
			m.detail, cmd = m.detail.applyMutation(mut, m.api)
			return m, withConnGen(cmd, m.connGen)
		}
	}
	next, cmd := m.routeMutationToActivePane(mut)
	// Plan-8: label / create mutations may have changed the project's
	// label aggregate. Refresh the cache so the next `+` open shows
	// fresh counts. Doesn't wait on SSE — the user just took the
	// action; the menu should reflect it immediately.
	if mutAffectsLabelCounts(mut) {
		next, cmd = batchLabelRefresh(next, cmd, mut)
	}
	return next, withConnGen(cmd, m.connGen)
}

// mutAffectsLabelCounts reports whether a successful mutation could
// have changed the project's label aggregate. Label add/remove and
// create (which since Plan 8 commit 4 may carry labels via the
// multi-field new-issue form) all qualify; the cache refresh is gated
// against the per-project entry's existence so a plain-title create
// against a project that never had a label menu opened remains a
// zero-cost no-op.
func mutAffectsLabelCounts(mut mutationDoneMsg) bool {
	if mut.err != nil {
		return false
	}
	switch mut.kind {
	case "label.add", "label.remove", "create", "delete":
		return true
	}
	return false
}

// batchLabelRefresh dispatches a project-label cache refresh for the
// project the mutation touched, batching the resulting cmd with any
// existing cmd from the per-view dispatch. Returns the new model and
// the combined cmd so the caller can return both atomically.
//
// Gated on cache-entry existence: a project the user never opened the
// suggestion menu for has no entry, so a refetch would be a wasted
// HTTP roundtrip — same gate as maybeRefetchLabels for SSE events.
// The first time the user hits `+` against the project, the menu's
// own dispatch primes the entry; later mutations then refresh it.
func batchLabelRefresh(
	next tea.Model, prior tea.Cmd, mut mutationDoneMsg,
) (tea.Model, tea.Cmd) {
	nm, ok := next.(Model)
	if !ok {
		return next, prior
	}
	pid := projectIDFromMutation(nm, mut)
	nm, refresh := nm.refreshCachedLabels(pid)
	return nm, combineCmds(prior, refresh)
}

// refreshCachedLabels fetches the label aggregate of each project that already
// has a cache entry. A project the user never opened the suggestion menu for
// has none, and a fetch for it would be a wasted roundtrip.
func (m Model) refreshCachedLabels(pids ...int64) (Model, tea.Cmd) {
	var cmd tea.Cmd
	if m.projectLabels == nil {
		return m, nil
	}
	for _, pid := range pids {
		if _, exists := m.projectLabels.byProject[pid]; pid == 0 || !exists {
			continue
		}
		var refresh tea.Cmd
		m, refresh = m.dispatchLabelFetch(pid)
		cmd = combineCmds(cmd, refresh)
	}
	return m, cmd
}

// projectIDFromMutation picks the project id the mutation acted on.
// Detail-side mutations carry it via dm.scopePID; list-side via the
// response's Issue.ProjectID; falls back to the active scope's
// projectID for shapes that omit it.
//
// Uses detailIsActive() so the dm.scopePID fallback fires in M6 split
// layout when the user is on focusDetail (m.view is still viewList in
// split). Without the helper a label-cache refresh on a detail-pane
// mutation could miss its project id and key off the active scope.
func projectIDFromMutation(m Model, mut mutationDoneMsg) int64 {
	if mut.resp != nil && mut.resp.Issue != nil && mut.resp.Issue.ProjectID != 0 {
		return mut.resp.Issue.ProjectID
	}
	if m.detailIsActive() && m.detail.scopePID != 0 {
		return m.detail.scopePID
	}
	return m.scope.projectID
}

// routeTopLevel handles non-SSE messages that the parent Model owns:
// resize, global quit, view-switch, detail-open/pop, input shell
// open/key. ok=true means the message was handled here.
func (m Model) routeTopLevel(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case cronActionMsg:
		next, cmd := m.cronActionAnswered(msg)
		return next, cmd, true
	case cronLoadedMsg:
		return m.cronLoaded(msg), nil, true
	case cronHistoryMsg:
		return m.cronHistoryLoaded(msg), nil, true
	case cronStatsMsg:
		return m.cronStatsLoaded(msg), nil, true
	case cronRunCommentMsg:
		return m.cronRunCommentLoaded(msg), nil, true
	case cronRuntimesMsg:
		return m.cronRuntimesLoaded(msg), nil, true
	case cronTranscriptMsg:
		return m.cronTranscriptLoaded(msg), nil, true
	case cronTranscriptOpenedMsg:
		if msg.err == nil {
			return m, nil, true
		}
		next, cmd := m.undoNotice("Could not open AgentsView: "+msg.err.Error(), toastError)
		return next, cmd, true
	case workflowOpenedMsg:
		next, cmd := m.workflowOpened(msg)
		return next, cmd, true
	case cronEditOpenedMsg:
		next, cmd := m.cronEditOpened(msg)
		return next, cmd, true
	case cronSavedMsg:
		next, cmd := m.cronSaved(msg)
		return next, cmd, true
	case tea.BackgroundColorMsg:
		// The terminal answered Init's in-loop background query. Only
		// colorAuto consults the answer — explicit KATA_COLOR_MODE
		// values already pinned the palette at boot.
		if activeColorMode == colorAuto {
			applyColorMode(colorAuto, msg.IsDark())
		}
		return m, nil, true
	case tea.PasteMsg:
		if m.view == viewFederation && m.federation.mode == federationModeSpokeName && m.modal == modalNone {
			if !m.federation.spokes.saving {
				m.federation.spokes.name, _ = m.federation.spokes.name.Update(msg)
			}
			return m, nil, true
		}
		if m.view == viewCron && m.cron.filtering && m.modal == modalNone {
			return m.cronFilter(m.cron.lists[m.cron.tab].query + msg.Content), nil, true
		}
		if m.view == viewCron && m.cron.form != nil {
			if m.modal == modalNone {
				m.cron.form.paste(msg)
			}
			return m, nil, true
		}
		// Bubble Tea v2 delivers bracketed pastes as their own message
		// type. Forward to the active input's bubbles model so a paste
		// lands atomically (newlines included) instead of as
		// keystrokes; without an open input the paste has no target.
		if m.input.kind == inputSearchBar && m.input.searchFocus == searchFocusResults {
			return m, nil, true
		}
		if m.input.saving {
			return m, nil, true
		}
		if m.input.kind.isPanelPrompt() {
			m.input.err = ""
		}
		if m.modal == modalMoveIssue {
			return m.pasteIntoMoveFilter(msg), nil, true
		}
		if m.modal == modalNone && m.input.kind != inputNone {
			m.input, _ = m.input.delegateToField(msg)
			if m.input.kind.isCommandBar() {
				m = m.applyLiveBarFilter()
				var searchCmd tea.Cmd
				m, searchCmd = m.debounceDaemonSearch()
				return m, searchCmd, true
			}
		}
		return m, nil, true
	case tea.MouseMsg:
		next, cmd := m.routeMouse(msg)
		return next, cmd, true
	case tea.WindowSizeMsg:
		prevLayout := m.layout
		m.width, m.height = msg.Width, msg.Height
		m.layout = m.resolveLayout()
		var flipCmd tea.Cmd
		if prevLayout != m.layout {
			m, flipCmd = m.handleLayoutFlip(prevLayout)
		}
		// Cache viewport dimensions so PgDn/PgUp use the same page
		// sizes the renderer draws.
		m.detail = m.applyDetailViewportCache(m.detail)
		m = m.applyListViewportCache()
		return m, flipCmd, true
	case tea.KeyPressMsg:
		if m.inboxPending && !m.inboxEntryKeptKey(msg) {
			m.inboxPending = false
		}
		// Modal owns input when active. Enter the modal-specific
		// handler before falling through to input/global routing.
		if m.modal != modalNone {
			next, cmd := m.routeModalKey(msg)
			return next, cmd, true
		}
		if m.input.kind != inputNone {
			next, cmd := m.routeInputKey(msg)
			return next, cmd, true
		}
		if next, cmd, ok := m.routeGlobalKey(msg); ok {
			// Global navigation leaves cron with Kata as its return target.
			if m.view == viewCron && next.view != viewCron {
				next.prevView = m.prevView
			}
			return next, cmd, true
		}
		if m.keymap.Undo.matches(msg) && m.undoOffered() {
			next, cmd := m.startUndo()
			return next, cmd, true
		}
		if m.view == viewCron {
			next, cmd := m.routeCronKey(msg)
			return next, cmd, true
		}
		if m.view == viewProjects {
			next, cmd := m.routeProjectsViewKey(msg)
			return next, cmd, true
		}
		if m.view == viewDaemons {
			next, cmd := m.routeDaemonsViewKey(msg)
			return next, cmd, true
		}
		if m.view == viewFederation {
			next, cmd := m.routeFederationViewKey(msg)
			return next, cmd, true
		}
		if m.view == viewAttention {
			next, cmd := m.routeAttentionViewKey(msg)
			return next, cmd, true
		}
		if m.view == viewCredentials {
			next, cmd := m.routeCredentialsViewKey(msg)
			return next, cmd, true
		}
		if withinSubtree, mutation := m.mutationForKey(msg); mutation {
			if next, cmd, blocked := m.blockMutation(withinSubtree); blocked {
				return next, cmd, true
			}
		}
		if next, cmd, ok := m.routeCloseKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeDatesKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeDeleteKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeMoveKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeRecurrenceKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeReopenKey(msg); ok {
			return next, cmd, true
		}
		if next, cmd, ok := m.routeAttachmentKey(msg); ok {
			return next, cmd, true
		}
		// Detail-view `e` and `c` open M4 centered forms instead of
		// shelling out to $EDITOR. Routed at the Model level because
		// the form lives on m.input, which detail.Update can't reach.
		if next, cmd, ok := m.routeDetailFormKey(msg); ok {
			return next, cmd, true
		}
	case openInputMsg:
		next, cmd := m.openInputFromMsg(msg)
		return next, cmd, true
	case openDetailMsg:
		if m.staleConnMsg(msg.connGen) {
			return m, nil, true
		}
		next, cmd := m.handleOpenDetail(msg)
		return next, cmd, true
	case jumpDetailMsg:
		if m.staleConnMsg(msg.connGen) {
			return m, nil, true
		}
		next, cmd := m.handleJumpDetail(msg)
		return next, cmd, true
	case popDetailMsg:
		if m.staleConnMsg(msg.connGen) {
			return m, nil, true
		}
		next, cmd := m.leaveDetail()
		return next, cmd, true
	}
	return m, nil, false
}

func (m Model) leaveDetail() (Model, tea.Cmd) {
	if m.layout != splitlayout.Split {
		m.detail.cancelReads()
	}
	if m.attention.returnToAttention {
		return m.returnFromAttentionDetail()
	}
	m.view = viewList
	m.focus = focusList
	return m, nil
}

func (m Model) undoOffered() bool {
	if m.view == viewAttention {
		last := len(m.undoHistory.entries) - 1
		return last >= 0 && m.undoHistory.entries[last].kind == "delete"
	}
	return m.view == viewList || m.view == viewDetail
}

// inboxEntryKeptKey reports whether a keypress while an I-key entry
// lookup is pending is harmless navigation/scrolling that must keep
// the entry alive: a repeat I (which restarts the lookup) plus the
// cursor, scroll, page, and first/last bindings. Everything else —
// foreground-changing keys (view switches, help, esc, input/modal
// triggers) and unrelated actions — cancels the entry so its late
// reply cannot swap views under the user. Classification is
// keymap-based so the kept set stays in lockstep with the bindings
// the help view documents.
func (m Model) inboxEntryKeptKey(msg tea.KeyPressMsg) bool {
	km := m.keymap
	for _, k := range []key{
		km.Inbox,
		km.Up, km.Down,
		km.ScrollUp, km.ScrollDown,
		km.PageUp, km.PageDown,
		km.Home, km.End,
	} {
		if k.matches(msg) {
			return true
		}
	}
	return false
}

// blockMutation reports whether a mutation must wait, and retries permission
// discovery when that is what it waits on.
func (m Model) blockMutation(withinSubtree bool) (Model, tea.Cmd, bool) {
	if m.mutationAllowed(withinSubtree) {
		return m, nil, false
	}
	if m.authCapabilitiesRequired && !m.authCapabilitiesReady {
		m.toast = &toast{
			text:  "Checking daemon permissions; retry your action when connected",
			level: toastInfo, expiresAt: m.toastNow().Add(3 * time.Second),
		}
		return m, tea.Batch(m.fetchAuthCapabilities(), toastExpireCmd(3*time.Second)), true
	}
	return m, nil, true
}

func (m Model) mutationForKey(msg tea.KeyPressMsg) (withinSubtree, mutation bool) {
	switch {
	case m.keymap.NewIssue.matches(msg):
		return false, true
	case m.keymap.Delete.matches(msg), m.keymap.MoveIssue.matches(msg):
		// Issue-scoped credentials cannot delete or move, whatever else they
		// may edit.
		return false, true
	case m.keymap.Close.matches(msg), m.keymap.CloseWithEvidence.matches(msg), m.keymap.Reopen.matches(msg), m.keymap.SetDates.matches(msg):
		return true, true
	case m.keymap.NewChild.matches(msg), m.keymap.SetPriority.matches(msg):
		// The list acts on its selected row as the detail view acts on its issue.
		return true, true
	case !m.detailIsActive():
		return false, false
	case m.keymap.SetRecurrence.matches(msg):
		return true, true
	case (m.attachmentsEnabled || (m.authCapabilitiesRequired && !m.authCapabilitiesReady)) && m.keymap.UploadAttachment.matches(msg):
		return true, true
	case m.attachmentsEnabled && m.keymap.UnlinkAttachment.matches(msg) && m.detail.detailFocus == focusAttachments:
		return true, true
	case m.keymap.SetParent.matches(msg):
		return false, true
	default:
		return true, m.keymap.EditBody.matches(msg) ||
			m.keymap.NewComment.matches(msg) || m.keymap.ReplyComment.matches(msg) || m.keymap.AddLabel.matches(msg) ||
			m.keymap.RemoveLabel.matches(msg) || m.keymap.AssignOwner.matches(msg) ||
			m.keymap.ClearOwner.matches(msg) || m.keymap.TimedAssignment.matches(msg) ||
			m.keymap.AddBlocker.matches(msg) ||
			m.keymap.AddLink.matches(msg)
	}
}

// applyDetailViewportCache copies the latest terminal dimensions into
// dm and recomputes the split-pane cache. Run this after installing a
// fresh detailModel (open/jump/follow) or after a layout toggle so
// PgUp/PgDn page-stepping and scrollViewportBy's EOF clamp see correct
// viewport dimensions on the very first key press, without waiting
// for the next tea.WindowSizeMsg. Without this seed, viewportDims
// returns ok=false and pageStep degrades to detailFallbackPageStep.
func (m Model) applyDetailViewportCache(dm detailModel) detailModel {
	dm.lastTermWidth = m.width
	dm.lastTermHeight = m.contentHeight()
	return m.cacheDetailViewport(dm)
}

func (m Model) applyListViewportCache() Model {
	m.list.pageRows = m.listRenderedDataRows()
	if m.input.kind == inputSearchBar {
		width := m.width
		if m.layout == splitlayout.Split {
			width = m.splitGeometry().ListInnerW
		}
		field := &m.input.fields[0]
		pos := field.input.Position()
		// Reserve the slash and end cursor, then refresh the visible window.
		field.input.SetWidth(titleBarInnerWidth(width) - 2)
		field.input.CursorEnd()
		field.input.SetCursor(pos)
	}
	return m
}

func (m Model) listRenderedDataRows() int {
	height := m.contentHeight()
	if m.width <= 0 || height <= 0 {
		return 0
	}
	if m.layout == splitlayout.Split {
		innerH := max(m.splitGeometry().ListInnerH, 2)
		return max(1, innerH-2)
	}
	if height < listMinHeight {
		return max(0, height-3)
	}
	footerLines := helpLines(listHelpRows(m.list, m.chrome()), m.width)
	bodyRows := max(height-2-1-footerLines, listBodyFloor)
	return max(1, bodyRows-1)
}

func (m Model) cacheDetailViewport(dm detailModel) detailModel {
	dm.lastDetailWidth = 0
	dm.lastDetailHeight = 0
	dm.lastDetailSplit = false
	if m.layout != splitlayout.Split {
		return dm
	}
	g := m.splitGeometry()
	innerW := g.DetailInnerW
	innerH := g.DetailInnerH
	if innerW < 10 {
		innerW = 10
	}
	if innerH < 2 {
		innerH = 2
	}
	dm.lastDetailWidth = innerW
	dm.lastDetailHeight = innerH
	dm.lastDetailSplit = true
	return dm
}

// openInput constructs the inputState for a kind and applies the
// initial state mutations the input needs (e.g. preFilter snapshot
// for bars; issue context for panel prompts). For inline command
// bars, the search/owner buffer pre-fills from the existing filter
// so the user can refine an active filter without retyping. For
// panel-local prompts, the issue number lands in the prompt title
// AND the formTarget rides on inputState.target so the autocomplete
// dispatch (label suggestions) can scope to the right project. For
// the centered new-issue form (Plan 8 commit 4), the form has no
// issue context — ctrl+o dispatches CreateIssue with the four-field
// payload (ctrl+s remains compatible). For other centered forms
// (edit-body, comment), openInput
// delegates to openBodyEditForm / openCommentForm — they need extra
// context (current body, issue target) so they're called directly
// from the detail key handler instead of via openInputMsg.
//
// inputLabelPrompt opens with a parallel dispatchLabelFetch so the
// suggestion menu can render its first frame populated (or with a
// "loading…" placeholder for the round trip's duration). Other
// panel-prompt kinds don't need a fetch — the `-` prompt sources
// from dm.issue.Labels (already loaded), and the others (owner /
// parent / blocker / link) have no autocomplete in this commit.
func (m Model) openInput(kind inputKind) (Model, tea.Cmd) {
	return m.openInputFromMsg(openInputMsg{kind: kind})
}

func (m Model) openInputFromMsg(msg openInputMsg) (Model, tea.Cmd) {
	kind := msg.kind
	switch {
	case kind == inputSearchBar:
		s := newSearchBar(m.list.filter)
		s.preListSelection = snapshotListSelection(m.list)
		s.preRanked = m.list.ranked
		m.input = s
		m = m.syncDaemonSearch()
		m = m.applyListViewportCache()
		m = m.captureSearchSplitDetail()
		return m.askDaemonIfStale()
	case kind == inputNewIssueForm:
		m.nextFormGen++
		s := newNewIssueForm()
		if msg.parentShortID != nil {
			s = newNewIssueFormWithParent(*msg.parentShortID)
		}
		s.formGen = m.nextFormGen
		m.input = s
	case kind == inputFilterForm:
		m.nextFormGen++
		s := newFilterForm(m.list.filter, m.scope)
		s.formGen = m.nextFormGen
		m.input = s
	case kind.isPanelPrompt():
		target := m.panelPromptTarget()
		m.input = newPanelPrompt(kind, target)
		m.nextFormGen++
		m.input.formGen = m.nextFormGen
		if kind == inputLabelPrompt {
			return m.dispatchLabelFetchIfNeeded(target.projectID)
		}
	}
	return m, nil
}

// panelPromptTarget builds the formTarget for a detail-side panel
// prompt: scopePID is authoritative (works for both single-project
// and all-projects scope), issueShortID + detailGen come from the
// open detail's identity. Zero values when no detail is open
// (defensive — shouldn't happen via the normal key path).
func (m Model) panelPromptTarget() formTarget {
	if m.detail.issue == nil {
		return formTarget{}
	}
	return formTarget{
		projectID:    m.detail.scopePID,
		issueShortID: m.detail.issue.ShortID,
		detailGen:    m.detail.gen,
	}
}

// dispatchLabelFetchIfNeeded triggers a label fetch only when the
// cache has no entry for pid. Re-opening the prompt against a project
// we already cached must NOT churn a redundant request — the cache's
// existing entry (and any in-flight fetch flagged on it) is the
// authoritative source. Returns the model and either the dispatch
// cmd or nil.
func (m Model) dispatchLabelFetchIfNeeded(pid int64) (Model, tea.Cmd) {
	if pid == 0 || m.projectLabels == nil {
		return m, nil
	}
	if _, ok := m.projectLabels.byProject[pid]; ok {
		return m, nil
	}
	return m.dispatchLabelFetch(pid)
}

// openBodyEditForm opens the centered body editor for the currently-
// open detail issue. Allocates a fresh formGen so a stale editor
// return from a previous form is rejected. Returns the model
// untouched if there's no open detail issue.
//
// projectID comes from m.detail.scopePID (the issue's actual project),
// not m.scope.projectID — the latter is 0 in all-projects scope and
// would route the save to /api/v1/projects/0/...
func (m Model) openBodyEditForm() Model {
	if m.detail.issue == nil {
		return m
	}
	if m.detail.issue.BodyOmitted && m.detail.issue.Body == "" {
		m.detail.status = statusStyle.Render(bodyNotLoadedStatus)
		return m
	}
	target := formTarget{
		projectID:    m.detail.scopePID,
		issueShortID: m.detail.issue.ShortID,
		detailGen:    m.detail.gen,

		contentRevision: m.detail.issue.ContentRevision,
	}
	m.nextFormGen++
	form := newBodyEditForm(target, m.detail.issue.Body)
	form.formGen = m.nextFormGen
	m.input = form
	return m
}

// openCommentForm opens the centered comment editor for the
// currently-open detail issue. See openBodyEditForm for why projectID
// is sourced from m.detail.scopePID, not m.scope.projectID.
func (m Model) openCommentForm() Model {
	if m.detail.issue == nil {
		return m
	}
	target := formTarget{
		projectID:    m.detail.scopePID,
		issueShortID: m.detail.issue.ShortID,
		detailGen:    m.detail.gen,
	}
	m.nextFormGen++
	form := newCommentForm(target)
	form.formGen = m.nextFormGen
	m.input = form
	return m
}

// openTypedReplyForm captures canonical identity before the selection changes.
func (m Model) openTypedReplyForm(kind string) Model {
	if m.detail.issue == nil || m.detail.issue.Status != "open" || m.detail.activeTab != tabComments || m.detail.tabCursor < 0 || m.detail.tabCursor >= len(m.detail.comments) {
		return m
	}
	c := m.detail.comments[m.detail.tabCursor]
	if c.UID == "" {
		return m
	}
	m = m.openCommentForm()
	m.input.target.issueUID = m.detail.issue.UID
	m.input.target.replyUID = c.UID
	m.input.target.replyKind = kind
	m.input.title = kind + " " + c.Handle + " (Ctrl+r changes kind)"
	return m
}

// routeInputKey delivers a key into the active input shell and
// applies the resulting action. Bars apply their buffer to lm.filter
// live on every keystroke (no debounce — filters are client-side).
// Panel prompts (M3b) commit on action only — no live mirror; they
// dispatch the mutation via dispatchPanelPromptCommit. The prompt stays
// open until the response succeeds; cancel restores any pre-open snapshot (bars only).
//
// Label prompts (`+` / `-`) post-process the input: ↑/↓ already
// adjusted suggestHighlight in inputState.Update; we wrap it modulo
// the visible-suggestion count here. Tab completes the buffer to the
// highlighted suggestion's label (suggestion source is computed at
// the Model level — see suggestionsForPrompt).
func (m Model) routeInputKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if m.input.kind == inputCommentForm && m.input.target.replyUID != "" && !m.input.saving {
		if msg.String() == "ctrl+r" {
			kinds := []string{"reply", "confirm", "refute", "supersede"}
			index := slices.Index(kinds, m.input.target.replyKind)
			m.input.target.replyKind = kinds[(index+1)%len(kinds)]
			m.input.target.forceReply = false
			m.input.err = ""
			m.input.title = m.input.target.replyKind + " reply (Ctrl+r changes kind)"
			return m, nil
		}
		if msg.String() == "ctrl+f" && strings.Contains(m.input.err, "duplicate_reply") {
			m.input.target.forceReply = true
			return m.commitFormInput(inputCommentForm)
		}
	}
	if msg.String() == "ctrl+f" && !m.input.saving && m.input.isRefusedDuplicate() {
		return m.commitNewIssueForm(true)
	}

	if m.input.kind.isPanelPrompt() {
		if m.input.saving {
			if isAttachmentPrompt(m.input.kind) {
				return m.routeTransferKey(msg)
			}
			return m, nil
		}
		m.input.err = ""
	}
	if m.input.kind == inputSearchBar {
		if next, cmd, handled := m.routeSearchInputKey(msg); handled {
			return next, cmd
		}
	}
	prevKind := m.input.kind
	next, action := m.input.Update(msg)
	m.input = next
	if prevKind == inputCommentForm && m.input.fieldValue(fieldComment) != m.input.target.submittedBody {
		m.input.target.forceReply = false
	}
	if prevKind == inputNewIssueForm && strings.Contains(m.input.err, "duplicate_candidates") && !m.input.isRefusedDuplicate() {
		m.input.err = "" // the warning was about the draft before this edit
	}
	switch action {
	case actionCommit:
		return m.commitInput()
	case actionCancel:
		return m.requestInputCancel()
	case actionEditorHandoff:
		return m.handoffToEditor()
	}
	var searchCmd tea.Cmd
	if m.input.kind.isCommandBar() {
		m = m.applyLiveBarFilter()
		m, searchCmd = m.debounceDaemonSearch()
	}
	if isLabelPromptKind(prevKind) {
		m = m.applyLabelPromptKey(msg)
	}
	return m, searchCmd
}

func (m Model) routeSearchInputKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if m.keymap.DaemonSearch.matches(msg) {
		next, cmd := m.toggleDaemonSearch()
		return next, cmd, true
	}
	if m.input.searchFocus == searchFocusQuery {
		switch msg.String() {
		case "enter":
			m.input.searchFocus, m.input.searchSubmitted = searchFocusResults, true
			next, askCmd := m.askDaemonIfStale()
			next.list = next.list.syncSelection(next.list.visibleRows())
			next, cmd := next.submitSearch()
			next, cmd = next.followSearchResultIfNeeded(combineCmds(askCmd, cmd))
			return next, cmd, true
		case "up", "down":
			m.input.searchFocus = searchFocusResults
			next, askCmd := m.askDaemonIfStale()
			next, cmd := next.dispatchListKey(msg)
			next, cmd = next.followSearchResultIfNeeded(combineCmds(askCmd, cmd))
			return next, cmd, true
		}
		return m, nil, false
	}

	switch msg.String() {
	case "up", "down":
		next, cmd := m.dispatchListKey(msg)
		return next, cmd, true
	case "esc", "/":
		m.input.searchFocus, m.input.searchSubmitted = searchFocusQuery, false
		return m, nil, true
	case "enter":
		next, cmd := m.commitSearchResults()
		return next, cmd, true
	default:
		return m, nil, true
	}
}

func (m Model) followSearchResultIfNeeded(prior tea.Cmd) (Model, tea.Cmd) {
	if m.layout != splitlayout.Split {
		return m, prior
	}
	if _, ok := pickHighlightedIssue(m.list); !ok {
		m.nextDetailFollowGen++
		m.detail = m.applyDetailViewportCache(newDetailModel())
		return m, prior
	}
	return m.followHighlightedIssueIfNeeded(prior)
}

// restoreSearchDetailIfNeeded bypasses the ordinary split-only search-result
// gate after an active search has owned a split detail pane, so a later stacked
// resize cannot leave that hidden pane pinned to the canceled result.
func (m Model) restoreSearchDetailIfNeeded(
	snapshot *detailModel, prior tea.Cmd,
) (Model, tea.Cmd) {
	if iss, ok := pickHighlightedIssue(m.list); ok {
		pid := detailProjectID(iss, m.scope)
		if detailModelMatches(snapshot, iss.UID, pid) {
			liveMatches := detailModelMatches(&m.detail, iss.UID, pid)
			if liveMatches {
				// Preserve the newer live generation and its fetched content while
				// restoring the pre-search presentation/navigation state and any
				// mutation outcome that advanced only on the saved generation. The
				// refetch replaces outstanding live reads, so older requests cannot win.
				saved := cloneDetailModel(*snapshot)
				m.detail.detailFocus = saved.detailFocus
				m.detail.activeTab = saved.activeTab
				m.detail.scroll = saved.scroll
				m.detail.tabCursor = saved.tabCursor
				m.detail.childCursor = saved.childCursor
				m.detail.attachmentCursor = saved.attachmentCursor
				m.detail = m.detail.keepAttachmentCursor(saved.selectedAttachmentID())
				m.detail.navStack = saved.navStack
				m.detail.tabExplicit = saved.tabExplicit
				if snapshot.status != "" {
					m.detail.status = snapshot.status
					m.detail.err = snapshot.err
				}
				return m, combineCmds(prior, m.refetchRestoredDetail())
			}
			// Installing the snapshot replaces a search-owned live target.
			// Invalidate its pending debounce tick without scheduling a fetch.
			m.nextDetailFollowGen++
			m.detail = m.applyDetailViewportCache(cloneDetailModel(*snapshot))
			return m, combineCmds(prior, m.refetchRestoredDetail())
		}
		return m.followHighlightedIssueIfNeeded(prior)
	}
	// No restored row can drive scheduleDetailFollow. Invalidate the search's
	// pending tick directly, then reinstate its inherited detail model or clear
	// a pane that the search itself created.
	m.nextDetailFollowGen++
	if !m.canRestoreSearchDetail(snapshot) {
		m.detail = m.applyDetailViewportCache(newDetailModel())
		return m, prior
	}
	m.detail = m.applyDetailViewportCache(cloneDetailModel(*snapshot))
	return m, combineCmds(prior, m.refetchRestoredDetail())
}

func (m Model) canRestoreSearchDetail(snapshot *detailModel) bool {
	return snapshot != nil && (m.list.filter.Date == "" || snapshot.issue == nil || matchesDate(m.list.cachedIssue(*snapshot.issue), m.list.filter))
}

// cachedIssue returns the list's current row for iss, or iss when the list
// no longer holds it, so date checks see a refetch that moved the issue.
func (lm listModel) cachedIssue(iss tuiclient.Issue) tuiclient.Issue {
	for _, cached := range lm.issues {
		if cached.UID == iss.UID {
			return cached
		}
	}
	return iss
}

func (m *Model) refetchRestoredDetail() tea.Cmd {
	if m.api == nil {
		return nil
	}
	return m.detail.refetch(m.api)
}

// captureSearchSplitDetail snapshots the first populated split detail model an
// active search inherits. It runs before split bootstrap so a detail created
// from the live query is never mistaken for pre-search state.
func (m Model) captureSearchSplitDetail() Model {
	if !m.input.kind.isCommandBar() || m.layout != splitlayout.Split {
		return m
	}
	if m.input.preSplitDetailCaptured {
		return m
	}
	m.input.preSplitDetailCaptured = true
	if m.detail.issue != nil {
		snapshot := cloneDetailModel(m.detail)
		m.input.preSplitDetail = &snapshot
		m.input.restoreSplitDetail = true
	}
	return m
}

// syncSearchDetailSnapshot mirrors current live read results and independent
// generation-matched mutation outcomes into the saved pre-search model. Fetch
// results flow through detailModel.applyFetched, while mutation completions
// share the state-only portion of detailModel.applyMutation. The snapshot keeps
// its tab, cursor, scroll, and navigation state; restoring it refetches.
func (m Model) syncSearchDetailSnapshot(msg tea.Msg) Model {
	if !m.input.kind.isCommandBar() || m.input.preSplitDetail == nil {
		return m
	}
	if mut, ok := msg.(mutationDoneMsg); ok {
		if m.staleConnMsg(mut.connGen) {
			return m
		}
		updated, applied := m.input.preSplitDetail.applyMutationState(mut)
		if !applied {
			return m
		}
		snapshot := cloneDetailModel(updated)
		m.input.preSplitDetail = &snapshot
		return m
	}
	if !isDetailFetchMsg(msg) {
		return m
	}
	// Synthetic zero-sequence messages remain available to focused model
	// tests; actual reads must belong to the active dispatch before mirroring.
	if _, seq, _ := detailReadResult(msg); seq != 0 && !m.detail.readResultCurrent(msg) {
		return m
	}
	updated, applied := m.input.preSplitDetail.applyFetchedIfFresh(msg)
	if !applied {
		return m
	}
	snapshot := cloneDetailModel(updated)
	m.input.preSplitDetail = &snapshot
	return m
}

func combineCmds(first, second tea.Cmd) tea.Cmd {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		return tea.Batch(first, second)
	}
}

func detailModelMatches(detail *detailModel, uid string, pid int64) bool {
	return detail != nil && detail.issue != nil &&
		detail.issue.UID == uid && detail.scopePID == pid
}

// markSearchSplitDetailOwned records that the active search has controlled a
// visible split detail pane. The marker is monotonic for the search lifetime:
// once set, cancel must restore that pane even after a later stacked resize.
// It is state-only so layout changes never introduce another follow command.
func (m Model) markSearchSplitDetailOwned() Model {
	if m.input.kind.isCommandBar() && m.layout == splitlayout.Split && m.detail.issue != nil {
		m.input.restoreSplitDetail = true
	}
	return m
}

func (m Model) followHighlightedIssueIfNeeded(prior tea.Cmd) (Model, tea.Cmd) {
	if m.attention.returnToAttention {
		return m, prior
	}
	iss, ok := pickHighlightedIssue(m.list)
	if !ok {
		return m, prior
	}
	pid := detailProjectID(iss, m.scope)
	if m.detail.issue != nil && m.detail.issue.UID == iss.UID && m.detail.scopePID == pid {
		return m, prior
	}
	m, follow := m.scheduleDetailFollow()
	if prior == nil {
		return m, follow
	}
	if follow == nil {
		return m, prior
	}
	return m, tea.Batch(prior, follow)
}

// applyLabelPromptKey post-processes a key into a label prompt:
// wraps suggestHighlight modulo the suggestion count and (on Tab)
// completes the buffer to the highlighted suggestion's label. The
// input layer signals "handled" for ↑/↓/⇥ but doesn't have the
// suggestion list in scope; this is where the wrap + completion run.
func (m Model) applyLabelPromptKey(msg tea.KeyPressMsg) Model {
	key := msg.String()
	visible := filterSuggestions(m.suggestionsForPrompt(m.input), m.activeBuffer())
	n := len(visible)
	if n == 0 {
		m.input.suggestHighlight = 0
		return m
	}
	m.input.suggestHighlight = ((m.input.suggestHighlight % n) + n) % n
	picked := visible[m.input.suggestHighlight].Label
	if key == "up" || key == "down" {
		m.input.suggestPicked = picked
	} else if f := m.input.activeField(); key == "tab" && f != nil {
		f.setValue(picked)
		// SetCursor takes a rune index (clamped against the
		// bubbles textinput's internal []rune buffer); use
		// utf8.RuneCountInString so multi-byte labels position
		// the cursor at the end visually rather than past it.
		f.input.SetCursor(utf8.RuneCountInString(picked))
		m.input.fields[m.input.active] = *f
		m.input.suggestPicked = ""
	}
	return m
}

// followPickedSuggestion moves the highlight back to the picked label
// after an update reorders the menu.
func (m Model) followPickedSuggestion() Model {
	if i := m.pickedSuggestionRow(); i >= 0 {
		m.input.suggestHighlight = i
	}
	return m
}

// pickedSuggestionRow is the menu row of the picked label, or -1 when
// nothing is picked or the menu no longer lists it.
func (m Model) pickedSuggestionRow() int {
	if m.input.suggestPicked == "" {
		return -1
	}
	visible := filterSuggestions(m.suggestionsForPrompt(m.input), m.activeBuffer())
	return slices.IndexFunc(visible, func(lc tuiclient.LabelCount) bool {
		return lc.Label == m.input.suggestPicked
	})
}

// suggestionsForPrompt returns the suggestion source for an open
// label prompt. `+` reads from the per-project label cache; `-` from
// the open detail's currently-attached labels (no separate fetch
// needed — dm.issue.Labels is authoritative). Returns nil for any
// other kind so callers can use the empty slice as a "no menu" gate.
func (m Model) suggestionsForPrompt(s inputState) []tuiclient.LabelCount {
	switch s.kind {
	case inputLabelPrompt:
		if m.projectLabels == nil {
			return nil
		}
		return m.projectLabels.byProject[s.target.projectID].labels
	case inputRemoveLabelPrompt:
		var attached []string
		if m.detail.issue != nil {
			attached = m.detail.issue.Labels
		}
		out := make([]tuiclient.LabelCount, len(attached))
		for i, l := range attached {
			// Count is irrelevant for `-` — the renderer omits the
			// count column when every entry has count==0.
			out[i] = tuiclient.LabelCount{Label: l, Count: 0}
		}
		return out
	}
	return nil
}

// filterSuggestions returns a copy of all sorted by count desc, then
// label asc, with a case-insensitive prefix filter applied. For `-`
// where counts are 0, the count tie reduces the order to label asc
// — the secondary sort is the effective one.
func filterSuggestions(all []tuiclient.LabelCount, prefix string) []tuiclient.LabelCount {
	out := make([]tuiclient.LabelCount, 0, len(all))
	pfx := strings.ToLower(strings.TrimSpace(prefix))
	for _, lc := range all {
		if pfx == "" || strings.HasPrefix(strings.ToLower(lc.Label), pfx) {
			out = append(out, lc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	return out
}

// handoffToEditor launches editorCmd on the current form's buffer,
// tagging the request with the form's formGen so the eventual
// editorReturnedMsg can reject itself if the form was closed or
// re-opened in the meantime. The form state stays in m.input — the
// editor return writes back into the textarea instead of submitting.
func (m Model) handoffToEditor() (Model, tea.Cmd) {
	if !m.input.kind.isCenteredForm() {
		return m, nil
	}
	f := m.input.activeField()
	if f == nil {
		return m, nil
	}
	editorKind := editorKindFor(m.input.kind)
	return m, editorCmd(editorKind, f.value(), m.input.formGen)
}

// routeDetailFormKey intercepts the detail-view `e` and `c` keys
// and opens the corresponding centered form instead of letting them
// reach the (now-removed) shell-out path. Returns ok=false for
// non-detail views so the key falls through to dispatchToView.
//
// The form needs Model-level state (m.input + nextFormGen counter),
// so this can't live in detail.Update. Gated by view + the absence
// of an open issue so an `e` press during loading is a no-op.
//
// In M6 split layout, the same gates apply but use focus instead of
// view: the detail pane only owns `e` / `c` when m.focus ==
// focusDetail. This keeps the list-pane `c` (clear filters) reachable
// when focus is on the list.
func (m Model) routeDetailFormKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if !m.detailIsActive() || m.detail.issue == nil {
		return m, nil, false
	}
	switch {
	case m.keymap.ReplyComment.matches(msg):
		return m.openTypedReplyForm("reply"), nil, true
	case m.keymap.EditBody.matches(msg):
		return m.openBodyEditForm(), nil, true
	case m.keymap.NewComment.matches(msg):
		return m.openCommentForm(), nil, true
	}
	return m, nil, false
}

// detailIsActive reports whether the detail pane currently owns key
// dispatch. In stacked layout that's m.view == viewDetail; in split
// layout it's m.focus == focusDetail. Used by routeDetailFormKey
// and other Model-level handlers that need to act on "the user is
// looking at detail right now."
func (m Model) detailIsActive() bool {
	if m.layout == splitlayout.Split {
		return m.focus == focusDetail
	}
	return m.view == viewDetail
}

// detailPaneVisible reports whether the detail pane is currently
// visible to the user. True for: viewDetail in stacked, OR viewList
// in split mode (where the detail pane sits next to the list). False
// for viewHelp / viewEmpty (full-screen overlays that hide both
// panes) or when the layout doesn't show detail at all.
//
// detailIsActive() alone is insufficient: in split mode focus can be
// focusDetail while m.view == viewHelp or viewEmpty (a full-screen
// overlay that hides the detail pane). Async messages — most notably
// jumpDetailMsg — must reject those hidden-view cases so a queued
// jump can't silently mutate the hidden detail state and dispatch
// fetches against an issue the user is no longer looking at.
func (m Model) detailPaneVisible() bool {
	if m.view != viewList && m.view != viewDetail {
		return false
	}
	return m.detailIsActive()
}

// detailRefreshEligible reports whether an open detail should receive
// background freshness reads. Stacked Help retains the detail it covers, and
// split layout keeps its detail current regardless of focus or overlay.
func (m Model) detailRefreshEligible() bool {
	return m.view == viewDetail ||
		(m.view == viewHelp && m.prevView == viewDetail) ||
		m.layout == splitlayout.Split
}

// listIsActive is the focusList counterpart of detailIsActive. In
// stacked layout it's m.view == viewList; in split layout it's
// m.focus == focusList.
func (m Model) listIsActive() bool {
	if m.layout == splitlayout.Split {
		return m.focus == focusList
	}
	return m.view == viewList
}

// routeMutationToActivePane is the active-pane mutation dispatcher.
// In stacked layout it forwards to the m.view-keyed pane (matching
// the existing dispatchToView path); in split layout it forwards to
// the focused pane regardless of m.view.
func (m Model) routeMutationToActivePane(mut mutationDoneMsg) (tea.Model, tea.Cmd) {
	if m.layout == splitlayout.Split {
		if mut.origin == "list" {
			var cmd tea.Cmd
			m.list, cmd = m.list.applyMutation(mut, m.api, m.scope)
			return m, cmd
		}
		var cmd tea.Cmd
		m.detail, cmd = m.detail.applyMutation(mut, m.api)
		return m, cmd
	}
	return m.dispatchToView(mut)
}

// editorKindFor maps a form kind onto the editorReturnedMsg kind tag.
// The tag is informational only at the Model layer (the formGen is
// what gates routing) but kept consistent with editor.go for future
// reuse. The new-issue form returns "create" so a future log/audit
// path can attribute the editor session correctly.
func editorKindFor(k inputKind) string {
	switch k {
	case inputCommentForm:
		return "comment"
	case inputBodyEditForm:
		return "edit"
	case inputNewIssueForm:
		return "create"
	case inputCloseForm:
		return "close"
	}
	return ""
}

// routeFormMutation dispatches a form-originated mutationDoneMsg.
// Success: close the form and let the rest of the app re-fetch what
// it needs. Failure: surface the error on the form's status line and
// clear saving so the user can retry. A response that arrives after
// the user already cancelled the form (or it was somehow cleared) is
// dropped.
//
// Two success paths:
//
//  1. inputNewIssueForm — route through list create handling so
//     selectedUID seeds with the new issue's UID, the cursor
//     lands on it after refetch, and the list status hint surfaces
//     ("created #N"). The form does NOT auto-open the new issue's
//     detail view; the user lands back on the list with the new row
//     selected (Plan 8 commit 4 — replaces the M4 post-create chain).
//
//  2. inputBodyEditForm / inputCommentForm — re-classify as origin=
//     detail so the existing detail applyMutation logic refreshes
//     the body / comments list.
//
// formGen guard (jobs 242/244): a response whose formGen does not
// match m.input.formGen is dropped before any branching. This catches
// the stale-handoff race where the user submits form A, esc's, opens
// form B before A's response returns; without the guard the stale
// response could close form B (isCenteredForm() match), misroute the
// payload as origin=detail, or fire batchLabelRefresh against form
// A's project. Filter form is in isCenteredForm() too — the guard
// keeps it open whenever a stray non-filter form mutation arrives.
func (m Model) routeFormMutation(mut mutationDoneMsg) (tea.Model, tea.Cmd) {
	if !m.input.kind.isCenteredForm() && !m.input.kind.isPanelPrompt() {
		return m, nil
	}
	if mut.formGen != m.input.formGen {
		return m, nil
	}
	// After a failed save the input stays open, and the held keys were not
	// meant for it.
	held := m.input.held
	m.input.held = nil
	m.input.failedMidTyping = len(held) > 0
	if m.input.kind == inputDatesForm && isRevisionConflict(mut.err) && mut.resp != nil && mut.resp.Issue != nil {
		return m.reloadDatesForm(*mut.resp.Issue), nil
	}
	if mut.err != nil {
		m.input.saving = false
		m.input.err = mut.kind + " failed: " + mut.err.Error()
		if m.input.kind == inputBodyEditForm && isRevisionConflict(mut.err) {
			m.input.err = bodyEditConflictMessage
		}
		if m.input.kind == inputCommentForm && ambiguousWriteError(mut.err) {
			m.input.err = commentUnconfirmedMessage + " (" + mut.err.Error() + ")"
		}
		if m.input.kind == inputRecurrenceForm {
			m.input.err = fmt.Sprintf(successTemplates[mut.kind].failure, mut.err.Error())
			if isRevisionConflict(mut.err) {
				return m, tea.Batch(m.reportShownError(mut.kind), m.scheduleDetailRefresh())
			}
		}
		return m, m.reportShownError(mut.kind)
	}
	// A repeat close succeeds but saves nothing, so keep what was typed.
	if m.input.kind == inputCloseForm && mut.resp != nil && !mut.resp.Changed {
		m.input.saving = false
		m.input.err = closeRepeatedMessage
		return m, nil
	}
	if m.input.kind == inputNewIssueForm {
		m.input = inputState{}
		var cmd tea.Cmd
		m.list, cmd = m.list.applyMutation(mutationDoneMsg{
			origin: "list", kind: "create", resp: mut.resp,
		}, m.api, m.scope)
		// Form-create may carry labels (inline Labels field). The
		// daemon emits only issue.created (with labels folded into the
		// payload), NOT a separate issue.labeled event — so the
		// SSE-side maybeRefetchLabels will not fire. Without an
		// explicit refresh here, the per-project label aggregate would
		// stay stale until the next project switch / restart /
		// unrelated label SSE event. Use the same hook routeMutation
		// uses; the cache-existence gate inside batchLabelRefresh
		// keeps it a no-op for projects the user never opened the
		// menu for.
		if mutAffectsLabelCounts(mut) {
			next, cmd := batchLabelRefresh(m, cmd, mut)
			return next, withConnGen(cmd, m.connGen)
		}
		return m, withConnGen(cmd, m.connGen)
	}
	target := m.input.target
	formKind := m.input.kind
	if formKind == inputDeleteForm {
		next, cmd := m.finishDelete(target)
		if mutAffectsLabelCounts(mut) {
			refreshed, cmd := batchLabelRefresh(next, cmd, mut)
			return refreshed, withConnGen(cmd, m.connGen)
		}
		return next, cmd
	}
	m.input = inputState{}
	// Hand off to the existing per-view mutation routing so the
	// detail's body / comments list updates. Re-classify as if it
	// came from detail (gen=current detail gen) so existing
	// applyMutation logic kicks in.
	if formKind == inputCloseForm || formKind == inputDatesForm || formKind == inputRecurrenceForm {
		mut.origin = target.origin
		mut.gen = target.detailGen
	} else {
		mut.origin = "detail"
		if !formKind.isPanelPrompt() {
			mut.gen = m.detail.gen
		}
	}
	next, cmd := m.routeMutation(mut)
	return next.(Model).replayHeld(held, cmd)
}

// routeEditorReturn handles editorReturnedMsg at the Model level.
// formGen > 0 means the request came from a centered form's ctrl+e
// handoff; the return is matched against the currently-open form's
// formGen and either writes the content back into the textarea or
// is dropped as stale. formGen == 0 is the legacy detail-side
// shell-out path and falls through to dm.applyEditorReturned.
//
// On editor cancel/error (non-nil err), the form stays open with
// its previous buffer intact and the err surfaces on the form's
// status line. The textarea is NOT repopulated — preserves what the
// user typed before the editor opened.
func (m Model) routeEditorReturn(msg editorReturnedMsg) (Model, tea.Cmd) {
	if f := m.cron.form; f != nil && msg.formGen != 0 && msg.formGen == f.formGen {
		if msg.err != nil {
			f.general = "editor: " + msg.err.Error()
		} else {
			f.val[f.focus] = msg.content
			f.validate()
		}
		return m, nil
	}
	if msg.formGen == 0 {
		return m, nil
	}
	if !m.input.kind.isCenteredForm() || m.input.formGen != msg.formGen {
		return m, nil
	}
	if msg.err != nil {
		m.input.err = "editor: " + msg.err.Error()
		return m, nil
	}
	if f := m.input.activeField(); f != nil {
		f.setValue(msg.content)
		m.input.fields[m.input.active] = *f
	}
	m.input.err = ""
	return m, nil
}

// applyLiveBarFilter mirrors the active bar's buffer into the
// corresponding lm.filter slot. Each keystroke re-applies the
// filter, which then narrows filteredIssues at render time without a
// network call (Search is client-side). Plan 8 commit 5a retired
// the owner bar; the filter modal's Owner axis takes its place and
// commits via commitFilterForm rather than per-keystroke.
func (m Model) applyLiveBarFilter() Model {
	if m.input.kind == inputNone {
		return m
	}
	field := m.input.activeField()
	if field == nil {
		return m
	}
	v := field.value()
	if m.input.kind == inputSearchBar {
		m.list.filter.Search = v
		m = m.syncDaemonSearch()
	}
	// Filter changed — clamp the cursor to the new visible-row count
	// so the highlighted row never falls past the end.
	m.list = m.list.clampCursorToFilter()
	return m
}

// commitInput closes command bars, keeping the live-mirrored filter applied.
// Panel prompts dispatch their trimmed buffer through dispatchPanelPromptCommit
// and stay open until routeFormMutation accepts a successful response.
//
// For centered forms, commitInput keeps the form open with
// saving=true while the mutation is in flight (so a duplicate
// canonical ctrl+o or compatible ctrl+s is absorbed by the form's
// updateForm gate). The form is
// closed by routeFormMutation when the response arrives. Per-form
// gates: comments require non-empty content; body edits allow empty
// (clearing a body is legitimate); the new-issue form requires a
// non-blank Title and normalizes Labels/Owner.
//
// Plan 8 commit 5a: the filter form branches BEFORE the
// isCenteredForm() check. The filter form IS in isCenteredForm() for
// rendering (overlayModal needs to know to draw it), but its commit
// is filter-apply-and-refetch, not mutation-dispatch. Without the
// explicit early branch, canonical ctrl+o (or compatible ctrl+s) on
// the filter modal would fall into commitFormInput, set saving=true,
// and wait forever for a mutationDoneMsg that never arrives (no daemon round-trip is in
// flight). Order matters here.
func (m Model) commitInput() (Model, tea.Cmd) {
	kind := m.input.kind
	if kind == inputFilterForm {
		return m.commitFilterForm(m.input)
	}
	rawBuf := ""
	if f := m.input.activeField(); f != nil {
		rawBuf = f.value()
	}
	if kind.isCenteredForm() {
		return m.commitFormInput(kind)
	}
	trimmed := strings.TrimSpace(rawBuf)
	if picked := m.input.suggestPicked; picked != "" {
		if m.pickedSuggestionRow() < 0 {
			m.input.err = textsafe.Line(picked) + " is no longer listed"
			return m, nil
		}
		trimmed = picked
	}
	if kind.isPanelPrompt() && trimmed != "" {
		if kind == inputAttachmentUploadPrompt {
			return m.commitAttachmentPrompt(rawBuf)
		}
		if kind == inputAttachmentSavePrompt {
			return m.commitAttachmentPrompt(trimmed)
		}
		if kind == inputParentPrompt && m.modal != modalReplaceParent {
			m.input.replaceParent, m.input.replaceRevision = "", 0
			if issue := m.detail.issue; issue != nil {
				project := m.projectsByID[issue.ProjectID]
				if changesParent(project, m.detail.parent, trimmed) {
					m.input.replaceParent = parentRefFrom(project, m.detail.parent)
					m.input.replaceRevision = issue.Revision
					m.modal = modalReplaceParent
					return m, nil
				}
			}
		}
		var cmd tea.Cmd
		m.detail, cmd = m.detail.dispatchPanelPromptCommit(m.api, kind, trimmed, m.input.replaceRevision)
		if cmd != nil {
			m.input.saving = true
			m.input.err = ""
			formGen := m.input.formGen
			return m, withConnGen(func() tea.Msg {
				mut := cmd().(mutationDoneMsg)
				mut.origin = "form"
				mut.formGen = formGen
				return mut
			}, m.connGen)
		}
	}
	if kind == inputSearchBar {
		// Closing the bar ends the live ranked view, so the rows can change
		// to a plain text filter; selection and the split detail follow.
		prevPID, prevUID, prevHas := highlightedIdentity(m.list)
		m.input = inputState{}
		m = m.syncDaemonSearch()
		m.list = m.list.clampCursorToFilter()
		m.list = m.list.syncSelection(m.list.visibleRows())
		return m.reconcileSplitDetailAfterRefetch(prevPID, prevUID, prevHas)
	}
	m.input = inputState{}
	return m, nil
}

// commitFilterForm reads the five filter axes off the form and
// applies them to lm.filter as a single atomic update. Cursor and
// selectedUID are reset so the next render lands on a fresh row
// (the prior selection may no longer match the new filter, and a
// clamp would be less predictable than starting at the top); the
// status line clears so any prior mutation hint doesn't linger over
// the new view. The form clears in one step; all filters are applied
// client-side over the cached all-status working set.
//
// Mirrors the s/c convention in applyFilterKey — explicit "I changed
// the filter" intent overrides the implicit "follow the same issue
// across refetches" intent.
func (m Model) commitFilterForm(form inputState) (Model, tea.Cmd) {
	if form.fieldValue(fieldStatus) == "closed" && form.fieldValue(fieldDate) != "any" {
		form.err = "Today and Scheduled show open issues only"
		m.input = form
		return m, nil
	}
	prevPID, prevUID, prevHas := highlightedIdentity(m.list)
	previousSearch := m.list.filter.Search
	m.list.filter = tuiclient.ListFilter{
		Status: form.fieldValue(fieldStatus),
		Owner:  strings.TrimSpace(form.fieldValue(fieldOwner)),
		Search: strings.TrimSpace(form.fieldValue(fieldSearch)),
		Labels: normalizeLabels(form.fieldValue(fieldLabels)),
		Date:   form.fieldValue(fieldDate),
	}
	if m.list.filter.Date == "any" {
		m.list.filter.Date = ""
	}
	m.list.filter = stampDay(m.list.filter)
	// "all" is the surface label for "no Status filter"; the wire
	// expects an empty string.
	if m.list.filter.Status == "all" {
		m.list.filter.Status = ""
	}
	m.list.cursor = 0
	m.list.selectedUID = ""
	m.list.status = ""
	m.input = inputState{}
	m, cmd := m.reconcileSplitDetailAfterRefetch(prevPID, prevUID, prevHas)
	cmd = combineCmds(cmd, m.checkDateFilter())
	if m.list.filter.Search != previousSearch {
		var searchCmd tea.Cmd
		m, searchCmd = m.submitSearch()
		cmd = combineCmds(cmd, searchCmd)
	}
	return m, cmd
}

type dateFilterCheckedMsg struct {
	connGen  uint64
	checkGen uint64
	mode     string
	err      error
}

func (m Model) isCurrentDateFilterCheck(result dateFilterCheckedMsg) bool {
	return !m.staleConnMsg(result.connGen) && m.dateFilterCheckGen == result.checkGen && m.list.filter.Date == result.mode
}

type dateFilterAPI interface {
	CheckDateFilter(context.Context) error
}

func (m *Model) checkDateFilter() tea.Cmd {
	m.dateFilterCheckGen++
	api, ok := m.api.(dateFilterAPI)
	if !ok || m.list.filter.Date == "" {
		return nil
	}
	return dateFilterCheckCommand(api, dateFilterCheckedMsg{connGen: m.connGen, checkGen: m.dateFilterCheckGen, mode: m.list.filter.Date})
}

func dateFilterCheckCommand(api dateFilterAPI, result dateFilterCheckedMsg) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		result.err = api.CheckDateFilter(ctx)
		return result
	}
}

// commitFormInput handles canonical ctrl+o and compatible ctrl+s on a
// centered form. The form stays open with saving=true while the daemon
// round-trip runs; the arriving mutationDoneMsg closes it (success:
// clear and update
// detail / list; error: surface on the form's status line and leave
// open). Render-side sanitization elsewhere handles display safety;
// mutation payloads go to the wire untouched so the user's content
// is preserved exactly.
//
// formGen is captured before dispatch and threaded into the response
// so routeFormMutation can drop a stale response that arrives after
// the user closed this form and opened a different one (jobs 242/244).
func (m Model) commitFormInput(kind inputKind) (Model, tea.Cmd) {
	if kind == inputNewIssueForm {
		return m.commitNewIssueForm(false)
	}
	if kind == inputDatesForm {
		return m.commitDatesForm()
	}
	if kind == inputDeleteForm {
		return m.commitDeleteForm()
	}
	if kind == inputRecurrenceForm {
		return m.commitRecurrenceForm()
	}
	if kind == inputCloseForm {
		in, err := closeInputFromForm(m.input, m.list.actor)
		if err != nil {
			m.input.err = err.Error()
			return m, m.reportShownError("close")
		}
		if m.undoCloseEntryID != 0 {
			return m.dispatchUndoEvidenceClose(in)
		}
		m.input.saving = true
		m.input.err = ""
		return m, withConnGen(dispatchFormClose(m.api, m.input.target, in, m.input.formGen), m.connGen)
	}
	rawBuf := ""
	if f := m.input.activeField(); f != nil {
		rawBuf = f.value()
	}
	if kind == inputCommentForm {
		rawBuf = m.input.fieldValue(fieldComment)
		if rawBuf != m.input.target.submittedBody || m.input.target.replyKind != m.input.target.submittedKind {
			m.input.target.forceReply = false
		}
		if (m.input.target.replyKind == "confirm" || m.input.target.replyKind == "refute") && !db.VerdictBodyQualifies(rawBuf) {
			m.input.err = "Confirm and refute replies need at least 40 characters of evidence"
			return m, nil
		}
		if m.input.target.idempotencyKey == "" || rawBuf != m.input.target.submittedBody || m.input.target.replyKind != m.input.target.submittedKind {
			key, err := uid.New()
			if err != nil {
				m.input.err = err.Error()
				return m, nil
			}
			m.input.target.idempotencyKey = key
			m.input.target.submittedBody = rawBuf
			m.input.target.submittedKind = m.input.target.replyKind
		}
	}
	if kind == inputCommentForm && strings.TrimSpace(rawBuf) == "" {
		m.input.err = "comment cannot be empty"
		return m, nil
	}
	m.input.saving = true
	m.input.err = ""
	target := m.input.target
	formGen := m.input.formGen
	switch kind {
	case inputCommentForm:
		return m, withConnGen(dispatchFormAddComment(m.api, target, rawBuf, m.list.actor, formGen), m.connGen)
	case inputBodyEditForm:
		return m, withConnGen(dispatchFormEditBody(m.api, target, rawBuf, m.list.actor, formGen), m.connGen)
	}
	return m, nil
}

// commitNewIssueForm reads Title/Body/Labels/Owner/Parent by fieldID,
// normalizes Labels, Owner, and Parent, gates on a non-blank Title, and
// dispatches CreateIssue.
// Title is sent untrimmed so deliberate leading/trailing whitespace
// survives (mirrors the legacy inline-row contract). Labels are
// comma-split with per-token TrimSpace; empty tokens drop. Owner is
// nil-on-wire when blank after trim, otherwise the trimmed value.
//
// formGen is captured before dispatch and rides on the response so
// routeFormMutation can drop a stale response that lands after the
// user closed this form and opened another (jobs 242/244).
//
// projectID resolution: when detail is active (stacked viewDetail OR
// split-layout viewList with the detail pane focused) we use
// m.detail.scopePID — the open issue's actual project — so a
// child-create from a detail opened in all-projects scope still posts
// to the right project. Otherwise we use m.scope.projectID (the list
// view's "n" handler is gated against all-projects scope, so this is
// non-zero in that path).
//
// force creates the issue in spite of a duplicate warning. Callers pass it only
// for the draft the daemon warned about; see isRefusedDuplicate.
func (m Model) commitNewIssueForm(force bool) (Model, tea.Cmd) {
	title := m.input.fieldValue(fieldTitle)
	if strings.TrimSpace(title) == "" {
		m.input.err = "title is required"
		return m, m.reportShownError("create")
	}
	body, err := newIssueBodyFromForm(m.input.fields, m.list.actor)
	if err != nil {
		m.input.err = err.Error()
		return m, m.reportShownError("create")
	}
	body.ForceNew = force
	m.input.target.submittedTitle, m.input.target.submittedBody = body.Title, body.Body
	m.input.saving = true
	m.input.err = ""
	// detailIsActive() covers both stacked (m.view == viewDetail) and
	// split (m.view == viewList with the detail pane focused) layouts;
	// without it, "N" from a split-layout detail in all-projects scope
	// would dispatch a create against m.scope.projectID == 0.
	pid := m.scope.projectID
	if m.detailIsActive() && m.detail.scopePID != 0 {
		pid = m.detail.scopePID
	}
	return m, withConnGen(dispatchFormCreateIssue(m.api, pid, body, m.input.formGen), m.connGen)
}

// isRefusedDuplicate reports whether the new-issue form still holds the title
// and body the daemon refused as a duplicate.
func (s inputState) isRefusedDuplicate() bool {
	return s.kind == inputNewIssueForm && strings.Contains(s.err, "duplicate_candidates") &&
		s.fieldValue(fieldTitle) == s.target.submittedTitle && s.fieldValue(fieldBody) == s.target.submittedBody
}

func newIssueBodyFromForm(fields []inputField, actor string) (tuiclient.CreateIssueBody, error) {
	parent, err := normalizeParentRef(fieldValueByID(fields, fieldParent))
	if err != nil {
		return tuiclient.CreateIssueBody{}, err
	}
	body := tuiclient.CreateIssueBody{
		Title:  fieldValueByID(fields, fieldTitle),
		Body:   fieldValueByID(fields, fieldBody),
		Labels: normalizeLabels(fieldValueByID(fields, fieldLabels)),
		Owner:  normalizeOwner(fieldValueByID(fields, fieldOwner)),
		Actor:  actor,
	}
	if parent != "" {
		body.Links = []tuiclient.CreateInitialLinkBody{{
			Type:  "parent",
			ToRef: parent,
		}}
	}
	return body, nil
}

// normalizeParentRef trims a parent-field buffer, strips a leading "#"
// sigil, and returns the bare ref. Empty input means "no parent".
// Validation of the ref shape (short_id length, ULID format) belongs to
// the daemon — surfacing parse errors here would require duplicating
// that policy, and the daemon's 400 is the same UX after one round
// trip.
func normalizeParentRef(buf string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(buf), "#")
	return trimmed, nil
}

// normalizeLabels splits buf on commas, trims whitespace per token,
// and drops empty tokens. Returns nil for an all-empty buffer so the
// JSON omitempty tag elides Labels from the wire.
func normalizeLabels(buf string) []string {
	parts := strings.Split(buf, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeOwner trims buf and returns nil when blank, else &trimmed.
// nil omits Owner from the wire (the daemon treats omission as "no
// owner change") rather than sending an empty string that would set
// the owner to the literal "".
func normalizeOwner(buf string) *string {
	t := strings.TrimSpace(buf)
	if t == "" {
		return nil
	}
	return &t
}

// dispatchFormCreateIssue is the form-side CreateIssue dispatch.
// Tagged with origin="form" + the captured formGen so
// routeFormMutation can match the response to the still-open form
// (and drop it cleanly if the user opened a different form first).
// Title is sent untrimmed; Labels and Owner have already been
// normalized by commitNewIssueForm.
func dispatchFormCreateIssue(
	api listAPI, pid int64, body tuiclient.CreateIssueBody, formGen int64,
) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.CreateIssue(ctx, pid, body)
		if refusal, ok := errors.AsType[*tuiclient.APIError](err); ok && refusal.Code == "duplicate_candidates" {
			// The daemon's hint names the CLI's --force-new flag.
			warning := *refusal
			warning.Hint = "Ctrl+f creates it anyway"
			err = &warning
		}
		return mutationDoneMsg{
			origin: "form", kind: "create", formGen: formGen,
			resp: resp, err: err,
		}
	}
}

// dispatchFormAddComment is the form-side AddComment dispatch. Tagged
// with origin="form" + the captured formGen so routeFormMutation can
// match the response to the still-open form.
func dispatchFormAddComment(
	api detailAPI, target formTarget, body, actor string, formGen int64,
) tea.Cmd {
	pid, ref := target.projectID, target.issueShortID
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		var resp *tuiclient.MutationResp
		var err error
		if target.replyUID != "" {
			client, ok := api.(typedCommentAPI)
			if !ok {
				err = fmt.Errorf("this client does not support typed comment replies")
			} else {
				source := target.issueUID
				if source == "" {
					source = ref
				}
				resp, err = client.AddCommentReply(ctx, pid, source, body, actor, target.replyUID, target.replyKind, target.forceReply, target.idempotencyKey)
			}
		} else {
			resp, err = api.AddComment(ctx, pid, ref, body, actor, target.idempotencyKey)
		}
		if err != nil && strings.Contains(err.Error(), "duplicate_reply") {
			err = fmt.Errorf("%w; Ctrl+f sends another reply with force", err)
		}
		return mutationDoneMsg{
			origin: "form", kind: "form.comment.add", formGen: formGen,
			resp: resp, err: err,
		}
	}
}

// closeRepeatedMessage is what the close form shows when someone else closed
// the task first. The typed text stays in the form so it can be copied out.
const closeRepeatedMessage = "This task was already closed; nothing was saved. Copy your text, press esc, and add it as a comment if the task doesn't show it."

// commentUnconfirmedMessage is what the comment form shows when no answer says
// whether the comment was saved. An unchanged retry reuses its idempotency key.
const commentUnconfirmedMessage = "The comment may already be saved. ctrl+o again won't save the same text twice."

// bodyEditConflictMessage is what the body editor shows when the daemon
// refuses a save because the title or body changed after the editor opened.
// The typed text stays in the form so it can be copied out.
const bodyEditConflictMessage = "The title or body changed since you opened the editor; nothing was saved. Copy your text, press esc, and reopen to see the current body."

// dispatchFormEditBody is the form-side EditBody dispatch. Same
// shape as dispatchFormAddComment.
func dispatchFormEditBody(
	api detailAPI, target formTarget, body, actor string, formGen int64,
) tea.Cmd {
	pid, ref, expected := target.projectID, target.issueShortID, target.contentRevision
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.EditBody(ctx, pid, ref, body, actor, &expected)
		return mutationDoneMsg{
			origin: "form", kind: "form.body.edit", formGen: formGen,
			resp: resp, err: err,
		}
	}
}

// cancelInput restores the search bar's pre-open filter and selection
// and closes the input — undoing every live keystroke the user typed.
// Panel-local prompts and centered forms, the filter modal included, have
// no live mirror: the filter form writes lm.filter only on commit, so
// cancelling it just closes it.
func (m Model) cancelInput() (Model, tea.Cmd) {
	searchCanceled := m.input.kind.isCommandBar()
	restoreSplitDetail := searchCanceled && m.input.restoreSplitDetail
	preSplitDetail := m.input.preSplitDetail
	if searchCanceled {
		// Keep the day applyFetched pinned since the bar opened.
		pre := m.input.preFilter
		pre.Day = m.list.filter.Day
		m.list.filter = pre
		// An answer still in flight belongs to the query being discarded.
		// The saved answer predates any refresh since the bar opened, so bring
		// it up to the loaded rows before it comes back.
		m.list.ranked = m.input.preRanked.discardInFlight()
		m.list = m.list.narrowRanked()
		snapshot := m.input.preListSelection
		m.list.cursor = snapshot.cursor
		m.list.windowStart = snapshot.windowStart
		m.list.selectedUID = snapshot.selectedUID
		m.list.selectedProjectID = snapshot.selectedProjectID
		m.list = m.list.restoreCursorToSelection()
	}
	m.input = inputState{}
	m.undoCloseEntryID = 0
	var cmd tea.Cmd
	switch {
	case restoreSplitDetail:
		m, cmd = m.restoreSearchDetailIfNeeded(preSplitDetail, nil)
	case searchCanceled:
		m, cmd = m.followSearchResultIfNeeded(nil)
	}
	return m, cmd
}

func snapshotListSelection(lm listModel) listSelectionSnapshot {
	lm = lm.syncSelection(lm.visibleRows())
	return listSelectionSnapshot{
		cursor:            lm.cursor,
		windowStart:       lm.windowStart,
		selectedUID:       lm.selectedUID,
		selectedProjectID: lm.selectedProjectID,
	}
}

func (m Model) requestInputCancel() (Model, tea.Cmd) {
	if m.input.saving &&
		(m.input.kind == inputCommentForm || m.input.kind == inputNewIssueForm || m.input.kind == inputDeleteForm ||
			m.input.kind == inputBodyEditForm || m.input.kind == inputCloseForm) {
		return m, nil
	}
	switch {
	case m.input.hasCommentDraft():
		m.modal = modalDiscardComment
		return m, nil
	case m.input.hasNewIssueDraft():
		m.modal = modalDiscardNewIssue
		return m, nil
	case m.input.hasBodyOrCloseDraft():
		m.modal = modalDiscardEdit
		return m, nil
	}
	return m.cancelInput()
}

// routeGlobalKey handles the global key family (quit, help, scope
// toggle), gated by canQuit so an open input/modal absorbs the key.
// viewEmpty honors quit/ctrl+c and the daemon picker so a user can
// recover from an empty daemon by switching to another configured one.
//
// `q` opens the quit-confirm modal by default; `ctrl+c` remains the
// immediate-quit escape hatch for power users.
//
// M6: layout-aware focus moves (tab/enter from focusList →
// focusDetail; esc from focusDetail → focusList) are checked AFTER
// the global keys so `q` still opens the quit confirm and `?` still
// toggles help in either focus state.
func (m Model) routeGlobalKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if !m.canQuit() {
		return m, nil, false
	}
	if !m.list.pendingPriority && m.canCycleTopLevelTabs() {
		if key := msg.String(); key == "tab" || key == "shift+tab" {
			tab := cronKata
			if m.view == viewCron {
				tab = m.cron.tab
			}
			delta := 1
			if key == "shift+tab" {
				delta = -1
			}
			tab = (tab + delta + len(cronTabNames)) % len(cronTabNames)
			return m.switchCronTabIndex(tab), nil, true
		}
	}
	if m.keymap.Tabs.matches(msg) && !m.list.pendingPriority && (m.view == viewList || m.view == viewDetail || m.view == viewCron && !m.cron.help) {
		return m.switchCronTab(msg.String()), nil, true
	}
	// ctrl+c bypasses the confirm modal — fast quit for power users.
	if msg.String() == "ctrl+c" {
		return m, m.quitCmd(), true
	}
	if m.keymap.Quit.matches(msg) {
		if m.opts.SkipQuitConfirm {
			return m, m.quitCmd(), true
		}
		m.modal = modalQuitConfirm
		return m, nil, true
	}
	if m.keymap.Daemons.matches(msg) {
		m, attentionCmd := m.prepareAttentionGlobalExit()
		m = m.prepareCredentialsGlobalExit()
		next, cmd := m.transitionToDaemons()
		return next, combineCmds(attentionCmd, cmd), true
	}
	if m.keymap.Federation.matches(msg) {
		m, attentionCmd := m.prepareAttentionGlobalExit()
		m = m.prepareCredentialsGlobalExit()
		next, cmd := m.transitionToFederation()
		return next, combineCmds(attentionCmd, cmd), true
	}
	if m.keymap.Credentials.matches(msg) {
		m, attentionCmd := m.prepareAttentionGlobalExit()
		next, cmd := m.transitionToCredentials()
		return next, combineCmds(attentionCmd, cmd), true
	}
	if m.view == viewEmpty {
		if msg.String() == "esc" && m.prevView == viewDaemons {
			m.view = viewDaemons
			return m, nil, true
		}
		return m, nil, true
	}
	if m.keymap.Attention.matches(msg) && m.view != viewEmpty && m.view != viewHelp {
		if m.view == viewAttention {
			next, cmd := m.prepareAttentionGlobalExit()
			return next, cmd, true
		}
		next, cmd := m.transitionToAttention()
		return next, cmd, true
	}
	if m.keymap.Help.matches(msg) {
		m = m.prepareCredentialsGlobalExit()
		next, helpCmd := m.toggleHelp()
		return next, helpCmd, true
	}
	if m.keymap.Inbox.matches(msg) {
		m, attentionCmd := m.prepareAttentionGlobalExit()
		m = m.prepareCredentialsGlobalExit()
		next, cmd := m.toggleInbox()
		return next, combineCmds(attentionCmd, cmd), true
	}
	if m.keymap.Projects.matches(msg) {
		m, attentionCmd := m.prepareAttentionGlobalExit()
		m = m.prepareCredentialsGlobalExit()
		next, cmd := m.transitionToProjects()
		return next, combineCmds(attentionCmd, cmd), true
	}
	if m.keymap.ToggleLayout.matches(msg) {
		next, cmd := m.toggleLayout()
		return next, cmd, true
	}
	if next, cmd, ok := m.routeLayoutFocusKey(msg); ok {
		return next, cmd, true
	}
	if m.scope.inbox && m.view == viewList && msg.String() == "esc" {
		// Split detail pane with a pending nav stack owns esc:
		// routeLayoutFocusKey deliberately declines that case so
		// detail.Update can pop one level. Don't let the Inbox intercept
		// swallow the key — leaveInbox here would discard the user's
		// navigation state instead of popping it.
		if m.layout == splitlayout.Split && m.focus == focusDetail && len(m.detail.navStack) > 0 {
			return m, nil, false
		}
		if m.list.pendingPriority {
			// `!` armed the priority prompt whose hint says esc cancels.
			// Don't consume the key here: let it fall through to list
			// dispatch so applyPendingPriorityKey cancels the prompt
			// instead of leaveInbox firing on the same press.
			return m, nil, false
		}
		next, cmd := m.leaveInbox()
		return next, cmd, true
	}
	return m, nil, false
}

// routeLayoutFocusKey handles M6 split-mode focus moves: tab from
// focusList → focusDetail; esc from focusDetail → focusList.
// Returns ok=true when the key was consumed by the focus layer so
// the caller doesn't fall through to per-view dispatch (which would
// also consume tab/esc).
//
// Enter on focusList is NOT consumed here so the list handler can
// still dispatch openDetailMsg (which seeds dm.issue if needed).
// The handleOpenDetail handler moves focus to focusDetail after
// seeding the detail; that keeps the list handler's
// openDetailMsg-dispatch flow intact while still honoring the spec
// "enter from list → detail" — see handleOpenDetail.
//
// In stacked layout the function is a no-op (the layout has only
// one pane; tab/esc retain their per-view meanings).
func (m Model) routeLayoutFocusKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if m.layout != splitlayout.Split || (m.view != viewList && m.view != viewDetail) {
		return m, nil, false
	}
	if m.focus == focusList && msg.String() == "tab" && m.detail.issue != nil {
		m.focus = focusDetail
		return m, nil, true
	}
	if m.focus == focusDetail && msg.String() == "tab" && m.attention.returnToAttention {
		m, cmd := m.prepareAttentionListNavigation()
		m.focus = focusList
		m.view = viewList
		return m, cmd, true
	}
	if m.focus == focusDetail && msg.String() == "esc" {
		if len(m.detail.navStack) > 0 {
			return m, nil, false
		}
		if m.attention.returnToAttention {
			next, cmd := m.returnFromAttentionDetail()
			return next, cmd, true
		}
		m.focus = focusList
		m.view = viewList
		return m, nil, true
	}
	return m, nil, false
}

// toggleHelp swaps between viewHelp and the previous view. Pressing ?
// from list/detail enters viewHelp; pressing ? from viewHelp restores
// whatever view the user came from. prevView is preserved so the round
// trip is reversible — q from viewHelp still quits per routeGlobalKey.
func (m Model) toggleHelp() (Model, tea.Cmd) {
	if m.view == viewCron {
		m.cron.help = !m.cron.help
		return m, nil
	}
	if m.view == viewHelp {
		m.view = m.prevView
		return m, nil
	}
	m.prevView = m.view
	m.view = viewHelp
	return m, nil
}

// routeSSE handles the SSE-side message family. Splitting this off
// Update keeps both functions inside the project's ≤8 cyclomatic
// budget. ok=true means the message was handled here.
//
// detailFollowTickMsg is the M6 split-mode cursor-debounce tick;
// it isn't an SSE message but it shares the same "tick fires →
// dispatch" shape and lives here for routing parity.
func (m Model) routeSSE(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case eventReceivedMsg:
		if m.staleConnMsg(msg.gen) {
			return m, m.waitForSSE(), true
		}
		next, cmd := m.handleEventReceived(msg)
		return next, cmd, true
	case resetRequiredMsg:
		if m.staleConnMsg(msg.gen) {
			return m, m.waitForSSE(), true
		}
		next, cmd := m.handleResetRequired(msg)
		return next, cmd, true
	case sseStatusMsg:
		if m.staleConnMsg(msg.gen) {
			return m, m.waitForSSE(), true
		}
		m.sseStatus = msg.state
		return m, m.waitForSSE(), true
	case refetchTickMsg:
		next, cmd := m.handleRefetchTick()
		return next, cmd, true
	case dayTickMsg:
		var cmd tea.Cmd
		if m.list.filter.Date != "" && m.list.filter.Day != renderNow().Format(time.DateOnly) {
			m, cmd = m.refreshListDay(nil)
		}
		return m, combineCmds(cmd, dayTick()), true
	case toastExpiredMsg:
		next, cmd := m.handleToastExpired()
		return next, cmd, true
	case detailRefreshTickMsg:
		next, cmd := m.handleDetailRefreshTick(msg)
		return next, cmd, true
	case detailFollowTickMsg:
		next, cmd := m.handleDetailFollowTick(msg)
		return next, cmd, true
	}
	return m, nil, false
}

// refreshListDay applies edit to the list, re-filters relative dates, and
// keeps selection and split detail on the issue that was highlighted before.
func (m Model) refreshListDay(edit func(listModel) listModel) (Model, tea.Cmd) {
	prevPID, prevUID, prevHas := highlightedIdentity(m.list)
	m = m.editListDay(edit)
	return m.reconcileSplitDetailAfterRefetch(prevPID, prevUID, prevHas)
}

// editListDay applies edit to the list and re-filters relative dates, leaving
// the split detail pane to the caller.
func (m Model) editListDay(edit func(listModel) listModel) Model {
	m.list = m.list.syncSelection(m.list.visibleRows())
	if edit != nil {
		m.list = edit(m.list)
	}
	m.list = m.list.refreshDay()
	return m
}

func (m Model) staleConnMsg(gen uint64) bool {
	return gen != 0 && gen != m.connGen
}

func withConnGen(cmd tea.Cmd, gen uint64) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		return stampConnGen(cmd(), gen)
	}
}

func stampConnGen(msg tea.Msg, gen uint64) tea.Msg {
	switch msg := msg.(type) {
	case tea.BatchMsg:
		out := make(tea.BatchMsg, len(msg))
		for i, cmd := range msg {
			out[i] = withConnGen(cmd, gen)
		}
		return out
	case initialFetchMsg:
		msg.connGen = gen
		return msg
	case refetchedMsg:
		msg.connGen = gen
		return msg
	case mutationDoneMsg:
		msg.connGen = gen
		return msg
	case labelsFetchedMsg:
		msg.connGen = gen
		return msg
	case projectsLoadedMsg:
		msg.connGen = gen
		return msg
	case openDetailMsg:
		msg.connGen = gen
		return msg
	case jumpDetailMsg:
		msg.connGen = gen
		return msg
	case popDetailMsg:
		msg.connGen = gen
		return msg
	default:
		return msg
	}
}

func (m Model) staleConnResult(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case initialFetchMsg:
		return m.staleConnMsg(msg.connGen)
	case refetchedMsg:
		return m.staleConnMsg(msg.connGen)
	}
	return false
}

// populateCache updates the single-slot cache after a successful list
// fetch and forwards the result into lm.applyFetched so list state stays
// in sync with the cache. Doing this here (rather than in
// listModel.Update via dispatchToView) keeps the list rows fresh even
// when the help overlay or detail view is active when the fetch lands —
// otherwise toggling back to the list would render the pre-fetch
// snapshot. Errors still update lm.err and clear loading via
// applyFetched but leave the cache untouched so a transient failure
// does not erase the prior snapshot.
//
// Caller responsibility: drop stale fetches via isStaleListFetch
// before invoking populateCache — see Update.
func (m Model) populateCache(msg tea.Msg) Model {
	_, issues, err := fetchPayload(msg)
	if err == nil && m.cache != nil {
		issues, _ = m.list.trimWorkingSet(issues)
		m.cache.put(m.currentCacheKey(), issues)
	}
	m.list = m.list.applyFetched(msg)
	return m
}

// currentCacheKey is the cacheKey for the current queue working set — the
// authority for "is this fetch still relevant" comparisons.
func (m Model) currentCacheKey() cacheKey {
	return cacheKey{
		allProjects: m.scope.allProjects,
		scopeGen:    m.scope.scopeGen,
		projectID:   m.scope.projectID,
		limit:       m.list.fetchLimit(),
	}
}

// fetchPayload extracts (dispatchKey, issues, err) from the two list-
// fetch message shapes so populateCache can share one staleness +
// cache-update path across them.
func fetchPayload(msg tea.Msg) (cacheKey, []tuiclient.Issue, error) {
	switch m := msg.(type) {
	case initialFetchMsg:
		return m.dispatchKey, m.issues, m.err
	case refetchedMsg:
		return m.dispatchKey, m.issues, m.err
	}
	return cacheKey{}, nil, nil
}

// cacheKeysEqual reports whether two cacheKeys denote the same queue
// working set.
func cacheKeysEqual(a, b cacheKey) bool {
	return a.allProjects == b.allProjects &&
		a.scopeGen == b.scopeGen &&
		a.projectID == b.projectID &&
		a.limit == b.limit
}

// handleEventReceived marks the cache stale, kicks off (or coalesces
// into) a 150ms-debounced refetch when the event affects the current
// view, refetches the open detail issue when the event names it, and
// always re-arms the SSE bridge so the next frame is awaited.
//
// Affects-view: in single-project scope an event is interesting only
// when it carries our projectID or is a move; in all-projects scope every
// event is interesting. Cross-project (projectID == 0) events fall through
// as "ignore" so an unscoped daemon push cannot churn an unrelated view.
//
// Label-cache invalidation runs alongside the list/detail refetch
// path: a label add/remove on the daemon side may have changed the
// project's label aggregate, so any cached entry for the event's
// project gets a fresh dispatch. This is a SECOND, additional cmd —
// it doesn't replace or short-circuit the list/detail refetch above.
func (m Model) handleEventReceived(msg eventReceivedMsg) (tea.Model, tea.Cmd) {
	m = m.invalidateCronAction(msg)
	m = m.invalidateCronRunComment(msg)
	switch msg.eventType {
	case "issue.closed", "issue.reopened", "issue.soft_deleted", "issue.restored", "issue.moved":
		m = m.cronIssueCloseChanged(msg.issueUID)
	}
	cmds := []tea.Cmd{m.waitForSSE()}
	if m.eventAffectsView(msg) {
		// Count cron events even before the first load lands, so a change
		// during that fetch still triggers a refresh. Pause, cutoffs, and
		// requests live in project metadata.
		runEvent := strings.HasPrefix(msg.eventType, "cron.") || msg.eventType == "project.merged" || msg.eventType == "project.removed" || msg.eventType == "project.restored"
		if runEvent {
			m.cron.runEvents++
		}
		parentEvent := runEvent || m.cronParentEvent(msg)
		if parentEvent || msg.eventType == "project.metadata_updated" {
			m.cron.events++
		}
		if parentEvent {
			m.cron.parentEvents++
		}
		m.cache.markStale()
		if !m.pendingRefetch {
			m.pendingRefetch = true
			cmds = append(cmds, debouncedRefetch(refetchDebounce))
		}
	}
	if m.view == viewProjects && eventAffectsProjectsTable(msg) {
		m.projectsStale = true
		m.projectsGen++
		if !m.projectsRefetchPending {
			m.projectsRefetchPending = true
			cmds = append(cmds, projectsDebounceCmd())
		}
	}
	if cmd := m.maybeRefetchOpenDetail(msg); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if next, cmd := m.maybeRefetchLabels(msg); cmd != nil {
		m = next
		cmds = append(cmds, cmd)
	}
	return m, tea.Batch(cmds...)
}

// maybeRefetchLabels invalidates the project-label cache when an SSE
// label event names a project we have a cached entry for. The
// suggestion menu reads the cache on render, so a fresh dispatch
// keeps the `+` autocomplete in sync with the daemon's authoritative
// counts. No-op when the event isn't a label event, the cache has no
// entry for the project, or projectLabels was never initialized
// (defensive — the field is set by initialModel).
func (m Model) maybeRefetchLabels(msg eventReceivedMsg) (Model, tea.Cmd) {
	if msg.eventType != "issue.labeled" && msg.eventType != "issue.unlabeled" {
		return m, nil
	}
	if m.projectLabels == nil {
		return m, nil
	}
	if _, ok := m.projectLabels.byProject[msg.projectID]; !ok {
		return m, nil
	}
	return m.dispatchLabelFetch(msg.projectID)
}

// eventAffectsView is the per-message gate for invalidation. Returns
// true when the event's scope overlaps the current view's scope. An
// empty event projectID can be a system-wide event (not currently
// emitted) — we ignore it rather than refetch every time so a future
// daemon broadcast for an unscoped event can't churn the list.
func (m Model) eventAffectsView(msg eventReceivedMsg) bool {
	if msg.projectID == 0 {
		return false
	}
	if m.scope.allProjects {
		return true
	}
	// A move is recorded under its destination, so an issue leaving the
	// scoped project arrives with another projectID.
	return msg.projectID == m.scope.projectID || msg.eventType == "issue.moved"
}

// maybeRefetchOpenDetail dispatches the four detail fetches (issue +
// per-tab) when an SSE event names the currently-open detail issue.
// All four run because the event-kind alone isn't enough to know which
// tab needs refreshing — for example, issue.commented refreshes
// comments but issue.linked refreshes links, and issue.relabeled
// touches the body header. Coalescing all four keeps every tab fresh
// without overlapping batches or restarting useful in-flight reads.
//
// The match normally requires projectID and the watched issue's UID to
// align with the event's subject — UID is canonical and the
// authoritative key across short_id cutovers. Comment creation and edit events also
// refresh when commentUID matches a rendered comment, reply endpoint, or
// backlink in the open pane. Snapshots refresh open detail in their project
// because baseline comments can resolve a pending target on another issue.
// A snapshot in another project also refreshes when it contains a displayed
// endpoint, such as a pending target that moved before its baseline arrived.
// An issue-scoped session also refreshes on any comment creation in the
// displayed project, because its projection drops
// unresolved reply edges and keeps no endpoint to match a late target against.
// Moves and soft-deletes match displayed endpoint
// UIDs; moves into the displayed project and restores refresh even after the
// prior projection dropped that endpoint. Project lifecycle events match the
// endpoint's displayed project ID when available. Each fetch is tagged with
// the current detail-open gen so applyFetched drops it if the user navigates.
func (m *Model) maybeRefetchOpenDetail(msg eventReceivedMsg) tea.Cmd {
	if m.api == nil {
		return nil
	}
	if m.detail.issue == nil {
		return nil
	}
	commentMatch := msg.matchesCommentInDetail(m.detail.comments)
	relationLifecycleMatch := msg.matchesRelationLifecycleInDetail(m.detail.comments, m.detail.scopePID)
	if msg.projectID != m.detail.scopePID && !commentMatch && !relationLifecycleMatch {
		return nil
	}
	projectCommentArrival := msg.eventType == "issue.snapshot" || msg.eventType == "issue.restated" || (m.issueScoped && msg.eventType == "issue.commented")
	// Refresh events for this recurrence, retrying when its read failed.
	recurrenceChange := m.detail.issue.RecurrenceID != nil && strings.HasPrefix(msg.eventType, "recurrence.") &&
		(m.detail.recurrenceErr != nil || (m.detail.recurrence != nil && msg.recurrenceUID == m.detail.recurrence.UID))
	ref := m.detail.issue.ShortID
	uid := m.detail.issue.UID
	if !msg.matchesIssue(ref, uid) && !commentMatch && !relationLifecycleMatch && !projectCommentArrival && !recurrenceChange {
		return nil
	}
	return m.scheduleDetailRefresh()
}

// matchesIssue reports whether the event names the watched issue.
// ref / uid describe the open detail pane; uid is the canonical key
// and wins whenever the event carries any peer UID. ref is the
// short_id snapshot used as a fallback only when no UIDs are present
// (currently unused in steady state — all daemon-emitted events post-
// kata#1 carry UIDs).
//
// UID-priority rule: if the event carries any UIDs for a particular
// match channel, the short_id fallback for THAT channel is suppressed.
// short_ids can collide across federation merges, so a UID mismatch
// must beat a short_id match — otherwise an open pane at UID-A would
// refresh on every event for UID-B that happens to share UID-A's
// short_id. See TestHandleEventReceived_LinksChangedUIDMismatchSameShortID.
func (msg eventReceivedMsg) matchesIssue(ref, uid string) bool {
	if msg.issueUID != "" && uid != "" && msg.issueUID == uid {
		return true
	}
	if msg.eventType == "issue.commented" &&
		msg.relatedIssueUID != "" && uid != "" && msg.relatedIssueUID == uid {
		return true
	}
	if msg.issueShortID != "" && msg.issueShortID == ref && msg.issueUID == "" {
		return true
	}
	if fromUID, toUID, ok := msg.parentLinkEndpointUIDs(); ok && uid != "" {
		if fromUID == uid || toUID == uid {
			return true
		}
	}
	if msg.linksChanged != nil && msg.linksChangedMatches(ref, uid) {
		return true
	}
	return false
}

func (msg eventReceivedMsg) matchesCommentInDetail(comments []tuiclient.CommentEntry) bool {
	switch msg.eventType {
	case "issue.commented", "issue.comment_edited", "issue.created", "issue.snapshot", "issue.restated":
	default:
		return false
	}
	for _, comment := range comments {
		if msg.matchesCommentUID(comment.UID) {
			return true
		}
		if comment.Reply != nil && msg.matchesCommentUID(comment.Reply.UID) {
			return true
		}
		for _, backlink := range comment.Backlinks {
			if msg.matchesCommentUID(backlink.UID) {
				return true
			}
		}
		if slices.Contains(msg.replyToUIDs, comment.UID) {
			return true
		}
	}
	return false
}

func (msg eventReceivedMsg) matchesCommentUID(uid string) bool {
	if uid == "" || uid == msg.commentUID {
		return uid != ""
	}
	return slices.Contains(msg.commentUIDs, uid)
}

func (msg eventReceivedMsg) matchesRelationLifecycleInDetail(comments []tuiclient.CommentEntry, detailProjectID int64) bool {
	switch msg.eventType {
	case "issue.restored", "issue.restated", "project.restored":
		// A whole copy can delete or restore its issue without carrying the
		// comment this detail refers to.
		// The restore may make an endpoint visible again after a prior detail
		// refresh removed its backlink or stripped IssueUID from a removed
		// reply projection, so no current endpoint can identify what was restored.
		return true
	case "project.removed", "project.renamed":
		if msg.projectID <= 0 {
			return false
		}
		for _, comment := range comments {
			if comment.Reply != nil && comment.Reply.ProjectID == msg.projectID {
				return true
			}
			for _, backlink := range comment.Backlinks {
				if backlink.ProjectID == msg.projectID {
					return true
				}
			}
		}
		return false
	case "issue.moved":
		// The move event is recorded in its destination project. A backlink
		// source moving into this detail's project can reappear even when the
		// previous projection no longer carried the source UID.
		if msg.projectID > 0 && msg.projectID == detailProjectID {
			return true
		}
	case "issue.soft_deleted":
	default:
		return false
	}
	if msg.issueUID == "" {
		return false
	}
	for _, comment := range comments {
		if comment.Reply != nil && comment.Reply.IssueUID == msg.issueUID {
			return true
		}
		for _, backlink := range comment.Backlinks {
			if backlink.IssueUID == msg.issueUID {
				return true
			}
		}
	}
	return false
}

// linksChangedMatches reports whether the event's linksChanged payload
// references the watched issue. UID-keyed match wins when the payload
// carries UIDs; the short_id-keyed fallback fires only when NO UIDs
// are present (legacy / synthetic events).
func (msg eventReceivedMsg) linksChangedMatches(ref, uid string) bool {
	lc := msg.linksChanged
	if uid != "" {
		if lc.SetUID == uid || lc.RemovedUID == uid {
			return true
		}
		if slices.Contains(lc.RefUIDs, uid) {
			return true
		}
	}
	if lc.hasAnyUIDs() {
		return false
	}
	if ref == "" {
		return false
	}
	if lc.Set == ref || lc.Removed == ref {
		return true
	}
	return slices.Contains(lc.Refs, ref)
}

// hasAnyUIDs reports whether the linksChanged payload carries any peer
// UIDs. When true, the short_id fallback is suppressed so a UID
// mismatch beats an incidental short_id collision.
func (lc *linksChangedParents) hasAnyUIDs() bool {
	if lc.SetUID != "" || lc.RemovedUID != "" {
		return true
	}
	return len(lc.RefUIDs) > 0
}

// parentLinkEndpointUIDs returns the (from_uid, to_uid) pair when the
// event is a parent-link signal: either a direct issue.linked /
// issue.unlinked frame whose link.Type == "parent", or an
// issue.created frame whose payload `links` array carries a parent
// entry (the agent-creates-subissue path). decodeEventReceived
// normalises the second case onto the same msg.link shape so this
// consumer doesn't have to branch on event type beyond the allowlist.
func (msg eventReceivedMsg) parentLinkEndpointUIDs() (fromUID, toUID string, ok bool) {
	switch msg.eventType {
	case "issue.linked", "issue.unlinked", "issue.created":
	default:
		return "", "", false
	}
	if msg.link == nil || msg.link.Type != "parent" {
		return "", "", false
	}
	if msg.link.FromIssueUID == "" || msg.link.ToIssueUID == "" {
		return "", "", false
	}
	return msg.link.FromIssueUID, msg.link.ToIssueUID, true
}

// handleRefetchTick fires after the debounce window. Clears the
// pending flag and refetches when the cache is stale.
func (m Model) handleRefetchTick() (tea.Model, tea.Cmd) {
	m.pendingRefetch = false
	if !m.cache.isStale() {
		return m, m.waitForSSE()
	}
	cmd := m.list.refetchCmd(m.api, m.scope)
	return m, tea.Batch(withConnGen(cmd, m.connGen), m.waitForSSE())
}

// handleResetRequired is the terminal-cache branch: drop everything,
// dispatch an immediate refetch, and surface a 2s 'resynced' toast so
// the user knows the view repopulated under their feet. We re-arm the
// SSE bridge so subsequent frames are awaited, but the goroutine that
// pushed this frame may itself have closed the stream — startSSE will
// reconnect from the same checkpoint via Last-Event-ID. The daemon's
// contract (internal/api/events.go EventReset.EventID == ResetAfterID)
// makes the SSE id: line on this frame the authoritative resume
// cursor, so resetRequiredMsg deliberately carries no payload.
func (m Model) handleResetRequired(_ resetRequiredMsg) (tea.Model, tea.Cmd) {
	m = m.invalidateCronAction(eventReceivedMsg{eventType: "sync.reset_required"})
	m.cron.stack = slices.Clone(m.cron.stack)
	markCronRunCommentsDirty(m.cron.stack, "")
	m.cron.runEvents++
	m.cron.events++
	m.cron.closeEvents++
	m.invalidateCronParentCache()
	m.cache.drop()
	m.pendingRefetch = false
	m.projectsStale = false
	m.projectsRefetchPending = false
	m.toast = &toast{
		text:      "resynced",
		level:     toastInfo,
		expiresAt: m.toastNow().Add(toastResyncedTTL),
	}
	cmds := []tea.Cmd{m.waitForSSE(), toastExpireCmd(toastResyncedTTL)}
	if m.api != nil {
		cmds = append(cmds, withConnGen(m.list.refetchCmd(m.api, m.scope), m.connGen))
		// If the user is in detail view, the open issue + tabs are also
		// stale — the cursor invalidation behind reset_required means
		// any cached detail data is suspect, not just the list. Batch
		// the four detail fetches so the active detail tab is fresh by
		// the next render.
		if cmd := m.refetchOpenDetail(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// If the user is in viewProjects, the table numbers are also
		// stale — without this, the "resynced" toast lies because the
		// per-project counts wouldn't reflect the post-reset state.
		if m.view == viewProjects {
			cmds = append(cmds, m.fetchProjectsWithStats())
		}
	}
	return m, tea.Batch(cmds...)
}

// refetchOpenDetail batches the four detail fetches for an eligible pane.
// Used by reset_required and paths that need to repopulate the open issue
// without an issue-targeted SSE event to drive maybeRefetchOpenDetail.
//
// In M6 split layout the detail pane is always visible when an
// issue is loaded (regardless of focus), so the same fetch fires
// to keep it fresh even while focus is on the list.
func (m *Model) refetchOpenDetail() tea.Cmd {
	if m.api == nil || m.detail.issue == nil {
		return nil
	}
	if !m.detailRefreshEligible() {
		return nil
	}
	return m.detail.refetch(m.api)
}

// handleToastExpired clears m.toast iff the active toast is past its
// expiry. The wall-clock check guards against a stale tick that fires
// after the user replaced the toast with a fresh one — we don't want
// the second toast to die on the first toast's timer.
func (m Model) handleToastExpired() (tea.Model, tea.Cmd) {
	if m.toast != nil && !m.toastNow().Before(m.toast.expiresAt) {
		m.toast = nil
	}
	return m, m.waitForSSE()
}

// refetchDebounce is the coalescing window for SSE-driven refetches.
// 150ms matches the master spec (§7.1) — long enough that a burst of
// related events (e.g., issue.created + issue.labeled within the same
// mutation) collapses to one fetch, short enough that the user sees
// fresh data before they take their next action.
const refetchDebounce = 150 * time.Millisecond

// toastResyncedTTL is how long the 'resynced' toast lingers before
// toastExpireCmd clears it. 2s matches the plan's spec.
const toastResyncedTTL = 2 * time.Second

// toastNoBindingTTL is how long the "no project bound" toast (R toggle
// without a default project) sticks around. Slightly longer than the
// resynced toast because the user has to act on the hint, not just notice.
const toastNoBindingTTL = 3 * time.Second

// tickAfter builds every timer command in this package. Production uses
// tea.Tick. Tests that run commands inline replace it so a timer does not
// hold the test for its real duration.
var tickAfter = tea.Tick

// dayTick checks the wall clock within a minute of resuming from suspend.
// A fixed interval also avoids constructing midnight inside a DST gap.
func dayTick() tea.Cmd {
	return tickAfter(time.Minute, func(time.Time) tea.Msg { return dayTickMsg{} })
}

// debouncedRefetch returns a tea.Cmd that emits refetchTickMsg after d.
// The TEA loop receives the message, checks the cache, and dispatches
// the actual list refetch via lm.refetchCmd.
func debouncedRefetch(d time.Duration) tea.Cmd {
	return tickAfter(d, func(time.Time) tea.Msg { return refetchTickMsg{} })
}

// toastExpireCmd schedules a toastExpiredMsg at d. The Update branch
// double-checks the wall clock before clearing the toast so a fresher
// toast cannot be cut short by an earlier timer.
func toastExpireCmd(d time.Duration) tea.Cmd {
	return tickAfter(d, func(time.Time) tea.Msg { return toastExpiredMsg{} })
}

// canQuit reports whether a global keystroke (q, ?, R) should be
// honored. False while an input shell (M3a/M3b/M3.5c bars/prompts
// /forms) or a confirm modal (quit or draft discard) is open. Both
// gates redirect global keys into the field instead of firing.
func (m Model) canQuit() bool {
	if m.view == viewFederation && m.federation.mode == federationModeSpokeName {
		return false
	}
	if m.view == viewCron && (m.cron.filtering || m.cron.form != nil) {
		return false
	}
	if m.modal != modalNone {
		return false
	}
	if m.input.kind != inputNone {
		return false
	}
	return true
}

// routeModalKey delivers a key to the active centered modal. Quit
// confirmation maps y/Y to tea.Quit and n/N/esc to close; draft discard
// maps y/Y to cancelInput and n/N/esc to resume editing.
// Other keys are absorbed (the modal owns dispatch; nothing reaches
// the underlying view).
//
// ctrl+c always fast-quits regardless of which modal is open — the
// power-user escape hatch must not be trapped behind a confirmation
// (roborev #111 finding 1).
func (m Model) routeModalKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		return m, m.quitCmd()
	}
	switch m.modal {
	case modalQuitConfirm:
		switch msg.String() {
		case "y", "Y":
			return m, m.quitCmd()
		case "n", "N", "esc":
			m.modal = modalNone
			return m, nil
		}
	case modalDiscardCronJob:
		switch msg.String() {
		case "y", "Y":
			m.modal, m.cron.form = modalNone, nil
			return m, nil
		case "n", "N", "esc":
			m.modal = modalNone
			return m, nil
		}
	case modalCronAction:
		switch msg.String() {
		case "d", "D":
			if !m.cron.action.allowDiscard {
				return m, nil
			}
			return m.confirmCronAction(true)
		case "y", "Y":
			return m.confirmCronAction(false)
		case "n", "N", "esc":
			if !m.cron.action.inflight {
				m = m.dropCronAction()
			}
			return m, nil
		}
	case modalMoveIssue:
		return m.routeMoveModalKey(msg)
	case modalUnlinkAttachment:
		switch msg.String() {
		case "y", "Y":
			return m.confirmUnlinkAttachment()
		case "n", "N", "esc":
			return m.cancelUnlinkAttachment(), nil
		}
	case modalReopenBacklog:
		switch msg.String() {
		case "y", "Y":
			return m.confirmReopenBacklog()
		case "n", "N", "esc":
			return m.cancelReopenBacklog(), nil
		}
	case modalReplaceParent:
		switch msg.String() {
		case "y", "Y":
			next, cmd := m.commitInput()
			next.modal = modalNone
			return next, cmd
		case "n", "N", "esc":
			m.modal = modalNone
			return m, nil
		}
	case modalDiscardComment, modalDiscardNewIssue, modalDiscardEdit:
		switch msg.String() {
		case "y", "Y":
			m.modal = modalNone
			return m.cancelInput()
		case "n", "N", "esc":
			m.modal = modalNone
			return m, nil
		}
	}
	return m, nil
}

// handleOpenDetail seeds m.detail with the chosen issue and dispatches
// the four concurrent fetches via tea.Batch. The fetches run in
// parallel so the user sees data on whichever tab is active first. The
// detail model also remembers the project_id and all-projects flag so
// the Enter-jump path has them without re-resolving scope.
//
// fetchIssue rides alongside the three tab fetches because the list-row
// Issue seeded above carries no Labels (list rows don't include them
// today) — without the show-response refresh, the detail header would
// stay label-less until a manual refetch. handleJumpDetail dispatches
// the same four-fetch batch; this brings the open-from-list path to
// parity. Same fetchIssue helper, additional call site.
//
// The detail-open generation is allocated from m.nextGen — a Model-
// level monotonic counter — so it never collides with a previously
// jumped-and-backed snapshot's gen. The actor is seeded from the list
// model so detail-side mutations carry the resolved identity rather
// than the empty string.
func (m Model) handleOpenDetail(msg openDetailMsg) (tea.Model, tea.Cmd) {
	m = m.seedOpenDetail(msg.issue)
	if m.api == nil {
		return m, nil
	}
	cmd := m.fetchOpenDetail()
	return m, cmd
}

func (m Model) seedOpenDetail(iss tuiclient.Issue) Model {
	m.detail.cancelReads()
	pid := detailProjectID(iss, m.scope)
	m.nextGen++
	// Reset on open is the spec — no per-issue scroll memory.
	m.detail = newDetailModel()
	m.detail.gen = m.nextGen
	m.detail.issue = &iss
	m.detail.scopePID = pid
	m.detail.allProjects = m.scope.allProjects
	m.detail.actor = m.list.actor
	m.detail.uidFormat = m.uidFormat
	// Per-tab loading flags drive the placeholder strings until each
	// fetch returns; they're cleared (with the per-tab err set) by
	// applyFetched.
	m.detail.commentsLoading = true
	m.detail.eventsLoading = true
	m.detail.linksLoading = true
	m.detail = m.applyDetailViewportCache(m.detail)
	m.view = viewDetail
	// In M6 split layout, "enter from list → detail" means focus
	// moves to the detail pane on open. m.view also moves to
	// viewDetail above so a subsequent split→stacked layout flip
	// keeps the user on the detail pane.
	if m.layout == splitlayout.Split {
		m.focus = focusDetail
	}
	return m
}

func (m *Model) fetchOpenDetail() tea.Cmd {
	if m.api == nil || m.detail.issue == nil {
		return nil
	}
	return m.detail.refetch(m.api)
}

// handleJumpDetail performs an Enter-jump from the detail view to a
// referenced issue. The current detailModel is snapshotted onto its
// own navStack so handleBack can restore it; a fresh detailModel is
// seeded with a new monotonic gen and the four fetches dispatch in
// parallel. The active tab and actor are preserved so the user lands
// in the same context.
//
// detail.handleEnter emits jumpDetailMsg rather than building the new
// detail itself: the gen must come from m.nextGen so a snapshot
// restored by handleBack with an older gen can't trick the next
// jump's gen into colliding with a stale fetch.
func (m Model) handleJumpDetail(msg jumpDetailMsg) (tea.Model, tea.Cmd) {
	if m.api == nil {
		return m, nil
	}
	// jumpDetailCmd is asynchronous (emits jumpDetailMsg via tea.Cmd),
	// so the user can pop back to the list — or the help overlay can
	// open — between the keypress and Model.Update seeing the message.
	// Without this guard the queued jump would mutate hidden detail
	// state and dispatch four fetches against an issue the user is no
	// longer looking at. Active-pane check first; navStack cap second.
	//
	// Use detailPaneVisible() (not m.view==viewDetail or bare
	// detailIsActive()) so the gate is correct in M6 split layout AND
	// rejects full-screen overlays (viewHelp/viewEmpty). detailIsActive()
	// alone misses the latter: in split mode focus can stay focusDetail
	// while m.view == viewHelp, which would let a queued jump mutate
	// the hidden detail state.
	if !m.detailPaneVisible() {
		return m, nil
	}
	if len(m.detail.navStack) >= detailNavCap {
		return m, nil
	}
	pid, ok := m.jumpProjectID(msg)
	if !ok {
		// A named target project that the cache can't resolve must NOT
		// fall back to the current project: fetching a foreign peer's bare
		// short_id under the current project resolves a same-suffix issue
		// or 404s. No-op the jump instead of navigating to the wrong issue.
		return m, nil
	}
	m.detail.cancelReads()
	prior := cloneDetailModel(m.detail)
	prior.navStack = nil
	m.nextGen++
	gen := m.nextGen
	// tabExplicit carries forward with activeTab so a late-arriving
	// fetch on the jumped-to issue cannot stomp the preserved tab via
	// autoSelectActivityTab (roborev #17155 finding 2). Carrying the
	// tab without marking it explicit silently undid the user's
	// context when the new issue's first non-empty tab differed.
	next := detailModel{
		selectedCommentUID: msg.commentUID,
		loading:            true,
		gen:                gen,
		activeTab:          m.detail.activeTab,
		tabExplicit:        true,
		navStack:           append(m.detail.navStack, prior),
		scopePID:           pid,
		allProjects:        m.detail.allProjects,
		actor:              m.detail.actor,
		uidFormat:          m.detail.uidFormat,
		commentsLoading:    true,
		eventsLoading:      true,
		linksLoading:       true,
	}
	m.detail = m.applyDetailViewportCache(next)
	cmd := m.detail.fetchDetail(m.api, msg.ref)
	return m, cmd
}

// jumpProjectID resolves the project_id the jump's fetches should run
// under, returning ok=false when a named target project can't be resolved
// (the caller must then no-op the jump). A jump to a cross-project peer
// must fetch under the peer's own project: the daemon's URL-subject
// resolver scopes every ref to the URL project as an anti-fishing guard,
// so a foreign bare short_id fetched under the current project resolves a
// same-suffix issue or 404s.
//
// Precedence: an explicit projectID (children carry their numeric project)
// wins; else a projectName (link peers carry it) MUST map through
// projectsByID — an unresolved name returns ok=false rather than silently
// falling back to the current project; else (no project routing, e.g. an
// event-tab jump) the current detail's project is used.
func (m Model) jumpProjectID(msg jumpDetailMsg) (int64, bool) {
	if msg.projectID != 0 {
		return msg.projectID, true
	}
	if msg.projectName != "" {
		return m.projectIDForName(msg.projectName)
	}
	return m.detail.scopePID, true
}

// projectIDForName reverse-looks-up a project_id from its display name via
// the projectsByID cache (id → name) seeded at boot by fetchProjects.
func (m Model) projectIDForName(name string) (int64, bool) {
	for id, n := range m.projectsByID {
		if n == name {
			return id, true
		}
	}
	return 0, false
}

// dispatchToView forwards msg to the active sub-view's Update.
//
// M6 split layout: dispatch follows m.focus (focusList → list,
// focusDetail → detail) so the user's key reaches the pane they're
// looking at. The view-vs-focus split ALSO ensures detail-only
// fetched messages (commentsFetchedMsg etc.) reach dm.Update even
// when m.view is viewList — necessary for the detail-follows-cursor
// path because the list pane keeps focus while detail fetches land.
//
// In stacked layout the original m.view path is preserved.
func (m Model) dispatchToView(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Detail responses remain relevant when stacked list view temporarily hides
	// a retained pane. Generation checks inside detailModel reject obsolete
	// responses, so route them independently of the active layout/view.
	if isDetailFetchMsg(msg) {
		var cmd tea.Cmd
		m.detail, cmd = m.detail.Update(msg, m.keymap, m.api)
		m = m.syncAttentionReturnDetail(msg)
		return m, withConnGen(cmd, m.connGen)
	}
	if _, isKey := msg.(tea.KeyPressMsg); isKey && m.view != viewList && m.view != viewDetail {
		return m, nil
	}
	if m.layout == splitlayout.Split {
		return m.dispatchToSplitPane(msg)
	}
	switch m.view {
	case viewList:
		var cmd tea.Cmd
		m = m.applyListViewportCache()
		m.list, cmd = m.list.Update(msg, m.keymap, m.api, m.scope)
		return m, withConnGen(cmd, m.connGen)
	case viewDetail:
		var cmd tea.Cmd
		m.detail, cmd = m.detail.Update(msg, m.keymap, m.api)
		return m, withConnGen(cmd, m.connGen)
	}
	return m, nil
}

// dispatchToSplitPane is the M6 split-mode dispatcher. Detail-only
// fetched messages (issue/comments/events/links) ALWAYS reach
// dm.Update so a fetched payload lands even while the list pane
// owns focus. Other messages go to the focused pane. Keys land on
// the focused pane only — never both panes.
func (m Model) dispatchToSplitPane(msg tea.Msg) (tea.Model, tea.Cmd) {
	if isDetailFetchMsg(msg) {
		var cmd tea.Cmd
		m.detail, cmd = m.detail.Update(msg, m.keymap, m.api)
		return m, withConnGen(cmd, m.connGen)
	}
	if _, ok := msg.(tea.KeyPressMsg); ok && m.focus == focusList {
		next, cmd := m.dispatchListKey(msg)
		return next, cmd
	}
	if _, ok := msg.(tea.KeyPressMsg); ok && m.focus == focusDetail {
		var cmd tea.Cmd
		m.detail, cmd = m.detail.Update(msg, m.keymap, m.api)
		return m, withConnGen(cmd, m.connGen)
	}
	// Non-key, non-detail-fetch messages route to the focused pane so
	// list mutations / list refetches land where the user is looking.
	if m.focus == focusList {
		var cmd tea.Cmd
		m = m.applyListViewportCache()
		m.list, cmd = m.list.Update(msg, m.keymap, m.api, m.scope)
		return m, withConnGen(cmd, m.connGen)
	}
	var cmd tea.Cmd
	m.detail, cmd = m.detail.Update(msg, m.keymap, m.api)
	return m, withConnGen(cmd, m.connGen)
}

// dispatchListKey routes a key into the list pane and, when the
// resulting highlighted row changed, retargets the detail pane onto
// the new row + schedules a 75ms-debounced detail fetch. This is
// the detail-follows-cursor mechanism that makes the split layout
// feel responsive: the user moves up/down in the list and the
// detail repaints synchronously with the highlighted issue's
// metadata, then the debounced fetch fills in the four detail
// fetches.
//
// "Highlighted row changed" is the composite (project_id, number)
// identity returned by pickHighlightedIssue — comparing
// selectedUID alone would miss the case where two rows share a
// Number across projects (in all-projects mode, currently gated off
// but the code is forward-looking). roborev #251 finding 1.
func (m Model) dispatchListKey(msg tea.Msg) (Model, tea.Cmd) {
	prevPID, prevUID, prevHas := highlightedIdentity(m.list)
	var cmd tea.Cmd
	m = m.applyListViewportCache()
	m.list, cmd = m.list.Update(msg, m.keymap, m.api, m.scope)
	if m.layout != splitlayout.Split {
		return m, withConnGen(cmd, m.connGen)
	}
	newPID, newUID, newHas := highlightedIdentity(m.list)
	if prevHas == newHas && prevPID == newPID && prevUID == newUID {
		return m, withConnGen(cmd, m.connGen)
	}
	// Highlighted row changed. Retarget detail immediately so the
	// pane never lags the list.
	m, followCmd := m.scheduleDetailFollow()
	if followCmd == nil {
		return m, withConnGen(cmd, m.connGen)
	}
	if cmd == nil {
		return m, followCmd
	}
	return m, tea.Batch(withConnGen(cmd, m.connGen), followCmd)
}

// highlightedIdentity returns the composite (project_id, uid) of the
// row currently under lm.cursor. has=false when the filtered list is
// empty. Used by dispatchListKey to detect cross-project row changes
// or short_id collisions that the project-scoped short_id alone
// would conflate.
func highlightedIdentity(lm listModel) (pid int64, uid string, has bool) {
	iss, ok := pickHighlightedIssue(lm)
	if !ok {
		return 0, "", false
	}
	return iss.ProjectID, iss.UID, true
}

// isDetailFetchMsg reports whether msg is one of the four detail
// per-tab fetched message kinds. Used by dispatchToSplitPane to
// route fetched payloads to dm.Update regardless of focus so the
// detail pane stays in sync as the user navigates the list.
func isDetailFetchMsg(msg tea.Msg) bool {
	switch msg.(type) {
	case detailFetchedMsg, commentsFetchedMsg, eventsFetchedMsg, linksFetchedMsg:
		return true
	}
	return false
}

// scheduleDetailFollow retargets m.detail.issue at the currently-
// highlighted list row and schedules a 75ms-debounced
// detailFollowTickMsg that will dispatch the four detail fetches
// when it fires. Bumps m.nextDetailFollowGen so a previously-pending
// tick (whose gen is now stale) drops on arrival without firing a
// fetch.
//
// When m.api is nil (unit tests that drive the model directly), the
// debounce tick still fires but the fetch dispatch short-circuits;
// the synchronous retarget of dm.issue still runs so tests can
// observe the detail pane following the cursor without standing up
// an http server.
func (m Model) scheduleDetailFollow() (Model, tea.Cmd) {
	if m.attention.returnToAttention {
		return m, nil
	}
	m.detail.cancelReads()
	iss, ok := pickHighlightedIssue(m.list)
	if !ok {
		m.nextDetailFollowGen++
		m.detail = m.applyDetailViewportCache(newDetailModel())
		return m, nil
	}
	pid := detailProjectID(iss, m.scope)
	m.nextGen++
	gen := m.nextGen
	// Reset detail to a fresh shell pinned to the highlighted issue.
	// per-tab loading flags drive the placeholders until the fetched
	// payload arrives; pre-existing tab data from the previous row
	// drops cleanly because the new gen invalidates older fetches.
	m.detail = newDetailModel()
	m.detail.gen = gen
	issCopy := iss
	m.detail.issue = &issCopy
	m.detail.scopePID = pid
	m.detail.allProjects = m.scope.allProjects
	m.detail.actor = m.list.actor
	m.detail.uidFormat = m.uidFormat
	m.detail.commentsLoading = true
	m.detail.eventsLoading = true
	m.detail.linksLoading = true
	m.detail = m.applyDetailViewportCache(m.detail)
	m = m.markSearchSplitDetailOwned()
	m.nextDetailFollowGen++
	tickGen := m.nextDetailFollowGen
	return m, tickAfter(detailFollowDebounce, func(time.Time) tea.Msg {
		return detailFollowTickMsg{gen: tickGen}
	})
}

// detailFollowDebounce is the M6 split-mode cursor-debounce window.
// 75ms is short enough to feel responsive (one keystroke barely
// registers as a delay) and long enough to coalesce a burst of j/k
// repeats into a single fetch when the user holds the key down.
const detailFollowDebounce = 75 * time.Millisecond

// handleDetailFollowTick fires when the 75ms debounce window
// expires. Drops stale ticks (gen mismatch) so a coalesced burst
// only fires one fetch. The fetch uses m.detail.gen — the current
// detail-open generation — so an in-flight fetch from a still-newer
// cursor change can drop this one's response too via applyFetched's
// gen check.
func (m Model) handleDetailFollowTick(msg detailFollowTickMsg) (Model, tea.Cmd) {
	if m.attention.returnToAttention || msg.gen != m.nextDetailFollowGen {
		return m, nil
	}
	if m.api == nil || m.detail.issue == nil {
		return m, nil
	}
	cmd := m.detail.refetch(m.api)
	return m, cmd
}

// View wraps viewContent in the declarative tea.View that Bubble Tea
// v2 renders from: the alt screen and (opt-in) mouse mode are View
// fields now instead of program options, so they're declared on every
// frame here rather than at tea.NewProgram time.
func (m Model) View() tea.View {
	v := tea.NewView(m.viewContent())
	v.AltScreen = true
	v.ReportFocus = true
	if m.opts.Mouse {
		// Opt-in only: mouse tracking blocks native text selection in
		// many terminals. CellMotion captures clicks/releases/wheel
		// without idle all-motion churn; users can hold Option (macOS)
		// or Shift (Linux) to bypass tracking for native selection.
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// viewContent returns the rendered string for the active sub-view. The
// list view consumes its own SSE state + toast inline (via the M1
// chrome); other views still get the SSE/toast extras appended below
// since they don't carry a status line of their own. Both extras render
// as empty strings in the steady state so the view does not gain
// spurious blank lines.
func (m Model) viewContent() string {
	// M5: degraded full-screen hint when the terminal is too narrow for
	// readable table columns. Short terminals still render the active view:
	// the list/detail renderers already have compact fallbacks, and blocking
	// on height makes tmux panes feel broken.
	//
	// Short-circuit BEFORE the regular dispatch so we don't render a
	// cropped/torn frame on narrow width. The `m.width > 0` gate avoids
	// tripping the hint before the first WindowSizeMsg arrives (initial
	// state has width=0). q / ctrl+c still route through routeGlobalKey, so
	// the user can quit from the hint without resizing first.
	//
	// Active modal overlays (quit-confirm, centered forms) layer on
	// top of the hint so a modal opened at full width stays visible
	// after a resize below threshold (roborev #250). Without this the
	// modal would silently disappear and the user would be stuck —
	// pressing q again would only re-trigger the (invisible) modal.
	if m.width > 0 && m.width < tooNarrowWidth {
		// Auxiliary inventory views render their own narrow-friendly body; every other
		// view falls back to the "too narrow" hint. Either way an active
		// modal/form must layer on top — without that, a quit-confirm
		// opened at full width would silently disappear under the
		// projects view after a resize below threshold (mirror of the
		// roborev #250 incident on the regular narrow path).
		var body string
		switch m.view {
		case viewProjects:
			body = renderProjects(m.withContentHeight())
		case viewFederation:
			body = renderFederation(m.withContentHeight())
		case viewCredentials:
			body = renderCredentials(m.withContentHeight())
		default:
			body = renderTooNarrow(m.width, m.contentHeight())
		}
		if m.modal == modalCronAction {
			footer := renderFooterHelpTable(m.activeModalHelpRows(), m.width)
			bodyHeight := max(0, m.contentHeight()-lipgloss.Height(footer))
			body = renderTooNarrow(m.width, bodyHeight)
			body = m.withActiveConnectionHeader(m.withTabHeader(m.appendNonListDetailExtras(body)))
			body = overlayModal(body, m.renderActiveConfirmModal(), m.width, bodyHeight)
			lines := strings.Split(body, "\n")
			return joinNonEmpty([]string{strings.Join(lines[:min(bodyHeight, len(lines))], "\n"), footer})
		}
		body = m.withActiveConnectionHeader(m.withTabHeader(m.appendNonListDetailExtras(body)))
		return m.overlayInputAndModal(body)
	}
	body := m.viewBody()
	body = m.withActiveConnectionHeader(m.appendNonListDetailExtras(body))
	if m.input.kind.isCenteredForm() || m.modal != modalNone {
		return m.overlayInputAndModal(body)
	}
	// Plan-8: label-prompt autocomplete menu overlays the detail view
	// above the info line. The detail layout reserves the menu's
	// rendered height when computing the tab/body budget — see
	// detail_render.go::renderInfoLine. M6: in split layout the
	// detail pane is always visible so the menu also fires when the
	// user is on focusDetail regardless of m.view.
	if m.detailIsActive() && isLabelPromptKind(m.input.kind) {
		body = m.overlaySuggestMenu(body)
	}
	return body
}

func (m Model) overlayInputAndModal(body string) string {
	if m.input.kind.isCenteredForm() {
		var now time.Time
		if m.input.kind == inputDatesForm || m.input.kind == inputRecurrenceForm {
			now = m.toastNow()
		}
		form := renderCenteredForm(m.input, m.width, m.height, now)
		body = overlayModal(body, form, m.width, m.height)
	}
	if m.modal == modalReopenBacklog {
		return m.overlayReopenBacklog(body)
	}
	if m.modal == modalCronAction {
		return m.overlayCronAction(body)
	}
	if m.modal == modalMoveIssue {
		body = overlayModal(body, renderMoveModal(m.move, m.width, m.height), m.width, m.height)
	} else if m.modal == modalUnlinkAttachment {
		body = overlayModal(body, renderUnlinkAttachmentModal(m.unlinkPrompt), m.width, m.height)
	} else if m.modal != modalNone {
		body = overlayModal(body, m.renderActiveConfirmModal(), m.width, m.height)
	}
	return body
}

func (m Model) appendNonListDetailExtras(body string) string {
	if m.view != viewList && m.view != viewDetail {
		extras := []string{}
		if s := renderSSEStatus(m.sseStatus); s != "" {
			extras = append(extras, s)
		}
		if s := renderToast(m.toast); s != "" {
			extras = append(extras, s)
		}
		if len(extras) > 0 {
			body = joinNonEmpty(append([]string{body}, extras...))
		}
	}
	return body
}

// overlaySuggestMenu places the suggestion menu above the info line
// (info row = height-2; menu's bottom row = info-line row - 1, so
// the menu sits with its last bordered row one cell above the info
// line). Right-anchored: the menu's right edge meets the inner
// right edge of the panel. Returns body unchanged when the menu has
// no rows to render (defensive — placeholderRows always returns at
// least one).
//
// In M6 split layout, the detail pane occupies the right side of
// the screen; the menu's anchor stays right-edged but clamps to the
// detail-pane's column range so the menu floats over the detail
// pane (where the prompt is) rather than spilling over the list
// pane on the left.
func (m Model) overlaySuggestMenu(body string) string {
	suggestions := filterSuggestions(
		m.suggestionsForPrompt(m.input),
		m.activeBuffer(),
	)
	entry := m.cacheEntryForPrompt(m.input)
	menu := renderSuggestMenu(m.input, suggestions, entry)
	if menu == "" {
		return body
	}
	menuW := lipgloss.Width(menu)
	menuH := lipgloss.Height(menu)
	// Info line is at height-2 (footer is height-1). Menu's bottom
	// border lives one row above the info line, so the top row is
	// (height - 2) - menuH.
	anchorRow := m.height - 2 - menuH
	anchorCol := m.width - menuW - 1
	if m.layout == splitlayout.Split {
		// Anchor inside the detail pane only: the detail pane starts
		// at the column right after the list pane. The menu's left
		// edge must not encroach into the list pane.
		minCol := splitConfig.ListWidth(m.width) + 1
		if anchorCol < minCol {
			anchorCol = minCol
		}
	}
	return overlayAtCorner(body, menu, m.width, m.height, anchorRow, anchorCol)
}

// activeBuffer returns the current text in the active input field, or
// "" if no field is active. Used to project filterSuggestions's
// prefix so the suggestion menu narrows as the user types.
func (m Model) activeBuffer() string {
	if f := m.input.activeField(); f != nil {
		return f.value()
	}
	return ""
}

// cacheEntryForPrompt returns the labelCacheEntry the menu should
// reflect for s.kind == inputLabelPrompt. For inputRemoveLabelPrompt
// the entry's placeholder fields aren't consulted (suggestions come
// from dm.issue.Labels) so a zero entry is fine.
func (m Model) cacheEntryForPrompt(s inputState) labelCacheEntry {
	if s.kind != inputLabelPrompt || m.projectLabels == nil {
		return labelCacheEntry{}
	}
	return m.projectLabels.byProject[s.target.projectID]
}

// viewBody returns the active sub-view rendering. Splitting it off
// View keeps View's cyclomatic budget under the project limit.
//
// M6 split layout: list and detail render side-by-side when
// m.layout == splitlayout.Split. viewHelp / viewEmpty short-circuit ahead
// of the split path so the help overlay / onboarding hint always
// take the full screen regardless of layout.
func (m Model) viewBody() string {
	return m.withTabHeader(m.renderViewBody())
}

// withTabHeader reuses auxiliary screens' heading row as well as the normal
// issue title row. Navigation remains visible even in the narrow fallback.
func (m Model) withTabHeader(body string) string {
	tab := cronKata
	if m.view == viewCron {
		tab = m.cron.tab
	}
	header := renderTabHeader(m.width, tab, m.scope, kataVersion, m.chrome().daemon)
	_, rest, more := strings.Cut(body, "\n")
	if more {
		return header + "\n" + rest
	}
	return header
}

func (m Model) withContentHeight() Model {
	m.height = m.contentHeight()
	return m
}

func (m Model) renderViewBody() string {
	content := m.withContentHeight()
	switch m.view {
	case viewCron:
		if m.cron.help {
			return cronHelp(content)
		}
		if m.cron.form != nil {
			return renderCronForm(content)
		}
		return renderCron(content)
	case viewHelp:
		return renderHelp(m.helpKeymap(), m.width, m.list.filter)
	case viewEmpty:
		return renderEmpty(m.width, content.height)
	case viewProjects:
		return renderProjects(content)
	case viewDaemons:
		return renderDaemons(content)
	case viewFederation:
		return renderFederation(content)
	case viewAttention:
		return renderAttention(content)
	case viewCredentials:
		return renderCredentials(content)
	}
	if m.layout == splitlayout.Split {
		return renderSplit(m)
	}
	switch m.view {
	case viewList:
		return m.list.View(m.width, content.height, m.chrome())
	case viewDetail:
		return m.detail.View(m.width, content.height, m.chrome())
	}
	return ""
}

// chrome assembles the cross-cutting render inputs both the list view
// and the detail view need from Model state: scope, SSE status,
// pending invalidation flag, the active toast (if any), the
// build-time version string, active input shell, and active modal. Centralising
// this keeps the sub-views free of Model coupling.
func (m Model) chrome() viewChrome {
	return viewChrome{
		scope:         m.scope,
		sseStatus:     m.sseStatus,
		pending:       m.pendingRefetch,
		toast:         m.toast,
		version:       kataVersion,
		input:         m.input,
		projectsByID:  m.projectsByID,
		daemon:        activeDaemonDisplay(m.activeDaemon),
		modal:         m.modal,
		undoAvailable: len(m.undoHistory.entries) > 0,
		deleteHidden:  m.deleteHidden(),
		moveHidden:    m.moveHidden(),
		writesHidden:  m.writesHidden(),
		daemonSearch:  m.daemonSearchHint(),
		moveStep:      m.move.step(),
	}
}

func activeDaemonDisplay(target daemonTarget) string {
	if target == (daemonTarget{}) {
		return ""
	}
	return daemonTargetDisplay(target)
}

type typedCommentAPI interface {
	AddCommentReply(context.Context, int64, string, string, string, string, string, bool, string) (*tuiclient.MutationResp, error)
}

// commitSearchResults counts a search first submitted from the results list.
func (m Model) commitSearchResults() (Model, tea.Cmd) {
	var counted tea.Cmd
	if !m.input.searchSubmitted {
		m, counted = m.submitSearch()
	}
	next, cmd := m.commitInput()
	return next, combineCmds(counted, cmd)
}

func (m Model) submitSearch() (Model, tea.Cmd) {
	query := strings.TrimSpace(m.list.filter.Search)
	if query == "" || query == m.searchCounted {
		return m, nil
	}
	m.searchQuery = query
	return m.settleSearch()
}

func (m Model) settleSearch() (Model, tea.Cmd) {
	if m.searchQuery == "" || m.list.loading || m.list.err != nil {
		return m, nil
	}
	query := strings.TrimSpace(m.list.filter.Search)
	if query != m.searchQuery {
		return m, nil
	}
	m.searchQuery = ""
	if len(m.list.visibleRows()) != 0 {
		return m, nil
	}
	m.searchCounted = query
	return m, m.reportOutcome("search_empty", "")
}
