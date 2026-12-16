package dbtest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func nextClaim(store db.Storage, actor string) db.ClaimNextReadyParams {
	return db.ClaimNextReadyParams{
		Actor: actor, Now: time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC),
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: actor, ClientKind: "agent"},
	}
}

func checkClaimNextConcurrent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-queue")
	require.NoError(t, err)
	var want []int64
	for i := range 4 {
		issue, err := createFixtureIssue(ctx, store, project.ID, fmt.Sprintf("work %d", i), "author", nil)
		require.NoError(t, err)
		want = append(want, issue.ID)
	}
	type attempt struct {
		result db.ClaimResult
		err    error
	}
	var attempts [7]attempt
	var workers sync.WaitGroup
	start := make(chan struct{})
	for i := range attempts {
		workers.Go(func() {
			p := nextClaim(store, fmt.Sprintf("worker-%d", i))
			<-start
			attempts[i].result, attempts[i].err = store.ClaimNextReady(ctx, project.ID, p)
		})
	}
	close(start)
	workers.Wait()
	var got []int64
	for i, a := range attempts {
		require.NoError(t, a.err)
		if !a.result.Changed {
			require.Zero(t, a.result)
			continue
		}
		require.NotNil(t, a.result.Issue.Owner)
		require.Equal(t, fmt.Sprintf("worker-%d", i), *a.result.Issue.Owner)
		require.Len(t, a.result.Events, 1)
		require.NotContains(t, a.result.Event.Payload, "idempotency_key")
		got = append(got, a.result.Issue.ID)
	}
	require.ElementsMatch(t, want, got)
	return nil
}

func checkClaimNextSelection(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "selection")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.Filter = db.ReadyIssuesFilter{Labels: []string{"Queue", "urgent"}, ExcludeLabels: []string{"paused"}}
	add := func(title string, priority int64, labels ...string) db.Issue {
		t.Helper()
		if labels == nil {
			labels = []string{"queue", "urgent"}
		}
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "author", Priority: &priority, Labels: labels})
		require.NoError(t, err)
		return issue
	}
	first, second := add("first", 1), add("second", 3)
	blocked := add("blocked", 0)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: first.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "author"})
	require.NoError(t, err)
	for key, value := range map[string]string{"scheduled_on": `"2035-01-03"`, "someday": "true"} {
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: add(key, 0).ID, Actor: "author", Patch: map[string]jsontext.Value{key: jsontext.Value(value)}})
		require.NoError(t, err)
	}
	for _, owner := range []string{"worker", "other"} {
		_, _, _, err = store.UpdateOwner(ctx, add("owned by "+owner, 0).ID, &owner, "worker")
		require.NoError(t, err)
	}
	add("excluded", 0, "queue", "urgent", "paused")
	add("missing", 0, "queue")
	root := add("subtree root", 4)
	p.Filter.IssueScope = &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}
	scoped, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Equal(t, root.ID, scoped.Issue.ID)
	empty, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Zero(t, empty)
	p.Filter.IssueScope = nil
	for _, id := range []int64{first.ID, second.ID, 0} {
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.Equal(t, id, result.Issue.ID)
	}
	return nil
}

func checkClaimNextLeases(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "hub-project", "leased", "author", nil)
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, f.Project.ID, "author")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.Principal.AuthenticatedHost = true
	priority := int64(0)
	_, _, _, err = store.UpdatePriority(ctx, f.Issue.ID, &priority, "author")
	require.NoError(t, err)
	previous, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: f.Issue.ID, Actor: "previous", TTL: time.Hour, Now: p.Now.Add(-time.Hour)})
	require.NoError(t, err)
	lease, err := store.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: f.Project.ID, IssueRef: f.Issue.UID, Principal: p.Principal, ClaimKind: "timed", TTL: time.Hour, Now: p.Now})
	require.NoError(t, err)
	require.True(t, lease.Granted)
	other := p
	other.Principal.ClientKind = "other-host"
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	empty, err := store.ClaimNextReady(ctx, f.Project.ID, other)
	require.NoError(t, err)
	require.Zero(t, empty)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	// Allow a different holder to take the next due row, without even
	// expiring the assignment on the skipped one.
	next, err := createFixtureIssue(ctx, store, f.Project.ID, "next", "author", nil)
	require.NoError(t, err)
	other.Principal = p.Principal
	other.Principal.HolderInstanceUID = mustUID(t)
	result, err := store.ClaimNextReady(ctx, f.Project.ID, other)
	require.NoError(t, err)
	require.Equal(t, next.ID, result.Issue.ID)
	unchanged, err := store.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, previous.Issue, unchanged)
	// The exact holder is eligible immediately.
	result, err = store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Equal(t, f.Issue.ID, result.Issue.ID)
	timed, err := createFixtureIssue(ctx, store, f.Project.ID, "timed", "author", nil)
	require.NoError(t, err)
	lease, err = store.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: f.Project.ID, IssueRef: timed.UID, Principal: p.Principal, ClaimKind: "timed", TTL: time.Hour, Now: p.Now})
	require.NoError(t, err)
	require.True(t, lease.Granted)
	other.Now = p.Now.Add(time.Hour)
	result, err = store.ClaimNextReady(ctx, f.Project.ID, other)
	require.NoError(t, err)
	require.Equal(t, timed.ID, result.Issue.ID)
	return nil
}

func checkClaimNextRollback(t *testing.T, store db.Storage, b Backend) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "rollback", "expired", "author", nil)
	require.NoError(t, err)
	_, err = createFixtureIssue(ctx, store, f.Project.ID, "fallback", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	priority := int64(0)
	_, _, _, err = store.UpdatePriority(ctx, f.Issue.ID, &priority, "author")
	require.NoError(t, err)
	previous, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: f.Issue.ID, Actor: "previous", TTL: time.Hour, Now: p.Now.Add(-time.Hour)})
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	// Install inside the transaction so rollback also removes the fault.
	fenced := db.WithTransactionFence(ctx, func(ctx context.Context, tx db.Transaction) error {
		stmt := `CREATE TRIGGER reject_assignment BEFORE INSERT ON events WHEN NEW.type='issue.assigned' BEGIN SELECT RAISE(FAIL,'reject assignment'); END`
		if b.Name == "postgres" {
			if _, err := tx.ExecContext(ctx, `CREATE FUNCTION reject_assignment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'reject assignment'; END $$`); err != nil {
				return err
			}
			stmt = `CREATE TRIGGER reject_assignment BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.type='issue.assigned') EXECUTE FUNCTION reject_assignment()`
		}
		_, err := tx.ExecContext(ctx, stmt)
		return err
	})
	result, err := store.ClaimNextReady(fenced, f.Project.ID, p)
	if b.Name == "postgres" {
		require.ErrorContains(t, err, "SQLSTATE P0001")
	} else {
		require.ErrorContains(t, err, "reject assignment")
	}
	require.Empty(t, result.Events)
	current, err := store.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, previous.Issue, current)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	result, err = store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Equal(t, f.Issue.ID, result.Issue.ID)
	require.Len(t, result.Events, 2)
	return nil
}

func checkClaimNextReceipts(t *testing.T, store db.Storage, b Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "receipts")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL = time.Hour
	p.IdempotencyKeyDigest = db.ClaimNextReadyKeyDigest(project.UID, "retry-key")
	p.IdempotencyFingerprint = "fingerprint"
	since := time.Now().Add(-7 * 24 * time.Hour)
	lookup := func(key string, cutoff time.Time) *db.IdempotencyMatch {
		t.Helper()
		match, err := store.LookupIssueMutationIdempotency(ctx, project.ID, "issue.assigned", key, cutoff)
		require.NoError(t, err)
		return match
	}
	empty, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Zero(t, empty)
	require.Nil(t, lookup(p.IdempotencyKeyDigest, since))
	issue, err := createFixtureIssue(ctx, store, project.ID, "expired", "author", nil)
	require.NoError(t, err)
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "previous", TTL: time.Hour, Now: p.Now.Add(-time.Hour)})
	require.NoError(t, err)
	result, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.NotNil(t, result.PreviousOwner)
	require.NotNil(t, result.Issue.AssignmentExpiresOn)
	require.Equal(t, "previous", *result.PreviousOwner)
	require.Equal(t, p.Now.Add(p.TTL), *result.Issue.AssignmentExpiresOn)
	require.Len(t, result.Events, 2)
	require.Equal(t, "issue.assignment_expired", result.Events[0].Type)
	require.NotContains(t, result.Events[0].Payload, "idempotency_key")
	require.Same(t, &result.Events[1], result.Event)
	require.Equal(t, "issue.assigned", result.Event.Type)
	require.Nil(t, lookup("retry-key", since))
	require.Nil(t, lookup(p.IdempotencyKeyDigest, result.Event.CreatedAt.Add(time.Second)))
	// A newer, imported event with the same key cannot shadow the local one.
	remote := newRemoteEvent(t, project, &issue.UID, "issue.assigned", "worker", mustUID(t), result.Event.HLCPhysicalMS+1, jsontext.Value(result.Event.Payload))
	remote.CreatedAt = result.Event.CreatedAt
	remote.ContentHash = remoteEventHash(t, remote)
	inserted, err := store.InsertRemoteEvent(ctx, project.ID, remote)
	require.NoError(t, err)
	require.True(t, inserted)
	// Materialized replicas can have a local row ID too. Origin must still
	// exclude this receipt, independently of the detached row case below.
	_, err = store.(db.Transaction).ExecContext(ctx, `UPDATE events SET issue_id=$1 WHERE uid=$2`, issue.ID, remote.EventUID)
	require.NoError(t, err)
	other := "other"
	_, _, _, err = store.UpdateOwner(ctx, issue.ID, &other, "author")
	require.NoError(t, err)
	match := lookup(p.IdempotencyKeyDigest, since)
	require.NotNil(t, match)
	require.Equal(t, issue.UID, match.IssueUID)
	require.Equal(t, result.Event.UID, match.Event.UID)
	require.Equal(t, p.IdempotencyFingerprint, match.Fingerprint)
	require.NoError(t, b.DetachEventIssueID(ctx, store, result.Event.ID))
	require.Nil(t, lookup(p.IdempotencyKeyDigest, since))
	return nil
}

func checkClaimNextContinuity(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "continuity", "work", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL = time.Hour
	first, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	check := func(after int64, owner string, want bool) {
		t.Helper()
		changed, err := store.AssignmentChangedAfter(ctx, f.Issue.UID, owner, after)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: f.Issue.ID, Title: new("edited"), Actor: "author"})
	require.NoError(t, err)
	renewal, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: f.Issue.ID, Actor: p.Actor, TTL: p.TTL, Now: p.Now.Add(time.Minute)})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewal.Event.Type)
	check(first.Event.ID, p.Actor, false)
	_, release, _, err := store.UpdateOwner(ctx, f.Issue.ID, nil, p.Actor)
	require.NoError(t, err)
	check(first.Event.ID, p.Actor, true)
	second, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	check(release.ID, p.Actor, true)
	check(second.Event.ID, p.Actor, false)
	_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: f.Issue.ID, Owner: new("other"), Actor: "author"})
	require.NoError(t, err)
	check(second.Event.ID, p.Actor, true)
	// A repeated import may close the issue without replacing its owner.
	for i, payload := range []string{`{"owner":"other"}`, `{"owner":"other","status":"closed"}`, `{"owner":null}`} {
		before, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		event := newRemoteEvent(t, f.Project, &f.Issue.UID, db.RepeatedImportEventType, "author",
			mustUID(t), edit.HLCPhysicalMS+int64(i)+1, IssueDocument(t, f.Issue.UID, jsontext.Value(payload)))
		_, err = store.InsertRemoteEvent(ctx, f.Project.ID, event)
		require.NoError(t, err)
		check(before, "other", i != 0)
	}
	return nil
}

func checkClaimNextLifecycle(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "lifecycle", "work", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL = time.Hour
	claim, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	check := func(after int64, action string) {
		t.Helper()
		changed, err := store.AssignmentChangedAfter(ctx, f.Issue.UID, p.Actor, after)
		require.NoError(t, err)
		assert.True(t, changed, "%s must interrupt the claim", action)
	}
	_, closed, _, err := store.CloseIssue(ctx, f.Issue.ID, "done", p.Actor, "", nil)
	require.NoError(t, err)
	check(claim.Event.ID, "close")
	issue, reopened, _, err := store.ReopenIssue(ctx, f.Issue.ID, p.Actor)
	require.NoError(t, err)
	check(closed.ID, "reopen")

	// Moving away and back must count even without an explicit owner write.
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	for _, target := range []int64{other.ID, f.Project.ID} {
		moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: issue.ID, FromProjectID: issue.ProjectID, ToProjectID: target,
			IfMatchRev: issue.Revision, Actor: p.Actor,
		})
		require.NoError(t, err)
		issue = moved.Issue
	}
	check(reopened.ID, "round trip between projects")
	return nil
}

func checkClaimNextAuthorRewrite(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "rewrite-project", "work", "author", nil)
	require.NoError(t, err)
	other, err := createIssueFixture(ctx, store, "other-project", "work", "author", nil)
	require.NoError(t, err)
	rewrite := func(projectID int64, from, to string) {
		t.Helper()
		result, err := store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
			ProjectID: projectID, Actor: "operator", From: from, To: to,
		})
		require.NoError(t, err)
		require.True(t, result.Changed)
	}
	p := nextClaim(store, "alice")
	claim, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	check := func(want bool) {
		t.Helper()
		changed, err := store.AssignmentChangedAfter(ctx, f.Issue.UID, p.Actor, claim.Event.ID)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
	rewrite(other.Project.ID, "author", "editor")
	check(false)
	rewrite(f.Project.ID, "alice", "bob")
	rewrite(f.Project.ID, "bob", "alice")
	check(true)

	// A new claim survives earlier rewrites, but any later project rewrite counts.
	_, _, _, err = store.UpdateOwner(ctx, f.Issue.ID, nil, p.Actor)
	require.NoError(t, err)
	claim, err = store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	check(false)
	rewrite(f.Project.ID, "author", "editor")
	check(true)
	return nil
}

func checkClaimNextMergedReceipts(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	target, err := createIssueFixture(ctx, store, "target-project", "original", "author", nil)
	require.NoError(t, err)
	source, err := createIssueFixture(ctx, store, "source-project", "incoming", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.IdempotencyFingerprint = "fingerprint"
	// Claim the source last so its newer event would shadow the target's.
	for _, project := range []db.Project{target.Project, source.Project} {
		p.IdempotencyKeyDigest = db.ClaimNextReadyKeyDigest(project.UID, "same-key")
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.True(t, result.Changed)
	}
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: source.Project.ID, TargetProjectID: target.Project.ID, Actor: "operator",
	})
	require.NoError(t, err)
	digest := db.ClaimNextReadyKeyDigest(target.Project.UID, "same-key")
	match, err := store.LookupIssueMutationIdempotency(ctx, target.Project.ID, "issue.assigned", digest, time.Now().Add(-7*24*time.Hour))
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, target.Issue.UID, match.IssueUID)
	return nil
}

func checkClaimNextAuthority(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "spoke-project", "work", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	revoked := errors.New("project access revoked")
	denied := db.WithProjectAccessTransactionCheck(ctx, func(_ context.Context, _ db.Transaction, uid string) error {
		require.Equal(t, f.Project.UID, uid)
		return revoked
	})
	_, err = store.ClaimNextReady(denied, f.Project.ID, p)
	require.ErrorIs(t, err, revoked)
	archived, err := store.CreateProject(ctx, "archived")
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archived.ID, Actor: "author"})
	require.NoError(t, err)
	_, err = store.ClaimNextReady(ctx, archived.ID, p)
	require.ErrorIs(t, err, db.ErrNotFound)

	binding := db.FederationBinding{ProjectID: f.Project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: f.Project.UID, Enabled: true}
	for _, push := range []bool{false, true} {
		binding.PushEnabled = push
		if push {
			binding.Actor = "worker"
		}
		_, err = store.UpsertFederationBinding(ctx, binding)
		require.NoError(t, err)
		_, err = store.ClaimNextReady(ctx, f.Project.ID, p)
		if push {
			require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
		} else {
			require.ErrorIs(t, err, db.ErrFederatedReadOnly)
			require.NotErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
		}
	}
	binding.Enabled = false
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	result, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Equal(t, f.Issue.ID, result.Issue.ID)
	return nil
}
