package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/uid"
)

// A later, unrelated link push must replay the same edges as a full rebuild.
func checkFederationLinkHistory(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	hub, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, hub.ID, "tester")
	require.NoError(t, err)
	outside, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	id := func() string { u, err := uid.New(); require.NoError(t, err); return u }
	short := func(u string) string { v, err := shortid.Derive(u, 10); require.NoError(t, err); return v }
	origin := id()
	clock := int64(9000000000000)
	// Seed retained history directly, including legacy non-array links that
	// current ingest need not accept.
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	record := func(project db.Project, u, kind, payload string) {
		t.Helper()
		clock++
		var subject *string
		if u != "" {
			subject = &u
		}
		event := newRemoteEvent(t, project, subject, kind, "writer", origin, clock, jsontext.Value(payload))
		_, err := q.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, event.EventUID, origin, project.ID, project.Name, subject, kind, event.Actor, payload, clock, event.HLCCounter, event.ContentHash, event.CreatedAt.Format(db.EventTimestampFormat))
		require.NoError(t, err)
	}
	document := func(u, links string) string {
		if links != "" {
			links = `,"links":` + links
		}
		return fmt.Sprintf(`{"uid":%q,"issue_uid":%q,"short_id":%q,"metadata":{},"title":"history","body":"retain me","author":"writer","status":"open","created_at":"2026-05-23T12:00:00.000Z","updated_at":"2026-05-23T12:00:00.000Z"%s}`, u, u, short(u), links)
	}
	create := func(u, links string) { record(hub, u, "issue.created", document(u, links)) }
	move := func(u string, from, to db.Project, links string) {
		record(to, u, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`, u, from.UID, to.UID, short(u), short(u), document(u, links)))
	}
	child, parent, other, late := id(), id(), id(), id()
	create(child, "")
	create(parent, fmt.Sprintf(`[{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"writer"}]`, child))
	create(other, "null")
	blocks := fmt.Sprintf(`[{"type":"blocks","to_issue_uid":%q,"author":"original"}]`, late)
	seeded, empty, known, returned := id(), id(), id(), id()
	move(seeded, outside, hub, blocks)
	move(empty, outside, hub, "[]")
	create(known, "[]")
	move(known, hub, outside, "")
	move(known, outside, hub, blocks)
	create(returned, blocks)
	move(returned, hub, outside, "")
	record(outside, returned, "issue.snapshot", document(returned, "[]"))
	move(returned, outside, hub, blocks)
	record(hub, "", "project.author_rewritten", `{"from":"writer","to":"editor"}`)
	require.NoError(t, store.MaterializeFederatedProject(ctx, hub.ID))
	issue := func(u string) db.Issue {
		t.Helper()
		i, err := store.IssueByUID(ctx, u, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "history", i.Title)
		require.Equal(t, "retain me", i.Body)
		return i
	}
	push := func(from, to, kind, typ string) {
		t.Helper()
		clock++
		payload := fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":%q}`, from, from, to, typ)
		if kind == "issue.unlinked" {
			payload = fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"link_from_uid":%[1]q,"link_to_uid":%[2]q,"type":%[3]q}`, from, to, typ)
		}
		event := newRemoteEvent(t, hub, &from, kind, "member", origin, clock, jsontext.Value(payload))
		result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: hub.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: clock, Event: event}}})
		require.NoError(t, err)
		require.EqualValues(t, 1, result.Accepted)
	}
	check := func(u, target, typ, author string) {
		t.Helper()
		links, err := store.LinksByIssue(ctx, issue(u).ID)
		require.NoError(t, err)
		if target == "" {
			require.Empty(t, links)
			return
		}
		require.Len(t, links, 1)
		require.Equal(t, u, links[0].FromIssueUID)
		require.Equal(t, target, links[0].ToIssueUID)
		require.Equal(t, typ, links[0].Type)
		require.Equal(t, author, links[0].Author)
	}
	push(parent, other, "issue.linked", "blocks")
	check(child, parent, "parent", "editor")
	check(seeded, "", "", "")
	create(late, "")
	require.NoError(t, store.MaterializeFederatedProject(ctx, hub.ID))
	push(child, other, "issue.linked", "parent")
	check(child, other, "parent", "member")
	push(child, other, "issue.unlinked", "parent")
	push(other, parent, "issue.linked", "blocks")
	for pass := range 2 {
		if pass == 1 {
			require.NoError(t, store.MaterializeFederatedProject(ctx, hub.ID))
		}
		check(child, "", "", "")
		check(seeded, late, "blocks", "original")
		for _, u := range []string{empty, known, returned} {
			check(u, "", "", "")
		}
	}
	shared := NewRelaySharedAccessFixture(t, store)
	push(parent, other, "issue.unlinked", "blocks")
	link, err := store.LinkByEndpoints(ctx, shared.Issues[0].ID, shared.Issues[1].ID, "blocks")
	require.NoError(t, err)
	require.Equal(t, "member", link.Author)
	// A non-array is not a link-free document. Full validation still rejects it.
	create(id(), "{}")
	push(other, parent, "issue.unlinked", "blocks")
	check(seeded, late, "blocks", "original")
	require.ErrorIs(t, store.MaterializeFederatedProject(ctx, hub.ID), db.ErrFederationIngestValidation)
	return nil
}
