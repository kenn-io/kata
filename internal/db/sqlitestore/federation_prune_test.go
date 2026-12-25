package sqlitestore

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv/sqlcount"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestDeleteUnreferencedFederatedIssues(t *testing.T) {
	t.Cleanup(CountStatementsForTest())
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	project, err := d.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := d.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	newIssue := func(title string) db.Issue {
		t.Helper()
		issue, event, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		exec(`DELETE FROM events WHERE id = ?`, event.ID)
		return issue
	}
	request := func(issue db.Issue) db.PendingClaimRequest {
		t.Helper()
		pending, err := d.EnqueuePendingClaim(ctx, db.PendingClaimParams{
			ProjectID: project.ID, IssueRef: issue.UID, ClaimKind: "hard", Now: time.Now().UTC(),
			Principal: db.ClaimPrincipal{HolderInstanceUID: d.InstanceUID(), Holder: "worker", ClientKind: "cli"},
		})
		require.NoError(t, err)
		return pending
	}
	prune := func(issues ...db.Issue) (int64, []db.FederationProjectReset) {
		t.Helper()
		candidates := map[string]int64{}
		for _, issue := range issues {
			candidates[issue.UID] = issue.ID
		}
		var statements sqlcount.Counter
		pruneCtx, resets := feddb.WithFederationMoveResetCapture(statements.Context(ctx))
		tx, err := d.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		require.NoError(t, deleteUnreferencedFederatedIssues(pruneCtx, tx, candidates))
		require.NoError(t, tx.Commit())
		return statements.Count(), resets.Resets
	}
	remaining := func() []string {
		t.Helper()
		issues, err := d.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
		require.NoError(t, err)
		titles := make([]string, 0, len(issues))
		for _, issue := range issues {
			titles = append(titles, issue.Title)
		}
		return titles
	}

	hasEvent := newIssue("has event")
	_, _, err = d.CreateComment(ctx, db.CreateCommentParams{IssueID: hasEvent.ID, Author: "worker", Body: "Keep"})
	require.NoError(t, err)
	relatedEvent := newIssue("has related event")
	eventUID, err := katauid.New()
	require.NoError(t, err)
	exec(`INSERT INTO events(uid,origin_instance_uid,project_id,project_name,related_issue_id,related_issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
VALUES(?,?,?,?,?,?,'issue.links_changed','worker','{}',1,0,printf('%064d',0))`,
		eventUID, d.InstanceUID(), project.ID, project.Name, relatedEvent.ID, relatedEvent.UID)
	pending := newIssue("has pending request")
	request(pending)
	released := newIssue("has released claim")
	claimUID, err := katauid.New()
	require.NoError(t, err)
	exec(`INSERT INTO issue_claims(claim_uid,project_id,issue_id,issue_uid,holder,holder_instance_uid,claim_kind,acquired_at,released_at)
VALUES(?,?,?,?,'worker',?,'hard','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z')`,
		claimUID, project.ID, released.ID, released.UID, d.InstanceUID())
	referenced := []db.Issue{hasEvent, relatedEvent, pending, released}
	kept := []string{"has event", "has related event", "has pending request", "has released claim"}
	notCandidate := newIssue("not a candidate")

	_, resets := prune()
	require.Empty(t, resets)
	_, resets = prune(referenced...)
	require.Empty(t, resets, "keeping every issue must not reset clients")
	require.ElementsMatch(t, append(kept, notCandidate.Title), remaining())

	one, resets := prune(newIssue("stale"))
	require.Len(t, resets, 1)
	require.Equal(t, project.ID, resets[0].ProjectID)

	rejected := newIssue("has rejected request")
	require.NoError(t, d.RejectPendingClaim(ctx, request(rejected).RequestUID, "denied", time.Now().UTC()))
	stale := append([]db.Issue{rejected}, referenced...)
	for i := range 20 {
		stale = append(stale, newIssue(fmt.Sprintf("stale %d", i)))
	}
	many, resets := prune(stale...)
	require.Len(t, resets, 1)
	require.Equal(t, one, many, "statement count must not grow with stale issues")
	require.ElementsMatch(t, append(kept, notCandidate.Title), remaining())
	var requests int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT count(*) FROM pending_claim_requests`).Scan(&requests))
	require.Equal(t, 1, requests, "only the pending request survives")
}
