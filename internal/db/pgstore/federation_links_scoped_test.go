package pgstore_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/testenv/pgenv"
	katauid "go.kenn.io/kata/internal/uid"
)

func pgScopedRemoteEvent(t testing.TB, project db.Project, origin, issueUID, typ, payload string, hlc int64) db.RemoteEvent {
	t.Helper()
	uid, err := katauid.New()
	require.NoError(t, err)
	createdAt := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	ev := db.RemoteEvent{
		EventUID:          uid,
		OriginInstanceUID: origin,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		Type:              typ,
		Actor:             "tester",
		Payload:           jsontext.Value(payload),
		HLCPhysicalMS:     hlc,
		CreatedAt:         createdAt,
	}
	if issueUID != "" {
		ev.IssueUID = &issueUID
	}
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		Payload:           ev.Payload,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         createdAt.UTC().Format("2006-01-02T15:04:05.000Z"),
	})
	require.NoError(t, err)
	ev.ContentHash = hash
	return ev
}

func TestPGSchema77To78MigrationAndRuntimeRole(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	const schema = "federation_link_refs_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "upgrade-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	a, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "A", Author: "tester"})
	require.NoError(t, err)
	b, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "B", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: a.ID, FromUID: a.UID, FromShortID: a.ShortID, ToUID: b.UID, ToShortID: b.ShortID, Actor: "tester"})
	require.NoError(t, err)

	// Insert edge-case payloads on unrelated issue UIDs: malformed scalar links,
	// non-object array element, and linkless moved.
	for i, tc := range []struct {
		issueUID string
		typ      string
		payload  string
	}{
		{"01X00000000000000000000001", "issue.created", `{"uid":"01X00000000000000000000001","short_id":"000001","title":"bad1","body":"","author":"tester","status":"open","metadata":{},"links":"scalar"}`},
		{"01X00000000000000000000002", "issue.snapshot", `{"uid":"01X00000000000000000000002","short_id":"000002","title":"bad2","body":"","author":"tester","status":"open","metadata":{},"links":["scalar",123]}`},
		{"01X00000000000000000000003", "issue.moved", `{"issue_uid":"01X00000000000000000000003","from_project_uid":"01P00000000000000000000001","to_project_uid":"01P00000000000000000000002","snapshot":{"links":[]}}`},
	} {
		evUID, err := katauid.New()
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES($1,$2,$3,$4,$5,$6,'tester',$7,$8,0,$9)`,
			evUID, store.InstanceUID(), project.ID, project.Name, tc.issueUID, tc.typ, tc.payload, int64(500+i), strings.Repeat("a", 64))
		require.NoError(t, err)
	}
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "77")

	// Re-open with bootstrap to apply migration 77 -> 78.
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	ver, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), ver)

	// Verify partial GIN predicate skips linkless and scalar-links events while indexing the linked event
	// and tolerating malformed array elements without error.
	var linklessIndexed int
	require.NoError(t, upgraded.QueryRowContext(ctx, `
		SELECT count(*) FROM events
		WHERE type IN ('issue.created','issue.moved')
		  AND cardinality(kata_event_link_uids(type, issue_uid, payload)) > 0`).Scan(&linklessIndexed))
	require.Equal(t, 0, linklessIndexed, "linkless issue.created/moved and scalar links must not enter idx_events_link_uids")

	var linkedIndexed int
	require.NoError(t, upgraded.QueryRowContext(ctx, `
		SELECT count(*) FROM events
		WHERE type = 'issue.linked'
		  AND kata_event_link_uids(type, issue_uid, payload) && ARRAY[$1::text]`, b.UID).Scan(&linkedIndexed))
	require.Equal(t, 1, linkedIndexed, "linked event must be discoverable by peer UID via idx_events_link_uids")

	// Verify migrated indexes match a fresh schema.
	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "federation_link_refs_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	for _, idxName := range []string{"idx_events_link_uids", "idx_events_project_events"} {
		var migratedDef, freshDef string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT replace(indexdef,$1||'.','') FROM pg_indexes WHERE schemaname=$1 AND indexname=$2`, schema, idxName).Scan(&migratedDef))
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT replace(indexdef,$1||'.','') FROM pg_indexes WHERE schemaname=$1 AND indexname=$2`, "federation_link_refs_fresh", idxName).Scan(&freshDef))
		require.Equal(t, freshDef, migratedDef, "index %s must match fresh schema", idxName)
		if idxName == "idx_events_link_uids" {
			require.Contains(t, migratedDef, "fastupdate=off", "idx_events_link_uids must disable GIN fastupdate")
		}
	}

	// Verify a non-owner runtime role without an explicit GRANT on kata_event_link_uids can run scoped federation ingest.
	var schemaOwner string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_user`).Scan(&schemaOwner))
	runtimeRole := fmt.Sprintf("link_refs_runtime_%d_%d", os.Getpid(), time.Now().UnixNano()%100000)
	_, err = admin.ExecContext(ctx, fmt.Sprintf(`
		CREATE ROLE %[1]s LOGIN PASSWORD 'runtime-password';
		REVOKE CREATE ON SCHEMA %[2]s FROM PUBLIC;
		GRANT USAGE ON SCHEMA %[2]s TO %[1]s;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %[2]s TO %[1]s;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA %[2]s TO %[1]s;
		GRANT EXECUTE ON FUNCTION %[2]s.rewrite_project_uid_for_adoption(BIGINT, TEXT) TO %[1]s;
	`, runtimeRole, schema)) // #nosec G201 -- role and schema are fixed test identifiers.
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP OWNED BY %[1]s; DROP ROLE %[1]s`, runtimeRole)) // #nosec G201
		require.NoError(t, err)
	})
	runtimeStore, err := pgstore.OpenWithConfig(ctx, postgresDSNWithUser(t, dsn, runtimeRole, "runtime-password"), pgstore.Config{
		Schema:      schema,
		SchemaMode:  pgstore.SchemaModeValidate,
		SchemaOwner: schemaOwner,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runtimeStore.Close() })

	origin, err := katauid.New()
	require.NoError(t, err)
	ev := pgScopedRemoteEvent(t, project, origin, a.UID, "issue.unlinked",
		fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"blocks"}`, a.UID, a.UID, b.UID, a.UID, b.UID),
		9_000_000_000_500)
	res, err := runtimeStore.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures,
		Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Accepted)
	links, err := runtimeStore.LinksByIssue(ctx, a.ID)
	require.NoError(t, err)
	require.Empty(t, links)
}

func TestPGScopedFederationQueryPlansBeforeAndAfterAnalyze(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	p1, err := store.CreateProject(ctx, "plan-p1")
	require.NoError(t, err)
	p2, err := store.CreateProject(ctx, "plan-p2")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p1.ID, "tester")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p2.ID, "tester")
	require.NoError(t, err)

	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "target", Author: "tester"})
	require.NoError(t, err)
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p2.ID, Title: "peer", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: target.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: target.ID, FromUID: target.UID, FromShortID: target.ShortID, ToUID: peer.UID, ToShortID: peer.ShortID, Actor: "tester"})
	require.NoError(t, err)

	externalProj, err := store.CreateProject(ctx, "external-plan-project")
	require.NoError(t, err)
	extIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: externalProj.ID, Title: "ext", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: extIssue.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: extIssue.ID, FromUID: extIssue.UID, FromShortID: extIssue.ShortID, ToUID: peer.UID, ToShortID: peer.ShortID, Actor: "tester"})
	require.NoError(t, err)

	_, err = store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `
		INSERT INTO issues(uid,short_id,project_id,title,author)
		SELECT '01U'||lpad(x::text,23,'0'), lpad(x::text,6,'0'), $1, 'noise', 'tester'
		FROM generate_series(1, 400) AS g(x)`, p1.ID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `
		INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
		SELECT '01L'||lpad(x::text,23,'0'), $1, $2, $3, '01U'||lpad(x::text,23,'0'), 'issue.created', 'tester',
		       jsonb_build_object('uid','01U'||lpad(x::text,23,'0'),'short_id',lpad(x::text,6,'0'),'title','noise','body','','author','tester','status','open','metadata','{}'::jsonb,'links','[]'::jsonb)::text,
		       x, 0, repeat('a',64)
		FROM generate_series(1, 400) AS g(x)`, store.InstanceUID(), p1.ID, p1.Name)
	require.NoError(t, err)

	explainPlan := func(t *testing.T, query string, args ...any) (federationPagePlan, string) {
		t.Helper()
		var raw []byte
		require.NoError(t, store.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+query, args...).Scan(&raw))
		var plans []struct{ Plan federationPagePlan }
		require.NoError(t, json.Unmarshal(raw, &plans))
		return plans[0].Plan, string(raw)
	}

	groupIDs := []int64{p1.ID, p2.ID}
	uids := []string{target.UID, peer.UID}
	manyUIDs := make([]string, 1_000)
	manyUIDs[0], manyUIDs[1] = target.UID, peer.UID
	for i := 2; i < len(manyUIDs); i++ {
		manyUIDs[i] = fmt.Sprintf("01N%023d", i)
	}

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := store.ExecContext(ctx, `ANALYZE events; ANALYZE issues`)
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			for _, probe := range []struct {
				name string
				uids []string
			}{
				{"2-uids-with-external-candidate", uids},
				{"1000-uids-with-external-candidate", manyUIDs},
			} {
				q, args := pgstore.FederationScopedLinkEventsByUIDsQueryForTest(groupIDs, probe.uids)
				plan, raw := explainPlan(t, q, args...)
				require.False(t, plan.hasSeqScanOnEvents(), "%s must not Seq Scan events:\n%s", probe.name, raw)
				require.Contains(t, raw, "idx_events_link_uids", "%s must use idx_events_link_uids:\n%s", probe.name, raw)
			}

			q, args := pgstore.FederationScopedLinkBaselineEventsQueryForTest(groupIDs, uids)
			plan, raw := explainPlan(t, q, args...)
			require.False(t, plan.hasSeqScanOnEvents(), "scoped link baselines must not Seq Scan events:\n%s", raw)

			q, args = pgstore.FederationGroupAuthorRewriteEventsQueryForTest(groupIDs)
			plan, raw = explainPlan(t, q, args...)
			require.False(t, plan.hasSeqScanOnEvents(), "author rewrite lookup must not Seq Scan events:\n%s", raw)
			// Either the partial project.% index or the composite (project_id, type text_pattern_ops, id)
			// index satisfies project-scoped project.% lookups without scanning project history.
			require.True(t, strings.Contains(raw, "idx_events_project_events") || strings.Contains(raw, "idx_events_project_type_id"),
				"author rewrite lookup must use idx_events_project_events or idx_events_project_type_id:\n%s", raw)

			q, args = pgstore.FederationFoldEventsScopedQueryForTest(p1.ID, nil, uids)
			plan, raw = explainPlan(t, q, args...)
			require.False(t, plan.hasSeqScanOnEvents(), "scoped fold must not Seq Scan events:\n%s", raw)
			require.False(t, plan.hasExecutedSeqScan("issues"), "scoped fold must not Seq Scan issues:\n%s", raw)
			require.True(t, strings.Contains(raw, "idx_events_project_events") || strings.Contains(raw, "idx_events_project_type_id"),
				"scoped fold project.%% leg must use idx_events_project_events or idx_events_project_type_id:\n%s", raw)
			require.LessOrEqual(t, plan.visitedRelation("issues"), float64(10), "scoped fold must seek issues by UID:\n%s", raw)
			require.LessOrEqual(t, plan.visitedEvents(), float64(20), "scoped fold must seek events by UID:\n%s", raw)

			// Verify 100 EXISTING scoped UIDs before and after ANALYZE stay strictly
			// UID-driven (no full-table scan over the 400-row fixture) for both the
			// scoped issue fold and the scoped link baseline query.
			existing100UIDs := make([]string, 100)
			for i := range existing100UIDs {
				existing100UIDs[i] = fmt.Sprintf("01U%023d", i+1)
			}
			q, args = pgstore.FederationFoldEventsScopedQueryForTest(p1.ID, nil, existing100UIDs)
			plan, raw = explainPlan(t, q, args...)
			require.False(t, plan.hasSeqScanOnEvents(), "100-existing-UID scoped fold must not Seq Scan events:\n%s", raw)
			require.False(t, plan.hasExecutedSeqScan("issues"), "100-existing-UID scoped fold must not Seq Scan issues:\n%s", raw)
			require.LessOrEqual(t, plan.visitedRelation("issues"), float64(120), "100-existing-UID scoped fold must seek issues by UID:\n%s", raw)
			require.LessOrEqual(t, plan.visitedEvents(), float64(350), "100-existing-UID scoped fold must not scan full event history:\n%s", raw)

			q, args = pgstore.FederationScopedLinkBaselineEventsQueryForTest(groupIDs, existing100UIDs)
			plan, raw = explainPlan(t, q, args...)
			require.False(t, plan.hasSeqScanOnEvents(), "100-existing-UID baseline query must not Seq Scan events:\n%s", raw)
			require.False(t, plan.hasExecutedSeqScan("issues"), "100-existing-UID baseline query must not Seq Scan issues:\n%s", raw)
			require.LessOrEqual(t, plan.visitedRelation("issues"), float64(120), "100-existing-UID baseline query must seek issues by UID:\n%s", raw)
			require.LessOrEqual(t, plan.visitedEvents(), float64(350), "100-existing-UID baseline query must not scan full event history:\n%s", raw)
		})
	}

	// Simulate moves and relocations arriving AFTER ANALYZE so partial move/reset
	// indexes are populated while planner statistics still expect zero rows.
	// Both moved_uids and reloc_resets must seek idx_events_issue_uid_id rather
	// than scanning the partial indexes once per scoped UID.
	t.Run("post_analyze_moves_and_relocations", func(t *testing.T) {
		_, err := store.ExecContext(ctx, `
			INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
			SELECT '01M'||lpad(x::text,23,'0'), $1, $2, $3, '01U'||lpad((x+200)::text,23,'0'), 'issue.moved', 'tester',
			       jsonb_build_object('issue_uid','01U'||lpad((x+200)::text,23,'0'),'from_project_uid',$4::text,'to_project_uid',$5::text,'snapshot',jsonb_build_object('links','[]'::jsonb))::text,
			       5000 + x, 0, repeat('m',64)
			FROM generate_series(1, 50) AS g(x)`, store.InstanceUID(), p2.ID, p2.Name, p1.UID, p2.UID)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
			SELECT '01R'||lpad(x::text,23,'0'), $1, $2, $3, '01U'||lpad((x+250)::text,23,'0'), 'sync.reset_required', 'tester',
			       jsonb_build_object('move_event_uid','01L'||lpad((x+250)::text,23,'0'))::text,
			       6000 + x, 0, repeat('r',64)
			FROM generate_series(1, 50) AS g(x)`, store.InstanceUID(), p1.ID, p1.Name)
		require.NoError(t, err)

		existing100UIDs := make([]string, 100)
		for i := range existing100UIDs {
			existing100UIDs[i] = fmt.Sprintf("01U%023d", i+1)
		}
		// Give one scoped UID an external-project event so PostgreSQL actually
		// executes moved_uids and reloc_resets during the fold and baseline queries.
		_, err = store.ExecContext(ctx, `
			INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
			VALUES('01S00000000000000000000001', $1, $2, $3, $4, 'issue.snapshot', 'tester',
			       jsonb_build_object('uid',$4::text,'short_id','000001','title','ext','body','','author','tester','status','open','metadata','{}'::jsonb,'links','[]'::jsonb)::text,
			       7000, 0, repeat('s',64))`,
			store.InstanceUID(), externalProj.ID, externalProj.Name, existing100UIDs[0])
		require.NoError(t, err)

		q, args := pgstore.FederationFoldEventsScopedQueryForTest(p1.ID, nil, existing100UIDs)
		plan, raw := explainPlan(t, q, args...)
		require.LessOrEqual(t, plan.visitedEvents(), float64(550), "post-analyze moves/resets must not scan partial move/reset indexes per UID in fold:\n%s", raw)

		q, args = pgstore.FederationScopedLinkBaselineEventsQueryForTest(groupIDs, existing100UIDs)
		plan, raw = explainPlan(t, q, args...)
		require.LessOrEqual(t, plan.visitedEvents(), float64(500), "post-analyze moves/resets must not scan partial move/reset indexes per UID in baselines:\n%s", raw)
	})
}

func TestPGScopedLinkReplayEdgeCases(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()

	t.Run("linkless first move suppresses second move snapshot links", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		hub, err := store.CreateProject(ctx, "hub-project")
		require.NoError(t, err)
		outside, err := store.CreateProject(ctx, "source-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, hub.ID, "tester")
		require.NoError(t, err)
		target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.ID, Title: "target", Author: "tester"})
		require.NoError(t, err)
		movedUID, err := katauid.New()
		require.NoError(t, err)
		short, err := shortid.Derive(movedUID, 8)
		require.NoError(t, err)
		origin, err := katauid.New()
		require.NoError(t, err)

		move1Payload := fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":{"uid":%q,"short_id":%q,"title":"m1","body":"","author":"tester","status":"open","metadata":{},"links":[]}}`,
			movedUID, outside.UID, hub.UID, short, short, movedUID, short)
		move2Payload := fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":{"uid":%q,"short_id":%q,"title":"m2","body":"","author":"tester","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":%q,"author":"tester"}]}}`,
			movedUID, hub.UID, hub.UID, short, short, movedUID, short, target.UID)
		var move2UID string
		for i, payload := range []string{move1Payload, move2Payload} {
			evUID, err := katauid.New()
			require.NoError(t, err)
			move2UID = evUID
			_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES($1,$2,$3,$4,$5,'issue.moved','tester',$6,$7,0,$8)`, evUID, origin, hub.ID, hub.Name, movedUID, payload, int64(9_000_000_000_100+i), strings.Repeat("a", 64))
			require.NoError(t, err)
		}
		require.NoError(t, db.MaterializeFederatedEvents(ctx, store, hub.ID, []string{move2UID}))
		linksScoped, err := store.LinksByIssue(ctx, target.ID)
		require.NoError(t, err)
		require.Empty(t, linksScoped, "linkless first move snapshot must suppress later move snapshot links")

		require.NoError(t, store.MaterializeFederatedProject(ctx, hub.ID))
		linksFull, err := store.LinksByIssue(ctx, target.ID)
		require.NoError(t, err)
		require.Equal(t, linksFull, linksScoped)
	})

	t.Run("deleted superseded snapshot restores displaced child parent", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "snap-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		qIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Q", Author: "tester"})
		require.NoError(t, err)
		cIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		pIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		snapUID, err := katauid.New()
		require.NoError(t, err)
		snapPayload := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"P","body":"","author":"tester","status":"open","metadata":{},"links":[{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"tester"}]}`,
			pIssue.UID, pIssue.ShortID, cIssue.UID)
		_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES($1,$2,$3,$4,$5,'issue.snapshot','tester',$6,9000000005000,0,$7)`,
			snapUID, store.InstanceUID(), project.ID, project.Name, pIssue.UID, snapPayload, strings.Repeat("b", 64))
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
		parentBefore, err := store.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err)
		require.Equal(t, pIssue.UID, parentBefore.ToIssueUID)

		require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, 1, []string{snapUID}))
		parentAfter, err := store.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err)
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("out of order parent tombstone never resurrects older parent", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "tombstone-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		p1, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P1", Author: "tester"})
		require.NoError(t, err)
		p2, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P2", Author: "tester"})
		require.NoError(t, err)
		origin, err := katauid.New()
		require.NoError(t, err)

		for i, ev := range []db.RemoteEvent{
			pgScopedRemoteEvent(t, project, origin, child.UID, "issue.linked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, p2.UID), 9_000_000_000_200),
			pgScopedRemoteEvent(t, project, origin, child.UID, "issue.unlinked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, child.UID, child.UID, p2.UID, child.UID, p2.UID), 9_000_000_000_300),
			pgScopedRemoteEvent(t, project, origin, child.UID, "issue.linked", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, p1.UID), 9_000_000_000_100),
		} {
			res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID: project.ID, SpokeInstanceUID: origin,
				Events: []db.FederationIngestEvent{{SourceEventID: int64(i + 1), Event: ev}},
			})
			require.NoError(t, err)
			require.Equal(t, 1, res.Accepted)
		}
		_, err = store.ParentOf(ctx, child.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("parent cycle across persisted ancestors is rejected", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "cycle-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		a, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "A", Author: "tester"})
		require.NoError(t, err)
		b, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "B", Author: "tester"})
		require.NoError(t, err)
		c, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: a.ID, ToIssueID: b.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: a.ID, FromUID: a.UID, FromShortID: a.ShortID, ToUID: b.UID, ToShortID: b.ShortID, Actor: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: b.ID, ToIssueID: c.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: b.ID, FromUID: b.UID, FromShortID: b.ShortID, ToUID: c.UID, ToShortID: c.ShortID, Actor: "tester"})
		require.NoError(t, err)

		origin, err := katauid.New()
		require.NoError(t, err)
		cycleEv := pgScopedRemoteEvent(t, project, origin, c.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, c.UID, c.UID, a.UID),
			9_000_000_000_500)
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: cycleEv}},
		})
		require.ErrorIs(t, err, db.ErrParentCycle)
	})

	t.Run("compacted relay root preserves unrelated child parent on peer unlink", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "relay-compact-pg")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		qIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Q", Author: "tester"})
		require.NoError(t, err)
		cIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		// Simulate compaction removing C's baseline and link events while current rows remain.
		_, err = store.ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND issue_uid=$2`, project.ID, cIssue.UID)
		require.NoError(t, err)
		pIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
		require.NoError(t, err)

		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		//nolint:gosec // Deterministic test fixture token.
		parentTok, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "pg-relay-compaction-parent-tok", Actor: "tester", AdminActor: "admin"})
		require.NoError(t, err)
		peer, err := katauid.New()
		require.NoError(t, err)
		//nolint:gosec // Deterministic test fixture token.
		grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "pg-relay-compaction-peer-tok"})
		require.NoError(t, err)

		unlinkEv := pgScopedRemoteEvent(t, project, peer, pIssue.UID, "issue.unlinked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
			9_000_000_000_500)
		body, err := db.EncodeRelaySourceEvent(unlinkEv)
		require.NoError(t, err)
		env, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
			SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(),
			Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
			Stream: db.RelayStreamEvent, Path: []string{peer},
			SourceUID: unlinkEv.EventUID, SourceHash: unlinkEv.ContentHash, Body: body,
		})
		require.NoError(t, err)

		writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "tester")
		_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
		})
		require.NoError(t, err)

		parentAfter, err := store.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err, "compacted child's existing parent C -> Q must be preserved")
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("compacted relay root preserves unrelated child parent on soft delete", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "relay-softdel-pg")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		qIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Q", Author: "tester"})
		require.NoError(t, err)
		cIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
		require.NoError(t, err)

		_, err = store.ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND issue_uid=$2`, project.ID, cIssue.UID)
		require.NoError(t, err)
		pIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
		require.NoError(t, err)
		refEv := pgScopedRemoteEvent(t, project, store.InstanceUID(), pIssue.UID, "issue.unlinked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
			100)
		_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES($1,$2,$3,$4,$5,'issue.unlinked','tester',$6,100,0,$7,$8)`,
			refEv.EventUID, refEv.OriginInstanceUID, project.ID, project.Name, pIssue.UID,
			string(refEv.Payload), refEv.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"), refEv.ContentHash)
		require.NoError(t, err)

		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		//nolint:gosec // Deterministic test fixture token.
		parentTok, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "pg-relay-softdel-parent-tok", Actor: "tester", AdminActor: "admin"})
		require.NoError(t, err)
		peer, err := katauid.New()
		require.NoError(t, err)
		//nolint:gosec // Deterministic test fixture token.
		grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "pg-relay-softdel-peer-tok"})
		require.NoError(t, err)

		softDelEv := pgScopedRemoteEvent(t, project, peer, pIssue.UID, "issue.soft_deleted",
			fmt.Sprintf(`{"issue_uid":%q,"deleted_at":"2026-05-23T12:00:00.000Z"}`, pIssue.UID),
			9_000_000_000_600)
		body, err := db.EncodeRelaySourceEvent(softDelEv)
		require.NoError(t, err)
		env, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
			SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(),
			Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
			Stream: db.RelayStreamEvent, Path: []string{peer},
			SourceUID: softDelEv.EventUID, SourceHash: softDelEv.ContentHash, Body: body,
		})
		require.NoError(t, err)

		writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "tester")
		_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
		})
		require.NoError(t, err)

		parentAfter, err := store.ParentOf(ctx, cIssue.ID)
		require.NoError(t, err, "compacted child's existing parent C -> Q must be preserved on peer soft_deleted")
		require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
	})

	t.Run("compacted relay root preserves child parent when only parent Q lost baseline", func(t *testing.T) {
		for _, mode := range []string{"unlink", "soft_deleted"} {
			t.Run(mode, func(t *testing.T) {
				store, _ := openConformanceStore(t)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				project, err := store.CreateProject(ctx, "pg-relay-qcompact-"+mode)
				require.NoError(t, err)
				_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
				require.NoError(t, err)
				qIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Q", Author: "tester"})
				require.NoError(t, err)
				cIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "C", Author: "tester"})
				require.NoError(t, err)
				_, _, err = store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: cIssue.ID, ToIssueID: qIssue.ID, Type: "parent", Author: "tester"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: cIssue.ID, FromUID: cIssue.UID, FromShortID: cIssue.ShortID, ToUID: qIssue.UID, ToShortID: qIssue.ShortID, Actor: "tester"})
				require.NoError(t, err)
				pIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "P", Author: "tester"})
				require.NoError(t, err)

				// Remove Q's baseline and the C -> Q link event while C and P retain their issue.created baselines.
				_, err = store.ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND issue_uid=$2`, project.ID, qIssue.UID)
				require.NoError(t, err)
				_, err = store.ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND issue_uid=$2 AND type='issue.linked'`, project.ID, cIssue.UID)
				require.NoError(t, err)

				public, private, err := ed25519.GenerateKey(nil)
				require.NoError(t, err)
				require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
				//nolint:gosec // Deterministic test fixture token.
				parentTok, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "pg-relay-qcompact-parent-" + mode, Actor: "tester", AdminActor: "admin"})
				require.NoError(t, err)
				peer, err := katauid.New()
				require.NoError(t, err)
				//nolint:gosec // Deterministic test fixture token.
				grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parentTok.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "pg-relay-qcompact-peer-" + mode})
				require.NoError(t, err)

				var incoming db.RemoteEvent
				if mode == "unlink" {
					incoming = pgScopedRemoteEvent(t, project, peer, pIssue.UID, "issue.unlinked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
						9_000_000_000_700)
				} else {
					refEv := pgScopedRemoteEvent(t, project, store.InstanceUID(), pIssue.UID, "issue.unlinked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, pIssue.UID, cIssue.UID, pIssue.UID, cIssue.UID, pIssue.UID),
						100)
					_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES($1,$2,$3,$4,$5,'issue.unlinked','tester',$6,100,0,$7,$8)`,
						refEv.EventUID, refEv.OriginInstanceUID, project.ID, project.Name, pIssue.UID,
						string(refEv.Payload), refEv.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"), refEv.ContentHash)
					require.NoError(t, err)
					incoming = pgScopedRemoteEvent(t, project, peer, pIssue.UID, "issue.soft_deleted",
						fmt.Sprintf(`{"issue_uid":%q,"deleted_at":"2026-05-23T12:00:00.000Z"}`, pIssue.UID),
						9_000_000_000_700)
				}
				body, err := db.EncodeRelaySourceEvent(incoming)
				require.NoError(t, err)
				env, err := db.SealRelayEnvelope(db.RelayEnvelope{
					Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
					ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
					SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(),
					Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1,
					Stream: db.RelayStreamEvent, Path: []string{peer},
					SourceUID: incoming.EventUID, SourceHash: incoming.ContentHash, Body: body,
				})
				require.NoError(t, err)

				writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "tester")
				_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
					Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{env},
				})
				require.NoError(t, err)

				parentAfter, err := store.ParentOf(ctx, cIssue.ID)
				require.NoError(t, err, "C -> Q must be preserved when Q lost baseline while C and P retained theirs")
				require.Equal(t, qIssue.UID, parentAfter.ToIssueUID)
			})
		}
	})

	t.Run("move and parent rotation in one pull page avoids false cycle", func(t *testing.T) {
		setupMoveRotation := func(t *testing.T, wUID, wShort string) (*pgstore.Store, db.Project, db.Project, db.Issue, db.Issue, db.Issue, []string) {
			t.Helper()
			store, _ := openConformanceStore(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			src, err := store.CreateProject(ctx, "rot-src")
			require.NoError(t, err)
			dest, err := store.CreateProject(ctx, "rot-dest")
			require.NoError(t, err)
			for _, proj := range []db.Project{src, dest} {
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
					HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
				})
				require.NoError(t, err)
			}
			xIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "X", Author: "tester"})
			require.NoError(t, err)
			zIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Z", Author: "tester"})
			require.NoError(t, err)
			yIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Y", Author: "tester"})
			require.NoError(t, err)
			_, _, err = store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: xIssue.ID, ToIssueID: zIssue.ID, Type: "parent", Author: "tester"},
				db.LinkEventParams{EventType: "issue.linked", EventIssueID: xIssue.ID, FromUID: xIssue.UID, FromShortID: xIssue.ShortID, ToUID: zIssue.UID, ToShortID: zIssue.ShortID, Actor: "tester"})
			require.NoError(t, err)
			_, _, err = store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: zIssue.ID, ToIssueID: yIssue.ID, Type: "parent", Author: "tester"},
				db.LinkEventParams{EventType: "issue.linked", EventIssueID: zIssue.ID, FromUID: zIssue.UID, FromShortID: zIssue.ShortID, ToUID: yIssue.UID, ToShortID: yIssue.ShortID, Actor: "tester"})
			require.NoError(t, err)

			origin, err := katauid.New()
			require.NoError(t, err)
			unlinkXZ := pgScopedRemoteEvent(t, src, origin, xIssue.UID, "issue.unlinked",
				fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, xIssue.UID, xIssue.UID, zIssue.UID, xIssue.UID, zIssue.UID),
				9_000_000_000_100)
			linkYX := pgScopedRemoteEvent(t, src, origin, yIssue.UID, "issue.linked",
				fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, yIssue.UID, yIssue.UID, xIssue.UID),
				9_000_000_000_101)
			moveY := pgScopedRemoteEvent(t, dest, origin, yIssue.UID, "issue.moved",
				fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"Y-moved","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}}`,
					yIssue.UID, src.UID, yIssue.ShortID, dest.UID, yIssue.ShortID, yIssue.UID, yIssue.ShortID),
				9_000_000_000_102)
			// Also create and move a brand-new linked issue W into dest in the same pull page.
			createW := pgScopedRemoteEvent(t, src, origin, wUID, "issue.created",
				fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"W","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:30:00.000Z","links":[]}`, wUID, wShort),
				9_000_000_000_103)
			linkWX := pgScopedRemoteEvent(t, src, origin, wUID, "issue.linked",
				fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, wUID, wUID, xIssue.UID),
				9_000_000_000_104)
			moveW := pgScopedRemoteEvent(t, dest, origin, wUID, "issue.moved",
				fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:05:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"W","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:30:00.000Z"}}`,
					wUID, src.UID, wShort, dest.UID, wShort, wUID, wShort),
				9_000_000_000_105)
			_, err = store.InsertRemoteEvents(ctx, src.ID, []db.RemoteEvent{unlinkXZ, linkYX, moveY, createW, linkWX, moveW})
			require.NoError(t, err)
			return store, src, dest, xIssue, zIssue, yIssue, []string{unlinkXZ.EventUID, linkYX.EventUID, moveY.EventUID, createW.EventUID, linkWX.EventUID, moveW.EventUID}
		}

		wUID, err := katauid.New()
		require.NoError(t, err)
		wShort, err := shortid.Derive(wUID, shortid.MinLength)
		require.NoError(t, err)

		scopedStore, src, dest, xIssue, zIssue, yIssue, pulled := setupMoveRotation(t, wUID, wShort)
		require.NoError(t, db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, pulled), scopedStore, src.ID, pulled))

		fullStore, fullSrc, _, fullX, fullZ, fullY, fullPulled := setupMoveRotation(t, wUID, wShort)
		require.NoError(t, fullStore.MaterializeFederatedProject(db.WithFederationPulledEventUIDs(ctx, fullPulled), fullSrc.ID))

		movedY, err := scopedStore.IssueByUID(ctx, yIssue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, dest.ID, movedY.ProjectID)
		yParent, err := scopedStore.ParentOf(ctx, movedY.ID)
		require.NoError(t, err)
		require.Equal(t, xIssue.UID, yParent.ToIssueUID)
		zParent, err := scopedStore.ParentOf(ctx, zIssue.ID)
		require.NoError(t, err)
		require.Equal(t, yIssue.UID, zParent.ToIssueUID)
		_, err = scopedStore.ParentOf(ctx, xIssue.ID)
		require.ErrorIs(t, err, db.ErrNotFound)

		movedW, err := scopedStore.IssueByUID(ctx, wUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, dest.ID, movedW.ProjectID)
		require.Equal(t, int64(1), movedW.Revision, "newly created linked destination issue must start at revision 1")

		// Compare revisions across all affected issues against full replay.
		gotX, err := scopedStore.IssueByUID(ctx, xIssue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		gotZ, err := scopedStore.IssueByUID(ctx, zIssue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		wantX, err := fullStore.IssueByUID(ctx, fullX.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		wantZ, err := fullStore.IssueByUID(ctx, fullZ.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		wantY, err := fullStore.IssueByUID(ctx, fullY.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		wantW, err := fullStore.IssueByUID(ctx, wUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, wantX.Revision, gotX.Revision, "X revision must match full replay")
		require.Equal(t, wantZ.Revision, gotZ.Revision, "Z revision must match full replay")
		require.Equal(t, wantY.Revision, movedY.Revision, "moved destination Y revision must match full replay")
		require.Equal(t, wantW.Revision, movedW.Revision, "newly created destination W revision must match full replay")
	})

	t.Run("mixed-project destination page reversing parent before move avoids false cycle", func(t *testing.T) {
		for _, withOtherMove := range []bool{false, true} {
			name := "plain"
			if withOtherMove {
				name = "with_other_move"
			}
			t.Run(name, func(t *testing.T) {
				store, _ := openConformanceStore(t)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				src, err := store.CreateProject(ctx, "mix-src-"+name)
				require.NoError(t, err)
				dest, err := store.CreateProject(ctx, "mix-dest-"+name)
				require.NoError(t, err)
				for _, proj := range []db.Project{src, dest} {
					_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
						ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
						HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
					})
					require.NoError(t, err)
				}
				aIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "A", Author: "tester"})
				require.NoError(t, err)
				bIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "B", Author: "tester"})
				require.NoError(t, err)
				_, _, err = store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: aIssue.ID, ToIssueID: bIssue.ID, Type: "parent", Author: "tester"},
					db.LinkEventParams{EventType: "issue.linked", EventIssueID: aIssue.ID, FromUID: aIssue.UID, FromShortID: aIssue.ShortID, ToUID: bIssue.UID, ToShortID: bIssue.ShortID, Actor: "tester"})
				require.NoError(t, err)

				origin, err := katauid.New()
				require.NoError(t, err)
				// Foreign-project envelope stored under src before A's move arrives,
				// paired with dest's parent reversal in the same pulled page.
				unlinkAB := pgScopedRemoteEvent(t, src, origin, aIssue.UID, "issue.unlinked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q,"type":"parent"}`, aIssue.UID, aIssue.UID, bIssue.UID, aIssue.UID, bIssue.UID),
					9_000_000_000_200)
				linkBA := pgScopedRemoteEvent(t, dest, origin, bIssue.UID, "issue.linked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, bIssue.UID, bIssue.UID, aIssue.UID),
					9_000_000_000_201)
				_, err = store.InsertRemoteEvents(ctx, src.ID, []db.RemoteEvent{unlinkAB})
				require.NoError(t, err)
				destBatch := []db.RemoteEvent{linkBA}
				pulled := []string{unlinkAB.EventUID, linkBA.EventUID}
				if withOtherMove {
					mIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "M", Author: "tester"})
					require.NoError(t, err)
					moveM := pgScopedRemoteEvent(t, src, origin, mIssue.UID, "issue.moved",
						fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"M","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}}`,
							mIssue.UID, dest.UID, mIssue.ShortID, src.UID, mIssue.ShortID, mIssue.UID, mIssue.ShortID),
						9_000_000_000_202)
					destBatch = append(destBatch, moveM)
					pulled = append(pulled, moveM.EventUID)
				}
				_, err = store.InsertRemoteEvents(ctx, dest.ID, destBatch)
				require.NoError(t, err)

				require.NoError(t, db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, pulled), store, dest.ID, pulled))

				bParent, err := store.ParentOf(ctx, bIssue.ID)
				require.NoError(t, err)
				require.Equal(t, aIssue.UID, bParent.ToIssueUID)
				_, err = store.ParentOf(ctx, aIssue.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
			})
		}
	})

	t.Run("acknowledge superseded child snapshot excludes popular parent siblings and restores incoming parent", func(t *testing.T) {
		store, dsn := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "pg-ack-popular")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)

		popularParent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "popular", Author: "tester"})
		require.NoError(t, err)
		child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "child", Author: "tester"})
		require.NoError(t, err)
		oldParent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "old-parent", Author: "tester"})
		require.NoError(t, err)
		incomingChild, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "incoming-child", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: incomingChild.ID, ToIssueID: oldParent.ID, Type: "parent", Author: "tester"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: incomingChild.ID, FromUID: incomingChild.UID, FromShortID: incomingChild.ShortID, ToUID: oldParent.UID, ToShortID: oldParent.ShortID, Actor: "tester"})
		require.NoError(t, err)

		siblingUIDs := make([]string, 30)
		for i := range siblingUIDs {
			sib, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("sib-%d", i), Author: "tester"})
			require.NoError(t, err)
			siblingUIDs[i] = sib.UID
			_, _, err = store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: sib.ID, ToIssueID: popularParent.ID, Type: "parent", Author: "tester"},
				db.LinkEventParams{EventType: "issue.linked", EventIssueID: sib.ID, FromUID: sib.UID, FromShortID: sib.ShortID, ToUID: popularParent.UID, ToShortID: popularParent.ShortID, Actor: "tester"})
			require.NoError(t, err)
		}

		// Part A: acknowledging a child's superseded snapshot with child -> popularParent
		// must NOT put popularParent into FullScope or query sibling histories.
		snapChild := pgScopedRemoteEvent(t, project, store.InstanceUID(), child.UID, "issue.snapshot",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"child-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z","links":[{"type":"parent","to_issue_uid":%q}]}`, child.UID, child.ShortID, popularParent.UID),
			9_000_000_000_200)
		_, err = store.InsertRemoteEvent(ctx, project.ID, snapChild)
		require.NoError(t, err)
		require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, []string{snapChild.EventUID}))

		recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, conformanceConfig())
		require.NoError(t, store.AcknowledgeFederationPush(recorder.Context(ctx), project.ID, 1, []string{snapChild.EventUID}))
		for _, q := range recorder.Queries() {
			if !strings.Contains(q.SQL, "kata_event_link_uids") {
				continue
			}
			for _, arg := range q.Args {
				if uids, ok := arg.([]string); ok {
					require.NotContains(t, uids, popularParent.UID, "acknowledging child snapshot must not query popularParent link history")
					for _, sibUID := range siblingUIDs {
						require.NotContains(t, uids, sibUID, "acknowledging child snapshot must not touch unrelated siblings")
					}
				}
			}
		}

		// Part B: acknowledging a parent's superseded snapshot with an incoming parent link
		// (incomingChild -> popularParent) must restore incomingChild -> oldParent.
		snapParent := pgScopedRemoteEvent(t, project, store.InstanceUID(), popularParent.UID, "issue.snapshot",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"popular-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z","links":[{"type":"parent","to_issue_uid":%q,"incoming":true}]}`, popularParent.UID, popularParent.ShortID, incomingChild.UID),
			9_000_000_000_300)
		_, err = store.InsertRemoteEvent(ctx, project.ID, snapParent)
		require.NoError(t, err)
		require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, []string{snapParent.EventUID}))
		displaced, err := store.ParentOf(ctx, incomingChild.ID)
		require.NoError(t, err)
		require.Equal(t, popularParent.UID, displaced.ToIssueUID)

		require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, 2, []string{snapParent.EventUID}))
		restored, err := store.ParentOf(ctx, incomingChild.ID)
		require.NoError(t, err)
		require.Equal(t, oldParent.UID, restored.ToIssueUID, "deleting parent snapshot with incoming parent must restore child's earlier parent")
	})

	t.Run("editing previously moved popular parent alongside unrelated link change skips child replay", func(t *testing.T) {
		store, dsn := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		src, err := store.CreateProject(ctx, "pg-settled-move-src")
		require.NoError(t, err)
		dest, err := store.CreateProject(ctx, "pg-settled-move-dest")
		require.NoError(t, err)
		for _, proj := range []db.Project{src, dest} {
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true, PushEnabled: true, Actor: "tester",
			})
			require.NoError(t, err)
		}
		popularParent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "popular", Author: "tester"})
		require.NoError(t, err)
		origin, err := katauid.New()
		require.NoError(t, err)
		moveEv := pgScopedRemoteEvent(t, dest, origin, popularParent.UID, "issue.moved",
			fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T11:00:00.000Z","snapshot":{"uid":%q,"short_id":%q,"title":"popular","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}}`,
				popularParent.UID, src.UID, popularParent.ShortID, dest.UID, popularParent.ShortID, popularParent.UID, popularParent.ShortID),
			9_000_000_000_100)
		_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{moveEv})
		require.NoError(t, err)
		require.NoError(t, db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, []string{moveEv.EventUID}), store, dest.ID, []string{moveEv.EventUID}))

		movedParent, err := store.IssueByUID(ctx, popularParent.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, dest.ID, movedParent.ProjectID)

		childUIDs := make([]string, 30)
		for i := range childUIDs {
			c, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: fmt.Sprintf("child-%d", i), Author: "tester"})
			require.NoError(t, err)
			childUIDs[i] = c.UID
			_, _, err = store.CreateLinkAndEvent(ctx,
				db.CreateLinkParams{FromIssueID: c.ID, ToIssueID: movedParent.ID, Type: "parent", Author: "tester"},
				db.LinkEventParams{EventType: "issue.linked", EventIssueID: c.ID, FromUID: c.UID, FromShortID: c.ShortID, ToUID: movedParent.UID, ToShortID: movedParent.ShortID, Actor: "tester"})
			require.NoError(t, err)
		}
		xIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "X", Author: "tester"})
		require.NoError(t, err)
		yIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "Y", Author: "tester"})
		require.NoError(t, err)

		editParent := pgScopedRemoteEvent(t, dest, origin, movedParent.UID, "issue.updated",
			fmt.Sprintf(`{"uid":%q,"title":"popular-edited","updated_at":"2026-05-23T12:00:00.000Z"}`, movedParent.UID),
			9_000_000_000_200)
		linkXY := pgScopedRemoteEvent(t, dest, origin, xIssue.UID, "issue.linked",
			fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, xIssue.UID, xIssue.UID, yIssue.UID),
			9_000_000_000_201)
		_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{editParent, linkXY})
		require.NoError(t, err)

		recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, conformanceConfig())
		pulled := []string{editParent.EventUID, linkXY.EventUID}
		require.NoError(t, db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(recorder.Context(ctx), pulled), store, dest.ID, pulled))

		for _, q := range recorder.Queries() {
			if !strings.Contains(q.SQL, "kata_event_link_uids") {
				continue
			}
			for _, arg := range q.Args {
				if uids, ok := arg.([]string); ok {
					require.NotContains(t, uids, movedParent.UID, "settled historical move must not expand popularParent into FullScope")
					for _, childUID := range childUIDs {
						require.NotContains(t, uids, childUID, "settled historical move must not replay unrelated child histories")
					}
				}
			}
		}

		updatedParent, err := store.IssueByUID(ctx, movedParent.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "popular-edited", updatedParent.Title)
		links, err := store.LinksByIssue(ctx, xIssue.ID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		require.Equal(t, yIssue.UID, links[0].ToIssueUID)
	})

	t.Run("relay root link peers deduplicates matched snapshot events before unnesting", func(t *testing.T) {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "pg-relay-peers-plan")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)

		subject, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "subject", Author: "tester"})
		require.NoError(t, err)
		const peerCount = 25
		targetUIDs := make([]string, peerCount)
		linksJSON := make([]string, peerCount)
		for i := range peerCount {
			uid, err := katauid.New()
			require.NoError(t, err)
			targetUIDs[i] = uid
			linksJSON[i] = fmt.Sprintf(`{"type":"blocks","to_issue_uid":%q}`, uid)
		}
		snapEv := pgScopedRemoteEvent(t, project, store.InstanceUID(), subject.UID, "issue.snapshot",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"wide-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z","links":[%s]}`,
				subject.UID, subject.ShortID, strings.Join(linksJSON, ",")),
			9_000_000_000_400)
		_, err = store.InsertRemoteEvent(ctx, project.ID, snapEv)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
			SELECT '01R'||lpad(x::text,23,'0'), $1, $2, $3, '01Z'||lpad(x::text,23,'0'), 'issue.created', 'tester',
			       jsonb_build_object('uid','01Z'||lpad(x::text,23,'0'),'short_id',lpad(x::text,6,'0'),'title','noise','body','','author','tester','status','open','metadata','{}'::jsonb,'links','[]'::jsonb)::text,
			       x, 0, repeat('a',64)
			FROM generate_series(1, 400) AS g(x)`, store.InstanceUID(), project.ID, project.Name)
		require.NoError(t, err)

		for _, analyzed := range []bool{false, true} {
			if analyzed {
				_, err = store.ExecContext(ctx, `ANALYZE events`)
				require.NoError(t, err)
			}
			var raw []byte
			require.NoError(t, store.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+pgstore.RelayRootLinkPeersQueryForTest, targetUIDs).Scan(&raw))
			var plans []struct{ Plan federationPagePlan }
			require.NoError(t, json.Unmarshal(raw, &plans))
			plan := plans[0].Plan
			require.False(t, plan.hasSeqScanOnEvents(), "analyzed=%t: relay link peers must not Seq Scan events:\n%s", analyzed, string(raw))
			require.Contains(t, string(raw), "idx_events_link_uids", "analyzed=%t: relay link peers must use idx_events_link_uids:\n%s", analyzed, string(raw))

			var maxNodeRows func(p federationPagePlan) float64
			maxNodeRows = func(p federationPagePlan) float64 {
				m := p.Rows * p.Loops
				for _, child := range p.Plans {
					if cm := maxNodeRows(child); cm > m {
						m = cm
					}
				}
				return m
			}
			// Linear expansion produces N+1=26 rows; pre-dedup quadratic expansion produced N*(N+1)=650 rows.
			require.LessOrEqual(t, maxNodeRows(plan), float64(peerCount*2), "analyzed=%t: relay link peers must expand each matched event once (O(N), not O(N^2)):\n%s", analyzed, string(raw))
		}

		rows, err := store.QueryContext(ctx, pgstore.RelayRootLinkPeersQueryForTest, targetUIDs)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var uid string
			require.NoError(t, rows.Scan(&uid))
			got = append(got, uid)
		}
		require.NoError(t, rows.Err())
		want := append([]string{subject.UID}, targetUIDs...)
		require.ElementsMatch(t, want, got)
	})
}

func TestPGScopedLinkEventFetchPrefersLinkSubject(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	const existingBlocked = 15

	for _, mode := range []string{"links_changed_with_new_task", "linked_existing_task"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := openConformanceStore(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			p, err := store.CreateProject(ctx, "pg-link-subject-"+mode)
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, p.ID, "tester")
			require.NoError(t, err)

			busyBlocker, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID, Title: "busy-blocker", Author: "tester",
			})
			require.NoError(t, err)
			for i := range existingBlocked {
				blocked, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: p.ID, Title: fmt.Sprintf("blocked-%d", i), Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: busyBlocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "tester"},
					db.LinkEventParams{
						EventType: "issue.linked", EventIssueID: busyBlocker.ID,
						FromUID: busyBlocker.UID, FromShortID: busyBlocker.ShortID,
						ToUID: blocked.UID, ToShortID: blocked.ShortID, Actor: "tester",
					})
				require.NoError(t, err)
			}

			origin, err := katauid.New()
			require.NoError(t, err)
			editBlocker := pgScopedRemoteEvent(t, p, origin, busyBlocker.UID, "issue.updated",
				fmt.Sprintf(`{"uid":%q,"title":"blocker-edited","updated_at":"2026-05-23T12:00:00.000Z"}`, busyBlocker.UID),
				9_000_000_000_100)

			var (
				taskUID string
				batch   []db.RemoteEvent
			)
			if mode == "links_changed_with_new_task" {
				taskUID, err = katauid.New()
				require.NoError(t, err)
				taskShort, err := shortid.Derive(taskUID, shortid.MinLength)
				require.NoError(t, err)
				createTask := pgScopedRemoteEvent(t, p, origin, taskUID, "issue.created",
					fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"new-task","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, taskUID, taskShort),
					9_000_000_000_101)
				linkTask := pgScopedRemoteEvent(t, p, origin, taskUID, "issue.links_changed",
					fmt.Sprintf(`{"blocked_by_added_uids":[%q]}`, busyBlocker.UID),
					9_000_000_000_102)
				batch = []db.RemoteEvent{editBlocker, createTask, linkTask}
			} else {
				existingTask, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: p.ID, Title: "existing-task", Author: "tester",
				})
				require.NoError(t, err)
				taskUID = existingTask.UID
				linkTask := pgScopedRemoteEvent(t, p, origin, taskUID, "issue.linked",
					fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, taskUID, busyBlocker.UID, taskUID),
					9_000_000_000_101)
				batch = []db.RemoteEvent{editBlocker, linkTask}
			}

			_, err = store.InsertRemoteEvents(ctx, p.ID, batch)
			require.NoError(t, err)

			pulled := make([]string, len(batch))
			for i, ev := range batch {
				pulled[i] = ev.EventUID
			}

			var (
				fetchedEvents int
				queriedUIDs   []string
			)
			obsCtx := pgstore.WithScopedLinkEventFetchObserverForTest(
				db.WithFederationPulledEventUIDs(ctx, pulled),
				func(uids []string, fetched int) {
					queriedUIDs = append(queriedUIDs, uids...)
					fetchedEvents += fetched
				},
			)
			require.NoError(t, db.MaterializeFederatedEvents(obsCtx, store, p.ID, pulled))

			require.Equal(t, 1, fetchedEvents, "editing busy blocker alongside one blocked task must fetch only the task's link event")
			require.Equal(t, []string{taskUID}, queriedUIDs)

			task, err := store.IssueByUID(ctx, taskUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			linksScoped, err := store.LinksByIssue(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, linksScoped, 1)
			require.Equal(t, busyBlocker.UID, linksScoped[0].FromIssueUID)
			require.Equal(t, taskUID, linksScoped[0].ToIssueUID)
			require.Equal(t, "blocks", linksScoped[0].Type)

			blockerScoped, err := store.IssueByUID(ctx, busyBlocker.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "blocker-edited", blockerScoped.Title)

			require.NoError(t, store.MaterializeFederatedProject(db.WithFederationPulledEventUIDs(ctx, pulled), p.ID))
			linksFull, err := store.LinksByIssue(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, linksFull, linksScoped)
			blockerLinksFull, err := store.LinksByIssue(ctx, busyBlocker.ID)
			require.NoError(t, err)
			require.Len(t, blockerLinksFull, existingBlocked+1)
		})
	}
}

func seedPGScopedGroup(t testing.TB, store *pgstore.Store, totalIssues, popularChildren int) (p1, p2 db.Project, popularParent, child, altParent db.Issue) {
	t.Helper()
	ctx := t.Context()
	var err error
	p1, err = store.CreateProject(ctx, "group-p1")
	require.NoError(t, err)
	p2, err = store.CreateProject(ctx, "group-p2")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p1.ID, "tester")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p2.ID, "tester")
	require.NoError(t, err)

	popularParent, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "popular", Author: "tester"})
	require.NoError(t, err)
	child, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p1.ID, Title: "child", Author: "tester"})
	require.NoError(t, err)
	altParent, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p2.ID, Title: "alt-parent", Author: "tester"})
	require.NoError(t, err)

	_, err = store.ExecContext(ctx, `
		WITH seed AS (
			SELECT x,
			       '01B'||lpad(x::text,23,'0') AS uid,
			       lower(lpad(x::text,8,'0')) AS short_id,
			       CASE WHEN x % 2 = 0 THEN $1::bigint ELSE $2::bigint END AS project_id,
			       CASE WHEN x % 2 = 0 THEN $3::text ELSE $4::text END AS project_name
			FROM generate_series(1, $5::int) AS g(x)
		),
		ins_issues AS (
			INSERT INTO issues(uid,short_id,project_id,title,author)
			SELECT uid, short_id, project_id, 'history issue', 'tester' FROM seed
			RETURNING id, uid
		),
		ins_events AS (
			INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
			SELECT '01F'||lpad(s.x::text,23,'0'), $6, s.project_id, s.project_name, s.uid, 'issue.created', 'tester',
			       jsonb_build_object('uid',s.uid,'short_id',s.short_id,'title','history issue','body','','author','tester','status','open','metadata','{}'::jsonb,'links','[]'::jsonb)::text,
			       1000 + s.x, 0, repeat('a',64)
			FROM seed s
		),
		ins_links AS (
			INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author)
			SELECT ii.id, $7, ii.uid, $8, 'parent', 'tester'
			FROM ins_issues ii
			JOIN seed s ON s.uid = ii.uid
			WHERE s.x <= $9::int
		)
		INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
		SELECT '01K'||lpad(s.x::text,23,'0'), $6, s.project_id, s.project_name, s.uid, 'issue.linked', 'tester',
		       jsonb_build_object('issue_uid',s.uid,'from_uid',s.uid,'to_uid',$8::text,'type','parent')::text,
		       100000 + s.x, 0, repeat('b',64)
		FROM seed s
		WHERE s.x <= $9::int
	`, p1.ID, p2.ID, p1.Name, p2.Name, totalIssues, store.InstanceUID(), popularParent.ID, popularParent.UID, popularChildren)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ANALYZE events; ANALYZE issues; ANALYZE links`)
	require.NoError(t, err)
	return p1, p2, popularParent, child, altParent
}

// BenchmarkFederationScopedApplyPG measures batch-scaled federation apply on
// PostgreSQL across two binding-group sizes for hub ingest and direct spoke
// pull, reporting time, allocations, and shared buffer activity per op.
func BenchmarkFederationScopedApplyPG(b *testing.B) {
	ctx := b.Context()
	for _, totalIssues := range []int{500, 5_000} {
		popularChildren := totalIssues / 10
		b.Run(fmt.Sprintf("group_issues=%d", totalIssues), func(b *testing.B) {
			dsn, cleanup := conformanceTemplate.NewDatabase(b, ctx)
			b.Cleanup(cleanup)
			store, err := pgstore.OpenWithConfig(ctx, dsn, conformanceConfig())
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })

			p1, p2, popularParent, child, altParent := seedPGScopedGroup(b, store, totalIssues, popularChildren)
			origin, err := katauid.New()
			require.NoError(b, err)

			readPGStats := func() (blocks int64, eventReads int64) {
				_, err := store.ExecContext(ctx, `SELECT pg_stat_force_next_flush(); SELECT pg_stat_clear_snapshot()`)
				require.NoError(b, err)
				require.NoError(b, store.QueryRowContext(ctx, `
					SELECT COALESCE(blks_hit + blks_read, 0)
					FROM pg_stat_database WHERE datname = current_database()`).Scan(&blocks))
				require.NoError(b, store.QueryRowContext(ctx, `
					SELECT COALESCE(seq_tup_read + idx_tup_fetch, 0)
					FROM pg_stat_user_tables WHERE relname = 'events'`).Scan(&eventReads))
				return blocks, eventReads
			}

			clock := int64(9_000_000_000_000)
			seq := int64(1)

			b.Run("hub_ingest_linkless_create", func(b *testing.B) {
				b.ReportAllocs()
				var totalBlocks, totalEventReads int64
				for b.Loop() {
					b.StopTimer()
					uid, err := katauid.New()
					require.NoError(b, err)
					short, err := shortid.Derive(uid, 8)
					require.NoError(b, err)
					clock++
					seq++
					ev := pgScopedRemoteEvent(b, p1, origin, uid, "issue.created",
						fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"bench","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, uid, short), clock)
					beforeBlks, beforeReads := readPGStats()
					b.StartTimer()
					res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p1.ID, SpokeInstanceUID: origin,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: ev}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					afterBlks, afterReads := readPGStats()
					totalBlocks += afterBlks - beforeBlks
					totalEventReads += afterReads - beforeReads
					b.StartTimer()
				}
				b.ReportMetric(float64(totalBlocks)/float64(b.N), "shared_blks/op")
				b.ReportMetric(float64(totalEventReads)/float64(b.N), "event_rows/op")
			})

			b.Run("hub_ingest_reparent_popular_parent", func(b *testing.B) {
				b.ReportAllocs()
				var totalBlocks, totalEventReads int64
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
					ev := pgScopedRemoteEvent(b, p1, origin, child.UID, "issue.linked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, child.UID, target), clock)
					beforeBlks, beforeReads := readPGStats()
					b.StartTimer()
					res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p1.ID, SpokeInstanceUID: origin,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: ev}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					afterBlks, afterReads := readPGStats()
					totalBlocks += afterBlks - beforeBlks
					totalEventReads += afterReads - beforeReads
					b.StartTimer()
				}
				b.ReportMetric(float64(totalBlocks)/float64(b.N), "shared_blks/op")
				b.ReportMetric(float64(totalEventReads)/float64(b.N), "event_rows/op")
			})

			b.Run("hub_ingest_deferred_peer_arrival", func(b *testing.B) {
				b.ReportAllocs()
				var totalBlocks, totalEventReads int64
				for b.Loop() {
					b.StopTimer()
					uid, err := katauid.New()
					require.NoError(b, err)
					short, err := shortid.Derive(uid, 8)
					require.NoError(b, err)
					clock++
					linkEv := pgScopedRemoteEvent(b, p1, origin, child.UID, "issue.linked",
						fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"blocks"}`, child.UID, child.UID, uid), clock)
					_, err = store.InsertRemoteEvent(ctx, p1.ID, linkEv)
					require.NoError(b, err)
					clock++
					seq++
					createEv := pgScopedRemoteEvent(b, p2, origin, uid, "issue.created",
						fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"deferred-peer","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[]}`, uid, short), clock)
					beforeBlks, beforeReads := readPGStats()
					b.StartTimer()
					res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID: p2.ID, SpokeInstanceUID: origin,
						Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: createEv}},
					})
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, res.Accepted)
					afterBlks, afterReads := readPGStats()
					totalBlocks += afterBlks - beforeBlks
					totalEventReads += afterReads - beforeReads
					b.StartTimer()
				}
				b.ReportMetric(float64(totalBlocks)/float64(b.N), "shared_blks/op")
				b.ReportMetric(float64(totalEventReads)/float64(b.N), "event_rows/op")
			})

			b.Run("spoke_pull_link_change", func(b *testing.B) {
				b.ReportAllocs()
				var totalBlocks, totalEventReads int64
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
					ev := pgScopedRemoteEvent(b, p1, origin, child.UID, kind, payload, clock)
					beforeBlks, beforeReads := readPGStats()
					b.StartTimer()
					_, err := store.InsertRemoteEvent(ctx, p1.ID, ev)
					require.NoError(b, err)
					require.NoError(b, db.MaterializeFederatedEvents(ctx, store, p1.ID, []string{ev.EventUID}))
					b.StopTimer()
					afterBlks, afterReads := readPGStats()
					totalBlocks += afterBlks - beforeBlks
					totalEventReads += afterReads - beforeReads
					b.StartTimer()
				}
				b.ReportMetric(float64(totalBlocks)/float64(b.N), "shared_blks/op")
				b.ReportMetric(float64(totalEventReads)/float64(b.N), "event_rows/op")
			})
		})
	}
}
