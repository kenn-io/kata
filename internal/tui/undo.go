package tui

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

const undoLimit = 20

// undoHistory belongs to one connected TUI session. Entries are ordered by
// completed writes, oldest first.
type undoHistory struct {
	entries  []undoEntry
	boundary string
	nextID   uint64
}

func (h *undoHistory) push(entry undoEntry) {
	h.nextID++
	entry.id = h.nextID
	h.entries = append(h.entries, entry)
	if len(h.entries) > undoLimit {
		h.entries = h.entries[len(h.entries)-undoLimit:]
	}
}

func (h *undoHistory) clear(reason string) {
	h.entries = nil
	h.boundary = reason
}

func (m Model) recordUndoAttempt(mut mutationDoneMsg) Model {
	if mut.resp == nil || undoAttemptOf(mut.resp) == nil {
		return m
	}
	attempt := undoAttemptOf(mut.resp)
	attempt.complete()
	if m.api != attempt.client || m.staleConnMsg(mut.connGen) {
		return m
	}
	switch {
	case attempt.unknown:
		m.advanceMutationEpoch()
		m.undoHistory.clear("previous action's outcome is unknown")
	case attempt.boundary != "":
		m.advanceMutationEpoch()
		m.undoHistory.clear(attempt.boundary)
	case mut.err == nil && attempt.entry != nil:
		m.advanceMutationEpoch()
		m.rebasePeerUndoRevision(*attempt.entry, attempt.entry.after.Revision-attempt.entry.before.Revision)
		m.undoHistory.push(*attempt.entry)
	}
	return m
}

type undoEntry struct {
	id          uint64
	kind        string
	uid         string
	projectID   int64
	projectUID  string
	actor       string
	instanceUID string
	auth        tuiclient.AuthInfo
	before      tuiclient.Issue
	after       tuiclient.Issue
	revision    int64
	link        *tuiclient.LinkEntry
	// priorParent is the UID of the parent a new parent link replaced.
	priorParent string
	label       string
}

type undoDoneMsg struct {
	connGen uint64
	entryID uint64
	formGen int64
	outcome undoOutcome
}

func (m Model) startUndo() (Model, tea.Cmd) {
	if m.undoInFlight {
		return m.undoNotice("undo already in progress", toastInfo)
	}
	if m.reopenLookupPending {
		return m.undoNotice("reopen already in progress", toastInfo)
	}
	if len(m.undoHistory.entries) == 0 {
		message := "nothing to undo"
		if m.undoHistory.boundary != "" {
			message = "nothing to undo: " + m.undoHistory.boundary
		}
		return m.undoNotice(message, toastInfo)
	}
	_, ok := m.api.(*undoClient)
	if !ok {
		return m.undoNotice("undo unavailable for this connection", toastError)
	}
	if !m.mutationAllowed(true) {
		return m.undoNotice("undo unavailable with current permissions", toastError)
	}
	return m.runUndo(undoOptions{evidenceRequired: m.closeRequiresEvidence, checkBacklog: true}, 0)
}

// runUndo undoes the latest history entry. A non-zero wantEntryID names the
// entry a confirmation was shown for; if another entry is now latest, nothing runs.
func (m Model) runUndo(opts undoOptions, wantEntryID uint64) (Model, tea.Cmd) {
	client, ok := m.api.(*undoClient)
	if !ok || len(m.undoHistory.entries) == 0 {
		return m.undoNotice("undo action is no longer available", toastError)
	}
	entry := m.undoHistory.entries[len(m.undoHistory.entries)-1]
	if wantEntryID != 0 && entry.id != wantEntryID {
		return m.undoNotice("undo action is no longer available", toastError)
	}
	m.undoInFlight = true
	connGen := m.connGen
	return m, func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(client)
		defer cancel()
		return undoDoneMsg{connGen: connGen, entryID: entry.id, outcome: client.undo(ctx, entry, opts)}
	}
}

func (m Model) handleUndoDone(msg undoDoneMsg) (Model, tea.Cmd) {
	if msg.outcome.attempt != nil {
		msg.outcome.attempt.complete()
	}
	if m.staleConnMsg(msg.connGen) {
		return m, nil
	}
	m.undoInFlight = false
	formMatches := msg.formGen != 0 && m.input.kind == inputCloseForm && m.input.formGen == msg.formGen && m.undoCloseEntryID == msg.entryID
	if len(m.undoHistory.entries) == 0 || m.undoHistory.entries[len(m.undoHistory.entries)-1].id != msg.entryID {
		return m, nil
	}
	out := msg.outcome
	entry := m.undoHistory.entries[len(m.undoHistory.entries)-1]
	target := m.undoTarget(entry, out)
	if out.conflict == "daemon principal changed" || out.conflict == "daemon instance changed" {
		m.undoHistory.clear(out.conflict)
		if formMatches {
			m.input = inputState{}
			m.undoCloseEntryID = 0
		}
		return m.undoNotice("cannot undo "+target+": "+out.conflict, toastError)
	}
	if formMatches {
		m.input.saving = false
		if out.err != nil && (out.attempt == nil || !out.attempt.unknown) {
			m.input.err = "undo failed: " + out.err.Error()
			return m, nil
		}
		m = m.settleUndoCloseForm(out)
	}
	switch {
	case out.needsEvidence:
		return m.openUndoCloseForm(), nil
	case out.backlog > 1:
		return m.promptReopenBacklog(reopenPrompt{ref: target, count: out.backlog, undoEntryID: entry.id}), nil
	case out.conflict != "":
		m.undoHistory.entries = m.undoHistory.entries[:len(m.undoHistory.entries)-1]
		return m.undoNotice("skipped undo for "+target+": "+out.conflict, toastError)
	case out.attempt != nil && out.attempt.unknown:
		m.advanceMutationEpoch()
		m.undoHistory.clear("undo outcome is unknown")
		m, refresh := m.refreshAfterUndo(entry, nil)
		m, notice := m.undoNotice("undo outcome unknown; refreshed issue state", toastError)
		return m, combineCmds(notice, refresh)
	case out.err != nil:
		return m.undoNotice("undo failed for "+target+": "+out.err.Error(), toastError)
	case out.already:
		m.advanceMutationEpoch()
		m.undoHistory.entries = m.undoHistory.entries[:len(m.undoHistory.entries)-1]
		m, refresh := m.refreshAfterUndo(entry, nil)
		m, notice := m.undoNotice(target+" already restored; no change made", toastInfo)
		return m, combineCmds(notice, refresh)
	case out.changed:
		m.advanceMutationEpoch()
		m.undoHistory.entries = m.undoHistory.entries[:len(m.undoHistory.entries)-1]
		m.rebaseUndoRevisions(entry, out.resp)
		m, refresh := m.refreshAfterUndo(entry, out.resp)
		m, notice := m.undoNotice("undid "+entry.kind+" on "+target, toastInfo)
		return m, combineCmds(notice, refresh)
	default:
		return m.undoNotice("undo made no change", toastInfo)
	}
}

// settleUndoCloseForm closes the undo-close form once its undo is decided. It
// stays open with the typed text when someone else closed the task first.
func (m Model) settleUndoCloseForm(out undoOutcome) Model {
	switch {
	case out.already || out.conflict == undoStatusConflict:
		m.input.err = closeRepeatedMessage
	case out.changed || out.conflict != "" || (out.attempt != nil && out.attempt.unknown):
		m.input = inputState{}
		m.undoCloseEntryID = 0
	}
	return m
}

func (m Model) undoTarget(entry undoEntry, out undoOutcome) string {
	ref := out.ref
	if ref == "" {
		ref = entry.before.ShortID
	}
	if ref == "" {
		ref = entry.uid
	}
	if entry.before.QualifiedID != "" && out.ref == "" {
		return entry.before.QualifiedID
	}
	if project := m.projectsByID[entry.projectID]; project != "" && ref != entry.uid && !strings.Contains(ref, "#") {
		return project + "#" + ref
	}
	if ref != entry.uid && !strings.Contains(ref, "#") {
		return "#" + ref
	}
	return ref
}

func (m Model) refreshAfterUndo(entry undoEntry, resp *tuiclient.MutationResp) (Model, tea.Cmd) {
	if m.cache != nil {
		m.cache.markStale()
	}
	cmds := []tea.Cmd{m.fetchInitial()}
	if m.attentionVisible() {
		var refresh tea.Cmd
		m, refresh = m.reloadAttention()
		cmds = append(cmds, refresh)
	}
	if m.detail.issue != nil && (entry.kind == "delete" || m.detail.issue.UID == entry.uid ||
		(entry.link != nil && (m.detail.issue.UID == entry.link.From.UID || m.detail.issue.UID == entry.link.To.UID)) ||
		m.detail.issue.UID == entry.priorParent) {
		if m.detail.issue.UID == entry.uid && resp != nil && resp.Issue != nil {
			m.detail.issue = mergeUndoIssue(m.detail.issue, resp.Issue, entry)
		}
		floor := nextDetailFetchRequestSeq.Load() + 1
		m.detail.fetchSeq.issue = max(m.detail.fetchSeq.issue, floor)
		m.detail.fetchSeq.comments = max(m.detail.fetchSeq.comments, floor)
		m.detail.fetchSeq.events = max(m.detail.fetchSeq.events, floor)
		m.detail.fetchSeq.links = max(m.detail.fetchSeq.links, floor)
		cmds = append(cmds, m.detail.refetch(m.api))
	}
	if ((entry.kind == "delete" && entry.projectID != 0) || entry.kind == "label.add" || entry.kind == "label.remove") && m.projectLabels != nil {
		if _, exists := m.projectLabels.byProject[entry.projectID]; exists {
			var refresh tea.Cmd
			m, refresh = m.dispatchLabelFetch(entry.projectID)
			cmds = append(cmds, refresh)
		}
	}
	return m, tea.Batch(cmds...)
}

func mergeUndoIssue(current, updated *tuiclient.Issue, entry undoEntry) *tuiclient.Issue {
	merged := *current
	// Fields an earlier change left stale keep their old revision until the
	// refetch, so a confirmation that names them is refused.
	if current.Revision == entry.revision {
		merged.Revision = updated.Revision
	}
	merged.UpdatedAt = updated.UpdatedAt
	switch entry.kind {
	case "close", "reopen":
		merged.Status, merged.ClosedReason, merged.ClosedAt = updated.Status, updated.ClosedReason, updated.ClosedAt
	case "owner.assign":
		merged.Owner = updated.Owner
	case "priority.set":
		merged.Priority = updated.Priority
	case "body.edit":
		merged.Body = updated.Body
	case "dates":
		merged.Metadata = updated.Metadata
	case "label.add":
		merged.Labels = slices.DeleteFunc(slices.Clone(merged.Labels), func(label string) bool { return label == entry.label })
	case "label.remove":
		if !slices.Contains(merged.Labels, entry.label) {
			merged.Labels = append(slices.Clone(merged.Labels), entry.label)
			slices.Sort(merged.Labels)
		}
	default:
		// No field to merge, so the view keeps its old revision: a confirmation
		// made before the refetch is refused instead of acting on stale fields.
		return current
	}
	return &merged
}

func (m Model) undoNotice(message string, level toastLevel) (Model, tea.Cmd) {
	m.toast = &toast{text: message, level: level, expiresAt: m.toastNow().Add(toastNoBindingTTL)}
	return m, toastExpireCmd(toastNoBindingTTL)
}

func (m Model) openUndoCloseForm() Model {
	entry := m.undoHistory.entries[len(m.undoHistory.entries)-1]
	m = m.openCloseForm(formTarget{projectID: entry.projectID, issueShortID: entry.uid, origin: "undo"}, entry.after.Attachments())
	m.undoCloseEntryID = entry.id
	m.input.title = "undo reopen — complete as done"
	for i := range m.input.fields {
		if m.input.fields[i].id == fieldCloseReason {
			m.input.fields[i].radio.choices = []string{"done"}
			break
		}
	}
	return m
}

func (m Model) dispatchUndoEvidenceClose(in tuiclient.CloseInput) (Model, tea.Cmd) {
	if len(m.undoHistory.entries) == 0 || m.undoHistory.entries[len(m.undoHistory.entries)-1].id != m.undoCloseEntryID {
		m.input.err = "undo action is no longer available"
		return m, nil
	}
	client, ok := m.api.(*undoClient)
	if !ok {
		m.input.err = "undo unavailable for this connection"
		return m, nil
	}
	entry := m.undoHistory.entries[len(m.undoHistory.entries)-1]
	in.Actor = entry.actor
	in.Reason = "done"
	m.input.saving = true
	m.input.err = ""
	m.undoInFlight = true
	connGen, formGen := m.connGen, m.input.formGen
	return m, func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(client)
		defer cancel()
		return undoDoneMsg{connGen: connGen, entryID: entry.id, formGen: formGen,
			outcome: client.undo(ctx, entry, undoOptions{evidenceRequired: true, evidence: &in})}
	}
}

func undoExpectedRevision(entry undoEntry) (int64, bool) {
	switch entry.kind {
	case "close", "reopen", "owner.assign", "dates":
		return entry.revision + 1, true
	case "priority.set", "label.add", "label.remove", "link.add":
		delta := entry.after.Revision - entry.before.Revision
		return entry.revision + delta, delta == 0 || delta == 1
	default:
		return entry.revision, true
	}
}

func linkPeerUID(entry undoEntry) string {
	if entry.link == nil {
		return ""
	}
	if entry.link.From.UID == entry.uid {
		return entry.link.To.UID
	}
	if entry.link.To.UID == entry.uid {
		return entry.link.From.UID
	}
	return ""
}

func (m *Model) rebasePeerUndoRevision(entry undoEntry, delta int64) {
	if entry.kind != "link.add" || delta != 1 {
		return
	}
	// A parent swap also bumps the parent it drops or restores.
	for _, peerUID := range []string{linkPeerUID(entry), entry.priorParent} {
		if peerUID == "" || peerUID == entry.uid {
			continue
		}
		for i := len(m.undoHistory.entries) - 1; i >= 0; i-- {
			older := &m.undoHistory.entries[i]
			if older.instanceUID == entry.instanceUID && older.uid == peerUID {
				older.revision += delta
				break
			}
		}
	}
}

func (m *Model) rebaseUndoRevisions(entry undoEntry, resp *tuiclient.MutationResp) {
	if resp == nil || resp.Issue == nil {
		return
	}
	wantRevision, ok := undoExpectedRevision(entry)
	if !ok || resp.Issue.Revision != wantRevision {
		return
	}
	for i := range m.undoHistory.entries {
		older := &m.undoHistory.entries[i]
		if older.instanceUID != entry.instanceUID || older.projectID != entry.projectID || older.uid != entry.uid {
			continue
		}
		if older.revision == entry.before.Revision {
			older.revision = resp.Issue.Revision
		}
		// Restoring a parent recreates its link under a new ID.
		if sameLinkEndpoints(older.link, resp.Link) {
			older.link = resp.Link
		}
	}
	m.rebasePeerUndoRevision(entry, resp.Issue.Revision-entry.revision)
}
