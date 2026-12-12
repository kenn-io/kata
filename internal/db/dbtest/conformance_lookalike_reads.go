package dbtest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkLiveClaimsByIssues(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "live-claims-project")
	if err != nil {
		return err
	}
	other, err := store.CreateProject(ctx, "live-claims-other-project")
	if err != nil {
		return err
	}
	create := func(projectID int64, title string) (db.Issue, error) {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "worker"})
		return issue, err
	}
	held, err := create(project.ID, "held work")
	if err != nil {
		return err
	}
	released, err := create(project.ID, "released work")
	if err != nil {
		return err
	}
	unclaimed, err := create(project.ID, "unclaimed work")
	if err != nil {
		return err
	}
	elsewhere, err := create(other.ID, "work in another project")
	if err != nil {
		return err
	}
	instanceUID, err := uid.New()
	if err != nil {
		return err
	}
	principal := db.ClaimPrincipal{HolderInstanceUID: instanceUID, Holder: "alice", ClientKind: "agent"}
	now := time.Date(2026, 7, 15, 20, 0, 0, 0, time.UTC)
	for _, target := range []db.Issue{held, released, elsewhere} {
		if _, err := store.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: target.ProjectID, IssueRef: target.UID, Principal: principal, ClaimKind: "hard", Now: now,
		}); err != nil {
			return fmt.Errorf("acquire claim on %q: %w", target.Title, err)
		}
	}
	if _, err := store.ReleaseClaim(ctx, db.ReleaseClaimParams{
		ProjectID: project.ID, IssueRef: released.UID, Principal: principal, Reason: "done", Now: now.Add(time.Second),
	}); err != nil {
		return fmt.Errorf("release claim: %w", err)
	}

	claims, err := store.LiveClaimsByIssues(ctx, project.ID,
		[]int64{held.ID, released.ID, unclaimed.ID, elsewhere.ID, held.ID + 1_000_000})
	if err != nil {
		return fmt.Errorf("live claims by issues: %w", err)
	}
	if assert.Len(t, claims, 1) {
		assert.Equal(t, "alice", claims[held.ID].Holder)
		assert.Equal(t, held.UID, claims[held.ID].IssueUID)
		assert.Equal(t, "hard", claims[held.ID].ClaimKind)
	}
	empty, err := store.LiveClaimsByIssues(ctx, project.ID, nil)
	if err != nil {
		return fmt.Errorf("live claims for no issues: %w", err)
	}
	assert.Empty(t, empty)
	return nil
}

func checkLatestCloseMessages(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "close-messages-project")
	if err != nil {
		return err
	}
	other, err := store.CreateProject(ctx, "close-messages-other-project")
	if err != nil {
		return err
	}
	create := func(projectID int64, title string) (db.Issue, error) {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "worker"})
		return issue, err
	}
	closeWith := func(issue db.Issue, message string) error {
		_, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "worker", message, nil)
		return err
	}
	closed, err := create(project.ID, "closed once")
	if err != nil {
		return err
	}
	reclosed, err := create(project.ID, "closed twice")
	if err != nil {
		return err
	}
	reopened, err := create(project.ID, "closed then reopened")
	if err != nil {
		return err
	}
	open, err := create(project.ID, "never closed")
	if err != nil {
		return err
	}
	elsewhere, err := create(other.ID, "closed in another project")
	if err != nil {
		return err
	}
	for _, step := range []struct {
		issue   db.Issue
		message string // empty reopens
	}{
		{closed, "shipped the callback fix"},
		{reclosed, "first attempt"},
		{reclosed, ""},
		{reclosed, "second attempt held"},
		{reopened, "closed too early"},
		{reopened, ""},
		{elsewhere, "closed elsewhere"},
	} {
		if step.message == "" {
			if _, _, _, err := store.ReopenIssue(ctx, step.issue.ID, "worker"); err != nil {
				return fmt.Errorf("reopen %q: %w", step.issue.Title, err)
			}
			continue
		}
		if err := closeWith(step.issue, step.message); err != nil {
			return fmt.Errorf("close %q: %w", step.issue.Title, err)
		}
	}

	messages, err := store.LatestCloseMessages(ctx, project.ID,
		[]string{closed.UID, reclosed.UID, reopened.UID, open.UID, elsewhere.UID})
	if err != nil {
		return fmt.Errorf("latest close messages: %w", err)
	}
	assert.Equal(t, map[string]string{
		closed.UID:   "shipped the callback fix",
		reclosed.UID: "second attempt held",
	}, messages)
	empty, err := store.LatestCloseMessages(ctx, project.ID, nil)
	if err != nil {
		return fmt.Errorf("latest close messages for no issues: %w", err)
	}
	assert.Empty(t, empty)
	return nil
}
