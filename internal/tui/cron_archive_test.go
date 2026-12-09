package tui

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/pkg/client/generated"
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
	for _, fence := range []string{"revision", "selection"} {
		t.Run(fence, func(t *testing.T) {
			m, api := archiveFixture(t)
			m, _ = press(m, keyRune('x'))
			switch fence {
			case "revision":
				m.cron.data.jobs[0].DefinitionEventUID = cronTestIssue
			case "selection":
				m.cron.data.jobs[0].UID = cronTestIssue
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
			m = cronEnabledEvent(t, m, tc.event, "", map[string]any{"uid": tc.uid})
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

func TestCronArchiveKeysBelongToJobsAndWorkflows(t *testing.T) {
	m, api := archiveFixture(t)
	runs := sendRune(m, '3')
	for _, k := range []rune{'x', 'a'} {
		n, cmd := updateModel(runs, keyRune(k))
		require.Nil(t, cmd)
		require.Equal(t, modalNone, n.modal)
		require.False(t, n.cron.showArchived)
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
	data := *m.cron.data
	data.jobs = nil
	empty.cron.data = &data
	require.NotContains(t, stripANSI(empty.viewBody()), "x archive", "an empty list has no row to act on")
	require.Contains(t, stripANSI(empty.viewBody()), "a archived")

	help, _ := updateModel(m, keyRune('?'))
	require.Regexp(t, `x\s+archive/restore`, stripANSI(help.viewBody()))

	require.Contains(t, stripANSI(m.viewBody()), "n/e new/edit")
	readOnly, _ := m.handleAuthCapabilities(authCapabilitiesMsg{connGen: m.connGen, auth: AuthInfo{Kind: "db_token", Actor: "viewer", Access: "read"}})
	body := stripANSI(readOnly.viewBody())
	require.NotContains(t, body, "n/e new/edit")
	require.NotContains(t, body, "x archive")
	require.Contains(t, body, "a archived", "reads stay on offer")
	readOnlyHelp, _ := updateModel(readOnly, keyRune('?'))
	require.NotRegexp(t, `x\s+archive/restore`, stripANSI(readOnlyHelp.viewBody()))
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

// A catch-up restore, opened with the real keys, keeps its consequence on a
// short terminal beside a toast and the status row, even for a very long name.
func TestCronRestoreCatchUpSurvivesShortTerminal(t *testing.T) {
	for _, name := range []string{"Weekly report", strings.Repeat("quarterly-report-", 40)} {
		for _, size := range [][2]int{{100, 8}, {80, 12}} {
			m, api := archiveFixture(t)
			job := &api.data.jobs[1]
			job.Name = name
			job.Definition.Action = generated.ActionResponse{Kind: "notify"}
			job.Definition.Issue = &generated.IssuePolicyResponse{Kind: "per-run", ParentUID: new(cronTestParent)}
			m = sendRune(showArchived(t, m), 'j')
			m, _ = press(m, keyRune('x'))
			m.width, m.height = size[0], size[1]
			m = withToast(m, "Could not open the job")
			m.sseStatus = sseReconnecting
			view := stripANSI(m.View().Content)
			require.Contains(t, view, "Restore "+name[:10], "%dx%d", size[0], size[1])
			require.Contains(t, view, "Missed runs follow its catch-up policy.", "%dx%d %q\n%s", size[0], size[1], name, view)
			require.Contains(t, view, "Could not open the job")
			require.Contains(t, view, "kata: reconnecting")
			require.LessOrEqual(t, len(strings.Split(view, "\n")), size[1], view)
		}
	}
}

func withToast(m Model, text string) Model {
	m, _ = m.undoNotice(text, toastInfo)
	return m
}

// A dialog's choices are drawn once, and a toast showing under the cron screen
// stays visible beside them.
func TestCronActionDialogKeepsToastAndOneFooter(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {80, 12}, {100, 8}, {140, 24}} {
		for _, pending := range []cronPending{
			{kind: cronRestore, name: "Old digest"},
			{kind: cronResume, name: "Weekly report", count: 2},
			{kind: "run", name: "Digest"},
		} {
			m, _ := archiveFixture(t)
			m.width, m.height = size[0], size[1]
			m.modal, m.cron.action = modalCronAction, &pending
			m = withToast(m, "Could not open the job")
			m.sseStatus = sseReconnecting
			view := stripANSI(m.View().Content)
			require.Equal(t, 1, strings.Count(view, "n/esc"), "%dx%d %s\n%s", size[0], size[1], pending.kind, view)
			require.Contains(t, view, "Could not open the job", "%dx%d %s", size[0], size[1], pending.kind)
			require.Contains(t, view, "kata: reconnecting", "%dx%d %s", size[0], size[1], pending.kind)
			require.LessOrEqual(t, len(strings.Split(view, "\n")), size[1], view)
		}
	}
}

func TestCronArchiveDialogTextFollowsToggleAndState(t *testing.T) {
	m, api := archiveFixture(t)
	hidden, _ := press(m, keyRune('x'))
	require.Contains(t, stripANSI(hidden.View().Content), "leaves the lists")

	api.data.jobs[1].Definition.Enabled = false
	shown := showArchived(t, m)
	live, _ := press(shown, keyRune('x'))
	require.NotContains(t, stripANSI(live.View().Content), "leaves the lists", "the row stays listed while archived rows are shown")
	require.Contains(t, stripANSI(live.View().Content), "stays listed")

	restore, _ := press(sendRune(shown, 'j'), keyRune('x'))
	view := stripANSI(restore.View().Content)
	require.NotContains(t, view, "active again")
	require.Contains(t, view, "It comes back paused, as it was saved.")
	require.NotContains(t, view, "catch-up")
}

// Restoring an enabled recurring job delivers what its catch-up policy allows
// for the time it was archived; other restores say nothing of missed runs.
func TestCronRestoreDialogNamesCatchUp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		recur   bool
		enabled bool
		want    string
	}{
		{"recurring enabled", true, true, "It comes back as it was saved. Missed runs follow its catch-up policy."},
		{"recurring paused", true, false, "It comes back paused, as it was saved."},
		{"other enabled", false, true, "It comes back as it was saved."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			job := &api.data.jobs[1]
			job.Definition.Enabled = tc.enabled
			if tc.recur {
				job.Definition.Action = generated.ActionResponse{Kind: "notify"}
				job.Definition.Issue = &generated.IssuePolicyResponse{Kind: "per-run", ParentUID: new(cronTestParent)}
			}
			m = sendRune(showArchived(t, m), 'j')
			m, _ = press(m, keyRune('x'))
			view := strings.Join(strings.Fields(stripANSI(m.View().Content)), " ")
			require.Contains(t, view, tc.want)
			require.Equal(t, strings.Contains(tc.want, "catch-up"), strings.Contains(view, "catch-up"))
		})
	}
}

// The selection follows the definition, not its row number, when archived
// rows appear or leave above it.
func TestCronArchiveToggleKeepsSelection(t *testing.T) {
	m, api := archiveFixture(t)
	api.data.jobs[0], api.data.jobs[1] = api.data.jobs[1], api.data.jobs[0]
	api.data.workflows[0], api.data.workflows[1] = api.data.workflows[1], api.data.workflows[0]
	for _, tc := range []struct {
		tab  rune
		live string
	}{{'2', archiveJobUID}, {'4', archiveWorkflowUID}} {
		n := sendRune(m, tc.tab)
		n = showArchived(t, n)
		n = sendRune(n, 'j')
		ref, _ := n.cronSelection()
		require.Equal(t, tc.live, ref.uid, "the live row sits under the archived one")
		n = showArchived(t, n)
		ref, _ = n.cronSelection()
		require.Equal(t, tc.live, ref.uid, "hiding archived rows")
		n = showArchived(t, n)
		ref, _ = n.cronSelection()
		require.Equal(t, tc.live, ref.uid, "showing them again")
	}
	// The other tab's selection also stays on its definition when the toggle
	// flips while Workflows is active. Jobs shown are [archived, live, extra];
	// with the live job selected (row 1), hiding archived rows leaves
	// [live, extra], where a cursor kept by position would land on extra.
	extra := api.data.jobs[1]
	extra.UID, extra.Name = "01ARZ3NDEKTSV4RRFFQ69G5FA9", "Zeta extra"
	api.data.jobs = append(api.data.jobs, extra)
	n := sendRune(m, '2')
	n = showArchived(t, n)
	ref, _ := n.cronSelection()
	require.Equal(t, archiveJobUID, ref.uid, "the live job, now under the archived one, stays selected")
	n = sendRune(n, '4')
	n = showArchived(t, n) // hide while Workflows is active
	ref, _ = sendRune(n, '2').cronSelection()
	require.Equal(t, archiveJobUID, ref.uid, "Jobs selection after hiding from Workflows")
	n = showArchived(t, n) // show again while Workflows is active
	ref, _ = sendRune(n, '2').cronSelection()
	require.Equal(t, archiveJobUID, ref.uid, "Jobs selection after showing from Workflows")
}

// Each hint is drawn exactly when its key would act.
func TestCronHintsMatchDispatch(t *testing.T) {
	hint := func(m Model, key string) bool {
		for _, row := range cronKeyRows(m) {
			if row.Key == key {
				return true
			}
		}
		return false
	}
	m, api := archiveFixture(t)
	api.data.project.controls = []string{"job_pause", "run_request"}
	m.cron.data.project.controls = api.data.project.controls
	require.True(t, hint(m, "p") && hint(m, "R") && hint(m, "x") && hint(m, "a"))

	archived := sendRune(showArchived(t, m), 'j')
	require.Contains(t, archived.cron.data.project.controls, "run_request")
	pausedTo, pause := press(archived, keyRune('p'))
	runTo, run := press(archived, keyRune('R'))
	require.Nil(t, pause)
	require.Equal(t, modalNone, pausedTo.modal)
	require.Nil(t, pausedTo.cron.action)
	require.Nil(t, run)
	require.Equal(t, modalNone, runTo.modal)
	require.Nil(t, runTo.cron.action)
	require.False(t, hint(archived, "p"), "p does nothing on an archived job")
	require.False(t, hint(archived, "R"), "R does nothing on an archived job")
	require.True(t, hint(archived, "x"))

	busy := m
	busy.cron.action = &cronPending{kind: cronPause}
	for _, k := range []string{"p", "R", "x"} {
		require.False(t, hint(busy, k), k+" is ignored while an action is pending")
	}

	loading := m
	loading.cron.data = nil
	loading, _ = updateModel(loading, keyRune('a'))
	require.True(t, loading.cron.showArchived, "a works before the first load")
	require.True(t, hint(loading, "a"))

	empty := m
	data := *m.cron.data
	data.jobs = nil
	empty.cron.data = &data
	for _, k := range []string{"p", "R", "x"} {
		require.False(t, hint(empty, k), k+" needs a row")
	}
}

func TestCronArchiveKeysDoNothingInAllProjects(t *testing.T) {
	m, api := archiveFixture(t)
	m.scope.allProjects = true
	for _, k := range []rune{'x', 'a'} {
		n, cmd := press(m, keyRune(k))
		require.Nil(t, cmd)
		require.Equal(t, modalNone, n.modal)
		require.False(t, n.cron.showArchived)
	}
	help, _ := updateModel(m, keyRune('?'))
	for _, row := range cronKeyRows(help) {
		require.NotContains(t, []string{"x", "a"}, row.Key)
	}
	require.Empty(t, api.archives)
}

func TestCronArchiveToggleWithFilter(t *testing.T) {
	m, api := archiveFixture(t)
	m = sendRune(m, '/')
	for _, r := range "old" {
		m = sendRune(m, r)
	}
	m = sendKey(m, tea.KeyEnter)
	require.Equal(t, "old", m.cron.lists[cronJobs].query)
	m = showArchived(t, m)
	require.Equal(t, true, api.archivedAsked[len(api.archivedAsked)-1])
	view := stripANSI(m.viewBody())
	require.Contains(t, view, "Old digest")
	require.NotContains(t, view, "Daily summary")
	require.Equal(t, "old", m.cron.lists[cronJobs].query, "the filter survives the toggle")
}

// While the filter takes input, no hint offers a.
func TestCronArchiveToggleHintHiddenWhileFiltering(t *testing.T) {
	m, _ := archiveFixture(t)
	m = sendRune(m, '/')
	for _, row := range cronKeyRows(m) {
		require.NotEqual(t, "a", row.Key)
	}
}

// A restore works from the record's page, and a daemon conflict on either
// archive or restore, for either kind, changes nothing and says why.
func TestCronArchiveRestoreFromPageAndConflicts(t *testing.T) {
	m, api := archiveFixture(t)
	page := showArchived(t, sendRune(m, '2'))
	page = sendRune(page, 'j')
	page = sendKey(page, tea.KeyEnter)
	page, _ = press(page, keyRune('x'))
	require.Contains(t, stripANSI(page.View().Content), "Restore Old digest?")
	page, write := page.routeModalKey(keyRune('y'))
	_, _ = deliverEnabled(t, page, write)
	require.Equal(t, []CronArchiveChange{{UID: archivedJobUID, ExpectedEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FC1", Actor: "alice", Restore: true}}, api.archives)

	for _, tc := range []struct {
		name    string
		tab     rune
		restore bool
		want    string
	}{
		{"archive workflow", '4', false, "Could not archive the workflow: cron_conflict: The workflow changed; refresh before retrying"},
		{"restore workflow", '4', true, "Could not restore the workflow: cron_conflict: The workflow changed; refresh before retrying"},
		{"restore job", '2', true, "Could not restore the job: cron_conflict: The job changed; refresh before retrying"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			noun := map[rune]string{'2': "job", '4': "workflow"}[tc.tab]
			api.archiveErr = &APIError{Status: http.StatusConflict, Code: "cron_conflict", Message: "The " + noun + " changed; refresh before retrying"}
			m = sendRune(m, tc.tab)
			if tc.restore {
				m = sendRune(showArchived(t, m), 'j')
			}
			m, _ = press(m, keyRune('x'))
			m, write := m.routeModalKey(keyRune('y'))
			m, _ = deliverEnabled(t, m, write)
			require.Equal(t, tc.want, m.toast.text)
			require.Equal(t, toastError, m.toast.level)
		})
	}
}

// e during an in-flight workflow archive opens nothing.
func TestCronWorkflowEditIgnoredWhileArchiving(t *testing.T) {
	m, api := archiveFixture(t)
	api.workflowShown.UID = archiveWorkflowUID
	m = sendRune(m, '4')
	m, _ = press(m, keyRune('x'))
	m, write := m.routeModalKey(keyRune('y'))
	require.NotNil(t, write)
	require.NotNil(t, m.cron.action)
	m, cmd := press(m, keyRune('e'))
	require.Nil(t, cmd)
	require.Nil(t, m.cron.form)
}

// The daemon's answer must show the definition in the state asked for; a bare
// 2xx from a proxy is not an archive.
func TestCronClientArchiveChecksAnswer(t *testing.T) {
	job, flow := pausedNative(), workflowRecord()
	live, archived := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC), time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		change CronArchiveChange
		body   func() any
		ok     bool
	}{
		{"empty answer", CronArchiveChange{UID: job.UID}, func() any { return map[string]any{} }, false},
		{"job still live", CronArchiveChange{UID: job.UID}, func() any { return map[string]any{"job": api.CronJobFrom(job)} }, false},
		{"job archived", CronArchiveChange{UID: job.UID}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, true},
		{"other job", CronArchiveChange{UID: cronTestIssue}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, false},
		{"job restore still archived", CronArchiveChange{UID: job.UID, Restore: true}, func() any {
			j := job
			j.DeletedAt = &archived
			return map[string]any{"job": api.CronJobFrom(j)}
		}, false},
		{"job restored", CronArchiveChange{UID: job.UID, Restore: true}, func() any { return map[string]any{"job": api.CronJobFrom(job)} }, true},
		{"workflow empty", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any { return map[string]any{} }, false},
		{"workflow still live", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any { return map[string]any{"workflow": api.CronWorkflowFrom(flow)} }, false},
		{"workflow archived", CronArchiveChange{UID: flow.UID, Workflow: true}, func() any {
			f := flow
			f.DeletedAt = &live
			return map[string]any{"workflow": api.CronWorkflowFrom(f)}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respondJSON(t, w, tc.body()) })
			tc.change.ExpectedEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB2"
			err := client.ArchiveCronDefinition(t.Context(), 7, tc.change)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// Runs read the same whether archived definitions are listed or not.
func TestCronRunPageIgnoresArchivedToggle(t *testing.T) {
	m, api := archiveFixture(t)
	api.data.runs[0].JobUID, api.data.runs[0].JobName = new(archivedJobUID), new("Old digest")
	m.cron.data.runs = api.data.runs
	page := func(m Model) string { return stripANSI(sendKey(sendRune(m, '3'), tea.KeyEnter).viewBody()) }
	off := page(m)
	on := page(showArchived(t, m))
	require.Contains(t, off, "Job: Old digest · no longer defined")
	require.Contains(t, on, "Job: Old digest · no longer defined")
}

// An older daemon names no definitions, so run rows and job actions name them
// from the loaded lists: an archived one reads as its bare UID either way.
func TestCronListNamesIgnoreArchivedToggle(t *testing.T) {
	m, api := archiveFixture(t)
	run := api.data.runs[0]
	run.JobUID, run.JobName, run.WorkflowName = new(archivedJobUID), nil, nil
	job := api.data.jobs[0]
	job.Definition.Action.WorkflowUID = new(archivedFlowUID)
	off, on := *m.cron.data, *showArchived(t, m).cron.data
	require.Equal(t, archivedJobUID, cronRunName(off, run))
	require.Equal(t, archivedJobUID, cronRunName(on, run))
	require.Equal(t, cronAction(off, job), cronAction(on, job))
}

// withExtraMember adds a member a newer daemon might send to the answer's
// job or workflow.
func withExtraMember(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	for _, key := range []string{"job", "workflow"} {
		if record, ok := body[key]; ok {
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(raw, &fields))
			fields["next_gen_field"] = map[string]any{"v": 2}
			body[key] = fields
		}
	}
	return body
}

// A daemon that adds members to its answer still committed the change.
func TestCronClientArchiveToleratesNewerAnswer(t *testing.T) {
	archived := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	job, flow := pausedNative(), workflowRecord()
	job.DeletedAt, flow.DeletedAt = &archived, &archived
	for _, tc := range []struct {
		name   string
		change CronArchiveChange
		body   map[string]any
	}{
		{"job", CronArchiveChange{UID: job.UID}, map[string]any{"job": api.CronJobFrom(job)}},
		{"workflow", CronArchiveChange{UID: flow.UID, Workflow: true}, map[string]any{"workflow": api.CronWorkflowFrom(flow)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := withExtraMember(t, tc.body)
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respondJSON(t, w, body) })
			tc.change.ExpectedEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB2"
			require.NoError(t, client.ArchiveCronDefinition(t.Context(), 7, tc.change))
		})
	}
}

type archiveThroughClient struct {
	*cronWriteTestAPI
	client *Client
}

func (a archiveThroughClient) ArchiveCronDefinition(ctx context.Context, id int64, change CronArchiveChange) error {
	return a.client.ArchiveCronDefinition(ctx, id, change)
}

// An answer that does not show the change is reported once, with one next step.
func TestCronArchiveAnswerFailureToast(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"missing", map[string]any{}, "The job may have changed. Refresh and check it before retrying: the daemon's answer did not include the job"},
		{"still live", map[string]any{"job": api.CronJobFrom(executeRecord(`{}`))}, "The job may have changed. Refresh and check it before retrying: the daemon's answer does not show the change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, base := archiveFixture(t)
			m.api = archiveThroughClient{base, newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { respondJSON(t, w, tc.body) })}
			m, _ = press(m, keyRune('x'))
			m, write := m.routeModalKey(keyRune('y'))
			m, _ = deliverEnabled(t, m, write)
			require.Equal(t, tc.want, m.toast.text)
		})
	}
}

// The refusal is one sentence, true from any list or page and whatever
// archived rows are showing. It is the user's only route back to an archived
// definition, and the toast line is not wrapped, so it must fit whole at the
// narrowest terminals.
func TestCronEditRefusalNamesTheRestoreRoute(t *testing.T) {
	const job = "Job archived; restore it with x on the Jobs list (a shows archived)"
	const workflow = "Workflow archived; restore it with x on the Workflows list (a shows archived)"
	for _, tc := range []struct {
		name  string
		tab   rune
		stack []cronFrame // pages opened above the list
		shown bool
		want  string
	}{
		{"job list", '2', nil, false, job},
		{"job list archived shown", '2', nil, true, job},
		{"workflow list", '4', nil, false, workflow},
		{"job two deep", '4', []cronFrame{{ref: cronRef{cronWorkflows, archiveWorkflowUID}}, {ref: cronRef{cronJobs, archiveJobUID}}}, false, job},
		{"workflow two deep", '2', []cronFrame{{ref: cronRef{cronJobs, archiveJobUID}}, {ref: cronRef{cronWorkflows, archiveWorkflowUID}}}, false, workflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, api := archiveFixture(t)
			archivedAt := api.data.jobs[1].DeletedAt
			api.shown.UID, api.shown.DeletedAt = archiveJobUID, archivedAt
			api.workflowShown.UID, api.workflowShown.DeletedAt = archiveWorkflowUID, archivedAt
			m = sendRune(m, tc.tab)
			if tc.shown {
				m = showArchived(t, m)
			}
			m.cron.stack = tc.stack
			for _, size := range [][2]int{{80, 24}, {100, 8}} {
				m.width, m.height = size[0], size[1]
				n, cmd := press(m, keyRune('e'))
				n = settle(t, n, cmd)
				require.Nil(t, n.cron.form)
				require.Equal(t, tc.want, n.toast.text)
				view := stripANSI(n.View().Content)
				require.Contains(t, view, tc.want, "%dx%d", size[0], size[1])
				for line := range strings.Lines(view) {
					require.LessOrEqual(t, runewidth.StringWidth(strings.TrimRight(line, "\n")), size[0], "%dx%d: %q", size[0], size[1], line)
				}
			}
		})
	}
}
