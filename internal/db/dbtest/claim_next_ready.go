package dbtest

import (
	"encoding/json/jsontext"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func nextClaim(store db.Storage, actor string) db.ClaimNextReadyParams {
	return db.ClaimNextReadyParams{
		Actor: actor, Now: time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC),
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: actor, ClientKind: "agent"},
	}
}

func checkClaimNextAfterMerge(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p := nextClaim(store, "worker")
	p.IdempotencyKey = "run"
	p.TTL = time.Hour
	claim := func(name string) db.Project {
		t.Helper()
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = createFixtureIssue(ctx, store, project.ID, name, "author", nil)
		require.NoError(t, err)
		p.IdempotencyFingerprint = project.UID
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.True(t, result.Changed)
		return project
	}
	target, source := claim("target"), claim("source")
	_, err := store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: source.ID, TargetProjectID: target.ID, Actor: "operator"})
	require.NoError(t, err)
	p.IdempotencyFingerprint = target.UID
	replay, err := store.ClaimNextReady(ctx, target.ID, p)
	require.NoError(t, err)
	require.False(t, replay.Changed)
	require.Equal(t, "target", replay.Issue.Title)
	return nil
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
	run := func(keyed bool) {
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
				if keyed {
					p = nextClaim(store, "shared-worker")
					p.IdempotencyKey = "shared"
					p.IdempotencyFingerprint = "same-request"
					p.TTL = time.Hour
				}
				<-start
				attempts[i].result, attempts[i].err = store.ClaimNextReady(ctx, project.ID, p)
			})
		}
		close(start)
		workers.Wait()
		if keyed {
			var claimed []int64
			var uid string
			for _, a := range attempts {
				require.NoError(t, a.err)
				if a.result.Changed {
					claimed = append(claimed, a.result.Issue.ID)
					uid = a.result.Issue.UID
				}
			}
			require.Len(t, claimed, 1)
			for _, a := range attempts {
				if !a.result.Changed {
					require.Equal(t, "same-request", a.result.ReplayFingerprint)
					require.Equal(t, uid, a.result.Issue.UID)
				}
			}
			_, _, _, err = store.UpdateOwner(ctx, claimed[0], nil, "shared-worker")
			require.NoError(t, err)
			return
		}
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
	}
	run(true)
	run(false)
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
