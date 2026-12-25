package dbtest

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkExternalImportLifecycle(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "external-import-project")
	if err != nil {
		return err
	}
	older := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
	closedReason := "done"
	priority := int64(2)
	owner := "maintainer"

	created, createdEvents, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{
			{
				ExternalID: "first", Title: "First imported issue", Body: "initial body",
				Author: "alice", Owner: &owner, Priority: &priority, Status: "open",
				CreatedAt: older, UpdatedAt: older, Labels: []string{"managed", "replace-me"},
				Comments: []db.ImportComment{{
					ExternalID: "comment-1", Author: "bob", Body: "first comment", CreatedAt: older,
				}},
				Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "second"}},
			},
			{
				ExternalID: "second", Title: "Second imported issue", Body: "closed body",
				Author: "carol", Status: "closed", ClosedReason: &closedReason,
				CreatedAt: older, UpdatedAt: newer, ClosedAt: &newer,
			},
		},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, "tracker", created.Source)
	assert.Equal(t, 2, created.Created)
	assert.Zero(t, created.Updated)
	assert.Zero(t, created.Unchanged)
	assert.Equal(t, 1, created.Comments)
	assert.Equal(t, 1, created.Links)
	require.Len(t, created.Items, 2)
	assert.Equal(t, "created", created.Items[0].Status)
	assert.Equal(t, "created", created.Items[1].Status)
	assert.NotEmpty(t, createdEvents)

	firstMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "first")
	if err != nil {
		return err
	}
	secondMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "second")
	if err != nil {
		return err
	}
	require.NotNil(t, firstMapping.IssueID)
	require.NotNil(t, secondMapping.IssueID)
	first, err := store.IssueByID(ctx, *firstMapping.IssueID)
	if err != nil {
		return err
	}
	second, err := store.IssueByID(ctx, *secondMapping.IssueID)
	if err != nil {
		return err
	}
	assert.Equal(t, "First imported issue", first.Title)
	assert.Equal(t, "initial body", first.Body)
	assert.Equal(t, "alice", first.Author)
	assert.Equal(t, owner, pointerString(first.Owner))
	assert.Equal(t, priority, pointerInt64(first.Priority))
	assert.True(t, first.CreatedAt.Equal(older))
	assert.True(t, first.UpdatedAt.Equal(older))
	assert.Equal(t, "closed", second.Status)
	assert.Equal(t, closedReason, pointerString(second.ClosedReason))
	require.NotNil(t, second.ClosedAt)
	assert.True(t, second.ClosedAt.Equal(newer))

	comments, err := store.CommentsByIssue(ctx, first.ID)
	if err != nil {
		return err
	}
	require.Len(t, comments, 1)
	assert.Equal(t, "bob", comments[0].Author)
	assert.Equal(t, "first comment", comments[0].Body)
	assert.True(t, comments[0].CreatedAt.Equal(older))
	commentMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "comment", "comment-1")
	if err != nil {
		return err
	}
	require.NotNil(t, commentMapping.CommentID)
	assert.Equal(t, comments[0].ID, *commentMapping.CommentID)

	labels, err := store.LabelsByIssue(ctx, first.ID)
	if err != nil {
		return err
	}
	assert.Equal(t, []string{"managed", "replace-me"}, ImportLabelNames(labels))
	link, err := store.LinkByEndpoints(ctx, first.ID, second.ID, "blocks")
	if err != nil {
		return err
	}
	linkMapping, err := store.ImportMappingBySource(
		ctx, project.ID, "tracker", "link", "first:blocks:second",
	)
	if err != nil {
		return err
	}
	require.NotNil(t, linkMapping.LinkID)
	assert.Equal(t, link.ID, *linkMapping.LinkID)

	if _, err := store.AddLabel(ctx, first.ID, "local", "local-author"); err != nil {
		return err
	}
	localLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: first.ID, ToIssueID: second.ID, Type: "related", Author: "local-author",
	})
	if err != nil {
		return err
	}

	updatedAt := newer.Add(time.Hour)
	updated, updatedEvents, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{
			{
				ExternalID: "first", Title: "First updated", Body: "updated body",
				Author: "alice", Status: "closed", ClosedReason: &closedReason,
				CreatedAt: older, UpdatedAt: updatedAt, ClosedAt: &updatedAt,
				Labels: []string{"managed", "replacement"},
				Comments: []db.ImportComment{
					{ExternalID: "comment-1", Author: "bob", Body: "first comment", CreatedAt: older},
					{ExternalID: "comment-2", Author: "dana", Body: "later comment", CreatedAt: newer},
				},
			},
			{
				ExternalID: "second", Title: "Second imported issue", Body: "closed body",
				Author: "carol", Status: "closed", ClosedReason: &closedReason,
				CreatedAt: older, UpdatedAt: newer, ClosedAt: &newer,
			},
		},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, updated.Updated)
	assert.Equal(t, 1, updated.Unchanged)
	assert.Equal(t, 1, updated.Comments)
	assert.Zero(t, updated.Links)
	assert.NotEmpty(t, updatedEvents)
	first, err = store.IssueByID(ctx, first.ID)
	if err != nil {
		return err
	}
	assert.Equal(t, "First updated", first.Title)
	assert.Equal(t, "updated body", first.Body)
	assert.Equal(t, "closed", first.Status)
	assert.True(t, first.UpdatedAt.Equal(updatedAt))
	labels, err = store.LabelsByIssue(ctx, first.ID)
	if err != nil {
		return err
	}
	assert.Equal(t, []string{"local", "managed", "replacement"}, ImportLabelNames(labels))
	_, err = store.LinkByID(ctx, link.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.LinkByID(ctx, localLink.ID)
	assert.NoError(t, err)
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "link", "first:blocks:second")
	assert.ErrorIs(t, err, db.ErrNotFound)

	stale, staleEvents, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "first", Title: "stale title", Body: "stale body", Author: "alice",
			Status: "open", CreatedAt: older, UpdatedAt: older,
			Comments: []db.ImportComment{{
				ExternalID: "comment-3", Author: "erin", Body: "merged from stale issue", CreatedAt: older,
			}},
		}},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, stale.Unchanged)
	assert.Equal(t, 1, stale.Comments)
	require.Len(t, staleEvents, 1)
	assert.Equal(t, "issue.commented", staleEvents[0].Type)
	first, err = store.IssueByID(ctx, first.ID)
	if err != nil {
		return err
	}
	assert.Equal(t, "First updated", first.Title)
	comments, err = store.CommentsByIssue(ctx, first.ID)
	if err != nil {
		return err
	}
	assert.Equal(t, []string{"first comment", "merged from stale issue", "later comment"}, importCommentBodies(comments))

	repeated, repeatedEvents, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "first", Title: "stale title", Body: "stale body", Author: "alice",
			Status: "open", CreatedAt: older, UpdatedAt: older,
			Comments: []db.ImportComment{{
				ExternalID: "comment-3", Author: "erin", Body: "merged from stale issue", CreatedAt: older,
			}},
		}},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, repeated.Unchanged)
	assert.Zero(t, repeated.Comments)
	assert.Empty(t, repeatedEvents)

	if err := checkImportTransactionRollback(ctx, t, store); err != nil {
		return err
	}
	if err := checkImportIssueSyncGuard(ctx, t, store); err != nil {
		return err
	}
	return checkImportFederationActor(ctx, t, store)
}

// checkExternalImportAssignmentExpiry pins how import-driven owner changes
// interact with timed assignments. The persisted row must follow the folded
// event state: an import that changes the normalized owner clears the stale
// assignment deadline (and may set the owner to NULL without tripping the
// owner/expiry constraint), while an import that keeps the normalized owner
// preserves a live deadline. A deadline that no longer matches the row's owner
// must also never fire during expiry sweeps.
func checkExternalImportAssignmentExpiry(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "external-import-expiry")
	if err != nil {
		return err
	}
	base := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)

	imported := func(externalID string, owner *string, updatedAt time.Time, create bool) db.Issue {
		items := []db.ImportItem{{
			ExternalID: externalID, Title: "Timed " + externalID, Body: "body", Author: "alice",
			Owner: owner, Status: "open", CreatedAt: base, UpdatedAt: updatedAt,
		}}
		result, _, importErr := store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: items,
		})
		require.NoError(t, importErr)
		if create {
			assert.Equal(t, 1, result.Created, "the first source version must create the row")
		} else {
			assert.Equal(t, 1, result.Updated, "the newer source version must update the row")
		}
		mapping, mappingErr := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", externalID)
		require.NoError(t, mappingErr)
		require.NotNil(t, mapping.IssueID)
		issue, issueErr := store.IssueByID(ctx, *mapping.IssueID)
		require.NoError(t, issueErr)
		return issue
	}
	claimTimed := func(issue db.Issue, owner string) time.Time {
		_, claimErr := store.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: owner, TTL: time.Hour, Now: base,
		})
		require.NoError(t, claimErr)
		stored, storedErr := store.IssueByID(ctx, issue.ID)
		require.NoError(t, storedErr)
		require.NotNil(t, stored.Owner)
		require.NotNil(t, stored.AssignmentExpiresOn)
		return *stored.AssignmentExpiresOn
	}
	requireFolded := func(issue db.Issue, owner *string, expiresOn *time.Time) {
		folded, foldErr := foldProjectIssues(ctx, store, project.ID)
		require.NoError(t, foldErr)
		foldedIssue, ok := folded.Issues[issue.UID]
		require.True(t, ok, "issue %s must replay from its events", issue.UID)
		if owner == nil {
			assert.Nil(t, foldedIssue.Owner, "folded owner must match the persisted row")
		} else {
			require.NotNil(t, foldedIssue.Owner)
			assert.Equal(t, *owner, *foldedIssue.Owner, "folded owner must match the persisted row")
		}
		if expiresOn == nil {
			assert.Nil(t, foldedIssue.AssignmentExpiresOn, "folded deadline must match the persisted row")
		} else {
			require.NotNil(t, foldedIssue.AssignmentExpiresOn)
			assert.Equal(t, expiresOn.UTC().Format(db.EventTimestampFormat),
				*foldedIssue.AssignmentExpiresOn, "folded deadline must match the persisted row")
		}
	}

	// A newer import that replaces the owner adopts the replacement owner and
	// clears the stale deadline; sweeping past that deadline afterwards must
	// neither emit an expiry nor unassign the replacement owner.
	replaced := imported("timed-replace", nil, base, true)
	staleDeadline := claimTimed(replaced, "agent-one")
	replacement := "agent-two"
	replaced = imported("timed-replace", &replacement, base.Add(2*time.Hour), false)
	require.NotNil(t, replaced.Owner)
	assert.Equal(t, replacement, *replaced.Owner)
	assert.Nil(t, replaced.AssignmentExpiresOn,
		"an import that replaces the owner must clear the stale assignment deadline")
	requireFolded(replaced, &replacement, nil)
	sweepEvents, err := store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: staleDeadline.Add(time.Minute),
	})
	if err != nil {
		return err
	}
	assert.Empty(t, sweepEvents, "a stale deadline must not unassign the replacement owner")
	afterSweep, err := store.IssueByID(ctx, replaced.ID)
	if err != nil {
		return err
	}
	if assert.NotNil(t, afterSweep.Owner) {
		assert.Equal(t, replacement, *afterSweep.Owner)
	}
	assert.Nil(t, afterSweep.AssignmentExpiresOn)

	// An import unassignment (nil and empty-string owners both normalize to
	// unassigned) must succeed without violating the owner/expiry constraint
	// and clear the deadline alongside the owner.
	for _, tc := range []struct {
		externalID string
		owner      *string
	}{
		{externalID: "timed-unassign-nil", owner: nil},
		{externalID: "timed-unassign-empty", owner: new(string)},
	} {
		unassigned := imported(tc.externalID, nil, base, true)
		claimTimed(unassigned, "agent-three")
		unassigned = imported(tc.externalID, tc.owner, base.Add(3*time.Hour), false)
		assert.Nil(t, unassigned.Owner,
			"an import unassignment must clear the owner without a constraint failure")
		assert.Nil(t, unassigned.AssignmentExpiresOn,
			"an import unassignment must clear the assignment deadline")
		requireFolded(unassigned, nil, nil)
	}

	// A newer import that keeps the normalized owner and changes unrelated
	// content must preserve the live deadline; folded state matches the row.
	keptOwner := "agent-keep"
	kept := imported("timed-keep", nil, base, true)
	liveDeadline := claimTimed(kept, keptOwner)
	kept = imported("timed-keep", &keptOwner, base.Add(4*time.Hour), false)
	require.NotNil(t, kept.Owner)
	assert.Equal(t, keptOwner, *kept.Owner)
	require.NotNil(t, kept.AssignmentExpiresOn,
		"an import that keeps the owner must preserve the live deadline")
	assert.True(t, liveDeadline.Equal(*kept.AssignmentExpiresOn))
	requireFolded(kept, &keptOwner, &liveDeadline)
	return nil
}

// foldProjectIssues folds one project's event log into its replay projection.
func foldProjectIssues(ctx context.Context, store db.Storage, projectID int64) (db.FoldProjection, error) {
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: projectID, Limit: 1000})
	if err != nil {
		return db.FoldProjection{}, err
	}
	foldEvents := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		foldEvents = append(foldEvents, db.FoldEvent{
			UID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID: event.ProjectUID, IssueUID: pointerString(event.IssueUID),
			RelatedIssueUID: pointerString(event.RelatedIssueUID), Type: event.Type,
			Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
			CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat),
			Payload:   jsontext.Value(event.Payload),
		})
	}
	return db.FoldEvents(foldEvents), nil
}

func checkExternalImportEdgeCases(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	if err := checkImportPresentationAndLegacyKeys(ctx, t, store); err != nil {
		return err
	}
	if err := checkImportCorrectedCreationTime(ctx, t, store); err != nil {
		return err
	}
	if err := checkImportLocalLinkOwnership(ctx, t, store); err != nil {
		return err
	}
	if err := checkImportParentConflict(ctx, t, store); err != nil {
		return err
	}
	return checkImportValidationAndWriteGate(ctx, t, store)
}

func checkImportPresentationAndLegacyKeys(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-presentation")
	if err != nil {
		return err
	}
	createdAt := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	sourceAt := createdAt.Add(time.Hour)
	initial := db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "legacy-issue", Title: "Original title", Body: "body", Author: "alice",
			Status: "open", CreatedAt: createdAt, UpdatedAt: sourceAt,
			Comments: []db.ImportComment{{
				ExternalID: "legacy-comment", Author: "bob", Body: "legacy note", CreatedAt: sourceAt,
			}},
		}},
	}
	if _, _, err := store.ImportBatch(ctx, initial); err != nil {
		return err
	}
	corrected := initial
	corrected.Items = []db.ImportItem{{
		ExternalID: "legacy-issue", Title: "[External 1] Original title", Body: "body",
		Author: "alice", Status: "open", CreatedAt: createdAt, UpdatedAt: sourceAt,
	}}
	result, events, err := store.ImportBatch(ctx, corrected)
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Updated)
	require.Len(t, events, 1)
	assert.Equal(t, "issue.updated", events[0].Type)
	payload := db.PayloadMap(jsontext.Value(events[0].Payload))
	title, _ := db.StringValue(payload["title"])
	oldTitle, _ := db.StringValue(payload["old_title"])
	assert.Equal(t, "[External 1] Original title", title)
	assert.Equal(t, "Original title", oldTitle)

	legacyMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "legacy-issue")
	if err != nil {
		return err
	}
	require.NotNil(t, legacyMapping.IssueID)
	localTitle := "Locally edited title"
	if _, _, _, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: *legacyMapping.IssueID, Title: &localTitle, Actor: "local-author",
	}); err != nil {
		return err
	}
	corrected.Items[0].Title = "[External 1] Another title"
	result, events, err = store.ImportBatch(ctx, corrected)
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Unchanged)
	assert.Empty(t, events)
	issue, err := store.IssueByID(ctx, *legacyMapping.IssueID)
	if err != nil {
		return err
	}
	assert.Equal(t, localTitle, issue.Title)

	canonical := initial
	canonical.Items = []db.ImportItem{{
		ExternalID: "canonical-issue", LegacyExternalIDs: []string{"legacy-issue"},
		Title: localTitle, Body: "body", Author: "alice", Status: "open",
		CreatedAt: createdAt, UpdatedAt: sourceAt,
		Comments: []db.ImportComment{{
			ExternalID: "canonical-comment", LegacyExternalIDs: []string{"legacy-comment"},
			Author: "bob", Body: "legacy note", CreatedAt: sourceAt,
		}},
	}}
	result, _, err = store.ImportBatch(ctx, canonical)
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Unchanged)
	assert.Zero(t, result.Comments)
	canonicalMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "canonical-issue")
	if err != nil {
		return err
	}
	require.NotNil(t, canonicalMapping.IssueID)
	assert.Equal(t, *legacyMapping.IssueID, *canonicalMapping.IssueID)
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "legacy-issue")
	assert.ErrorIs(t, err, db.ErrNotFound)
	comments, err := store.CommentsByIssue(ctx, *canonicalMapping.IssueID)
	if err != nil {
		return err
	}
	assert.Len(t, comments, 1)
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "comment", "legacy-comment")
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "comment", "canonical-comment")
	assert.NoError(t, err)
	return nil
}

func checkImportCorrectedCreationTime(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-created-at")
	if err != nil {
		return err
	}
	realCreated := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	realClosed := realCreated.Add(24 * time.Hour)
	synthetic := realCreated.Add(9 * 24 * time.Hour)
	newer := synthetic.Add(5 * 24 * time.Hour)
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "created-at", Title: "Open", Author: "alice", Status: "open",
			CreatedAt: synthetic, UpdatedAt: synthetic,
		}},
	}); err != nil {
		return err
	}
	reason := "done"
	result, events, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "created-at", Title: "Closed", Author: "alice", Status: "closed",
			ClosedReason: &reason, CreatedAt: realCreated, UpdatedAt: newer, ClosedAt: &realClosed,
		}},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Updated)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "created-at")
	if err != nil {
		return err
	}
	require.NotNil(t, mapping.IssueID)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	if err != nil {
		return err
	}
	assert.True(t, issue.CreatedAt.Equal(realCreated))
	require.NotNil(t, issue.ClosedAt)
	assert.True(t, issue.ClosedAt.Equal(realClosed))
	require.NotEmpty(t, events)
	payload := db.PayloadMap(jsontext.Value(events[0].Payload))
	createdValue, _ := db.StringValue(payload["created_at"])
	assert.Equal(t, "2026-07-01T10:00:00.000Z", createdValue)
	return nil
}

func checkImportLocalLinkOwnership(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-local-link")
	if err != nil {
		return err
	}
	firstAt := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	baseItems := []db.ImportItem{
		{ExternalID: "left", Title: "Left", Author: "alice", Status: "open", CreatedAt: firstAt, UpdatedAt: firstAt},
		{ExternalID: "right", Title: "Right", Author: "bob", Status: "open", CreatedAt: firstAt, UpdatedAt: firstAt},
	}
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: baseItems,
	}); err != nil {
		return err
	}
	leftMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "left")
	if err != nil {
		return err
	}
	rightMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "right")
	if err != nil {
		return err
	}
	require.NotNil(t, leftMapping.IssueID)
	require.NotNil(t, rightMapping.IssueID)
	localLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: *leftMapping.IssueID, ToIssueID: *rightMapping.IssueID,
		Type: "blocks", Author: "local-author",
	})
	if err != nil {
		return err
	}
	secondAt := firstAt.Add(time.Hour)
	baseItems[0].Title = "Left updated"
	baseItems[0].UpdatedAt = secondAt
	baseItems[0].Links = []db.ImportLink{{Type: "blocks", TargetExternalID: "right"}}
	result, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: baseItems,
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Updated)
	assert.Zero(t, result.Links)
	_, err = store.ImportMappingBySource(ctx, project.ID, "tracker", "link", "left:blocks:right")
	assert.ErrorIs(t, err, db.ErrNotFound)
	baseItems[0].Title = "Left updated again"
	baseItems[0].UpdatedAt = secondAt.Add(time.Hour)
	baseItems[0].Links = nil
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: baseItems,
	}); err != nil {
		return err
	}
	_, err = store.LinkByID(ctx, localLink.ID)
	assert.NoError(t, err)
	return nil
}

func checkImportParentConflict(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-parent-conflict")
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	items := []db.ImportItem{
		{ExternalID: "child", Title: "Child", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "source-parent", Title: "Source parent", Author: "bob", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "local-parent", Title: "Local parent", Author: "carol", Status: "open", CreatedAt: at, UpdatedAt: at},
	}
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: items,
	}); err != nil {
		return err
	}
	childMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "child")
	if err != nil {
		return err
	}
	sourceParentMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "source-parent")
	if err != nil {
		return err
	}
	localParentMapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "local-parent")
	if err != nil {
		return err
	}
	require.NotNil(t, childMapping.IssueID)
	require.NotNil(t, sourceParentMapping.IssueID)
	require.NotNil(t, localParentMapping.IssueID)
	localParent, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: *childMapping.IssueID, ToIssueID: *localParentMapping.IssueID,
		Type: "parent", Author: "local-author",
	})
	if err != nil {
		return err
	}
	items[0].Title = "Child from source"
	items[0].UpdatedAt = at.Add(time.Hour)
	items[0].Links = []db.ImportLink{{Type: "parent", TargetExternalID: "source-parent"}}
	params := db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: items,
	}
	_, _, err = store.ImportBatch(ctx, params)
	assert.ErrorIs(t, err, db.ErrParentAlreadySet)
	child, err := store.IssueByID(ctx, *childMapping.IssueID)
	if err != nil {
		return err
	}
	assert.Equal(t, "Child", child.Title, "failed parent reconciliation must roll back issue updates")
	params.PreserveLocalParentConflicts = true
	result, _, err := store.ImportBatch(ctx, params)
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Updated)
	_, err = store.LinkByID(ctx, localParent.ID)
	assert.NoError(t, err)
	_, err = store.LinkByEndpoints(ctx, *childMapping.IssueID, *sourceParentMapping.IssueID, "parent")
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkImportValidationAndWriteGate(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-validation")
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Actor: "import-agent"})
	assert.ErrorIs(t, err, db.ErrImportValidation)
	for _, item := range []db.ImportItem{
		{ExternalID: "invalid-title", Title: "before\x00after", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "invalid-body", Title: "Task", Body: "before\x00after", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "invalid-date", Title: "Task", DeadlineOn: new("tomorrow"), Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
	} {
		_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: "tracker", Actor: "import-agent", Items: []db.ImportItem{item}})
		assert.ErrorIs(t, err, db.ErrImportValidation, item.ExternalID)
	}
	issues, listErr := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID, Limit: 100})
	if listErr != nil {
		return listErr
	}
	assert.Empty(t, issues, "a rejected import must not persist its invalid issue")
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{
			{ExternalID: "one", Title: "One", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at,
				Comments: []db.ImportComment{{ExternalID: "duplicate", Author: "alice", Body: "one", CreatedAt: at}}},
			{ExternalID: "two", Title: "Two", Author: "bob", Status: "open", CreatedAt: at, UpdatedAt: at,
				Comments: []db.ImportComment{{ExternalID: "duplicate", Author: "bob", Body: "two", CreatedAt: at}}},
		},
	})
	assert.ErrorIs(t, err, db.ErrImportValidation)

	readOnlyProject, err := store.CreateProject(ctx, "external-import-read-only")
	if err != nil {
		return err
	}
	hubUID, err := uid.New()
	if err != nil {
		return err
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: readOnlyProject.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 51, HubProjectUID: hubUID,
		ReplayHorizonEventID: 1, Enabled: true,
	})
	if err != nil {
		return err
	}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: readOnlyProject.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "blocked", Title: "Blocked", Author: "alice", Status: "open",
			CreatedAt: at, UpdatedAt: at,
		}},
	})
	assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
	return nil
}

func checkImportTransactionRollback(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-rollback")
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "rollback", Title: "Must roll back", Author: "alice",
			Status: "open", CreatedAt: at, UpdatedAt: at,
			Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "missing"}},
		}},
	})
	require.Error(t, err)
	issues, listErr := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID, Limit: 100})
	if listErr != nil {
		return listErr
	}
	assert.Empty(t, issues)
	_, mappingErr := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "rollback")
	assert.ErrorIs(t, mappingErr, db.ErrNotFound)
	return nil
}

func checkImportIssueSyncGuard(ctx context.Context, t *testing.T, store db.Storage) error {
	for _, provider := range []string{"example", "github", "notion", "plane", "twenty"} {
		if err := checkImportIssueSyncGuardProvider(ctx, t, store, provider); err != nil {
			return err
		}
	}
	return nil
}

func checkImportIssueSyncGuardProvider(ctx context.Context, t *testing.T, store db.Storage, provider string) error {
	project, err := store.CreateProject(ctx, provider+"-import-guard")
	if err != nil {
		return err
	}
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: provider, SourceKey: provider + ":guard",
		RemoteID: "guard", DisplayName: "Guarded import", Config: jsontext.Value(`{}`),
		IntervalSeconds: 60,
	})
	if err != nil {
		return err
	}
	started := time.Date(2026, 7, 4, 10, 0, 0, 0, time.UTC)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, provider, started, started.Add(-time.Hour))
	if err != nil {
		return err
	}
	require.True(t, claimed)
	at := started.Add(time.Minute)
	params := db.ImportBatchParams{
		ProjectID: project.ID, Source: provider + ":guard", Actor: "sync-agent",
		IssueSyncGuard: &db.IssueSyncImportGuard{
			BindingID: binding.ID, Provider: provider, StartedAt: started,
		},
		Items: []db.ImportItem{{
			ExternalID: "guarded", Title: "Guarded issue", Author: "sync-agent",
			Status: "open", CreatedAt: at, UpdatedAt: at,
		}},
	}
	result, _, err := store.ImportBatch(ctx, params)
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Created)
	params.IssueSyncGuard = &db.IssueSyncImportGuard{
		BindingID: binding.ID, Provider: provider, StartedAt: started.Add(time.Second),
	}
	_, _, err = store.ImportBatch(ctx, params)
	assert.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	return nil
}

func checkImportFederationActor(ctx context.Context, t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(ctx, "external-import-federated")
	if err != nil {
		return err
	}
	hubUID, err := uid.New()
	if err != nil {
		return err
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 41, HubProjectUID: hubUID, ReplayHorizonEventID: 1,
		PullCursorEventID: 0, PushEnabled: true, Actor: "bound-agent", Enabled: true,
	})
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	result, events, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "request-agent",
		Items: []db.ImportItem{{
			ExternalID: "federated", Title: "Federated import", Author: "source-author",
			Status: "open", CreatedAt: at, UpdatedAt: at,
			Comments: []db.ImportComment{{
				ExternalID: "federated-comment", Author: "source-commenter", Body: "note", CreatedAt: at,
			}},
		}},
	})
	if err != nil {
		return err
	}
	assert.Equal(t, 1, result.Created)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "federated")
	if err != nil {
		return err
	}
	require.NotNil(t, mapping.IssueID)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	if err != nil {
		return err
	}
	assert.Equal(t, "bound-agent", issue.Author)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	if err != nil {
		return err
	}
	require.Len(t, comments, 1)
	assert.Equal(t, "bound-agent", comments[0].Author)
	for _, event := range events {
		assert.Equal(t, "bound-agent", event.Actor)
	}
	return nil
}

// checkImportRelayActor verifies that an import into a relayed project keeps
// its actor and source authors, as the project's local writes do. Only a
// direct push binding replaces them with its bound actor.
func checkImportRelayActor(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "external-import-relayed")
	if err != nil {
		return err
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, PushEnabled: true, Actor: "bound-agent", Enabled: true,
	})
	if err != nil {
		return err
	}
	rootUID := "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	err = store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public,
	})
	if err != nil {
		return err
	}
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000005",
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()},
		LocalActor: "relay-member", ResetEpoch: 1,
	})
	if err != nil {
		return err
	}
	at := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	_, events, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "request-agent",
		Items: []db.ImportItem{{
			ExternalID: "relayed", Title: "Relayed import", Author: "source-author",
			Status: "open", CreatedAt: at, UpdatedAt: at,
			Comments: []db.ImportComment{{
				ExternalID: "relayed-comment", Author: "source-commenter", Body: "note", CreatedAt: at,
			}},
		}},
	})
	if err != nil {
		return err
	}
	require.NotEmpty(t, events)
	for _, event := range events {
		assert.Equal(t, "request-agent", event.Actor)
	}
	mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "relayed")
	if err != nil {
		return err
	}
	require.NotNil(t, mapping.IssueID)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	if err != nil {
		return err
	}
	assert.Equal(t, "source-author", issue.Author)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	if err != nil {
		return err
	}
	require.Len(t, comments, 1)
	assert.Equal(t, "source-commenter", comments[0].Author)
	return nil
}

// checkImportCommentTimestampPrecision verifies that imported comments keep
// sub-millisecond precision in storage and in their issue.commented event
// payloads so replay and federation consumers reconstruct the exact instants
// and ordering. Both comments share one millisecond; backends may round to
// microsecond storage but must never collapse to the millisecond.
func checkImportCommentTimestampPrecision(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "external-import-precision")
	if err != nil {
		return err
	}
	base := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	firstAt := base.Add(500 * time.Microsecond)
	secondAt := base.Add(900 * time.Microsecond)
	if _, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "import-agent",
		Items: []db.ImportItem{{
			ExternalID: "precision-issue", Title: "Precision", Body: "body", Author: "alice",
			Status: "open", CreatedAt: base, UpdatedAt: secondAt,
			Comments: []db.ImportComment{
				{ExternalID: "precision-comment-first", Author: "bob", Body: "first", CreatedAt: firstAt},
				{ExternalID: "precision-comment-second", Author: "bob", Body: "second", CreatedAt: secondAt},
			},
		}},
	}); err != nil {
		return err
	}
	mapping, err := store.ImportMappingBySource(ctx, project.ID, "tracker", "issue", "precision-issue")
	if err != nil {
		return err
	}
	require.NotNil(t, mapping.IssueID)
	comments, err := store.CommentsByIssue(ctx, *mapping.IssueID)
	if err != nil {
		return err
	}
	require.Len(t, comments, 2)
	assert.Equal(t, "first", comments[0].Body)
	assert.Equal(t, "second", comments[1].Body)
	assert.True(t, comments[0].CreatedAt.Equal(firstAt),
		"stored first comment time %v must keep sub-millisecond precision %v", comments[0].CreatedAt, firstAt)
	assert.True(t, comments[1].CreatedAt.Equal(secondAt),
		"stored second comment time %v must keep sub-millisecond precision %v", comments[1].CreatedAt, secondAt)

	events, err := store.EventsAfter(ctx, db.EventsAfterParams{
		AfterID: 0, ProjectID: project.ID, Limit: 100,
	})
	if err != nil {
		return err
	}
	foldEvents := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		foldEvents = append(foldEvents, db.FoldEvent{
			UID:               event.UID,
			OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID:        event.ProjectUID,
			IssueUID:          pointerString(event.IssueUID),
			RelatedIssueUID:   pointerString(event.RelatedIssueUID),
			Type:              event.Type,
			Actor:             event.Actor,
			HLCPhysicalMS:     event.HLCPhysicalMS,
			HLCCounter:        event.HLCCounter,
			CreatedAt:         event.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			Payload:           jsontext.Value(event.Payload),
		})
	}
	folded := db.FoldEvents(foldEvents)
	for _, comment := range comments {
		foldedComment, ok := folded.Comments[comment.UID]
		require.True(t, ok, "comment %s must replay from its events", comment.UID)
		replayedAt, err := time.Parse(time.RFC3339Nano, foldedComment.CreatedAt)
		require.NoError(t, err)
		assert.True(t, replayedAt.Equal(comment.CreatedAt),
			"replayed comment %s time %v must equal stored time %v", comment.UID, replayedAt, comment.CreatedAt)
	}
	return nil
}

// ImportLabelNames returns the names of the labels, in order.
func ImportLabelNames(labels []db.IssueLabel) []string {
	output := make([]string, len(labels))
	for index := range labels {
		output[index] = labels[index].Label
	}
	return output
}

func importCommentBodies(comments []db.Comment) []string {
	output := make([]string, len(comments))
	for index := range comments {
		output[index] = comments[index].Body
	}
	return output
}

func pointerString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func pointerInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func checkImportDeletedIssue(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "import-deleted")
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "github:example/app", Actor: "sync", Items: []db.ImportItem{
		{ExternalID: "a", Title: "A", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "b", Title: "B", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
	}}
	batch.Items[1].Links = []db.ImportLink{{Type: "blocks", TargetExternalID: "a"}}
	result, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Links)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "a")
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, *mapping.IssueID, "alice", "")
	require.NoError(t, err)

	for i := range batch.Items {
		item := &batch.Items[i]
		item.Title += " edited"
		item.UpdatedAt = at.Add(time.Hour)
		item.Comments = []db.ImportComment{{ExternalID: "comment-" + item.ExternalID, Author: "alice", Body: "reply", CreatedAt: item.UpdatedAt}}
	}
	result, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 2, result.Updated)
	require.Equal(t, 2, result.Comments)
	require.Zero(t, result.Links)
	hidden, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.NotNil(t, hidden.DeletedAt)

	batch.Items = batch.Items[1:]
	batch.Items[0].UpdatedAt = at.Add(2 * time.Hour)
	result, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Zero(t, result.Links)

	restored, _, _, err := store.RestoreIssue(ctx, *mapping.IssueID, "alice")
	require.NoError(t, err)
	require.Equal(t, "A edited", restored.Title)
	comments, err := store.CommentsByIssue(ctx, restored.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "reply", comments[0].Body)
	return nil
}
