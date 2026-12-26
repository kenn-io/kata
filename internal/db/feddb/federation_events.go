package feddb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

// CanonicalizeFederationSnapshotAuthors rewrites an adoption snapshot's
// embedded authors to its bound actor and recomputes the portable hash.
func CanonicalizeFederationSnapshotAuthors(event db.RemoteEvent, boundActor string) (db.RemoteEvent, error) {
	boundActor = strings.TrimSpace(boundActor)
	if (event.Type != "issue.close_history" && event.Type != "issue.snapshot" && event.Type != "cron.job.snapshot" && event.Type != "cron.workflow.snapshot") || boundActor == "" {
		return event, nil
	}
	var payload map[string]jsontext.Value
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return db.RemoteEvent{}, fmt.Errorf("%w: event %s issue.snapshot payload is invalid JSON",
			db.ErrFederationIngestValidation, event.EventUID)
	}
	if payload == nil {
		return db.RemoteEvent{}, fmt.Errorf("%w: event %s issue.snapshot payload must be a JSON object",
			db.ErrFederationIngestValidation, event.EventUID)
	}
	actorJSON, err := json.Marshal(boundActor)
	if err != nil {
		return db.RemoteEvent{}, fmt.Errorf("marshal federation snapshot author: %w", err)
	}
	payload["author"] = actorJSON
	for _, field := range []string{"comments", "links"} {
		raw, ok := payload[field]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var entries []map[string]jsontext.Value
		if err := json.Unmarshal(raw, &entries); err != nil {
			return db.RemoteEvent{}, fmt.Errorf("%w: event %s issue.snapshot %s payload is invalid JSON",
				db.ErrFederationIngestValidation, event.EventUID, field)
		}
		for index := range entries {
			if entries[index] == nil {
				return db.RemoteEvent{}, fmt.Errorf("%w: event %s issue.snapshot %s payload entry must be a JSON object",
					db.ErrFederationIngestValidation, event.EventUID, field)
			}
			entries[index]["author"] = actorJSON
		}
		normalized, err := json.Marshal(entries)
		if err != nil {
			return db.RemoteEvent{}, fmt.Errorf("marshal federation snapshot %s: %w", field, err)
		}
		payload[field] = normalized
	}
	normalizedPayload, err := json.Marshal(payload)
	if err != nil {
		return db.RemoteEvent{}, fmt.Errorf("marshal federation snapshot payload: %w", err)
	}
	event.Payload = normalizedPayload
	event.ContentHash, err = db.EventContentHash(db.EventHashInput{
		UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName,
		IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		HLCCounter: event.HLCCounter,
		CreatedAt:  event.CreatedAt.UTC().Format(db.EventTimestampFormat), Payload: event.Payload,
	})
	if err != nil {
		return db.RemoteEvent{}, fmt.Errorf("hash canonical federation snapshot: %w", err)
	}
	return event, nil
}

// LocalEchoMatchesCanonicalSnapshot reports whether a pulled hash mismatch is
// exactly the allowed canonical-author rewrite of one local adoption snapshot.
func LocalEchoMatchesCanonicalSnapshot(existing db.Event, remote db.RemoteEvent) (bool, error) {
	if existing.Type != remote.Type || (existing.Type != "issue.snapshot" && existing.Type != "cron.job.snapshot" && existing.Type != "cron.workflow.snapshot") {
		return false, nil
	}
	if existing.UID != remote.EventUID ||
		existing.OriginInstanceUID != remote.OriginInstanceUID ||
		existing.ProjectUID != remote.ProjectUID ||
		!db.StringPointersEqual(existing.IssueUID, remote.IssueUID) ||
		!db.StringPointersEqual(existing.RelatedIssueUID, remote.RelatedIssueUID) ||
		existing.Actor != remote.Actor ||
		existing.HLCPhysicalMS != remote.HLCPhysicalMS ||
		existing.HLCCounter != remote.HLCCounter ||
		existing.CreatedAt.UTC().Format(db.EventTimestampFormat) != remote.CreatedAt.UTC().Format(db.EventTimestampFormat) {
		return false, nil
	}
	local := db.RemoteEvent{
		EventUID: existing.UID, OriginInstanceUID: existing.OriginInstanceUID,
		ProjectUID: existing.ProjectUID, ProjectName: existing.ProjectName,
		IssueUID: existing.IssueUID, RelatedIssueUID: existing.RelatedIssueUID,
		Type: existing.Type, Actor: existing.Actor, HLCPhysicalMS: existing.HLCPhysicalMS,
		HLCCounter: existing.HLCCounter, ContentHash: existing.ContentHash,
		Payload: jsontext.Value(existing.Payload), CreatedAt: existing.CreatedAt,
	}
	canonical, err := CanonicalizeFederationSnapshotAuthors(local, remote.Actor)
	if err != nil {
		return false, err
	}
	return canonical.ContentHash == remote.ContentHash, nil
}

// DirectParentRemovals tracks parent operations only when needed for
// reference authorization or validation of an older child-primary unlink.
func DirectParentRemovals(ctx context.Context, tx federationHistoryQuery, events []db.RemoteEvent, authorizeReference bool) (map[string][]string, error) {
	if !authorizeReference {
		needed := false
		for _, event := range events {
			if event.Type != "issue.unlinked" {
				continue
			}
			payload := db.PayloadMap(event.Payload)
			_, hasFrom := payload["link_from_uid"]
			_, hasTo := payload["link_to_uid"]
			child, parent := db.ParentRemovalEndpoints(moveSnapshotFoldEvent(event), payload)
			if !hasFrom && !hasTo && child != "" && parent != "" {
				needed = true
				break
			}
		}
		if !needed {
			return nil, nil
		}
	}
	ordered := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		ordered = append(ordered, moveSnapshotFoldEvent(event))
	}
	slices.SortStableFunc(ordered, func(a, b db.FoldEvent) int { return db.CompareClock(db.ClockOf(a), db.ClockOf(b)) })
	parents := map[string]string{}
	removed := map[string][]string{}
	parentOf := func(child string) (string, error) {
		if parent, known := parents[child]; known {
			return parent, nil
		}
		var parent string
		err := tx.QueryRowContext(ctx, `SELECT to_issue_uid FROM links WHERE from_issue_uid=$1 AND type='parent'`, child).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		parents[child] = parent
		return parent, nil
	}
	for _, event := range ordered {
		if event.Type == "issue.unlinked" || event.Type == "issue.links_changed" {
			from, to := db.ParentRemovalEndpoints(event, db.PayloadMap(event.Payload))
			if from != "" && to != "" {
				parent, err := parentOf(from)
				if err != nil {
					return nil, err
				}
				_, hasFrom := db.PayloadMap(event.Payload)["link_from_uid"]
				_, hasTo := db.PayloadMap(event.Payload)["link_to_uid"]
				if event.Type == "issue.unlinked" && !hasFrom && !hasTo && parent != to {
					return nil, fmt.Errorf("%w: This older change tries to remove a parent the issue no longer has", db.ErrFederationIngestValidation)
				}
				if parent == to {
					parents[from] = ""
				}
			}
		}
		assignments, err := db.DirectParentAssignments(event)
		if err != nil {
			return nil, err
		}
		for _, key := range assignments {
			parent, err := parentOf(key.FromUID)
			if err != nil {
				return nil, err
			}
			if parent != "" && parent != key.ToUID {
				removed[event.UID] = append(removed[event.UID], parent)
			}
			parents[key.FromUID] = key.ToUID
		}
	}
	return removed, nil
}

// ValidateUnlinkStorageEndpoints checks the optional directional storage
// endpoints of an issue.unlinked event. Blocks unlinks must carry them. Parent
// unlinks may omit both only in the old form whose primary issue is the
// payload from_uid (the child). The payload is never rewritten.
func ValidateUnlinkStorageEndpoints(
	event db.RemoteEvent,
	payload map[string]jsontext.Value,
	linkType, primaryUID, fromUID, toUID string,
) error {
	if event.Type != "issue.unlinked" {
		return nil
	}
	rawFrom, fromPresent := payload["link_from_uid"]
	rawTo, toPresent := payload["link_to_uid"]
	if fromPresent != toPresent {
		return fmt.Errorf("%w: issue.unlinked storage endpoints must be paired", db.ErrFederationIngestValidation)
	}
	if !fromPresent {
		if linkType == "blocks" || (linkType == "parent" && primaryUID != fromUID) {
			return fmt.Errorf("%w: issue.unlinked missing directional storage endpoints", db.ErrFederationIngestValidation)
		}
		return nil
	}
	linkFromUID, fromOK := db.StringValue(rawFrom)
	linkToUID, toOK := db.StringValue(rawTo)
	if !fromOK || !toOK {
		return fmt.Errorf("%w: issue.unlinked storage endpoints must be strings", db.ErrFederationIngestValidation)
	}
	if !katauid.Valid(linkFromUID) || !katauid.Valid(linkToUID) || linkFromUID == linkToUID {
		return fmt.Errorf("%w: issue.unlinked has invalid storage endpoints", db.ErrFederationIngestValidation)
	}
	matchesForward := linkFromUID == fromUID && linkToUID == toUID
	matchesReverse := linkFromUID == toUID && linkToUID == fromUID
	if !matchesForward && !matchesReverse {
		return fmt.Errorf("%w: issue.unlinked storage endpoints disagree with payload endpoints", db.ErrFederationIngestValidation)
	}
	return nil
}
