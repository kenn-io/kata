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

// ProjectMetadataAdoptionPayload encodes existing project metadata as a
// synthetic from-empty diff for a federation adoption baseline.
func ProjectMetadataAdoptionPayload(metadata db.JSONBlob) (string, error) {
	current := map[string]jsontext.Value{}
	if len(metadata) > 0 {
		if err := json.Unmarshal([]byte(metadata), &current); err != nil {
			return "", fmt.Errorf("decode adopted project metadata: %w", err)
		}
	}
	type diffEntry struct {
		From any            `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	diff := make(map[string]diffEntry, len(current))
	for key, value := range current {
		if db.CronControlKey(key) && value.Kind() == jsontext.KindNull {
			continue
		}
		diff[key] = diffEntry{From: nil, To: value}
	}
	payload, err := json.Marshal(struct {
		Diff map[string]diffEntry `json:"diff"`
	}{Diff: diff})
	if err != nil {
		return "", fmt.Errorf("marshal adopted project metadata event: %w", err)
	}
	return string(payload), nil
}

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
		!stringPointersEqual(existing.IssueUID, remote.IssueUID) ||
		!stringPointersEqual(existing.RelatedIssueUID, remote.RelatedIssueUID) ||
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

func stringPointersEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// DirectLinkPeers returns explicit link endpoints eligible for
// a supplemental direct-spoke proof. It never modifies the event payload.
func DirectLinkPeers(event db.FoldEvent) (map[string]bool, error) {
	if event.Type != "issue.unlinked" && !directLinkAdditionEligible(event) {
		return nil, nil
	}
	var peers map[string]bool
	add := func(uid string) {
		if uid != "" {
			if peers == nil {
				peers = make(map[string]bool)
			}
			peers[uid] = true
		}
	}
	_, _, err := StripCrossProjectLinkAdditions(event, func(uid string) bool {
		add(uid)
		return false
	})
	if err != nil {
		return nil, err
	}
	if event.Type == "issue.snapshot" {
		parents, err := directParentAssignments(event)
		if err != nil {
			return nil, err
		}
		for _, parent := range parents {
			if parent.ToUID == event.IssueUID {
				// A snapshot with an incoming parent link sets the child's
				// parent. That needs ordinary authority over the child,
				// even when another link in the snapshot names the child.
				delete(peers, parent.FromUID)
			}
		}
	}
	if event.Type == "issue.links_changed" || event.Type == "issue.unlinked" {
		payload := db.PayloadMap(event.Payload)
		if event.Type == "issue.links_changed" {
			uid, _ := db.StringValue(payload["parent_removed_uid"])
			add(uid)
			for _, key := range []string{"blocks_removed_uids", "blocked_by_removed_uids", "related_removed_uids"} {
				for _, uid := range db.StringSlice(payload[key]) {
					delete(peers, uid)
				}
			}
		} else if kind, _ := db.StringValue(payload["type"]); kind == "parent" {
			child, parent := parentRemovalEndpoints(event, payload)
			add(map[string]string{child: parent, parent: child}[event.IssueUID])
		}
	}
	return peers, nil
}

// directLinkAdditionEligible requires standalone parent links to name the child
// as the primary issue. Otherwise, the event needs ordinary authority for the child.
func directLinkAdditionEligible(event db.FoldEvent) bool {
	switch event.Type {
	case "issue.created", "issue.links_changed", "issue.snapshot":
		return true
	case "issue.linked":
	default:
		return false
	}
	payload := db.PayloadMap(event.Payload)
	if kind, _ := db.StringValue(payload["type"]); kind != "parent" {
		return true
	}
	child, _ := db.StringValue(payload["from_uid"])
	return child != "" && child == event.IssueUID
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
			child, parent := parentRemovalEndpoints(moveSnapshotFoldEvent(event), payload)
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
			from, to := parentRemovalEndpoints(event, db.PayloadMap(event.Payload))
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
		assignments, err := directParentAssignments(event)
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

// parentRemovalEndpoints returns the child-to-parent storage endpoints removed
// by event. Old parent unlinks without storage endpoints are read as
// from_uid -> to_uid only when the event's primary issue is the child.
func parentRemovalEndpoints(event db.FoldEvent, payload map[string]jsontext.Value) (string, string) {
	if event.Type == "issue.links_changed" {
		to, _ := db.StringValue(payload["parent_removed_uid"])
		return event.IssueUID, to
	}
	if kind, _ := db.StringValue(payload["type"]); kind != "parent" {
		return "", ""
	}
	_, fromPresent := payload["link_from_uid"]
	_, toPresent := payload["link_to_uid"]
	if !fromPresent && !toPresent {
		from, _ := db.StringValue(payload["from_uid"])
		to, _ := db.StringValue(payload["to_uid"])
		if from != event.IssueUID {
			return "", ""
		}
		return from, to
	}
	from, _ := db.StringValue(payload["link_from_uid"])
	to, _ := db.StringValue(payload["link_to_uid"])
	return from, to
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

func directParentAssignments(event db.FoldEvent) ([]db.FoldLinkKey, error) {
	switch event.Type {
	case "issue.links_changed":
		parent, _ := db.StringValue(db.PayloadMap(event.Payload)["parent_set_uid"])
		if parent != "" {
			return []db.FoldLinkKey{{FromUID: event.IssueUID, ToUID: parent, Type: "parent"}}, nil
		}
	case "issue.linked":
		payload := db.PayloadMap(event.Payload)
		kind, _ := db.StringValue(payload["type"])
		if kind == "parent" {
			from, _ := db.StringValue(payload["from_uid"])
			to, _ := db.StringValue(payload["to_uid"])
			if from != "" && to != "" {
				return []db.FoldLinkKey{{FromUID: from, ToUID: to, Type: kind}}, nil
			}
		}
	case "issue.created", "issue.snapshot":
		var doc struct {
			Links []db.IssueDocumentLink `json:"links"`
		}
		if err := json.Unmarshal(event.Payload, &doc); err != nil {
			return nil, fmt.Errorf("%w: decode parent links: %v", db.ErrFederationIngestValidation, err)
		}
		var parents []db.FoldLinkKey
		for _, link := range doc.Links {
			if link.Type == "parent" && link.ToIssueUID != "" {
				parents = append(parents, snapshotLinkKey(event.IssueUID, link))
			}
		}
		return parents, nil
	}
	return nil, nil
}
