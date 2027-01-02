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
)

// AllowsRepeatedIssueSnapshot reports whether a fresh event may target an
// issue the hub project already holds. Only an issue.snapshot inside an
// adoption baseline qualifies: that push carries whole issues from another
// copy of the project. The pushing spoke must also advertise
// RepeatedAdoptionEventFeature, because it keeps its own snapshot and has to
// replay it by the same rule. Every other fresh creation for a known issue
// stays refused.
func AllowsRepeatedIssueSnapshot(eventType string, adoptionBaseline bool, eventFeatures string) bool {
	return adoptionBaseline && eventType == "issue.snapshot" &&
		db.RequireEventFeatures(eventFeatures, db.RepeatedAdoptionEventFeature) == nil
}

// RepeatedSnapshotSQLLookups answers RepeatedSnapshotDeltas' questions from
// the hub's tables and from the push itself. A fresh snapshot in the push
// creates its issue and may give another issue a parent before the hub's rows
// show either.
func RepeatedSnapshotSQLLookups(ctx context.Context, tx federationHistoryQuery, events []db.FederationIngestEvent) *db.RepeatedSnapshotLookups {
	batch := map[string]struct{}{}
	lookups := &db.RepeatedSnapshotLookups{}
	held := func(uid string) bool {
		var found int
		return tx.QueryRowContext(ctx, `SELECT 1 FROM issues WHERE uid=$1`, uid).Scan(&found) == nil
	}
	for _, input := range events {
		if input.Event.Type != "issue.created" && input.Event.Type != "issue.snapshot" {
			continue
		}
		issueUID := db.EventIssueUID(input.Event.IssueUID)
		if issueUID == "" {
			continue
		}
		var doc db.IssueDocumentPayload
		if err := json.Unmarshal(input.Event.Payload, &doc); err != nil {
			continue
		}
		batch[issueUID] = struct{}{}
		// Only a fresh snapshot establishes its links by being stored.
		// Reserving them keeps a winning repeated snapshot for the peer from
		// emitting a redundant issue.linked event without the original date,
		// and prevents conflicting parent assignments in the same push.
		fresh, checked := false, false
		for _, link := range doc.Links {
			if link.ToIssueUID == "" {
				continue
			}
			if !checked {
				fresh, checked = !held(issueUID), true
			}
			if !fresh {
				continue
			}
			key := db.SnapshotLinkKey(issueUID, link)
			lookups.SetLink(key)
			if key.Type == "parent" {
				lookups.SetParent(key.FromUID, key.ToUID)
			}
		}
	}
	lookups.IssueKnown = func(uid string) (bool, error) {
		if _, ok := batch[uid]; ok {
			return true, nil
		}
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM issues WHERE uid=$1`, uid).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	// A stored parent wins over one the push only proposes.
	proposed := lookups.Parents
	lookups.Parents = nil
	lookups.ParentOf = func(childUID string) (string, error) {
		var parent string
		err := tx.QueryRowContext(ctx, `SELECT to_issue_uid FROM links WHERE from_issue_uid=$1 AND type='parent' LIMIT 1`, childUID).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return proposed[childUID], nil
		}
		return parent, err
	}
	return lookups
}

// CheckFederationFreshIssueHolder refuses a fresh issue.created or
// issue.snapshot whose issue UID is held by a different project on this hub.
// Issue UIDs are unique across a hub, and an archived project keeps its
// issues, so the push can never succeed until that project is purged or the
// issue is moved. A validation error lets the pushing spoke quarantine the
// batch and show the reason instead of retrying a lookup failure forever. The
// error names the issue and never the other project, which the spoke may not
// be allowed to see.
func CheckFederationFreshIssueHolder(ctx context.Context, tx federationHistoryQuery, projectID int64, eventType, issueUID string) error {
	if issueUID == "" || (eventType != "issue.created" && eventType != "issue.snapshot") {
		return nil
	}
	var holder int64
	err := tx.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE uid=$1`, issueUID).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if holder == projectID {
		return nil
	}
	return fmt.Errorf("%w: fresh %s targets issue %s, which another project on this hub already holds; "+
		"issue UIDs are unique across a hub and an archived project keeps its issues until it is purged",
		db.ErrFederationIngestValidation, eventType, issueUID)
}

// ValidateAdoptionBaselineSingleClock checks that a continuation chunk is one
// baseline when the hub stored no earlier snapshot to compare its clock with.
func ValidateAdoptionBaselineSingleClock(events []db.FederationIngestEvent) error {
	for _, input := range events {
		first := events[0].Event
		if input.Event.HLCPhysicalMS != first.HLCPhysicalMS || input.Event.HLCCounter != first.HLCCounter {
			return fmt.Errorf("%w: adoption baseline event %s is outside the chunk's baseline boundary",
				db.ErrFederationIngestValidation, input.Event.EventUID)
		}
	}
	return nil
}

// RepeatedImportClock returns the clock for the hub's events of a winning
// copy. The copy takes the place of the snapshot it replaces, so changes the
// home made after that snapshot replay after it. It also replays after any
// earlier creation, snapshot, or copy of the issue, because the hub found the
// copy newer than all of them.
func RepeatedImportClock(ctx context.Context, q federationHistoryQuery, issueUID string, snapshot db.EventHLCTimestamp) (db.EventHLCTimestamp, error) {
	var latest db.EventHLCTimestamp
	err := q.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter FROM events
 WHERE issue_uid=$1 AND type IN ('issue.created','issue.snapshot',$2)
 ORDER BY hlc_physical_ms DESC, hlc_counter DESC LIMIT 1`, issueUID, db.RepeatedImportEventType).Scan(&latest.PhysicalMS, &latest.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return db.EventHLCTimestamp{}, fmt.Errorf("read latest copy clock: %w", err)
	}
	if db.CompareEventHLC(latest, snapshot) >= 0 {
		return db.EventHLCTimestamp{PhysicalMS: latest.PhysicalMS, Counter: latest.Counter + 1}, nil
	}
	return snapshot, nil
}

// SupersededFederationSnapshotsResult describes the snapshot rows deleted by
// AcknowledgeSupersededFederationSnapshots. IssueUIDs holds the distinct
// non-empty issue UIDs from the deleted rows unless FullScope is true (a
// deleted row had no issue UID and requires a full project reconciliation).
// ParentChildUIDs holds distinct non-empty child UIDs from incoming parent
// edges inside the deleted snapshots (where child != deleted subject) so scoped
// link replay can restore those children's earlier parents without putting a
// deleted child's parent target into FullScope and replaying unrelated siblings.
type SupersededFederationSnapshotsResult struct {
	Deleted         int64
	IssueUIDs       []string
	ParentChildUIDs []string
	FullScope       bool
}

// AcknowledgeSupersededFederationSnapshots deletes a spoke's own adoption
// snapshots that the hub did not store because its project already held the
// issues, and returns the deleted count and affected issue UIDs from the same
// DELETE statement. The spoke then reconciles only what the hub holds, so the
// two agree. Only this home's own issue.snapshot events qualify, and deleting
// them again is a no-op.
//
// A snapshot is deleted only when the log holds another creation of its issue,
// which a pull brings from the hub. That creation can be another home's, this
// home's own from an earlier adoption, or a move into the project. Without one
// the snapshot is the home's only record of the issue, and the function
// changes nothing and returns ErrFederationPushAwaitsPull.
func AcknowledgeSupersededFederationSnapshots(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string, eventUIDs []string) (SupersededFederationSnapshotsResult, error) {
	for chunk := range slices.Chunk(eventUIDs, 500) {
		slots, args := make([]string, len(chunk)), []any{projectID, originInstanceUID}
		for i, uid := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+3)
			args = append(args, uid)
		}
		// Only generated placeholders enter the SQL; UIDs are bound parameters.
		named := ` AND s.uid IN (` + strings.Join(slots, ",") + `)`
		var waiting int
		//nolint:gosec // G202: the concatenated SQL fragments contain no user data.
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM events s WHERE s.project_id=$1 AND s.origin_instance_uid=$2
 AND s.type='issue.snapshot'`+named+` AND NOT EXISTS (SELECT 1 FROM events r WHERE r.issue_uid=s.issue_uid
 AND r.id<>s.id AND r.type IN ('issue.created','issue.snapshot','issue.moved')) LIMIT 1`, args...).Scan(&waiting)
		if err == nil {
			return SupersededFederationSnapshotsResult{}, db.ErrFederationPushAwaitsPull
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return SupersededFederationSnapshotsResult{}, fmt.Errorf("check superseded federation snapshots: %w", err)
		}
	}
	var out SupersededFederationSnapshotsResult
	seen := map[string]struct{}{}
	seenParentChildren := map[string]struct{}{}
	for chunk := range slices.Chunk(eventUIDs, 500) {
		slots, args := make([]string, len(chunk)), []any{projectID, originInstanceUID}
		for i, uid := range chunk {
			slots[i] = fmt.Sprintf("$%d", i+3)
			args = append(args, uid)
		}
		//nolint:gosec // G202: the concatenated SQL fragments contain no user data.
		rows, err := tx.QueryContext(ctx, `DELETE FROM events WHERE project_id=$1 AND origin_instance_uid=$2
 AND type='issue.snapshot' AND uid IN (`+strings.Join(slots, ",")+`) RETURNING issue_uid, type, payload`, args...)
		if err != nil {
			return SupersededFederationSnapshotsResult{}, fmt.Errorf("drop superseded federation snapshots: %w", err)
		}
		for rows.Next() {
			var issueUID sql.NullString
			var eventType, payload string
			if err := rows.Scan(&issueUID, &eventType, &payload); err != nil {
				_ = rows.Close()
				return SupersededFederationSnapshotsResult{}, fmt.Errorf("scan dropped superseded federation snapshot issue: %w", err)
			}
			out.Deleted++
			uid := strings.TrimSpace(issueUID.String)
			if !issueUID.Valid || uid == "" {
				out.FullScope = true
				continue
			}
			if _, ok := seen[uid]; !ok {
				seen[uid] = struct{}{}
				out.IssueUIDs = append(out.IssueUIDs, uid)
			}
			for _, edge := range db.EventLinkEdges(eventType, uid, jsontext.Value(payload)) {
				if edge.Type != "parent" || edge.FromUID == "" || edge.FromUID == uid {
					continue
				}
				if _, ok := seenParentChildren[edge.FromUID]; !ok {
					seenParentChildren[edge.FromUID] = struct{}{}
					out.ParentChildUIDs = append(out.ParentChildUIDs, edge.FromUID)
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return SupersededFederationSnapshotsResult{}, fmt.Errorf("iterate dropped superseded federation snapshots: %w", err)
		}
		if err := rows.Close(); err != nil {
			return SupersededFederationSnapshotsResult{}, fmt.Errorf("close dropped superseded federation snapshots: %w", err)
		}
	}
	if out.FullScope {
		out.IssueUIDs = nil
		out.ParentChildUIDs = nil
	}
	return out, nil
}
