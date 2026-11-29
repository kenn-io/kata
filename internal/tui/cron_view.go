package tui

import (
	"context"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/cron"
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
	ref    cronRef
	cursor int
	hist   *cronJobHistory
	run    *generated.CronRun
}
type cronList struct {
	cursor int
	query  string
}
type cronData struct {
	conn, scope, events uint64
	jobs                []generated.CronJob
	workflows           []generated.CronWorkflow
	runs                []generated.CronRun
	progress            map[string]cron.RecurringProgress
	parentOpen          map[string]bool
	jobsErr             error
	workflowsErr        error
	runsErr             error
}
type cronLoadedMsg cronData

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
	tab             int
	lists           [4]cronList
	filtering, help bool
	stack           []cronFrame
	data            *cronData
	events          uint64
	runEvents       uint64
	out             bool
	conn, scope     uint64
	form            *cronForm
	editSeq         uint64
	historySeq      uint64
}

// Synchronize after every update and retain visible records during refresh.
func (m Model) cronSync() (Model, tea.Cmd) {
	if m.cron.conn != m.connGen || m.cron.scope != m.scopeGen {
		if m.modal == modalDiscardCronJob {
			m.modal = modalNone
		}
		m.cron = cronState{tab: m.cron.tab, conn: m.connGen, scope: m.scopeGen}
	}
	if m.view != viewCron || m.scope.allProjects || m.scope.projectID == 0 {
		return m, nil
	}
	m, history := m.cronSyncHistory()
	if m.cron.out || (m.cron.data != nil && m.cron.data.events == m.cron.events) {
		return m, history
	}
	m.cron.out = true
	return m, combineCmds(history, m.fetchCron())
}
func (m Model) fetchCron() tea.Cmd {
	reader, id := m.api, m.scope.projectID
	data := cronData{conn: m.connGen, scope: m.scopeGen, events: m.cron.events}
	return func() tea.Msg {
		data.jobs, data.jobsErr = cronRead(reader.ListCronJobs, id)
		data.workflows, data.workflowsErr = cronRead(reader.ListCronWorkflows, id)
		data.runs, data.runsErr = cronRead(reader.ListCronRuns, id)
		data.progress, data.parentOpen = cronReadParents(reader, id, data.jobs)
		return cronLoadedMsg(data)
	}
}
func cronRead[T any](read func(context.Context, int64) (T, error), id int64) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
	defer cancel()
	return read(ctx, id)
}

// cronReadParents reads each enabled native job's parent issue once: its delivery
// checkpoints and whether it is open. Failed reads leave the parent unavailable.
func cronReadParents(reader cronAPI, id int64, jobs []generated.CronJob) (map[string]cron.RecurringProgress, map[string]bool) {
	progress := map[string]cron.RecurringProgress{}
	open := map[string]bool{}
	seen := map[string]bool{}
	for _, j := range jobs {
		if !j.Definition.Enabled {
			continue
		}
		parent := cronNativeParent(j)
		if parent == "" || seen[parent] {
			continue
		}
		seen[parent] = true
		ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
		read, err := reader.readCronParent(ctx, id, parent)
		cancel()
		if err == nil {
			maps.Copy(progress, read.progress)
			open[parent] = read.open
		}
	}
	return progress, open
}
func (m Model) cronLoaded(msg cronLoadedMsg) Model {
	if msg.conn != m.connGen || msg.scope != m.scopeGen {
		return m
	}
	data := cronData(msg)
	if previous := m.cron.data; previous != nil {
		if data.jobsErr != nil {
			data.jobs = previous.jobs
		}
		if data.workflowsErr != nil {
			data.workflows = previous.workflows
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
func (m Model) switchCronTab(key string) Model {
	tab := int(key[0] - '1')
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
			m.detail.cancelReads()
			return m, tea.Quit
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
	_, _, lines := cronScreen(m)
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
		*cursor -= max(m.height-8, 1)
	case m.keymap.PageDown.matches(msg):
		*cursor += max(m.height-8, 1)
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
		} else if len(lines) > 0 && lines[*cursor].target.uid != "" {
			frame := cronFrame{ref: lines[*cursor].target}
			if h := m.cronTopHistory(); h != nil && frame.ref.kind == cronRuns {
				if i := slices.IndexFunc(h.runs, func(r generated.CronRun) bool { return r.UID == frame.ref.uid }); i >= 0 {
					frame.run = &h.runs[i]
				}
			}
			m.cron.stack = append(m.cron.stack, frame)
		}
	case key == "h" || key == "esc":
		if len(m.cron.stack) > 0 {
			popped := m.cron.stack[len(m.cron.stack)-1]
			m.cron.stack = m.cron.stack[:len(m.cron.stack)-1]
			// A pinned run came from this job's history. Restore its row if still displayed.
			if popped.run != nil && m.cronTopHistory() != nil {
				_, _, parentLines := cronScreen(m)
				if i := slices.IndexFunc(parentLines, func(line cronLine) bool { return line.target == popped.ref }); i >= 0 {
					*m.cronCursor() = i
				}
			}
		} else if key == "esc" && m.cron.lists[m.cron.tab].query != "" {
			m = m.cronFilter("")
		} else {
			m = m.leaveCron()
		}
	case key == "/" && len(m.cron.stack) == 0:
		m.cron.filtering = true
	case key == "r":
		m.cron.events++
		if m.cronOpenJob() != "" {
			m, cmd = m.cronReadHistory("")
		}
	}
	*cursor = min(max(*cursor, 0), max(len(lines)-1, 0))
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
func cronDefinitionName(p cronData, uid string, workflow bool) string {
	if workflow {
		if w := p.workflow(uid); w != nil {
			return w.Name
		}
	} else if j := p.job(uid); j != nil {
		return j.Name
	}
	return uid
}

func (p cronData) workflowJobs(uid string) []generated.CronJob {
	var jobs []generated.CronJob
	for _, j := range p.jobs {
		if deref(j.Definition.Action.WorkflowUID) == uid {
			jobs = append(jobs, j)
		}
	}
	return jobs
}

func cronJobState(j generated.CronJob) string {
	if j.Definition.Enabled {
		return "enabled"
	}
	return "paused"
}
func cronMatches(text, query string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(query))
}
