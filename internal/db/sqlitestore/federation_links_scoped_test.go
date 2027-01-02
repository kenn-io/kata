package sqlitestore

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	katauid "go.kenn.io/kata/internal/uid"
	"modernc.org/sqlite"
)

func TestEventLinkRefsTriggersAndUpgrade77To78(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade78.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)

	p, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	a, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "A", Author: "tester"})
	require.NoError(t, err)
	b, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "B", Author: "tester"})
	require.NoError(t, err)
	c, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "C", Author: "tester"})
	require.NoError(t, err)

	linkEv, _, err := d.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: a.ID, FromUID: a.UID, FromShortID: a.ShortID, ToUID: b.UID, ToShortID: b.ShortID, Actor: "tester"})
	require.NoError(t, err)
	_ = linkEv

	// Insert malformed links:{} creation, linkless creation, linked snapshot, and linked move.
	insertRaw := func(issueUID, typ, payload string) int64 {
		t.Helper()
		uid, err := katauid.New()
		require.NoError(t, err)
		res, err := d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,?,?,?,100,0,?)`, uid, d.InstanceUID(), p.ID, p.Name, issueUID, typ, "tester", payload, strings.Repeat("a", 64))
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		return id
	}
	malformedID := insertRaw(c.UID, "issue.created", `{"uid":"`+c.UID+`","links":{}}`)
	linklessID := insertRaw(c.UID, "issue.created", `{"uid":"`+c.UID+`","links":[]}`)
	snapID := insertRaw(a.UID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"links":[{"type":"parent","to_issue_uid":%q}]}`, a.UID, c.UID))
	movedID := insertRaw(b.UID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"snapshot":{"links":[{"type":"related","to_issue_uid":%q}]}}`, b.UID, c.UID))
	movedEmptyID := insertRaw(b.UID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"snapshot":{"links":[]}}`, b.UID))
	changedID := insertRaw(a.UID, "issue.links_changed", fmt.Sprintf(`{"blocks_added_uids":[%q,123,null,{}]}`, c.UID))

	refsFor := func(store *Store, eventID int64) []string {
		t.Helper()
		rows, err := store.QueryContext(ctx, `SELECT issue_uid FROM event_link_refs WHERE event_id=? ORDER BY issue_uid`, eventID)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var out []string
		for rows.Next() {
			var u string
			require.NoError(t, rows.Scan(&u))
			out = append(out, u)
		}
		require.NoError(t, rows.Err())
		return out
	}

	require.Empty(t, refsFor(d, malformedID))
	require.Empty(t, refsFor(d, linklessID))
	require.Empty(t, refsFor(d, movedEmptyID))
	wantSnap := []string{a.UID, c.UID}
	slices.Sort(wantSnap)
	require.Equal(t, wantSnap, refsFor(d, snapID))
	wantMoved := []string{b.UID, c.UID}
	slices.Sort(wantMoved)
	require.Equal(t, wantMoved, refsFor(d, movedID))
	require.Equal(t, wantSnap, refsFor(d, changedID))

	// Update-to-linkless must remove stale rows; DELETE must clean up rows.
	_, err = d.ExecContext(ctx, `UPDATE events SET payload='{"links":[]}' WHERE id=?`, snapID)
	require.NoError(t, err)
	require.Empty(t, refsFor(d, snapID))
	_, err = d.ExecContext(ctx, `UPDATE events SET payload=? WHERE id=?`, fmt.Sprintf(`{"uid":%q,"links":[{"type":"parent","to_issue_uid":%q}]}`, a.UID, c.UID), snapID)
	require.NoError(t, err)
	require.Equal(t, wantSnap, refsFor(d, snapID))
	_, err = d.ExecContext(ctx, `DELETE FROM events WHERE id=?`, changedID)
	require.NoError(t, err)
	require.Empty(t, refsFor(d, changedID))

	// Rewind to schema 77 and verify in-place upgrade backfills identical rows.
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_project_created; DROP INDEX idx_events_project_type_id; DROP TABLE federation_reset_import_mappings; ALTER TABLE federation_bindings DROP COLUMN replay_generation; DROP TRIGGER events_ai_link_refs; DROP TRIGGER events_au_link_refs; DROP TRIGGER events_ad_link_refs; DROP TABLE event_link_refs; DROP INDEX idx_events_project_events; UPDATE meta SET value='77' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.NoError(t, UpgradeInPlace(ctx, path))
	upgraded, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	ver, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), ver)
	require.Empty(t, refsFor(upgraded, malformedID))
	require.Empty(t, refsFor(upgraded, linklessID))
	require.Empty(t, refsFor(upgraded, movedEmptyID))
	require.Equal(t, wantSnap, refsFor(upgraded, snapID))
	require.Equal(t, wantMoved, refsFor(upgraded, movedID))
	// Verify schema 77->78 backfill scans the events table only once.
	var backfillPlan []string
	for _, step := range inPlaceUpgrades {
		if step.From == 77 && step.To == 78 {
			for _, stmt := range step.Statements {
				rows, err := upgraded.QueryContext(ctx, `EXPLAIN QUERY PLAN `+stmt)
				require.NoError(t, err)
				for rows.Next() {
					var id, parent, notused int
					var detail string
					require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
					backfillPlan = append(backfillPlan, detail)
				}
				require.NoError(t, rows.Err())
				_ = rows.Close()
			}
		}
	}
	eventScans := 0
	for _, line := range backfillPlan {
		if strings.HasPrefix(strings.TrimSpace(line), "SCAN events") {
			eventScans++
		}
	}
	require.LessOrEqual(t, eventScans, 1, "77->78 backfill should scan events at most once, plan:\n%s", strings.Join(backfillPlan, "\n"))
}

func TestScopedFederationQueryPlansBeforeAndAfterAnalyze(t *testing.T) {
	ctx := t.Context()
	d, p, issue := incrementalTestStore(t)
	other, err := d.CreateProject(ctx, "peer-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, other.ID, "tester")
	require.NoError(t, err)
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "peer", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromUID: issue.UID, FromShortID: issue.ShortID, ToUID: peer.UID, ToShortID: peer.ShortID, Actor: "tester"})
	require.NoError(t, err)
	seedFederationBenchmarkHistory(t, d, p, 500)

	explain := func(query string, args ...any) string {
		t.Helper()
		rows, err := d.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			lines = append(lines, detail)
		}
		require.NoError(t, rows.Err())
		return strings.Join(lines, "\n")
	}

	groupIDs := []int64{p.ID, other.ID}
	twoUIDs := []string{issue.UID, peer.UID}
	eightUIDs := make([]string, 8)
	eightUIDs[0], eightUIDs[1] = issue.UID, peer.UID
	for i := 2; i < 8; i++ {
		eightUIDs[i] = fmt.Sprintf("01Z%023d", i)
	}

	assertNoTableScan := func(t *testing.T, plan string, aliases ...string) {
		t.Helper()
		for line := range strings.SplitSeq(plan, "\n") {
			trimmed := strings.TrimSpace(line)
			for _, alias := range aliases {
				require.False(t, trimmed == "SCAN "+alias || strings.HasPrefix(trimmed, "SCAN "+alias+" "),
					"unexpected full scan of %s in plan:\n%s", alias, plan)
			}
		}
	}

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := d.ExecContext(ctx, `ANALYZE`)
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			q, args := federationScopedLinkEventsByUIDsQuery(groupIDs, twoUIDs)
			plan := explain(q, args...)
			require.Contains(t, plan, "SEARCH r USING PRIMARY KEY", "plan:\n%s", plan)
			assertNoTableScan(t, plan, "e", "events", "issues", "i", "r")

			q, args = federationScopedLinkBaselineEventsQuery(groupIDs, twoUIDs)
			plan = explain(q, args...)
			require.Contains(t, plan, "SEARCH e USING INDEX idx_events_issue_uid", "plan:\n%s", plan)
			assertNoTableScan(t, plan, "e", "events", "issues", "i")

			q, args = federationGroupAuthorRewriteEventsQuery(groupIDs)
			plan = explain(q, args...)
			require.Contains(t, plan, "SEARCH e USING INDEX idx_events_project_events", "plan:\n%s", plan)

			q, args = federationFoldEventsQuery(p.ID, nil, twoUIDs)
			plan = explain(q, args...)
			require.Contains(t, plan, "SEARCH e USING INDEX idx_events_project_events", "plan:\n%s", plan)
			require.NotContains(t, plan, "SEARCH e USING INDEX idx_events_project ", "plan:\n%s", plan)

			q, args = relayRootMissingBaselineQuery(p.ID, []string{issue.UID}, []string{issue.UID})
			plan = explain(q, args...)
			require.Contains(t, plan, "SEARCH r USING PRIMARY KEY", "plan:\n%s", plan)
			require.Contains(t, plan, "SEARCH l USING INDEX idx_links_to_uid", "plan:\n%s", plan)
			require.Contains(t, plan, "SEARCH l USING INDEX idx_links_from_uid", "plan:\n%s", plan)
			require.Contains(t, plan, "SEARCH r2 USING COVERING INDEX idx_event_link_refs_event", "plan:\n%s", plan)
			assertNoTableScan(t, plan, "links", "l", "event_link_refs", "r", "r2", "events", "e", "issues", "i")

			// Verify unanalyzed small/medium UID scopes seek issues.uid and events.issue_uid, never project-wide scans.
			for _, scope := range [][]string{twoUIDs, eightUIDs} {
				enc := encodeFederationUIDArray(scope)
				plan = explain(`WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
SELECT i.uid FROM scope s CROSS JOIN issues i ON i.uid = s.uid WHERE i.project_id = ?`, enc, p.ID)
				require.Contains(t, plan, "SEARCH i USING", "plan:\n%s", plan)
				require.NotContains(t, plan, "idx_issues_project", "plan:\n%s", plan)

				plan = explain(`WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?))
SELECT e.issue_uid FROM scope s CROSS JOIN events e ON e.issue_uid = s.uid WHERE e.project_id = ? AND e.type IN ('issue.created','issue.snapshot','issue.moved')`, enc, p.ID)
				require.Contains(t, plan, "SEARCH e USING INDEX idx_events_issue_uid", "plan:\n%s", plan)
			}
		})
	}
}

func TestScopedLinkReplayMatchesFullRebuildEdgeCases(t *testing.T) {
	ctx := t.Context()

	t.Run("linkless first move suppresses second move snapshot links", func(t *testing.T) {
		d, hub, _ := incrementalTestStore(t)
		outside, err := d.CreateProject(ctx, "source-project")
		require.NoError(t, err)
		target, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.ID, Title: "target", Author: "tester"})
		require.NoError(t, err)
		movedUID, err := katauid.New()
		require.NoError(t, err)
		short, err := shortid.Derive(movedUID, 8)
		require.NoError(t, err)
		origin, err := katauid.New()
		require.NoError(t, err)

		// First move has a linkless snapshot; second move carries a blocks link.
		// Full FoldEvents seeds ONLY the first move snapshot (no links).
		move1Payload := fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":{"uid":%q,"short_id":%q,"title":"m1","author":"tester","status":"open","links":[]}}`,
			movedUID, outside.UID, hub.UID, short, short, movedUID, short)
		move2Payload := fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":{"uid":%q,"short_id":%q,"title":"m2","author":"tester","status":"open","links":[{"type":"blocks","to_issue_uid":%q,"author":"tester"}]}}`,
			movedUID, hub.UID, hub.UID, short, short, movedUID, short, target.UID)
		for i, payload := range []string{move1Payload, move2Payload} {
			evUID, err := katauid.New()
			require.NoError(t, err)
			_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.moved','tester',?,?,0,?)`, evUID, origin, hub.ID, hub.Name, movedUID, payload, int64(9_000_000_000_100+i), strings.Repeat("a", 64))
			require.NoError(t, err)
		}
		ref := cloneIncrementalStore(t, d)
		// Materialize scoped to target (touching movedUID via event_link_refs of move2) vs full rebuild.
		ev := incrementalRemoteEvent(t, hub, target.UID, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"touch"}`, target.UID), 9_000_000_000_200)
		// Also materialize movedUID directly via MaterializeFederatedEvents.
		var move2UID string
		require.NoError(t, d.QueryRowContext(ctx, `SELECT uid FROM events WHERE issue_uid=? AND type='issue.moved' ORDER BY hlc_physical_ms DESC LIMIT 1`, movedUID).Scan(&move2UID))
		require.NoError(t, d.MaterializeFederatedEvents(ctx, hub.ID, []string{move2UID}))
		require.NoError(t, ref.MaterializeFederatedProject(ctx, hub.ID))
		_ = ev

		require.Equal(t, federationProjectionRows(t, ref, hub.ID), federationProjectionRows(t, d, hub.ID))
		links, err := d.LinksByIssue(ctx, target.ID)
		require.NoError(t, err)
		require.Empty(t, links, "linkless first move snapshot must suppress later move snapshot links")
	})

	t.Run("deleted superseded snapshot restores displaced child parent", func(t *testing.T) {
		d, project, qIssue := incrementalTestStore(t)
		cIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "child", Author: "tester"})
		require.NoError(t, err)
		pIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "parent", Author: "tester"})
		require.NoError(t, err)
		// Establish C -> Q at HLC 100.
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		// Add a spoke-owned adoption snapshot of P at a higher HLC carrying incoming C -> P.
		snapUID, err := katauid.New()
		require.NoError(t, err)
		snapPayload := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"parent","author":"tester","status":"open","links":[{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"tester"}]}`,
			pIssue.UID, pIssue.ShortID, cIssue.UID)
		_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.snapshot','tester',?,9000000005000,0,?)`,
			snapUID, d.InstanceUID(), project.ID, project.Name, pIssue.UID, snapPayload, strings.Repeat("b", 64))
		require.NoError(t, err)
		require.NoError(t, d.MaterializeFederatedProject(ctx, project.ID))
		parentBefore, err := d.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err)
		require.Equal(t, pIssue.UID, parentBefore.ToIssueUID)

		// Push acknowledgement deletes P's superseded snapshot; scoped apply must restore C -> Q.
		require.NoError(t, d.AcknowledgeFederationPush(ctx, project.ID, 1, []string{snapUID}))
		parentAfter, err := d.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err)
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("out of order parent tombstone never resurrects older parent", func(t *testing.T) {
		d, project, child := incrementalTestStore(t)
		p1, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P1", Author: "tester"})
		require.NoError(t, err)
		p2, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P2", Author: "tester"})
		require.NoError(t, err)
		ref := cloneIncrementalStore(t, d)

		// Deliver P2 link@200, P2 unlink@300, then late P1 link@100.
		for i, ev := range []db.RemoteEvent{
			incrementalRemoteEvent(t, project, child.UID, "issue.linked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, p2.UID), 9_000_000_000_200),
			incrementalRemoteEvent(t, project, child.UID, "issue.unlinked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, child.UID, child.UID, p2.UID, child.UID, p2.UID), 9_000_000_000_300),
			incrementalRemoteEvent(t, project, child.UID, "issue.linked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, p1.UID), 9_000_000_000_100),
		} {
			params := db.FederationIngestParams{
				ProjectID: project.ID, SpokeInstanceUID: ev.OriginInstanceUID,
				Events: []db.FederationIngestEvent{{SourceEventID: int64(i + 1), Event: ev}},
			}
			assertIncrementalBatch(t, d, ref, params)
		}
		_, err = d.ParentOf(ctx, child.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("sqlite pre-insert relay filter blocks forbidden deferred cross-project link", func(t *testing.T) {
		d, projA, issueA := incrementalTestStore(t)
		projB, err := d.CreateProject(ctx, "project-b")
		require.NoError(t, err)
		_, err = d.EnableProjectFederation(ctx, projB.ID, "tester")
		require.NoError(t, err)

		// Configure projA as a relay spoke receiving foreign-origin events.
		public, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		rootUID := "00000000000000000000000002"
		otherOrigin := "00000000000000000000000009"
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: projA.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 1, HubProjectUID: projA.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: projB.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 2, HubProjectUID: projB.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
		require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: projA.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		_, err = d.SetRelayBindingConfig(ctx, projA.ID, db.RelayBindingConfig{
			ProtocolVersion: 1, BindingUID: projA.UID, AuthorityUID: rootUID, UpstreamInstanceUID: rootUID,
			HubPath: []string{rootUID, d.InstanceUID()}, LocalActor: "tester", ResetEpoch: 1,
		})
		require.NoError(t, err)

		// Store a deferred non-root relay link in projA pointing to not-yet-created issueB in projB.
		issueBUID, err := katauid.New()
		require.NoError(t, err)
		shortB, err := shortid.Derive(issueBUID, 6)
		require.NoError(t, err)
		linkEvUID, err := katauid.New()
		require.NoError(t, err)
		_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.linked','tester',?,9000000000100,0,?)`,
			linkEvUID, otherOrigin, projA.ID, projA.Name, issueA.UID,
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, issueA.UID, issueA.UID, issueBUID),
			strings.Repeat("c", 64))
		require.NoError(t, err)

		// Now issueB arrives in projB via pulled materialization (using pre-insert foldLinksScoped overlay).
		createEv := incrementalRemoteEvent(t, projB, issueBUID, "issue.created",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"B","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, issueBUID, shortB),
			9_000_000_000_200)
		_, err = d.InsertRemoteEvent(ctx, projB.ID, createEv)
		require.NoError(t, err)
		require.NoError(t, d.MaterializeFederatedEvents(ctx, projB.ID, []string{createEv.EventUID}))

		links, err := d.LinksByIssue(ctx, issueA.ID)
		require.NoError(t, err)
		require.Empty(t, links, "non-root relay link must not materialize across projects when peer arrives")
	})

	t.Run("parent cycle across persisted ancestors is rejected", func(t *testing.T) {
		d, project, a := incrementalTestStore(t)
		b, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "B", Author: "tester"})
		require.NoError(t, err)
		c, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		// a -> b -> c
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: a.ID, FromUID: a.UID, FromShortID: a.ShortID, ToUID: b.UID, ToShortID: b.ShortID, Actor: "tester"})
		require.NoError(t, err)
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: b.ID, ToIssueID: c.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: b.ID, FromUID: b.UID, FromShortID: b.ShortID, ToUID: c.UID, ToShortID: c.ShortID, Actor: "tester"})
		require.NoError(t, err)

		// Push c -> a; must reject with ErrParentCycle.
		cycleEv := incrementalRemoteEvent(t, project, c.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, c.UID, c.UID, a.UID),
			9_000_000_000_500)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: cycleEv.OriginInstanceUID,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: cycleEv}},
		})
		require.ErrorIs(t, err, db.ErrParentCycle)
	})

	t.Run("compacted relay root preserves unrelated child parent on peer unlink", func(t *testing.T) {
		d, project, qIssue := incrementalTestStore(t)
		cIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		// Simulate history compaction removing C's creation/link events while retaining current rows.
		_, err = d.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND issue_uid=?`, project.ID, cIssue.UID)
		require.NoError(t, err)

		// Create P after compaction so P has a retained creation baseline.
		pIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
		require.NoError(t, err)

		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		//nolint:gosec // Deterministic test fixture token.
		parentTok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "relay-compaction-parent-tok", Actor: "tester", AdminActor: "admin"})
		require.NoError(t, err)
		peer, err := katauid.New()
		require.NoError(t, err)
		//nolint:gosec // Deterministic test fixture token.
		grant, err := d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "relay-compaction-peer-tok"})
		require.NoError(t, err)

		unlinkEv := incrementalRemoteEvent(t, project, pIssue.UID, "issue.unlinked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
			9_000_000_000_500)
		unlinkEv.OriginInstanceUID = peer
		hash, err := db.EventContentHash(db.EventHashInput{
			UID: unlinkEv.EventUID, OriginInstanceUID: unlinkEv.OriginInstanceUID,
			ProjectUID: unlinkEv.ProjectUID, ProjectName: unlinkEv.ProjectName,
			IssueUID: unlinkEv.IssueUID, Type: unlinkEv.Type, Actor: unlinkEv.Actor,
			Payload: unlinkEv.Payload, HLCPhysicalMS: unlinkEv.HLCPhysicalMS,
			CreatedAt: unlinkEv.CreatedAt.Format(sqliteTimeFormat),
		})
		require.NoError(t, err)
		unlinkEv.ContentHash = hash

		body, err := db.EncodeRelaySourceEvent(unlinkEv)
		require.NoError(t, err)
		env, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: d.InstanceUID(),
			SenderInstanceUID: peer, ReceiverInstanceUID: d.InstanceUID(),
			Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
			Stream: db.RelayStreamEvent, Path: []string{peer},
			SourceUID: unlinkEv.EventUID, SourceHash: unlinkEv.ContentHash, Body: body,
		})
		require.NoError(t, err)

		writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: d.InstanceUID(), PrivateKey: private}, "tester")
		_, err = d.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
		})
		require.NoError(t, err)

		parentAfter, err := d.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err, "compacted child's existing parent C -> Q must be preserved")
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("compacted relay root preserves unrelated child parent on soft delete", func(t *testing.T) {
		d, project, qIssue := incrementalTestStore(t)
		cIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		// Compact C's history while retaining its current issue and C -> Q parent link.
		_, err = d.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND issue_uid=?`, project.ID, cIssue.UID)
		require.NoError(t, err)

		pIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
		require.NoError(t, err)
		// Retain a historical link event on P referencing C -> P (already unlinked) so FullScope(P) discovers C.
		refEv := incrementalRemoteEvent(t, project, pIssue.UID, "issue.unlinked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
			100)
		_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES(?,?,?,?,?,'issue.unlinked','tester',?,100,0,?,?)`,
			refEv.EventUID, refEv.OriginInstanceUID, project.ID, project.Name, pIssue.UID,
			string(refEv.Payload), refEv.CreatedAt.Format(sqliteTimeFormat), refEv.ContentHash)
		require.NoError(t, err)

		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		//nolint:gosec // Deterministic test fixture token.
		parentTok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "relay-softdel-parent-tok", Actor: "tester", AdminActor: "admin"})
		require.NoError(t, err)
		peer, err := katauid.New()
		require.NoError(t, err)
		//nolint:gosec // Deterministic test fixture token.
		grant, err := d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "relay-softdel-peer-tok"})
		require.NoError(t, err)

		softDelEv := incrementalRemoteEvent(t, project, pIssue.UID, "issue.soft_deleted",
			fmt.Sprintf(`{"issue_uid":%q,"deleted_at":"2026-05-23T12:00:00.000Z"}`, pIssue.UID),
			9_000_000_000_600)
		softDelEv.OriginInstanceUID = peer
		hash, err := db.EventContentHash(db.EventHashInput{
			UID: softDelEv.EventUID, OriginInstanceUID: softDelEv.OriginInstanceUID,
			ProjectUID: softDelEv.ProjectUID, ProjectName: softDelEv.ProjectName,
			IssueUID: softDelEv.IssueUID, Type: softDelEv.Type, Actor: softDelEv.Actor,
			Payload: softDelEv.Payload, HLCPhysicalMS: softDelEv.HLCPhysicalMS,
			CreatedAt: softDelEv.CreatedAt.Format(sqliteTimeFormat),
		})
		require.NoError(t, err)
		softDelEv.ContentHash = hash

		body, err := db.EncodeRelaySourceEvent(softDelEv)
		require.NoError(t, err)
		env, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: d.InstanceUID(),
			SenderInstanceUID: peer, ReceiverInstanceUID: d.InstanceUID(),
			Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
			Stream: db.RelayStreamEvent, Path: []string{peer},
			SourceUID: softDelEv.EventUID, SourceHash: softDelEv.ContentHash, Body: body,
		})
		require.NoError(t, err)

		writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: d.InstanceUID(), PrivateKey: private}, "tester")
		_, err = d.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
		})
		require.NoError(t, err)

		parentAfter, err := d.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err, "compacted child's existing parent C -> Q must be preserved on peer soft_deleted")
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("compacted relay root preserves child parent when only parent Q lost baseline", func(t *testing.T) {
		for _, mode := range []string{"unlink", "soft_deleted"} {
			t.Run(mode, func(t *testing.T) {
				d, project, qIssue := incrementalTestStore(t)
				cIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
				require.NoError(t, err)
				_, _, err = d.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
				require.NoError(t, err)
				pIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
				require.NoError(t, err)

				// Remove Q's baseline and the C -> Q link event while C and P retain their issue.created baselines.
				_, err = d.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND issue_uid=?`, project.ID, qIssue.UID)
				require.NoError(t, err)
				_, err = d.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND issue_uid=? AND type='issue.linked'`, project.ID, cIssue.UID)
				require.NoError(t, err)

				public, private, err := ed25519.GenerateKey(nil)
				require.NoError(t, err)
				require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				//nolint:gosec // Deterministic test fixture token.
				parentTok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "relay-qcompact-parent-" + mode, Actor: "tester", AdminActor: "admin"})
				require.NoError(t, err)
				peer, err := katauid.New()
				require.NoError(t, err)
				//nolint:gosec // Deterministic test fixture token.
				grant, err := d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "relay-qcompact-peer-" + mode})
				require.NoError(t, err)

				var incoming db.RemoteEvent
				if mode == "unlink" {
					incoming = incrementalRemoteEvent(t, project, pIssue.UID, "issue.unlinked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
						9_000_000_000_700)
				} else {
					refEv := incrementalRemoteEvent(t, project, pIssue.UID, "issue.unlinked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
						100)
					_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES(?,?,?,?,?,'issue.unlinked','tester',?,100,0,?,?)`,
						refEv.EventUID, refEv.OriginInstanceUID, project.ID, project.Name, pIssue.UID,
						string(refEv.Payload), refEv.CreatedAt.Format(sqliteTimeFormat), refEv.ContentHash)
					require.NoError(t, err)
					incoming = incrementalRemoteEvent(t, project, pIssue.UID, "issue.soft_deleted",
						fmt.Sprintf(`{"issue_uid":%q,"deleted_at":"2026-05-23T12:00:00.000Z"}`, pIssue.UID),
						9_000_000_000_700)
				}
				incoming.OriginInstanceUID = peer
				incoming = rehashRemoteEvent(t, incoming)
				body, err := db.EncodeRelaySourceEvent(incoming)
				require.NoError(t, err)
				env, err := db.SealRelayEnvelope(db.RelayEnvelope{
					Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
					ProjectUID: project.UID, AuthorityUID: d.InstanceUID(),
					SenderInstanceUID: peer, ReceiverInstanceUID: d.InstanceUID(),
					Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
					Stream: db.RelayStreamEvent, Path: []string{peer},
					SourceUID: incoming.EventUID, SourceHash: incoming.ContentHash, Body: body,
				})
				require.NoError(t, err)

				writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: d.InstanceUID(), PrivateKey: private}, "tester")
				_, err = d.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
					Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
				})
				require.NoError(t, err)

				parentAfter, err := d.ParentOf(ctx, cIssue.ID)
				require.NoError(t, err, "C -> Q must be preserved when Q lost baseline while C and P retained theirs")
				require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
			})
		}
	})

	t.Run("move and parent rotation in one pull page avoids false cycle", func(t *testing.T) {
		d, src, xIssue := incrementalTestStore(t)
		dest, err := d.CreateProject(ctx, "dest-project")
		require.NoError(t, err)
		_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
		require.NoError(t, err)
		for _, proj := range []db.Project{src, dest} {
			_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
			})
			require.NoError(t, err)
		}
		zIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Z", Author: "tester"})
		require.NoError(t, err)
		yIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Y", Author: "tester"})
		require.NoError(t, err)
		// Initial chain: X -> Z -> Y
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: xIssue.ID, ToIssueID: zIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: xIssue.ID, FromUID: xIssue.UID, FromShortID: xIssue.ShortID, ToUID: zIssue.UID, ToShortID: zIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: zIssue.ID, ToIssueID: yIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: zIssue.ID, FromUID: zIssue.UID, FromShortID: zIssue.ShortID, ToUID: yIssue.UID, ToShortID: yIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		wUID, err := katauid.New()
		require.NoError(t, err)
		wShort, err := shortid.Derive(wUID, shortid.MinLength)
		require.NoError(t, err)

		// One pull page on src: unlink X -> Z, link Y -> X, move Y -> dest,
		// and create/link/move brand-new issue W -> dest.
		unlinkXZ := incrementalRemoteEvent(t, src, xIssue.UID, "issue.unlinked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, xIssue.UID, xIssue.UID, zIssue.UID, xIssue.UID, zIssue.UID),
			9_000_000_000_100)
		linkYX := incrementalRemoteEvent(t, src, yIssue.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, yIssue.UID, yIssue.UID, xIssue.UID),
			9_000_000_000_101)
		moveY := incrementalRemoteEvent(t, dest, yIssue.UID, "issue.moved",
			fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"Y-moved","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}}`,
				yIssue.UID, src.UID, yIssue.ShortID, dest.UID, yIssue.ShortID, yIssue.UID, yIssue.ShortID),
			9_000_000_000_102)
		createW := incrementalRemoteEvent(t, src, wUID, "issue.created",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"W","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:30:00.000Z","links":[]}`, wUID, wShort),
			9_000_000_000_103)
		linkWX := incrementalRemoteEvent(t, src, wUID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, wUID, wUID, xIssue.UID),
			9_000_000_000_104)
		moveW := incrementalRemoteEvent(t, dest, wUID, "issue.moved",
			fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:05:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"W","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:30:00.000Z"}}`,
				wUID, src.UID, wShort, dest.UID, wShort, wUID, wShort),
			9_000_000_000_105)
		_, err = d.InsertRemoteEvents(ctx, src.ID, []db.RemoteEvent{unlinkXZ, linkYX, moveY, createW, linkWX, moveW})
		require.NoError(t, err)

		full := cloneIncrementalStore(t, d)
		pulled := []string{unlinkXZ.EventUID, linkYX.EventUID, moveY.EventUID, createW.EventUID, linkWX.EventUID, moveW.EventUID}
		require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, pulled), src.ID, pulled))
		require.NoError(t, full.MaterializeFederatedProject(db.WithFederationPulledEventUIDs(ctx, pulled), src.ID))

		movedY, err := d.IssueByUID(ctx, yIssue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, dest.ID, movedY.ProjectID)
		yParent, err := d.ParentOf(ctx, movedY.ID)
		require.NoError(t, err)
		require.Equal(t, xIssue.UID, yParent.ToIssueUID)
		zParent, err := d.ParentOf(ctx, zIssue.ID)
		require.NoError(t, err)
		require.Equal(t, yIssue.UID, zParent.ToIssueUID)
		_, err = d.ParentOf(ctx, xIssue.ID)
		require.ErrorIs(t, err, db.ErrNotFound)

		movedW, err := d.IssueByUID(ctx, wUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, dest.ID, movedW.ProjectID)
		require.Equal(t, int64(1), movedW.Revision, "newly created linked destination issue must start at revision 1")

		for _, uid := range []string{xIssue.UID, zIssue.UID, yIssue.UID, wUID} {
			got, err := d.IssueByUID(ctx, uid, db.IncludeDeletedYes)
			require.NoError(t, err)
			want, err := full.IssueByUID(ctx, uid, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, want.Revision, got.Revision, "revision mismatch for %s", uid)
		}
	})

	t.Run("mixed-project destination page reversing parent before move avoids false cycle", func(t *testing.T) {
		for _, withOtherMove := range []bool{false, true} {
			name := "plain"
			if withOtherMove {
				name = "with_other_move"
			}
			t.Run(name, func(t *testing.T) {
				d, src, aIssue := incrementalTestStore(t)
				dest, err := d.CreateProject(ctx, "mix-dest-"+name)
				require.NoError(t, err)
				_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
				require.NoError(t, err)
				for _, proj := range []db.Project{src, dest} {
					_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
						HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
					})
					require.NoError(t, err)
				}
				bIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "B", Author: "tester"})
				require.NoError(t, err)
				_, _, err = d.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: aIssue.ID, ToIssueID: bIssue.ID, Type: "parent", Author: "tester"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: aIssue.ID, FromUID: aIssue.UID, FromShortID: aIssue.ShortID, ToUID: bIssue.UID, ToShortID: bIssue.ShortID, Actor: "tester"})
				require.NoError(t, err)

				// Foreign-project envelope stored under src before A's move arrives,
				// paired with dest's parent reversal in the same pulled page.
				unlinkAB := incrementalRemoteEvent(t, src, aIssue.UID, "issue.unlinked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, aIssue.UID, aIssue.UID, bIssue.UID, aIssue.UID, bIssue.UID),
					9_000_000_000_200)
				linkBA := incrementalRemoteEvent(t, dest, bIssue.UID, "issue.linked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, bIssue.UID, bIssue.UID, aIssue.UID),
					9_000_000_000_201)
				_, err = d.InsertRemoteEvents(ctx, src.ID, []db.RemoteEvent{unlinkAB})
				require.NoError(t, err)
				destBatch := []db.RemoteEvent{linkBA}
				pulled := []string{unlinkAB.EventUID, linkBA.EventUID}
				if withOtherMove {
					mIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "M", Author: "tester"})
					require.NoError(t, err)
					moveM := incrementalRemoteEvent(t, src, mIssue.UID, "issue.moved",
						fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"M","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}}`,
							mIssue.UID, dest.UID, mIssue.ShortID, src.UID, mIssue.ShortID, mIssue.UID, mIssue.ShortID),
						9_000_000_000_202)
					destBatch = append(destBatch, moveM)
					pulled = append(pulled, moveM.EventUID)
				}
				_, err = d.InsertRemoteEvents(ctx, dest.ID, destBatch)
				require.NoError(t, err)

				require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, pulled), dest.ID, pulled))

				bParent, err := d.ParentOf(ctx, bIssue.ID)
				require.NoError(t, err)
				require.Equal(t, aIssue.UID, bParent.ToIssueUID)
				_, err = d.ParentOf(ctx, aIssue.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
			})
		}
	})

	t.Run("acknowledge superseded child snapshot excludes popular parent siblings and restores incoming parent", func(t *testing.T) {
		measureAckPages := func(t *testing.T, siblingCount int) int {
			t.Helper()
			d, p, popularParent := incrementalTestStore(t)
			_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "tester",
			})
			require.NoError(t, err)
			child, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "child", Author: "tester"})
			require.NoError(t, err)

			tx, err := d.BeginTx(ctx, nil)
			require.NoError(t, err)
			for i := range siblingCount {
				uid := fmt.Sprintf("01S%023d", i+1)
				evUID := fmt.Sprintf("01T%023d", i+1)
				short := strings.ToLower(uid[18:])
				res, err := tx.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,author) VALUES(?,?,?,?,?)`, uid, short, p.ID, "sib", "tester")
				require.NoError(t, err)
				sibID, err := res.LastInsertId()
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.created','tester',?,?,0,?)`, evUID, d.InstanceUID(), p.ID, p.Name, uid,
					fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"sib","author":"tester","status":"open","links":[]}`, uid, short), int64(1000+i), strings.Repeat("a", 64))
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, `INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author) VALUES(?,?,?,?,'parent','tester')`,
					sibID, popularParent.ID, uid, popularParent.UID)
				require.NoError(t, err)
				lEvUID := fmt.Sprintf("01U%023d", i+1)
				_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.linked','tester',?,?,0,?)`, lEvUID, d.InstanceUID(), p.ID, p.Name, uid,
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, uid, uid, popularParent.UID), int64(50000+i), strings.Repeat("b", 64))
				require.NoError(t, err)
			}
			require.NoError(t, tx.Commit())

			snapChild := incrementalRemoteEvent(t, p, child.UID, "issue.snapshot",
				fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"child-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z","links":[{"type":"parent","to_issue_uid":%q}]}`, child.UID, child.ShortID, popularParent.UID),
				9_000_000_000_200)
			snapChild.OriginInstanceUID = d.InstanceUID()
			snapChild = rehashRemoteEvent(t, snapChild)
			_, err = d.InsertRemoteEvent(ctx, p.ID, snapChild)
			require.NoError(t, err)
			require.NoError(t, d.MaterializeFederatedEvents(ctx, p.ID, []string{snapChild.EventUID}))

			d.SetMaxOpenConns(1)
			pages := func(reset bool) int {
				conn, err := d.Conn(ctx)
				require.NoError(t, err)
				defer func() { require.NoError(t, conn.Close()) }()
				total := 0
				require.NoError(t, conn.Raw(func(raw any) error {
					for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
						n, _, err := raw.(*queuedConn).inner.(sqlite.DBStatus).Status(op, reset)
						if err != nil {
							return err
						}
						total += n
					}
					return nil
				}))
				return total
			}

			pages(true)
			require.NoError(t, d.AcknowledgeFederationPush(ctx, p.ID, 1, []string{snapChild.EventUID}))
			return pages(false)
		}

		smallPages := measureAckPages(t, 20)
		largePages := measureAckPages(t, 300)
		t.Logf("ack superseded child snapshot pages: small(20 siblings)=%d large(300 siblings)=%d", smallPages, largePages)
		require.LessOrEqual(t, largePages, smallPages+150, "acknowledging child snapshot must not replay unrelated siblings of popular parent")

		// Verify incoming parent child restoration when deleting a parent's superseded snapshot.
		d, p, popularParent := incrementalTestStore(t)
		_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
		oldParent, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "old-parent", Author: "tester"})
		require.NoError(t, err)
		incomingChild, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "incoming-child", Author: "tester"})
		require.NoError(t, err)
		_, _, err = d.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: incomingChild.ID, ToIssueID: oldParent.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: incomingChild.ID, FromUID: incomingChild.UID, FromShortID: incomingChild.ShortID, ToUID: oldParent.UID, ToShortID: oldParent.ShortID, Actor: "tester"})
		require.NoError(t, err)

		snapParent := incrementalRemoteEvent(t, p, popularParent.UID, "issue.snapshot",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"popular-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z","links":[{"type":"parent","to_issue_uid":%q,"incoming":true}]}`, popularParent.UID, popularParent.ShortID, incomingChild.UID),
			9_000_000_000_300)
		snapParent.OriginInstanceUID = d.InstanceUID()
		snapParent = rehashRemoteEvent(t, snapParent)
		_, err = d.InsertRemoteEvent(ctx, p.ID, snapParent)
		require.NoError(t, err)
		require.NoError(t, d.MaterializeFederatedEvents(ctx, p.ID, []string{snapParent.EventUID}))
		displaced, err := d.ParentOf(ctx, incomingChild.ID)
		require.NoError(t, err)
		require.Equal(t, popularParent.UID, displaced.ToIssueUID)

		require.NoError(t, d.AcknowledgeFederationPush(ctx, p.ID, 2, []string{snapParent.EventUID}))
		restored, err := d.ParentOf(ctx, incomingChild.ID)
		require.NoError(t, err)
		require.Equal(t, oldParent.UID, restored.ToIssueUID, "deleting parent snapshot with incoming parent must restore child's earlier parent")
	})

	t.Run("editing previously moved popular parent alongside unrelated link change skips child replay", func(t *testing.T) {
		measureSettledMovePages := func(t *testing.T, childCount int) int {
			t.Helper()
			d, src, popularParent := incrementalTestStore(t)
			dest, err := d.CreateProject(ctx, "settled-move-dest")
			require.NoError(t, err)
			_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
			require.NoError(t, err)
			for _, proj := range []db.Project{src, dest} {
				_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
					HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
				})
				require.NoError(t, err)
			}
			moveEv := incrementalRemoteEvent(t, dest, popularParent.UID, "issue.moved",
				fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T11:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"popular","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}}`,
					popularParent.UID, src.UID, popularParent.ShortID, dest.UID, popularParent.ShortID, popularParent.UID, popularParent.ShortID),
				9_000_000_000_100)
			_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{moveEv})
			require.NoError(t, err)
			require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, []string{moveEv.EventUID}), dest.ID, []string{moveEv.EventUID}))

			movedParent, err := d.IssueByUID(ctx, popularParent.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, dest.ID, movedParent.ProjectID)

			tx, err := d.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			for i := range childCount {
				uid := fmt.Sprintf("01C%023d", i+1)
				shortID := strings.ToLower(uid[18:])
				res, err := tx.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,body,status,author,metadata,created_at,updated_at) VALUES(?,?,?,?,'','open','tester','{}','2026-05-23T10:00:00.000Z','2026-05-23T10:00:00.000Z')`,
					uid, shortID, dest.ID, fmt.Sprintf("child-%d", i))
				require.NoError(t, err)
				childID, err := res.LastInsertId()
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, `INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author,created_at) VALUES(?,?,?,?,'parent','tester','2026-05-23T10:00:00.000Z')`,
					childID, movedParent.ID, uid, movedParent.UID)
				require.NoError(t, err)
				evUID := fmt.Sprintf("01D%023d", i+1)
				_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash) VALUES(?,?,?,?,?,?,'issue.linked','tester',?,?,0,'2026-05-23T10:00:00.000Z',?)`,
					evUID, d.InstanceUID(), dest.ID, dest.Name, childID, uid,
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, uid, uid, movedParent.UID), int64(50000+i), strings.Repeat("c", 64))
				require.NoError(t, err)
			}
			require.NoError(t, tx.Commit())

			xIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "X", Author: "tester"})
			require.NoError(t, err)
			yIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "Y", Author: "tester"})
			require.NoError(t, err)
			otherIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "M", Author: "tester"})
			require.NoError(t, err)

			editParent := incrementalRemoteEvent(t, dest, movedParent.UID, "issue.updated",
				fmt.Sprintf(`{"uid":%q,"title":"popular-edited","updated_at":"2026-05-23T12:00:00.000Z"}`, movedParent.UID),
				9_000_000_000_200)
			linkXY := incrementalRemoteEvent(t, dest, xIssue.UID, "issue.linked",
				fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, xIssue.UID, xIssue.UID, yIssue.UID),
				9_000_000_000_201)
			// Include an unrelated move so SQLite enters materializeFederatedProjectScopedTx.
			moveOther := incrementalRemoteEvent(t, src, otherIssue.UID, "issue.moved",
				fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:01:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"M","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:30:00.000Z"}}`,
					otherIssue.UID, dest.UID, otherIssue.ShortID, src.UID, otherIssue.ShortID, otherIssue.UID, otherIssue.ShortID),
				9_000_000_000_202)
			_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{editParent, linkXY, moveOther})
			require.NoError(t, err)

			d.SetMaxOpenConns(1)
			pages := func(reset bool) int {
				conn, err := d.Conn(ctx)
				require.NoError(t, err)
				defer func() { require.NoError(t, conn.Close()) }()
				total := 0
				require.NoError(t, conn.Raw(func(raw any) error {
					for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
						n, _, err := raw.(*queuedConn).inner.(sqlite.DBStatus).Status(op, reset)
						if err != nil {
							return err
						}
						total += n
					}
					return nil
				}))
				return total
			}

			pulled := []string{editParent.EventUID, linkXY.EventUID, moveOther.EventUID}
			pages(true)
			require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, pulled), dest.ID, pulled))
			used := pages(false)

			updatedParent, err := d.IssueByUID(ctx, movedParent.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, "popular-edited", updatedParent.Title)
			links, err := d.LinksByIssue(ctx, xIssue.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)
			require.Equal(t, yIssue.UID, links[0].ToIssueUID)
			movedOther, err := d.IssueByUID(ctx, otherIssue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, src.ID, movedOther.ProjectID)
			return used
		}

		smallPages := measureSettledMovePages(t, 20)
		largePages := measureSettledMovePages(t, 300)
		t.Logf("settled move parent edit + link pages: small(20 children)=%d large(300 children)=%d", smallPages, largePages)
		require.LessOrEqual(t, largePages, smallPages+150, "editing a previously moved parent alongside an unrelated link change must not replay every child's parent history")
	})
}

func TestScopedLinkEventFetchPrefersLinkSubject(t *testing.T) {
	ctx := t.Context()
	const existingBlocked = 15

	for _, mode := range []string{"links_changed_with_new_task", "linked_existing_task"} {
		t.Run(mode, func(t *testing.T) {
			d, p, busyBlocker := incrementalTestStore(t)
			for i := range existingBlocked {
				blocked, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: p.ID,
					Title:     fmt.Sprintf("blocked-%d", i),
					Author:    "tester",
				})
				require.NoError(t, err)
				_, _, err = d.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: busyBlocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "tester"},
					db.LinkEventParams{
						EventType: "issue.linked", EventIssueID: busyBlocker.ID,
						FromUID: busyBlocker.UID, FromShortID: busyBlocker.ShortID,
						ToUID: blocked.UID, ToShortID: blocked.ShortID, Actor: "tester",
					})
				require.NoError(t, err)
			}

			editBlocker := incrementalRemoteEvent(t, p, busyBlocker.UID, "issue.updated",
				fmt.Sprintf(`{"uid":%q,"title":"blocker-edited","updated_at":"2026-05-23T12:00:00.000Z"}`, busyBlocker.UID),
				9_000_000_000_100)

			var (
				taskUID string
				batch   []db.RemoteEvent
			)
			if mode == "links_changed_with_new_task" {
				var err error
				taskUID, err = katauid.New()
				require.NoError(t, err)
				taskShort, err := shortid.Derive(taskUID, shortid.MinLength)
				require.NoError(t, err)
				createTask := incrementalRemoteEvent(t, p, taskUID, "issue.created",
					fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"new-task","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, taskUID, taskShort),
					9_000_000_000_101)
				linkTask := incrementalRemoteEvent(t, p, taskUID, "issue.links_changed",
					fmt.Sprintf(`{"blocked_by_added_uids":[%q]}`, busyBlocker.UID),
					9_000_000_000_102)
				batch = []db.RemoteEvent{editBlocker, createTask, linkTask}
			} else {
				existingTask, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: p.ID, Title: "existing-task", Author: "tester",
				})
				require.NoError(t, err)
				taskUID = existingTask.UID
				linkTask := incrementalRemoteEvent(t, p, taskUID, "issue.linked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, taskUID, busyBlocker.UID, taskUID),
					9_000_000_000_101)
				batch = []db.RemoteEvent{editBlocker, linkTask}
			}

			_, err := d.InsertRemoteEvents(ctx, p.ID, batch)
			require.NoError(t, err)
			ref := cloneIncrementalStore(t, d)

			pulled := make([]string, len(batch))
			for i, ev := range batch {
				pulled[i] = ev.EventUID
			}

			var (
				fetchedEvents int
				queriedUIDs   []string
			)
			obsCtx := context.WithValue(
				db.WithFederationPulledEventUIDs(ctx, pulled),
				scopedLinkEventFetchObserverKey{},
				func(uids []string, fetched int) {
					queriedUIDs = append(queriedUIDs, uids...)
					fetchedEvents += fetched
				},
			)
			require.NoError(t, d.MaterializeFederatedEvents(obsCtx, p.ID, pulled))
			require.NoError(t, ref.MaterializeFederatedProject(db.WithFederationPulledEventUIDs(ctx, pulled), p.ID))

			require.Equal(t, 1, fetchedEvents, "editing busy blocker alongside one blocked task must fetch only the task's link event")
			require.Equal(t, []string{taskUID}, queriedUIDs)
			require.Equal(t, federationProjectionRows(t, ref, p.ID), federationProjectionRows(t, d, p.ID))

			task, err := d.IssueByUID(ctx, taskUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			links, err := d.LinksByIssue(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)
			require.Equal(t, busyBlocker.UID, links[0].FromIssueUID)
			require.Equal(t, taskUID, links[0].ToIssueUID)
			require.Equal(t, "blocks", links[0].Type)
		})
	}
}

func TestScopedLinkApplyPageBudgetFlatWithGroupGrowth(t *testing.T) {
	ctx := t.Context()

	measure := func(t *testing.T, groupIssues, popularChildren int) (createPages, reparentPages, pullPages int) {
		t.Helper()
		d, p1, _ := incrementalTestStore(t)
		p2, err := d.CreateProject(ctx, "peer-group-project")
		require.NoError(t, err)
		_, err = d.EnableProjectFederation(ctx, p2.ID, "tester")
		require.NoError(t, err)

		popularParent, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "popular", Author: "tester"})
		require.NoError(t, err)
		child, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "child", Author: "tester"})
		require.NoError(t, err)

		// Seed unrelated issues + links across p1 and p2 plus children on popularParent.
		tx, err := d.BeginTx(ctx, nil)
		require.NoError(t, err)
		for i := range groupIssues {
			proj := p1
			if i%2 == 1 {
				proj = p2
			}
			uid := fmt.Sprintf("01G%023d", i+1)
			evUID := fmt.Sprintf("01E%023d", i+1)
			short := strings.ToLower(uid[18:])
			res, err := tx.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,author) VALUES(?,?,?,?,?)`, uid, short, proj.ID, "unrelated", "tester")
			require.NoError(t, err)
			issueID, err := res.LastInsertId()
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.created','tester',?,?,0,?)`, evUID, d.InstanceUID(), proj.ID, proj.Name, uid,
				fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"unrelated","author":"tester","status":"open","links":[]}`, uid, short), int64(1000+i), strings.Repeat("a", 64))
			require.NoError(t, err)
			if i < popularChildren {
				_, err = tx.ExecContext(ctx, `INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author) VALUES(?,?,?,?,'parent','tester')`,
					issueID, popularParent.ID, uid, popularParent.UID)
				require.NoError(t, err)
				lEvUID := fmt.Sprintf("01L%023d", i+1)
				_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.linked','tester',?,?,0,?)`, lEvUID, d.InstanceUID(), proj.ID, proj.Name, uid,
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, uid, uid, popularParent.UID), int64(50000+i), strings.Repeat("b", 64))
				require.NoError(t, err)
			}
		}
		require.NoError(t, tx.Commit())

		d.SetMaxOpenConns(1)
		pages := func(reset bool) int {
			conn, err := d.Conn(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			total := 0
			require.NoError(t, conn.Raw(func(raw any) error {
				for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
					n, _, err := raw.(*queuedConn).inner.(sqlite.DBStatus).Status(op, reset)
					if err != nil {
						return err
					}
					total += n
				}
				return nil
			}))
			return total
		}

		// 1. Hub ingest: linkless issue.created
		newUID, err := katauid.New()
		require.NoError(t, err)
		newShort, err := shortid.Derive(newUID, 6)
		require.NoError(t, err)
		createEv := incrementalRemoteEvent(t, p1, newUID, "issue.created",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"fresh","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, newUID, newShort),
			9_000_000_001_000)
		pages(true)
		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: p1.ID, SpokeInstanceUID: createEv.OriginInstanceUID,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: createEv}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Accepted)
		createPages = pages(false)

		// 2. Hub ingest: reparent child onto popularParent
		reparentEv := incrementalRemoteEvent(t, p1, child.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, popularParent.UID),
			9_000_000_002_000)
		pages(true)
		res, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: p1.ID, SpokeInstanceUID: reparentEv.OriginInstanceUID,
			Events: []db.FederationIngestEvent{{SourceEventID: 2, Event: reparentEv}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Accepted)
		reparentPages = pages(false)

		// 3. Direct spoke pull: InsertRemoteEvent + MaterializeFederatedEvents
		pullEv := incrementalRemoteEvent(t, p1, child.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, child.UID, child.UID, newUID),
			9_000_000_003_000)
		pages(true)
		_, err = d.InsertRemoteEvent(ctx, p1.ID, pullEv)
		require.NoError(t, err)
		require.NoError(t, d.MaterializeFederatedEvents(ctx, p1.ID, []string{pullEv.EventUID}))
		pullPages = pages(false)

		return createPages, reparentPages, pullPages
	}

	smallCreate, smallReparent, smallPull := measure(t, 100, 20)
	largeCreate, largeReparent, largePull := measure(t, 2_000, 400)
	t.Logf("small(100 issues, 20 popular children): create=%d reparent=%d pull=%d", smallCreate, smallReparent, smallPull)
	t.Logf("large(2000 issues, 400 popular children): create=%d reparent=%d pull=%d", largeCreate, largeReparent, largePull)

	require.LessOrEqual(t, largeCreate, smallCreate+150, "linkless create must stay flat as binding-group history grows")
	require.LessOrEqual(t, largeReparent, smallReparent+150, "reparenting onto a popular parent must stay flat as sibling count grows")
	require.LessOrEqual(t, largePull, smallPull+150, "spoke pull link change must stay flat as binding-group history grows")
}

// BenchmarkFederationScopedApplySQLite measures batch-scaled federation apply
// on SQLite across two binding-group sizes for both hub ingest and direct
// spoke pull, reporting time, allocations, and SQLite page fetches.
func BenchmarkFederationScopedApplySQLite(b *testing.B) {
	ctx := b.Context()
	for _, totalIssues := range []int{500, 10_000} {
		popularChildren := totalIssues / 10
		b.Run(fmt.Sprintf("group_issues=%d", totalIssues), func(b *testing.B) {
			d, p1, _ := incrementalTestStore(b)
			p2, err := d.CreateProject(ctx, "peer-group-project")
			require.NoError(b, err)
			_, err = d.EnableProjectFederation(ctx, p2.ID, "tester")
			require.NoError(b, err)

			popularParent, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "popular", Author: "tester"})
			require.NoError(b, err)
			child, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "child", Author: "tester"})
			require.NoError(b, err)
			altParent, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p2.ID, Title: "alt-parent", Author: "tester"})
			require.NoError(b, err)

			tx, err := d.BeginTx(ctx, nil)
			require.NoError(b, err)
			for i := range totalIssues {
				proj := p1
				if i%2 == 1 {
					proj = p2
				}
				uid := fmt.Sprintf("01B%023d", i+1)
				evUID := fmt.Sprintf("01F%023d", i+1)
				short := strings.ToLower(uid[18:])
				res, err := tx.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,author) VALUES(?,?,?,?,?)`, uid, short, proj.ID, "history issue", "tester")
				require.NoError(b, err)
				issueID, err := res.LastInsertId()
				require.NoError(b, err)
				_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.created','tester',?,?,0,?)`, evUID, d.InstanceUID(), proj.ID, proj.Name, uid,
					fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"history issue","author":"tester","status":"open","links":[]}`, uid, short), int64(1000+i), strings.Repeat("a", 64))
				require.NoError(b, err)
				if i < popularChildren {
					_, err = tx.ExecContext(ctx, `INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author) VALUES(?,?,?,?,'parent','tester')`,
						issueID, popularParent.ID, uid, popularParent.UID)
					require.NoError(b, err)
					lEvUID := fmt.Sprintf("01K%023d", i+1)
					_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,'issue.linked','tester',?,?,0,?)`, lEvUID, d.InstanceUID(), proj.ID, proj.Name, uid,
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, uid, uid, popularParent.UID), int64(100000+i), strings.Repeat("b", 64))
					require.NoError(b, err)
				}
			}
			require.NoError(b, tx.Commit())
			_, err = d.ExecContext(ctx, `ANALYZE`)
			require.NoError(b, err)
			d.SetMaxOpenConns(1)

			readPages := func(reset bool) int {
				conn, err := d.Conn(ctx)
				require.NoError(b, err)
				defer func() { require.NoError(b, conn.Close()) }()
				total := 0
				require.NoError(b, conn.Raw(func(raw any) error {
					for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
						n, _, err := raw.(*queuedConn).inner.(sqlite.DBStatus).Status(op, reset)
						if err != nil {
							return err
						}
						total += n
					}
					return nil
				}))
				return total
			}

			clock := int64(9_000_000_000_000)
			seq := int64(1)

			b.Run("hub_ingest_linkless_create", func(b *testing.B) {
				b.ReportAllocs()
				var totalPages int64
				for b.Loop() {
					b.StopTimer()
					uid, err := katauid.New()
					require.NoError(b, err)
					short, err := shortid.Derive(uid, 8)
					require.NoError(b, err)
					clock++
					seq++
					ev := incrementalRemoteEvent(b, p1, uid, "issue.created",
						fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"bench","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, uid, short), clock)
					readPages(true)
					b.StartTimer()
					res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p1.ID, SpokeInstanceUID: ev.OriginInstanceUID,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: ev}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					totalPages += int64(readPages(false))
					b.StartTimer()
				}
				b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
			})

			b.Run("hub_ingest_reparent_popular_parent", func(b *testing.B) {
				b.ReportAllocs()
				var totalPages int64
				toggle := false
				for b.Loop() {
					b.StopTimer()
					target := popularParent.UID
					if toggle {
						target = altParent.UID
					}
					toggle = !toggle
					clock++
					seq++
					ev := incrementalRemoteEvent(b, p1, child.UID, "issue.linked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, target), clock)
					readPages(true)
					b.StartTimer()
					res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p1.ID, SpokeInstanceUID: ev.OriginInstanceUID,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: ev}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					totalPages += int64(readPages(false))
					b.StartTimer()
				}
				b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
			})

			b.Run("spoke_pull_link_change", func(b *testing.B) {
				b.ReportAllocs()
				var totalPages int64
				toggle := false
				for b.Loop() {
					b.StopTimer()
					kind := "issue.linked"
					payload := fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, child.UID, child.UID, altParent.UID)
					if toggle {
						kind = "issue.unlinked"
						payload = fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"blocks"}`, child.UID, child.UID, altParent.UID, child.UID, altParent.UID)
					}
					toggle = !toggle
					clock++
					ev := incrementalRemoteEvent(b, p1, child.UID, kind, payload, clock)
					readPages(true)
					b.StartTimer()
					_, err := d.InsertRemoteEvent(ctx, p1.ID, ev)
					require.NoError(b, err)
					require.NoError(b, d.MaterializeFederatedEvents(ctx, p1.ID, []string{ev.EventUID}))
					b.StopTimer()
					totalPages += int64(readPages(false))
					b.StartTimer()
				}
				b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
			})
			b.Run("hub_ingest_deferred_peer_arrival", func(b *testing.B) {
				b.ReportAllocs()
				var totalPages int64
				for b.Loop() {
					b.StopTimer()
					uid, err := katauid.New()
					require.NoError(b, err)
					short, err := shortid.Derive(uid, 8)
					require.NoError(b, err)
					clock++
					linkEv := incrementalRemoteEvent(b, p1, child.UID, "issue.linked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, child.UID, child.UID, uid), clock)
					_, err = d.InsertRemoteEvent(ctx, p1.ID, linkEv)
					require.NoError(b, err)
					clock++
					seq++
					createEv := incrementalRemoteEvent(b, p2, uid, "issue.created",
						fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"deferred-peer","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, uid, short), clock)
					readPages(true)
					b.StartTimer()
					res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p2.ID, SpokeInstanceUID: createEv.OriginInstanceUID,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: createEv}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					totalPages += int64(readPages(false))
					b.StartTimer()
				}
				b.ReportMetric(float64(totalPages)/float64(b.N), "pages/op")
			})
		})
	}
}
