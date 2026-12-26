package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// The fixture contains current definitions and an observation of an older
// revision, which must remain distinguishable when following its links.
func cronFixture(t *testing.T) Model {
	t.Helper()
	m := newTestModel()
	m.width, m.height = 80, 24
	m.scope.projectName = "example-project"
	p := cronData{project: tuiclient.CronProjectState{Controls: []string{"job_pause"}}}
	clock := generated.HLC{
		Version: 1, PhysicalMs: snapshotFixedNow.UnixMilli(),
		OriginInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FB4",
	}
	p.jobs = []generated.CronJob{{
		UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: "Daily summary", ProjectID: 7,
		ID: 1, Revision: 2, Author: "worker", CreatedAt: snapshotFixedNow, UpdatedAt: snapshotFixedNow,
		DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB2", DefinitionHlc: clock,
		Definition: generated.CronJobDefinitionResponse{
			Version: 1, Kind: "job", Enabled: true,
			Trigger: generated.TriggerResponse{Kind: "cron", Cron: new("0 7 * * *"), Timezone: new("UTC")},
			Action:  generated.ActionResponse{Kind: "execute", WorkflowUID: new("01ARZ3NDEKTSV4RRFFQ69G5FAW")},
			Issue:   &generated.IssuePolicyResponse{Kind: "per-run", Title: new("Summary result")},
			Overlap: "forbid", Catchup: "skip",
		},
	}}
	p.workflows = []generated.CronWorkflow{{
		UID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Name: "Summary flow", ProjectID: 7,
		ID: 2, Revision: 1, Author: "worker", CreatedAt: snapshotFixedNow, UpdatedAt: snapshotFixedNow,
		DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB3", DefinitionHlc: clock,
		Definition: generated.CronWorkflowDefinitionResponse{
			Version: 1, About: new("A daily report"), Input: new("Changes since yesterday"),
			Steps: []generated.CronWorkflowStepResponse{{
				Key: "collect", Kind: "command", Command: new("echo first\necho second"), Retries: new(int64(2)),
				Options: map[string]any{"shell": "sh"},
			}},
		},
	}}
	p.runs = []generated.CronRun{{
		UID: "01ARZ3NDEKTSV4RRFFQ69G5FAY", ProjectID: 7, JobUID: new("01ARZ3NDEKTSV4RRFFQ69G5FAV"), WorkflowUID: new("01ARZ3NDEKTSV4RRFFQ69G5FAW"),
		JobName: new("Daily summary"), WorkflowName: new("Summary flow"),
		DefinitionEventUID: new("01ARZ3NDEKTSV4RRFFQ69G5FB1"), WorkflowDefinitionEventUID: new("01ARZ3NDEKTSV4RRFFQ69G5FB3"),
		Status: "succeeded", Actor: "worker", ExecutorLabel: new("executor-a"),
		ID: 1, Revision: 1, UpdatedAt: snapshotFixedNow.Add(-time.Hour),
		CreatedAt: snapshotFixedNow.Add(-time.Hour), StartedAt: new(snapshotFixedNow.Add(-2 * time.Hour)), EndedAt: new(snapshotFixedNow.Add(-time.Hour)),
		Summary: generated.SummaryResponse{Version: 1, Message: new("Report ready"), InputTokens: new(int64(30)), OutputTokens: new(int64(10))},
	}}
	m = sendRune(m, '2')
	p.conn, p.scope = m.connGen, m.scopeGen
	m, _ = updateModel(m, cronLoadedMsg(p))
	return m
}

func TestCronLinkFollows(t *testing.T) {
	for _, tc := range []struct {
		name string
		tab  rune
		kind int
		uid  string
	}{
		{"job to run", '2', 2, "01ARZ3NDEKTSV4RRFFQ69G5FAY"},
		{"run to job", '3', 1, "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		{"workflow to job", '4', 1, "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		{"workflow to run", '4', 2, "01ARZ3NDEKTSV4RRFFQ69G5FAY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := sendRune(cronFixture(t), tc.tab)
			m = sendKey(m, tea.KeyEnter)
			if tc.tab == '2' {
				m = withJobHistory(m, m.cron.data.runs)
			}
			_, _, lines := cronScreen(m)
			index := slices.IndexFunc(lines, func(line cronLine) bool { return line.target.kind == tc.kind && line.target.uid == tc.uid })
			require.GreaterOrEqual(t, index, 0)
			if tc.name == "run to job" {
				require.Contains(t, lines[index].text, "current definition changed")
			}
			for range index {
				m = sendRune(m, 'j')
			}
			m = sendKey(m, tea.KeyEnter)
			require.Len(t, m.cron.stack, 2)
			require.Equal(t, tc.uid, m.cron.stack[1].ref.uid)
			require.Equal(t, tc.kind, m.cron.stack[1].ref.kind)
			if tc.name == "run to job" {
				m = sendRune(m, 'h')
				require.Len(t, m.cron.stack, 1)
			}
		})
	}
}

// A run is named by the fields the daemon resolves, so a run whose job was
// deleted still reads as its job and a deleted issue still shows its short ID.
func TestCronRunNamesComeFromRunFields(t *testing.T) {
	m := cronFixture(t)
	p := m.cron.data
	p.jobs = nil
	p.workflows = nil
	p.runs = slices.Clone(p.runs)
	p.runs[0].IssueUID = new("01ARZ3NDEKTSV4RRFFQ69G5FAX")
	p.runs[0].IssueShortID = new("a1b2")
	m = sendRune(m, '3')
	require.Contains(t, m.viewBody(), "Daily summary")
	m = sendKey(m, tea.KeyEnter)
	require.Contains(t, m.viewBody(), "#a1b2")

	require.Equal(t, "workflow Summary flow", cronRunName(*p, generated.CronRun{WorkflowName: new("Summary flow")}))
	require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAV", cronRunName(*p, generated.CronRun{JobUID: new("01ARZ3NDEKTSV4RRFFQ69G5FAV")}))
}

// A daemon older than the run names sends none, so the job list still names
// the job before the bare UID is shown.
func TestCronRunNameFallsBackToJobList(t *testing.T) {
	p := *cronFixture(t).cron.data
	run := p.runs[0]
	run.JobName, run.WorkflowName = nil, nil
	require.Equal(t, "Daily summary", cronRunName(p, run))
}

// deliverCronReads applies cron read results and returns any follow-up command
// they requested.
func deliverCronReads(m Model, msgs []tea.Msg) (Model, tea.Cmd) {
	var next tea.Cmd
	for _, msg := range msgs {
		switch msg.(type) {
		case cronLoadedMsg, cronHistoryMsg, cronStatsMsg, cronRuntimesMsg, cronUsageMsg, cronTranscriptMsg, cronRunCommentMsg:
			var cmd tea.Cmd
			m, cmd = updateModel(m, msg)
			next = combineCmds(next, cmd)
		}
	}
	return m, next
}

// deliverCron runs a command tree and feeds back the cron results it produced.
func deliverCron(m Model, cmd tea.Cmd) Model {
	m, _ = deliverCronReads(m, runCmdTree(cmd))
	return m
}

func TestCronFreshness(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event tea.Msg
		away  bool
	}{
		{"coalesce with detail open", eventReceivedMsg{eventType: "cron.job.updated", projectID: 7}, false},
		{"reset", resetRequiredMsg{}, false},
		{"event while away", eventReceivedMsg{eventType: "cron.job.updated", projectID: 7}, true},
		{"project merged", eventReceivedMsg{eventType: "project.merged", projectID: 7}, false},
		{"project merged while away", eventReceivedMsg{eventType: "project.merged", projectID: 7}, true},
		{"reset while away", resetRequiredMsg{}, true},
		{"disappearing record", eventReceivedMsg{eventType: "cron.job.updated", projectID: 7}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useInstantTicks(t)
			m := cronFixture(t)
			m.sseCh = nil
			a := &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *m.cron.data}
			a.data.jobs = slices.Clone(a.data.jobs)
			a.data.jobs[0].Name = "New title"
			a.data.workflows = slices.Clone(a.data.workflows)
			a.data.workflows[0].Name = "New workflow"
			a.data.runs = slices.Clone(a.data.runs)
			a.data.runs[0].Summary.Message = new("New run result")
			m.api = a
			detail := tc.name == "coalesce with detail open" || tc.name == "disappearing record"
			if detail {
				m = sendKey(m, tea.KeyEnter)
			}
			if tc.name == "disappearing record" {
				a.data.jobs = nil
			}
			if tc.away {
				m = sendRune(m, '1')
			}
			m, cmd := updateModel(m, tc.event)
			if tc.away {
				runCmdTree(cmd)
				require.Zero(t, a.calls)
				m, cmd = updateModel(m, keyRune('2'))
			}
			require.NotNil(t, cmd)
			if tc.name == "coalesce with detail open" {
				for range 10 {
					m, _ = updateModel(m, eventReceivedMsg{eventType: "cron.job.updated", projectID: 7})
				}
				require.Contains(t, stripANSI(m.viewBody()), "Daily summary")
				require.NotContains(t, stripANSI(m.viewBody()), "no longer in the loaded data")
				first := runCmdTree(cmd)
				require.Equal(t, 1, a.calls)
				a.data.jobs[0].Name = "Newest title"
				m, cmd = deliverCronReads(m, first)
				require.Contains(t, stripANSI(m.viewBody()), "New title")
				require.NotContains(t, stripANSI(m.viewBody()), "Newest title")
				require.NotNil(t, cmd, "events during the read request one replacement read")
				m, cmd = deliverCronReads(m, runCmdTree(cmd))
				require.Nil(t, cmd)
				require.Equal(t, 2, a.calls)
				require.Contains(t, stripANSI(m.viewBody()), "Newest title")
				return
			}
			m = deliverCron(m, cmd)
			require.Equal(t, 1, a.calls)
			if tc.name == "disappearing record" {
				require.Contains(t, stripANSI(m.viewBody()), "this job is no longer in the loaded data")
			} else {
				require.Contains(t, stripANSI(m.viewBody()), "New title")
			}
			if strings.HasPrefix(tc.name, "project merged") {
				require.Contains(t, stripANSI(sendRune(m, '4').viewBody()), "New workflow")
				require.Contains(t, stripANSI(sendRune(m, '3').viewBody()), "New run result")
			}
		})
	}
}

func TestCronScopeAndDaemonFence(t *testing.T) {
	for _, connection := range []bool{false, true} {
		m := cronFixture(t)
		stale := cronLoadedMsg(*m.cron.data)
		m = sendKey(m, tea.KeyEnter)
		if connection {
			m.connGen++
		} else {
			m.scopeGen++
			m.scope.projectID = 9
			m.scope.projectName = "other-project"
		}
		m, _ = updateModel(m, tea.FocusMsg{})
		require.Empty(t, m.cron.stack)
		m, _ = updateModel(m, stale)
		require.NotContains(t, stripANSI(m.viewBody()), "Daily summary")
	}
}

func TestCronInputAndGlobals(t *testing.T) {
	for _, detail := range []bool{false, true} {
		m := cronFixture(t)
		if detail {
			m = sendKey(m, tea.KeyEnter)
		}
		h := sendRune(m, '?')
		require.Equal(t, viewCron, h.view)
		require.True(t, h.cron.help)
		if detail {
			require.Contains(t, stripANSI(h.viewBody()), "follow")
		}
		require.Equal(t, h.cron.tab, sendRune(h, '3').cron.tab)
		require.False(t, sendRune(h, '?').cron.help)
		require.Equal(t, viewProjects, sendRune(m, 'P').view)
		q := sendRune(m, 'q')
		require.Equal(t, modalQuitConfirm, q.modal)
	}
}

func TestCronDigitsGoToActiveInput(t *testing.T) {
	for _, name := range []string{"cron filter", "list search", "priority prompt", "federation adopt prompt", "main help view"} {
		t.Run(name, func(t *testing.T) {
			m := cronFixture(t)
			digit := '2'
			switch name {
			case "cron filter":
				m = sendRune(m, '/')
				digit = '3'
			case "list search":
				m = sendRune(m, '1')
				var cmd tea.Cmd
				m, cmd = updateModel(m, keyRune('/'))
				require.NotNil(t, cmd)
				m, _ = updateModel(m, cmd())
			case "priority prompt":
				m = sendRune(m, '1')
				issue := testIssue("abc4")
				m.detail.issue, m.view = &issue, viewDetail
				var cmd tea.Cmd
				m, cmd = updateModel(m, keyRune('!'))
				require.NotNil(t, cmd)
				m, _ = updateModel(m, cmd())
				require.Equal(t, inputPriorityPrompt, m.input.kind)
			case "federation adopt prompt":
				m.view = viewFederation
				m.federation.mode = federationModeAdoptConfirm
			case "main help view":
				m = sendRune(m, '1')
				m = sendRune(m, '?')
				digit = '3'
			}
			want := m.view
			m = sendRune(m, digit)
			require.Equal(t, want, m.view)
			switch name {
			case "cron filter":
				require.Equal(t, 1, m.cron.tab)
				require.Equal(t, "3", m.cron.lists[1].query)
			case "list search":
				require.Contains(t, m.list.filter.Search, "2")
			case "priority prompt":
				require.Equal(t, "2", m.input.fields[0].value())
			case "federation adopt prompt":
				require.Equal(t, "2", m.federation.adoptConfirmInput)
			case "main help view":
				require.Equal(t, viewHelp, m.view)
			}
		})
	}
}

func TestCronDocumentContentAndCursor(t *testing.T) {
	m := cronFixture(t)
	p := m.cron.data
	p.jobs[0].Definition.Action = generated.ActionResponse{Kind: "notify", Recipient: new("reader"), Message: new("Weekly digest\nSecond line")}
	m = sendKey(m, tea.KeyEnter)
	m = withJobHistory(m, p.runs)
	_, _, lines := cronScreen(m)
	document := ""
	for _, l := range lines {
		document += l.text + "\n"
	}
	require.Contains(t, document, `"recipient": "reader"`)
	require.Contains(t, document, "Weekly digest\nSecond line")
	require.Contains(t, document, "Run links · 1 loaded run")
	p.jobs[0].Definition.Action = generated.ActionResponse{
		Kind: "execute", Prompt: new("Summarize all changes\nInclude follow-up tasks."),
	}
	_, _, lines = cronScreen(m)
	document = ""
	for _, line := range lines {
		document += line.text + "\n"
	}
	require.Contains(t, document, "Summarize all changes\nInclude follow-up tasks.")
	m = sendRune(m, '4')
	m = sendKey(m, tea.KeyEnter)
	// Thirty steps with a single link must still let k reach step one.
	for i := range 30 {
		p.workflows[0].Definition.Steps = append(p.workflows[0].Definition.Steps, generated.CronWorkflowStepResponse{Key: fmt.Sprintf("step-%d", i), Kind: "command", Command: new(strings.Repeat("long command ", 12))})
	}
	m = sendRune(m, 'G')
	m.width = 120
	for range 500 {
		m = sendRune(m, 'k')
	}
	require.Equal(t, 0, m.cron.stack[0].cursor)
	require.Contains(t, stripANSI(m.viewBody()), "collect")
	// A refresh can shrink either list or detail; movement starts clamped.
	m = sendRune(m, '2')
	for i := range 2 {
		job := p.jobs[0]
		job.UID = fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5FA%d", i)
		job.ID = int64(i + 2)
		job.DefinitionEventUID = fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5FB%d", i)
		p.jobs = append(p.jobs, job)
	}
	m.cron.lists[1].cursor = 1000
	m = sendRune(m, 'k')
	require.Equal(t, len(p.jobs)-2, m.cron.lists[1].cursor)
	m = sendKey(m, tea.KeyEnter)
	m.cron.stack[0].cursor = 1000
	_, _, lines = cronScreen(m)
	m = sendRune(m, 'k')
	require.Equal(t, len(lines)-2, m.cron.stack[0].cursor)
}

func TestCronPageDownMatchesVisibleRunRowsWithConnectionNotice(t *testing.T) {
	m := cronFixture(t)
	data := *m.cron.data
	runs := make([]generated.CronRun, 100)
	for i := range runs {
		run := data.runs[0]
		run.UID = fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5FAY%03d", i)
		run.ID = int64(i + 1)
		label := fmt.Sprintf("run-%03d", i+1)
		run.Summary.Message = &label
		runs[i] = run
	}
	data.runs = runs
	m.cron.data = &data
	m = sendRune(m, '3')
	m.sseStatus = sseReconnecting
	m.cron.lists[cronRuns].cursor = 15

	visibleRuns := func(m Model) []int {
		rendered := stripANSI(m.viewContent())
		visible := []int{}
		for i := 1; i <= len(runs); i++ {
			if strings.Contains(rendered, fmt.Sprintf("run-%03d", i)) {
				visible = append(visible, i)
			}
		}
		return visible
	}

	firstPage := visibleRuns(m)
	require.Len(t, firstPage, 15)
	require.Equal(t, 11, firstPage[0])
	require.Equal(t, 25, firstPage[len(firstPage)-1])

	m = sendKey(m, tea.KeyPgDown)
	secondPage := visibleRuns(m)
	require.Len(t, secondPage, 15)
	require.Equal(t, firstPage[len(firstPage)-1]+1, secondPage[0], "PageDown must not skip a run when the connection notice uses a row")
}

// Only the read boundary is doubled; assertions exercise Update and rendering.
type cronReadTestAPI struct {
	usage      generated.RunUsage
	usageErr   error
	usageReads []string
	KataAPI
	data  cronData
	calls int
	// archivedAsked records each list request's include_deleted flag.
	archivedAsked []bool
	// pages answers job run reads by job@before_uid; jobReads records them.
	pages     map[string]cronTestPage
	jobReads  []string
	stats     map[string]*generated.CronRunStatsResponseBody
	statsErr  error
	statsUIDs []string
	statsGate chan struct{}
}

func (a *cronReadTestAPI) CronRunUsage(_ context.Context, _ int64, uid string) (generated.RunUsage, error) {
	a.usageReads = append(a.usageReads, uid)
	usage := a.usage
	usage.RunUID, usage.FetchedAt = uid, snapshotFixedNow
	if usage.Sessions == nil {
		usage.Sessions = []generated.RunSession{}
	}
	return usage, a.usageErr
}

// listed mimics the daemon: archived definitions come back only when asked.
func listed[T any](items []T, deletedAt func(T) *time.Time, includeDeleted bool) []T {
	return slices.DeleteFunc(slices.Clone(items), func(item T) bool { return !includeDeleted && deletedAt(item) != nil })
}

func (a *cronReadTestAPI) ListCronJobs(_ context.Context, id int64, includeDeleted bool) (tuiclient.CronJobsRead, error) {
	if id != 7 {
		return tuiclient.CronJobsRead{}, fmt.Errorf("unexpected project %d", id)
	}
	a.calls++
	a.archivedAsked = append(a.archivedAsked, includeDeleted)
	if a.data.jobsErr != nil {
		// Like the real client, a failed read returns no jobs or cutoffs.
		return tuiclient.CronJobsRead{}, a.data.jobsErr
	}
	return tuiclient.CronJobsRead{
		Jobs:      listed(a.data.jobs, func(j generated.CronJob) *time.Time { return j.DeletedAt }, includeDeleted),
		Passovers: a.data.passovers,
		LastRuns:  a.data.lastRuns,
	}, nil
}
func (a *cronReadTestAPI) ListCronWorkflows(_ context.Context, id int64, includeDeleted bool) ([]generated.CronWorkflow, error) {
	if id != 7 {
		return nil, fmt.Errorf("unexpected project %d", id)
	}
	return listed(a.data.workflows, func(w generated.CronWorkflow) *time.Time { return w.DeletedAt }, includeDeleted), a.data.workflowsErr
}
func (a *cronReadTestAPI) ListCronRuns(_ context.Context, id int64) (tuiclient.CronRunPage, error) {
	if id != 7 {
		return tuiclient.CronRunPage{}, fmt.Errorf("unexpected project %d", id)
	}
	return tuiclient.CronRunPage{Runs: slices.Clone(a.data.runs), Filtered: a.data.skippedLeftOut}, a.data.runsErr
}

func (a *cronReadTestAPI) CronRunStats(_ context.Context, id int64, jobUID string) (*generated.CronRunStatsResponseBody, error) {
	if id != 7 {
		return nil, fmt.Errorf("unexpected project %d", id)
	}
	a.statsUIDs = append(a.statsUIDs, jobUID)
	if a.statsGate != nil {
		<-a.statsGate
	}
	if a.statsErr != nil {
		return nil, a.statsErr
	}
	if body, ok := a.stats[jobUID]; ok {
		return body, nil
	}
	return &generated.CronRunStatsResponseBody{}, nil
}

func TestCronReturnToKata(t *testing.T) {
	for _, tc := range []struct {
		name         string
		detail       bool
		width        int
		coveredWidth int
		exit         rune
	}{
		{"list", false, 80, 80, 0},
		{"single-pane detail", true, 80, 80, 0},
		{"split list focus", false, 200, 200, 0},
		{"split detail focus", true, 200, 200, 0},
		{"narrowed split", true, 200, 80, 0},
		{"federation exit", true, 80, 80, 'F'},
		{"daemon exit", true, 80, 80, 'C'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := sendRune(cronFixture(t), '1')
			issue := testIssue("abc4")
			m.detail.issue, m.view = &issue, viewDetail
			m.focus = focusDetail
			m, _ = updateModel(m, tea.WindowSizeMsg{Width: tc.width, Height: 40})
			if !tc.detail {
				m, _ = updateModel(m, popDetailMsg{})
			}
			want := m.view
			m = sendRune(m, '2')
			m, _ = updateModel(m, tea.WindowSizeMsg{Width: tc.coveredWidth, Height: 24})
			if tc.exit != 0 {
				m = sendRune(m, tc.exit)
				m = sendKey(m, tea.KeyEsc)
			}
			m = sendRune(m, '1')
			require.Equal(t, want, m.view)
			require.Equal(t, map[bool]focusPane{false: focusList, true: focusDetail}[tc.detail], m.focus)
			m = sendRune(m, 'c')
			require.Equal(t, map[bool]inputKind{false: inputNone, true: inputCommentForm}[tc.detail], m.input.kind)
		})
	}
}

func TestCronAllProjects(t *testing.T) {
	m := newTestModel()
	m.width, m.height = 80, 24
	m.scope.allProjects = true
	a := &cronReadTestAPI{}
	m.api = a
	m, cmd := updateModel(m, keyRune('2'))
	require.Nil(t, cmd)
	require.Equal(t, viewProjects, sendRune(m, 'P').view)
}

func TestCronIndependentFailuresAndRetainedRows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tab      rune
		jobsFail bool
	}{
		{"workflow jobs", '4', true},
		{"workflow runs", '4', false},
		{"job runs", '2', false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := cronFixture(t)
			a := &cronReadTestAPI{data: *m.cron.data}
			if tc.jobsFail {
				a.data.jobs = nil
				a.data.jobsErr = errors.New("jobs read failed")
			} else {
				a.data.runs = nil
				a.data.runsErr = errors.New("runs read failed")
			}
			m.api, m.cron.data = a, nil
			m, cmd := updateModel(m, keyRune('r'))
			m, _ = updateModel(m, cmd())
			m = sendRune(m, tc.tab)
			if tc.jobsFail {
				require.Contains(t, stripANSI(m.viewBody()), "unknown")
				require.NotContains(t, stripANSI(m.viewBody()), "0 jobs")
			}
			if tc.tab == '2' {
				a.pages = map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{historyRun("job-run", "succeeded", "Job history success", time.Hour)}}}
				var historyCmd tea.Cmd
				m, historyCmd = pressEnter(m)
				require.NotNil(t, historyCmd)
				m = deliverCron(m, historyCmd)
				require.Equal(t, []string{historyJob + "@"}, a.jobReads)
			} else {
				m = sendKey(m, tea.KeyEnter)
			}
			_, _, lines := cronScreen(m)
			var document string
			for _, line := range lines {
				document += line.text + "\n"
			}
			switch {
			case tc.jobsFail:
				require.Contains(t, document, "Used by · unavailable")
				require.NotContains(t, document, "Used by (0)")
			case tc.tab == '2':
				// A job reads its own runs, so the project sample's failure does not apply.
				require.Contains(t, strings.Join(strings.Fields(document), " "), "Job history success")
				require.NotContains(t, document, "Loaded runs · unavailable")
			default:
				require.Contains(t, document, "Loaded runs · unavailable")
				require.NotContains(t, document, "no loaded runs")
			}
		})
	}
	m := cronFixture(t)
	a := &cronReadTestAPI{data: *m.cron.data}
	a.data.jobs = nil
	a.data.jobsErr = errors.New(strings.Repeat("permission denied ", 20))
	m.api = a
	m.cron.data = nil
	m, cmd := updateModel(m, keyRune('r'))
	m, _ = updateModel(m, cmd())
	for line := range strings.SplitSeq(stripANSI(m.viewBody()), "\n") {
		require.LessOrEqual(t, ansi.StringWidth(line), 80)
	}
	m = sendRune(m, '4')
	require.Contains(t, stripANSI(m.viewBody()), "Summary flow")
	m = sendRune(m, '3')
	require.Contains(t, stripANSI(m.viewBody()), "Report ready")
	m = sendKey(m, tea.KeyEnter)
	_, _, lines := cronScreen(m)
	var document string
	for _, line := range lines {
		document += line.text + "\n"
	}
	require.Contains(t, document, "unavailable")
	require.NotContains(t, document, "no longer defined")
	m = cronFixture(t)
	a = &cronReadTestAPI{data: *m.cron.data}
	a.data.jobsErr = errors.New("refresh failed")
	a.data.jobs = nil
	m.api = a
	m, cmd = updateModel(m, keyRune('r'))
	m, _ = updateModel(m, cmd())
	require.Contains(t, stripANSI(m.viewBody()), "Daily")
	require.Contains(t, stripANSI(m.viewBody()), "refresh failed")
	m = sendRune(m, '4')
	require.Contains(t, stripANSI(m.viewBody()), "unknown")
	require.NotContains(t, stripANSI(m.viewBody()), "1 job")
}

func TestCronJobLatestOutsideRunsPage(t *testing.T) {
	m := cronFixture(t)
	api := &cronReadTestAPI{data: *m.cron.data}
	api.data.runs = nil
	api.data.lastRuns = map[string]generated.CronRun{historyJob: historyRun("01", "failed", "", time.Hour)}
	m.api = api
	m = deliverCron(m, m.fetchCron())
	_, _, lines := cronScreen(m)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0].text, "failed")
	require.NotContains(t, lines[0].text, "—")

	m = sendRune(m, 's')
	api.data.jobsErr = errors.New("jobs read failed")
	m = deliverCron(m, m.fetchCron())
	require.ErrorIs(t, m.cron.data.jobsErr, api.data.jobsErr)
	require.Contains(t, stripANSI(m.viewBody()), "1 job · status failed")
	_, _, lines = cronScreen(m)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0].text, "failed")
	require.NotContains(t, lines[0].text, "—")
}

func TestCronJobSkippedLatest(t *testing.T) {
	m := cronFixture(t)
	m.cron.data.lastRuns = map[string]generated.CronRun{historyJob: historyRun("03", "skipped", "", time.Hour)}
	// Runs are fetched after Jobs, so the page can already include a newer run.
	m.cron.data.runs = []generated.CronRun{
		historyRun("01", "succeeded", "", time.Minute),
		historyRun("09", "failed", "", 2*time.Hour),
	}
	_, _, lines := cronScreen(m)
	require.Len(t, lines, 1)
	require.True(t, strings.HasSuffix(strings.TrimSpace(lines[0].text), "skipped·failed"))
	_, _, failed := cronScreen(sendRune(m, 's'))
	require.Empty(t, failed)

	m.cron.data.runs[1].Status = "running"
	m.cron.data.runs[1].Staleness = &generated.RunStaleness{Stale: true}
	_, _, lines = cronScreen(m)
	require.Contains(t, lines[0].text, "skipped·run·stale")
	// Equal timestamps use the UID as the daemon's tie-breaker.
	m.cron.data.runs = []generated.CronRun{
		historyRun("04", "failed", "", time.Hour),
		historyRun("02", "cancelled", "", time.Hour),
	}
	_, _, lines = cronScreen(m)
	require.Contains(t, lines[0].text, "skipped·cancelled")
	m.cron.data.runs = m.cron.data.runs[:1]
	_, _, lines = cronScreen(m)
	require.True(t, strings.HasSuffix(strings.TrimSpace(lines[0].text), "skipped"))
}

func TestCronJobStatusCycle(t *testing.T) {
	m := cronFixture(t)
	p := m.cron.data
	p.lastRuns = map[string]generated.CronRun{}
	statuses := []string{"failed", "running", "succeeded", "cancelled", "unknown", "skipped", "never_ran"}
	job := p.jobs[0]
	p.jobs = nil
	for _, status := range statuses {
		job.UID = "job-" + status
		p.jobs = append(p.jobs, job)
		if status != "never_ran" {
			run := generated.CronRun{UID: "01", JobUID: new(job.UID), Status: status}
			if status == "running" {
				run.Staleness = &generated.RunStaleness{Stale: true}
			}
			p.lastRuns[job.UID] = run
		}
	}
	m = sendRune(m, 'j')
	for _, status := range statuses {
		m = sendRune(m, 's')
		title, _, lines := cronScreen(m)
		require.Equal(t, "1 job · status "+status, title)
		require.Zero(t, m.cron.lists[cronJobs].cursor)
		require.Len(t, lines, 1)
		require.Equal(t, "job-"+status, lines[0].target.uid)
		if status == "running" {
			require.Contains(t, lines[0].text, "running · stale")
		}
		if status == "never_ran" {
			require.Contains(t, lines[0].text, "never ran")
		}
	}
	title, _, lines := cronScreen(sendRune(m, 's'))
	require.Equal(t, "7 jobs", title)
	require.Len(t, lines, len(statuses))
}

func TestCronJobStatusWithSearchAndArchive(t *testing.T) {
	m, api := archiveFixture(t)
	api.data.lastRuns = map[string]generated.CronRun{
		archivedJobUID: {Status: "failed"},
	}
	other := api.data.jobs[0]
	other.UID, other.Name = "another", "Another digest"
	api.data.jobs = append(api.data.jobs, other)
	m = showArchived(t, m)
	m = sendRune(m, 's')
	m = sendRune(m, '/')
	for _, r := range "digest" {
		m = sendRune(m, r)
	}
	m = sendKey(m, tea.KeyEnter)
	title, _, lines := cronScreen(m)
	require.Equal(t, "1 job · status failed", title)
	require.Len(t, lines, 1)
	require.Equal(t, archivedJobUID, lines[0].target.uid)
	m = sendRune(m, 's')
	require.Contains(t, stripANSI(m.viewBody()), `no jobs with status running match "digest"`)
	m = sendKey(m, tea.KeyEsc)
	require.Empty(t, m.cron.jobStatus)
	require.Empty(t, m.cron.lists[cronJobs].query)
	require.Equal(t, viewCron, m.view)
}

func TestCronJobFilterReset(t *testing.T) {
	t.Run("switch tabs", func(t *testing.T) {
		m := cronFixture(t)
		m.cron.data.lastRuns = map[string]generated.CronRun{}
		m = sendRune(m, 's')
		m = sendRune(m, '3')
		m = sendRune(m, '/')
		m = sendRune(m, 'x')
		m = sendKey(m, tea.KeyEnter)
		m = sendKey(m, tea.KeyEsc)
		require.Equal(t, "failed", m.cron.jobStatus)
		m = sendRune(m, '2')
		m = sendKey(m, tea.KeyEsc)
		require.Empty(t, m.cron.jobStatus)
		require.Equal(t, viewCron, m.view)
	})
	t.Run("hidden status", func(t *testing.T) {
		m := cronFixture(t)
		m.cron.data.lastRuns = map[string]generated.CronRun{}
		m = sendRune(m, 's')
		m = sendRune(m, '/')
		m = sendRune(m, 'x')
		m = sendKey(m, tea.KeyEsc)
		require.Equal(t, "failed", m.cron.jobStatus)
		require.Empty(t, m.cron.lists[cronJobs].query)
		// A hidden status filter must not consume Esc on an older daemon.
		m.cron.data.lastRuns = nil
		m = sendKey(m, tea.KeyEsc)
		require.NotEqual(t, viewCron, m.view)
	})
}

func TestCronJobStatusAvailability(t *testing.T) {
	m := cronFixture(t)
	require.Contains(t, stripANSI(m.viewBody()), "Last loaded run")
	require.Contains(t, stripANSI(m.viewBody()), "succeeded")
	statusHint := regexp.MustCompile(`(?:^|[[:space:]│])s +status(?:[[:space:]│]|$)`)
	check := func(m Model, enabled bool) {
		t.Helper()
		require.Equal(t, enabled, statusHint.MatchString(stripANSI(m.viewBody())))
		help := sendRune(m, '?')
		require.Equal(t, enabled, strings.Contains(strings.Join(strings.Fields(stripANSI(help.viewBody())), " "), "s status"))
		require.Equal(t, enabled, sendRune(m, 's').cron.jobStatus == "failed")
	}
	check(m, false)
	m.cron.data.lastRuns = map[string]generated.CronRun{}
	check(m, true)
	check(sendRune(m, '3'), false)
	check(sendRune(m, '4'), false)
	check(sendKey(m, tea.KeyEnter), false)
	m.scope.allProjects = true
	check(m, false)
}

func TestCronFilterAndTabState(t *testing.T) {
	for _, tab := range []rune{'2', '3', '4'} {
		t.Run(string(tab), func(t *testing.T) {
			m := cronFixture(t)
			m.cron.data.jobs[0].Name = strings.Repeat("long job name ", 12) + "job-suffix"
			m.cron.data.runs[0].Summary.Message = new(strings.Repeat("long summary ", 12) + "run-suffix")
			m.cron.data.workflows[0].Name = strings.Repeat("long workflow name ", 12) + "workflow-suffix"
			m = sendRune(m, tab)
			m = sendRune(m, '/')
			query := map[rune]string{'2': "job-suffix", '3': "run-suffix", '4': "workflow-suffix"}[tab]
			typed := m
			for _, r := range query {
				typed = sendRune(typed, r)
			}
			m, _ = updateModel(m, tea.PasteMsg{Content: query})
			require.Equal(t, stripANSI(typed.viewBody()), stripANSI(m.viewBody()))
			m = sendKey(m, tea.KeyEnter)
			_, _, lines := cronScreen(m)
			require.Len(t, lines, 1)
			m = sendKey(m, tea.KeyEnter)
			require.Len(t, m.cron.stack, 1)
		})
	}
	m := cronFixture(t)
	m = sendRune(m, '/')
	for _, r := range "daily" {
		m = sendRune(m, r)
	}
	m = sendKey(m, tea.KeyEnter)
	m = sendRune(m, '4')
	m = sendRune(m, '2')
	require.Contains(t, stripANSI(m.viewBody()), "/daily")
	m = sendKey(m, tea.KeyEsc)
	require.NotContains(t, stripANSI(m.viewBody()), "/daily")
	m = sendKey(m, tea.KeyEsc)
	require.Equal(t, viewList, m.view)
	m = sendRune(m, '2')
	m = sendRune(m, '/')
	_, cmd := updateModel(m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	require.IsType(t, tea.QuitMsg{}, cmd())
}

func TestSnapshot_Cron(t *testing.T) {
	defer snapshotInit(t)()
	for _, name := range []string{"jobs", "jobs-paused", "jobs-filter", "jobs-unavailable", "runs", "workflows", "job-detail", "run-detail", "run-detail-agentsview", "workflow-detail", "help", "all-projects"} {
		t.Run(name, func(t *testing.T) {
			m := cronFixture(t)
			switch name {
			case "jobs-paused":
				m.cron.data.jobs[0].Definition.Enabled = false
			case "jobs-filter":
				m = sendRune(m, '/')
				m, _ = updateModel(m, tea.PasteMsg{Content: "daily"})
			case "jobs-unavailable":
				m.cron.data.jobs = nil
				m.cron.data.jobsErr = errors.New("no cron permission (403)")
			case "runs":
				m = sendRune(m, '3')
			case "workflows":
				m = sendRune(m, '4')
			case "job-detail":
				m = sendKey(m, tea.KeyEnter)
				m = withJobHistory(m, m.cron.data.runs)
				m, _ = updateModel(m, cronStatsMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cronTopHistory().statsSeq, body: cronStatsFixture(42)})
			case "run-detail":
				m = sendRune(m, '3')
				m = sendKey(m, tea.KeyEnter)
			case "run-detail-agentsview":
				m.height = 30
				m.cron.data.project.AgentsView = true
				m.cron.data.runs[0].IssueUID, m.cron.data.runs[0].IssueShortID = new(transcriptIssueUID), new("a1b2")
				m = sendRune(m, '3')
				m = sendKey(m, tea.KeyEnter)
				// Render loaded data directly; reads are covered in cron_transcript_test.go.
				m.cron.usage.loading, m.cron.usage.result = false, &generated.RunUsage{State: generated.RunUsageStateNoSessions}
				m.cron.stack[0].transcript = &cronTranscript{issueUID: transcriptIssueUID, url: transcriptURL}
				m.cron.stack[0].comment = &cronRunComment{issueUID: transcriptIssueUID, loaded: true}
			case "workflow-detail":
				m = sendRune(m, '4')
				m = sendKey(m, tea.KeyEnter)
			case "help":
				m.cron.data.project.Controls = []string{"job_pause", "run_request", "cancel_request"}
				m = sendRune(m, '?')
			case "all-projects":
				m.scope.allProjects = true
			}
			assertGolden(t, "cron-"+name, m.viewBody())
		})
	}
}

func TestSnapshot_CronJobStatsWidths(t *testing.T) {
	defer snapshotInit(t)()
	truncated := cronStatsFixture(10000)
	truncated.Truncated, truncated.Window.Since = true, snapshotFixedNow.AddDate(0, 0, -7)
	for _, tc := range []struct {
		name   string
		body   *generated.CronRunStatsResponseBody
		err    error
		widths []int
	}{
		{"loaded", cronStatsFixture(42), nil, []int{80}},
		{"truncated", truncated, nil, []int{40, 80}},
		{"unavailable", nil, errors.New("Get http://daemon.example:7777/api/v1/projects/7/cron/runs/stats: connection refused"), []int{80}},
		{"unsupported", nil, tuiclient.APIVersionError{Requirement: "run statistics require daemon API " + kataapi.CronRunStatsAPIVersion + " or newer"}, []int{80}},
	} {
		// Pin visual goldens for each state at 80 cols plus narrow wrap at 40 cols,
		// and verify line width bounds programmatically across all narrow/wide sizes.
		for _, width := range []int{12, 24, 40, 80, 120} {
			t.Run(fmt.Sprintf("%s-%d", tc.name, width), func(t *testing.T) {
				m := cronFixture(t)
				m.width, m.height = width+2, 40
				m = sendKey(m, tea.KeyEnter)
				m = withJobHistory(m, m.cron.data.runs)
				m, _ = updateModel(m, cronStatsMsg{conn: m.connGen, scope: m.scopeGen, seq: m.cronTopHistory().statsSeq, body: tc.body, err: tc.err})
				body := m.viewBody()
				for line := range strings.SplitSeq(stripANSI(body), "\n") {
					require.LessOrEqual(t, ansi.StringWidth(line), m.width)
				}
				if slices.Contains(tc.widths, width) {
					assertGolden(t, fmt.Sprintf("cron-job-stats-%s-%d", tc.name, width), body)
				}
			})
		}
	}
}

// The TUI displays the daemon's reported staleness verdict and deadline;
// older daemons omit staleness and leave running runs unmarked.
func TestCronStaleRunRendering(t *testing.T) {
	defer snapshotInit(t)()
	m := cronFixture(t)
	r := &m.cron.data.runs[0]
	r.Status, r.EndedAt = "running", nil
	m = sendRune(m, '3')
	require.NotContains(t, m.viewBody(), "· stale", "unevaluated runs stay unmarked")
	deadline := snapshotFixedNow.Add(time.Minute)
	raw := fmt.Sprintf(`{"staleness":{"stale":false,"stale_at":%q,"basis":"default"}}`, deadline.Format(time.RFC3339))
	require.NoError(t, json.Unmarshal([]byte(raw), r))
	require.NotContains(t, m.viewBody(), "· stale", "non-stale server verdict stays unmarked")
	r.Staleness.Stale = true
	for _, tab := range []rune{'2', '4'} {
		view := sendRune(m, tab)
		require.Contains(t, view.viewBody(), "running · stale", "last loaded run uses the same verdict")
		if tab == '2' {
			// A job's detail reads that job's own runs.
			view.api = &cronReadTestAPI{KataAPI: &inboxTestAPI{}, data: *view.cron.data, pages: map[string]cronTestPage{historyJob + "@": {runs: []generated.CronRun{*r}}}}
			var cmd tea.Cmd
			view, cmd = updateModel(view, tea.KeyPressMsg{Code: tea.KeyEnter})
			view = deliverCron(view, cmd)
		} else {
			view = sendKey(view, tea.KeyEnter)
		}
		_, _, lines := cronScreen(view)
		var history strings.Builder
		for _, line := range lines {
			history.WriteString(line.text)
		}
		require.Contains(t, history.String(), "running · stale", "definition history uses the same verdict below the fold")
	}
	assertGolden(t, "cron-stale-runs", m.viewBody())
	m = sendKey(m, tea.KeyEnter)
	assertGolden(t, "cron-stale-run-detail", m.viewBody())
}

func TestCronRefreshKeepsSelectedRecord(t *testing.T) {
	for _, tab := range []rune{'2', '3', '4'} {
		t.Run(string(tab), func(t *testing.T) {
			m := cronFixture(t)
			data := *m.cron.data
			job, run, workflow := data.jobs[0], data.runs[0], data.workflows[0]
			job.UID, run.UID, workflow.UID = "01ARZ3NDEKTSV4RRFFQ69G5FAA", "01ARZ3NDEKTSV4RRFFQ69G5FAA", "01ARZ3NDEKTSV4RRFFQ69G5FAA"
			job.ID, run.ID, workflow.ID = 3, 2, 4
			job.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FBC"
			run.DefinitionEventUID = new("01ARZ3NDEKTSV4RRFFQ69G5FBD")
			workflow.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FBE"
			job.Name, workflow.Name = "Selected job", "Selected workflow"
			data.jobs = append(data.jobs, job)
			data.runs = append(data.runs, run)
			data.workflows = append(data.workflows, workflow)
			m, _ = updateModel(m, cronLoadedMsg(data))
			m = sendRune(m, tab)
			m = sendRune(m, 'j')
			job.UID, run.UID, workflow.UID = "01ARZ3NDEKTSV4RRFFQ69G5FAB", "01ARZ3NDEKTSV4RRFFQ69G5FAB", "01ARZ3NDEKTSV4RRFFQ69G5FAB"
			job.ID, run.ID, workflow.ID = 5, 3, 6
			job.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FBF"
			run.DefinitionEventUID = new("01ARZ3NDEKTSV4RRFFQ69G5FBG")
			workflow.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FBH"
			data.jobs = append([]generated.CronJob{job}, data.jobs...)
			data.runs = append([]generated.CronRun{run}, data.runs...)
			data.workflows = append([]generated.CronWorkflow{workflow}, data.workflows...)
			m.api = &cronReadTestAPI{data: data}
			m, refresh := updateModel(m, keyRune('r'))
			require.NotNil(t, refresh)
			m, _ = updateModel(m, refresh())
			m = sendKey(m, tea.KeyEnter)
			require.Len(t, m.cron.stack, 1)
			require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAA", m.cron.stack[0].ref.uid)
		})
	}
}

func TestCronNoticesFitTerminal(t *testing.T) {
	for _, screen := range []string{"jobs", "detail", "all-projects"} {
		t.Run(screen, func(t *testing.T) {
			m := cronFixture(t)
			switch screen {
			case "detail":
				m = sendKey(m, tea.KeyEnter)
			case "all-projects":
				m.scope.allProjects = true
			}
			m.api = &inboxTestAPI{}
			m, lookup := updateModel(m, keyRune('I'))
			require.NotNil(t, lookup)
			m, _ = updateModel(m, lookup())
			rows := strings.Split(stripANSI(m.viewContent()), "\n")
			require.Contains(t, strings.Join(rows[:min(len(rows), m.height)], "\n"), "No Inbox project designated")
		})
	}
}

func TestCronPersistentSearch(t *testing.T) {
	for _, tab := range []rune{'2', '3', '4'} {
		for _, state := range []string{"idle", "empty", "loading", "unavailable"} {
			m := sendRune(cronFixture(t), tab)
			m.opts.Mouse = true
			switch state {
			case "empty":
				m = m.cronFilter("absent-query")
			case "loading":
				m.cron.out = true
			case "unavailable":
				m.cron.data = &cronData{jobsErr: errors.New("offline"), runsErr: errors.New("offline"), workflowsErr: errors.New("offline")}
			}
			line := strings.Split(ansi.Strip(renderCron(m)), "\n")[1]
			want := "/ search"
			if state == "empty" {
				want = "/absent-query"
			}
			require.True(t, strings.HasPrefix(strings.TrimSpace(line), want), "%c %s: %s", tab, state, line)
		}
		for _, prefix := range []string{strings.Repeat("a", 90), strings.Repeat("界", 45)} {
			m := sendRune(cronFixture(t), tab)
			m.opts.Mouse = true
			m = sendRune(m, '/')
			m, _ = updateModel(m, tea.PasteMsg{Content: prefix + "TAIL"})
			m = sendRune(m, 'Z')
			line := strings.Split(ansi.Strip(renderCron(m)), "\n")[1]
			require.Contains(t, line, "TAILZ▏", "tab %c must show the edited tail and caret", tab)
			require.LessOrEqual(t, ansi.StringWidth(line), 80)
		}
	}
}

func TestCronSearchClickGuards(t *testing.T) {
	for _, tab := range []rune{'2', '3', '4'} {
		m := sendRune(cronFixture(t), tab)
		m.opts.Mouse = true
		m, _ = updateModel(m, mouseLeftClick(4, 1))
		require.True(t, m.cron.filtering, "tab %c", tab)
	}

	for _, state := range []string{"help", "detail", "projects"} {
		m := cronFixture(t)
		m.opts.Mouse = true
		switch state {
		case "help":
			m.cron.help = true
		case "detail":
			m = sendKey(m, tea.KeyEnter)
		case "projects":
			m.scope = scope{allProjects: true}
		}
		m, _ = updateModel(m, mouseLeftClick(4, 1))
		require.False(t, m.cron.filtering, state)
	}
}

// A run of a deleted job or workflow names it in the detail the way the list
// does, notes that the definition is gone, and displays the actor name.
func TestCronRunDetailNamesDeletedDefinitionsAndDisplaysActor(t *testing.T) {
	m := cronFixture(t)
	p := m.cron.data
	p.jobs, p.workflows = nil, nil
	p.runs[0].Actor = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	m = sendRune(m, '3')
	m = sendKey(m, tea.KeyEnter)
	body := m.viewBody()
	require.Contains(t, body, "Actor:      Ana")
	require.NotContains(t, body, "member:")
	require.Contains(t, body, "Job: Daily summary · no longer defined")
	require.Contains(t, body, "Workflow: Summary flow · no longer defined")
	require.NotContains(t, body, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
}

func (a *cronReadTestAPI) ReadCronProjectState(_ context.Context, id int64) (tuiclient.CronProjectState, error) {
	if id != 7 {
		return tuiclient.CronProjectState{}, fmt.Errorf("unexpected project %d", id)
	}
	return a.data.project, a.data.projectErr
}

func (a *cronReadTestAPI) ListCronRequests(context.Context, int64) ([]db.CronRequest, error) {
	return a.data.requests, a.data.requestsErr
}

func TestCronRunDetailSessions(t *testing.T) {
	m := cronFixture(t)
	summary := &m.cron.data.runs[0].Summary
	summary.Sessions = []generated.SessionResponse{{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001", Step: new("main")}}
	summary.SessionsIncomplete = new(true)
	_, _, lines := cronDetail(m, cronRef{cronRuns, m.cron.data.runs[0].UID})
	var out []string
	for _, line := range lines {
		out = append(out, line.text)
	}
	require.Contains(t, out, "Sessions:   claude 00000000 · main")
	require.Contains(t, out, "            incomplete")
}
