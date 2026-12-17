package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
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
					require.NotNil(t, a.result.Receipt)
					require.Equal(t, uid, a.result.Receipt.IssueUID)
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

func checkClaimNextReceipts(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "receipts")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL = time.Hour
	p.IdempotencyKey = "empty"
	p.IdempotencyFingerprint = "fingerprint"
	cursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	empty, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Zero(t, empty)
	issue, err := createFixtureIssue(ctx, store, project.ID, "expired", "author", nil)
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	page, err := store.EventsAfter(ctx, db.EventsAfterParams{AfterID: cursor, ProjectID: project.ID, Limit: 1, ExcludeNextClaimReceipts: true})
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "issue.created", page[0].Type)
	replay, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.False(t, replay.Changed)
	require.NotNil(t, replay.Receipt)
	require.Empty(t, replay.Receipt.IssueUID)
	require.Equal(t, p.IdempotencyFingerprint, replay.Receipt.Fingerprint)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	p.IdempotencyKey = "retry-key"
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
	require.NotContains(t, result.Event.Payload, "idempotency_key")
	_, err = store.(db.Transaction).ExecContext(ctx, `UPDATE events SET created_at=$1 WHERE type='project.next_claim_resolved'`, time.Now().UTC().Add(-30*24*time.Hour).Format("2006-01-02T15:04:05.000Z"))
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	_, err = createFixtureIssue(ctx, store, project.ID, "other", "author", nil)
	require.NoError(t, err)
	replay, err = store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.False(t, replay.Changed)
	require.NotNil(t, replay.Receipt)
	require.Equal(t, issue.UID, replay.Receipt.IssueUID)
	require.Equal(t, result.Event.UID, replay.Receipt.AssignmentEventUID)
	require.False(t, replay.AssignmentCurrent)
	p.IdempotencyKey = ""
	before, err = store.MaxEventID(ctx)
	require.NoError(t, err)
	keyless, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.True(t, keyless.Changed)
	after, err = store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before+1, after)
	return nil
}

func checkClaimNextMergedReceipts(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	target, err := createIssueFixture(ctx, store, "target-project", "original", "author", nil)
	require.NoError(t, err)
	source, err := createIssueFixture(ctx, store, "source-project", "incoming", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	// Neither a newer receipt nor a rewrite in the source may affect the target.
	p.TTL = time.Hour
	for _, project := range []db.Project{target.Project, source.Project} {
		p.IdempotencyKey = "same-key"
		p.IdempotencyFingerprint = project.UID
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.True(t, result.Changed)
	}
	_, err = store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
		ProjectID: source.Project.ID, From: p.Actor, To: "another", Actor: "operator",
	})
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: source.Project.ID, TargetProjectID: target.Project.ID, Actor: "operator",
	})
	require.NoError(t, err)
	p.IdempotencyFingerprint = target.Project.UID
	replay, err := store.ClaimNextReady(ctx, target.Project.ID, p)
	require.NoError(t, err)
	require.NotNil(t, replay.Receipt)
	require.Equal(t, p.IdempotencyFingerprint, replay.Receipt.Fingerprint)
	require.Equal(t, target.Issue.UID, replay.Receipt.IssueUID)
	require.True(t, replay.AssignmentCurrent)
	require.False(t, replay.Changed)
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

func checkClaimNextEmpty(t *testing.T, store db.Storage, b Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "empty-project")
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	if b.Name == "sqlite" {
		writer := b.OpenSame(t, store).(interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		})
		tx, err := writer.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "UPDATE projects SET id=id WHERE id=?", project.ID)
		require.NoError(t, err)
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := store.ClaimNextReady(probe, project.ID, nextClaim(store, "worker"))
	require.NoError(t, err)
	require.Zero(t, result)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	return nil
}

func checkClaimNextSchedule(t *testing.T, store db.Storage, b Backend) error {
	// At UTC+14 midnight the written date is still tomorrow in UTC.
	midnight := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	for i, tc := range []struct {
		value string
		due   time.Time
	}{
		{"2026-09-17", midnight},
		{"2026-09-17[Pacific/Kiritimati]", midnight},
		{"2026-09-17T00:01", midnight.Add(time.Minute)},
		{"2026-09-17T00:01[Pacific/Kiritimati]", midnight.Add(time.Minute)},
		{"2026-09-17T00:00:01", midnight.Add(time.Second)},
		{"2026-09-17T00:00:01[Pacific/Kiritimati]", midnight.Add(time.Second)},
		{"2026-09-16T10:00:00Z", midnight},
		{"2026-09-16T10:00:00.123Z", midnight.Add(123 * time.Millisecond)},
	} {
		t.Run(tc.value, func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, store, fmt.Sprintf("schedule-%d", i), "scheduled", "worker", nil)
			require.NoError(t, err)
			_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: f.Issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(fmt.Sprintf("%q", tc.value)),
			}})
			require.NoError(t, err)
			p := nextClaim(store, "worker")
			p.Filter.DefaultTimezone = "Pacific/Kiritimati"
			p.Filter.AllowedIssueIDs = []int64{f.Issue.ID}
			// Check the SQL candidate boundary separately from the exact due
			// instant. The cutoff first reaches the written date one second
			// after the previous UTC midnight.
			date, err := time.Parse(time.DateOnly, tc.value[:len(time.DateOnly)])
			require.NoError(t, err)
			for seconds := range 2 {
				at := date.Add(-24*time.Hour + time.Duration(seconds)*time.Second)
				checkCandidates := func(query string, args []any) {
					t.Helper()
					var count int
					err := store.(db.Transaction).QueryRowContext(ctx, "SELECT count(*) FROM ("+query+") AS candidates", args...).Scan(&count)
					require.NoError(t, err)
					require.Equal(t, seconds, count)
				}
				checkCandidates(b.ReadyQuery(ctx, f.Project.ID, p.ReadyFilter(at), at))
				checkCandidates(b.ReadyGlobalQuery(ctx, p.ReadyFilter(at), at))
			}
			for _, at := range []time.Time{tc.due.Add(-time.Millisecond), tc.due} {
				p.Now = at
				issues, err := store.ReadyIssues(ctx, f.Project.ID, 1, p.ReadyFilter(at))
				require.NoError(t, err)
				global, err := store.ReadyIssuesGlobal(ctx, 1, p.ReadyFilter(at))
				require.NoError(t, err)
				require.Equal(t, len(issues), len(global))
				result, err := store.ClaimNextReady(ctx, f.Project.ID, p)
				require.NoError(t, err)
				if at.Before(tc.due) {
					require.Empty(t, issues)
					require.Zero(t, result)
				} else {
					require.Len(t, issues, 1)
					require.Equal(t, f.Issue.UID, global[0].UID)
					require.Equal(t, f.Issue.UID, result.Issue.UID)
				}
			}
		})
	}
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "schedule-project")
	require.NoError(t, err)
	q := store.(db.Transaction)
	seed := `WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n<1000)
 INSERT INTO issues(uid,project_id,short_id,title,author,priority,metadata)
 SELECT printf('%026d',n),$1,printf('%06d',n),'parked','worker',0,'{"scheduled_on":"2036-01-01"}' FROM numbers`
	if b.Name == "postgres" {
		seed = `INSERT INTO issues(uid,project_id,short_id,title,author,priority,metadata)
 SELECT lpad(n::text,26,'0'),$1,lpad(n::text,6,'0'),'parked','worker',0,'{"scheduled_on":"2036-01-01"}' FROM generate_series(1,1000) n`
	}
	_, err = q.ExecContext(ctx, seed, project.ID)
	require.NoError(t, err)
	due, err := createFixtureIssue(ctx, store, project.ID, "due", "worker", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	filter := db.ReadyIssuesFilter{PriorityFirst: true, Unowned: true, At: p.Now}
	query, args := b.ReadyQuery(ctx, project.ID, filter, p.Now)
	var count int
	require.NoError(t, q.QueryRowContext(ctx, "SELECT count(*) FROM ("+query+") AS candidates", args...).Scan(&count))
	require.Equal(t, 1, count)
	issues, err := store.ReadyIssues(ctx, project.ID, 0, filter)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.Equal(t, due.UID, issues[0].UID)
	result, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Equal(t, due.UID, result.Issue.UID)
	return nil
}

func checkClaimNextContinuity(t *testing.T, store db.Storage) error {
	for _, change := range []string{"move", "move-purge", "rewrite"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, store, change+"-project", "work", "author", nil)
			require.NoError(t, err)
			p := nextClaim(store, "alice")
			p.TTL, p.IdempotencyKey = time.Hour, "original"
			first, err := store.ClaimNextReady(ctx, f.Project.ID, p)
			require.NoError(t, err)
			require.NotNil(t, first.Event)
			require.NotNil(t, first.Issue.AssignmentExpiresOn)
			rewrite := func(from, to string) {
				t.Helper()
				_, err := store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
					ProjectID: f.Project.ID, From: from, To: to, Actor: "operator",
				})
				require.NoError(t, err)
			}
			rewrite("author", "alice")
			rewrite("alice", "alice")
			replay, err := store.ClaimNextReady(ctx, f.Project.ID, p)
			require.NoError(t, err)
			require.True(t, replay.AssignmentCurrent)
			checkReplica := func(current bool) {
				t.Helper()
				snapshot, err := store.NextClaimAssignment(ctx, f.Project.UID, f.Issue.UID, first.Event.UID)
				require.NoError(t, err)
				require.Equal(t, replay.Issue, snapshot.Issue)
				require.Equal(t, current, snapshot.AssignmentCurrent)
			}
			checkReplica(true)
			if change == "move" || change == "move-purge" {
				other, err := store.CreateProject(ctx, change+"-other")
				require.NoError(t, err)
				for _, dest := range []int64{other.ID, f.Project.ID} {
					current, err := store.IssueByID(ctx, f.Issue.ID)
					require.NoError(t, err)
					_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
						IssueID: current.ID, FromProjectID: current.ProjectID, ToProjectID: dest, IfMatchRev: current.Revision, Actor: "operator",
					})
					require.NoError(t, err)
				}
				if change == "move-purge" {
					// The departure belongs to the other project. Only the
					// return to the original project survives its purge.
					_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: other.ID, Actor: "operator"})
					require.NoError(t, err)
					_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: other.ID, Actor: "operator"})
					require.NoError(t, err)
				}
			} else {
				rewrite("alice", "bob")
				rewrite("bob", "alice")
			}
			replay, err = store.ClaimNextReady(ctx, f.Project.ID, p)
			require.NoError(t, err)
			require.NotNil(t, replay.Receipt)
			require.Equal(t, first.Event.UID, replay.Receipt.AssignmentEventUID)
			require.Equal(t, first.Issue.Owner, replay.Issue.Owner)
			require.Equal(t, first.Issue.AssignmentExpiresOn, replay.Issue.AssignmentExpiresOn)
			require.True(t, replay.Issue.AssignmentExpiresOn.After(p.Now))
			require.False(t, replay.AssignmentCurrent)
			checkReplica(false)
		})
	}
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "example-project", "work", "author", nil)
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL = time.Hour
	p.IdempotencyKey = "first"
	p.IdempotencyFingerprint = "request"
	first, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.True(t, first.Changed)
	renewed, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{Actor: p.Actor, IssueID: f.Issue.ID, TTL: 2 * time.Hour, Now: p.Now})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
	replay, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, replay.Issue.AssignmentExpiresOn)
	require.True(t, replay.AssignmentCurrent)
	_, _, _, err = store.UpdateOwner(ctx, f.Issue.ID, nil, p.Actor)
	require.NoError(t, err)
	second := p
	second.IdempotencyKey = "second"
	reclaimed, err := store.ClaimNextReady(ctx, f.Project.ID, second)
	require.NoError(t, err)
	require.True(t, reclaimed.Changed)
	replay, err = store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Equal(t, reclaimed.Issue.Owner, replay.Issue.Owner)
	require.False(t, replay.AssignmentCurrent)
	require.Equal(t, first.Event.UID, replay.Receipt.AssignmentEventUID)
	return nil
}

func checkClaimNextReceiptVersion(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.IdempotencyKey = "key"
	p.IdempotencyFingerprint = "request"
	_, err = store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{db.NextClaimResolved}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, events, 1)
	_, err = store.(db.Transaction).ExecContext(ctx, `UPDATE events SET created_at='2000-01-01T00:00:00.000Z', payload=$1 WHERE id=$2`, fmt.Sprintf(`{"version":999,"project_uid":"%s","idempotency_key":"key","idempotency_fingerprint":"request"}`, project.UID), events[0].ID)
	require.NoError(t, err)
	_, err = store.ClaimNextReady(ctx, project.ID, p)
	require.ErrorContains(t, err, "unsupported next claim receipt version 999")
	return nil
}

func checkClaimNextRetention(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "receipt-retention")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.IdempotencyFingerprint = "request"
	p.TTL = time.Hour
	claim := func(key string) db.ClaimResult {
		t.Helper()
		p.IdempotencyKey = key
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		return result
	}
	receipts := func() []db.Event {
		t.Helper()
		rows, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{db.NextClaimResolved}, Limit: 100})
		require.NoError(t, err)
		return rows
	}
	_, err = createFixtureIssue(ctx, store, project.ID, "first", "author", nil)
	require.NoError(t, err)
	first := claim("claimed")
	require.True(t, first.Changed)
	for i := range db.NextClaimPruneBatch {
		require.False(t, claim(fmt.Sprint(i)).Changed)
	}
	require.False(t, claim("expired").Changed)
	require.False(t, claim("recent").Changed)
	rows := receipts()
	require.Len(t, rows, db.NextClaimPruneBatch+3)
	expired, recent := rows[len(rows)-2], rows[len(rows)-1]
	age := func(days int) string {
		return time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02T15:04:05.000Z")
	}
	_, err = store.(db.Transaction).ExecContext(ctx, `UPDATE events SET created_at=CASE WHEN id=$1 THEN $2 ELSE $3 END
		WHERE project_id=$4 AND type='project.next_claim_resolved'`, recent.ID, age(6), age(8), project.ID)
	require.NoError(t, err)
	second, err := createFixtureIssue(ctx, store, project.ID, "second", "author", nil)
	require.NoError(t, err)
	require.NotNil(t, claim("recent").Receipt, "recent empty result still replays")
	require.Len(t, receipts(), len(rows), "replay does not run cleanup")
	// The requested key lies beyond the first cleanup batch.
	require.Equal(t, second.UID, claim("expired").Issue.UID)
	remaining := receipts()
	require.Len(t, remaining, 4)
	require.Equal(t, expired.ID, remaining[1].ID)
	require.Equal(t, first.Issue.UID, claim("claimed").Issue.UID)
	require.Equal(t, second.UID, claim("expired").Issue.UID)
	// A direct pull from an expired receipt must still reach the next event.
	page, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: rows[1].ID, Limit: 1, Features: db.SupportedEventFeatures})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, expired.UID, page.Events[0].UID)
	claim("empty")
	remaining = receipts()
	require.Len(t, remaining, 4)
	require.Equal(t, recent.ID, remaining[1].ID)
	require.NotNil(t, claim("recent").Receipt)
	return nil
}

func checkClaimNextDelayedOwnership(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := createIssueFixture(ctx, store, "hub-project", "work", "author", nil)
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, f.Project.ID, "author")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.TTL, p.IdempotencyKey = time.Hour, "selection"
	p.Principal.AuthenticatedHost = true
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: f.Issue.ID, Actor: p.Actor, TTL: time.Hour, Now: p.Now.Add(-time.Hour)})
	require.NoError(t, err)
	claim, err := store.ClaimNextReady(ctx, f.Project.ID, p)
	require.NoError(t, err)
	require.Len(t, claim.Events, 2)
	require.Equal(t, "issue.assignment_expired", claim.Events[0].Type)
	require.Equal(t, "issue.assigned", claim.Events[1].Type)

	const spoke = "00000000000000000000000006"
	ingest := func(id int64, event db.RemoteEvent) {
		t.Helper()
		result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: f.Project.ID, SpokeInstanceUID: spoke, BoundActor: p.Actor,
			Events: []db.FederationIngestEvent{{SourceEventID: id, Event: event}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, result.Accepted)
	}
	check := func(current bool) {
		t.Helper()
		replay, err := store.ClaimNextReady(ctx, f.Project.ID, p)
		require.NoError(t, err)
		require.NotNil(t, replay.Receipt)
		require.Equal(t, claim.Event.UID, replay.Receipt.AssignmentEventUID)
		if current {
			require.Equal(t, claim.Issue.Owner, replay.Issue.Owner)
			require.Equal(t, claim.Issue.AssignmentExpiresOn, replay.Issue.AssignmentExpiresOn)
		}
		require.Equal(t, current, replay.AssignmentCurrent)
		caughtUp, err := store.NextClaimAssignment(ctx, f.Project.UID, f.Issue.UID, claim.Event.UID)
		require.NoError(t, err)
		require.Equal(t, current, caughtUp.AssignmentCurrent)
		require.Equal(t, replay.Issue, caughtUp.Issue)
	}
	// The release arrives last. Its HLC ties the assignment, but the spoke's
	// smaller origin UID places it before the assignment in fold order.
	clock := claim.Event.HLCPhysicalMS
	release := jsontext.Value(`{"owner":null,"previous_owner":"worker"}`)
	older := newRemoteEvent(t, f.Project, &f.Issue.UID, "issue.unassigned", p.Actor, spoke, clock, release)
	older.HLCCounter = claim.Event.HLCCounter
	older.ContentHash = remoteEventHash(t, older)
	ingest(1, older)
	check(true)
	// A later expiry for the old lease cannot expire the new one, even for the same owner.
	ingest(2, newRemoteEvent(t, f.Project, &f.Issue.UID, "issue.assignment_expired", p.Actor, spoke, clock+1, jsontext.Value(claim.Events[0].Payload)))
	check(true)
	ingest(3, newRemoteEvent(t, f.Project, &f.Issue.UID, "issue.unassigned", p.Actor, spoke, clock+2, release))
	check(false)
	return nil
}

func checkClaimNextFold(t *testing.T, store db.Storage) error {
	p := nextClaim(store, "worker")
	p.TTL, p.IdempotencyKey = time.Hour, "selection"
	p.Principal.AuthenticatedHost = true
	const layout = "2006-01-02T15:04:05.000Z"
	expiry := p.Now.Add(p.TTL).Format(layout)
	later := p.Now.Add(2 * p.TTL).Format(layout)
	lease := func(owner, until string) string {
		return fmt.Sprintf(`{"owner":%q,"assignment_expires_on":%q}`, owner, until)
	}
	original := lease(p.Actor, expiry)
	other := lease("other", expiry)
	// Restore the original values after every interruption. A comparison
	// against only the final projection cannot distinguish these histories.
	for i, tc := range []struct {
		name, kind, payload string
		current             bool
	}{
		{"snapshot owner", "issue.snapshot", other, false},
		{"snapshot lease", "issue.snapshot", lease(p.Actor, later), false},
		{"unchanged snapshot", "issue.snapshot", original, true},
		{"creation", "issue.created", other, false},
		{"restatement", db.RepeatedImportEventType, other, false},
		{"update owner", "issue.updated", other, false},
		{"update lease", "issue.updated", `{"assignment_expires_on":null}`, false},
		{"status only", "issue.updated", `{"status":"closed"}`, true},
		{"assignment", "issue.assigned", other, false},
		{"rewrite", "project.author_rewritten", `{"project_uid":%q,"from":"worker","to":"other"}`, false},
		{"release", "issue.unassigned", `{"owner":null}`, false},
		{"expiry", "issue.assignment_expired", fmt.Sprintf(`{"previous_owner":"worker","assignment_expires_on":%q}`, expiry), false},
		{"renewal", "issue.assignment_renewed", fmt.Sprintf(`{"owner":"worker","old_assignment_expires_on":%q,"assignment_expires_on":%q}`, expiry, later), true},
		{"stale renewal", "issue.assignment_renewed", fmt.Sprintf(`{"owner":"worker","old_assignment_expires_on":%q,"assignment_expires_on":%q}`, later, later), true},
		{"close", "issue.closed", `{"reason":"done"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, store, fmt.Sprintf("hub-project-%d", i), "work", p.Actor, nil)
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, f.Project.ID, p.Actor)
			require.NoError(t, err)
			claim, err := store.ClaimNextReady(ctx, f.Project.ID, p)
			require.NoError(t, err)
			require.NotNil(t, claim.Event)
			insert := func(offset int64, kind, body string) db.Issue {
				t.Helper()
				payload := jsontext.Value(body)
				if kind == "issue.snapshot" || kind == "issue.created" || kind == db.RepeatedImportEventType {
					payload = IssueDocument(t, f.Issue.UID, payload)
				}
				issueUID := &f.Issue.UID
				if kind == "project.author_rewritten" {
					issueUID = nil
					payload = jsontext.Value(fmt.Sprintf(body, f.Project.UID))
				}
				event := newRemoteEvent(t, f.Project, issueUID, kind, p.Actor, "00000000000000000000000006", claim.Event.HLCPhysicalMS+offset, payload)
				inserted, err := store.InsertRemoteEvent(ctx, f.Project.ID, event)
				require.NoError(t, err)
				require.True(t, inserted)
				require.NoError(t, store.MaterializeFederatedProject(ctx, f.Project.ID))
				current, err := store.IssueByID(ctx, f.Issue.ID)
				require.NoError(t, err)
				return current
			}
			current := insert(1, tc.kind, tc.payload)
			if !tc.current {
				if current.Owner != nil && *current.Owner == p.Actor {
					require.NotEqual(t, claim.Issue.AssignmentExpiresOn, current.AssignmentExpiresOn)
				}
				current = insert(2, "issue.snapshot", original)
			}
			require.Equal(t, claim.Issue.Owner, current.Owner)
			want := expiry
			if tc.name == "renewal" {
				want = later
			}
			require.NotNil(t, current.AssignmentExpiresOn)
			require.Equal(t, want, current.AssignmentExpiresOn.Format(layout))
			replay, err := store.ClaimNextReady(ctx, f.Project.ID, p)
			require.NoError(t, err)
			require.NotNil(t, replay.Receipt)
			require.Equal(t, claim.Event.UID, replay.Receipt.AssignmentEventUID)
			require.Equal(t, current.Owner, replay.Issue.Owner)
			require.Equal(t, current.AssignmentExpiresOn, replay.Issue.AssignmentExpiresOn)
			require.Equal(t, tc.current, replay.AssignmentCurrent)
			replica, err := store.NextClaimAssignment(ctx, f.Project.UID, f.Issue.UID, claim.Event.UID)
			require.NoError(t, err)
			require.Equal(t, tc.current, replica.AssignmentCurrent)
			require.Equal(t, replay.RenewalEventUID, replica.RenewalEventUID)
			if tc.name == "renewal" {
				require.NotEmpty(t, replay.RenewalEventUID)
			} else {
				require.Empty(t, replay.RenewalEventUID)
			}
		})
	}
	return nil
}
