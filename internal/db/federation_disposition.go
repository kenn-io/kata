package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
)

// FederationEventDisposition records the explicit federation outcome of a
// local-origin event in meta under FederationAcknowledgedEventPrefix +
// "<projectUID>.<eventUID>".
//
// An event without a disposition row is unresolved (pending push if above
// push_cursor_event_id). Once resolved ahead of the cursor or marked
// explicitly, every event carries exactly one of these four dispositions:
//
//   - accepted ("1"):       Hub accepted the event (out of order).
//   - local-only ("local"): Hub refused after an actor-change rejoin; always
//     kept across resets and triggers rejoin comment-dependent retention.
//   - skipped ("skipped"):  Operator passed over via quarantine skip; resolved
//     for push without claiming hub acceptance, pruned to surviving local work
//     at reset time, and does not hijack rejoin comment-dependent retention.
//   - private ("private"):  Belongs to an issue moved to a private local
//     project; handled by private_issue.go.
type FederationEventDisposition string

// Explicit per-event federation dispositions stored under
// FederationAcknowledgedEventPrefix + "<projectUID>.<eventUID>".
const (
	FederationDispositionAccepted  FederationEventDisposition = "1"
	FederationDispositionLocalOnly FederationEventDisposition = "local"
	FederationDispositionSkipped   FederationEventDisposition = "skipped"
	FederationDispositionPrivate   FederationEventDisposition = "private"

	// federationDispositionSkippedKept records a skipped event whose keep
	// decision was already saved by a prior reset, so a follow-up reset mid-
	// download does not drop it while its issue's baseline has not arrived.
	federationDispositionSkippedKept FederationEventDisposition = "skipped_kept"
)

func federationDispositionInSQL(alias string, dispositions ...FederationEventDisposition) string {
	quoted := make([]string, len(dispositions))
	for i, d := range dispositions {
		quoted[i] = `'` + string(d) + `'`
	}
	return `EXISTS (SELECT 1 FROM meta WHERE key='` + FederationAcknowledgedEventPrefix + `' || (SELECT uid FROM projects WHERE id=` + alias + `.project_id) || '.' || ` + alias + `.uid AND value IN (` + strings.Join(quoted, ",") + `))`
}

func federationSkippedDispositionSQL(alias string) string {
	return federationDispositionInSQL(alias, FederationDispositionSkipped, federationDispositionSkippedKept)
}

func federationUnsharedDispositionSQL(alias string) string {
	return federationDispositionInSQL(alias, FederationDispositionLocalOnly, FederationDispositionSkipped, federationDispositionSkippedKept)
}

// SkipFederationEvents marks the unresolved local-origin events listed in uids
// above the project's push cursor with FederationDispositionSkipped. Already
// accepted events at or below the push cursor are untouched. Any affected issue
// that currently has comments also gets FederationSkippedCommentPrefix so a hub
// move or scoped export cannot leak unshared comments through a later local move.
func SkipFederationEvents(ctx context.Context, tx *sql.Tx, projectID int64, uids []string, origin string) error {
	if len(uids) == 0 {
		return nil
	}
	const chunkSize = 500
	steps := []struct{ head, tail string }{
		{
			head: `INSERT INTO meta(key,value) SELECT DISTINCT '` + FederationSkippedCommentPrefix + `' || e.issue_uid,'1'`,
			tail: ` AND e.issue_uid IS NOT NULL AND e.type IN ('issue.commented','issue.comment_edited','issue.created','issue.snapshot','` + RepeatedImportEventType + `')
 AND EXISTS (SELECT 1 FROM comments c JOIN issues i ON i.id=c.issue_id WHERE i.uid=e.issue_uid)`,
		},
		{
			head: `INSERT INTO meta(key,value) SELECT '` + FederationAcknowledgedEventPrefix + `' || p.uid || '.' || e.uid,'` + string(FederationDispositionSkipped) + `'`,
			tail: ``,
		},
	}
	for _, step := range steps {
		for start := 0; start < len(uids); start += chunkSize {
			chunk := uids[start:min(start+chunkSize, len(uids))]
			placeholders := make([]string, len(chunk))
			args := make([]any, 0, 2+len(chunk))
			args = append(args, projectID, origin)
			for i, uid := range chunk {
				placeholders[i] = fmt.Sprintf("$%d", i+3)
				args = append(args, uid)
			}
			where := ` FROM events e JOIN projects p ON p.id=e.project_id JOIN federation_bindings b ON b.project_id=e.project_id
 WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>b.push_cursor_event_id
 AND e.uid IN (` + strings.Join(placeholders, ",") + `) AND ` + FederationUnresolvedEventSQL("e")
			//nolint:gosec // G202: only fixed fragments and generated placeholders are joined; values are bound.
			if _, err := tx.ExecContext(ctx, step.head+where+step.tail+` ON CONFLICT(key) DO NOTHING`, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

type skippedResetCandidate struct {
	id          int64
	uid         string
	issueUID    string
	typ         string
	payload     jsontext.Value
	keptByReset bool
}

type skippedResetState struct {
	projectID       int64
	issueProjects   map[string]int64
	movedIssues     map[string]bool
	otherOrigin     map[string]bool
	unsentCreations map[string]bool
	currentLabels   map[string]map[string]bool
	currentLinks    map[FoldLinkKey]bool
}

func normalizeResetLinkKey(from, to, typ string) FoldLinkKey {
	if typ == "related" && from > to {
		from, to = to, from
	}
	return FoldLinkKey{FromUID: from, ToUID: to, Type: typ}
}

// shouldKeepSkippedEvent decides at reset time whether one skipped event in the
// resetting project should survive the reset. Events for issues currently owned
// by another project are left alone here (the destination's own reset clears
// them when it replaces that issue's projection). Events whose keep decision
// was already saved by an earlier reset survive if their issue has not arrived
// yet during a follow-up reset mid-download.
func shouldKeepSkippedEvent(ev skippedResetCandidate, state skippedResetState) bool {
	if ev.issueUID == "" {
		return false
	}
	ownerProject, exists := state.issueProjects[ev.issueUID]
	if exists && ownerProject != state.projectID {
		return true
	}
	if !exists {
		return ev.keptByReset
	}
	if state.movedIssues[ev.issueUID] {
		return false
	}
	if state.unsentCreations[ev.issueUID] {
		return true
	}
	switch ev.typ {
	case "issue.commented", "issue.comment_edited":
		return true
	case "issue.labeled":
		label, _ := StringValue(PayloadMap(ev.payload)["label"])
		return label != "" && state.currentLabels[ev.issueUID][label]
	case "issue.linked":
		payload := PayloadMap(ev.payload)
		from, fromOK := StringValue(payload["from_uid"])
		to, toOK := StringValue(payload["to_uid"])
		typ, typOK := StringValue(payload["type"])
		if !fromOK || !toOK || !typOK {
			return false
		}
		if state.currentLinks[normalizeResetLinkKey(from, to, typ)] {
			return true
		}
		if ev.keptByReset {
			peer := to
			if peer == ev.issueUID {
				peer = from
			}
			_, peerExists := state.issueProjects[peer]
			return !peerExists
		}
		return false
	case "issue.links_changed":
		return skippedLinksChangedStillLive(ev.issueUID, ev.payload, state.currentLinks, ev.keptByReset, state.issueProjects)
	default:
		return false
	}
}

func skippedLinksChangedStillLive(issueUID string, raw jsontext.Value, currentLinks map[FoldLinkKey]bool, keptByReset bool, issueProjects map[string]int64) bool {
	payload := PayloadMap(raw)
	for _, removedKey := range []string{"parent_removed_uid", "blocks_removed_uids", "blocked_by_removed_uids", "related_removed_uids"} {
		if v, ok := payload[removedKey]; ok && len(v) > 0 && string(v) != "null" && string(v) != "[]" && string(v) != `""` {
			return false
		}
	}
	linkStillLive := func(from, to, typ, peer string) bool {
		if currentLinks[normalizeResetLinkKey(from, to, typ)] {
			return true
		}
		if keptByReset {
			_, peerExists := issueProjects[peer]
			return !peerExists
		}
		return false
	}
	added := 0
	if parent, ok := StringValue(payload["parent_set_uid"]); ok && parent != "" {
		added++
		if !linkStillLive(issueUID, parent, "parent", parent) {
			return false
		}
	}
	for _, spec := range []struct {
		key     string
		typ     string
		reverse bool
	}{
		{key: "blocks_added_uids", typ: "blocks"},
		{key: "blocked_by_added_uids", typ: "blocks", reverse: true},
		{key: "related_added_uids", typ: "related"},
	} {
		for _, peer := range stringSlice(payload[spec.key]) {
			added++
			from, to := issueUID, peer
			if spec.reverse {
				from, to = peer, issueUID
			}
			if !linkStillLive(from, to, spec.typ, peer) {
				return false
			}
		}
	}
	return added > 0
}

func collectSkippedCandidateIssueUIDs(c skippedResetCandidate, dst map[string]struct{}) {
	if c.issueUID != "" {
		dst[c.issueUID] = struct{}{}
	}
	switch c.typ {
	case "issue.linked":
		payload := PayloadMap(c.payload)
		if from, ok := StringValue(payload["from_uid"]); ok && from != "" {
			dst[from] = struct{}{}
		}
		if to, ok := StringValue(payload["to_uid"]); ok && to != "" {
			dst[to] = struct{}{}
		}
	case "issue.links_changed":
		payload := PayloadMap(c.payload)
		if parent, ok := StringValue(payload["parent_set_uid"]); ok && parent != "" {
			dst[parent] = struct{}{}
		}
		for _, key := range []string{"blocks_added_uids", "blocked_by_added_uids", "related_added_uids"} {
			for _, peer := range stringSlice(payload[key]) {
				if peer != "" {
					dst[peer] = struct{}{}
				}
			}
		}
	}
}

// pruneSkippedEventsForReset deletes skipped events in projectID that must not
// survive a hub purge reset, evaluating against the live pre-reset projection
// (issues, issue_labels, links) before clearFederatedProjection removes them.
// For surviving skipped events owned by projectID, it saves the keep decision
// (federationDispositionSkippedKept) so a second reset while the baseline is
// still downloading preserves them even when local-only tasks or earlier pages
// make the project's projection non-empty.
func pruneSkippedEventsForReset(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	prefix := FederationAcknowledgedEventPrefix + projectUID + "."
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.uid, COALESCE(e.issue_uid,''), e.type, e.payload, m.value
 FROM meta m
 JOIN events e ON +e.project_id=$1 AND e.uid=substr(m.key,length($2)+1)
 WHERE m.key>=$2 AND m.key<$3 AND m.value IN ($4,$5)`,
		projectID, prefix, FederationAcknowledgedEventPrefix+projectUID+"z",
		string(FederationDispositionSkipped), string(federationDispositionSkippedKept))
	if err != nil {
		return err
	}
	var candidates []skippedResetCandidate
	issueUIDSet := map[string]struct{}{}
	for rows.Next() {
		var c skippedResetCandidate
		var payload, val string
		if err := rows.Scan(&c.id, &c.uid, &c.issueUID, &c.typ, &payload, &val); err != nil {
			_ = rows.Close()
			return err
		}
		c.payload = jsontext.Value(payload)
		c.keptByReset = val == string(federationDispositionSkippedKept)
		candidates = append(candidates, c)
		collectSkippedCandidateIssueUIDs(c, issueUIDSet)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(candidates) == 0 {
		return err
	}

	state, err := loadSkippedResetState(ctx, tx, projectID, issueUIDSet, candidates)
	if err != nil {
		return err
	}
	for _, ev := range candidates {
		if shouldKeepSkippedEvent(ev, state) {
			if !ev.keptByReset && state.issueProjects[ev.issueUID] == projectID {
				if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2 AND value=$3`,
					string(federationDispositionSkippedKept), prefix+ev.uid, string(FederationDispositionSkipped)); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id=$1`, ev.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 AND value IN ($2,$3)`,
			prefix+ev.uid, string(FederationDispositionSkipped), string(federationDispositionSkippedKept)); err != nil {
			return err
		}
	}
	return nil
}

func loadSkippedResetState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issueUIDSet map[string]struct{},
	candidates []skippedResetCandidate,
) (skippedResetState, error) {
	state := skippedResetState{
		projectID:       projectID,
		issueProjects:   map[string]int64{},
		movedIssues:     map[string]bool{},
		otherOrigin:     map[string]bool{},
		unsentCreations: map[string]bool{},
		currentLabels:   map[string]map[string]bool{},
		currentLinks:    map[FoldLinkKey]bool{},
	}
	if len(issueUIDSet) == 0 {
		return state, nil
	}
	uids := make([]string, 0, len(issueUIDSet))
	for uid := range issueUIDSet {
		uids = append(uids, uid)
	}
	const chunkSize = 500
	for start := 0; start < len(uids); start += chunkSize {
		chunk := uids[start:min(start+chunkSize, len(uids))]
		if err := loadSkippedResetStateChunk(ctx, tx, projectID, chunk, &state); err != nil {
			return state, err
		}
	}
	for _, ev := range candidates {
		if ev.typ == "issue.created" && ev.issueUID != "" &&
			state.issueProjects[ev.issueUID] == projectID &&
			!state.movedIssues[ev.issueUID] &&
			!state.otherOrigin[ev.issueUID] {
			state.unsentCreations[ev.issueUID] = true
		}
	}
	return state, nil
}

func loadSkippedResetStateChunk(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	chunk []string,
	state *skippedResetState,
) error {
	placeholders := func(offset int) (string, []any) {
		p := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, uid := range chunk {
			p[i] = fmt.Sprintf("$%d", i+offset)
			args[i] = uid
		}
		return strings.Join(p, ","), args
	}

	in1, args1 := placeholders(1)
	//nolint:gosec // G202: only generated placeholders are joined; values are bound.
	rows, err := tx.QueryContext(ctx, `SELECT uid, project_id FROM issues WHERE uid IN (`+in1+`)`, args1...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid string
		var pid int64
		if err := rows.Scan(&uid, &pid); err != nil {
			_ = rows.Close()
			return err
		}
		state.issueProjects[uid] = pid
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	in2, uidArgs2 := placeholders(2)
	argsMoved := append([]any{projectID}, uidArgs2...)
	//nolint:gosec // G202: only generated placeholders are joined; values are bound.
	rows, err = tx.QueryContext(ctx, `SELECT DISTINCT issue_uid FROM events WHERE issue_uid IN (`+in2+`) AND (type='issue.moved' OR project_id<>$1)`, argsMoved...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return err
		}
		state.movedIssues[uid] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	// Compare against each task's creation origin (matching
	// federationUnsentCreationSQL) so full restores with --new-instance keep
	// skipped local creations.
	//nolint:gosec // G202: only generated placeholders are joined; values are bound.
	rows, err = tx.QueryContext(ctx, `SELECT DISTINCT e.issue_uid
 FROM events e
 JOIN events c ON c.issue_uid=e.issue_uid AND c.type='issue.created' AND c.project_id=$1
 WHERE e.issue_uid IN (`+in2+`) AND e.origin_instance_uid<>c.origin_instance_uid`, argsMoved...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return err
		}
		state.otherOrigin[uid] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	//nolint:gosec // G202: only generated placeholders are joined; values are bound.
	rows, err = tx.QueryContext(ctx, `SELECT i.uid, il.label FROM issue_labels il JOIN issues i ON i.id=il.issue_id WHERE i.uid IN (`+in1+`)`, args1...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid, label string
		if err := rows.Scan(&uid, &label); err != nil {
			_ = rows.Close()
			return err
		}
		if state.currentLabels[uid] == nil {
			state.currentLabels[uid] = map[string]bool{}
		}
		state.currentLabels[uid][label] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	//nolint:gosec // G202: only generated placeholders are joined; values are bound.
	rows, err = tx.QueryContext(ctx, `SELECT from_issue_uid, to_issue_uid, type FROM links WHERE from_issue_uid IN (`+in1+`) OR to_issue_uid IN (`+in1+`)`, args1...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var from, to, typ string
		if err := rows.Scan(&from, &to, &typ); err != nil {
			_ = rows.Close()
			return err
		}
		state.currentLinks[normalizeResetLinkKey(from, to, typ)] = true
	}
	return errors.Join(rows.Err(), rows.Close())
}

// clearDroppedSkippedCommentGuards removes FederationSkippedCommentPrefix for
// issues owned by projectID when the reset discarded all of their unshared
// comment history. Issues moved to another project keep their guard until that
// destination project resets.
func clearDroppedSkippedCommentGuards(ctx context.Context, tx *sql.Tx, projectID int64) error {
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	_, err := tx.ExecContext(ctx, `DELETE FROM meta
 WHERE key IN (
   SELECT $1 || i.uid
     FROM issues i
    WHERE i.project_id=$2
      AND NOT EXISTS (
        SELECT 1 FROM events e
         WHERE e.issue_uid=i.uid
           AND e.type IN ('issue.commented','issue.comment_edited','issue.created','issue.snapshot','`+RepeatedImportEventType+`')
           AND `+federationUnsharedDispositionSQL("e")+`
      )
 )`, FederationSkippedCommentPrefix, projectID)
	return err
}
