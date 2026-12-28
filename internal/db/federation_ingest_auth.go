package db

import (
	"cmp"
	"encoding/json/v2"
	"maps"
	"strings"
)

// FederationRefusedDependencies tracks issues, comments, and cron runs whose
// producing events were refused earlier in a push batch or pass so later
// causally dependent events are deferred without sending them out of order.
type FederationRefusedDependencies struct {
	issues   map[string]*FederationProjectNotEnrolledError
	comments map[string]*FederationProjectNotEnrolledError
	cronRuns map[string]*FederationProjectNotEnrolledError
}

// NewFederationRefusedDependencies returns an initialized dependency tracker.
func NewFederationRefusedDependencies() *FederationRefusedDependencies {
	return &FederationRefusedDependencies{
		issues:   map[string]*FederationProjectNotEnrolledError{},
		comments: map[string]*FederationProjectNotEnrolledError{},
		cronRuns: map[string]*FederationProjectNotEnrolledError{},
	}
}

// Clone returns a shallow copy of d so callers can evaluate candidate batches
// without mutating confirmed dependencies before a batch is submitted.
func (d *FederationRefusedDependencies) Clone() *FederationRefusedDependencies {
	return &FederationRefusedDependencies{
		issues:   maps.Clone(d.issues),
		comments: maps.Clone(d.comments),
		cronRuns: maps.Clone(d.cronRuns),
	}
}

// Record stores artifacts produced by a refused event. When commentAlreadyPresent
// is non-nil, comments that already exist on the hub or were created by an
// earlier surviving event are not recorded as missing.
func (d *FederationRefusedDependencies) Record(
	event RemoteEvent,
	refusal *FederationProjectNotEnrolledError,
	commentAlreadyPresent func(commentUID string) (bool, error),
) error {
	switch event.Type {
	case "issue.created", "issue.snapshot", "issue.moved":
		if uid := EventIssueUID(event.IssueUID); uid != "" {
			if _, exists := d.issues[uid]; !exists {
				d.issues[uid] = refusal
			}
		}
		for _, commentUID := range FederationSnapshotCommentUIDs(event) {
			if _, exists := d.comments[commentUID]; exists {
				continue
			}
			if commentAlreadyPresent != nil {
				present, err := commentAlreadyPresent(commentUID)
				if err != nil {
					return err
				}
				if present {
					continue
				}
			}
			d.comments[commentUID] = refusal
		}
	case "issue.commented":
		if commentUID := FederationCommentEventUID(event); commentUID != "" {
			if _, exists := d.comments[commentUID]; !exists {
				if commentAlreadyPresent != nil {
					present, err := commentAlreadyPresent(commentUID)
					if err != nil {
						return err
					}
					if present {
						return nil
					}
				}
				d.comments[commentUID] = refusal
			}
		}
	case "cron.run.observed", "cron.run.snapshot":
		var run CronRunObservation
		if json.Unmarshal(event.Payload, &run) == nil && run.UID != "" {
			if _, exists := d.cronRuns[run.UID]; !exists {
				d.cronRuns[run.UID] = refusal
			}
		}
	}
	return nil
}

// Dependency returns the refusal of an earlier event that event causally
// depends on, or nil if event has no refused dependency.
func (d *FederationRefusedDependencies) Dependency(event RemoteEvent) *FederationProjectNotEnrolledError {
	switch {
	case strings.HasPrefix(event.Type, "issue."):
		if primary := EventIssueUID(event.IssueUID); primary != "" {
			if refusal, ok := d.issues[primary]; ok {
				return refusal
			}
		}
		switch event.Type {
		case "issue.comment_edited":
			if commentUID, ok := StringValue(PayloadMap(event.Payload)["comment_uid"]); ok {
				if refusal, exists := d.comments[commentUID]; exists {
					return refusal
				}
			}
		case "issue.commented":
			if replyTo, ok := StringValue(PayloadMap(event.Payload)["reply_to_uid"]); ok {
				if refusal, exists := d.comments[replyTo]; exists {
					return refusal
				}
			}
		case "issue.moved":
			for _, commentUID := range federationSnapshotCommentRefs(event) {
				if refusal, exists := d.comments[commentUID]; exists {
					return refusal
				}
			}
		}
	case event.Type == "cron.run.observed" || event.Type == "cron.run.snapshot":
		var run CronRunObservation
		if json.Unmarshal(event.Payload, &run) == nil {
			if run.UID != "" {
				if refusal, ok := d.cronRuns[run.UID]; ok {
					return refusal
				}
			}
			if run.IssueUID != nil {
				if refusal, ok := d.issues[*run.IssueUID]; ok {
					return refusal
				}
			}
		}
	}
	return nil
}

// FederationEventCommentUIDs returns the comment UIDs created or embedded by
// one federation event.
func FederationEventCommentUIDs(event RemoteEvent) []string {
	switch event.Type {
	case "issue.commented":
		if commentUID := FederationCommentEventUID(event); commentUID != "" {
			return []string{commentUID}
		}
		return nil
	case "issue.created", "issue.snapshot", "issue.moved", RepeatedImportEventType:
		return FederationSnapshotCommentUIDs(event)
	default:
		return nil
	}
}

// FederationCommentEventUID returns the comment that a comment event is about.
func FederationCommentEventUID(event RemoteEvent) string {
	m := PayloadMap(event.Payload)
	if commentUID, ok := StringValue(m["comment_uid"]); ok && commentUID != "" {
		return commentUID
	}
	commentUID, _ := StringValue(m["uid"])
	return commentUID
}

// FederationSnapshotCommentUIDs returns the comments in an issue snapshot.
func FederationSnapshotCommentUIDs(event RemoteEvent) []string {
	snapshot := event
	if event.Type == "issue.moved" {
		snapshot = FederationMoveSnapshotEvent(event)
	}
	if len(snapshot.Payload) == 0 {
		return nil
	}
	var doc struct {
		Comments []struct {
			CommentUID string `json:"comment_uid"`
			UID        string `json:"uid"`
		} `json:"comments"`
	}
	if json.Unmarshal(snapshot.Payload, &doc) != nil {
		return nil
	}
	var out []string
	for _, comment := range doc.Comments {
		if id := cmp.Or(comment.CommentUID, comment.UID); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func federationSnapshotCommentRefs(event RemoteEvent) []string {
	snapshot := event
	if event.Type == "issue.moved" {
		snapshot = FederationMoveSnapshotEvent(event)
	}
	if len(snapshot.Payload) == 0 {
		return nil
	}
	var doc struct {
		Comments []struct {
			CommentUID string `json:"comment_uid"`
			UID        string `json:"uid"`
			ReplyToUID string `json:"reply_to_uid"`
		} `json:"comments"`
	}
	if json.Unmarshal(snapshot.Payload, &doc) != nil {
		return nil
	}
	var out []string
	for _, comment := range doc.Comments {
		if id := cmp.Or(comment.CommentUID, comment.UID); id != "" {
			out = append(out, id)
		}
		if comment.ReplyToUID != "" {
			out = append(out, comment.ReplyToUID)
		}
	}
	return out
}
