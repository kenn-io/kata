package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// DigestTotals is the per-actor and grand-total breakdown of mutations the
// digest understands.
type DigestTotals struct {
	Created         int
	Closed          int
	Reopened        int
	Commented       int
	Edited          int
	Assigned        int
	Unassigned      int
	PrioritySet     int
	PriorityCleared int
	Labeled         int
	Unlabeled       int
	Linked          int
	Unlinked        int
	Unblocked       int
	Deleted         int
	Restored        int
	Other           int
}

// DigestIssueActions is the per-issue summary inside one actor's digest section.
type DigestIssueActions struct {
	ProjectID    int64
	ProjectName  string
	IssueUID     string
	IssueShortID string
	Actions      []string
}

// DigestActorEntry is one actor's slice of a digest.
type DigestActorEntry struct {
	Actor  string
	Totals DigestTotals
	Issues []DigestIssueActions
}

// DigestResult is the folded output of DigestInWindow.
type DigestResult struct {
	EventCount int
	Totals     DigestTotals
	Actors     []DigestActorEntry
}

// DigestRow is the slim per-event projection streamed into DigestBuilder.
// Detail carries only the extracted payload field(s) needed for Type:
//   - issue.created: JSON array [labels, owner, links]
//   - issue.closed: close reason string
//   - issue.assigned / issue.assignment_renewed: owner string
//   - issue.priority_set: decimal integer priority string
//   - issue.labeled / issue.unlabeled: label string
//   - issue.linked / issue.unlinked: JSON array [type, to_short_id]
//   - issue.links_changed: raw JSON payload
//   - all other event types: empty string
type DigestRow struct {
	ProjectID    int64
	ProjectName  string
	IssueUID     string
	IssueShortID string
	Type         string
	Actor        string
	Detail       string
}

type digestIssueKey struct {
	ProjectID int64
	UID       string
}

type digestIssueAccum struct {
	ProjectName     string
	IssueShortID    string
	Created         bool
	CloseReason     string
	Reopened        bool
	Edited          bool
	CommentCount    int
	AssignedTo      string
	Unassigned      bool
	PrioritySet     *int64
	PriorityCleared bool
	LabelsAdded     []string
	LabelsRemoved   []string
	Linked          []string
	Unlinked        []string
	UnblocksOthers  []string
	Deleted         bool
	Restored        bool
	Other           int
}

type digestActorState struct {
	totals DigestTotals
	issues map[digestIssueKey]*digestIssueAccum
}

// DigestBuilder folds ordered digest events into grand totals and per-actor
// issue summaries without retaining the full event slice in memory.
type DigestBuilder struct {
	eventCount int
	grand      DigestTotals
	byActor    map[string]*digestActorState
}

// NewDigestBuilder initializes an empty DigestBuilder.
func NewDigestBuilder() *DigestBuilder {
	return &DigestBuilder{
		byActor: map[string]*digestActorState{},
	}
}

// AddRow folds one slim projection row in id ASC order.
func (b *DigestBuilder) AddRow(row DigestRow) {
	b.eventCount++
	if row.Type == "project.created" || row.Type == "project.renamed" {
		return
	}
	st, acc := b.actorAndIssue(row.Actor, row.ProjectID, row.ProjectName, row.IssueUID, row.IssueShortID)
	applyDigestRow(row, &st.totals, &b.grand, acc)
}

// AddEvent folds a full Event (used by restricted/scoped fallback paths).
func (b *DigestBuilder) AddEvent(e Event) {
	b.eventCount++
	if e.Type == "project.created" || e.Type == "project.renamed" {
		return
	}
	var issueUID, issueShortID string
	if e.IssueUID != nil {
		issueUID = *e.IssueUID
	}
	if e.IssueShortID != nil {
		issueShortID = *e.IssueShortID
	}
	st, acc := b.actorAndIssue(e.Actor, e.ProjectID, e.ProjectName, issueUID, issueShortID)
	applyDigestFullEvent(e.Type, e.Payload, &st.totals, &b.grand, acc)
}

func (b *DigestBuilder) actorAndIssue(
	actor string, projectID int64, projectName, issueUID, issueShortID string,
) (*digestActorState, *digestIssueAccum) {
	st, ok := b.byActor[actor]
	if !ok {
		st = &digestActorState{issues: map[digestIssueKey]*digestIssueAccum{}}
		b.byActor[actor] = st
	}
	if issueUID == "" {
		return st, nil
	}
	key := digestIssueKey{ProjectID: projectID, UID: issueUID}
	acc, ok := st.issues[key]
	if !ok {
		acc = &digestIssueAccum{ProjectName: projectName}
		st.issues[key] = acc
	}
	if issueShortID != "" {
		acc.IssueShortID = issueShortID
	}
	return st, acc
}

// Build finalizes the folded digest with deterministic actor and issue order.
func (b *DigestBuilder) Build() DigestResult {
	out := make([]DigestActorEntry, 0, len(b.byActor))
	for actor, st := range b.byActor {
		out = append(out, DigestActorEntry{
			Actor:  actor,
			Totals: st.totals,
			Issues: renderDigestIssueAccums(st.issues),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Actor < out[j].Actor })
	return DigestResult{
		EventCount: b.eventCount,
		Totals:     b.grand,
		Actors:     out,
	}
}

func applyDigestRow(row DigestRow, totals, grand *DigestTotals, acc *digestIssueAccum) {
	switch row.Type {
	case "issue.created":
		labels, owner, links := parseCreatedDetail(row.Detail)
		applyCreatedDigest(labels, owner, links, totals, grand, acc)
	case "issue.closed":
		applyClosedDigest(row.Detail, totals, grand, acc)
	case "issue.assigned", "issue.assignment_renewed":
		bumpDigest(&totals.Assigned, &grand.Assigned)
		if acc != nil {
			acc.AssignedTo = row.Detail
		}
	case "issue.priority_set":
		bumpDigest(&totals.PrioritySet, &grand.PrioritySet)
		if acc != nil && row.Detail != "" {
			if v, err := strconv.ParseInt(row.Detail, 10, 64); err == nil {
				acc.PrioritySet = &v
			}
		}
	case "issue.labeled":
		bumpDigest(&totals.Labeled, &grand.Labeled)
		if acc != nil && row.Detail != "" {
			acc.LabelsAdded = append(acc.LabelsAdded, row.Detail)
		}
	case "issue.unlabeled":
		bumpDigest(&totals.Unlabeled, &grand.Unlabeled)
		if acc != nil && row.Detail != "" {
			acc.LabelsRemoved = append(acc.LabelsRemoved, row.Detail)
		}
	case "issue.linked":
		t, to := parseLinkDetail(row.Detail)
		applyLinkedDigest(t, to, totals, grand, acc)
	case "issue.unlinked":
		t, to := parseLinkDetail(row.Detail)
		applyUnlinkedDigest(t, to, totals, grand, acc)
	case "issue.links_changed":
		applyLinksChangedDigest(row.Detail, totals, grand, acc)
	default:
		applyPayloadlessDigestEvent(row.Type, totals, grand, acc)
	}
}

func applyDigestFullEvent(eventType, payload string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	switch eventType {
	case "issue.created":
		labels, owner, links := createdInitialStateFromPayload(payload)
		applyCreatedDigest(labels, owner, links, totals, grand, acc)
	case "issue.closed":
		applyClosedDigest(closeReasonFromPayload(payload), totals, grand, acc)
	case "issue.assigned", "issue.assignment_renewed":
		bumpDigest(&totals.Assigned, &grand.Assigned)
		if acc != nil {
			acc.AssignedTo = ownerFromPayload(payload)
		}
	case "issue.priority_set":
		bumpDigest(&totals.PrioritySet, &grand.PrioritySet)
		if acc != nil {
			if p, ok := priorityFromPayload(payload); ok {
				v := p
				acc.PrioritySet = &v
			}
		}
	case "issue.labeled":
		bumpDigest(&totals.Labeled, &grand.Labeled)
		if acc != nil {
			if l := labelFromPayload(payload); l != "" {
				acc.LabelsAdded = append(acc.LabelsAdded, l)
			}
		}
	case "issue.unlabeled":
		bumpDigest(&totals.Unlabeled, &grand.Unlabeled)
		if acc != nil {
			if l := labelFromPayload(payload); l != "" {
				acc.LabelsRemoved = append(acc.LabelsRemoved, l)
			}
		}
	case "issue.linked":
		t, to := linkSummaryFromPayload(payload)
		applyLinkedDigest(t, to, totals, grand, acc)
	case "issue.unlinked":
		t, to := linkSummaryFromPayload(payload)
		applyUnlinkedDigest(t, to, totals, grand, acc)
	case "issue.links_changed":
		applyLinksChangedDigest(payload, totals, grand, acc)
	default:
		applyPayloadlessDigestEvent(eventType, totals, grand, acc)
	}
}

func applyPayloadlessDigestEvent(eventType string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	switch eventType {
	case "issue.reopened":
		bumpDigest(&totals.Reopened, &grand.Reopened)
		if acc != nil {
			acc.Reopened = true
		}
	case "issue.commented":
		bumpDigest(&totals.Commented, &grand.Commented)
		if acc != nil {
			acc.CommentCount++
		}
	case "issue.updated", RepeatedImportEventType:
		bumpDigest(&totals.Edited, &grand.Edited)
		if acc != nil {
			acc.Edited = true
		}
	case "issue.comment_edited":
		bumpDigest(&totals.Edited, &grand.Edited)
		if acc != nil {
			acc.Edited = true
		}
	case "issue.unassigned", "issue.assignment_expired":
		bumpDigest(&totals.Unassigned, &grand.Unassigned)
		if acc != nil {
			acc.Unassigned = true
		}
	case "issue.priority_cleared":
		bumpDigest(&totals.PriorityCleared, &grand.PriorityCleared)
		if acc != nil {
			acc.PriorityCleared = true
		}
	case "issue.soft_deleted":
		bumpDigest(&totals.Deleted, &grand.Deleted)
		if acc != nil {
			acc.Deleted = true
		}
	case "issue.restored":
		bumpDigest(&totals.Restored, &grand.Restored)
		if acc != nil {
			acc.Restored = true
		}
	default:
		bumpDigest(&totals.Other, &grand.Other)
		if acc != nil {
			acc.Other++
		}
	}
}

func applyCreatedDigest(labels []string, owner string, links []digestCreatedLink, totals, grand *DigestTotals, acc *digestIssueAccum) {
	bumpDigest(&totals.Created, &grand.Created)
	if acc != nil {
		acc.Created = true
	}
	for _, l := range labels {
		bumpDigest(&totals.Labeled, &grand.Labeled)
		if acc != nil {
			acc.LabelsAdded = append(acc.LabelsAdded, l)
		}
	}
	if owner != "" {
		bumpDigest(&totals.Assigned, &grand.Assigned)
		if acc != nil {
			acc.AssignedTo = owner
		}
	}
	for _, lk := range links {
		bumpDigest(&totals.Linked, &grand.Linked)
		if acc != nil && lk.Type != "" {
			label := lk.Type
			if lk.Type == "blocks" && lk.Incoming {
				label = "blocked_by"
			}
			acc.Linked = append(acc.Linked, fmt.Sprintf("%s:%s", label, lk.ToShortID))
		}
	}
}

func applyClosedDigest(reason string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	bumpDigest(&totals.Closed, &grand.Closed)
	if acc != nil {
		acc.CloseReason = reason
		if acc.CloseReason == "" {
			acc.CloseReason = "done"
		}
	}
}

func applyLinkedDigest(linkType, toShortID string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	bumpDigest(&totals.Linked, &grand.Linked)
	if acc != nil && linkType != "" {
		acc.Linked = append(acc.Linked, fmt.Sprintf("%s:%s", linkType, toShortID))
	}
}

func applyUnlinkedDigest(linkType, toShortID string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	bumpDigest(&totals.Unlinked, &grand.Unlinked)
	if acc != nil && linkType != "" {
		acc.Unlinked = append(acc.Unlinked, fmt.Sprintf("%s:%s", linkType, toShortID))
	}
	if linkType == "blocks" && acc != nil && toShortID != "" {
		acc.UnblocksOthers = append(acc.UnblocksOthers, toShortID)
		bumpDigest(&totals.Unblocked, &grand.Unblocked)
	}
}

func bumpDigest(local, grand *int) { *local++; *grand++ }

type digestCreatedLink struct {
	Type      string `json:"type"`
	ToShortID string `json:"to_short_id"`
	Incoming  bool   `json:"incoming,omitzero"`
}

func parseCreatedDetail(detail string) ([]string, string, []digestCreatedLink) {
	if detail == "" || detail == "[null,null,null]" || detail == "[null, null, null]" {
		return nil, "", nil
	}
	var tuple [3]jsontext.Value
	if err := json.Unmarshal([]byte(detail), &tuple); err != nil {
		return nil, "", nil
	}
	var labels []string
	if len(tuple[0]) > 0 && string(tuple[0]) != "null" {
		if err := json.Unmarshal(tuple[0], &labels); err != nil {
			return nil, "", nil
		}
	}
	var owner string
	if len(tuple[1]) > 0 && string(tuple[1]) != "null" {
		if err := json.Unmarshal(tuple[1], &owner); err != nil {
			return nil, "", nil
		}
	}
	var links []digestCreatedLink
	if len(tuple[2]) > 0 && string(tuple[2]) != "null" {
		if err := json.Unmarshal(tuple[2], &links); err != nil {
			return nil, "", nil
		}
	}
	return labels, owner, links
}

func parseLinkDetail(detail string) (string, string) {
	if detail == "" || detail == "[null,null]" || detail == "[null, null]" {
		return "", ""
	}
	var tuple [2]jsontext.Value
	if err := json.Unmarshal([]byte(detail), &tuple); err != nil {
		return "", ""
	}
	var linkType, toShortID string
	if len(tuple[0]) > 0 && string(tuple[0]) != "null" {
		if err := json.Unmarshal(tuple[0], &linkType); err != nil {
			return "", ""
		}
	}
	if len(tuple[1]) > 0 && string(tuple[1]) != "null" {
		if err := json.Unmarshal(tuple[1], &toShortID); err != nil {
			return "", ""
		}
	}
	return linkType, toShortID
}

func closeReasonFromPayload(payload string) string {
	if payload == "" {
		return ""
	}
	var p struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return ""
	}
	return p.Reason
}

func priorityFromPayload(payload string) (int64, bool) {
	if payload == "" {
		return 0, false
	}
	var p struct {
		Priority *int64 `json:"priority"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil || p.Priority == nil {
		return 0, false
	}
	return *p.Priority, true
}

func ownerFromPayload(payload string) string {
	if payload == "" {
		return ""
	}
	var p struct {
		Owner string `json:"owner"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return ""
	}
	return p.Owner
}

func labelFromPayload(payload string) string {
	if payload == "" {
		return ""
	}
	var p struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return ""
	}
	return p.Label
}

func createdInitialStateFromPayload(payload string) ([]string, string, []digestCreatedLink) {
	if payload == "" {
		return nil, "", nil
	}
	var p struct {
		Labels []string            `json:"labels"`
		Owner  string              `json:"owner"`
		Links  []digestCreatedLink `json:"links"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return nil, "", nil
	}
	return p.Labels, p.Owner, p.Links
}

func linkSummaryFromPayload(payload string) (string, string) {
	if payload == "" {
		return "", ""
	}
	var p struct {
		Type      string `json:"type"`
		ToShortID string `json:"to_short_id"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return "", ""
	}
	return p.Type, p.ToShortID
}

func applyLinksChangedDigest(payload string, totals, grand *DigestTotals, acc *digestIssueAccum) {
	if payload == "" {
		return
	}
	var p struct {
		ParentSet        *string  `json:"parent_set,omitempty"`
		ParentRemoved    *string  `json:"parent_removed,omitempty"`
		BlocksAdded      []string `json:"blocks_added,omitempty"`
		BlocksRemoved    []string `json:"blocks_removed,omitempty"`
		BlockedByAdded   []string `json:"blocked_by_added,omitempty"`
		BlockedByRemoved []string `json:"blocked_by_removed,omitempty"`
		RelatedAdded     []string `json:"related_added,omitempty"`
		RelatedRemoved   []string `json:"related_removed,omitempty"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return
	}
	add := func(linkType, target string) {
		bumpDigest(&totals.Linked, &grand.Linked)
		if acc != nil {
			acc.Linked = append(acc.Linked, fmt.Sprintf("%s:%s", linkType, target))
		}
	}
	remove := func(linkType, target string, alsoUnblocks bool) {
		bumpDigest(&totals.Unlinked, &grand.Unlinked)
		if acc != nil {
			acc.Unlinked = append(acc.Unlinked, fmt.Sprintf("%s:%s", linkType, target))
		}
		if alsoUnblocks && acc != nil && target != "" {
			acc.UnblocksOthers = append(acc.UnblocksOthers, target)
			bumpDigest(&totals.Unblocked, &grand.Unblocked)
		}
	}

	if p.ParentSet != nil {
		add("parent", *p.ParentSet)
	}
	if p.ParentRemoved != nil {
		remove("parent", *p.ParentRemoved, false)
	}
	for _, n := range p.BlocksAdded {
		add("blocks", n)
	}
	for _, n := range p.BlocksRemoved {
		remove("blocks", n, true)
	}
	for _, n := range p.BlockedByAdded {
		add("blocked_by", n)
	}
	for _, n := range p.BlockedByRemoved {
		remove("blocked_by", n, false)
	}
	for _, n := range p.RelatedAdded {
		add("related", n)
	}
	for _, n := range p.RelatedRemoved {
		remove("related", n, false)
	}
}

func renderDigestIssueAccums(m map[digestIssueKey]*digestIssueAccum) []DigestIssueActions {
	keys := make([]digestIssueKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ProjectID != keys[j].ProjectID {
			return keys[i].ProjectID < keys[j].ProjectID
		}
		return keys[i].UID < keys[j].UID
	})
	out := make([]DigestIssueActions, 0, len(keys))
	for _, k := range keys {
		acc := m[k]
		if acc == nil {
			continue
		}
		out = append(out, DigestIssueActions{
			ProjectID:    k.ProjectID,
			ProjectName:  acc.ProjectName,
			IssueUID:     k.UID,
			IssueShortID: acc.IssueShortID,
			Actions:      renderDigestActions(acc),
		})
	}
	return out
}

func renderDigestActions(acc *digestIssueAccum) []string {
	var actions []string
	if acc.Created {
		actions = append(actions, "created")
	}
	if acc.CommentCount == 1 {
		actions = append(actions, "commented")
	} else if acc.CommentCount > 1 {
		actions = append(actions, fmt.Sprintf("commented:%d", acc.CommentCount))
	}
	if acc.Edited {
		actions = append(actions, "edited")
	}
	if acc.AssignedTo != "" {
		actions = append(actions, "assigned:"+acc.AssignedTo)
	}
	if acc.Unassigned {
		actions = append(actions, "unassigned")
	}
	if acc.PrioritySet != nil {
		actions = append(actions, fmt.Sprintf("priority:%d", *acc.PrioritySet))
	}
	if acc.PriorityCleared {
		actions = append(actions, "priority_cleared")
	}
	for _, l := range acc.LabelsAdded {
		actions = append(actions, "labeled:"+l)
	}
	for _, l := range acc.LabelsRemoved {
		actions = append(actions, "unlabeled:"+l)
	}
	actions = append(actions, acc.Linked...)
	for _, u := range acc.Unlinked {
		actions = append(actions, "un"+u)
	}
	for _, n := range acc.UnblocksOthers {
		actions = append(actions, "unblocks:"+n)
	}
	if acc.Reopened {
		actions = append(actions, "reopened")
	}
	if acc.CloseReason != "" {
		actions = append(actions, "closed:"+acc.CloseReason)
	}
	if acc.Deleted {
		actions = append(actions, "deleted")
	}
	if acc.Restored {
		actions = append(actions, "restored")
	}
	if acc.Other > 0 {
		actions = append(actions, fmt.Sprintf("other:%d", acc.Other))
	}
	if len(actions) == 0 {
		actions = []string{"-"}
	}
	return dedupeDigestActions(actions)
}

func dedupeDigestActions(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
	}
	return out
}
