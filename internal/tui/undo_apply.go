package tui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// undoBacklogLookupTimeout bounds the optional backlog lookup so a slow read
// cannot use up the deadline the reopen itself needs.
var undoBacklogLookupTimeout = 2 * time.Second

// undoReopenReserve is the part of the attempt's deadline kept for the reopen
// itself; the backlog lookup only gets time beyond it.
const undoReopenReserve = 2 * time.Second

// undoBacklogLookupBudget is how long the backlog lookup may run: at most
// undoBacklogLookupTimeout, and never into the reserve for the reopen. Zero
// means too little time remains, so the lookup is skipped.
func undoBacklogLookupBudget(ctx context.Context) time.Duration {
	budget := undoBacklogLookupTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-undoReopenReserve)
	}
	return max(budget, 0)
}

// undoStatusConflict refuses to undo a close or reopen whose issue has since
// taken another status or close reason.
const undoStatusConflict = "issue status changed since the action"

// errUndoStatusMoved reports that a write changed nothing because the issue had
// already taken another status or close reason.
var errUndoStatusMoved = errors.New(undoStatusConflict)

type undoOutcome struct {
	attempt       *undoAttempt
	resp          *tuiclient.MutationResp
	ref           string
	changed       bool
	already       bool
	needsEvidence bool
	backlog       int
	conflict      string
	err           error
}

// undoOptions tunes one undo attempt. checkBacklog asks for the recurring
// backlog before undoing a close, so the user can confirm a reopen that
// delivers several children.
type undoOptions struct {
	evidenceRequired bool
	evidence         *tuiclient.CloseInput
	checkBacklog     bool
}

func (c *undoClient) undo(ctx context.Context, entry undoEntry, opts undoOptions) undoOutcome {
	evidenceRequired, evidence := opts.evidenceRequired, opts.evidence
	attempt, err := c.begin(ctx, false)
	if err != nil {
		return undoOutcome{err: err}
	}
	out := undoOutcome{attempt: attempt}
	instance, err := c.GetInstance(ctx)
	if err != nil {
		out.err = err
		return out
	}
	if instance.InstanceUID == "" || instance.InstanceUID != entry.instanceUID {
		out.conflict = "daemon instance changed"
		return out
	}
	if !reflect.DeepEqual(instance.Auth, entry.auth) {
		out.conflict = "daemon principal changed"
		return out
	}
	// A deleted issue cannot be read. Restore by UID and let changed=false
	// report that another client already restored it.
	if entry.kind == "delete" {
		out.resp, out.err = c.RestoreIssue(ctx, entry.projectID, entry.uid, entry.actor)
		return c.finishUndo(ctx, entry, out)
	}
	detail, err := c.ReadIssue(ctx, entry.projectID, entry.uid)
	if err != nil {
		out.err = err
		return out
	}
	if detail == nil || detail.Issue == nil {
		out.err = errors.New("undo preflight returned no issue")
		return out
	}
	current := detail.Issue
	out.ref = current.ShortID
	if current.QualifiedID != "" {
		out.ref = current.QualifiedID
	}
	if current.UID != entry.uid || current.ProjectID != entry.projectID ||
		(entry.projectUID != "" && current.ProjectUID != entry.projectUID) {
		out.conflict = "issue identity changed"
		return out
	}
	switch entry.kind {
	case "close", "reopen":
		if sameStatus(current, &entry.before) {
			out.already = true
			return out
		}
		if !sameStatus(current, &entry.after) {
			out.conflict = undoStatusConflict
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		if current.RecurrenceID != nil || detail.Lease != nil {
			out.conflict = "issue now has recurrence or a live lease"
			return out
		}
		if entry.kind == "reopen" && evidenceRequired && evidence == nil {
			out.needsEvidence = true
			return out
		}
		if entry.kind == "close" && opts.checkBacklog {
			// A failed, slow or skipped lookup must not block undo; only a
			// known backlog prompts.
			if budget := undoBacklogLookupBudget(ctx); budget > 0 {
				lookupCtx, cancel := context.WithTimeout(ctx, budget)
				count, err := c.ReopenBacklog(lookupCtx, entry.projectID, entry.uid)
				cancel()
				if err == nil && count > 1 {
					out.backlog = count
					return out
				}
			}
		}
		if entry.kind == "close" {
			out.resp, out.err = c.KataAPI.Reopen(ctx, entry.projectID, entry.uid, entry.actor)
		} else if evidenceRequired {
			closer, ok := c.KataAPI.(evidenceCloseAPI)
			if !ok || evidence == nil || evidence.Reason != "done" {
				out.err = errors.New("evidence-bearing done close is required")
				return out
			}
			out.resp, out.err = closer.CloseWithEvidence(
				tuiclient.SuppressIssueActionTelemetry(ctx), entry.projectID, entry.uid, *evidence,
			)
		} else {
			out.resp, out.err = c.KataAPI.Close(
				tuiclient.SuppressIssueActionTelemetry(ctx), entry.projectID, entry.uid, entry.actor,
			)
		}
	case "owner.assign":
		if equalStringPtr(current.Owner, entry.before.Owner) {
			out.already = true
			return out
		}
		if !equalStringPtr(current.Owner, entry.after.Owner) {
			out.conflict = "issue owner changed since the action"
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		owner := ""
		if entry.before.Owner != nil {
			owner = *entry.before.Owner
		}
		out.resp, out.err = c.KataAPI.Assign(ctx, entry.projectID, entry.uid, owner, entry.actor)
	case "priority.set":
		if equalInt64Ptr(current.Priority, entry.before.Priority) {
			out.already = true
			return out
		}
		if !equalInt64Ptr(current.Priority, entry.after.Priority) {
			out.conflict = "issue priority changed since the action"
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		out.resp, out.err = c.KataAPI.SetPriority(ctx, entry.projectID, entry.uid, entry.before.Priority, entry.actor)
	case "body.edit":
		if current.Body == entry.before.Body {
			out.already = true
			return out
		}
		if current.Body != entry.after.Body {
			out.conflict = "issue body changed since the action"
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		out.resp, out.err = c.KataAPI.EditBody(ctx, entry.projectID, entry.uid, entry.before.Body, entry.actor, &current.ContentRevision)
		if isRevisionConflict(out.err) {
			out.err = nil
			out.conflict = "issue body changed since the action"
			return out
		}
	case "dates":
		keys := changedDateKeys(&entry.before, &entry.after)
		if sameDates(current, &entry.before, keys) {
			out.already = true
			return out
		}
		if !sameDates(current, &entry.after, keys) {
			out.conflict = "issue dates changed since the action"
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		writer, ok := c.KataAPI.(datesAPI)
		if !ok {
			out.err = errors.New("connected client cannot edit dates")
			return out
		}
		restore := tuiclient.DatesInput{Actor: entry.actor, IfMatchRevision: entry.revision, Set: map[string]*string{}}
		for _, key := range keys {
			if value := issueDate(&entry.before, key); value != "" {
				restore.Set[key] = &value
			} else {
				restore.Set[key] = nil
			}
		}
		out.resp, out.err = writer.SetDates(ctx, entry.projectID, entry.uid, restore)
	case "label.add", "label.remove":
		present := slices.Contains(current.Labels, entry.label)
		if (entry.kind == "label.add" && !present) || (entry.kind == "label.remove" && present) {
			out.already = true
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the label edit"
			return out
		}
		if entry.kind == "label.add" {
			out.resp, out.err = c.KataAPI.RemoveLabel(ctx, entry.projectID, entry.uid, entry.label, entry.actor)
		} else {
			out.resp, out.err = c.KataAPI.AddLabel(ctx, entry.projectID, entry.uid, entry.label, entry.actor)
		}
	case "link.add":
		if entry.link == nil {
			out.err = errors.New("undo record has no created link")
			return out
		}
		links, err := c.ListLinks(ctx, entry.projectID, entry.uid)
		if err != nil {
			out.err = err
			return out
		}
		found, replaced := false, false
		for _, link := range links {
			if !sameLinkEndpoints(&link, entry.link) {
				continue
			}
			if link.ID == entry.link.ID {
				found = true
			} else {
				replaced = true
			}
		}
		if !found && !replaced {
			if entry.link.Type == "parent" && parentUID(detail.Parent) != entry.priorParent {
				out.conflict = "issue parent changed since the action"
			} else {
				out.already = true
			}
			return out
		}
		if !found || replaced {
			out.conflict = "created link changed since the action"
			return out
		}
		if current.Revision != entry.revision {
			out.conflict = "issue changed since the action"
			return out
		}
		if entry.priorParent != "" {
			out.resp, out.err = c.KataAPI.AddLink(ctx, entry.projectID, entry.uid,
				tuiclient.LinkBody{Type: "parent", ToRef: entry.priorParent, Replace: true, IfMatchRevision: entry.revision}, entry.actor)
			if isRevisionConflict(out.err) {
				out.err = nil
				out.conflict = "issue changed since the action"
				return out
			}
			if isLinkTargetGone(out.err) {
				out.err = nil
				out.conflict = "previous parent is no longer available"
				return out
			}
			if isParentCycle(out.err) {
				out.err = nil
				out.conflict = "previous parent is now below this issue"
				return out
			}
			break
		}
		remover, ok := c.KataAPI.(interface {
			RemoveLink(context.Context, int64, string, int64, string) (*tuiclient.MutationResp, error)
		})
		if !ok {
			out.err = errors.New("connected client cannot remove links")
			return out
		}
		out.resp, out.err = remover.RemoveLink(ctx, entry.projectID, entry.uid, entry.link.ID, entry.actor)
	default:
		out.err = fmt.Errorf("unsupported undo action %q", entry.kind)
		return out
	}
	return c.finishUndo(ctx, entry, out)
}

func (c *undoClient) finishUndo(ctx context.Context, entry undoEntry, out undoOutcome) undoOutcome {
	if out.err != nil {
		out.attempt.unknown = ambiguousWriteError(out.err)
		return out
	}
	if out.resp == nil {
		out.err = errors.New("undo returned no response")
		out.attempt.unknown = true
		return out
	}
	out.changed = out.resp.Changed
	if !out.changed {
		if entry.kind == "delete" {
			out.already = true
			return out
		}
		out.already, out.err = c.restoredAfterNoop(ctx, entry)
		return settleUndoNoop(out)
	}
	return out
}

// settleUndoNoop judges a write that changed nothing from the readback, giving a
// status that moved during the write the same conflict as one found before it.
func settleUndoNoop(out undoOutcome) undoOutcome {
	switch {
	case errors.Is(out.err, errUndoStatusMoved):
		out.conflict, out.err = undoStatusConflict, nil
	case out.err == nil && !out.already:
		out.err = errors.New("undo returned no change; issue still needs correction")
	}
	return out
}

func (c *undoClient) restoredAfterNoop(ctx context.Context, entry undoEntry) (bool, error) {
	detail, err := c.ReadIssue(ctx, entry.projectID, entry.uid)
	if err != nil {
		return false, err
	}
	if detail == nil || detail.Issue == nil || detail.Issue.UID != entry.uid {
		return false, errors.New("undo readback returned a different issue")
	}
	current := detail.Issue
	switch entry.kind {
	case "close", "reopen":
		return sameStatus(current, &entry.before), undoStatusMoved(current, entry)
	case "owner.assign":
		return equalStringPtr(current.Owner, entry.before.Owner), nil
	case "priority.set":
		return equalInt64Ptr(current.Priority, entry.before.Priority), nil
	case "body.edit":
		return current.Body == entry.before.Body, nil
	case "dates":
		return sameDates(current, &entry.before, changedDateKeys(&entry.before, &entry.after)), nil
	case "label.add":
		return !slices.Contains(current.Labels, entry.label), nil
	case "label.remove":
		return slices.Contains(current.Labels, entry.label), nil
	case "link.add":
		links, err := c.ListLinks(ctx, entry.projectID, entry.uid)
		if err != nil {
			return false, err
		}
		for _, link := range links {
			if sameLinkEndpoints(&link, entry.link) {
				return false, nil
			}
		}
		return entry.link != nil && (entry.link.Type != "parent" || parentUID(detail.Parent) == entry.priorParent), nil
	}
	return false, fmt.Errorf("unsupported undo action %q", entry.kind)
}

// undoStatusMoved reports a status that is neither side of the undone action.
func undoStatusMoved(current *tuiclient.Issue, entry undoEntry) error {
	if sameStatus(current, &entry.before) || sameStatus(current, &entry.after) {
		return nil
	}
	return errUndoStatusMoved
}

func ambiguousWriteError(err error) bool {
	if _, ok := errors.AsType[*tuiclient.MutationPreflightError](err); ok {
		return false
	}
	var apiErr *tuiclient.APIError
	if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
		return false
	}
	return err != nil
}

// isLinkTargetGone reports a link refused because its target was deleted or
// its project archived.
func isLinkTargetGone(err error) bool {
	apiErr, ok := errors.AsType[*tuiclient.APIError](err)
	// A mounted daemon answers a missing target with the generic not_found.
	return ok && (apiErr.Code == "issue_not_found" || apiErr.Code == "not_found" || apiErr.Code == "link_target_archived")
}

// isParentCycle reports a parent link refused because the target is now a
// descendant. The daemon codes it only as a validation error.
func isParentCycle(err error) bool {
	apiErr, ok := errors.AsType[*tuiclient.APIError](err)
	return ok && apiErr.Code == "validation" && strings.Contains(apiErr.Message, "would create a parent cycle")
}

var dateKeys = []string{api.MetadataKeyScheduledOn, api.MetadataKeyDeadlineOn}

func issueDate(i *tuiclient.Issue, key string) string {
	if key == api.MetadataKeyScheduledOn {
		return i.ScheduledOn()
	}
	return i.DeadlineOn()
}

// changedDateKeys lists the planning-date keys whose stored value differs
// between two reads of an issue.
func changedDateKeys(before, after *tuiclient.Issue) []string {
	return slices.DeleteFunc(slices.Clone(dateKeys), func(key string) bool {
		return issueDate(before, key) == issueDate(after, key)
	})
}

// sameDates reports whether a and b hold the same stored value under every key.
func sameDates(a, b *tuiclient.Issue, keys []string) bool {
	return len(keys) > 0 && !slices.ContainsFunc(keys, func(key string) bool {
		return issueDate(a, key) != issueDate(b, key)
	})
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameLinkEndpoints(a, b *tuiclient.LinkEntry) bool {
	return a != nil && b != nil && a.Type == b.Type && a.From.UID == b.From.UID && a.To.UID == b.To.UID
}

func parentUID(parent *tuiclient.IssueRef) string {
	if parent == nil {
		return ""
	}
	return parent.UID
}

func sameStatus(a, b *tuiclient.Issue) bool {
	if a == nil || b == nil || a.Status != b.Status {
		return false
	}
	if a.ClosedReason == nil || b.ClosedReason == nil {
		return a.ClosedReason == nil && b.ClosedReason == nil
	}
	return *a.ClosedReason == *b.ClosedReason
}

var _ KataAPI = (*undoClient)(nil)
