package dbtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

// plainTokenDigest is the hex sha256 that a release before read-only tokens
// looks tokens up by.
func plainTokenDigest(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func checkReadOnlyTokenDigestIsolation(t *testing.T, store db.Storage, backend Backend) error {
	t.Helper()
	ctx := t.Context()
	require.NotNil(t, backend.LegacyAPITokenLookup)
	require.NotNil(t, backend.SetAPITokenHash)
	create := func(plaintext string, access db.APITokenAccess) (db.APIToken, error) {
		token, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: plaintext, Actor: "automation", AdminActor: db.BootstrapActor, Access: access,
		})
		return token, err
	}
	writer, err := create("digest-writer-secret", db.APITokenAccessWrite)
	if err != nil {
		return err
	}
	reader, err := create("digest-reader-secret", db.APITokenAccessRead)
	if err != nil {
		return err
	}

	id, found, err := backend.LegacyAPITokenLookup(ctx, store, plainTokenDigest("digest-writer-secret"))
	if err != nil {
		return err
	}
	assert.True(t, found, "the previous release must still authenticate an existing writable token")
	assert.Equal(t, writer.ID, id)
	_, found, err = backend.LegacyAPITokenLookup(ctx, store, plainTokenDigest("digest-reader-secret"))
	if err != nil {
		return err
	}
	assert.False(t, found, "the previous release must not authenticate a read-only token")

	resolved, err := store.ResolveAPIToken(ctx, "digest-writer-secret")
	if err != nil {
		return err
	}
	assert.Equal(t, writer.ID, resolved.ID)
	assert.Equal(t, db.APITokenAccessWrite, resolved.Access)
	resolved, err = store.ResolveAPIToken(ctx, "digest-reader-secret")
	if err != nil {
		return err
	}
	assert.Equal(t, reader.ID, resolved.ID)
	assert.Equal(t, db.APITokenAccessRead, resolved.Access)

	// A row whose digest and access disagree authenticates nowhere: a read
	// row under the plain digest (what a daemon from before schema 64, or a
	// hand edit, would leave) and a write row under the v1 restricted digest.
	require.NoError(t, backend.SetAPITokenHash(ctx, store, reader.ID, plainTokenDigest("digest-reader-secret")))
	_, err = store.ResolveAPIToken(ctx, "digest-reader-secret")
	assert.ErrorIs(t, err, db.ErrNotFound)
	restrictedDigest := sha256.Sum256([]byte("kata:api-token:restricted:v1\x00digest-writer-secret"))
	require.NoError(t, backend.SetAPITokenHash(ctx, store, writer.ID, hex.EncodeToString(restrictedDigest[:])))
	_, err = store.ResolveAPIToken(ctx, "digest-writer-secret")
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func issueIDs(issues []db.Issue) []int64 {
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func readyGlobalIssueIDs(issues []db.ReadyGlobalIssue) []int64 {
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func searchCandidateIDs(candidates []db.SearchCandidate) []int64 {
	ids := make([]int64, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.Issue.ID)
	}
	return ids
}

// EventTypeNames returns the types of the events, in order.
func EventTypeNames(events []db.Event) []string {
	types := make([]string, 0, len(events))
	for _, event := range events {
		types = append(types, event.Type)
	}
	return types
}

// CollectExport returns every value of an export, or its first error.
func CollectExport[T any](sequence iter.Seq2[T, error]) ([]T, error) {
	var values []T
	for value, err := range sequence {
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

func checkAPITokensAndSystemProject(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	systemProject, err := store.SystemProject(ctx)
	if err != nil {
		return fmt.Errorf("system project: %w", err)
	}
	assert.Equal(t, db.SystemProjectUID, systemProject.UID)
	assert.Equal(t, db.SystemProjectName, systemProject.Name)
	if err := store.EnsureSystemProject(ctx); err != nil {
		return fmt.Errorf("ensure system project: %w", err)
	}
	_, err = store.ProjectByID(ctx, systemProject.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	projects, err := store.ListProjects(ctx)
	if err != nil {
		return fmt.Errorf("list projects with system project: %w", err)
	}
	assert.Empty(t, projects)

	name := "  laptop  "
	token, created, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "  automation  ",
		Name:           &name,
		AdminActor:     db.BootstrapActor,
	})
	if err != nil {
		return fmt.Errorf("create api token: %w", err)
	}
	assert.Equal(t, "automation", token.Actor)
	require.NotNil(t, token.Name)
	assert.Equal(t, "laptop", *token.Name)
	assert.Nil(t, token.LastUsedAt)
	assert.Nil(t, token.RevokedAt)
	assert.Len(t, token.TokenHash, 64)
	assert.NotEqual(t, "secret-token", token.TokenHash)
	assert.Equal(t, "token.created", created.Type)
	assert.Equal(t, db.BootstrapActor, created.Actor)
	assert.Equal(t, systemProject.ID, created.ProjectID)
	assert.Equal(t, db.SystemProjectName, created.ProjectName)
	var createdPayload struct {
		TokenID     int64   `json:"token_id"`
		TokenHash   string  `json:"token_hash"`
		TargetActor string  `json:"target_actor"`
		Name        *string `json:"name"`
	}
	require.NoError(t, json.Unmarshal([]byte(created.Payload), &createdPayload))
	assert.Equal(t, token.ID, createdPayload.TokenID)
	assert.Equal(t, token.TokenHash, createdPayload.TokenHash)
	assert.Equal(t, token.Actor, createdPayload.TargetActor)
	require.NotNil(t, createdPayload.Name)
	assert.Equal(t, "laptop", *createdPayload.Name)
	assert.NotContains(t, created.Payload, "secret-token")
	assert.Equal(t, db.APITokenAccessWrite, token.Access)
	assert.Contains(t, created.Payload, `"access":"write"`)

	resolved, err := store.ResolveAPIToken(ctx, "secret-token")
	if err != nil {
		return fmt.Errorf("resolve api token: %w", err)
	}
	assert.Equal(t, token.ID, resolved.ID)
	require.NotNil(t, resolved.LastUsedAt)
	firstUsed := *resolved.LastUsedAt
	resolved, err = store.ResolveAPIToken(ctx, "secret-token")
	if err != nil {
		return fmt.Errorf("resolve api token again: %w", err)
	}
	require.NotNil(t, resolved.LastUsedAt)
	assert.Equal(t, firstUsed, *resolved.LastUsedAt)

	tokens, err := store.ListAPITokens(ctx)
	if err != nil {
		return fmt.Errorf("list api tokens: %w", err)
	}
	require.Len(t, tokens, 1)
	assert.Empty(t, tokens[0].TokenHash)
	assert.Equal(t, token.ID, tokens[0].ID)
	require.NotNil(t, tokens[0].LastUsedAt)

	revoked, revokedEvent, err := store.RevokeAPIToken(ctx, token.ID, " token-admin ")
	if err != nil {
		return fmt.Errorf("revoke api token: %w", err)
	}
	require.NotNil(t, revoked.RevokedAt)
	assert.Equal(t, "token.revoked", revokedEvent.Type)
	assert.Equal(t, "token-admin", revokedEvent.Actor)
	assert.NotContains(t, revokedEvent.Payload, token.TokenHash)
	var revokedPayload struct {
		TokenID     int64   `json:"token_id"`
		TargetActor string  `json:"target_actor"`
		Name        *string `json:"name"`
	}
	require.NoError(t, json.Unmarshal([]byte(revokedEvent.Payload), &revokedPayload))
	assert.Equal(t, token.ID, revokedPayload.TokenID)
	assert.Equal(t, token.Actor, revokedPayload.TargetActor)
	_, err = store.ResolveAPIToken(ctx, "secret-token")
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = store.RevokeAPIToken(ctx, token.ID, db.BootstrapActor)
	assert.ErrorIs(t, err, db.ErrNotFound)

	viewer, viewerEvent, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "viewer-secret-token",
		Actor:          "viewer",
		AdminActor:     db.BootstrapActor,
		Access:         db.APITokenAccessRead,
	})
	if err != nil {
		return fmt.Errorf("create read-only api token: %w", err)
	}
	assert.Equal(t, db.APITokenAccessRead, viewer.Access)
	assert.Contains(t, viewerEvent.Payload, `"access":"read"`)
	resolvedViewer, err := store.ResolveAPIToken(ctx, "viewer-secret-token")
	if err != nil {
		return fmt.Errorf("resolve read-only api token: %w", err)
	}
	assert.Equal(t, db.APITokenAccessRead, resolvedViewer.Access)
	listed, err := store.ListAPITokens(ctx)
	if err != nil {
		return fmt.Errorf("list api tokens with read-only token: %w", err)
	}
	accessByID := map[int64]db.APITokenAccess{}
	for _, tok := range listed {
		accessByID[tok.ID] = tok.Access
	}
	assert.Equal(t, db.APITokenAccessWrite, accessByID[token.ID])
	assert.Equal(t, db.APITokenAccessRead, accessByID[viewer.ID])
	revokedViewer, _, err := store.RevokeAPIToken(ctx, viewer.ID, db.BootstrapActor)
	if err != nil {
		return fmt.Errorf("revoke read-only api token: %w", err)
	}
	assert.Equal(t, db.APITokenAccessRead, revokedViewer.Access)
	_, _, err = store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "admin-secret-token",
		Actor:          "viewer",
		AdminActor:     db.BootstrapActor,
		Access:         "admin",
	})
	assert.Error(t, err)

	expiresAt := time.Now().UTC().Add(8 * time.Hour).Truncate(time.Millisecond)
	scopeProject, err := store.CreateProject(ctx, "scoped-token-project")
	if err != nil {
		return fmt.Errorf("create scoped token project: %w", err)
	}
	scopeRoot, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: scopeProject.ID, Title: "Delegated work", Author: "coordinator",
	})
	if err != nil {
		return fmt.Errorf("create scoped token root: %w", err)
	}
	scope := &db.APITokenScope{
		Kind:         db.APITokenScopeIssueSubtree,
		ProjectUID:   scopeProject.UID,
		RootIssueUID: scopeRoot.UID,
	}
	scoped, scopedEvent, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "scoped-secret-token",
		Actor:          "worker-a",
		AdminActor:     db.BootstrapActor,
		Scope:          scope,
		ExpiresAt:      &expiresAt,
	})
	if err != nil {
		return fmt.Errorf("create scoped api token: %w", err)
	}
	require.NotNil(t, scoped.Scope)
	assert.Equal(t, *scope, *scoped.Scope)
	require.NotNil(t, scoped.ExpiresAt)
	assert.WithinDuration(t, expiresAt, *scoped.ExpiresAt, time.Millisecond)
	assert.Contains(t, scopedEvent.Payload, `"kind":"issue_subtree"`)
	assert.Contains(t, scopedEvent.Payload, scope.ProjectUID)
	assert.Contains(t, scopedEvent.Payload, scope.RootIssueUID)

	resolvedScoped, err := store.ResolveAPIToken(ctx, "scoped-secret-token")
	if err != nil {
		return fmt.Errorf("resolve scoped api token: %w", err)
	}
	require.NotNil(t, resolvedScoped.Scope)
	assert.Equal(t, *scope, *resolvedScoped.Scope)
	require.NotNil(t, resolvedScoped.ExpiresAt)
	assert.WithinDuration(t, expiresAt, *resolvedScoped.ExpiresAt, time.Millisecond)
	fetched, err := store.APITokenByID(ctx, scoped.ID)
	require.NoError(t, err)
	require.Equal(t, scoped.ID, fetched.ID)
	require.Empty(t, fetched.TokenHash)
	members, err := store.IssueScopedMembers(ctx, *scope)
	require.NoError(t, err)
	require.Equal(t, []int64{scopeRoot.ID}, issueIDs(members))
	allowed, err := store.IssueInScope(ctx, *scope, scopeRoot.ID)
	require.NoError(t, err)
	require.True(t, allowed)
	fenced := db.WithIssueScopeTargets(ctx)
	db.RecordIssueScopeTarget(fenced, scopeRoot.ID)
	fenced = db.WithTransactionFence(fenced, store.IssueScopedTokenTransactionFence(resolvedScoped))
	_, _, err = store.CreateComment(fenced, db.CreateCommentParams{
		IssueID: scopeRoot.ID, Body: "Authorized work", Author: resolvedScoped.Actor,
	})
	require.NoError(t, err)
	_, _, err = store.RevokeAPIToken(ctx, resolvedScoped.ID, db.BootstrapActor)
	require.NoError(t, err)
	_, _, err = store.CreateComment(fenced, db.CreateCommentParams{
		IssueID: scopeRoot.ID, Body: "Revoked work", Author: resolvedScoped.Actor,
	})
	assert.ErrorIs(t, err, db.ErrNotFound)

	expiredAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	expired, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{ //nolint:gosec // Deterministic test credential.
		PlaintextToken: "expired-scoped-token",
		Actor:          "worker-b",
		AdminActor:     db.BootstrapActor,
		Scope:          scope,
		ExpiresAt:      &expiredAt,
	})
	if err != nil {
		return fmt.Errorf("create expired api token fixture: %w", err)
	}
	_, err = store.ResolveAPIToken(ctx, "expired-scoped-token")
	assert.ErrorIs(t, err, db.ErrNotFound)
	expiredFence := db.WithTransactionFence(ctx, store.IssueScopedTokenTransactionFence(expired))
	_, _, err = store.CreateComment(expiredFence, db.CreateCommentParams{
		IssueID: scopeRoot.ID, Body: "Expired work", Author: expired.Actor,
	})
	assert.ErrorIs(t, err, db.ErrNotFound)

	// Ordinary human credentials may expire independently of subtree scope.
	// Relay enrollments link to that live credential rather than widening scope.
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	ordinary, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "expiring-ordinary-token", Actor: "ordinary-member",
		AdminActor: db.BootstrapActor, ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	require.Nil(t, ordinary.Scope)
	require.NotNil(t, ordinary.ExpiresAt)
	require.WithinDuration(t, expiresAt, *ordinary.ExpiresAt, time.Millisecond)
	liveOrdinary, err := store.ResolveAPIToken(ctx, "expiring-ordinary-token")
	require.NoError(t, err)
	require.Equal(t, ordinary.ID, liveOrdinary.ID)
	_, _, err = store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "expired-ordinary-token", Actor: "ordinary-member",
		AdminActor: db.BootstrapActor, ExpiresAt: &expiredAt,
	})
	require.NoError(t, err)
	_, err = store.ResolveAPIToken(ctx, "expired-ordinary-token")
	require.ErrorIs(t, err, db.ErrNotFound)

	blankName := "  "
	invalid := []db.CreateAPITokenParams{
		{Actor: "actor", AdminActor: db.BootstrapActor},
		{PlaintextToken: "another-token", Actor: "bootstrap", AdminActor: db.BootstrapActor},
		{PlaintextToken: "another-token", Actor: "actor"},
		{PlaintextToken: "another-token", Actor: "actor", AdminActor: db.BootstrapActor, Name: &blankName},
		{PlaintextToken: "another-token", Actor: "actor", AdminActor: db.BootstrapActor, Scope: scope},
		{PlaintextToken: "another-token", Actor: "actor", AdminActor: db.BootstrapActor,
			Scope: &db.APITokenScope{Kind: "unknown", ProjectUID: scope.ProjectUID, RootIssueUID: scope.RootIssueUID}, ExpiresAt: &expiresAt},
	}
	for _, params := range invalid {
		_, _, err := store.CreateAPIToken(ctx, params)
		assert.Error(t, err)
	}
	return nil
}

func checkRecurrences(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "recurrence-project")
	if err != nil {
		return fmt.Errorf("create recurrence project: %w", err)
	}
	attachmentProject, err := store.CreateProject(ctx, "attached-recurrence-project")
	if err != nil {
		return fmt.Errorf("create attached recurrence project: %w", err)
	}
	initialIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: attachmentProject.ID, Title: "Initial review", Author: "scheduler",
	})
	if err != nil {
		return fmt.Errorf("create initial recurrence issue: %w", err)
	}
	staleRev := initialIssue.Revision + 1
	_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: initialIssue.ID, IfMatchRev: &staleRev,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: attachmentProject.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY",
			DTStart: "2026-08-03", Timezone: "UTC",
			Template: db.RecurrenceTemplate{Title: "Initial review"},
		},
	})
	var staleConflict *db.RevisionConflictError
	if !errors.As(err, &staleConflict) || staleConflict == nil {
		return fmt.Errorf("a stale issue revision must refuse the attachment with a revision conflict, got %v", err)
	}
	assert.Equal(t, initialIssue.Revision, staleConflict.CurrentRevision)
	untouched, err := store.IssueByID(ctx, initialIssue.ID)
	if err != nil {
		return fmt.Errorf("load issue after a refused attachment: %w", err)
	}
	assert.Nil(t, untouched.RecurrenceID)
	assert.Equal(t, initialIssue.Revision, untouched.Revision)
	assert.Equal(t, initialIssue.Metadata, untouched.Metadata)
	refused, err := store.ListRecurrencesByProject(ctx, attachmentProject.ID)
	if err != nil {
		return fmt.Errorf("list recurrences after a refused attachment: %w", err)
	}
	assert.Empty(t, refused)

	matchingRev := initialIssue.Revision
	attached, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: initialIssue.ID, IfMatchRev: &matchingRev,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: attachmentProject.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY",
			DTStart: "2026-08-03", Timezone: "UTC",
			Template: db.RecurrenceTemplate{Title: "Initial review"},
		},
	})
	if err != nil {
		return fmt.Errorf("attach initial recurrence issue: %w", err)
	}
	assert.Equal(t, []string{"recurrence.created", "issue.metadata_updated", "recurrence.materialized"}, EventTypeNames(attached.Events))
	linkedIssue, err := store.IssueByID(ctx, initialIssue.ID)
	if err != nil {
		return fmt.Errorf("load attached recurrence issue: %w", err)
	}
	require.NotNil(t, linkedIssue.RecurrenceID)
	assert.Equal(t, attached.Recurrence.ID, *linkedIssue.RecurrenceID)
	require.NotNil(t, linkedIssue.OccurrenceKey)
	assert.Equal(t, "2026-08-03", *linkedIssue.OccurrenceKey)
	var linkedMetadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(linkedIssue.Metadata), &linkedMetadata))
	assert.Equal(t, "2026-08-03", linkedMetadata["scheduled_on"])
	assert.Equal(t, "UTC", linkedMetadata["timezone"])
	require.NotNil(t, attached.Recurrence.NextOccurrenceKey)
	assert.Equal(t, "2026-08-10", *attached.Recurrence.NextOccurrenceKey)
	exhaustedRule := "FREQ=DAILY;COUNT=1"
	exhausted, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: attached.Recurrence.ID, IfMatchRev: attached.Recurrence.Revision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{Rule: &exhaustedRule},
	})
	if err != nil {
		return fmt.Errorf("exhaust attached recurrence: %w", err)
	}
	assert.Nil(t, exhausted.Recurrence.NextOccurrenceKey)
	extendedRule := "FREQ=DAILY;COUNT=2"
	revived, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: attached.Recurrence.ID, IfMatchRev: exhausted.NewRevision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{Rule: &extendedRule},
	})
	if err != nil {
		return fmt.Errorf("revive attached recurrence: %w", err)
	}
	require.NotNil(t, revived.Recurrence.NextOccurrenceKey)
	assert.Equal(t, "2026-08-04", *revived.Recurrence.NextOccurrenceKey)
	nextStart := "2026-08-10"
	rescheduled, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: attached.Recurrence.ID, IfMatchRev: revived.NewRevision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{DTStart: &nextStart},
	})
	if err != nil {
		return fmt.Errorf("reschedule attached recurrence: %w", err)
	}
	require.NotNil(t, rescheduled.Recurrence.NextOccurrenceKey)
	assert.Equal(t, "2026-08-10", *rescheduled.Recurrence.NextOccurrenceKey)
	untilRule := "FREQ=DAILY;UNTIL=20260810T000000Z"
	utcSchedule, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: attached.Recurrence.ID, IfMatchRev: rescheduled.NewRevision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{Rule: &untilRule},
	})
	if err != nil {
		return fmt.Errorf("bound attached recurrence: %w", err)
	}
	require.NotNil(t, utcSchedule.Recurrence.NextOccurrenceKey)
	newTimezone := "America/New_York"
	localSchedule, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: attached.Recurrence.ID, IfMatchRev: utcSchedule.NewRevision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{Timezone: &newTimezone},
	})
	if err != nil {
		return fmt.Errorf("retime attached recurrence: %w", err)
	}
	assert.Nil(t, localSchedule.Recurrence.NextOccurrenceKey)
	owner := "alice"
	priority := int64(2)
	_, _, err = store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY", DTStart: "2026-05-11",
		Timezone: "America/New_York", Template: db.RecurrenceTemplate{
			Title: "Invalid template", Metadata: jsontext.Value(`{"timezone":"Not/AZone"}`),
		},
	})
	if err == nil {
		return fmt.Errorf("create recurrence accepted invalid reserved template metadata")
	}
	rec, createdEvent, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: project.ID,
		Actor:     "scheduler",
		Rule:      "FREQ=WEEKLY;BYDAY=MO",
		DTStart:   "2026-05-11",
		Timezone:  "America/New_York",
		Template: db.RecurrenceTemplate{
			Title: "Weekly review", Body: "What got done?", Owner: &owner, Priority: &priority,
			Labels: []string{"Recurring", " recurring ", "p2"}, Metadata: jsontext.Value(`{"kind":"weekly"}`),
		},
	})
	if err != nil {
		return fmt.Errorf("create recurrence: %w", err)
	}
	assert.Equal(t, "recurrence.created", createdEvent.Type)
	assert.Equal(t, project.ID, createdEvent.ProjectID)
	assert.NotZero(t, createdEvent.ID)
	if !uid.Valid(rec.UID) {
		return fmt.Errorf("invalid recurrence UID %q", rec.UID)
	}
	assert.Equal(t, int64(1), rec.Revision)
	assert.JSONEq(t, `["p2","recurring"]`, string(rec.TemplateLabels))
	assert.JSONEq(t, `{"kind":"weekly"}`, string(rec.TemplateMetadata))
	require.NotNil(t, rec.NextOccurrenceKey)
	assert.Equal(t, "2026-05-11", *rec.NextOccurrenceKey)
	byID, err := store.GetRecurrenceByID(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("get recurrence by ID: %w", err)
	}
	assert.Equal(t, rec.UID, byID.UID)
	byUID, err := store.GetRecurrenceByUID(ctx, rec.UID)
	if err != nil {
		return fmt.Errorf("get recurrence by UID: %w", err)
	}
	assert.Equal(t, rec.ID, byUID.ID)
	_, err = store.GetRecurrenceByID(ctx, rec.ID+10000)
	assert.ErrorIs(t, err, db.ErrNotFound)
	listed, err := store.ListRecurrencesByProject(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("list recurrences: %w", err)
	}
	require.Len(t, listed, 1)
	assert.Equal(t, rec.ID, listed[0].ID)
	invalidMetadata := jsontext.Value(`{"timezone":"Not/AZone"}`)
	_, err = store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{TemplateMetadata: &invalidMetadata},
	})
	if err == nil {
		return fmt.Errorf("patch recurrence accepted invalid reserved template metadata")
	}

	noChange, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{TemplateTitle: &rec.TemplateTitle},
	})
	if err != nil {
		return fmt.Errorf("no-op recurrence patch: %w", err)
	}
	assert.False(t, noChange.Changed)
	assert.Zero(t, noChange.Event.ID)
	assert.Equal(t, rec.Revision, noChange.NewRevision)
	newTitle := "Weekly retrospective"
	newLabels := []string{"planning", "Planning", "p2"}
	patched, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{TemplateTitle: &newTitle, TemplateLabels: &newLabels},
	})
	if err != nil {
		return fmt.Errorf("patch recurrence: %w", err)
	}
	assert.True(t, patched.Changed)
	assert.Equal(t, "recurrence.updated", patched.Event.Type)
	assert.NotZero(t, patched.Event.ID)
	assert.Equal(t, int64(2), patched.NewRevision)
	assert.Equal(t, newTitle, patched.Recurrence.TemplateTitle)
	assert.JSONEq(t, `["p2","planning"]`, string(patched.Recurrence.TemplateLabels))
	cleared, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: patched.NewRevision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{ClearTemplateOwner: true, ClearTemplatePriority: true},
	})
	if err != nil {
		return fmt.Errorf("clear recurrence template owner and priority: %w", err)
	}
	assert.True(t, cleared.Changed)
	assert.Equal(t, "recurrence.updated", cleared.Event.Type)
	assert.NotZero(t, cleared.Event.ID)
	assert.Equal(t, int64(3), cleared.NewRevision)
	assert.Nil(t, cleared.Recurrence.TemplateOwner)
	assert.Nil(t, cleared.Recurrence.TemplatePriority)
	_, err = store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: 1, Actor: "scheduler",
		Update: db.RecurrenceUpdate{TemplateTitle: &rec.TemplateTitle},
	})
	var conflict *db.RevisionConflictError
	assert.ErrorAs(t, err, &conflict)
	if conflict != nil {
		assert.Equal(t, int64(3), conflict.CurrentRevision)
	}

	materialized, err := store.MaterializeNext(ctx, rec.ID, "2026-05-11", "scheduler")
	if err != nil {
		return fmt.Errorf("materialize recurrence: %w", err)
	}
	assert.False(t, materialized.Skipped)
	assert.Equal(t, "2026-05-18", materialized.OccurrenceKey)
	assert.NotZero(t, materialized.NewIssueID)
	if !uid.Valid(materialized.NewIssueUID) {
		return fmt.Errorf("invalid materialized issue UID %q", materialized.NewIssueUID)
	}
	issue, err := store.IssueByID(ctx, materialized.NewIssueID)
	if err != nil {
		return fmt.Errorf("get materialized issue: %w", err)
	}
	assert.Equal(t, newTitle, issue.Title)
	assert.Nil(t, issue.Owner)
	assert.Nil(t, issue.Priority)
	assert.Equal(t, "What got done?", issue.Body)
	assert.Equal(t, &rec.ID, issue.RecurrenceID)
	assert.Equal(t, &materialized.OccurrenceKey, issue.OccurrenceKey)
	var issueMetadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &issueMetadata))
	assert.Equal(t, "weekly", issueMetadata["kind"])
	assert.Equal(t, materialized.OccurrenceKey, issueMetadata["scheduled_on"])
	assert.Equal(t, "America/New_York", issueMetadata["timezone"])
	labels, err := store.LabelsForIssue(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("labels for materialized issue: %w", err)
	}
	assert.Equal(t, []string{"p2", "planning"}, labels)

	skipped, err := store.MaterializeNext(ctx, rec.ID, "2026-05-11", "scheduler")
	if err != nil {
		return fmt.Errorf("repeat recurrence materialization: %w", err)
	}
	assert.True(t, skipped.Skipped)
	assert.Equal(t, materialized.NewIssueUID, skipped.NewIssueUID)
	assert.Equal(t, materialized.OccurrenceKey, skipped.OccurrenceKey)
	closedIssue, closeEvents, changed, err := store.CloseIssueWithEvents(
		selection.WithRequest(ctx, "worker"), materialized.NewIssueID, "done", "scheduler", "completed", nil,
	)
	if err != nil {
		return fmt.Errorf("close recurrence occurrence: %w", err)
	}
	assert.True(t, changed)
	assert.Equal(t, "closed", closedIssue.Status)
	require.NotEmpty(t, closeEvents)
	assert.Equal(t, []string{"issue.closed", "issue.created", "recurrence.materialized"},
		EventTypeNames(closeEvents))
	assert.Contains(t, closeEvents[0].Payload, `"attributed_teammate":"worker"`)
	assert.NotContains(t, closeEvents[1].Payload, "attributed_teammate")
	assert.NotContains(t, closeEvents[2].Payload, "attributed_teammate")
	issues, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	if err != nil {
		return fmt.Errorf("list recurrence issues after close: %w", err)
	}
	var nextIssue *db.Issue
	for index := range issues {
		if issues[index].OccurrenceKey != nil && *issues[index].OccurrenceKey == "2026-05-25" {
			nextIssue = &issues[index]
			break
		}
	}
	require.NotNil(t, nextIssue, "closing a done occurrence must materialize the next occurrence")
	assert.Equal(t, "open", nextIssue.Status)
	if _, err := store.PurgeIssue(ctx, nextIssue.ID, "scheduler", nil); err != nil {
		return fmt.Errorf("purge latest recurrence occurrence: %w", err)
	}
	afterPurge, err := store.GetRecurrenceByID(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("get recurrence after latest occurrence purge: %w", err)
	}
	require.NotNil(t, afterPurge.LastMaterializedUID)
	assert.Equal(t, materialized.NewIssueUID, *afterPurge.LastMaterializedUID)
	dailyRule := "FREQ=DAILY"
	patchedAfterPurge, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: afterPurge.Revision, Actor: "scheduler",
		Update: db.RecurrenceUpdate{Rule: &dailyRule},
	})
	if err != nil {
		return fmt.Errorf("patch recurrence after latest occurrence purge: %w", err)
	}
	assert.True(t, patchedAfterPurge.Changed)

	currentRecurrence, err := store.GetRecurrenceByID(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("get recurrence before delete: %w", err)
	}
	_, err = store.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: currentRecurrence.Revision - 1, Actor: "scheduler",
	})
	var revisionConflict *db.RevisionConflictError
	if !errors.As(err, &revisionConflict) {
		return fmt.Errorf("stale recurrence delete error = %v, want revision conflict", err)
	}
	assert.Equal(t, currentRecurrence.Revision, revisionConflict.CurrentRevision)
	deletedEvent, err := store.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: currentRecurrence.Revision, Actor: "scheduler",
	})
	if err != nil {
		return fmt.Errorf("soft-delete recurrence: %w", err)
	}
	assert.Equal(t, "recurrence.deleted", deletedEvent.Type)
	assert.NotZero(t, deletedEvent.ID)

	archivedPatchProject, err := store.CreateProject(ctx, "archived-recurrence-patch")
	if err != nil {
		return fmt.Errorf("create archived recurrence patch project: %w", err)
	}
	archivedPatchRecurrence, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: archivedPatchProject.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY",
		DTStart: "2026-08-03", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Weekly review"},
	})
	if err != nil {
		return fmt.Errorf("create archived patch recurrence: %w", err)
	}
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archivedPatchProject.ID, Actor: "scheduler",
	})
	if err != nil {
		return fmt.Errorf("archive recurrence patch project: %w", err)
	}
	archivedTitle := "Hidden update"
	_, err = store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: archivedPatchRecurrence.ID, IfMatchRev: archivedPatchRecurrence.Revision,
		Actor: "scheduler", Update: db.RecurrenceUpdate{TemplateTitle: &archivedTitle},
	})
	assert.Error(t, err)
	unchangedArchivedRecurrence, err := store.GetRecurrenceByID(ctx, archivedPatchRecurrence.ID)
	if err != nil {
		return fmt.Errorf("reload archived patch recurrence: %w", err)
	}
	assert.Equal(t, archivedPatchRecurrence.TemplateTitle, unchangedArchivedRecurrence.TemplateTitle)

	archivedDeleteProject, err := store.CreateProject(ctx, "archived-recurrence-delete")
	if err != nil {
		return fmt.Errorf("create archived recurrence delete project: %w", err)
	}
	archivedDeleteRecurrence, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: archivedDeleteProject.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY",
		DTStart: "2026-08-03", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Weekly review"},
	})
	if err != nil {
		return fmt.Errorf("create archived delete recurrence: %w", err)
	}
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archivedDeleteProject.ID, Actor: "scheduler",
	})
	if err != nil {
		return fmt.Errorf("archive recurrence delete project: %w", err)
	}
	_, err = store.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
		RecurrenceID: archivedDeleteRecurrence.ID, IfMatchRev: archivedDeleteRecurrence.Revision,
		Actor: "scheduler",
	})
	assert.Error(t, err)
	undeletedArchivedRecurrence, err := store.GetRecurrenceByID(ctx, archivedDeleteRecurrence.ID)
	if err != nil {
		return fmt.Errorf("reload archived delete recurrence: %w", err)
	}
	assert.Nil(t, undeletedArchivedRecurrence.DeletedAt)
	listed, err = store.ListRecurrencesByProject(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("list after recurrence delete: %w", err)
	}
	assert.Empty(t, listed)
	deleted, err := store.GetRecurrenceByID(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("get deleted recurrence: %w", err)
	}
	require.NotNil(t, deleted.DeletedAt)
	assert.Equal(t, currentRecurrence.Revision+1, deleted.Revision)
	if _, err := store.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
		RecurrenceID: rec.ID, IfMatchRev: currentRecurrence.Revision, Actor: "scheduler",
	}); err == nil {
		return errors.New("deleting recurrence twice unexpectedly succeeded")
	}

	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	if err != nil {
		return fmt.Errorf("list recurrence events: %w", err)
	}
	eventTypes := make([]string, 0, len(events))
	for _, event := range events {
		eventTypes = append(eventTypes, event.Type)
	}
	assert.Contains(t, eventTypes, "recurrence.created")
	assert.Contains(t, eventTypes, "recurrence.updated")
	assert.Contains(t, eventTypes, "issue.created")
	assert.Contains(t, eventTypes, "recurrence.materialized")
	assert.Contains(t, eventTypes, "recurrence.materialization_skipped")
	assert.Contains(t, eventTypes, "recurrence.deleted")

	_, _, err = store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY", DTStart: "2026-05-11",
		Timezone: "Mars/Phobos", Template: db.RecurrenceTemplate{Title: "invalid timezone"},
	})
	assert.ErrorIs(t, err, db.ErrInvalidRecurrence)
	_, _, err = store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY", DTStart: "2026-05-11",
		Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "invalid label", Labels: []string{"two words"}},
	})
	assert.ErrorIs(t, err, db.ErrLabelInvalid)
	return nil
}

func checkCloseAuditQueries(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	primary, err := store.CreateProject(ctx, "close-audit-primary")
	if err != nil {
		return fmt.Errorf("create close audit project: %w", err)
	}
	parent, err := CreateFixtureIssue(ctx, store, primary.ID, "parent", "author", nil)
	if err != nil {
		return err
	}
	first, err := CreateFixtureIssue(ctx, store, primary.ID, "first sibling", "agent", nil)
	if err != nil {
		return err
	}
	second, err := CreateFixtureIssue(ctx, store, primary.ID, "second sibling", "agent", nil)
	if err != nil {
		return err
	}
	refused, err := CreateFixtureIssue(ctx, store, primary.ID, "refused sibling", "agent", nil)
	if err != nil {
		return err
	}
	for _, child := range []db.Issue{first, second, refused} {
		if _, err := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "agent",
		}); err != nil {
			return fmt.Errorf("create parent link: %w", err)
		}
	}
	if _, _, _, err := store.CloseIssue(
		ctx, first.ID, "done", "agent", "  Shared   message. ", nil,
	); err != nil {
		return fmt.Errorf("close first sibling: %w", err)
	}
	if _, _, _, err := store.CloseIssue(
		ctx, second.ID, "wontfix", "agent", "shared message", nil,
	); err != nil {
		return fmt.Errorf("close second sibling: %w", err)
	}

	archivedProject, err := store.CreateProject(ctx, "close-audit-archived")
	if err != nil {
		return fmt.Errorf("create archived sibling project: %w", err)
	}
	archivedSibling, err := CreateFixtureIssue(ctx, store, archivedProject.ID, "archived sibling", "agent", nil)
	if err != nil {
		return err
	}
	if _, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: archivedSibling.ID, ToIssueID: parent.ID, Type: "parent", Author: "agent",
	}); err != nil {
		return fmt.Errorf("create archived sibling parent link: %w", err)
	}
	if _, _, _, err := store.CloseIssue(
		ctx, archivedSibling.ID, "done", "agent", "archived close", nil,
	); err != nil {
		return fmt.Errorf("close archived sibling: %w", err)
	}
	if _, _, err := store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archivedProject.ID, Actor: "admin", Force: true,
	}); err != nil {
		return fmt.Errorf("archive sibling project: %w", err)
	}

	siblings, err := store.RecentSiblingCloses(ctx, parent.ID, refused.ID, "agent", time.Time{})
	if err != nil {
		return fmt.Errorf("recent sibling closes: %w", err)
	}
	require.Len(t, siblings, 2)
	siblingIDs := make([]int64, 0, len(siblings))
	for _, event := range siblings {
		require.NotNil(t, event.IssueID)
		siblingIDs = append(siblingIDs, *event.IssueID)
		assert.NotEmpty(t, event.IssueShortID)
	}
	assert.ElementsMatch(t, []int64{first.ID, second.ID}, siblingIDs)
	future, err := store.RecentSiblingCloses(ctx, parent.ID, refused.ID, "agent", time.Now().Add(time.Hour))
	if err != nil {
		return fmt.Errorf("future sibling closes: %w", err)
	}
	assert.Empty(t, future)

	matching, err := store.RecentSameMessageClose(
		ctx, parent.ID, refused.ID, "agent", db.NormalizeCloseMessage("shared message"), time.Time{},
	)
	if err != nil {
		return fmt.Errorf("recent same-message close: %w", err)
	}
	require.NotNil(t, matching)
	require.NotNil(t, matching.IssueID)
	assert.Equal(t, first.ID, *matching.IssueID)
	missing, err := store.RecentSameMessageClose(
		ctx, parent.ID, refused.ID, "agent", "different", time.Time{},
	)
	if err != nil {
		return fmt.Errorf("missing same-message close: %w", err)
	}
	assert.Nil(t, missing)

	prior := first.ShortID
	throttled, err := store.InsertCloseThrottledEvent(ctx, refused.ID, "agent", db.CloseThrottledPayload{
		Reason: db.CloseThrottleReasonDuplicateMessage,
		Parent: parent.ShortID,
		Prior:  &prior,
	})
	if err != nil {
		return fmt.Errorf("insert close throttled event: %w", err)
	}
	assert.Equal(t, "close.throttled", throttled.Type)
	assert.Equal(t, refused.ID, *throttled.IssueID)
	assert.Equal(t, refused.UID, *throttled.IssueUID)
	assert.Equal(t, primary.UID, throttled.ProjectUID)
	var payload db.CloseThrottledPayload
	require.NoError(t, json.Unmarshal([]byte(throttled.Payload), &payload))
	assert.Equal(t, db.CloseThrottleReasonDuplicateMessage, payload.Reason)
	assert.Equal(t, parent.ShortID, payload.Parent)
	assert.Equal(t, &prior, payload.Prior)
	return nil
}

// twoDoneWeeklyOccurrences closes the first two tasks of a weekly series as
// done, leaving the third open. complete closes a task as done and returns the
// series as it then stands.
func twoDoneWeeklyOccurrences(t *testing.T, store db.Storage) (first db.Issue, before db.Recurrence, complete func(int64) db.Recurrence) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "weekly")
	require.NoError(t, err)
	first, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Review", Author: "scheduler"})
	require.NoError(t, err)
	attached, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{IssueID: first.ID, Recurrence: db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY", DTStart: "2027-01-04", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Review"},
	}})
	require.NoError(t, err)
	complete = func(id int64) db.Recurrence {
		t.Helper()
		_, _, changed, err := store.CloseIssueWithEvents(ctx, id, "done", "scheduler", "completed", nil)
		require.NoError(t, err)
		require.True(t, changed)
		rec, err := store.GetRecurrenceByID(ctx, attached.Recurrence.ID)
		require.NoError(t, err)
		require.NotNil(t, rec.LastMaterializedUID)
		return rec
	}
	second, err := store.IssueByUID(ctx, *complete(first.ID).LastMaterializedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	return first, complete(second.ID), complete
}

func checkReclosingEarlierOccurrence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	first, before, complete := twoDoneWeeklyOccurrences(t, store)
	tasks := func() int {
		t.Helper()
		issues, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: first.ProjectID})
		require.NoError(t, err)
		return len(issues)
	}
	count := tasks()

	// Older releases could move the series back to naming an earlier task as its latest.
	latest, err := store.IssueByUID(ctx, *before.LastMaterializedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	skipped, err := store.MaterializeNext(ctx, before.ID, "2027-01-04", "scheduler")
	require.NoError(t, err)
	require.True(t, skipped.Skipped)
	listed, err := store.ListRecurrencesByProject(ctx, first.ProjectID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, &latest.UID, listed[0].LastMaterializedUID)
	snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", SelectedIssueUID: latest.UID})
	require.NoError(t, err)
	require.Len(t, snapshot.Recurrences, 1)
	assert.Equal(t, &latest.UID, snapshot.Recurrences[0].LastMaterializedUID)
	before = complete(latest.ID)
	count++
	assert.Equal(t, count, tasks())

	for _, rule := range []string{"FREQ=WEEKLY", "FREQ=DAILY", "FREQ=MONTHLY"} {
		if rule != before.RRule {
			patched, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
				RecurrenceID: before.ID, Actor: "scheduler", IfMatchRev: before.Revision, Update: db.RecurrenceUpdate{Rule: &rule},
			})
			require.NoError(t, err)
			before = patched.Recurrence
		}
		_, _, _, err := store.ReopenIssue(ctx, first.ID, "scheduler")
		require.NoError(t, err)
		after := complete(first.ID)
		assert.Equal(t, count, tasks(), rule)
		assert.Equal(t, before.NextOccurrenceKey, after.NextOccurrenceKey, rule)
		assert.Equal(t, before.LastMaterializedUID, after.LastMaterializedUID, rule)
		assert.Equal(t, before.Revision, after.Revision, rule)
	}
	return nil
}
