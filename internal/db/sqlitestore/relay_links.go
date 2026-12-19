package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
)

func validateRelayLinkEndpointsInProject(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	event db.RemoteEvent,
) error {
	if !db.FederationEventAffectsLinks(event.Type) || event.Type == "issue.unlinked" {
		return nil
	}
	payload := db.PayloadMap(event.Payload)
	if event.Type == "issue.links_changed" {
		event.RelatedIssueUID = nil
		for _, key := range []string{"parent_removed_uid", "blocks_removed_uids", "blocked_by_removed_uids", "related_removed_uids"} {
			delete(payload, key)
		}
	}
	primaryUID := db.EventIssueUID(event.IssueUID)
	refs, err := payloadReferencedIssueUIDs(event, payload)
	if err != nil {
		return err
	}
	for _, issueUID := range refs {
		if issueUID == "" || issueUID == primaryUID {
			continue
		}
		var endpointProjectID int64
		var archived bool
		err := tx.QueryRowContext(ctx, `SELECT i.project_id, p.deleted_at IS NOT NULL FROM issues i JOIN projects p ON p.id=i.project_id WHERE i.uid=?`, issueUID).Scan(&endpointProjectID, &archived)
		if err == sql.ErrNoRows {
			continue // Same-project peers may arrive later in the relay stream.
		}
		if err != nil {
			return fmt.Errorf("resolve relay link endpoint %s: %w", issueUID, err)
		}
		if endpointProjectID == projectID {
			continue
		}
		allowed, err := relayCrossProjectEndpointAllowed(ctx, tx, projectID, endpointProjectID, archived, event)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: relay link endpoint %s belongs to another project", db.ErrFederationIngestValidation, issueUID)
		}
	}
	return nil
}

// relayCrossProjectEndpointAllowed accepts a link endpoint in another project
// only for a root-authored event: an archived endpoint project is skipped, and
// a live one must share the event project's relay audience.
func relayCrossProjectEndpointAllowed(
	ctx context.Context,
	tx *sql.Tx,
	projectID, endpointProjectID int64,
	archived bool,
	event db.RemoteEvent,
) (bool, error) {
	pin, err := rootPinTx(ctx, tx, event.ProjectUID, "")
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if event.OriginInstanceUID != pin.AuthorityUID {
		return false, nil
	}
	if archived {
		return true, nil
	}
	return relaySharedProjectsTx(ctx, tx, projectID, endpointProjectID, false)
}

// filterRelayCrossProjectLinkEvents keeps deferred relay link additions from
// resolving against issues in another local project during a later group
// materialization. Only the crossing additions are removed; a composite
// event keeps its same-project effects and root-authored removals.
func filterRelayCrossProjectLinkEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	events []db.FoldEvent,
) ([]db.FoldEvent, db.RelayLinkOrigins, error) {
	if len(projectIDs) == 0 {
		return events, db.RelayLinkOrigins{}, nil
	}
	classifier, err := db.LoadRelayLinkOrigins(ctx, tx, projectIDs, events, false)
	if err != nil {
		return nil, classifier, err
	}
	if !slices.ContainsFunc(events, classifier.RelaySourced) {
		return events, classifier, nil
	}
	issueProjects, err := relayLinkEndpointProjects(ctx, tx, events)
	if err != nil {
		return nil, classifier, err
	}
	filtered, err := filterRelayLinkEvents(ctx, tx, events, classifier, issueProjects)
	return filtered, classifier, err
}

func filterRelayLinkEvents(ctx context.Context, tx *sql.Tx, events []db.FoldEvent, classifier db.RelayLinkOrigins, issueProjects map[string]string) ([]db.FoldEvent, error) {
	filtered := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		if !classifier.RelaySourced(event) {
			filtered = append(filtered, event)
			continue
		}
		pin, err := rootPinTx(ctx, tx, event.ProjectUID, "")
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
		rootOrigin := err == nil && pin.AuthorityUID == event.OriginInstanceUID
		var lookupErr error
		shared := map[string]bool{}
		crosses := func(uid string) bool {
			if lookupErr != nil {
				return true
			}
			peer := issueProjects[uid]
			if peer == "" || peer == event.ProjectUID {
				return false
			}
			if !rootOrigin {
				return true
			}
			allowed, ok := shared[peer]
			if !ok {
				allowed, lookupErr = relayFoldPeerAllowed(ctx, tx, event.ProjectUID, peer)
				shared[peer] = allowed
			}
			return !allowed
		}
		stripped, keep, err := db.StripCrossProjectLinkAdditions(event, crosses)
		if err != nil {
			return nil, err
		}
		if lookupErr != nil {
			return nil, lookupErr
		}
		if keep {
			filtered = append(filtered, stripped)
		}
	}
	return filtered, nil
}

// relayFoldPeerAllowed applies the admission rule of
// relayCrossProjectEndpointAllowed to a root-authored link at fold time: a link
// with an archived endpoint project keeps its row, which readers hide until the
// project is restored, and two live projects must share the relay audience.
func relayFoldPeerAllowed(ctx context.Context, tx *sql.Tx, sourceUID, peerUID string) (bool, error) {
	var sourceID, peerID int64
	var archived bool
	err := tx.QueryRowContext(ctx, `SELECT s.id, p.id, s.deleted_at IS NOT NULL OR p.deleted_at IS NOT NULL FROM projects s, projects p WHERE s.uid=? AND p.uid=?`, sourceUID, peerUID).Scan(&sourceID, &peerID, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || archived {
		return archived, err
	}
	return relaySharedProjectsTx(ctx, tx, sourceID, peerID, false)
}

// relayLinkEndpointProjects resolves only issue UIDs referenced by this fold.
func relayLinkEndpointProjects(ctx context.Context, tx *sql.Tx, events []db.FoldEvent) (map[string]string, error) {
	refs := map[string]struct{}{}
	for _, event := range events {
		if event.IssueUID != "" {
			refs[event.IssueUID] = struct{}{}
		}
		var related *string
		if event.RelatedIssueUID != "" {
			related = &event.RelatedIssueUID
		}
		remote := db.RemoteEvent{EventUID: event.UID, Type: event.Type, RelatedIssueUID: related, Payload: event.Payload}
		peers, err := payloadReferencedIssueUIDs(remote, db.PayloadMap(event.Payload))
		if err != nil {
			return nil, err
		}
		for _, peer := range peers {
			if peer != "" {
				refs[peer] = struct{}{}
			}
		}
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string, len(ids))
	rows, err := tx.QueryContext(ctx, `SELECT i.uid,p.uid FROM issues i JOIN projects p ON p.id=i.project_id WHERE i.uid IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issue, project string
		if err := rows.Scan(&issue, &project); err != nil {
			return nil, err
		}
		owners[issue] = project
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return owners, nil
}
