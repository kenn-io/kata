package db

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"sort"
	"time"

	"go.kenn.io/kata/internal/metadata"
)

// FoldEvents applies events in deterministic HLC order and returns the resulting
// replay projection.
func FoldEvents(events []FoldEvent) FoldProjection {
	p := FoldProjection{
		CronRuns:        map[string]FoldCronRun{},
		CronJobs:        map[string]FoldCronJob{},
		CronWorkflows:   map[string]FoldCronWorkflow{},
		Issues:          map[string]FoldIssue{},
		Comments:        map[string]FoldComment{},
		Labels:          map[FoldLabelKey]FoldElementState{},
		Links:           map[FoldLinkKey]FoldElementState{},
		IssueMetadata:   map[string]jsontext.Value{},
		ProjectMetadata: map[string]jsontext.Value{},
	}
	ordered := append([]FoldEvent(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return CompareClock(ClockOf(ordered[i]), ClockOf(ordered[j])) < 0
	})
	// A destination cursor can start after creation. Seed its first available
	// move snapshot before replaying deltas, including deltas preceding the move.
	// The snapshot is a baseline rather than a later content edit.
	baselines := map[string]bool{}
	for _, e := range ordered {
		if e.Type == "issue.created" || e.Type == "issue.snapshot" {
			if e.IssueUID != "" {
				baselines[e.IssueUID] = true
			}
		}
	}
	for _, e := range ordered {
		payload := PayloadMap(e.Payload)
		uid := e.IssueUID
		if uid == "" || baselines[uid] {
			continue
		}
		if e.Type == "issue.moved" {
			if raw := payload["snapshot"]; len(raw) > 0 {
				snapshot := e
				snapshot.Type, snapshot.Payload = "issue.snapshot", raw
				snapshot.ProjectUID, _ = stringValue(payload["to_project_uid"])
				snapshot.HLCPhysicalMS, snapshot.HLCCounter = 0, 0
				p.applyIssueCreated(snapshot)
				baselines[uid] = true
			}
		}
	}
	for _, e := range ordered {
		p.Apply(e)
	}
	p.restoreImportedCloses(ordered)
	p.parentsByChild = nil
	return p
}

// Apply folds one event into the projection.
func (p *FoldProjection) Apply(e FoldEvent) {
	if e.Type == "cron.run.observed" || e.Type == "cron.run.snapshot" {
		p.applyCronRun(e)
		return
	}
	if IsCronDefinitionEvent(e.Type) {
		p.applyCronDefinition(e)
		return
	}
	payload := PayloadMap(e.Payload)
	switch e.Type {
	case "issue.created", "issue.snapshot":
		p.applyIssueCreated(e)
	case "issue.updated":
		p.applyIssueUpdated(e, payload)
	case RepeatedImportEventType:
		p.applyIssueRestated(e)
	case "issue.assigned", "issue.unassigned":
		p.applyOwner(e, payload)
	case "issue.assignment_renewed":
		p.applyAssignmentRenewed(e, payload)
	case "issue.assignment_expired":
		p.applyAssignmentExpired(e, payload)
	case "issue.priority_set", "issue.priority_cleared":
		p.applyPriority(e, payload)
	case "issue.closed":
		p.applyClosed(e, payload)
	case "issue.reopened":
		p.applyReopened(e, payload)
	case "issue.soft_deleted":
		p.applyDeleted(e, payload)
	case "issue.restored":
		p.applyRestored(e, payload)
	case "issue.commented":
		p.applyComment(e, payload)
	case "issue.comment_edited":
		p.applyCommentEdited(e, payload)
	case "issue.labeled":
		p.applyLabel(e, payload, true)
	case "issue.unlabeled":
		p.applyLabel(e, payload, false)
	case "issue.linked":
		p.applyLinkEvent(e, payload, true)
	case "issue.unlinked":
		p.applyLinkEvent(e, payload, false)
	case "issue.links_changed":
		p.applyLinksChanged(e, payload)
	case "issue.moved":
		p.applyMoved(e, payload)
	case "issue.metadata_updated":
		uid := e.IssueUID
		if uid != "" {
			p.IssueMetadata[uid] = applyMetadataDiff(p.IssueMetadata[uid], payload["diff"], metadata.IssueRegistry)
			p.touchIssue(uid, issueUpdatedAt(e, payload))
		}
	case "project.metadata_updated":
		if e.ProjectUID != "" {
			p.ProjectMetadata[e.ProjectUID] = applyCronProjectMetadataDiff(p.ProjectMetadata[e.ProjectUID], stripLegacyInboxRoleFromDiff(payload["diff"]))
		}
	case "project.author_rewritten":
		p.applyAuthorRewritten(e, payload)
	case "project.cron_runs_pruned":
		// Local retention audit record, not replicated projection state.
		return
	case "project.federation_enabled":
		if e.ProjectUID != "" && len(payload["metadata"]) > 0 && string(payload["metadata"]) != "null" {
			p.ProjectMetadata[e.ProjectUID] = applyCronProjectMetadataBaseline(p.ProjectMetadata[e.ProjectUID], stripLegacyInboxRoleFromMetadata(p.ProjectMetadata[e.ProjectUID], payload["metadata"]))
		}
	case "claim.acquired", "claim.released", "claim.expired", "claim.force_released", "claim.violated":
		// Claim events are federation audit records, not issue projection state.
		return
	case "issue.external_root_bound", "issue.external_root_paused",
		"issue.external_root_resumed", "issue.external_root_unbound",
		"issue.external_comment_resolved", "issue.external_field_conflicted",
		"issue.external_field_resolved":
		// Bridge events are issue-scoped audit records. The receiving side keeps
		// its own connector state and must not project these onto native content.
		return
	}
}

func (p *FoldProjection) applyIssueCreated(e FoldEvent) {
	var in IssueDocumentPayload
	_ = json.Unmarshal(e.Payload, &in)
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	if issue.UID == "" {
		issue.UID = uid
	}
	if issue.ShortID == "" {
		issue.ShortID = in.ShortID
	}
	if issue.Author == "" {
		issue.Author = in.Author
	}
	if issue.CreatedAt == "" {
		issue.CreatedAt = in.CreatedAt
	}
	if issue.CreatedAt == "" {
		issue.CreatedAt = e.CreatedAt
	}
	if in.UpdatedAt != "" {
		issue.UpdatedAt = in.UpdatedAt
	} else if issue.UpdatedAt == "" {
		issue.UpdatedAt = issue.CreatedAt
	}
	issue.Title = in.Title
	issue.Body = in.Body
	issue.Owner = cloneStringPtr(in.Owner)
	setFoldAssignmentExpiry(&issue, in.AssignmentExpiresOn)
	issue.Priority = cloneInt64Ptr(in.Priority)
	wasClosed := issue.Status == "closed"
	setFoldStatus(&issue, in.Status, e, false)
	if e.Type == "issue.snapshot" && in.Status == "closed" {
		if in.EffectiveCloseUID != "" || !wasClosed {
			issue.baselineCloseUID = in.EffectiveCloseUID
		}
	} else if in.Status != "closed" {
		issue.baselineCloseUID = BaselineNoEffectiveClose
	}
	issue.ClosedReason = cloneStringPtr(in.ClosedReason)
	issue.ClosedAt = cloneStringPtr(in.ClosedAt)
	clearOpenIssueCloseFields(&issue)
	issue.DeletedAt = cloneStringPtr(in.DeletedAt)
	if e.Type == "issue.snapshot" && issue.ProjectUID != "" && issue.ProjectUID != e.ProjectUID && in.ShortID != "" {
		// A snapshot that relocates the issue carries the short ID the hub gave
		// it there, as an applied move's to_short_id does.
		issue.ShortID = in.ShortID
	}
	issue.ProjectUID = e.ProjectUID
	p.Issues[uid] = issue
	if len(in.Metadata) > 0 && string(in.Metadata) != "null" {
		p.IssueMetadata[uid] = canonicalJSON(in.Metadata)
	}
	for _, label := range in.Labels {
		p.Labels[FoldLabelKey{IssueUID: uid, Label: label}] = FoldElementState{Present: true, Clock: ClockOf(e)}
	}
	for _, link := range in.Links {
		if link.ToIssueUID == "" {
			continue
		}
		from, to := uid, link.ToIssueUID
		if link.Incoming && link.Type != "related" {
			from, to = to, from
		}
		author := link.Author
		if author == "" {
			author = e.Actor
		}
		p.setLink(from, to, link.Type, true, ClockOf(e), author, link.CreatedAt)
	}
	for _, comment := range in.Comments {
		p.setComment(comment.CommentUID, uid, comment.Author, comment.Teammate, snapshotDisplay(comment.AttributedTeammate, comment.Teammate), comment.Body, comment.CreatedAt, comment.ReplyToUID, comment.ReplyKind, comment.EditedAt, ClockOf(e))
	}
}

func (p *FoldProjection) applyIssueUpdated(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	if v, ok := stringValue(payload["title"]); ok {
		issue.Title = v
	}
	if v, ok := stringValue(payload["body"]); ok {
		issue.Body = v
	}
	if owner, ok := optionalString(payload["owner"]); ok {
		issue.Owner = owner
		clearFoldAssignmentExpiry(&issue)
	}
	if expiresOn, ok := optionalString(payload["assignment_expires_on"]); ok {
		setFoldAssignmentExpiry(&issue, expiresOn)
	}
	if priority, ok := optionalInt64(payload["priority"]); ok {
		issue.Priority = priority
	}
	if v, ok := stringValue(payload["status"]); ok {
		setFoldStatus(&issue, v, e, false)
	}
	if reason, ok := optionalString(payload["closed_reason"]); ok {
		issue.ClosedReason = reason
	}
	if closedAt, ok := optionalString(payload["closed_at"]); ok {
		issue.ClosedAt = closedAt
	}
	clearOpenIssueCloseFields(&issue)
	if deletedAt, ok := optionalString(payload["deleted_at"]); ok {
		issue.DeletedAt = deletedAt
	}
	// created_at only ever heals earlier: an import repair carries the recovered
	// genuine creation time, but a later value must never push it forward.
	if v, ok := stringValue(payload["created_at"]); ok && v != "" {
		if issue.CreatedAt == "" || v < issue.CreatedAt {
			issue.CreatedAt = v
		}
	}
	updatedAt := e.CreatedAt
	if v, ok := stringValue(payload["updated_at"]); ok {
		updatedAt = v
	}
	advanceIssueUpdatedAt(&issue, updatedAt)
	p.Issues[uid] = issue
}

// applyIssueRestated applies the whole copy a hub recorded for a winning
// repeated adoption snapshot. The hub decided the copy was newer than the
// issue it held when the copy arrived, so replay applies it in event order
// like any other change: the copy's fields, labels, and metadata replace the
// issue's, and its comments merge by UID.
func (p *FoldProjection) applyIssueRestated(e FoldEvent) {
	uid := e.IssueUID
	var in repeatedImportPayload
	if uid == "" || json.Unmarshal(e.Payload, &in) != nil {
		return
	}
	issue := p.ensureIssue(uid)
	issue.Title, issue.Body = in.Title, in.Body
	issue.Owner = cloneStringPtr(in.Owner)
	clearFoldAssignmentExpiry(&issue)
	setFoldAssignmentExpiry(&issue, in.AssignmentExpiresOn)
	issue.Priority = cloneInt64Ptr(in.Priority)
	sameClose := in.Status == "closed" && issue.Status == "closed" &&
		issue.ClosedAt != nil && in.ClosedAt != nil &&
		SameFederatedTimestamp(*issue.ClosedAt, *in.ClosedAt) &&
		optionalStringEqual(issue.ClosedReason, in.ClosedReason)
	if in.Status != "" {
		setFoldStatus(&issue, in.Status, e, false)
	}
	if !sameClose {
		// A winning adoption restatement that changes close state replaces the
		// issue from an adoption snapshot (which carries no effective_close_uid),
		// so revert to closed_at matching for its imported close.
		issue.baselineCloseUID = ""
	}
	issue.ClosedReason = cloneStringPtr(in.ClosedReason)
	issue.ClosedAt = cloneStringPtr(in.ClosedAt)
	clearOpenIssueCloseFields(&issue)
	issue.DeletedAt = cloneStringPtr(in.DeletedAt)
	advanceIssueUpdatedAt(&issue, in.UpdatedAt)
	p.Issues[uid] = issue

	clock := ClockOf(e)
	for key := range p.Labels {
		if key.IssueUID == uid {
			p.Labels[key] = FoldElementState{Present: false, Clock: clock}
		}
	}
	for _, label := range in.Labels {
		p.Labels[FoldLabelKey{IssueUID: uid, Label: label}] = FoldElementState{Present: true, Clock: clock}
	}
	if metadata, err := json.Marshal(in.Metadata, json.Deterministic(true)); err == nil {
		p.IssueMetadata[uid] = replaceOrdinaryMetadata(p.IssueMetadata[uid], metadata)
	}
	for _, comment := range in.Comments {
		if comment.CommentUID == "" {
			continue
		}
		existing, known := p.Comments[comment.CommentUID]
		if !known || existing.CreatedAt == "" {
			p.setComment(comment.CommentUID, uid, comment.Author, comment.Teammate, snapshotDisplay(comment.AttributedTeammate, comment.Teammate), comment.Body, comment.CreatedAt,
				comment.ReplyToUID, comment.ReplyKind, comment.EditedAt, clock)
			continue
		}
		// A comment both sides hold keeps the text with the later edit.
		if comment.EditedAt != "" && timestampBefore(existing.EditedAt, comment.EditedAt) {
			p.editCommentBody(comment.CommentUID, uid, comment.Body, comment.EditedAt, clock)
		}
	}
}

// replaceOrdinaryMetadata returns replacement as the issue's whole metadata,
// keeping only the recurrence keys of current, which the hub's scheduler owns.
func replaceOrdinaryMetadata(current, replacement jsontext.Value) jsontext.Value {
	out := map[string]jsontext.Value{}
	for key, value := range parseRawObject(replacement) {
		if !RecurringMetadataKey(key) {
			out[key] = canonicalJSON(value)
		}
	}
	for key, value := range parseRawObject(current) {
		if RecurringMetadataKey(key) {
			out[key] = value
		}
	}
	raw, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		return current
	}
	return raw
}

func (p *FoldProjection) applyOwner(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	if e.Type == "issue.unassigned" {
		issue.Owner = nil
		clearFoldAssignmentExpiry(&issue)
	} else if owner, ok := optionalString(payload["owner"]); ok {
		issue.Owner = owner
		expiresAt, hasExpiry := stringValue(payload["assignment_expires_on"])
		if hasExpiry {
			setFoldAssignmentExpiry(&issue, &expiresAt)
		} else {
			clearFoldAssignmentExpiry(&issue)
		}
	}
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func (p *FoldProjection) applyAssignmentRenewed(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	owner, hasOwner := stringValue(payload["owner"])
	oldExpiry, hasOldExpiry := stringValue(payload["old_assignment_expires_on"])
	newExpiry, hasNewExpiry := stringValue(payload["assignment_expires_on"])
	if !hasOwner || !hasOldExpiry || !hasNewExpiry {
		return
	}
	if !foldStringPtrEqual(issue.Owner, owner) ||
		!foldStringPtrEqual(issue.AssignmentExpiresOn, oldExpiry) {
		return
	}
	issue.AssignmentExpiresOn = cloneStringPtr(&newExpiry)
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func (p *FoldProjection) applyAssignmentExpired(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	expiresAt, hasExpiry := stringValue(payload["assignment_expires_on"])
	previousOwner, hasPreviousOwner := stringValue(payload["previous_owner"])
	if !hasExpiry || !hasPreviousOwner {
		return
	}
	if !foldStringPtrEqual(issue.Owner, previousOwner) ||
		!foldStringPtrEqual(issue.AssignmentExpiresOn, expiresAt) {
		return
	}
	issue.Owner = nil
	clearFoldAssignmentExpiry(&issue)
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func setFoldAssignmentExpiry(issue *FoldIssue, expiresAt *string) {
	if issue.Owner == nil || expiresAt == nil || *expiresAt == "" {
		clearFoldAssignmentExpiry(issue)
		return
	}
	issue.AssignmentExpiresOn = cloneStringPtr(expiresAt)
}

func clearFoldAssignmentExpiry(issue *FoldIssue) {
	issue.AssignmentExpiresOn = nil
}

func clearOpenIssueCloseFields(issue *FoldIssue) {
	if issue.Status != "closed" {
		issue.ClosedReason = nil
		issue.ClosedAt = nil
	}
}

func foldStringPtrEqual(got *string, want string) bool {
	return got != nil && *got == want
}

func optionalStringEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (p *FoldProjection) applyPriority(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	if e.Type == "issue.priority_cleared" {
		issue.Priority = nil
	} else if prio, ok := int64Value(payload["priority"]); ok {
		issue.Priority = &prio
	}
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func (p *FoldProjection) applyClosed(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	// Imported closes are history. The issue's snapshot already holds its status.
	if uid == "" || IsImportedClose(e.Type, e.HLCPhysicalMS) {
		return
	}
	issue := p.ensureIssue(uid)
	setFoldStatus(&issue, "closed", e, true)
	clearFoldAssignmentExpiry(&issue)
	if reason, ok := stringValue(payload["reason"]); ok {
		issue.ClosedReason = &reason
	}
	closedAt := foldClosedAt(e, payload)
	issue.ClosedAt = &closedAt
	advanceIssueUpdatedAt(&issue, closedAt)
	p.Issues[uid] = issue
}

func foldClosedAt(e FoldEvent, payload map[string]jsontext.Value) string {
	if v, ok := stringValue(payload["closed_at"]); ok {
		return v
	}
	return e.CreatedAt
}

// restoreImportedCloses names the close a closed issue rests on: either the one
// a hub baseline snapshot selected, or (for legacy and adoption snapshots) the
// imported close made at the time the issue says it was closed.
func (p *FoldProjection) restoreImportedCloses(ordered []FoldEvent) {
	for _, e := range ordered {
		if e.Type != "issue.closed" {
			continue
		}
		issue := p.Issues[e.IssueUID]
		if issue.Status != "closed" {
			continue
		}
		switch issue.baselineCloseUID {
		case BaselineNoEffectiveClose:
			continue
		case "":
			if IsImportedClose(e.Type, e.HLCPhysicalMS) && issue.ClosedAt != nil && SameFederatedTimestamp(*issue.ClosedAt, foldClosedAt(e, PayloadMap(e.Payload))) {
				issue.StatusIntentUID = e.UID
				p.Issues[e.IssueUID] = issue
			}
		default:
			// The hub holds this close live and its spokes hold an imported copy,
			// so both must match for them to report the same close.
			if e.UID == issue.baselineCloseUID {
				issue.StatusIntentUID = e.UID
				p.Issues[e.IssueUID] = issue
			}
		}
	}
}

func (p *FoldProjection) applyReopened(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	setFoldStatus(&issue, "open", e, true)
	issue.ClosedReason = nil
	issue.ClosedAt = nil
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func (p *FoldProjection) applyDeleted(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	deletedAt := e.CreatedAt
	if v, ok := stringValue(payload["deleted_at"]); ok {
		deletedAt = v
	}
	issue.DeletedAt = &deletedAt
	advanceIssueUpdatedAt(&issue, deletedAt)
	p.Issues[uid] = issue
}

// setFoldStatus tracks explicit provenance separately from ordinary content.
// Same-state snapshots keep the carrier, but a real non-user transition breaks
// it even if a later snapshot returns to the older explicit event's state.
func setFoldStatus(issue *FoldIssue, state string, event FoldEvent, explicit bool) {
	if explicit {
		issue.StatusIntentUID = event.UID
		issue.baselineCloseUID = BaselineNoEffectiveClose
	} else if issue.Status != state {
		issue.StatusIntentUID = ""
		issue.baselineCloseUID = BaselineNoEffectiveClose
	}
	issue.Status = state
	issue.StatusClock = ClockOf(event)
}

func (p *FoldProjection) applyRestored(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	issue.DeletedAt = nil
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
}

func (p *FoldProjection) applyComment(e FoldEvent, payload map[string]jsontext.Value) {
	commentUID, ok := stringValue(payload["comment_uid"])
	if !ok || commentUID == "" {
		return
	}
	author, _ := stringValue(payload["author"])
	teammate, _ := stringValue(payload["teammate"])
	body, _ := stringValue(payload["body"])
	createdAt, _ := stringValue(payload["created_at"])
	uid := e.IssueUID
	replyTo, _ := stringValue(payload["reply_to_uid"])
	replyKind, _ := stringValue(payload["reply_kind"])
	editedAt, _ := stringValue(payload["edited_at"])
	if createdAt == "" {
		createdAt = e.CreatedAt
	}
	p.setComment(commentUID, uid, author, teammate, DisplayContribution(e.Type, e.Payload), body, createdAt, replyTo, replyKind, editedAt, ClockOf(e))
	p.touchIssue(uid, createdAt)
}

func (p *FoldProjection) applyCommentEdited(e FoldEvent, payload map[string]jsontext.Value) {
	commentUID, ok := stringValue(payload["comment_uid"])
	if !ok || commentUID == "" {
		return
	}
	body, ok := stringValue(payload["body"])
	if !ok {
		return
	}
	uid := e.IssueUID
	editedAt := e.CreatedAt
	if v, ok := stringValue(payload["edited_at"]); ok && v != "" {
		editedAt = v
	}
	p.editCommentBody(commentUID, uid, body, editedAt, ClockOf(e))
	p.touchIssue(uid, editedAt)
}

func (p *FoldProjection) setComment(commentUID, issueUID, author, teammate, attributedTeammate, body, createdAt, replyTo, replyKind, editedAt string, clock FoldClock) {
	if commentUID == "" {
		return
	}
	comment := FoldComment{UID: commentUID, IssueUID: issueUID, Clock: clock}
	comment.Author = author
	comment.Teammate = teammate
	comment.AttributedTeammate = attributedTeammate
	comment.Body = body
	comment.CreatedAt = createdAt
	comment.ReplyToUID, comment.ReplyKind, comment.EditedAt = replyTo, replyKind, editedAt
	if existing, exists := p.Comments[commentUID]; exists {
		if existing.CreatedAt == "" {
			comment.Body, comment.EditedAt, comment.Clock = existing.Body, existing.EditedAt, existing.Clock
			p.Comments[commentUID] = comment
			return
		}
		if existing.Author != comment.Author || existing.Teammate != comment.Teammate ||
			existing.Body != comment.Body || existing.CreatedAt != comment.CreatedAt || existing.ReplyToUID != comment.ReplyToUID || existing.ReplyKind != comment.ReplyKind {
			p.Warnings = append(p.Warnings, fmt.Sprintf("conflicting duplicate comment %s", commentUID))
		}
		return
	}
	p.Comments[commentUID] = comment
}

func (p *FoldProjection) editCommentBody(commentUID, issueUID, body, editedAt string, clock FoldClock) {
	if commentUID == "" {
		return
	}
	comment, exists := p.Comments[commentUID]
	if !exists {
		comment = FoldComment{UID: commentUID, IssueUID: issueUID, Clock: clock}
	}
	if comment.IssueUID == "" {
		comment.IssueUID = issueUID
	}
	comment.Body = body
	comment.EditedAt = editedAt
	comment.Clock = clock
	p.Comments[commentUID] = comment
}

func (p *FoldProjection) applyLabel(e FoldEvent, payload map[string]jsontext.Value, present bool) {
	uid := e.IssueUID
	label, ok := stringValue(payload["label"])
	if !ok || uid == "" {
		return
	}
	p.Labels[FoldLabelKey{IssueUID: uid, Label: label}] = FoldElementState{Present: present, Clock: ClockOf(e)}
	p.touchIssue(uid, issueUpdatedAt(e, payload))
}

func (p *FoldProjection) applyLinkEvent(e FoldEvent, payload map[string]jsontext.Value, present bool) {
	typ, ok := stringValue(payload["type"])
	if !ok {
		return
	}
	from, fromOK := stringValue(payload["from_uid"])
	to, toOK := stringValue(payload["to_uid"])
	if !fromOK || !toOK {
		return
	}
	if !present {
		linkFrom, linkFromOK := stringValue(payload["link_from_uid"])
		linkTo, linkToOK := stringValue(payload["link_to_uid"])
		if linkFromOK && linkToOK {
			from, to = linkFrom, linkTo
		}
	}
	p.setLink(from, to, typ, present, ClockOf(e), e.Actor, "")
	p.touchIssue(e.IssueUID, issueUpdatedAt(e, payload))
}

func (p *FoldProjection) applyLinksChanged(e FoldEvent, payload map[string]jsontext.Value) {
	base := e.IssueUID
	if base == "" {
		return
	}
	defer p.touchIssue(base, issueUpdatedAt(e, payload))
	p.applyUIDList(base, payload["parent_set_uid"], "parent", true, false, ClockOf(e), e.Actor)
	p.applyUIDList(base, payload["parent_removed_uid"], "parent", false, false, ClockOf(e), e.Actor)
	for _, uid := range stringSlice(payload["blocks_added_uids"]) {
		p.setLink(base, uid, "blocks", true, ClockOf(e), e.Actor, "")
	}
	for _, uid := range stringSlice(payload["blocks_removed_uids"]) {
		p.setLink(base, uid, "blocks", false, ClockOf(e), e.Actor, "")
	}
	for _, uid := range stringSlice(payload["blocked_by_added_uids"]) {
		p.setLink(uid, base, "blocks", true, ClockOf(e), e.Actor, "")
	}
	for _, uid := range stringSlice(payload["blocked_by_removed_uids"]) {
		p.setLink(uid, base, "blocks", false, ClockOf(e), e.Actor, "")
	}
	for _, uid := range stringSlice(payload["related_added_uids"]) {
		p.setLink(base, uid, "related", true, ClockOf(e), e.Actor, "")
	}
	for _, uid := range stringSlice(payload["related_removed_uids"]) {
		p.setLink(base, uid, "related", false, ClockOf(e), e.Actor, "")
	}
}

func (p *FoldProjection) applyMoved(e FoldEvent, payload map[string]jsontext.Value) {
	uid := e.IssueUID
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	if v, ok := stringValue(payload["to_project_uid"]); ok {
		issue.ProjectUID = v
	}
	if v, ok := stringValue(payload["to_short_id"]); ok {
		issue.ShortID = v
	}
	advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
	p.Issues[uid] = issue
	var raw map[string]jsontext.Value
	if json.Unmarshal(payload["comment_display_contributions"], &raw) == nil {
		for id, value := range raw {
			if comment, ok := p.Comments[id]; ok && comment.IssueUID == uid {
				comment.AttributedTeammate = displayHandle(value)
				p.Comments[id] = comment
			}
		}
	}
}

func (p *FoldProjection) applyAuthorRewritten(e FoldEvent, payload map[string]jsontext.Value) {
	from, fromOK := stringValue(payload["from"])
	to, toOK := stringValue(payload["to"])
	if !fromOK || !toOK || from == "" || to == "" {
		return
	}
	for uid, issue := range p.Issues {
		if e.ProjectUID != "" && issue.ProjectUID != e.ProjectUID {
			continue
		}
		changed := false
		if issue.Author == from {
			issue.Author = to
			changed = true
		}
		if issue.Owner != nil && *issue.Owner == from {
			owner := to
			issue.Owner = &owner
			changed = true
		}
		if changed {
			advanceIssueUpdatedAt(&issue, issueUpdatedAt(e, payload))
			p.Issues[uid] = issue
		}
	}
	for uid, comment := range p.Comments {
		if e.ProjectUID != "" {
			issue, ok := p.Issues[comment.IssueUID]
			if !ok || issue.ProjectUID != e.ProjectUID {
				continue
			}
		}
		if comment.Author == from {
			comment.Author = to
			comment.Clock = ClockOf(e)
			p.Comments[uid] = comment
		}
	}
	for key, state := range p.Links {
		if e.ProjectUID != "" {
			issue, ok := p.Issues[key.FromUID]
			if !ok || issue.ProjectUID != e.ProjectUID {
				continue
			}
		}
		if state.Author == from {
			state.Author = to
			state.Clock = ClockOf(e)
			p.Links[key] = state
		}
	}
}

func (p *FoldProjection) applyUIDList(base string, raw jsontext.Value, typ string, present, incoming bool, clock FoldClock, author string) {
	uid, ok := stringValue(raw)
	if !ok || uid == "" {
		return
	}
	from, to := base, uid
	if incoming {
		from, to = to, from
	}
	p.setLink(from, to, typ, present, clock, author, "")
}

func (p *FoldProjection) setLink(from, to, typ string, present bool, clock FoldClock, author, createdAt string) {
	if typ == "related" && from > to {
		from, to = to, from
	}
	if typ == "parent" {
		if present {
			p.clearOlderParents(from, to, clock)
			if p.parentsByChild == nil {
				p.parentsByChild = make(map[string]map[string]struct{})
			}
			if p.parentsByChild[from] == nil {
				p.parentsByChild[from] = make(map[string]struct{})
			}
			p.parentsByChild[from][to] = struct{}{}
		} else {
			delete(p.parentsByChild[from], to)
			if len(p.parentsByChild[from]) == 0 {
				delete(p.parentsByChild, from)
			}
		}
	}
	p.Links[FoldLinkKey{FromUID: from, ToUID: to, Type: typ}] = FoldElementState{Present: present, Clock: clock, Author: author, CreatedAt: createdAt}
}

func (p *FoldProjection) clearOlderParents(childUID, keepParentUID string, clock FoldClock) {
	for parentUID := range p.parentsByChild[childUID] {
		key := FoldLinkKey{FromUID: childUID, ToUID: parentUID, Type: "parent"}
		state := p.Links[key]
		if parentUID == keepParentUID || CompareClock(state.Clock, clock) > 0 {
			continue
		}
		p.Links[key] = FoldElementState{Present: false, Clock: clock, Author: state.Author}
		delete(p.parentsByChild[childUID], parentUID)
	}
}

func (p *FoldProjection) ensureIssue(uid string) FoldIssue {
	if issue, ok := p.Issues[uid]; ok {
		return issue
	}
	return FoldIssue{UID: uid}
}

func (p *FoldProjection) touchIssue(uid, updatedAt string) {
	if uid == "" {
		return
	}
	issue := p.ensureIssue(uid)
	advanceIssueUpdatedAt(&issue, updatedAt)
	p.Issues[uid] = issue
}

func advanceIssueUpdatedAt(issue *FoldIssue, updatedAt string) {
	if updatedAt == "" {
		return
	}
	if issue.UpdatedAt == "" || updatedAt > issue.UpdatedAt {
		issue.UpdatedAt = updatedAt
	}
}

func issueUpdatedAt(e FoldEvent, payload map[string]jsontext.Value) string {
	if updatedAt, ok := stringValue(payload["updated_at"]); ok && updatedAt != "" {
		return updatedAt
	}
	return e.CreatedAt
}

// PayloadMap decodes the event payload bytes into a map of raw JSON fields.
// It returns an empty map on empty input or parse failures; the fold/replay
// paths treat missing fields the same as nil entries.
func PayloadMap(raw jsontext.Value) map[string]jsontext.Value {
	out := map[string]jsontext.Value{}
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

// StringValue decodes a JSON string field. It returns ok=false when raw is
// empty, JSON null, or not a string.
func StringValue(raw jsontext.Value) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", false
	}
	return v, true
}

// stringValue is the internal alias for fold.go's existing callers.
func stringValue(raw jsontext.Value) (string, bool) { return StringValue(raw) }

func optionalString(raw jsontext.Value) (*string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	v, ok := stringValue(raw)
	if !ok {
		return nil, false
	}
	return &v, true
}

func int64Value(raw jsontext.Value) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

func optionalInt64(raw jsontext.Value) (*int64, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	v, ok := int64Value(raw)
	if !ok {
		return nil, false
	}
	return &v, true
}

// StringSlice decodes a JSON array of strings. It returns nil on empty input,
// null, or a non-array payload.
func StringSlice(raw jsontext.Value) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var out []string
	_ = json.Unmarshal(raw, &out)
	return out
}

// stringSlice is the internal alias for fold.go's existing callers.
func stringSlice(raw jsontext.Value) []string { return StringSlice(raw) }

func applyMetadataDiff(current, diffRaw jsontext.Value, registry map[string]metadata.Entry) jsontext.Value {
	var currentMap map[string]jsontext.Value
	if len(current) > 0 && string(current) != "null" {
		_ = json.Unmarshal(current, &currentMap)
	}
	if currentMap == nil {
		currentMap = map[string]jsontext.Value{}
	}
	var diff map[string]struct {
		From  jsontext.Value `json:"from"`
		To    jsontext.Value `json:"to"`
		Merge string         `json:"merge"`
	}
	_ = json.Unmarshal(diffRaw, &diff)
	for key, d := range diff {
		if d.Merge == checklistMergeByItemID && registry[key].Type == metadata.TypeChecklist {
			d.To = mergeChecklist(currentMap[key], d.From, d.To)
		}
		if len(d.To) == 0 || string(d.To) == "null" {
			delete(currentMap, key)
			continue
		}
		currentMap[key] = applyMetadataValueDiff(currentMap[key], d.From, d.To)
	}
	out, err := json.Marshal(currentMap, json.Deterministic(true))
	if err != nil {
		return jsontext.Value(`{}`)
	}
	return out
}

// Index only unambiguous lists. Replay older or malformed values atomically.
func checklistItems(raw jsontext.Value) ([]string, map[string]jsontext.Value, bool) {
	var items []jsontext.Value
	if len(raw) > 0 && json.Unmarshal(raw, &items) != nil {
		return nil, nil, false
	}
	ids := make([]string, 0, len(items))
	byID := make(map[string]jsontext.Value, len(items))
	for _, item := range items {
		var entry struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &entry) != nil || entry.ID == "" || byID[entry.ID] != nil {
			return nil, nil, false
		}
		ids = append(ids, entry.ID)
		byID[entry.ID] = item
	}
	return ids, byID, true
}

func mergeChecklist(current, from, to jsontext.Value) jsontext.Value {
	if JSONRawEqual(current, from) || (len(current) == 0 && string(from) == "null") {
		return to
	}
	order, live, ok := checklistItems(current)
	if !ok {
		return to
	}
	_, before, ok := checklistItems(from)
	if !ok {
		return to
	}
	incoming, after, ok := checklistItems(to)
	if !ok {
		return to
	}

	// A stale edit can't restore a removed item.
	for id := range before {
		if after[id] == nil {
			delete(live, id)
		}
	}
	// Place additions before the next surviving original item.
	var pending []string
	insertions := make(map[string][]string)
	for _, id := range incoming {
		if before[id] == nil {
			if live[id] == nil {
				pending = append(pending, id)
			}
			live[id] = after[id]
		} else if live[id] != nil {
			if len(pending) > 0 {
				insertions[id] = pending
				pending = nil
			}
			live[id] = applyMetadataValueDiff(live[id], before[id], after[id])
		}
	}
	if len(live) == 0 && (len(current) == 0 || len(to) == 0 || string(to) == "null") {
		return nil
	}
	if len(insertions) > 0 {
		merged := make([]string, 0, len(live))
		for _, id := range order {
			merged = append(merged, insertions[id]...)
			merged = append(merged, id)
		}
		order = append(merged, pending...)
	} else {
		order = append(order, pending...)
	}
	items := make([]jsontext.Value, 0, len(live))
	for _, id := range order {
		if item := live[id]; item != nil {
			items = append(items, item)
		}
	}
	out, err := json.Marshal(items)
	if err != nil {
		return to
	}
	return out
}

func applyMetadataValueDiff(current, from, to jsontext.Value) jsontext.Value {
	if !metadataObjectMergeable(current, from, to) {
		return canonicalJSON(to)
	}
	currentObj := parseRawObject(current)
	fromObj := parseRawObject(from)
	toObj := parseRawObject(to)
	merged := mergeMetadataObject(currentObj, fromObj, toObj)
	out, err := json.Marshal(merged, json.Deterministic(true))
	if err != nil {
		return canonicalJSON(to)
	}
	return out
}

func metadataObjectMergeable(current, from, to jsontext.Value) bool {
	if !rawJSONObject(to) {
		return false
	}
	if len(from) > 0 && string(from) != "null" && !rawJSONObject(from) {
		return false
	}
	return len(current) == 0 || string(current) == "null" || rawJSONObject(current)
}

func mergeMetadataObject(
	current map[string]jsontext.Value,
	from map[string]jsontext.Value,
	to map[string]jsontext.Value,
) map[string]jsontext.Value {
	if current == nil {
		current = map[string]jsontext.Value{}
	}
	seen := map[string]struct{}{}
	for key, fromVal := range from {
		seen[key] = struct{}{}
		toVal, ok := to[key]
		if ok && JSONRawEqual(fromVal, toVal) {
			continue
		}
		if !ok {
			delete(current, key)
			continue
		}
		if rawJSONObject(fromVal) && rawJSONObject(toVal) && metadataObjectMergeable(current[key], fromVal, toVal) {
			current[key] = mustMarshalRawObject(mergeMetadataObject(parseRawObject(current[key]), parseRawObject(fromVal), parseRawObject(toVal)))
			continue
		}
		current[key] = canonicalJSON(toVal)
	}
	for key, toVal := range to {
		if _, ok := seen[key]; ok {
			continue
		}
		if rawJSONObject(toVal) && metadataObjectMergeable(current[key], nil, toVal) {
			current[key] = mustMarshalRawObject(mergeMetadataObject(parseRawObject(current[key]), nil, parseRawObject(toVal)))
			continue
		}
		current[key] = canonicalJSON(toVal)
	}
	return current
}

func parseRawObject(raw jsontext.Value) map[string]jsontext.Value {
	out := map[string]jsontext.Value{}
	if len(raw) == 0 || string(raw) == "null" {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		return map[string]jsontext.Value{}
	}
	return out
}

func rawJSONObject(raw jsontext.Value) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	return obj != nil
}

func mustMarshalRawObject(obj map[string]jsontext.Value) jsontext.Value {
	out, err := json.Marshal(obj, json.Deterministic(true))
	if err != nil {
		return jsontext.Value(`{}`)
	}
	return out
}

// JSONRawEqual compares two values in canonical form. Numbers keep their exact
// text.
func JSONRawEqual(a, b jsontext.Value) bool {
	ca, errA := canonicalJSONPreserveNumbers(a)
	cb, errB := canonicalJSONPreserveNumbers(b)
	if errA != nil || errB != nil {
		return string(a) == string(b)
	}
	return string(ca) == string(cb)
}

func canonicalJSON(raw jsontext.Value) jsontext.Value {
	if len(raw) == 0 {
		return jsontext.Value(`{}`)
	}
	out, err := canonicalJSONPreserveNumbers(raw)
	if err != nil {
		return raw
	}
	return out
}

// ClockOf returns the clock of an event.
func ClockOf(e FoldEvent) FoldClock {
	return FoldClock{
		HLCPhysicalMS:     e.HLCPhysicalMS,
		HLCCounter:        e.HLCCounter,
		OriginInstanceUID: e.OriginInstanceUID,
		EventUID:          e.UID,
	}
}

// CompareClock orders two clocks by time, then by origin, then by event.
func CompareClock(a, b FoldClock) int {
	return cmp.Or(
		CompareEventHLC(EventHLCTimestamp{a.HLCPhysicalMS, a.HLCCounter}, EventHLCTimestamp{b.HLCPhysicalMS, b.HLCCounter}),
		cmp.Compare(a.OriginInstanceUID, b.OriginInstanceUID),
		cmp.Compare(a.EventUID, b.EventUID),
	)
}

func cloneStringPtr(in *string) *string {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneInt64Ptr(in *int64) *int64 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

// SameFederatedTimestamp reports whether two stored or folded timestamp strings
// denote the same instant even when formatted with different RFC3339 fractional
// zero padding or UTC offsets (for example ".120Z" vs ".12Z").
func SameFederatedTimestamp(stored, folded string) bool {
	if stored == folded {
		return true
	}
	left, leftErr := ParseFederatedTimestamp(stored)
	right, rightErr := ParseFederatedTimestamp(folded)
	return leftErr == nil && rightErr == nil && left.Equal(right)
}

// ParseFederatedTimestamp parses a stored or folded federation timestamp string,
// accepting RFC3339Nano as well as legacy SQLite and Go datetime layouts.
func ParseFederatedTimestamp(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, nil
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("parse federated timestamp %q", value)
}
