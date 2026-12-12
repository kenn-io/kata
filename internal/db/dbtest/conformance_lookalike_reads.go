package dbtest

import (
	"encoding/json/jsontext"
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

func checkEffectiveCloseMessages(t *testing.T, store db.Storage) error {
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
	synced, err := create(project.ID, "closed, then reopened and closed by sync")
	if err != nil {
		return err
	}
	restated, err := create(project.ID, "closed, then reopened and closed by restatements")
	if err != nil {
		return err
	}
	elsewhere, err := create(other.ID, "closed in another project")
	if err != nil {
		return err
	}
	moved, err := create(other.ID, "closed, then moved in")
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
		{synced, "closed here before the sync"},
		{restated, "closed here before the restatements"},
		{elsewhere, "closed elsewhere"},
		{moved, "closed before the move"},
	} {
		if step.message == "" {
			if _, _, _, err := store.ReopenIssue(ctx, step.issue.ID, "worker"); err != nil {
				return fmt.Errorf("reopen %q: %w", step.issue.Title, err)
			}
			continue
		}
		if _, _, _, err := store.CloseIssue(ctx, step.issue.ID, "done", "worker", step.message, nil); err != nil {
			return fmt.Errorf("close %q: %w", step.issue.Title, err)
		}
	}
	// A provider sync changes status with issue.updated events, which carry no
	// close message and replace the close above.
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example-repository", RemoteID: "example-repository", DisplayName: "example-owner/example-repo", Config: []byte(`{}`), IntervalSeconds: 60})
	if err != nil {
		return fmt.Errorf("issue sync binding: %w", err)
	}
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: binding.SourceKey, ObjectType: "issue", ExternalID: "issue-id:123", IssueID: &synced.ID})
	if err != nil {
		return fmt.Errorf("import mapping: %w", err)
	}
	startedAt := synced.CreatedAt.Add(time.Hour)
	if _, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, startedAt, startedAt.Add(-time.Hour)); err != nil || !claimed {
		return fmt.Errorf("claim issue sync binding: claimed=%v: %w", claimed, err)
	}
	for i, status := range []string{"open", "closed"} {
		changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
			Guard:     db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: startedAt},
			MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: synced.UID, Status: status,
			Observation: db.IssueStatusObservation{Raw: &status, Version: startedAt.Add(time.Duration(i) * time.Minute)},
		})
		if err != nil || !changed {
			return fmt.Errorf("sync status %q: changed=%v: %w", status, changed, err)
		}
	}
	// So does a restatement of the issue that a hub accepted from a repeated import.
	origin, err := uid.New()
	if err != nil {
		return err
	}
	for i, status := range []string{"open", "closed"} {
		event := newRemoteEvent(t, project, &restated.UID, db.RepeatedImportEventType, "hub-actor", origin,
			time.Now().Add(time.Duration(i+1)*time.Hour).UnixMilli(),
			IssueDocument(t, restated.UID, jsontext.Value(`{"title":"`+restated.Title+`","status":"`+status+`"}`)))
		if inserted, err := store.InsertRemoteEvent(ctx, project.ID, event); err != nil || !inserted {
			return fmt.Errorf("restate as %q: inserted=%v: %w", status, inserted, err)
		}
	}
	if _, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: other.ID, ToProjectID: project.ID, IfMatchRev: moved.Revision + 1, Actor: "worker"}); err != nil {
		return fmt.Errorf("move closed issue: %w", err)
	}

	messages, err := store.EffectiveCloseMessages(ctx, project.ID,
		[]string{closed.UID, reclosed.UID, reopened.UID, open.UID, synced.UID, restated.UID, elsewhere.UID, moved.UID})
	if err != nil {
		return fmt.Errorf("effective close messages: %w", err)
	}
	assert.Equal(t, map[string]string{
		closed.UID:   "shipped the callback fix",
		reclosed.UID: "second attempt held",
		moved.UID:    "closed before the move",
	}, messages)
	empty, err := store.EffectiveCloseMessages(ctx, project.ID, nil)
	if err != nil {
		return fmt.Errorf("effective close messages for no issues: %w", err)
	}
	assert.Empty(t, empty)
	return nil
}
