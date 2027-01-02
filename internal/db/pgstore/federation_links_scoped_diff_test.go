package pgstore_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestPGLinkEndpointParserParity(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	proj, err := store.CreateProject(ctx, "pg-parser-parity")
	require.NoError(t, err)

	dbtest.RunLinkEndpointParserParity(t, func(ctx context.Context, f dbtest.LinkEndpointParserFixture) ([]string, error) {
		_, err := store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES($1,$2,$3,$4,$5,$6,'tester',$7,100,0,$8)`,
			f.EventUID, store.InstanceUID(), proj.ID, proj.Name, f.IssueUID, f.Type, string(f.Payload), strings.Repeat("a", 64))
		if err != nil {
			return nil, err
		}
		rows, err := store.QueryContext(ctx, `
			SELECT DISTINCT link_uid
			  FROM events e,
			       unnest(kata_event_link_uids(e.type, e.issue_uid, e.payload)) AS link_uid
			 WHERE e.uid = $1
			 ORDER BY link_uid`, f.EventUID)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				return nil, err
			}
			out = append(out, uid)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		// Exercise the actual production scoped link-event lookup query for every
		// expected endpoint UID (not a hand-copied predicate).
		for _, wantUID := range f.ExpectedEndpoints {
			query, args := pgstore.FederationScopedLinkEventsByUIDsQueryForTest([]int64{proj.ID}, []string{wantUID})
			qRows, err := store.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			found := false
			for qRows.Next() {
				var evUID, origin, projUID, typ, actor, payload, createdAt string
				var issueUID, relUID sql.NullString
				var hlcMS, hlcCtr int64
				if err := qRows.Scan(&evUID, &origin, &projUID, &issueUID, &relUID, &typ, &actor, &payload, &hlcMS, &hlcCtr, &createdAt); err != nil {
					_ = qRows.Close()
					return nil, err
				}
				if evUID == f.EventUID {
					found = true
					break
				}
			}
			if err := qRows.Err(); err != nil {
				_ = qRows.Close()
				return nil, err
			}
			_ = qRows.Close()
			require.True(t, found, "production scoped link lookup missed event %s (%s) for expected endpoint %s", f.EventUID, f.Type, wantUID)
		}
		return out, nil
	})
}

func TestPGScopedFederationRandomizedDifferential(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	dbtest.RunScopedFederationDifferential(t, func(t *testing.T, role db.FederationRole) dbtest.ScopedFederationDiffPair {
		t.Helper()
		ctx := t.Context()
		scoped, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, scoped.Close()) })
		full, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, full.Close()) })

		// Give full the exact same instance_uid and refresh its cached identity.
		_, err := full.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key='instance_uid'`, scoped.InstanceUID())
		require.NoError(t, err)
		require.NoError(t, full.RefreshInstanceUID(ctx))

		projA, err := scoped.CreateProject(ctx, "diff-project-a")
		require.NoError(t, err)
		projB, err := scoped.CreateProject(ctx, "diff-project-b")
		require.NoError(t, err)

		// Create twin projects with the exact same UIDs and matching bindings on full.
		fullProjA := projA
		fullProjB := projB
		require.NoError(t, full.QueryRowContext(ctx, `INSERT INTO projects(uid,name) VALUES($1,$2) RETURNING id`, projA.UID, projA.Name).Scan(&fullProjA.ID))
		require.NoError(t, full.QueryRowContext(ctx, `INSERT INTO projects(uid,name) VALUES($1,$2) RETURNING id`, projB.UID, projB.Name).Scan(&fullProjB.ID))

		bind := func(store *pgstore.Store, p db.Project) {
			if role == db.FederationRoleSpoke {
				_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
					HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "tester",
				})
				require.NoError(t, err)
			} else {
				_, err := store.EnableProjectFederation(ctx, p.ID, "tester")
				require.NoError(t, err)
			}
		}
		bind(scoped, projA)
		bind(scoped, projB)
		bind(full, fullProjA)
		bind(full, fullProjB)

		return dbtest.ScopedFederationDiffPair{
			Scoped:    scoped,
			Full:      full,
			ProjA:     projA,
			ProjB:     projB,
			FullProjA: fullProjA,
			FullProjB: fullProjB,
			DeleteEvent: func(ctx context.Context, store db.Storage, eventUID string) error {
				_, err := store.(*pgstore.Store).ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, eventUID)
				return err
			},
			InsertLocalEvent: func(ctx context.Context, store db.Storage, project db.Project, ev db.RemoteEvent) error {
				var issueUID any
				if ev.IssueUID != nil {
					issueUID = *ev.IssueUID
				}
				_, err := store.(*pgstore.Store).ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
					ev.EventUID, ev.OriginInstanceUID, project.ID, project.Name, issueUID, ev.Type, ev.Actor,
					string(ev.Payload), ev.HLCPhysicalMS, ev.HLCCounter, ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"), ev.ContentHash)
				return err
			},
			SnapshotState: snapshotPGDiffGroupState,
		}
	})
}

func snapshotPGDiffGroupState(ctx context.Context, store db.Storage, projA, projB db.Project) (dbtest.ScopedDiffState, error) {
	s := store.(*pgstore.Store)
	var state dbtest.ScopedDiffState
	rows, err := s.QueryContext(ctx, `
		SELECT i.uid, p.uid, i.title, i.status, i.deleted_at IS NOT NULL
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.project_id IN ($1, $2)
		 ORDER BY i.uid`, projA.ID, projB.ID)
	if err != nil {
		return state, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row dbtest.ScopedDiffIssue
		if err := rows.Scan(&row.UID, &row.ProjectUID, &row.Title, &row.Status, &row.Deleted); err != nil {
			return state, err
		}
		state.Issues = append(state.Issues, row)
	}
	if err := rows.Err(); err != nil {
		return state, err
	}

	linkRows, err := s.QueryContext(ctx, `
		SELECT l.from_issue_uid, l.to_issue_uid, l.type, l.author
		  FROM links l
		  JOIN issues fi ON fi.id = l.from_issue_id
		  JOIN issues ti ON ti.id = l.to_issue_id
		 WHERE fi.project_id IN ($1, $2) AND ti.project_id IN ($1, $2)
		 ORDER BY l.from_issue_uid, l.to_issue_uid, l.type, l.author`,
		projA.ID, projB.ID)
	if err != nil {
		return state, err
	}
	defer func() { _ = linkRows.Close() }()
	for linkRows.Next() {
		var row dbtest.ScopedDiffLink
		if err := linkRows.Scan(&row.FromUID, &row.ToUID, &row.Type, &row.Author); err != nil {
			return state, err
		}
		state.Links = append(state.Links, row)
	}
	return state, linkRows.Err()
}
