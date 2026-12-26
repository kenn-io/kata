package tui

import (
	"context"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kit/tui/splitlayout"
)

const (
	cronKata = iota
	cronJobs
	cronRuns
	cronWorkflows
)

type cronRef struct {
	kind int
	uid  string
}
type cronFrame struct {
	ref         cronRef
	cursor      int
	selectedRun string
	hist        *cronJobHistory
	run         *generated.CronRun
	transcript  *cronTranscript
	comment     *cronRunComment
}
type cronList struct {
	cursor int
	query  string
}
type cronData struct {
	requests                          []db.CronRequest
	requestsErr                       error
	project                           tuiclient.CronProjectState
	projectErr                        error
	conn, scope, events, parentEvents uint64
	runEvents                         uint64 // the run events its runs were read at
	jobs                              []generated.CronJob
	lastRuns                          map[string]generated.CronRun
	passovers                         map[string]*db.CronPassoverState
	workflows                         []generated.CronWorkflow
	runs                              []generated.CronRun
	progress                          map[string]cron.RecurringProgress
	parentOpen                        map[string]bool
	parentsIncomplete                 bool
	jobsErr                           error
	workflowsErr                      error
	runsErr                           error
	skippedLeftOut                    bool
}
type cronLoadedMsg cronData

type cronRuntimesMsg struct {
	conn, scope uint64
	inventory   *generated.RuntimeInventory
	err         error
}

func (p cronData) readError(kind int) error {
	switch kind {
	case cronJobs:
		return p.jobsErr
	case cronRuns:
		return p.runsErr
	case cronWorkflows:
		return p.workflowsErr
	}
	return nil
}

type cronState struct {
	usage                cronUsage
	usageSeq             uint64
	actionSeq            uint64
	action               *cronPending
	tab                  int
	lists                [4]cronList
	jobStatus            string
	filtering, help      bool
	stack                []cronFrame
	data                 *cronData
	events, parentEvents uint64
	out                  bool
	conn, scope          uint64
	form                 *cronForm
	editSeq              uint64
	showArchived         bool
	runEvents            uint64
	historySeq           uint64
	runtimesEvents       uint64
	runtimesOut          bool
	runtimesLoaded       bool
	runtimesViewing      bool
	runtimesDirty        bool
	runtimes             *generated.RuntimeInventory
	runtimesErr          error
	transcriptSeq        uint64
	// closeEvents counts close-changing issue events, stream resets, and `r`;
	// an open run detail rereads its issue transcript link when it changes.
	closeEvents uint64
}

// Synchronize after every update and retain visible records during refresh.
func (m Model) cronSync() (Model, tea.Cmd) {
	if m.cron.conn != m.connGen || m.cron.scope != m.scopeGen {
		if m.modal == modalDiscardCronJob || m.modal == modalCronAction {
			m.modal = modalNone
		}
		m.cron = cronState{tab: m.cron.tab, conn: m.connGen, scope: m.scopeGen}
	}
	if m.view != viewCron || m.scope.allProjects || m.scope.projectID == 0 {
		m.cron.runtimesViewing = false
		return m.cronSyncUsage()
	}
	m, usage := m.cronSyncUsage()
	m, history := m.cronSyncHistory()
	m, runtimes := m.cronSyncRuntimes()
	m, transcript := m.cronSyncTranscript()
	m, comment := m.cronSyncRunComment()
	reads := combineCmds(combineCmds(history, runtimes), combineCmds(transcript, comment))
	reads = combineCmds(reads, usage)
	if m.cron.out || (m.cron.data != nil && m.cron.data.events == m.cron.events) {
		return m, reads
	}
	m.cron.out = true
	return m, combineCmds(reads, m.fetchCron())
}

// cronOptionalReader finds an optional cron read on the daemon client, under
// the undo wrapper when present.
func cronOptionalReader[T any](api KataAPI) (T, bool) {
	if u, ok := api.(*undoClient); ok {
		api = u.KataAPI
	}
	reader, ok := api.(T)
	return reader, ok
}

// cronSyncRuntimes reads the daemon's local runtime inventory on demand when
// an execute job detail opens, is returned to from a child view, or refreshes
// after cron events. Cached observations stay intact while viewing child views.
func (m Model) cronSyncRuntimes() (Model, tea.Cmd) {
	uid := m.cronOpenJob()
	if uid == "" || m.cron.data == nil {
		m.cron.runtimesViewing = false
		return m, nil
	}
	job := m.cron.data.job(uid)
	if job == nil || job.Definition.Action.Kind != "execute" {
		m.cron.runtimesViewing = false
		return m, nil
	}
	reader, ok := cronOptionalReader[cronRuntimeAPI](m.api)
	if !ok {
		m.cron.runtimesViewing = false
		return m, nil
	}
	if m.cron.runtimesOut {
		if !m.cron.runtimesViewing {
			m.cron.runtimesViewing = true
			m.cron.runtimesDirty = true
		}
		return m, nil
	}
	if m.cron.runtimesViewing && !m.cron.runtimesDirty && m.cron.runtimesLoaded && m.cron.runtimesEvents == m.cron.events {
		return m, nil
	}
	m.cron.runtimesViewing = true
	m.cron.runtimesDirty = false
	m.cron.runtimesOut = true
	m.cron.runtimesEvents = m.cron.events
	id := m.scope.projectID
	msg := cronRuntimesMsg{conn: m.connGen, scope: m.scopeGen}
	return m, func() tea.Msg {
		msg.inventory, msg.err = cronRead(reader, reader.ListCronRuntimes, id)
		return msg
	}
}

func (m Model) cronRuntimesLoaded(msg cronRuntimesMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	m.cron.runtimesOut = false
	m.cron.runtimesLoaded = true
	m.cron.runtimesErr = msg.err
	switch {
	case msg.err == nil:
		m.cron.runtimes = msg.inventory
	case isHTTPNotFound(msg.err):
		m.cron.runtimes = nil
	}
	return m
}

func (m Model) fetchCron() tea.Cmd {
	reader, id, archived := m.api, m.scope.projectID, m.cron.showArchived
	// Capture the cached parent maps here: the command runs on another
	// goroutine, and Update may replace m.cron.data meanwhile.
	var progress map[string]cron.RecurringProgress
	var parentOpen map[string]bool
	readParents, readRuns := true, true
	data := cronData{conn: m.connGen, scope: m.scopeGen, events: m.cron.events, parentEvents: m.cron.parentEvents, runEvents: m.cron.runEvents}
	if previous := m.cron.data; previous != nil {
		progress, parentOpen = previous.progress, previous.parentOpen
		readParents = parentOpen == nil || previous.parentsIncomplete || previous.parentEvents != m.cron.parentEvents
		// A job detail reads its own runs, so its refresh keeps the project's
		// runs until a run event changes them.
		readRuns = m.cronOpenJob() == "" || previous.runsErr != nil || previous.runEvents != m.cron.runEvents
		if !readRuns {
			data.runs, data.skippedLeftOut = previous.runs, previous.skippedLeftOut
		}
	}
	return func() tea.Msg {
		data.project, data.projectErr = cronRead(reader, reader.ReadCronProjectState, id)
		if slices.Contains(data.project.Controls, "run_request") || slices.Contains(data.project.Controls, "cancel_request") {
			data.requests, data.requestsErr = cronRead(reader, reader.ListCronRequests, id)
		}
		jobs, err := cronRead(reader, func(ctx context.Context, id int64) (tuiclient.CronJobsRead, error) {
			return reader.ListCronJobs(ctx, id, archived)
		}, id)
		data.jobs, data.passovers, data.jobsErr = jobs.Jobs, jobs.Passovers, err
		data.lastRuns = jobs.LastRuns
		data.workflows, data.workflowsErr = cronRead(reader, func(ctx context.Context, id int64) ([]generated.CronWorkflow, error) {
			return reader.ListCronWorkflows(ctx, id, archived)
		}, id)
		if readRuns {
			list, err := cronRead(reader, reader.ListCronRuns, id)
			data.runs, data.skippedLeftOut, data.runsErr = list.Runs, list.Filtered, err
		}
		switch {
		case data.jobsErr != nil:
			// Without jobs no parent is known; show previews as unavailable and
			// read the parents again on the next refresh.
			data.progress, data.parentOpen, data.parentsIncomplete = map[string]cron.RecurringProgress{}, map[string]bool{}, true
		case readParents:
			data.progress, data.parentOpen, data.parentsIncomplete = cronReadParents(reader, id, data.jobs)
		default:
			data.progress, data.parentOpen = progress, parentOpen
		}
		return cronLoadedMsg(data)
	}
}

// invalidateCronParentCache makes the next fetch read parents again. It never
// writes the loaded data, which a fetch in flight may still be reading.
func (m *Model) invalidateCronParentCache() {
	m.cron.parentEvents++
}

func cronRead[T any](api any, read func(context.Context, int64) (T, error), id int64) (T, error) {
	ctx, cancel := tuiclient.RequestContext(api)
	defer cancel()
	return read(ctx, id)
}

// cronReadParents reads each enabled native job's parent issue once: its delivery
// checkpoints and whether it is open. A failed read leaves only that parent
// unavailable and marks the cache incomplete, so the next refresh retries it.
func cronReadParents(reader cronAPI, id int64, jobs []generated.CronJob) (map[string]cron.RecurringProgress, map[string]bool, bool) {
	incomplete := false
	progress := map[string]cron.RecurringProgress{}
	open := map[string]bool{}
	seen := map[string]bool{}
	for _, j := range jobs {
		if !j.Definition.Enabled || j.DeletedAt != nil {
			continue
		}
		parent := cronNativeParent(j)
		if parent == "" || seen[parent] {
			continue
		}
		seen[parent] = true
		ctx, cancel := tuiclient.RequestContext(reader)
		read, err := reader.ReadCronParent(ctx, id, parent)
		cancel()
		if err != nil {
			incomplete = true
			continue
		}
		maps.Copy(progress, read.Progress)
		open[parent] = read.Open
	}
	return progress, open, incomplete
}
func (m Model) cronLoaded(msg cronLoadedMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	data := cronData(msg)
	if previous := m.cron.data; previous != nil {
		if data.projectErr != nil {
			data.project = previous.project
		}
		if data.jobsErr != nil {
			data.jobs, data.passovers = previous.jobs, previous.passovers
			data.lastRuns = previous.lastRuns
		}
		if data.workflowsErr != nil {
			data.workflows = previous.workflows
		}
		if data.requestsErr != nil {
			data.requests = previous.requests
		}
		if data.runsErr != nil {
			data.runs = previous.runs
		}
	}
	return m.cronReplaceData(&data)
}

// cronReplaceData keeps each list's cursor on the record it selected before.
func (m Model) cronReplaceData(data *cronData) Model {
	old := m
	m.cron.out, m.cron.data = false, data
	return m.cronKeepSelections(old)
}

// cronKeepSelections moves each list's cursor to the row it selected in old.
func (m Model) cronKeepSelections(old Model) Model {
	for tab := cronJobs; tab <= cronWorkflows; tab++ {
		before, after := cronListLines(old, tab), cronListLines(m, tab)
		cursor := &m.cron.lists[tab].cursor
		if len(before) == 0 {
			continue
		}
		selected := before[min(max(*cursor, 0), len(before)-1)].target
		if i := slices.IndexFunc(after, func(l cronLine) bool { return l.target == selected }); i >= 0 {
			*cursor = i
		}
	}
	return m
}
func cronListLines(m Model, tab int) []cronLine {
	m.cron.tab, m.cron.stack = tab, nil
	_, _, lines := cronScreen(m)
	return lines
}
func (m Model) leaveCron() Model {
	m.view = m.prevView
	m.focus = focusList
	if m.view == viewDetail {
		m.focus = focusDetail
	}
	return m
}

// Tab keeps its existing meaning in split panes, detail, filters and editors.
func (m Model) canCycleTopLevelTabs() bool {
	return m.view == viewList && m.layout != splitlayout.Split ||
		m.view == viewCron && !m.cron.help && len(m.cron.stack) == 0
}

func (m Model) switchCronTab(key string) Model {
	return m.switchCronTabIndex(int(key[0] - '1'))
}

func (m Model) switchCronTabIndex(tab int) Model {
	if m.view != viewCron {
		if tab == cronKata {
			return m
		}
		m.prevView = m.view
		if m.layout == splitlayout.Split && m.focus == focusDetail {
			m.prevView = viewDetail
		}
		m.view = viewCron
	}
	if tab == cronKata {
		return m.leaveCron()
	}
	m.cron.tab, m.cron.stack, m.cron.filtering = tab, nil, false
	return m
}
func (m *Model) cronCursor() *int {
	if n := len(m.cron.stack); n > 0 {
		return &m.cron.stack[n-1].cursor
	}
	return &m.cron.lists[m.cron.tab].cursor
}

func (m Model) cronFilter(text string) Model {
	m.cron.lists[m.cron.tab].query = sanitizeForLine(text)
	m.cron.lists[m.cron.tab].cursor = 0
	return m
}

func (m Model) cronJobStatusAvailable() bool {
	return m.cronJobsScope() && len(m.cron.stack) == 0 && m.cron.data != nil && m.cron.data.lastRuns != nil
}

func nextCronJobStatus(status string) string {
	statuses := []string{"", string(generated.ListCronJobsQueryStatusFailed), string(generated.ListCronJobsQueryStatusRunning),
		string(generated.ListCronJobsQueryStatusSucceeded), string(generated.ListCronJobsQueryStatusCancelled),
		string(generated.ListCronJobsQueryStatusUnknown), string(generated.ListCronJobsQueryStatusSkipped), string(generated.ListCronJobsQueryStatusNeverRan)}
	return statuses[(slices.Index(statuses, status)+1)%len(statuses)]
}

func (m Model) routeCronKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	key := msg.String()
	if m.cron.form != nil {
		return m.routeCronFormKey(msg)
	}
	if m.cron.help {
		if key == "esc" || key == "h" {
			m.cron.help = false
		}
		return m, nil
	}
	if m.cron.filtering {
		query := m.cron.lists[m.cron.tab].query
		switch key {
		case "ctrl+c":
			return m, m.quitCmd()
		case "enter":
			m.cron.filtering = false
		case "esc":
			m.cron.filtering = false
			m = m.cronFilter("")
		case "backspace":
			r := []rune(query)
			m = m.cronFilter(string(r[:max(len(r)-1, 0)]))
		default:
			m = m.cronFilter(query + msg.Text)
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.cron.stack = slices.Clone(m.cron.stack)
	stackBefore := len(m.cron.stack)
	_, header, lines := cronScreen(m)
	pageRows := cronListViewportRows(m.withContentHeight(), header, cronRenderErrors(m))
	cursor := m.cronCursor()
	*cursor = min(max(*cursor, 0), max(len(lines)-1, 0))
	switch {
	case m.keymap.Up.matches(msg), m.keymap.ScrollUp.matches(msg):
		*cursor--
	case m.keymap.Down.matches(msg), m.keymap.ScrollDown.matches(msg):
		*cursor++
	case m.keymap.Home.matches(msg):
		*cursor = 0
	case m.keymap.End.matches(msg):
		*cursor = len(lines) - 1
	case m.keymap.PageUp.matches(msg):
		*cursor -= pageRows
	case m.keymap.PageDown.matches(msg):
		*cursor += pageRows
	case key == "R":
		return m.routeCronRuntimeKey(db.CronRequestKindRun)
	case key == "X":
		return m.routeCronRuntimeKey(db.CronRequestKindCancel)
	case key == "p":
		return m.routeCronEnabledKey()
	case key == "x":
		return m.routeCronArchiveKey()
	case key == "a" && m.cronArchivedToggleAvailable():
		// The next sync reloads both lists with or without archived definitions.
		old := m
		m.cron.showArchived = !m.cron.showArchived
		m.cron.events++
		m = m.cronKeepSelections(old)
		_, _, lines = cronScreen(m)
	case key == "n", key == "e":
		next, cmd, handled := m.routeCronJobKey(key, lines, *cursor)
		if handled {
			return next, cmd
		}
		next, cmd, handled = m.routeCronWorkflowKey(key, lines, *cursor)
		if handled {
			return next, cmd
		}
	case key == "enter" || key == "l":
		if len(lines) > 0 && lines[*cursor].target.kind == cronLoadOlder {
			if h := m.cronTopHistory(); h != nil {
				m, cmd = m.cronReadHistory(h.next)
			}
		} else if len(lines) > 0 && lines[*cursor].target.kind == cronReloadNewest {
			m, cmd = m.cronReadHistory("")
		} else if len(lines) > 0 && lines[*cursor].target.kind == cronOpenTranscript {
			cmd = cronOpenURL(m.opts.OpenURL, lines[*cursor].target.uid)
		} else if len(lines) > 0 && lines[*cursor].target.uid != "" {
			ref := lines[*cursor].target
			frame := cronFrame{ref: ref}
			if h := m.cronTopHistory(); h != nil && frame.ref.kind == cronRuns {
				if i := slices.IndexFunc(h.runs, func(r generated.CronRun) bool { return r.UID == frame.ref.uid }); i >= 0 {
					frame.run = &h.runs[i]
				}
			}
			m.cron.stack = append(m.cron.stack, frame)
		}
	case key == "h" || key == "esc":
		if len(m.cron.stack) > 0 {
			m.cron.stack = m.cron.stack[:len(m.cron.stack)-1]
		} else if key == "esc" && (m.cron.lists[m.cron.tab].query != "" || m.cronJobStatusAvailable() && m.cron.jobStatus != "") {
			m = m.cronFilter("")
			if m.cron.tab == cronJobs {
				m.cron.jobStatus = ""
			}
		} else {
			m = m.leaveCron()
		}
	case key == "/" && len(m.cron.stack) == 0:
		m.cron.filtering = true
	case m.keymap.FilterStatus.matches(msg) && m.cronJobStatusAvailable():
		m.cron.jobStatus = nextCronJobStatus(m.cron.jobStatus)
		*cursor = 0
	case key == "r":
		markCronRunCommentsDirty(m.cron.stack, "")
		m.cron.events++
		m.invalidateCronParentCache()
		m.cron.closeEvents++
		if m.cronOpenJob() != "" {
			m, cmd = m.cronReadHistory("")
		} else if m.cron.usage.uid != "" {
			m.cron.usageSeq++
			m.cron.usage.refreshEvents = m.cron.events
			m.cron.usage.loading, m.cron.usage.err = true, nil
		}
	}
	*cursor = min(max(*cursor, 0), max(len(lines)-1, 0))
	if m.cronOpenJob() != "" && len(m.cron.stack) == stackBefore && *cursor < len(lines) {
		selected := ""
		if target := lines[*cursor].target; target.kind == cronRuns {
			selected = target.uid
		}
		m.cron.stack[len(m.cron.stack)-1].selectedRun = selected
	}
	return m, cmd
}

func (p cronData) job(uid string) *generated.CronJob {
	for _, j := range p.jobs {
		if j.UID == uid {
			return &j
		}
	}
	return nil
}
func (p cronData) workflow(uid string) *generated.CronWorkflow {
	for _, w := range p.workflows {
		if w.UID == uid {
			return &w
		}
	}
	return nil
}

// cronDefinitionName names a live job or workflow from the loaded lists, else
// gives its bare UID. Archived definitions read the same whether or not a
// lists them.
func cronDefinitionName(p cronData, uid string, workflow bool) string {
	if workflow {
		if w := p.workflow(uid); w != nil && w.DeletedAt == nil {
			return w.Name
		}
	} else if j := p.job(uid); j != nil && j.DeletedAt == nil {
		return j.Name
	}
	return uid
}

func (p cronData) workflowJobs(uid string) []generated.CronJob {
	var jobs []generated.CronJob
	for _, j := range p.jobs {
		if j.DeletedAt == nil && deref(j.Definition.Action.WorkflowUID) == uid {
			jobs = append(jobs, j)
		}
	}
	return jobs
}

func cronJobState(j generated.CronJob) string {
	if j.DeletedAt != nil {
		return "archived"
	}
	if j.Definition.Enabled {
		return "enabled"
	}
	return "paused"
}
func cronMatches(text, query string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(query))
}
