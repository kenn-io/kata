package sqlitestore

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestSQLiteLinkEndpointParserParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "parser-parity.db")
	d, err := Open(ctx, dbPath)
	require.NoError(t, err)
	proj, err := d.CreateProject(ctx, "parser-parity")
	require.NoError(t, err)

	var firstLinkedEventID int64
	var firstLinkedPayload string
	var firstLinkedWant []string

	dbtest.RunLinkEndpointParserParity(t, func(ctx context.Context, f dbtest.LinkEndpointParserFixture) ([]string, error) {
		res, err := d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,?,?, ?,100,0,?)`,
			f.EventUID, d.InstanceUID(), proj.ID, proj.Name, f.IssueUID, f.Type, "tester", string(f.Payload), strings.Repeat("a", 64))
		if err != nil {
			return nil, err
		}
		eventID, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		rows, err := d.QueryContext(ctx, `SELECT issue_uid FROM event_link_refs WHERE event_id=? ORDER BY issue_uid`, eventID)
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
		if firstLinkedEventID == 0 && len(f.ExpectedEndpoints) > 0 && f.Type == "issue.links_changed" {
			firstLinkedEventID = eventID
			firstLinkedPayload = string(f.Payload)
			firstLinkedWant = slices.Clone(out)
		}
		return out, nil
	})

	// Exercise the UPDATE trigger across link-bearing -> linkless -> link-bearing.
	require.NotZero(t, firstLinkedEventID)
	_, err = d.ExecContext(ctx, `UPDATE events SET type='issue.updated', payload='{}' WHERE id=?`, firstLinkedEventID)
	require.NoError(t, err)
	var afterClear int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT count(*) FROM event_link_refs WHERE event_id=?`, firstLinkedEventID).Scan(&afterClear))
	require.Zero(t, afterClear, "UPDATE trigger must clear refs when event becomes non-link")

	_, err = d.ExecContext(ctx, `UPDATE events SET type='issue.links_changed', payload=? WHERE id=?`, firstLinkedPayload, firstLinkedEventID)
	require.NoError(t, err)
	restoredRows, err := d.QueryContext(ctx, `SELECT issue_uid FROM event_link_refs WHERE event_id=? ORDER BY issue_uid`, firstLinkedEventID)
	require.NoError(t, err)
	var restored []string
	for restoredRows.Next() {
		var u string
		require.NoError(t, restoredRows.Scan(&u))
		restored = append(restored, u)
	}
	require.NoError(t, restoredRows.Err())
	require.NoError(t, restoredRows.Close())
	require.Equal(t, firstLinkedWant, restored, "UPDATE trigger must restore exact refs")

	// Capture all trigger-populated event_link_refs across the entire 150-event
	// corpus, rewind to schema 77, run the 77->78 in-place backfill, and assert
	// byte-for-byte parity between triggers and backfill.
	readAllRefs := func(store *Store) [][2]string {
		rows, err := store.QueryContext(ctx, `
			SELECT e.uid, r.issue_uid
			  FROM event_link_refs r
			  JOIN events e ON e.id = r.event_id
			 ORDER BY e.uid, r.issue_uid`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var pairs [][2]string
		for rows.Next() {
			var p [2]string
			require.NoError(t, rows.Scan(&p[0], &p[1]))
			pairs = append(pairs, p)
		}
		require.NoError(t, rows.Err())
		return pairs
	}
	wantAllRefs := readAllRefs(d)
	require.NotEmpty(t, wantAllRefs)

	_, err = d.ExecContext(ctx, `
		DROP INDEX idx_events_project_created;
		DROP INDEX idx_events_project_type_id;
		DROP TABLE federation_reset_import_mappings;
		ALTER TABLE federation_bindings DROP COLUMN replay_generation;
		DROP TRIGGER events_ai_link_refs;
		DROP TRIGGER events_au_link_refs;
		DROP TRIGGER events_ad_link_refs;
		DROP INDEX idx_events_project_events;
		DROP TABLE event_link_refs;
		UPDATE meta SET value='77' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.NoError(t, UpgradeInPlace(ctx, dbPath))
	upgraded, err := Open(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	require.Equal(t, wantAllRefs, readAllRefs(upgraded), "77->78 backfill must match triggers across full 150-event corpus")
}

func TestSQLiteScopedFederationRandomizedDifferential(t *testing.T) {
	t.Parallel()
	dbtest.RunScopedFederationDifferential(t, func(t *testing.T, role db.FederationRole) dbtest.ScopedFederationDiffPair {
		t.Helper()
		ctx := t.Context()
		scoped, projA, _ := incrementalTestStore(t)
		projB, err := scoped.CreateProject(ctx, "diff-project-b")
		require.NoError(t, err)
		if role == db.FederationRoleSpoke {
			for _, p := range []db.Project{projA, projB} {
				_, err = scoped.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
					HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "tester",
				})
				require.NoError(t, err)
			}
		} else {
			_, err = scoped.EnableProjectFederation(ctx, projB.ID, "tester")
			require.NoError(t, err)
		}
		full := cloneIncrementalStore(t, scoped)

		return dbtest.ScopedFederationDiffPair{
			Scoped:    scoped,
			Full:      full,
			ProjA:     projA,
			ProjB:     projB,
			FullProjA: projA,
			FullProjB: projB,
			DeleteEvent: func(ctx context.Context, store db.Storage, eventUID string) error {
				_, err := store.(*Store).ExecContext(ctx, `DELETE FROM events WHERE uid=?`, eventUID)
				return err
			},
			InsertLocalEvent: func(ctx context.Context, store db.Storage, project db.Project, ev db.RemoteEvent) error {
				var issueUID any
				if ev.IssueUID != nil {
					issueUID = *ev.IssueUID
				}
				_, err := store.(*Store).ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
					ev.EventUID, ev.OriginInstanceUID, project.ID, project.Name, issueUID, ev.Type, ev.Actor,
					string(ev.Payload), ev.HLCPhysicalMS, ev.HLCCounter, ev.CreatedAt.Format(sqliteTimeFormat), ev.ContentHash)
				return err
			},
			SnapshotState: snapshotSQLiteDiffGroupState,
		}
	})
}

func snapshotSQLiteDiffGroupState(ctx context.Context, store db.Storage, projA, projB db.Project) (dbtest.ScopedDiffState, error) {
	d := store.(*Store)
	var state dbtest.ScopedDiffState
	rows, err := d.QueryContext(ctx, `
		SELECT i.uid, p.uid, i.title, i.status, i.deleted_at IS NOT NULL
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		 WHERE i.project_id IN (?, ?)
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

	linkRows, err := d.QueryContext(ctx, `
		SELECT l.from_issue_uid, l.to_issue_uid, l.type, l.author
		  FROM links l
		  JOIN issues fi ON fi.id = l.from_issue_id
		  JOIN issues ti ON ti.id = l.to_issue_id
		 WHERE fi.project_id IN (?, ?) AND ti.project_id IN (?, ?)
		 ORDER BY l.from_issue_uid, l.to_issue_uid, l.type, l.author`,
		projA.ID, projB.ID, projA.ID, projB.ID)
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
