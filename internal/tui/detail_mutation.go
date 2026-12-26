package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// handleMutationKey dispatches the mutation bindings. Close/reopen and
// clear-owner fire immediately; the others open a modal and the actual
// mutation runs from handleModalKey on Enter. ok=true means the key was
// consumed.
//
// NewChild opens the new-issue form pre-wired with the current issue
// as parent. The key is consumed even before dm.issue is seeded so a
// stray N during detail load does not bleed into other bindings; if
// the issue isn't ready yet, the press becomes a no-op rather than
// triggering an unintended mutation.
func (dm detailModel) handleMutationKey(
	msg tea.KeyPressMsg, km keymap, api detailAPI,
) (detailModel, tea.Cmd, bool) {
	if next, cmd, ok := dm.handleStatusKey(msg, km, api); ok {
		return next, cmd, true
	}
	if km.NewChild.matches(msg) {
		if dm.issue == nil {
			return dm, nil, true
		}
		dm.status = ""
		dm.opens = openInputMsg{kind: inputNewIssueForm, parentShortID: new(dm.issue.ShortID)}
		return dm, sendMsg(dm.opens), true
	}
	return dm.handleModalOpenKey(msg, km)
}

// handleStatusKey routes the keys that don't open a modal: close,
// clear-owner. Each fires a single mutation immediately. Reopen is routed by
// Model, which confirms a recurring backlog first.
func (dm detailModel) handleStatusKey(
	msg tea.KeyPressMsg, km keymap, api detailAPI,
) (detailModel, tea.Cmd, bool) {
	switch {
	case km.Close.matches(msg):
		return dm, dm.dispatchClose(api), true
	case km.ClearOwner.matches(msg):
		return dm, dm.dispatchAssign(api, ""), true
	}
	return dm, nil, false
}

// handleModalOpenKey routes the keys that open a panel-local prompt
// (M3b shell). Each binding emits openInputMsg so Model.openInput
// constructs the inputState centrally; dm itself holds no input
// state any more (M3b retired dm.modal).
func (dm detailModel) handleModalOpenKey(
	msg tea.KeyPressMsg, km keymap,
) (detailModel, tea.Cmd, bool) {
	var kind inputKind
	switch {
	case km.AddLabel.matches(msg):
		kind = inputLabelPrompt
	case km.RemoveLabel.matches(msg):
		kind = inputRemoveLabelPrompt
	case km.AssignOwner.matches(msg):
		kind = inputOwnerPrompt
	case km.TimedAssignment.matches(msg):
		kind = inputAssignmentTTLPrompt
	case km.SetParent.matches(msg):
		kind = inputParentPrompt
	case km.AddBlocker.matches(msg):
		kind = inputBlockerPrompt
	case km.AddLink.matches(msg):
		kind = inputLinkPrompt
	case km.SetPriority.matches(msg):
		kind = inputPriorityPrompt
	default:
		return dm, nil, false
	}
	dm.status = ""
	dm.opens = openInputMsg{kind: kind}
	return dm, sendMsg(dm.opens), true
}

// dispatchPanelPromptCommit routes a panel-local prompt's committed
// buffer through the right detail-side dispatcher. Called from
// Model.commitInput when the active input is one of the M3b prompt
// kinds. Parse failures (e.g., non-numeric blocker) surface as a
// status hint via the existing parseFailedCmd path.
//
// dm is returned for shape-consistency with other detail handlers,
// even though no dm field is mutated (the dispatch is purely a
// command).
func (dm detailModel) dispatchPanelPromptCommit(
	api detailAPI, kind inputKind, buf string, replaceRevision int64,
) (detailModel, tea.Cmd) {
	switch kind {
	case inputLabelPrompt:
		return dm, dm.dispatchLabel(api, buf, true)
	case inputRemoveLabelPrompt:
		return dm, dm.dispatchLabel(api, buf, false)
	case inputOwnerPrompt:
		return dm, dm.dispatchAssign(api, buf)
	case inputAssignmentTTLPrompt:
		return dm, dm.dispatchTimedAssignment(api, buf)
	case inputParentPrompt:
		return dm, dm.dispatchLink(api, "parent", buf, replaceRevision)
	case inputBlockerPrompt:
		return dm, dm.dispatchLink(api, "blocks", buf, 0)
	case inputLinkPrompt:
		return dm, dm.dispatchLink(api, "related", buf, 0)
	case inputPriorityPrompt:
		return dm, dm.dispatchSetPriority(api, buf)
	}
	return dm, nil
}

// applyMutation handles mutationDoneMsg arriving back at the detail
// view. Success seeds a status hint and dispatches a single-issue
// refetch (so the body, comments, events, and links reflect the new
// state); failure surfaces an error toast in dm.status.
//
// Messages with origin != "detail" or gen != dm.gen are dropped: a list
// mutation that completed after the user opened detail must not steal
// the detail status line, and a detail mutation in flight when the user
// jumped or popped must not refetch the now-stale issue.
func (dm detailModel) applyMutation(
	m mutationDoneMsg, api detailAPI,
) (detailModel, tea.Cmd) {
	var applied bool
	dm, applied = dm.applyMutationState(m)
	if !applied {
		return dm, nil
	}
	cmd := dm.afterMutation(m, api)
	return dm, cmd
}

// afterMutation reports an accepted refusal or refreshes after a success.
func (dm *detailModel) afterMutation(m mutationDoneMsg, api detailAPI) tea.Cmd {
	if m.err != nil {
		return reportShownError(api, m.kind)
	}
	return dm.refetch(api)
}

// applyMutationState applies the generation-guarded, user-visible portion of
// a detail mutation completion without dispatching its follow-up refetch. The
// search detail snapshot uses the same transition so cancellation can combine
// fresher fetched content with mutation status and errors that arrived while
// the search was active.
func (dm detailModel) applyMutationState(m mutationDoneMsg) (detailModel, bool) {
	if m.origin != "detail" || m.gen != dm.gen {
		return dm, false
	}
	if m.err != nil {
		dm.err = m.err
		dm.status = errorStyle.Render(
			fmt.Sprintf("%s failed: %s", m.kind, m.err.Error()),
		)
		return dm, true
	}
	dm.status = mutationSuccessText(m, dm.issue)
	return dm, true
}

// successTemplates keeps mutation success and repeat failure text together.
var successTemplates = map[string]struct{ success, failure string }{
	"close":             {success: "closed #%s"},
	"reopen":            {success: "reopened #%s"},
	"label.add":         {success: "added label to #%s"},
	"label.remove":      {success: "removed label from #%s"},
	"owner.assign":      {success: "assigned #%s"},
	"owner.clear":       {success: "unassigned #%s"},
	"assignment.timed":  {success: "assigned #%s for a limited time"},
	"link.parent":       {success: "linked #%s"},
	"link.blocks":       {success: "linked #%s"},
	"link.relates":      {success: "linked #%s"},
	"body.edit":         {success: "updated body of #%s"},
	"comment.add":       {success: "added comment to #%s"},
	"priority.set":      {success: "set priority of #%s"},
	"priority.clear":    {success: "cleared priority of #%s"},
	"dates":             {success: "updated dates of #%s"},
	"attachment.add":    {success: "attached file to #%s"},
	"attachment.save":   {success: "saved attachment of #%s"},
	"attachment.unlink": {success: "unlinked attachment from #%s"},
	"recurrence.start":  {success: "started repeat of #%s", failure: "Could not start repeat: %s"},
	"recurrence.change": {success: "changed repeat of #%s", failure: "Could not change repeat: %s"},
	"recurrence.stop":   {success: "stopped repeat of #%s", failure: "Could not stop repeat: %s"},
}

// mutationSuccessText is the per-kind toast for a successful mutation.
// The issue short_id is read off dm.issue because the resp may not
// carry it (the daemon's mutation envelope embeds the issue, but the
// test fakes don't always populate that — and dm.issue is
// authoritative).
func mutationSuccessText(m mutationDoneMsg, iss *tuiclient.Issue) string {
	ref := ""
	if iss != nil {
		ref = iss.ShortID
	}
	if m.resp != nil && m.resp.Issue != nil && m.resp.Issue.ShortID != "" {
		ref = m.resp.Issue.ShortID
	}
	if tpl, ok := successTemplates[m.kind]; ok && (m.resp == nil || m.resp.Changed || !strings.HasPrefix(m.kind, "recurrence.")) {
		return fmt.Sprintf(tpl.success, ref)
	}
	return ""
}

// refetch re-fetches the issue and the three tabs so a retained detail model
// can converge with daemon state after either a mutation or snapshot restore.
// The four fetches run in parallel; dm.gen lets a later open/jump reject them.
// Before the first issue response arrives, the original read ref is reused.
func (dm *detailModel) refetch(api detailAPI) tea.Cmd {
	ref := dm.readRef
	if dm.issue != nil {
		ref = dm.issue.ShortID
	}
	if ref == "" {
		return nil
	}
	return dm.fetchDetail(api, ref)
}

// dispatchClose returns a tea.Cmd that calls api.Close and reports the
// result via mutationDoneMsg. Returns nil if the issue isn't seeded.
// origin="detail" + gen route the response back to dm.applyMutation.
func (dm detailModel) dispatchClose(api detailAPI) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.Close(ctx, pid, ref, actor)
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: "close", resp: resp, err: err,
		}
	}
}

// dispatchLabel routes to AddLabel or RemoveLabel by add/!add.
func (dm detailModel) dispatchLabel(
	api detailAPI, label string, add bool,
) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		var (
			resp *tuiclient.MutationResp
			err  error
			kind string
		)
		if add {
			resp, err = api.AddLabel(ctx, pid, ref, label, actor)
			kind = "label.add"
		} else {
			resp, err = api.RemoveLabel(ctx, pid, ref, label, actor)
			kind = "label.remove"
		}
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: kind, resp: resp, err: err,
		}
	}
}

// dispatchAssign calls Assign with the given owner. Empty owner is the
// clear case; the client routes that to /actions/unassign automatically.
func (dm detailModel) dispatchAssign(api detailAPI, owner string) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	kind := "owner.assign"
	if owner == "" {
		kind = "owner.clear"
	}
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.Assign(ctx, pid, ref, owner, actor)
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: kind, resp: resp, err: err,
		}
	}
}

func (dm detailModel) dispatchTimedAssignment(api detailAPI, value string) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	timeout, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || timeout < time.Minute || timeout > 24*time.Hour || timeout%time.Second != 0 {
		return func() tea.Msg {
			return mutationDoneMsg{
				origin: "detail", gen: dm.gen, kind: "assignment.timed",
				err: fmt.Errorf("duration must be a whole number of seconds from 1m through 24h"),
			}
		}
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), tuiclient.ClaimTimedAssignmentTimeout)
		defer cancel()
		resp, err := api.ClaimTimedAssignment(ctx, pid, ref, actor, timeout)
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: "assignment.timed", resp: resp, err: err,
		}
	}
}

// dispatchLink calls AddLink with the given type and a string target.
// The target is trimmed and a leading "#" is stripped so users can
// type "#abc4" or "abc4" interchangeably; an empty trimmed input
// surfaces as a parse error. The daemon enforces the type vocabulary
// and the ref shape, so we don't pre-validate the short_id format
// here.
func (dm detailModel) dispatchLink(
	api detailAPI, linkType, target string, replaceRevision int64,
) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	toRef := strings.TrimPrefix(strings.TrimSpace(target), "#")
	if toRef == "" {
		return parseFailedCmd(linkType, target, dm.gen)
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	kind := "link." + linkType
	if linkType == "related" {
		kind = "link.relates"
	}
	// A non-zero replaceRevision is a parent swap the user confirmed.
	// The typed issue is the blocker of the open one, not the other way round.
	body := tuiclient.LinkBody{Type: linkType, ToRef: toRef, Incoming: linkType == "blocks",
		Replace: replaceRevision != 0, IfMatchRevision: replaceRevision}
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.AddLink(ctx, pid, ref, body, actor)
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: kind, resp: resp, err: err,
		}
	}
}

// changesParent reports whether typed names something other than the current
// parent. A bare "#" names nothing.
func changesParent(childProject string, parent *tuiclient.IssueRef, typed string) bool {
	if parent == nil {
		return false
	}
	ref, _ := normalizeParentRef(typed)
	return ref != "" && ref != parentRefFrom(childProject, parent) && ref != parent.QualifiedID && ref != parent.UID
}

// parentRefFrom names parent as a ref typed on child resolves it: a bare
// short ID means child's project, so a parent elsewhere stays qualified.
func parentRefFrom(childProject string, parent *tuiclient.IssueRef) string {
	parentProject, _, _ := strings.Cut(parent.QualifiedID, "#")
	if parentProject == childProject {
		return parent.ShortID
	}
	return parent.QualifiedID
}

// dispatchSetPriority parses the priority prompt buffer. "-" clears,
// "0".."4" sets. Mirrors the CLI's parseEditPriority shape so the two
// surfaces accept the same input. Bad input surfaces as a parse error
// via the same parseFailedCmd path the link prompt uses.
func (dm detailModel) dispatchSetPriority(
	api detailAPI, buf string,
) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	trimmed := strings.TrimSpace(buf)
	var (
		priority *int64
		kind     = "priority.set"
	)
	if trimmed == "-" {
		kind = "priority.clear"
	} else {
		n, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || n < 0 || n > 4 {
			return parsePriorityFailedCmd(buf, dm.gen)
		}
		priority = &n
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	return func() tea.Msg {
		ctx, cancel := tuiclient.RequestContext(api)
		defer cancel()
		resp, err := api.SetPriority(ctx, pid, ref, priority, actor)
		return mutationDoneMsg{
			origin: "detail", gen: gen, kind: kind, resp: resp, err: err,
		}
	}
}

// parsePriorityFailedCmd is the priority-prompt analog of parseFailedCmd:
// surfaces a parse error through the standard mutationDoneMsg path so
// the detail status line picks it up.
func parsePriorityFailedCmd(input string, gen int64) tea.Cmd {
	return func() tea.Msg {
		return mutationDoneMsg{
			origin: "detail",
			gen:    gen,
			kind:   "priority.set",
			err:    fmt.Errorf("parse %q failed: expected 0..4 or '-' to clear", input),
		}
	}
}

// parseFailedCmd surfaces a parse error as a synthetic mutationDoneMsg
// so the standard error-handling path renders the status line. gen is
// captured so the parse-error toast respects the same scoping rule as
// real mutations.
func parseFailedCmd(kind, input string, gen int64) tea.Cmd {
	return func() tea.Msg {
		return mutationDoneMsg{
			origin: "detail",
			gen:    gen,
			kind:   "link." + kind,
			err:    fmt.Errorf("parse %q failed: expected a short_id (e.g. abc4)", input),
		}
	}
}
