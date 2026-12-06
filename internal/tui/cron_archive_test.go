package tui

import (
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
)

const (
	archiveJobUID      = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	archiveJobEvent    = "01ARZ3NDEKTSV4RRFFQ69G5FB2"
	archiveWorkflowUID = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	archiveWorkflowEvt = "01ARZ3NDEKTSV4RRFFQ69G5FB3"
	archivedJobUID     = "01ARZ3NDEKTSV4RRFFQ69G5FA1"
	archivedFlowUID    = "01ARZ3NDEKTSV4RRFFQ69G5FA2"
)

// archiveFixture is a daemon holding one live and one archived job and
// workflow. The screen has loaded only the live ones, as a daemon answers
// when include_deleted is not asked.
func archiveFixture(t *testing.T) (Model, *cronWriteTestAPI) {
	t.Helper()
	m, api := cronWriteFixture(t)
	archivedAt := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	job := api.data.jobs[0]
	job.UID, job.Name, job.DefinitionEventUID, job.DeletedAt = archivedJobUID, "Old digest", "01ARZ3NDEKTSV4RRFFQ69G5FC1", &archivedAt
	flow := api.data.workflows[0]
	flow.UID, flow.Name, flow.DefinitionEventUID, flow.DeletedAt = archivedFlowUID, "Old flow", "01ARZ3NDEKTSV4RRFFQ69G5FC2", &archivedAt
	api.data.jobs = append(api.data.jobs, job)
	api.data.workflows = append(api.data.workflows, flow)
	return m, api
}

// showArchived presses a and delivers the refetch it triggers.
func showArchived(t *testing.T, m Model) Model {
	t.Helper()
	m, cmd := updateModel(m, keyRune('a'))
	require.NotNil(t, cmd, "toggling refetches the lists")
	m, _ = updateModel(m, cmd())
	return m
}

func TestCronArchiveAsksThenWritesSelectedRevision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tab      rune
		detail   bool
		want     CronArchiveChange
		notice   string
		dialogue string
	}{
		{"job list", '2', false, CronArchiveChange{UID: archiveJobUID, ExpectedEventUID: archiveJobEvent, Actor: "alice"}, "Archived Daily summary", "Archive Daily summary?"},
		{"job page", '2', true, CronArchiveChange{UID: archiveJobUID, ExpectedEventUID: archiveJobEvent, Actor: "alice"}, "Archived Daily summary", "Archive Daily summary?"},
		{"workflow list", '4', false, CronArchiveChange{UID: archiveWorkflowUID, ExpectedEventUID: archiveWorkflowEvt, Actor: "alice", Workflow: true}, "Archived Summary flow", "Archive Summary flow?"},
		{"workflow page", '4', true, CronArchiveChange{UID: archiveWorkflowUID, ExpectedEventUID: archiveWorkflowEvt, Actor: "alice", Workflow: true}, "Archived Summary flow", "Archive Summary flow?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			m = sendRune(m, tc.tab)
			if tc.detail {
				m = sendKey(m, tea.KeyEnter)
			}
			m, cmd := press(m, keyRune('x'))
			require.Nil(t, cmd)
			require.Equal(t, modalCronAction, m.modal)
			require.Contains(t, stripANSI(m.View().Content), tc.dialogue)
			require.Empty(t, api.archives, "x only asks")
			m, write := m.routeModalKey(keyRune('y'))
			m, _ = deliverEnabled(t, m, write)
			require.Equal(t, []CronArchiveChange{tc.want}, api.archives)
			require.Equal(t, tc.notice, m.toast.text)
			require.Nil(t, m.cron.action)
		})
	}
}

func TestCronArchiveDeclined(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{keyRune('n'), {Code: tea.KeyEsc}} {
		m, api := archiveFixture(t)
		m, _ = press(m, keyRune('x'))
		m, cmd := m.routeModalKey(key)
		require.Nil(t, cmd)
		require.Equal(t, modalNone, m.modal)
		require.Nil(t, m.cron.action)
		require.Empty(t, api.archives)
	}
}

func TestCronArchiveRestoresArchivedRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		tab  rune
		want CronArchiveChange
		verb string
	}{
		{"job", '2', CronArchiveChange{UID: archivedJobUID, ExpectedEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FC1", Actor: "alice", Restore: true}, "Restored Old digest"},
		{"workflow", '4', CronArchiveChange{UID: archivedFlowUID, ExpectedEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FC2", Actor: "alice", Workflow: true, Restore: true}, "Restored Old flow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			m = sendRune(m, tc.tab)
			m = showArchived(t, m)
			m = sendRune(m, 'j')
			m, _ = press(m, keyRune('x'))
			require.Equal(t, modalCronAction, m.modal)
			require.Contains(t, stripANSI(m.View().Content), "Restore "+strings.TrimPrefix(tc.verb, "Restored ")+"?")
			m, write := m.routeModalKey(keyRune('y'))
			m, _ = deliverEnabled(t, m, write)
			require.Equal(t, []CronArchiveChange{tc.want}, api.archives)
			require.Equal(t, tc.verb, m.toast.text)
		})
	}
}

// A definition that changed after the dialog opened is never written over: the
// confirmation notices a new revision, a selection that moved, or a stale
// connection before sending.
func TestCronArchiveFences(t *testing.T) {
	for _, fence := range []string{"revision", "selection", "scope", "connection", "read-only"} {
		t.Run(fence, func(t *testing.T) {
			m, api := archiveFixture(t)
			m, _ = press(m, keyRune('x'))
			switch fence {
			case "revision":
				m.cron.data.jobs[0].DefinitionEventUID = cronTestIssue
			case "selection":
				m.cron.data.jobs[0].UID = cronTestIssue
			case "scope":
				m.scopeGen++
			case "connection":
				m.connGen++
			case "read-only":
				m.issueScoped = true
				m.scopedWritable = false
			}
			_, write := m.routeModalKey(keyRune('y'))
			require.Nil(t, write)
			require.Empty(t, api.archives)
		})
	}
}

// A change event for the selected definition that arrives while the dialog is
// open is latched, so y reports it instead of archiving a revision the user
// has not seen.
func TestCronArchiveInvalidatedByDefinitionEvent(t *testing.T) {
	for _, tc := range []struct {
		name, tab, event, uid string
		stale                 bool
	}{
		{"job changed", "2", "cron.job.updated", archiveJobUID, true},
		{"workflow changed", "4", "cron.workflow.updated", archiveWorkflowUID, true},
		{"other job changed", "2", "cron.job.updated", archivedJobUID, false},
		{"other workflow changed", "4", "cron.workflow.updated", archivedFlowUID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			m = sendRune(m, rune(tc.tab[0]))
			m, _ = press(m, keyRune('x'))
			m = m.invalidateCronAction(eventReceivedMsg{eventType: tc.event, cronPayload: []byte(`{"uid":"` + tc.uid + `"}`)})
			m, write := m.routeModalKey(keyRune('y'))
			if !tc.stale {
				_, _ = deliverEnabled(t, m, write)
				require.Len(t, api.archives, 1)
				return
			}
			require.NotNil(t, write, "only the toast expiry")
			require.Empty(t, api.archives)
			require.Equal(t, "Definition changed; press x after refresh", m.toast.text)
		})
	}
}

// The daemon refuses a stale revision with its conflict: nothing changed, the
// reason is shown, and the screen reloads.
func TestCronArchiveConflict(t *testing.T) {
	m, api := archiveFixture(t)
	api.archiveErr = &APIError{Status: http.StatusConflict, Code: "cron_conflict", Message: "The job changed; refresh before retrying"}
	m, _ = press(m, keyRune('x'))
	events := m.cron.events
	m, write := m.routeModalKey(keyRune('y'))
	m, _ = deliverEnabled(t, m, write)
	require.Equal(t, "Could not archive the job: cron_conflict: The job changed; refresh before retrying", m.toast.text)
	require.Equal(t, toastError, m.toast.level)
	require.Greater(t, m.cron.events, events, "the lists reload")
	require.Nil(t, m.cron.action)
}

func TestCronArchiveToggleRequestsArchivedAndMarksRows(t *testing.T) {
	m, api := archiveFixture(t)
	require.NotContains(t, stripANSI(m.viewBody()), "Old digest")

	m = showArchived(t, m)
	require.Equal(t, true, api.archivedAsked[len(api.archivedAsked)-1], "include_deleted is asked")
	jobs := stripANSI(m.viewBody())
	require.Contains(t, jobs, "Old digest")
	require.Regexp(t, `Old digest\s+archived`, jobs)
	require.Regexp(t, `Daily summary\s+enabled`, jobs)
	require.Contains(t, stripANSI(m.sendRuneView('4')), "(archived) Old flow")

	m = showArchived(t, m)
	require.Equal(t, false, api.archivedAsked[len(api.archivedAsked)-1])
	require.NotContains(t, stripANSI(m.viewBody()), "Old digest")
	require.NotContains(t, stripANSI(m.sendRuneView('4')), "Old flow")
}

func (m Model) sendRuneView(r rune) string { return sendRune(m, r).viewBody() }

// Archived definitions are not live: they do not count as users of a workflow,
// and a job form never offers an archived workflow.
func TestCronArchivedDefinitionsAreNotLive(t *testing.T) {
	m, api := archiveFixture(t)
	api.data.jobs[1].Definition.Action = api.data.jobs[0].Definition.Action
	m = sendRune(m, '4')
	m = showArchived(t, m)
	require.Equal(t, "1 job", cronWorkflowUsage(*m.cron.data, archiveWorkflowUID), "the archived job does not use it")
	var offered []string
	for _, choice := range m.cronWorkflowChoices() {
		offered = append(offered, choice.label)
	}
	require.Equal(t, []string{"Summary flow"}, offered)
}

func TestCronArchivedJobIsNotPausedOrRun(t *testing.T) {
	m, api := archiveFixture(t)
	m.cron.data.project.controls = []string{"job_pause", "run_request"}
	m = showArchived(t, m)
	m = sendRune(m, 'j')
	m, cmd := press(m, keyRune('p'))
	require.Nil(t, cmd)
	m, cmd = press(m, keyRune('R'))
	require.Nil(t, cmd)
	require.Equal(t, modalNone, m.modal)
	require.Empty(t, api.archives)
}

func TestCronEditRefusalPointsAtRestoreKey(t *testing.T) {
	m, api := archiveFixture(t)
	archived := api.data.jobs[1]
	api.shown.UID, api.shown.Name, api.shown.DeletedAt = archived.UID, archived.Name, archived.DeletedAt
	api.workflowShown.UID, api.workflowShown.Name, api.workflowShown.DeletedAt = archivedFlowUID, "Old flow", archived.DeletedAt
	for _, tc := range []struct {
		tab  rune
		want string
	}{
		{'2', "The job was archived; press x to restore it before editing"},
		{'4', "The workflow was archived; press x to restore it before editing"},
	} {
		n := sendRune(m, tc.tab)
		n = showArchived(t, n)
		n = sendRune(n, 'j')
		n, cmd := press(n, keyRune('e'))
		n = settle(t, n, cmd)
		require.Nil(t, n.cron.form)
		require.Equal(t, tc.want, n.toast.text)
	}
}

func TestCronArchiveKeysBelongToJobsAndWorkflows(t *testing.T) {
	m, api := archiveFixture(t)
	for _, tab := range []rune{'3', '1'} {
		n := sendRune(m, tab)
		for _, k := range []rune{'x', 'a'} {
			n, cmd := updateModel(n, keyRune(k))
			require.Nil(t, cmd)
			require.Equal(t, modalNone, n.modal)
			require.False(t, n.cron.showArchived)
		}
	}
	// Typed into the filter, the keys are text.
	m, _ = updateModel(m, keyRune('/'))
	m, _ = updateModel(m, keyRune('x'))
	m, _ = updateModel(m, keyRune('a'))
	require.Equal(t, "xa", m.cron.lists[cronJobs].query)
	require.Equal(t, modalNone, m.modal)
	require.False(t, m.cron.showArchived)
	require.Empty(t, api.archives)
}

func TestCronArchiveHelpRows(t *testing.T) {
	m, _ := archiveFixture(t)
	require.Regexp(t, `x archive\b.*a archived`, strings.ReplaceAll(stripANSI(m.viewBody()), "\n", " "))
	runs := stripANSI(sendRune(m, '3').viewBody())
	require.NotContains(t, runs, "x archive")
	require.NotContains(t, runs, "a archived")

	archived := showArchived(t, m)
	archived = sendRune(archived, 'j')
	require.Contains(t, stripANSI(archived.viewBody()), "x restore", "the key names what it does to the selected row")

	empty := m
	empty.cron.data.jobs = nil
	require.NotContains(t, stripANSI(empty.viewBody()), "x archive", "an empty list has no row to act on")
	require.Contains(t, stripANSI(empty.viewBody()), "a archived")

	help, _ := updateModel(m, keyRune('?'))
	require.Regexp(t, `x\s+archive/restore`, stripANSI(help.viewBody()))
}

// The dialog and its choices stay readable on the terminal sizes the TUI
// supports, with a long definition name.
func TestCronArchiveDialogTerminalSizes(t *testing.T) {
	long := strings.Repeat("nightly-digest-", 6)
	for _, size := range [][2]int{{80, 24}, {80, 12}, {100, 8}, {140, 24}} {
		for _, restore := range []bool{false, true} {
			m, _ := archiveFixture(t)
			m.width, m.height = size[0], size[1]
			kind, verb := cronArchive, "Archive"
			if restore {
				kind, verb = cronRestore, "Restore"
			}
			m.modal = modalCronAction
			m.cron.action = &cronPending{kind: kind, name: long}
			view := stripANSI(m.View().Content)
			require.LessOrEqual(t, len(strings.Split(view, "\n")), size[1], view)
			require.Contains(t, view, verb+" nightly-digest", "%dx%d keeps the question", size[0], size[1])
			require.Contains(t, view, "y "+strings.ToLower(verb), "%dx%d keeps the choices", size[0], size[1])
			require.Contains(t, view, "n/esc cancel")
		}
	}
}
