package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kit/tui/termtext"
)

const (
	cronPause   = "pause"
	cronResume  = "resume"
	cronArchive = "archive"
	cronRestore = "restore"
)

// cronPending is the one pending cron mutation: p pauses or resumes a job, x
// archives or restores a job or workflow, R requests a run
// (db.CronRequestKindRun), and X requests a cancellation
// (db.CronRequestKindCancel). Connection, scope, and sequence fence it.
type cronPending struct {
	conn, scope, seq                    uint64
	kind, target, expected, name, actor string
	parent                              string // resume: the parent whose progress was counted
	count                               int    // resume: missed children at lookup
	allowDiscard, discard, invalidated  bool
	workflow                            bool  // archive, restore: the target is a workflow
	listed                              bool  // archive: archived rows are shown, so the row stays listed
	paused                              bool  // restore: the stored job is paused
	catchUp                             bool  // restore: an enabled recurring job whose catch-up policy applies
	revision                            int64 // cancel: the running observation admitted
	requestUID                          string
	inflight                            bool
	err                                 error // request: the ambiguous outcome offered for retry
}

func (a cronPending) request() bool {
	return a.kind == db.CronRequestKindRun || a.kind == db.CronRequestKindCancel
}

// archiving reports an archive or restore of a job or workflow.
func (a cronPending) archiving() bool {
	return a.kind == cronArchive || a.kind == cronRestore
}

// dialogVerb is the confirmation's opening word.
func (a cronPending) dialogVerb() string {
	if a.kind == cronRestore {
		return "Restore"
	}
	return "Archive"
}

func (a cronPending) dialogVerbLower() string { return strings.ToLower(a.dialogVerb()) }

// cronActionMsg answers a resume's backlog lookup (or a pause, which needs
// none), or with done set, the write itself.
type cronActionMsg struct {
	action cronPending
	err    error
	done   bool
}

// cronSelection is the open page, or the row under the cursor, while the cron
// screen is in plain navigation of one project.
func (m Model) cronSelection() (cronRef, bool) {
	if m.view != viewCron || m.cron.help || m.cron.filtering || m.cron.form != nil || m.cron.data == nil || m.scope.allProjects || m.scope.projectID == 0 {
		return cronRef{}, false
	}
	if n := len(m.cron.stack); n > 0 {
		return m.cron.stack[n-1].ref, true
	}
	_, _, lines := cronScreen(m)
	if cursor := *m.cronCursor(); cursor >= 0 && cursor < len(lines) {
		return lines[cursor].target, true
	}
	return cronRef{}, false
}

// cronActionCurrent reports whether the action's target is still selected and
// still eligible in the loaded data.
func (m Model) cronActionCurrent(a cronPending) bool {
	ref, ok := m.cronSelection()
	if !ok || ref.uid != a.target {
		return false
	}
	data := m.cron.data
	job := data.job(a.target)
	switch a.kind {
	case cronArchive, cronRestore:
		return m.cronArchiveCurrent(a, ref)
	case cronPause, cronResume:
		return m.cronJobsScope() && data.jobsErr == nil && job != nil && job.DeletedAt == nil && job.DefinitionEventUID == a.expected
	case db.CronRequestKindRun:
		return ref.kind == cronJobs && data.projectErr == nil && data.jobsErr == nil && slices.Contains(data.project.controls, "run_request") && data.project.pause == nil &&
			job != nil && job.DeletedAt == nil && job.Definition.Enabled && job.Definition.Action.Kind == "execute" && job.DefinitionEventUID == a.expected
	}
	if ref.kind != cronRuns || data.projectErr != nil || data.runsErr != nil || !slices.Contains(data.project.controls, "cancel_request") {
		return false
	}
	for _, run := range data.runs {
		if run.UID == a.target {
			return run.Status == "running" && run.Revision == a.revision
		}
	}
	return false
}

// cronArchiveCurrent reports whether the selected job or workflow is still the
// loaded revision the dialog asked about and still in the state it would change.
func (m Model) cronArchiveCurrent(a cronPending, ref cronRef) bool {
	data := m.cron.data
	var eventUID string
	var archived bool
	switch {
	case a.workflow && ref.kind == cronWorkflows && data.workflowsErr == nil:
		w := data.workflow(a.target)
		if w == nil {
			return false
		}
		eventUID, archived = w.DefinitionEventUID, w.DeletedAt != nil
	case !a.workflow && ref.kind == cronJobs && data.jobsErr == nil:
		j := data.job(a.target)
		if j == nil {
			return false
		}
		eventUID, archived = j.DefinitionEventUID, j.DeletedAt != nil
	default:
		return false
	}
	return eventUID == a.expected && archived == (a.kind == cronRestore)
}

// selectedCronArchive is the selected job or workflow's archive or restore,
// whichever its state allows, if eligible.
func (m Model) selectedCronArchive() (cronPending, bool) {
	ref, ok := m.cronSelection()
	if !ok || m.cron.data == nil {
		return cronPending{}, false
	}
	a := cronPending{kind: cronArchive, target: ref.uid, name: ref.uid}
	switch ref.kind {
	case cronJobs:
		j := m.cron.data.job(ref.uid)
		if j == nil {
			return a, false
		}
		a.expected, a.name, a.paused = j.DefinitionEventUID, j.Name, !j.Definition.Enabled
		a.catchUp = j.Definition.Enabled && cronNativeParent(*j) != ""
		if j.DeletedAt != nil {
			a.kind = cronRestore
		}
	case cronWorkflows:
		w := m.cron.data.workflow(ref.uid)
		if w == nil {
			return a, false
		}
		a.workflow, a.expected, a.name = true, w.DefinitionEventUID, w.Name
		if w.DeletedAt != nil {
			a.kind = cronRestore
		}
	default:
		return a, false
	}
	a.listed = m.cron.showArchived
	return a, m.cronActionCurrent(a)
}

// cronArchiveAvailable is whether x acts now; the hint and dispatch share it.
func (m Model) cronArchiveAvailable() (cronPending, bool) {
	if m.cron.action != nil || m.cron.data == nil || !m.mutationAllowed(false) {
		return cronPending{}, false
	}
	return m.selectedCronArchive()
}

// cronEnabledAvailable is whether p acts now; the hint and dispatch share it.
func (m Model) cronEnabledAvailable() bool {
	if m.cron.action != nil || m.cron.data == nil || m.cron.data.jobsErr != nil || !slices.Contains(m.cron.data.project.controls, "job_pause") || !m.mutationAllowed(false) {
		return false
	}
	_, ok := m.selectedCronAction(cronPause)
	return ok
}

// cronRunRequestAvailable is whether R acts now; the hint and dispatch share it.
func (m Model) cronRunRequestAvailable() bool {
	if m.cron.action != nil || m.cron.data == nil || !m.mutationAllowed(false) {
		return false
	}
	_, ok := m.selectedCronAction(db.CronRequestKindRun)
	return ok
}

// cronRestoreHint names the keys that restore an archived row: x when archived
// rows are listed, a then x when the row has left the list.
func (m Model) cronRestoreHint() string {
	switch {
	case m.cron.showArchived:
		return "press x"
	case len(m.cron.stack) > 0:
		return "press h to go back, then a, then x"
	}
	return "press a, then x"
}

// cronArchivedToggleAvailable is whether a acts now: the Jobs or Workflows list.
func (m Model) cronArchivedToggleAvailable() bool {
	return len(m.cron.stack) == 0 && !m.cron.filtering && (m.cronScope(cronJobs) || m.cronScope(cronWorkflows))
}

// routeCronArchiveKey opens the x confirmation for an eligible job or workflow.
func (m Model) routeCronArchiveKey() (Model, tea.Cmd) {
	if m.cron.action != nil || m.cron.data == nil {
		return m, nil
	}
	a, ok := m.selectedCronArchive()
	if !ok {
		return m, nil
	}
	if next, cmd, blocked := m.blockMutation(false); blocked {
		return next, cmd
	}
	m, _ = m.startCronAction(a)
	m.cron.editSeq++
	m.modal = modalCronAction
	return m, nil
}

// selectedCronAction is the selected row's action of this kind, if eligible.
func (m Model) selectedCronAction(kind string) (cronPending, bool) {
	ref, _ := m.cronSelection()
	a := cronPending{kind: kind, target: ref.uid, name: ref.uid}
	if job := m.cron.data.job(ref.uid); job != nil {
		a.expected, a.name, a.parent = job.DefinitionEventUID, job.Name, cronNativeParent(*job)
		if kind == cronPause && !job.Definition.Enabled {
			a.kind = cronResume
		}
	}
	for _, run := range m.cron.data.runs {
		if run.UID == ref.uid {
			a.revision = run.Revision
		}
	}
	return a, m.cronActionCurrent(a)
}

func (m Model) startCronAction(a cronPending) (Model, cronPending) {
	m.cron.actionSeq++
	a.conn, a.scope, a.seq, a.actor = m.connGen, m.scopeGen, m.cron.actionSeq, m.list.actor
	m.cron.action = &a
	return m, a
}

func (m Model) sameCronAction(a cronPending) bool {
	pending := m.cron.action
	return pending != nil && a.conn == m.connGen && a.scope == m.scopeGen && pending.seq == a.seq
}

// dropCronAction forgets the pending action and closes its dialog.
func (m Model) dropCronAction() Model {
	if m.modal == modalCronAction {
		m.modal = modalNone
	}
	m.cron.action = nil
	return m
}

// routeCronEnabledKey handles p. Pause writes at once; resume first counts the
// backlog it would deliver.
func (m Model) routeCronEnabledKey() (Model, tea.Cmd) {
	// A daemon without the pause routes would answer 404.
	if !m.cronJobsScope() || m.cron.data == nil || m.cron.action != nil || m.cron.data.jobsErr != nil || !slices.Contains(m.cron.data.project.controls, "job_pause") {
		return m, nil
	}
	if next, cmd, blocked := m.blockMutation(false); blocked {
		return next, cmd
	}
	a, ok := m.selectedCronAction(cronPause)
	if !ok {
		return m, nil
	}
	m, a = m.startCronAction(a)
	m.cron.editSeq++
	api, pid := m.api, m.scope.projectID
	return m, func() tea.Msg {
		if a.kind == cronPause {
			return cronActionMsg{action: a}
		}
		// Bubble Tea commands own their request lifetime; the framework supplies no context.
		ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
		defer cancel()
		var err error
		a.count, err = cronResumeBacklog(ctx, api, pid, a)
		return cronActionMsg{action: a, err: err}
	}
}

// cronResumeBacklog counts the selected job's children that came due while it
// was paused, under the revision the user selected.
func cronResumeBacklog(ctx context.Context, api cronAPI, pid int64, a cronPending) (int, error) {
	read, err := api.ShowCronJob(ctx, pid, a.target)
	if err != nil {
		return 0, err
	}
	if read.Passover != nil && read.Passover.Invalid {
		return 0, errors.New("invalid cutoff; repair with --discard-missed")
	}
	job := read.Job
	if job.DeletedAt != nil || job.DefinitionEventUID != a.expected {
		return 0, cronChanged("job")
	}
	if !cron.IsRecurringIssueJob(job.Definition) {
		return 0, nil
	}
	parent, err := api.readCronParent(ctx, pid, job.Definition.Issue.ParentUID)
	if err != nil || !parent.open {
		return 0, err
	}
	progress, ok := parent.progress[job.UID]
	if !ok {
		return 0, errors.New("cannot count missed runs; refresh the job before resuming")
	}
	if read.Passover != nil {
		if progress, err = cron.ApplyPassover(progress, read.Passover.Through); err != nil {
			return 0, err
		}
	}
	job.Definition.Enabled = true
	return cron.RecurringBacklog(ctx, job.Definition, a.expected, progress, time.Now().UTC())
}

func cronChanged(what string) error {
	return &APIError{Status: http.StatusConflict, Code: "cron_conflict", Message: "The " + what + " changed; refresh before retrying"}
}

// routeCronRuntimeKey opens the R or X confirmation for an eligible row.
func (m Model) routeCronRuntimeKey(kind string) (Model, tea.Cmd) {
	if m.cron.action != nil || m.cron.data == nil {
		return m, nil
	}
	a, ok := m.selectedCronAction(kind)
	if !ok {
		return m, nil
	}
	if next, cmd, blocked := m.blockMutation(false); blocked {
		return next, cmd
	}
	m, _ = m.startCronAction(a)
	m.modal = modalCronAction
	return m, nil
}

// recheckCronAction drops an action whose job data changed, whose target is no
// longer selected and eligible, or that the connection may not write. A request
// retrying a possibly delivered UID keeps it even after its row leaves the list.
func (m Model) recheckCronAction(a cronPending) (Model, tea.Cmd, bool) {
	if m.cron.action.invalidated {
		notice := "Job data changed; press p after refresh"
		if a.archiving() {
			notice = "Definition changed; press x after refresh"
		}
		next, cmd := m.dropCronAction().undoNotice(notice, toastError)
		return next, cmd, false
	}
	if a.requestUID == "" && !m.cronActionCurrent(a) {
		return m.dropCronAction(), nil, false
	}
	if next, cmd, blocked := m.blockMutation(false); blocked {
		return next.dropCronAction(), cmd, false
	}
	return m, nil, true
}

// cronActionAnswered asks to confirm a counted backlog, writes at once when
// there is none, or finishes a write.
func (m Model) cronActionAnswered(msg cronActionMsg) (Model, tea.Cmd) {
	if !m.sameCronAction(msg.action) {
		return m, nil
	}
	if msg.done {
		return m.cronActionDone(msg.action, msg.err, true)
	}
	if m.modal != modalNone {
		return m.dropCronAction(), nil
	}
	if next, cmd, ok := m.recheckCronAction(msg.action); !ok {
		return next, cmd
	}
	if msg.err != nil {
		return m.cronActionDone(msg.action, msg.err, false)
	}
	a := msg.action
	a.allowDiscard = m.cron.data.projectErr == nil && slices.Contains(m.cron.data.project.controls, "resume_discard_missed")
	m.cron.action = &a
	if a.count > 0 {
		m.modal = modalCronAction
		return m, nil
	}
	return m, m.sendCronAction(a)
}

// confirmCronAction answers the dialog with y, or with d to resume discarding
// the backlog.
func (m Model) confirmCronAction(discard bool) (Model, tea.Cmd) {
	a := m.cron.action
	if a.inflight {
		return m, nil
	}
	if !m.sameCronAction(*a) {
		return m.dropCronAction(), nil
	}
	if next, cmd, ok := m.recheckCronAction(*a); !ok {
		return next, cmd
	}
	sent := *a
	sent.discard = discard
	if sent.request() {
		// The dialog stays open, refusing other keys, until the outcome arrives.
		sent.inflight, sent.err = true, nil
		m.cron.action = &sent
	} else {
		m.modal = modalNone
	}
	return m, m.sendCronAction(sent)
}

func (m Model) sendCronAction(a cronPending) tea.Cmd {
	api, pid := m.api, m.scope.projectID
	timeout := defaultHTTPTimeout
	if !a.request() {
		timeout = cronEnabledTimeout
	}
	return func() tea.Msg {
		// Bubble Tea supplies no context; bound the independent command lifetime.
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if a.archiving() {
			err := api.ArchiveCronDefinition(ctx, pid, CronArchiveChange{UID: a.target, ExpectedEventUID: a.expected, Actor: a.actor, Workflow: a.workflow, Restore: a.kind == cronRestore})
			return cronActionMsg{action: a, err: err, done: true}
		}
		if !a.request() {
			_, err := api.CronJobEnabled(ctx, pid, a.target, a.expected, a.actor, a.kind == cronResume, a.discard)
			return cronActionMsg{action: a, err: err, done: true}
		}
		var err error
		if a.requestUID == "" {
			// The UID is generated only after the live target still matches.
			if err = cronRequestTargetLive(ctx, api, pid, a); err == nil {
				a.requestUID, err = uid.New()
			}
		}
		if err == nil {
			err = api.RequestCron(ctx, pid, a.requestUID, a.kind, a.target, a.actor)
		}
		return cronActionMsg{action: a, err: err, done: true}
	}
}

func cronRequestTargetLive(ctx context.Context, api cronAPI, pid int64, a cronPending) error {
	if a.kind == db.CronRequestKindRun {
		read, err := api.ShowCronJob(ctx, pid, a.target)
		if err == nil && (read.Job.DefinitionEventUID != a.expected || read.Job.DeletedAt != nil || !read.Job.Definition.Enabled || read.Job.Definition.Action.Kind != "execute") {
			err = cronChanged("job")
		}
		return err
	}
	run, err := api.ShowCronRun(ctx, pid, a.target)
	if err == nil && (run.Revision != a.revision || run.Status != "running") {
		err = cronChanged("run")
	}
	return err
}

// cronActionDone ends the action, refreshes cron data, and reports the
// outcome. A request keeps an ambiguously delivered UID for explicit retry.
// A sent write that got no response or a server error has an unknown outcome:
// the daemon may have committed it.
func (m Model) cronActionDone(a cronPending, err error, sent bool) (Model, tea.Cmd) {
	apiErr, known := errors.AsType[*APIError](err)
	unknown := sent && err != nil && (!known || apiErr.Status >= 500)
	if unknown && a.requestUID != "" {
		a.inflight, a.err = false, err
		m.cron.action = &a
		return m, nil
	}
	m = m.dropCronAction()
	m.cron.events++
	m.cache.markStale()
	if err != nil {
		failure := "Could not change the job: "
		noun := map[bool]string{false: "job", true: "workflow"}[a.workflow]
		switch {
		case a.archiving() && unknown:
			failure = "The " + noun + " may have changed. Refresh and check it before retrying: "
		case a.archiving():
			failure = "Could not " + a.kind + " the " + noun + ": "
		case a.request():
			failure = "Could not submit request: "
		case unknown:
			failure = "The job may have changed. Refresh and check it before retrying: "
		}
		return m.undoNotice(failure+err.Error(), toastError)
	}
	verb := map[string]string{cronPause: "Paused ", cronResume: "Resumed ", cronArchive: "Archived ", cronRestore: "Restored ", db.CronRequestKindRun: "Requested run for ", db.CronRequestKindCancel: "Requested cancellation for "}[a.kind]
	return m.undoNotice(verb+a.name, toastSuccess)
}

func renderCronActionModal(a *cronPending) string {
	var lines []string
	switch {
	case a.request():
		title, explanation := "Request run for ", "An optional runtime may run this job now."
		if a.kind == db.CronRequestKindCancel {
			title, explanation = "Request cancellation for ", "An optional runtime may cancel this run."
		}
		lines = []string{title + truncate(sanitizeForLine(a.name), 36) + "?", "", explanation, "The request itself changes no running process.", "Dismissal cannot withdraw an accepted request."}
		if a.inflight {
			lines = append(lines, "", "Sending request…")
		} else if a.err != nil {
			lines = append(lines, "", "Response unavailable. Retry with the same request ID:", a.requestUID, truncate(sanitizeForLine(a.err.Error()), 48))
		}
	case a.archiving():
		explanation := "It leaves the lists until you press a to show archived ones."
		switch {
		case a.kind == cronRestore && a.paused:
			explanation = "It comes back paused, as it was saved."
		case a.kind == cronRestore && a.catchUp:
			explanation = "It comes back as it was saved. Missed runs follow its catch-up policy."
		case a.kind == cronRestore:
			explanation = "It comes back as it was saved."
		case a.listed:
			explanation = "It stays listed, marked archived."
		}
		lines = []string{a.dialogVerb() + " " + truncate(sanitizeForLine(a.name), 36) + "?", "", explanation}
	default:
		issues := "issues"
		if a.count == 1 {
			issues = "issue"
		}
		lines = []string{"Resume " + sanitizeForLine(a.name) + "?", "", fmt.Sprintf("Backlog at last check: %d recurring child", a.count), issues + " that came due while it was paused.", ""}
		if a.allowDiscard {
			lines = append(lines, "y resumes with the existing catch-up policy.", "d resumes and discards all missed runs up to", "when it is saved, including older backlog.")
		} else {
			lines = append(lines, "To change how missed runs are handled,", "use `kata cron job update`.")
		}
	}
	return modalBoxStyle.Render(strings.Join(lines, "\n"))
}

func cronRequestDetails(d *cronDoc, data cronData, ref cronRef) {
	if !slices.Contains(data.project.controls, "run_request") && !slices.Contains(data.project.controls, "cancel_request") {
		return
	}
	if data.requestsErr != nil {
		d.section("Requests · unavailable")
		return
	}
	var requests []db.CronRequest
	for _, request := range data.requests {
		if (ref.kind == cronJobs && request.JobUID == ref.uid) || (ref.kind == cronRuns && request.RunUID != nil && *request.RunUID == ref.uid) {
			requests = append(requests, request)
		}
	}
	d.section(fmt.Sprintf("Requests (%d)", len(requests)))
	for _, request := range requests {
		d.text(request.Kind+" · "+request.State+" · "+request.UID, cronRef{})
		d.field("Requested", request.RequestedBy+" · "+request.RequestedAt.Format("2006-01-02 15:04:05Z07:00"))
		d.field("Expires", request.ExpiresAt.Format("2006-01-02 15:04:05Z07:00"))
	}
}

// overlayCronAction keeps the confirmation's choices in the footer, below the
// dialog, and compacts the dialog when the terminal is too short for it.
func (m Model) overlayCronAction(body string) string {
	width := max(m.width, 1)
	footer := renderFooterHelpTable(m.activeModalHelpRows(), width)
	rows := m.height - lipgloss.Height(footer)
	if rows < 1 {
		return footer
	}
	// The screen already draws the dialog's choices as its own footer, above
	// the status and toast rows. Keep those rows below this footer and drop the
	// screen's copy; on a terminal too short for both, the dialog keeps the rows.
	var notices []string
	if n := cronNoticeRows(m); n > 0 && n < rows {
		all := strings.Split(body, "\n")
		notices = all[max(len(all)-n, 0):]
		body = strings.Join(all[:max(len(all)-n, 0)], "\n")
		rows -= len(notices)
	}
	full := renderCronActionModal(m.cron.action)
	var top string
	if lipgloss.Width(full) <= width && lipgloss.Height(full) <= rows {
		top = overlayModal(body, full, width, rows)
	} else {
		top = lipgloss.Place(width, rows, lipgloss.Center, lipgloss.Center, compactCronAction(m.cron.action, width, rows))
	}
	lines := strings.Split(top, "\n")
	return strings.Join(append(lines[:min(rows, len(lines))], append([]string{footer}, notices...)...), "\n")
}

// compactCronAction keeps the target, the backlog count, and what discard
// does within the available rows.
func compactCronAction(a *cronPending, width, rows int) string {
	name := sanitizeForLine(a.name)
	var lines []string
	switch {
	case a.request() && a.err != nil:
		lines = []string{"Response unavailable", "Retry request " + a.requestUID + "?"}
	case a.kind == db.CronRequestKindCancel:
		lines = []string{"Request cancellation for " + name + "?"}
	case a.request():
		lines = []string{"Request run for " + name + "?"}
	case a.archiving():
		lines = []string{a.dialogVerb() + " " + name + "?"}
		if a.kind == cronRestore && a.catchUp {
			lines = append(lines, "Missed runs follow its catch-up policy.")
		}
	default:
		lines = []string{"Resume " + name + "?", fmt.Sprintf("%d missed recurring runs", a.count)}
		if a.allowDiscard {
			lines = append(lines, "d discards every missed run")
		}
	}
	var wrapped []string
	for _, line := range lines {
		wrapped = append(wrapped, termtext.Wrap(line, width)...)
	}
	return strings.Join(wrapped[:min(rows, len(wrapped))], "\n")
}
