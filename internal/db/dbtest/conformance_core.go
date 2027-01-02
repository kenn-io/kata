package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

func checkProjectAliases(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	first, err := store.CreateProject(ctx, "first-alias-project")
	if err != nil {
		return fmt.Errorf("create first alias project: %w", err)
	}
	second, err := store.CreateProject(ctx, "second-alias-project")
	if err != nil {
		return fmt.Errorf("create second alias project: %w", err)
	}
	alias, err := store.AttachAlias(ctx, first.ID, "example-workspace", "local")
	if err != nil {
		return fmt.Errorf("attach alias: %w", err)
	}
	assert.Equal(t, first.ID, alias.ProjectID)
	assert.Equal(t, "example-workspace", alias.AliasIdentity)
	assert.Equal(t, "local", alias.AliasKind)
	_, err = store.AttachAlias(ctx, second.ID, alias.AliasIdentity, alias.AliasKind)
	assert.ErrorIs(t, err, db.ErrAliasExists)

	byID, err := store.AliasByID(ctx, alias.ID)
	if err != nil {
		return fmt.Errorf("alias by ID: %w", err)
	}
	byIdentity, err := store.AliasByIdentity(ctx, alias.AliasIdentity)
	if err != nil {
		return fmt.Errorf("alias by identity: %w", err)
	}
	assert.Equal(t, alias, byID)
	assert.Equal(t, alias, byIdentity)

	latest, ok, err := store.LatestAliasForProject(ctx, first.ID)
	if err != nil {
		return fmt.Errorf("latest alias: %w", err)
	}
	assert.True(t, ok)
	assert.Equal(t, db.AliasRow{Identity: alias.AliasIdentity, Kind: alias.AliasKind}, latest)

	if err := store.ReassignAlias(ctx, alias.ID, second.ID); err != nil {
		return fmt.Errorf("reassign alias: %w", err)
	}
	firstAliases, err := store.ProjectAliases(ctx, first.ID)
	if err != nil {
		return fmt.Errorf("list first aliases: %w", err)
	}
	assert.Empty(t, firstAliases)
	secondAliases, err := store.ProjectAliases(ctx, second.ID)
	if err != nil {
		return fmt.Errorf("list second aliases: %w", err)
	}
	require.Len(t, secondAliases, 1)
	assert.Equal(t, second.ID, secondAliases[0].ProjectID)

	batched, err := store.BatchProjectAliases(ctx)
	if err != nil {
		return fmt.Errorf("batch project aliases: %w", err)
	}
	assert.Empty(t, batched[first.ID])
	assert.Equal(t, secondAliases, batched[second.ID])

	scopedAliases, err := store.BatchProjectAliases(db.WithAuthorizedProjects(ctx, []string{first.UID}))
	if err != nil {
		return fmt.Errorf("scoped batch project aliases: %w", err)
	}
	assert.Empty(t, scopedAliases)

	_, err = store.AliasByID(ctx, alias.ID+100000)
	assert.ErrorIs(t, err, db.ErrNotFound)
	resetID, err := store.HardDeleteProject(ctx, first.ID)
	if err != nil {
		return fmt.Errorf("hard delete empty project: %w", err)
	}
	assert.Positive(t, resetID)
	_, err = store.ProjectByID(ctx, first.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkLifecycle(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()

	instanceUID := store.InstanceUID()
	if !uid.Valid(instanceUID) {
		return fmt.Errorf("invalid instance UID %q", instanceUID)
	}
	if store.Path() == "" {
		return errors.New("empty storage path")
	}
	version, err := store.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("schema version: %w", err)
	}
	assert.Equal(t, db.CurrentSchemaVersion(), version)

	if err := store.RefreshInstanceUID(ctx); err != nil {
		return fmt.Errorf("refresh instance UID: %w", err)
	}
	assert.Equal(t, instanceUID, store.InstanceUID())

	var calls int
	marker := errors.New("operation stopped")
	err = store.RetryTransient(ctx, func() error {
		calls++
		return marker
	})
	assert.ErrorIs(t, err, marker)
	assert.Equal(t, 1, calls)
	return nil
}

func checkInstanceCreatedAt(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()

	createdAt, err := store.InstanceCreatedAt(ctx)
	if err != nil {
		return fmt.Errorf("instance created at: %w", err)
	}
	assert.WithinDuration(t, time.Now(), createdAt, time.Hour, "a fresh instance records its creation time")

	// NewInstance keeps the target identity, so it keeps the target's creation time too.
	sourceCreatedAt := "2020-01-02T03:04:05Z"
	if err := store.ImportReplay(ctx, []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: ReplayInstanceUID},
		&db.MetaKV{Key: db.MetaKeyInstanceCreatedAt, Value: sourceCreatedAt},
	}, db.ImportOptions{NewInstance: true}); err != nil {
		return fmt.Errorf("new-instance replay: %w", err)
	}
	got, err := store.InstanceCreatedAt(ctx)
	if err != nil {
		return err
	}
	assert.True(t, createdAt.Equal(got), "new-instance replay kept %v, want %v", got, createdAt)

	// A restored identity carries the source's creation time.
	if err := store.ImportReplay(ctx, []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: ReplayInstanceUID},
		&db.MetaKV{Key: db.MetaKeyInstanceCreatedAt, Value: sourceCreatedAt},
	}, db.ImportOptions{}); err != nil {
		return fmt.Errorf("restore replay: %w", err)
	}
	assert.Equal(t, ReplayInstanceUID, store.InstanceUID())
	got, err = store.InstanceCreatedAt(ctx)
	if err != nil {
		return err
	}
	assert.Equal(t, time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC), got.UTC())

	// A restored identity without one has no install age, never a fresh one.
	legacyInstanceUID, err := uid.New()
	if err != nil {
		return err
	}
	if err := store.ImportReplay(ctx, []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: legacyInstanceUID},
	}, db.ImportOptions{}); err != nil {
		return fmt.Errorf("legacy restore replay: %w", err)
	}
	assert.Equal(t, legacyInstanceUID, store.InstanceUID())
	got, err = store.InstanceCreatedAt(ctx)
	if err != nil {
		return err
	}
	assert.True(t, got.IsZero(), "restored identity without a creation time read %v", got)

	// A target without a creation time keeps none when a new-instance replay
	// supplies the source's.
	if err := store.ImportReplay(ctx, []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: ReplayInstanceUID},
		&db.MetaKV{Key: db.MetaKeyInstanceCreatedAt, Value: sourceCreatedAt},
	}, db.ImportOptions{NewInstance: true}); err != nil {
		return fmt.Errorf("legacy new-instance replay: %w", err)
	}
	assert.Equal(t, legacyInstanceUID, store.InstanceUID())
	got, err = store.InstanceCreatedAt(ctx)
	if err != nil {
		return err
	}
	assert.True(t, got.IsZero(), "new-instance replay gave a legacy target creation time %v", got)
	return nil
}

func checkProjects(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()

	_, err := store.CreateProject(ctx, db.SystemProjectName)
	assert.Error(t, err)
	_, err = store.CreateProjectWithUID(ctx, "invalid-uid-project", "not-a-ulid")
	assert.Error(t, err)
	_, err = store.CreateProjectWithUID(ctx, "reserved-uid-project", db.SystemProjectUID)
	assert.Error(t, err)

	projects, err := store.ListProjects(ctx)
	if err != nil {
		return fmt.Errorf("list fresh projects: %w", err)
	}
	assert.Empty(t, projects)

	alpha, err := store.CreateProjectWithUID(ctx, "alpha-project", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	if err != nil {
		return fmt.Errorf("create project with UID: %w", err)
	}
	assert.Equal(t, "alpha-project", alpha.Name)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", alpha.UID)

	beta, createdEvent, err := store.CreateProjectAndEvent(ctx, "beta-project", "user-a")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	assert.Equal(t, "project.created", createdEvent.Type)
	assert.Equal(t, "user-a", createdEvent.Actor)
	assert.Equal(t, beta.ID, createdEvent.ProjectID)
	if !uid.Valid(beta.UID) {
		return fmt.Errorf("invalid generated project UID %q", beta.UID)
	}

	byID, err := store.ProjectByID(ctx, alpha.ID)
	if err != nil {
		return fmt.Errorf("project by ID: %w", err)
	}
	byName, err := store.ProjectByName(ctx, alpha.Name)
	if err != nil {
		return fmt.Errorf("project by name: %w", err)
	}
	byUID, err := store.ProjectByUID(ctx, alpha.UID)
	if err != nil {
		return fmt.Errorf("project by UID: %w", err)
	}
	for _, got := range []db.Project{byID, byName, byUID} {
		assert.Equal(t, alpha.ID, got.ID)
		assert.Equal(t, alpha.Name, got.Name)
		assert.Equal(t, alpha.UID, got.UID)
	}
	beginner, ok := store.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	require.True(t, ok)
	tx, err := beginner.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin project lookup: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	byUIDTx, err := store.ProjectByUIDTx(ctx, tx, alpha.UID)
	require.NoError(t, err)
	assert.Equal(t, alpha, byUIDTx)
	_, err = store.ProjectByUIDTx(ctx, tx, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	assert.ErrorIs(t, err, db.ErrNotFound)
	listedTx, err := store.ListProjectsIncludingArchivedTx(ctx, tx)
	require.NoError(t, err)
	require.Len(t, listedTx, 2)
	assert.Equal(t, []string{alpha.UID, beta.UID}, []string{listedTx[0].UID, listedTx[1].UID})
	require.NoError(t, tx.Rollback())

	renamed, renamedEvent, changed, err := store.RenameProjectAndEvent(ctx, beta.ID, "renamed-project", "user-a")
	if err != nil {
		return fmt.Errorf("rename project: %w", err)
	}
	require.True(t, changed)
	require.NotNil(t, renamedEvent)
	assert.Equal(t, "project.renamed", renamedEvent.Type)
	assert.Equal(t, "user-a", renamedEvent.Actor)
	assert.Equal(t, beta.ID, renamed.ID)
	assert.Equal(t, "renamed-project", renamed.Name)
	_, renamedEvent, changed, err = store.RenameProjectAndEvent(ctx, beta.ID, "renamed-project", "user-a")
	if err != nil {
		return fmt.Errorf("repeat project rename: %w", err)
	}
	assert.False(t, changed)
	assert.Nil(t, renamedEvent)

	includingArchived, err := store.ProjectByNameIncludingArchived(ctx, alpha.Name)
	if err != nil {
		return fmt.Errorf("project by name including archived: %w", err)
	}
	assert.Equal(t, alpha.ID, includingArchived.ID)

	projects, err = store.ListProjectsIncludingArchived(ctx)
	if err != nil {
		return fmt.Errorf("list projects including archived: %w", err)
	}
	require.Len(t, projects, 2)
	assert.Equal(t, []string{"alpha-project", "renamed-project"}, []string{projects[0].Name, projects[1].Name})

	_, err = store.ProjectByUID(ctx, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.ProjectByID(ctx, alpha.ID+100000)
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.ProjectByName(ctx, "missing-project")
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.RenameProject(ctx, alpha.ID+100000, "missing-project")
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkIssueEventAtomicity(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "event-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	before, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event before create: %w", err)
	}

	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "persist issue and event",
		Body:      "both rows commit together",
		Author:    "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	assert.Equal(t, "issue.created", event.Type)
	require.NotNil(t, event.IssueID)
	assert.Equal(t, issue.ID, *event.IssueID)
	require.NotNil(t, event.IssueUID)
	assert.Equal(t, issue.UID, *event.IssueUID)

	byID, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("issue by ID: %w", err)
	}
	byUID, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	if err != nil {
		return fmt.Errorf("issue by UID: %w", err)
	}
	byShortID, err := store.IssueByShortID(ctx, project.ID, issue.ShortID, db.IncludeDeletedNo)
	if err != nil {
		return fmt.Errorf("issue by short ID: %w", err)
	}
	for _, got := range []db.Issue{byID, byUID, byShortID} {
		assert.Equal(t, issue.ID, got.ID)
		assert.Equal(t, issue.UID, got.UID)
		assert.Equal(t, issue.ShortID, got.ShortID)
		assert.Equal(t, issue.Title, got.Title)
	}

	events, err := store.EventsAfter(ctx, db.EventsAfterParams{AfterID: before, ProjectID: project.ID, Limit: 10})
	if err != nil {
		return fmt.Errorf("events after create: %w", err)
	}
	require.Len(t, events, 1)
	assert.Equal(t, event.UID, events[0].UID)
	filteredEvents, err := store.EventsAfter(ctx, db.EventsAfterParams{
		AfterID: before, ProjectID: project.ID, IssueUID: issue.UID,
		Types: []string{"issue.created"}, Limit: 10,
	})
	if err != nil {
		return fmt.Errorf("filter events by issue and type: %w", err)
	}
	require.Len(t, filteredEvents, 1)
	assert.Equal(t, event.UID, filteredEvents[0].UID)
	filteredEvents, err = store.EventsAfter(ctx, db.EventsAfterParams{
		AfterID: before, ProjectID: project.ID, IssueUID: issue.UID,
		Types: []string{"issue.updated"}, Limit: 10,
	})
	if err != nil {
		return fmt.Errorf("filter events by absent type: %w", err)
	}
	assert.Empty(t, filteredEvents)

	afterCreate, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event after create: %w", err)
	}
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID + 100000,
		Title:     "must roll back",
		Author:    "conformance-agent",
	})
	assert.Error(t, err)
	afterFailure, maxErr := store.MaxEventID(ctx)
	if maxErr != nil {
		return fmt.Errorf("max event after failed create: %w", maxErr)
	}
	assert.Equal(t, afterCreate, afterFailure)

	issues, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	require.Len(t, issues, 1)
	assert.Equal(t, issue.UID, issues[0].UID)
	return nil
}

func checkIdempotency(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "idempotency-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	since := time.Now().Add(-time.Minute)
	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID:              project.ID,
		Title:                  "idempotent issue",
		Author:                 "conformance-agent",
		IdempotencyKey:         "request-1",
		IdempotencyFingerprint: "fingerprint-1",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}

	match, err := store.LookupIdempotency(ctx, project.ID, "request-1", since)
	if err != nil {
		return fmt.Errorf("lookup idempotency: %w", err)
	}
	require.NotNil(t, match)
	assert.Equal(t, issue.ID, match.IssueID)
	assert.Equal(t, issue.ShortID, match.IssueShortID)
	assert.Equal(t, event.UID, match.Event.UID)
	assert.Equal(t, "fingerprint-1", match.Fingerprint)

	missing, err := store.LookupIdempotency(ctx, project.ID, "request-2", since)
	if err != nil {
		return fmt.Errorf("lookup missing idempotency key: %w", err)
	}
	assert.Nil(t, missing)

	comment, commentEvent, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, Author: "conformance-agent", Body: "idempotent comment",
		IdempotencyKey: "comment-request-1", IdempotencyFingerprint: "comment-fingerprint-1",
	})
	if err != nil {
		return fmt.Errorf("create comment: %w", err)
	}
	commentMatch, err := store.LookupCommentIdempotency(ctx, issue.UID, "comment-request-1", since)
	if err != nil {
		return fmt.Errorf("lookup comment idempotency: %w", err)
	}
	require.NotNil(t, commentMatch)
	assert.Equal(t, comment.UID, commentMatch.Comment.UID)
	assert.Equal(t, issue.UID, commentMatch.IssueUID)
	assert.Equal(t, commentEvent.UID, commentMatch.Event.UID)
	assert.Equal(t, "comment-fingerprint-1", commentMatch.Fingerprint)
	missingComment, err := store.LookupCommentIdempotency(ctx, issue.UID, "comment-request-2", since)
	if err != nil {
		return fmt.Errorf("lookup missing comment idempotency key: %w", err)
	}
	assert.Nil(t, missingComment)

	closeFingerprint := strings.Repeat("a", 64)
	closed, closeEvents, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: issue.ID, Reason: "wontfix", Actor: "conformance-agent",
		Message:        "Recorded the reason for stopping this conformance task.",
		IdempotencyKey: "close-request-1", IdempotencyFingerprint: closeFingerprint,
		IfMatchRev: new(issue.Revision),
	})
	if err != nil {
		return fmt.Errorf("guarded close: %w", err)
	}
	assert.True(t, changed)
	assert.Equal(t, "closed", closed.Status)
	require.NotEmpty(t, closeEvents)
	var closePayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(closeEvents[0].Payload), &closePayload))
	assert.NotContains(t, closePayload, "actor_subject")
	for _, tc := range []struct {
		name, subject, want string
	}{
		{"valid", " subject / exact ", " subject / exact "},
		{"invalid UTF-8", "bad\xff", ""},
		{"NUL", "nul\x00x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "close subject", Author: "conformance-agent",
			})
			require.NoError(t, err)
			_, events, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
				IssueID: issue.ID, Reason: "wontfix", Actor: "conformance-agent", ActorSubject: tc.subject,
			})
			require.NoError(t, err)
			require.True(t, changed)
			require.NotEmpty(t, events)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
			if tc.want == "" {
				assert.NotContains(t, payload, "actor_subject")
			} else {
				assert.Equal(t, tc.want, payload["actor_subject"])
			}
		})
	}
	closeMatch, err := store.LookupIssueMutationIdempotency(
		ctx, project.ID, "issue.closed", "close-request-1", since)
	if err != nil {
		return fmt.Errorf("lookup close idempotency: %w", err)
	}
	require.NotNil(t, closeMatch)
	assert.Equal(t, issue.ID, closeMatch.IssueID)
	assert.Equal(t, closeEvents[0].UID, closeMatch.Event.UID)
	assert.Equal(t, closeFingerprint, closeMatch.Fingerprint)

	projectGuardIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "project-pinned close", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create project-pinned close issue: %w", err)
	}
	_, _, _, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: projectGuardIssue.ID, ExpectedProjectID: project.ID + 9999,
		Reason: "wontfix", Actor: "conformance-agent",
	})
	if !errors.Is(err, db.ErrIssueProjectChanged) {
		return fmt.Errorf("project-pinned close returned %v, want issue project changed", err)
	}
	projectGuardIssue, err = store.IssueByID(ctx, projectGuardIssue.ID)
	if err != nil {
		return fmt.Errorf("read project-pinned close issue: %w", err)
	}
	assert.Equal(t, "open", projectGuardIssue.Status)

	staleIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "stale close guard", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create stale close issue: %w", err)
	}
	if _, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: staleIssue.ID, Actor: "conformance-agent",
		Patch: map[string]jsontext.Value{"work.state": jsontext.Value(`"ready"`)},
	}); err != nil {
		return fmt.Errorf("advance close revision: %w", err)
	}
	_, _, _, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: staleIssue.ID, Reason: "wontfix", Actor: "conformance-agent",
		IfMatchRev: new(staleIssue.Revision),
	})
	conflict, ok := errors.AsType[*db.RevisionConflictError](err)
	if !ok || conflict == nil {
		return fmt.Errorf("guarded close returned %v, want revision conflict", err)
	}
	assert.Equal(t, staleIssue.Revision+1, conflict.CurrentRevision)
	if _, _, _, err := store.CloseIssueWithEvents(
		ctx, staleIssue.ID, "wontfix", "conformance-agent", "stopped", nil,
	); err != nil {
		return fmt.Errorf("close after revision conflict: %w", err)
	}
	_, _, _, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: staleIssue.ID, Reason: "wontfix", Actor: "conformance-agent",
		IfMatchRev: new(staleIssue.Revision),
	})
	conflict, ok = errors.AsType[*db.RevisionConflictError](err)
	if !ok || conflict == nil {
		return fmt.Errorf("guarded closed-issue retry returned %v, want revision conflict", err)
	}
	assert.Equal(t, staleIssue.Revision+2, conflict.CurrentRevision)

	nulRelease, err := store.AcquireIdempotencyLock(ctx, 0, "issue-uid\x00comment-request")
	if err != nil {
		return fmt.Errorf("acquire idempotency lock containing NUL: %w", err)
	}
	if err := nulRelease(); err != nil {
		return fmt.Errorf("release idempotency lock containing NUL: %w", err)
	}

	releaseFirst, err := store.AcquireIdempotencyLock(ctx, project.ID, "serialized-request")
	if err != nil {
		return fmt.Errorf("acquire first idempotency lock: %w", err)
	}
	firstReleased := false
	defer func() {
		if !firstReleased {
			_ = releaseFirst()
		}
	}()
	type lockResult struct {
		release func() error
		err     error
	}
	second := make(chan lockResult, 1)
	lockCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	go func() {
		release, err := store.AcquireIdempotencyLock(lockCtx, project.ID, "serialized-request")
		second <- lockResult{release: release, err: err}
	}()
	select {
	case result := <-second:
		if result.release != nil {
			_ = result.release()
		}
		return errors.New("second idempotency lock acquired before first release")
	case <-time.After(100 * time.Millisecond):
	}
	if err := releaseFirst(); err != nil {
		return fmt.Errorf("release first idempotency lock: %w", err)
	}
	firstReleased = true
	select {
	case result := <-second:
		if result.err != nil {
			return fmt.Errorf("acquire second idempotency lock: %w", result.err)
		}
		if err := result.release(); err != nil {
			return fmt.Errorf("release second idempotency lock: %w", err)
		}
	case <-lockCtx.Done():
		return errors.New("second idempotency lock did not acquire after first release")
	}
	return nil
}

func checkConcurrentUniqueness(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			_, err := store.CreateProject(ctx, "one-name")
			results <- err
		}()
	}
	ready.Wait()
	close(start)

	var successes int
	var firstErr error
	for range 2 {
		if err := <-results; err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		successes++
	}
	if successes == 0 {
		return fmt.Errorf("both concurrent creates failed: %w", firstErr)
	}
	assert.Equal(t, 1, successes)

	projects, err := store.ListProjects(ctx)
	if err != nil {
		return fmt.Errorf("list projects: %w", err)
	}
	require.Len(t, projects, 1)
	assert.Equal(t, "one-name", projects[0].Name)
	return nil
}

func checkPurgeReset(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "purge-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "purge me",
		Author:    "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	if _, err := store.PurgeIssue(ctx, issue.ID, "conformance-agent", nil); err != nil {
		return fmt.Errorf("purge issue: %w", err)
	}

	reset, err := store.PurgeResetCheck(ctx, 0, project.ID)
	if err != nil {
		return fmt.Errorf("purge reset check: %w", err)
	}
	assert.Positive(t, reset)
	afterReset, err := store.PurgeResetCheck(ctx, reset, project.ID)
	if err != nil {
		return fmt.Errorf("purge reset check at cursor: %w", err)
	}
	assert.Zero(t, afterReset)

	_, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)
	purgeRecords, err := CollectExport(store.ExportPurgeLog(ctx, db.ExportFilter{ProjectID: &project.ID}))
	if err != nil {
		return err
	}
	require.Len(t, purgeRecords, 1)
	assert.Equal(t, issue.UID, *purgeRecords[0].IssueUID)
	assert.Equal(t, project.UID, *purgeRecords[0].ProjectUID)
	assert.Equal(t, "purge me", purgeRecords[0].IssueTitle)
	assert.Equal(t, "conformance-agent", purgeRecords[0].Actor)
	if _, err := CollectExport(store.ExportSequences(ctx)); err != nil {
		return err
	}
	return nil
}

func checkProjectLifecycle(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "lifecycle-project")
	if err != nil {
		return fmt.Errorf("create lifecycle project: %w", err)
	}
	first, err := store.AttachAlias(ctx, project.ID, "first-workspace", "local")
	if err != nil {
		return fmt.Errorf("attach first alias: %w", err)
	}
	second, err := store.AttachAlias(ctx, project.ID, "second-workspace", "local")
	if err != nil {
		return fmt.Errorf("attach second alias: %w", err)
	}
	detached, event, err := store.DetachProjectAlias(ctx, db.DetachAliasParams{
		ProjectID: project.ID, AliasID: first.ID, Actor: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("detach alias: %w", err)
	}
	assert.Equal(t, first.ID, detached.ID)
	require.NotNil(t, event)
	assert.Equal(t, "project.alias_removed", event.Type)
	_, _, err = store.DetachProjectAlias(ctx, db.DetachAliasParams{
		ProjectID: project.ID, AliasID: second.ID, Actor: "conformance-agent",
	})
	assert.ErrorIs(t, err, db.ErrAliasIsLast)

	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "open work", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create open issue: %w", err)
	}
	open, err := store.CountOpenIssues(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("count open issues: %w", err)
	}
	assert.Equal(t, int64(1), open)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "conformance-agent",
	})
	var openErr *db.ProjectHasOpenIssuesError
	assert.ErrorAs(t, err, &openErr)

	archived, removedEvent, err := store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "conformance-agent", Force: true,
	})
	if err != nil {
		return fmt.Errorf("force archive project: %w", err)
	}
	require.NotNil(t, archived.DeletedAt)
	require.NotNil(t, removedEvent)
	assert.Equal(t, "project.removed", removedEvent.Type)
	aliases, err := store.ProjectAliases(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("list aliases after archive: %w", err)
	}
	assert.Empty(t, aliases)

	restored, restoredEvent, changed, err := store.RestoreProject(ctx, project.ID, "conformance-agent")
	if err != nil {
		return fmt.Errorf("restore project: %w", err)
	}
	assert.True(t, changed)
	assert.Nil(t, restored.DeletedAt)
	require.NotNil(t, restoredEvent)
	assert.Equal(t, "project.restored", restoredEvent.Type)
	_, noEvent, changed, err := store.RestoreProject(ctx, project.ID, "conformance-agent")
	if err != nil {
		return fmt.Errorf("repeat project restore: %w", err)
	}
	assert.False(t, changed)
	assert.Nil(t, noEvent)

	archived, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "conformance-agent", Force: true,
	})
	if err != nil {
		return fmt.Errorf("archive before purge: %w", err)
	}
	log, err := store.PurgeProject(ctx, db.PurgeProjectParams{
		ProjectID: archived.ID, Actor: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("purge project: %w", err)
	}
	assert.Equal(t, project.ID, log.ProjectID)
	require.NotNil(t, log.EventsDeletedMaxID)
	require.NotNil(t, log.PurgeResetAfterEventID)
	assert.Greater(t, *log.PurgeResetAfterEventID, *log.EventsDeletedMaxID)
	reset, err := store.PurgeResetCheck(ctx, 0, project.ID)
	if err != nil {
		return fmt.Errorf("project purge reset: %w", err)
	}
	assert.Positive(t, reset)
	_, err = store.ProjectByID(ctx, project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	projectPurgeRecords, err := CollectExport(store.ExportProjectPurgeLog(ctx, db.ExportFilter{ProjectID: &project.ID}))
	if err != nil {
		return err
	}
	require.Len(t, projectPurgeRecords, 1)
	assert.Equal(t, project.UID, *projectPurgeRecords[0].ProjectUID)
	assert.Equal(t, project.Name, projectPurgeRecords[0].ProjectName)
	assert.Equal(t, "conformance-agent", projectPurgeRecords[0].Actor)
	return nil
}

func checkIssueLifecycle(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "issue-lifecycle-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "original title", Body: "original body", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	newTitle, newBody := "edited title", "edited body"
	edited, editEvent, changed, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: issue.ID, Title: &newTitle, Body: &newBody, Actor: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("edit issue: %w", err)
	}
	assert.True(t, changed)
	assert.Equal(t, newTitle, edited.Title)
	require.NotNil(t, editEvent)
	assert.Equal(t, "issue.updated", editEvent.Type)

	priority := int64(2)
	prioritized, priorityEvent, changed, err := store.UpdatePriority(ctx, issue.ID, &priority, "conformance-agent")
	if err != nil {
		return fmt.Errorf("set priority: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, prioritized.Priority)
	assert.Equal(t, priority, *prioritized.Priority)
	require.NotNil(t, priorityEvent)
	_, noEvent, changed, err := store.UpdatePriority(ctx, issue.ID, &priority, "conformance-agent")
	if err != nil {
		return fmt.Errorf("repeat priority: %w", err)
	}
	assert.False(t, changed)
	assert.Nil(t, noEvent)

	owner := "owner-one"
	owned, ownerEvent, changed, err := store.UpdateOwner(ctx, issue.ID, &owner, "conformance-agent")
	if err != nil {
		return fmt.Errorf("set owner: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, owned.Owner)
	assert.Equal(t, owner, *owned.Owner)
	require.NotNil(t, ownerEvent)
	claim, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "owner-two"})
	assert.ErrorIs(t, err, db.ErrAlreadyAssigned)
	require.NotNil(t, claim.CurrentOwner)
	claim, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "owner-two", Force: true})
	if err != nil {
		return fmt.Errorf("force claim owner: %w", err)
	}
	assert.True(t, claim.Changed)

	closed, closeEvents, changed, err := store.CloseIssueWithEvents(
		ctx, issue.ID, "done", "conformance-agent", "complete", nil,
	)
	if err != nil {
		return fmt.Errorf("close issue: %w", err)
	}
	assert.True(t, changed)
	assert.Equal(t, "closed", closed.Status)
	require.Len(t, closeEvents, 1)
	assert.Equal(t, "issue.closed", closeEvents[0].Type)
	var closePayload struct {
		ParentUID     *string `json:"parent_uid"`
		ParentShortID *string `json:"parent_short_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(closeEvents[0].Payload), &closePayload))
	require.NotNil(t, closePayload.ParentUID)
	require.NotNil(t, closePayload.ParentShortID)
	assert.Empty(t, *closePayload.ParentUID)
	assert.Empty(t, *closePayload.ParentShortID)
	_, noEvent, changed, err = store.CloseIssue(ctx, issue.ID, "done", "conformance-agent", "complete", nil)
	if err != nil {
		return fmt.Errorf("repeat close: %w", err)
	}
	assert.False(t, changed)
	assert.Nil(t, noEvent)

	// Reconnecting spokes can relay older events after newer ones.
	originUID, err := uid.New()
	require.NoError(t, err)
	for _, createdAt := range []time.Time{
		time.Date(2050, 1, 1, 0, 0, 1, 0, time.UTC),
		time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		event := NewRemoteEvent(t, project, &issue.UID, "issue.updated", "conformance-agent",
			originUID, createdAt.UnixMilli(), jsontext.Value(`{"title":"relayed title"}`))
		event.CreatedAt = createdAt
		event.ContentHash = RemoteEventHash(t, event)
		inserted, err := store.InsertRemoteEvent(ctx, project.ID, event)
		require.NoError(t, err)
		require.True(t, inserted)
	}

	stats, err := store.BatchProjectStats(ctx)
	if err != nil {
		return fmt.Errorf("project stats: %w", err)
	}
	assert.Equal(t, 1, stats[project.ID].Closed)
	assert.Equal(t, 0, stats[project.ID].Open)
	require.NotNil(t, stats[project.ID].LastEventAt)
	expected := time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC)
	assert.True(t, stats[project.ID].LastEventAt.Equal(expected),
		"batch event time: got %v, want %v", stats[project.ID].LastEventAt, expected)
	assert.Equal(t, time.UTC, stats[project.ID].LastEventAt.Location())

	reopened, reopenEvent, changed, err := store.ReopenIssue(ctx, issue.ID, "conformance-agent")
	if err != nil {
		return fmt.Errorf("reopen issue: %w", err)
	}
	assert.True(t, changed)
	assert.Equal(t, "open", reopened.Status)
	require.NotNil(t, reopenEvent)

	deleted, deleteEvent, changed, err := store.SoftDeleteIssue(ctx, issue.ID, "conformance-agent", "duplicate of the import task")
	if err != nil {
		return fmt.Errorf("soft delete issue: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, deleted.DeletedAt)
	require.NotNil(t, deleteEvent)
	var deletePayload struct {
		DeletedAt string `json:"deleted_at"`
		Reason    string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal([]byte(deleteEvent.Payload), &deletePayload))
	assert.NotEmpty(t, deletePayload.DeletedAt)
	assert.Equal(t, "duplicate of the import task", deletePayload.Reason)
	_, err = store.IssueByShortID(ctx, project.ID, issue.ShortID, db.IncludeDeletedNo)
	assert.ErrorIs(t, err, db.ErrNotFound)
	for _, lookupCtx := range []context.Context{ctx, db.WithAuthorizedProjects(ctx, []string{project.UID})} {
		matches, err := store.IssueUIDPrefixMatch(lookupCtx, issue.UID[:8], 20, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Empty(t, matches)
		matches, err = store.IssueUIDPrefixMatch(lookupCtx, issue.UID[:8], 20, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Equal(t, issue.UID, matches[0].UID)
	}

	restored, restoreEvent, changed, err := store.RestoreIssue(ctx, issue.ID, "conformance-agent")
	if err != nil {
		return fmt.Errorf("restore issue: %w", err)
	}
	assert.True(t, changed)
	assert.Nil(t, restored.DeletedAt)
	require.NotNil(t, restoreEvent)

	prefixMatches, err := store.IssueUIDPrefixMatch(ctx, issue.UID[:8], 10, db.IncludeDeletedNo)
	if err != nil {
		return fmt.Errorf("issue uid prefix: %w", err)
	}
	require.Len(t, prefixMatches, 1)
	all, err := store.ListAllIssues(ctx, db.ListAllIssuesParams{ProjectID: project.ID})
	if err != nil {
		return fmt.Errorf("list all issues: %w", err)
	}
	require.Len(t, all, 1)

	start := make(chan struct{})
	results := make(chan struct {
		changed bool
		err     error
	}, 2)
	for range 2 {
		go func() {
			<-start
			_, _, changed, err := store.CloseIssue(
				ctx, issue.ID, "done", "conformance-agent", "concurrent close", nil,
			)
			results <- struct {
				changed bool
				err     error
			}{changed: changed, err: err}
		}()
	}
	close(start)
	changedCount := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			return fmt.Errorf("concurrent close: %w", result.err)
		}
		if result.changed {
			changedCount++
		}
	}
	assert.Equal(t, 1, changedCount)
	other, err := store.CreateProject(ctx, "prefix-other-project")
	require.NoError(t, err)
	for _, row := range []struct {
		uid       string
		projectID int64
	}{
		{"01HZNQ7V000000000000000003", project.ID},
		{"01HZNQ7V000000000000000002", project.ID},
		{"01HZNQ7V000000000000000001", other.ID},
	} {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: row.projectID, UID: row.uid, Title: "Prefix match", Author: "conformance-agent"})
		require.NoError(t, err)
	}
	prefixMatches, err = store.IssueUIDPrefixMatch(ctx, "01HZNQ7V", 2, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Len(t, prefixMatches, 2)
	require.Equal(t, "01HZNQ7V000000000000000001", prefixMatches[0].UID)
	require.Equal(t, "01HZNQ7V000000000000000002", prefixMatches[1].UID)
	prefixMatches, err = store.IssueUIDPrefixMatch(db.WithAuthorizedProjects(ctx, []string{project.UID}), "01HZNQ7V", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Len(t, prefixMatches, 2)
	require.Equal(t, "01HZNQ7V000000000000000002", prefixMatches[0].UID)
	require.Equal(t, "01HZNQ7V000000000000000003", prefixMatches[1].UID)
	prefixMatches, err = store.IssueUIDPrefixMatch(db.WithAuthorizedProjects(ctx, []string{}), "01HZNQ7V", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Empty(t, prefixMatches)
	return nil
}

func checkEventQueries(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "event-query-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	since := time.Now().Add(-time.Minute)
	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "event query", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	byUID, err := store.EventsByUIDs(ctx, project.ID, []string{event.UID})
	if err != nil {
		return fmt.Errorf("events by uid: %w", err)
	}
	require.Len(t, byUID, 1)
	assert.Equal(t, event.ID, byUID[0].ID)
	projectCreated, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 1})
	if err != nil {
		return fmt.Errorf("read first project event: %w", err)
	}
	require.Len(t, projectCreated, 1)
	byUID, err = store.EventsByUIDs(ctx, project.ID, []string{event.UID, projectCreated[0].UID})
	if err != nil {
		return fmt.Errorf("events by uids: %w", err)
	}
	require.Len(t, byUID, 2)
	assert.Equal(t, []int64{event.ID, projectCreated[0].ID}, []int64{byUID[0].ID, byUID[1].ID}, "events keep requested order")
	_, err = store.EventsByUIDs(ctx, project.ID, []string{event.UID, "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	require.ErrorIs(t, err, db.ErrNotFound, "one missing UID fails the whole read")
	window, err := store.EventsInWindow(ctx, db.EventsInWindowParams{
		ProjectID: project.ID, Since: since.UTC().Format(time.RFC3339Nano),
		Until: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("events in window: %w", err)
	}
	require.Len(t, window, 2)
	assert.Equal(t, "project.created", window[0].Type)
	assert.Equal(t, event.ID, window[1].ID)
	localMax, err := store.MaxLocalOriginEventID(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("max local event id: %w", err)
	}
	assert.Equal(t, event.ID, localMax)
	baselineMax, err := store.MaxFederationBaselineEventID(ctx, project.ID, 0)
	if err != nil {
		return fmt.Errorf("max baseline event id: %w", err)
	}
	assert.Zero(t, baselineMax)
	target, err := store.CreateProject(ctx, "move-target")
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "conformance-agent",
	})
	require.NoError(t, err)
	for _, tc := range []struct {
		include, exclude []string
		want             string
	}{
		{[]string{"issue.cr"}, nil, "issue.created"},
		{[]string{"issue.", "project."}, []string{"project", "issue.c"}, "issue.moved"},
		{nil, []string{"project.", "issue."}, ""},
		{[]string{"issue_c", "issue%c", "ISSUE."}, nil, ""},
	} {
		filter := db.EventTypeFilter{Prefixes: tc.include, ExcludePrefixes: tc.exclude}
		rows, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, TypeFilter: filter, Limit: 1})
		require.NoError(t, err)
		if tc.want == "" {
			require.Empty(t, rows)
		} else {
			require.Len(t, rows, 1)
			require.Equal(t, tc.want, rows[0].Type)
		}
	}

	origin, err := uid.New()
	require.NoError(t, err)
	reset := NewRemoteEvent(t, project, nil, db.ProjectScopeResetEventType, "conformance-agent", origin, 1, jsontext.Value(`{}`))
	_, err = store.InsertRemoteEvent(ctx, project.ID, reset)
	require.NoError(t, err)
	rows, err := store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: project.ID, Limit: 1,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"cron."}, ExcludePrefixes: []string{"sync."}},
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, reset.EventUID, rows[0].UID)
	return nil
}

func checkIssueCreateEnvelope(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "create-envelope-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "link target", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create target: %w", err)
	}
	priority := int64(1)
	owner := "initial-owner"
	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "complete initial state",
		Body:      "replay must reproduce this row",
		Author:    "conformance-agent",
		Owner:     &owner,
		Priority:  &priority,
		Labels:    []string{"backend", "backend"},
		Links: []db.InitialLink{
			{Type: "related", ToNumber: target.ID},
			{Type: "related", ToNumber: target.ID, Incoming: true},
		},
	})
	if err != nil {
		return fmt.Errorf("create complete issue: %w", err)
	}
	require.NotNil(t, issue.Owner)
	assert.Equal(t, owner, *issue.Owner)
	require.NotNil(t, issue.Priority)
	assert.Equal(t, priority, *issue.Priority)
	var payload struct {
		UID      string   `json:"uid"`
		ShortID  string   `json:"short_id"`
		Title    string   `json:"title"`
		Body     string   `json:"body"`
		Owner    string   `json:"owner"`
		Priority int64    `json:"priority"`
		Status   string   `json:"status"`
		Metadata any      `json:"metadata"`
		Labels   []string `json:"labels"`
		Links    []struct {
			Type       string `json:"type"`
			ToIssueUID string `json:"to_issue_uid"`
		} `json:"links"`
	}
	require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
	assert.Equal(t, issue.UID, payload.UID)
	assert.Equal(t, issue.ShortID, payload.ShortID)
	assert.Equal(t, issue.Title, payload.Title)
	assert.Equal(t, issue.Body, payload.Body)
	assert.Equal(t, owner, payload.Owner)
	assert.Equal(t, priority, payload.Priority)
	assert.Equal(t, "open", payload.Status)
	assert.Equal(t, []string{"backend"}, payload.Labels)
	require.Len(t, payload.Links, 1)
	assert.Equal(t, target.UID, payload.Links[0].ToIssueUID)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "self link", Author: "conformance-agent",
		Links: []db.InitialLink{{Type: "related", ToNumber: issue.ID + 1}},
	})
	assert.ErrorIs(t, err, db.ErrSelfLink)
	secondTarget, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "second parent target", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create second parent target: %w", err)
	}
	stringMetadataIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "string metadata", Author: "conformance-agent",
		Metadata: map[string]jsontext.Value{"estimate": jsontext.Value(`"3"`)},
	})
	if err != nil {
		return fmt.Errorf("create string metadata issue: %w", err)
	}
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "numeric metadata", Author: "conformance-agent",
		Metadata: map[string]jsontext.Value{"estimate": jsontext.Value(`3`)},
	})
	if err != nil {
		return fmt.Errorf("create numeric metadata issue: %w", err)
	}
	metadataMatches, err := store.ListIssues(ctx, db.ListIssuesParams{
		ProjectID: project.ID,
		Meta:      []db.MetaFilter{{Key: "estimate", Value: "3", HasValue: true}},
	})
	if err != nil {
		return fmt.Errorf("filter string metadata: %w", err)
	}
	require.Len(t, metadataMatches, 1)
	assert.Equal(t, stringMetadataIssue.ID, metadataMatches[0].ID)
	closed := map[string]int64{}
	for _, estimate := range []string{"3", "5"} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "closed metadata " + estimate, Author: "conformance-agent",
			Metadata: map[string]jsontext.Value{"estimate": jsontext.Value(`"` + estimate + `"`)},
		})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "conformance-agent", "", nil)
		require.NoError(t, err)
		closed[estimate] = issue.ID
	}
	// A closed issue keeps its metadata, and both filters apply together.
	for status, want := range map[string]int64{"open": stringMetadataIssue.ID, "closed": closed["3"]} {
		metadataMatches, err = store.ListIssues(ctx, db.ListIssuesParams{
			ProjectID: project.ID, Status: status,
			Meta: []db.MetaFilter{{Key: "estimate", Value: "3", HasValue: true}},
		})
		require.NoError(t, err)
		require.Len(t, metadataMatches, 1, status)
		assert.Equal(t, want, metadataMatches[0].ID, status)
	}

	before, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event before failed creates: %w", err)
	}
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "bad link", Author: "conformance-agent",
		Links: []db.InitialLink{{Type: "unknown", ToNumber: target.ID}},
	})
	assert.ErrorIs(t, err, db.ErrInitialLinkInvalidType)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "missing link", Author: "conformance-agent",
		Links: []db.InitialLink{{Type: "related", ToNumber: target.ID + 100000}},
	})
	assert.ErrorIs(t, err, db.ErrInitialLinkTargetNotFound)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "moved link target", Author: "conformance-agent",
		Links: []db.InitialLink{{
			Type: "related", ToNumber: target.ID, ExpectedProjectUID: project.UID + "-other",
		}},
	})
	assert.ErrorIs(t, err, db.ErrInitialLinkTargetNotFound)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "bad label", Author: "conformance-agent", Labels: []string{"Bad Label"},
	})
	assert.ErrorIs(t, err, db.ErrLabelInvalid)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "two parents", Author: "conformance-agent",
		Links: []db.InitialLink{
			{Type: "parent", ToNumber: target.ID},
			{Type: "parent", ToNumber: secondTarget.ID},
		},
	})
	assert.ErrorIs(t, err, db.ErrParentAlreadySet)
	after, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event after failed creates: %w", err)
	}
	assert.Equal(t, before, after)
	return nil
}

func checkConcurrentIssueIdentity(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-identity-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	firstUID, err := uid.New()
	if err != nil {
		return fmt.Errorf("generate first uid: %w", err)
	}
	secondBytes := []byte(firstUID)
	if secondBytes[1] == '0' {
		secondBytes[1] = '1'
	} else {
		secondBytes[1] = '0'
	}
	secondUID := string(secondBytes)
	require.True(t, uid.Valid(secondUID))
	start := make(chan struct{})
	results := make(chan struct {
		issue db.Issue
		event db.Event
		err   error
	}, 2)
	for index, issueUID := range []string{firstUID, secondUID} {
		go func(index int, issueUID string) {
			<-start
			issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, UID: issueUID,
				Title: fmt.Sprintf("concurrent issue %d", index), Author: "conformance-agent",
			})
			results <- struct {
				issue db.Issue
				event db.Event
				err   error
			}{issue: issue, event: event, err: err}
		}(index, issueUID)
	}
	close(start)
	shortIDs := make(map[string]struct{}, 2)
	hlcValues := make(map[db.EventHLCTimestamp]struct{}, 2)
	for range 2 {
		result := <-results
		if result.err != nil {
			return fmt.Errorf("concurrent issue create: %w", result.err)
		}
		shortIDs[result.issue.ShortID] = struct{}{}
		hlcValues[db.EventHLCTimestamp{
			PhysicalMS: result.event.HLCPhysicalMS,
			Counter:    result.event.HLCCounter,
		}] = struct{}{}
	}
	assert.Len(t, shortIDs, 2)
	assert.Len(t, hlcValues, 2)
	return nil
}

func checkConcurrentOwnerClaim(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-owner-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "claim once", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, actor := range []string{"claimant-one", "claimant-two"} {
		go func(actor string) {
			<-start
			_, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: actor})
			results <- err
		}(actor)
	}
	close(start)
	var success, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, db.ErrAlreadyAssigned):
			conflicts++
		default:
			return fmt.Errorf("concurrent owner claim: %w", err)
		}
	}
	assert.Equal(t, 1, success)
	assert.Equal(t, 1, conflicts)
	return nil
}

func checkConcurrentGuardedOwnerClaim(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-guarded-owner-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "guarded claim once", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "shared-agent", IfUnowned: true})
			results <- err
		}()
	}
	close(start)
	var success, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, db.ErrAlreadyAssigned):
			conflicts++
		default:
			return fmt.Errorf("concurrent guarded owner claim: %w", err)
		}
	}
	assert.Equal(t, 1, success)
	assert.Equal(t, 1, conflicts)
	claimed, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("load claimed issue: %w", err)
	}
	require.NotNil(t, claimed.Owner)
	assert.Equal(t, "shared-agent", *claimed.Owner)
	return nil
}

func checkTimedAssignmentOwnerMutations(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "timed-owner-mutations-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "clear timed ownership", Author: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	owner := "agent-one"
	revision := issue.Revision
	claim := func() error {
		result, claimErr := store.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: owner, TTL: time.Hour,
		})
		if claimErr != nil {
			return claimErr
		}
		require.NotNil(t, result.Issue.AssignmentExpiresOn)
		revision++
		assert.Equal(t, revision, result.Issue.Revision)
		return nil
	}
	assertPermanent := func(got db.Issue) {
		require.NotNil(t, got.Owner)
		assert.Equal(t, owner, *got.Owner)
		assert.Nil(t, got.AssignmentExpiresOn)
		revision++
		assert.Equal(t, revision, got.Revision)
	}

	if err := claim(); err != nil {
		return fmt.Errorf("claim before owner update: %w", err)
	}
	if err := claim(); err != nil {
		return fmt.Errorf("renew before owner update: %w", err)
	}
	updated, event, changed, err := store.UpdateOwner(ctx, issue.ID, &owner, "conformance-agent")
	if err != nil {
		return fmt.Errorf("update same owner: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, event)
	assertPermanent(updated)

	if err := claim(); err != nil {
		return fmt.Errorf("claim before legacy edit: %w", err)
	}
	edited, event, changed, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: issue.ID, Owner: &owner, Actor: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("edit same owner: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, event)
	assertPermanent(edited)

	if err := claim(); err != nil {
		return fmt.Errorf("claim before atomic edit: %w", err)
	}
	atomicResult, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID: issue.ID, Owner: &owner, Actor: "conformance-agent",
	})
	if err != nil {
		return fmt.Errorf("atomic edit same owner: %w", err)
	}
	assert.True(t, atomicResult.AnyChange)
	require.Len(t, atomicResult.Events, 1)
	assertPermanent(atomicResult.Issue)

	if err := claim(); err != nil {
		return fmt.Errorf("claim before unassign: %w", err)
	}
	unassigned, event, changed, err := store.UnassignOwner(ctx, issue.ID, "conformance-agent", &owner)
	if err != nil {
		return fmt.Errorf("unassign timed owner: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, event)
	assert.Nil(t, unassigned.Owner)
	assert.Nil(t, unassigned.AssignmentExpiresOn)
	assert.Equal(t, revision+1, unassigned.Revision)
	return nil
}

func checkExpiredAssignmentAttentionHandoff(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "expiry-handoff-project")
	require.NoError(t, err)
	base := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	// claimed creates an issue at attention and claims it for worker until base+1m.
	claimed := func(t *testing.T, title, attention string) (db.Issue, db.ClaimResult) {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"work.attention": jsontext.Value(attention)}})
		require.NoError(t, err)
		claim, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "worker", TTL: time.Minute, Now: base})
		require.NoError(t, err)
		return issue, claim
	}
	t.Run("replacement before expiry", func(t *testing.T) {
		issue, _ := claimed(t, "replacement before expiry", `"ok"`)
		claim, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "next-worker", TTL: time.Hour, Force: true, Now: base.Add(30 * time.Second)})
		require.NoError(t, err)
		events, err := store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{ProjectID: project.ID, Now: base.Add(2 * time.Minute)})
		require.NoError(t, err)
		assert.Empty(t, events)
		stored, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		assert.Equal(t, claim.Issue.Owner, stored.Owner)
		assert.JSONEq(t, `"ok"`, string(db.PayloadMap(jsontext.Value(stored.Metadata))["work.attention"]))
	})
	for _, tc := range []struct {
		name, attention string
		flip            bool
	}{
		{"ok", `"ok"`, true},
		{"stuck", `"stuck"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue, claim := claimed(t, tc.name, tc.attention)
			events, err := store.ExpireAssignments(selection.WithRequest(ctx, "worker-1"), db.ExpireAssignmentsParams{ProjectID: project.ID, Now: base.Add(2 * time.Minute)})
			require.NoError(t, err)
			if tc.flip {
				require.Len(t, events, 2)
				assert.Equal(t, "issue.metadata_updated", events[1].Type)
				assert.Equal(t, "system", events[1].Actor)
				assert.NotContains(t, events[1].Payload, "attributed_teammate")
			} else {
				require.Len(t, events, 1)
			}
			assert.Equal(t, "issue.assignment_expired", events[0].Type)
			stored, err := store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			meta := db.PayloadMap(jsontext.Value(stored.Metadata))
			if tc.flip {
				assert.JSONEq(t, `"needs-human"`, string(meta["work.attention"]))
				assert.JSONEq(t, `"claim expired without hand-off"`, string(meta["work.attention_msg"]))
				assert.Equal(t, claim.Issue.Revision+2, stored.Revision)
				replacement, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "next-worker", TTL: time.Minute, Now: base.Add(2 * time.Minute)})
				require.NoError(t, err)
				meta = db.PayloadMap(jsontext.Value(replacement.Issue.Metadata))
				assert.JSONEq(t, `"needs-human"`, string(meta["work.attention"]))
				assert.JSONEq(t, `"claim expired without hand-off"`, string(meta["work.attention_msg"]))
			} else {
				assert.JSONEq(t, tc.attention, string(meta["work.attention"]))
			}
		})
	}
	issue, _ := claimed(t, "reclaimed", `"ok"`)
	reclaimed, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "next-worker", TTL: time.Minute, Now: base.Add(2 * time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, new("next-worker"), reclaimed.Issue.Owner)
	assert.JSONEq(t, `"ok"`, string(db.PayloadMap(jsontext.Value(reclaimed.Issue.Metadata))["work.attention"]))
	for _, event := range reclaimed.Events {
		assert.NotEqual(t, "issue.metadata_updated", event.Type)
	}
	return nil
}

func checkBoundedAssignmentExpiry(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "assignment-expiry-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	otherProject, err := store.CreateProject(ctx, "other-assignment-expiry-project")
	if err != nil {
		return fmt.Errorf("create other project: %w", err)
	}
	create := func(projectID int64, title string) db.Issue {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Author: "conformance-agent",
		})
		require.NoError(t, createErr)
		return issue
	}
	first := create(project.ID, "first due assignment")
	second := create(project.ID, "second due assignment")
	active := create(project.ID, "active assignment")
	other := create(otherProject.ID, "other project due assignment")
	base := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	for index, issue := range []db.Issue{first, second, active, other} {
		ttl := time.Duration(index+1) * time.Minute
		if issue.ID == active.ID {
			ttl = time.Hour
		}
		_, claimErr := store.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: "agent-one", TTL: ttl, Now: base,
		})
		require.NoError(t, claimErr)
	}
	closedSecond, _, changed, err := store.CloseIssue(ctx, second.ID, "done", "conformance-agent", "", nil)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "closed", closedSecond.Status)
	assert.Equal(t, new("agent-one"), closedSecond.Owner)
	assert.Equal(t, second.Revision+2, closedSecond.Revision)
	assert.Nil(t, closedSecond.AssignmentExpiresOn, "closing preserves the owner without an expiry")

	events, err := store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: base.Add(10 * time.Minute), Limit: 1,
	})
	if err != nil {
		return fmt.Errorf("expire first bounded batch: %w", err)
	}
	require.Len(t, events, 1)
	assert.Equal(t, "issue.assignment_expired", events[0].Type)
	assert.Equal(t, "system", events[0].Actor)
	var payload struct {
		PreviousOwner       string  `json:"previous_owner"`
		Owner               *string `json:"owner"`
		AssignmentExpiresOn string  `json:"assignment_expires_on"`
		UpdatedAt           string  `json:"updated_at"`
	}
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	assert.Equal(t, "agent-one", payload.PreviousOwner)
	assert.Nil(t, payload.Owner)
	assert.Equal(t, base.Add(time.Minute).Format(db.EventTimestampFormat), payload.AssignmentExpiresOn)
	assert.Equal(t, base.Add(10*time.Minute).Format(db.EventTimestampFormat), payload.UpdatedAt)

	firstStored, err := store.IssueByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Nil(t, firstStored.Owner)
	assert.Nil(t, firstStored.AssignmentExpiresOn)
	assert.Equal(t, first.Revision+2, firstStored.Revision)
	secondStored, err := store.IssueByID(ctx, second.ID)
	require.NoError(t, err)
	require.NotNil(t, secondStored.Owner)

	events, err = store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: base.Add(10 * time.Minute), Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, events, "closed assignments must not expire")
	secondStored, err = store.IssueByID(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, new("agent-one"), secondStored.Owner)

	activeStored, err := store.IssueByID(ctx, active.ID)
	require.NoError(t, err)
	require.NotNil(t, activeStored.Owner)
	otherStored, err := store.IssueByID(ctx, other.ID)
	require.NoError(t, err)
	require.NotNil(t, otherStored.Owner)
	return nil
}

func checkExpectedOwnerUnassign(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "expected-owner-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	owner := "agent-a"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "release expected owner", Author: "conformance-agent", Owner: &owner,
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}

	updated, event, changed, err := store.UnassignOwner(ctx, issue.ID, "conformance-agent", &owner)
	if err != nil {
		return fmt.Errorf("matching expected owner: %w", err)
	}
	assert.Nil(t, updated.Owner)
	assert.True(t, changed)
	require.NotNil(t, event)

	owner = "agent-b"
	issue, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "preserve replacement owner", Author: "conformance-agent", Owner: &owner,
	})
	if err != nil {
		return fmt.Errorf("create replacement issue: %w", err)
	}
	expected := "agent-a"
	current, event, changed, err := store.UnassignOwner(ctx, issue.ID, "conformance-agent", &expected)
	if !errors.Is(err, db.ErrOwnerMismatch) {
		return fmt.Errorf("mismatched expected owner: %w", err)
	}
	require.NotNil(t, current.Owner)
	assert.Equal(t, "agent-b", *current.Owner)
	assert.False(t, changed)
	assert.Nil(t, event)
	return nil
}

func checkConcurrentExpectedOwnerUnassign(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-expected-owner-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	ownerA := "agent-a"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "preserve concurrent replacement", Author: "conformance-agent", Owner: &ownerA,
	})
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}
	ownerB := "agent-b"
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		_, _, _, err := store.UnassignOwner(ctx, issue.ID, "conformance-agent", &ownerA)
		if errors.Is(err, db.ErrOwnerMismatch) {
			err = nil
		}
		results <- err
	}()
	go func() {
		<-start
		_, _, _, err := store.UpdateOwner(ctx, issue.ID, &ownerB, "conformance-agent")
		results <- err
	}()
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			return fmt.Errorf("concurrent expected-owner unassign: %w", err)
		}
	}
	current, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("load concurrently assigned issue: %w", err)
	}
	require.NotNil(t, current.Owner)
	assert.Equal(t, ownerB, *current.Owner)
	return nil
}

func checkClaimOwnerRefusesClosedIssue(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "closed-claim-project")
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}
	base := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)

	owned, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "finished work", Author: "agent-a",
	})
	if err != nil {
		return fmt.Errorf("create owned issue: %w", err)
	}
	if _, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{
		IssueID: owned.ID, Actor: "agent-a", TTL: time.Hour, Now: base,
	}); err != nil {
		return fmt.Errorf("initial claim: %w", err)
	}
	closedOwned, _, _, err := store.CloseIssue(ctx, owned.ID, "done", "agent-a", "completed", nil)
	if err != nil {
		return fmt.Errorf("close owned issue: %w", err)
	}
	assert.Nil(t, closedOwned.AssignmentExpiresOn)

	unowned, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "unowned finished work", Author: "agent-a",
	})
	if err != nil {
		return fmt.Errorf("create unowned issue: %w", err)
	}
	if _, _, _, err := store.CloseIssue(ctx, unowned.ID, "done", "agent-a", "completed", nil); err != nil {
		return fmt.Errorf("close unowned issue: %w", err)
	}

	beforeEvents, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event id before: %w", err)
	}

	for _, tc := range []struct {
		name   string
		params db.ClaimOwnerParams
	}{
		{name: "late renewal with ttl", params: db.ClaimOwnerParams{IssueID: owned.ID, Actor: "agent-a", TTL: time.Hour, Now: base.Add(10 * time.Minute)}},
		{name: "same owner without ttl", params: db.ClaimOwnerParams{IssueID: owned.ID, Actor: "agent-a", Now: base.Add(10 * time.Minute)}},
		{name: "force on closed owned", params: db.ClaimOwnerParams{IssueID: owned.ID, Actor: "agent-b", Force: true, TTL: time.Hour, Now: base.Add(10 * time.Minute)}},
		{name: "if_unowned on closed owned", params: db.ClaimOwnerParams{IssueID: owned.ID, Actor: "agent-b", IfUnowned: true, Now: base.Add(10 * time.Minute)}},
		{name: "claim unowned closed", params: db.ClaimOwnerParams{IssueID: unowned.ID, Actor: "agent-b", IfUnowned: true, TTL: time.Hour, Now: base.Add(10 * time.Minute)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, claimErr := store.ClaimOwner(ctx, tc.params)
			require.ErrorIs(t, claimErr, db.ErrIssueClosed)
			assert.False(t, res.Changed)
			assert.Empty(t, res.Events)
		})
	}

	afterEvents, err := store.MaxEventID(ctx)
	if err != nil {
		return fmt.Errorf("max event id after: %w", err)
	}
	assert.Equal(t, beforeEvents, afterEvents, "refused claims on closed issues must not emit events")

	expired, err := store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: base.Add(3 * time.Hour),
	})
	if err != nil {
		return fmt.Errorf("expire assignments: %w", err)
	}
	assert.Empty(t, expired)

	storedOwned, err := store.IssueByID(ctx, owned.ID)
	if err != nil {
		return fmt.Errorf("reload owned issue: %w", err)
	}
	require.NotNil(t, storedOwned.Owner)
	assert.Equal(t, "agent-a", *storedOwned.Owner)
	assert.Nil(t, storedOwned.AssignmentExpiresOn)

	storedUnowned, err := store.IssueByID(ctx, unowned.ID)
	if err != nil {
		return fmt.Errorf("reload unowned issue: %w", err)
	}
	assert.Nil(t, storedUnowned.Owner)
	assert.Nil(t, storedUnowned.AssignmentExpiresOn)

	reassignedOwner := "agent-b"
	reassigned, _, changed, err := store.UpdateOwner(ctx, owned.ID, &reassignedOwner, "maintainer")
	if err != nil {
		return fmt.Errorf("assign closed issue: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, reassigned.Owner)
	assert.Equal(t, reassignedOwner, *reassigned.Owner)
	return nil
}
