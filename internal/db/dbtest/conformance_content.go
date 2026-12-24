package dbtest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func createIssueFixture(
	ctx context.Context,
	store db.Storage,
	projectName string,
	title string,
	author string,
	owner *string,
) (issueFixture, error) {
	project, err := store.CreateProject(ctx, projectName)
	if err != nil {
		return issueFixture{}, fmt.Errorf("create fixture project: %w", err)
	}
	issue, err := createFixtureIssue(ctx, store, project.ID, title, author, owner)
	if err != nil {
		return issueFixture{}, err
	}
	return issueFixture{Project: project, Issue: issue}, nil
}

func createFixtureIssue(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	title string,
	author string,
	owner *string,
) (db.Issue, error) {
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectID,
		Title:     title,
		Author:    author,
		Owner:     owner,
	})
	if err != nil {
		return db.Issue{}, fmt.Errorf("create fixture issue: %w", err)
	}
	return issue, nil
}

// checkIssueRelationships pins the one typed relationship record against the
// two places the per-kind predicates deliberately diverge: a blocker in an
// archived project hydrates into BlockedBy but must not set ActivelyBlocked,
// and a soft-deleted parent is still a parent.
func checkIssueRelationships(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	home, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		return fmt.Errorf("create home project: %w", err)
	}
	away, err := store.CreateProject(ctx, "hub-project")
	if err != nil {
		return fmt.Errorf("create away project: %w", err)
	}

	newIssue := func(projectID int64, title string) (db.Issue, error) {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Author: "relationship-author",
		})
		return issue, createErr
	}
	subject, err := newIssue(home.ID, "subject")
	if err != nil {
		return fmt.Errorf("create subject: %w", err)
	}
	parent, err := newIssue(home.ID, "parent")
	if err != nil {
		return fmt.Errorf("create parent: %w", err)
	}
	peer, err := newIssue(home.ID, "peer")
	if err != nil {
		return fmt.Errorf("create peer: %w", err)
	}
	downstream, err := newIssue(home.ID, "downstream")
	if err != nil {
		return fmt.Errorf("create downstream: %w", err)
	}
	archivedBlocker, err := newIssue(away.ID, "archived blocker")
	if err != nil {
		return fmt.Errorf("create archived blocker: %w", err)
	}

	for _, link := range []db.CreateLinkParams{
		{FromIssueID: subject.ID, ToIssueID: parent.ID, Type: "parent", Author: "relationship-author"},
		{FromIssueID: subject.ID, ToIssueID: peer.ID, Type: "related", Author: "relationship-author"},
		{FromIssueID: subject.ID, ToIssueID: downstream.ID, Type: "blocks", Author: "relationship-author"},
		{FromIssueID: archivedBlocker.ID, ToIssueID: subject.ID, Type: "blocks", Author: "relationship-author"},
	} {
		if _, linkErr := store.CreateLink(ctx, link); linkErr != nil {
			return fmt.Errorf("create %s link: %w", link.Type, linkErr)
		}
	}

	// Archive the blocker's project: relationship hydration keeps the edge,
	// display policy drops it.
	if _, _, removeErr := store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: away.ID, Actor: "relationship-author", Force: true,
	}); removeErr != nil {
		return fmt.Errorf("archive away project: %w", removeErr)
	}

	byID, err := store.RelationshipsByIssues(ctx, []int64{subject.ID, parent.ID})
	if err != nil {
		return fmt.Errorf("relationships by issues: %w", err)
	}
	subjectRel := byID[subject.ID]
	require.NotNil(t, subjectRel.ParentIssueID)
	assert.Equal(t, parent.ID, *subjectRel.ParentIssueID)
	assert.Equal(t, []int64{downstream.ID}, subjectRel.Blocks)
	assert.Equal(t, []int64{archivedBlocker.ID}, subjectRel.BlockedBy,
		"a blocker in an archived project is still a relationship edge")
	assert.False(t, subjectRel.ActivelyBlocked,
		"display policy excludes blockers whose project is archived")
	assert.Equal(t, []int64{peer.ID}, subjectRel.Related)
	assert.Equal(t, db.ChildCounts{Open: 1, Total: 1}, byID[parent.ID].Children)

	// Children leave the batch when they are deleted or their project is
	// archived, as in ChildCounts; the other linked issues stay readable.
	deletedChild, err := newIssue(home.ID, "deleted child")
	if err != nil {
		return fmt.Errorf("create deleted child: %w", err)
	}
	for _, child := range []db.Issue{deletedChild, archivedBlocker} {
		if _, linkErr := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "relationship-author",
		}); linkErr != nil {
			return fmt.Errorf("create child link: %w", linkErr)
		}
	}
	if _, _, _, deleteErr := store.SoftDeleteIssue(ctx, deletedChild.ID, "relationship-author", ""); deleteErr != nil {
		return fmt.Errorf("soft delete child: %w", deleteErr)
	}
	linkedSubject := db.LinkedIssue{
		ID: subject.ID, UID: subject.UID, ProjectID: home.ID, ShortID: subject.ShortID, Status: "open",
	}
	children, err := store.LinkedChildrenByIssues(ctx, []int64{parent.ID, peer.ID})
	if err != nil {
		return fmt.Errorf("linked children: %w", err)
	}
	assert.Equal(t, map[int64][]db.LinkedIssue{parent.ID: {linkedSubject}}, children)
	linked, err := store.LinkedIssuesByIDs(ctx, []int64{subject.ID, deletedChild.ID, archivedBlocker.ID, 1 << 40})
	if err != nil {
		return fmt.Errorf("linked issues: %w", err)
	}
	assert.Len(t, linked, 3, "only the unknown ID is omitted")
	assert.Equal(t, linkedSubject, linked[subject.ID])
	assert.Equal(t, away.ID, linked[archivedBlocker.ID].ProjectID)
	assert.Equal(t, deletedChild.UID, linked[deletedChild.ID].UID)

	// A soft-deleted parent is still a parent: the parent query deliberately
	// has no deleted_at filter on the peer, unlike blocks and related.
	if _, _, _, deleteErr := store.SoftDeleteIssue(ctx, parent.ID, "relationship-author", ""); deleteErr != nil {
		return fmt.Errorf("soft delete parent: %w", deleteErr)
	}
	if _, _, _, deleteErr := store.SoftDeleteIssue(ctx, peer.ID, "relationship-author", ""); deleteErr != nil {
		return fmt.Errorf("soft delete peer: %w", deleteErr)
	}
	byID, err = store.RelationshipsByIssues(ctx, []int64{subject.ID})
	if err != nil {
		return fmt.Errorf("relationships after soft delete: %w", err)
	}
	subjectRel = byID[subject.ID]
	require.NotNil(t, subjectRel.ParentIssueID,
		"a soft-deleted parent is still the parent edge")
	assert.Equal(t, parent.ID, *subjectRel.ParentIssueID)
	assert.Empty(t, subjectRel.Related,
		"related hydration filters soft-deleted peers")

	empty, err := store.RelationshipsByIssues(ctx, nil)
	if err != nil {
		return fmt.Errorf("relationships for empty input: %w", err)
	}
	assert.Empty(t, empty)
	linked, err = store.LinkedIssuesByIDs(ctx, nil)
	if err != nil {
		return fmt.Errorf("linked issues for empty input: %w", err)
	}
	assert.Empty(t, linked)
	children, err = store.LinkedChildrenByIssues(ctx, nil)
	if err != nil {
		return fmt.Errorf("linked children for empty input: %w", err)
	}
	assert.Empty(t, children)
	return nil
}

func checkComments(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	originalOwner := "original-author"
	primary, err := createIssueFixture(
		ctx, store, "comment-project", "comment behavior", "original-author", &originalOwner,
	)
	if err != nil {
		return err
	}

	first, createdEvent, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:                primary.Issue.ID,
		Author:                 "original-author",
		Teammate:               "reviewer-7",
		Body:                   "first body",
		IdempotencyKey:         "comment-teammate-1",
		IdempotencyFingerprint: "comment-teammate-fingerprint",
	})
	if err != nil {
		return fmt.Errorf("create first comment: %w", err)
	}
	assert.NotZero(t, first.ID)
	assert.True(t, uid.Valid(first.UID))
	assert.Equal(t, primary.Issue.ID, first.IssueID)
	assert.Equal(t, "original-author", first.Author)
	assert.Equal(t, "reviewer-7", first.Teammate)
	assert.Equal(t, "first body", first.Body)
	assert.False(t, first.CreatedAt.IsZero())
	assert.Equal(t, "issue.commented", createdEvent.Type)
	assert.Equal(t, "original-author", createdEvent.Actor)
	require.NotNil(t, createdEvent.IssueUID)
	assert.Equal(t, primary.Issue.UID, *createdEvent.IssueUID)
	var createdPayload struct {
		CommentUID string `json:"comment_uid"`
		Author     string `json:"author"`
		Teammate   string `json:"teammate"`
		Body       string `json:"body"`
	}
	require.NoError(t, json.Unmarshal([]byte(createdEvent.Payload), &createdPayload))
	assert.Equal(t, first.UID, createdPayload.CommentUID)
	assert.Equal(t, "original-author", createdPayload.Author)
	assert.Equal(t, "reviewer-7", createdPayload.Teammate)
	assert.Equal(t, "first body", createdPayload.Body)
	matched, err := store.LookupCommentIdempotency(
		ctx, primary.Issue.UID, "comment-teammate-1", first.CreatedAt.Add(-time.Minute),
	)
	if err != nil {
		return fmt.Errorf("lookup comment idempotency: %w", err)
	}
	require.NotNil(t, matched)
	assert.Equal(t, "reviewer-7", matched.Comment.Teammate)

	uiStore, ok := store.(db.UIStore)
	require.True(t, ok)
	snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", SelectedIssueUID: primary.Issue.UID,
	})
	if err != nil {
		return fmt.Errorf("read comment UI snapshot: %w", err)
	}
	require.Len(t, snapshot.Comments, 1)
	assert.Equal(t, "reviewer-7", snapshot.Comments[0].Teammate)

	second, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: primary.Issue.ID,
		Author:  "original-author",
		Body:    "second body",
	})
	if err != nil {
		return fmt.Errorf("create second comment: %w", err)
	}
	assert.Empty(t, second.Teammate)
	comments, err := store.CommentsByIssue(ctx, primary.Issue.ID)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	require.Len(t, comments, 2)
	assert.Equal(t, []int64{first.ID, second.ID}, []int64{comments[0].ID, comments[1].ID})
	assert.Equal(t, "reviewer-7", comments[0].Teammate)
	assert.Empty(t, comments[1].Teammate)

	updated, editedEvent, changed, err := store.EditComment(ctx, db.EditCommentParams{
		IssueID:    primary.Issue.ID,
		CommentUID: first.UID,
		Actor:      "comment-editor",
		Body:       "edited body",
	})
	if err != nil {
		return fmt.Errorf("edit comment: %w", err)
	}
	assert.True(t, changed)
	require.NotNil(t, editedEvent)
	assert.Equal(t, "issue.comment_edited", editedEvent.Type)
	assert.Equal(t, "comment-editor", editedEvent.Actor)
	assert.Equal(t, "edited body", updated.Body)
	assert.Equal(t, first.Author, updated.Author)
	assert.Equal(t, first.Teammate, updated.Teammate)
	assert.Equal(t, first.CreatedAt, updated.CreatedAt)
	body, err := store.CommentBodyByID(ctx, first.ID)
	if err != nil {
		return fmt.Errorf("comment body by ID: %w", err)
	}
	assert.Equal(t, "edited body", body)

	unchanged, noEvent, changed, err := store.EditComment(ctx, db.EditCommentParams{
		IssueID:    primary.Issue.ID,
		CommentUID: first.UID,
		Actor:      "comment-editor",
		Body:       "edited body",
	})
	if err != nil {
		return fmt.Errorf("repeat comment edit: %w", err)
	}
	assert.False(t, changed)
	assert.Nil(t, noEvent)
	assert.Equal(t, updated, unchanged)
	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{
		IssueID: primary.Issue.ID, CommentUID: first.UID, Actor: "comment-editor", Body: " ",
	})
	assert.Error(t, err)
	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{
		IssueID: primary.Issue.ID, CommentUID: "missing-comment", Actor: "comment-editor", Body: "replacement",
	})
	assert.ErrorIs(t, err, db.ErrNotFound)

	other, err := createIssueFixture(ctx, store, "other-comment-project", "scoped comment", "original-author", nil)
	if err != nil {
		return err
	}
	otherComment, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: other.Issue.ID, Author: "original-author", Body: "outside scope",
	})
	if err != nil {
		return fmt.Errorf("create out-of-scope comment: %w", err)
	}
	rewrite, err := store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
		ProjectID: primary.Project.ID,
		Actor:     "project-manager",
		From:      "original-author",
		To:        "renamed-author",
	})
	if err != nil {
		return fmt.Errorf("rewrite author identity: %w", err)
	}
	assert.True(t, rewrite.Changed)
	assert.Equal(t, int64(1), rewrite.IssueAuthors)
	assert.Equal(t, int64(1), rewrite.IssueOwners)
	assert.Equal(t, int64(2), rewrite.CommentAuthors)
	assert.Equal(t, int64(0), rewrite.LinkAuthors)
	assert.Equal(t, int64(4), rewrite.Total())
	require.NotNil(t, rewrite.Event)
	assert.Equal(t, "project.author_rewritten", rewrite.Event.Type)

	rewrittenIssue, err := store.IssueByID(ctx, primary.Issue.ID)
	if err != nil {
		return fmt.Errorf("read rewritten issue: %w", err)
	}
	assert.Equal(t, "renamed-author", rewrittenIssue.Author)
	require.NotNil(t, rewrittenIssue.Owner)
	assert.Equal(t, "renamed-author", *rewrittenIssue.Owner)
	comments, err = store.CommentsByIssue(ctx, primary.Issue.ID)
	if err != nil {
		return fmt.Errorf("list rewritten comments: %w", err)
	}
	require.Len(t, comments, 2)
	assert.Equal(t, "renamed-author", comments[0].Author)
	assert.Equal(t, "reviewer-7", comments[0].Teammate)
	assert.Equal(t, "renamed-author", comments[1].Author)
	assert.Empty(t, comments[1].Teammate)
	outsideComments, err := store.CommentsByIssue(ctx, other.Issue.ID)
	if err != nil {
		return fmt.Errorf("list out-of-scope comments: %w", err)
	}
	require.Len(t, outsideComments, 1)
	assert.Equal(t, otherComment.Author, outsideComments[0].Author)

	noRewrite, err := store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
		ProjectID: primary.Project.ID,
		Actor:     "project-manager",
		From:      "absent-author",
		To:        "renamed-author",
	})
	if err != nil {
		return fmt.Errorf("repeat author rewrite: %w", err)
	}
	assert.False(t, noRewrite.Changed)
	assert.Zero(t, noRewrite.Total())
	assert.Nil(t, noRewrite.Event)

	cursorBefore, err := uiStore.UIEventCursor(ctx)
	if err != nil {
		return fmt.Errorf("read event cursor before invalid comment: %w", err)
	}
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: primary.Issue.ID, Author: "original-author", Teammate: "reviewer/7", Body: "invalid",
	})
	assert.Error(t, err)
	comments, err = store.CommentsByIssue(ctx, primary.Issue.ID)
	if err != nil {
		return fmt.Errorf("list comments after invalid teammate: %w", err)
	}
	assert.Len(t, comments, 2)
	cursorAfter, err := uiStore.UIEventCursor(ctx)
	if err != nil {
		return fmt.Errorf("read event cursor after invalid comment: %w", err)
	}
	assert.Equal(t, cursorBefore, cursorAfter)
	return nil
}

func checkLabels(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	fixture, err := createIssueFixture(ctx, store, "label-project", "first labeled issue", "label-author", nil)
	if err != nil {
		return err
	}
	second, err := createFixtureIssue(ctx, store, fixture.Project.ID, "second labeled issue", "label-author", nil)
	if err != nil {
		return err
	}

	priority, err := store.AddLabel(ctx, fixture.Issue.ID, "priority:high", "label-author")
	if err != nil {
		return fmt.Errorf("add direct label: %w", err)
	}
	assert.Equal(t, fixture.Issue.ID, priority.IssueID)
	assert.Equal(t, "priority:high", priority.Label)
	assert.Equal(t, "label-author", priority.Author)
	assert.False(t, priority.CreatedAt.IsZero())
	_, err = store.AddLabel(ctx, fixture.Issue.ID, "priority:high", "label-author")
	assert.ErrorIs(t, err, db.ErrLabelExists)
	for _, invalid := range []string{"", "UPPER", "with space", "invalid!"} {
		_, err = store.AddLabel(ctx, fixture.Issue.ID, invalid, "label-author")
		assert.ErrorIs(t, err, db.ErrLabelInvalid, "label=%q", invalid)
	}
	_, err = store.AddLabel(ctx, fixture.Issue.ID, "blank-author", "")
	assert.Error(t, err)
	assert.NotErrorIs(t, err, db.ErrLabelInvalid)

	bug, labeledEvent, err := store.AddLabelAndEvent(ctx, fixture.Issue.ID, db.LabelEventParams{
		EventType: "issue.labeled",
		Label:     "bug",
		Actor:     "label-author",
	})
	if err != nil {
		return fmt.Errorf("add label and event: %w", err)
	}
	assert.Equal(t, "bug", bug.Label)
	assert.Equal(t, "issue.labeled", labeledEvent.Type)
	assert.Equal(t, "label-author", labeledEvent.Actor)
	var labeledPayload struct {
		IssueUID string `json:"issue_uid"`
		Label    string `json:"label"`
	}
	require.NoError(t, json.Unmarshal([]byte(labeledEvent.Payload), &labeledPayload))
	assert.Equal(t, fixture.Issue.UID, labeledPayload.IssueUID)
	assert.Equal(t, "bug", labeledPayload.Label)

	hasBug, err := store.HasLabel(ctx, fixture.Issue.ID, "bug")
	if err != nil {
		return fmt.Errorf("check attached label: %w", err)
	}
	assert.True(t, hasBug)
	hasMissing, err := store.HasLabel(ctx, fixture.Issue.ID, "missing")
	if err != nil {
		return fmt.Errorf("check absent label: %w", err)
	}
	assert.False(t, hasMissing)
	byEndpoints, err := store.LabelByEndpoints(ctx, fixture.Issue.ID, "bug")
	if err != nil {
		return fmt.Errorf("label by endpoints: %w", err)
	}
	assert.Equal(t, bug, byEndpoints)
	_, err = store.LabelByEndpoints(ctx, fixture.Issue.ID, "missing")
	assert.ErrorIs(t, err, db.ErrNotFound)

	rows, err := store.LabelsByIssue(ctx, fixture.Issue.ID)
	if err != nil {
		return fmt.Errorf("labels by issue: %w", err)
	}
	require.Len(t, rows, 2)
	assert.Equal(t, []string{"bug", "priority:high"}, []string{rows[0].Label, rows[1].Label})
	values, err := store.LabelsForIssue(ctx, fixture.Issue.ID)
	if err != nil {
		return fmt.Errorf("label values by issue: %w", err)
	}
	assert.Equal(t, []string{"bug", "priority:high"}, values)

	_, err = store.AddLabel(ctx, second.ID, "bug", "label-author")
	if err != nil {
		return fmt.Errorf("add second issue label: %w", err)
	}
	counts, err := store.LabelCounts(ctx, fixture.Project.ID)
	if err != nil {
		return fmt.Errorf("label counts: %w", err)
	}
	assert.Equal(t, []db.LabelCount{{Label: "bug", Count: 2}, {Label: "priority:high", Count: 1}}, counts)

	other, err := createIssueFixture(ctx, store, "outside-label-project", "outside issue", "label-author", nil)
	if err != nil {
		return err
	}
	_, err = store.AddLabel(ctx, other.Issue.ID, "outside", "label-author")
	if err != nil {
		return fmt.Errorf("add out-of-scope label: %w", err)
	}
	byIssues, err := store.LabelsByIssues(ctx, fixture.Project.ID, []int64{
		fixture.Issue.ID, second.ID, other.Issue.ID,
	})
	if err != nil {
		return fmt.Errorf("labels by issues: %w", err)
	}
	assert.Equal(t, map[int64][]string{
		fixture.Issue.ID: {"bug", "priority:high"},
		second.ID:        {"bug"},
	}, byIssues)
	empty, err := store.LabelsByIssues(ctx, fixture.Project.ID, nil)
	if err != nil {
		return fmt.Errorf("labels by empty issue set: %w", err)
	}
	assert.Empty(t, empty)

	_, _, _, err = store.SoftDeleteIssue(ctx, second.ID, "label-author", "")
	if err != nil {
		return fmt.Errorf("soft delete labeled issue: %w", err)
	}
	counts, err = store.LabelCounts(ctx, fixture.Project.ID)
	if err != nil {
		return fmt.Errorf("label counts after deletion: %w", err)
	}
	assert.Equal(t, []db.LabelCount{{Label: "bug", Count: 1}, {Label: "priority:high", Count: 1}}, counts)

	if err := store.RemoveLabel(ctx, fixture.Issue.ID, "priority:high"); err != nil {
		return fmt.Errorf("remove direct label: %w", err)
	}
	err = store.RemoveLabel(ctx, fixture.Issue.ID, "priority:high")
	assert.ErrorIs(t, err, db.ErrNotFound)
	unlabeledEvent, err := store.RemoveLabelAndEvent(ctx, fixture.Issue.ID, db.LabelEventParams{
		EventType: "issue.unlabeled",
		Label:     "bug",
		Actor:     "label-author",
	})
	if err != nil {
		return fmt.Errorf("remove label and event: %w", err)
	}
	assert.Equal(t, "issue.unlabeled", unlabeledEvent.Type)
	var unlabeledPayload struct {
		IssueUID string `json:"issue_uid"`
		Label    string `json:"label"`
	}
	require.NoError(t, json.Unmarshal([]byte(unlabeledEvent.Payload), &unlabeledPayload))
	assert.Equal(t, fixture.Issue.UID, unlabeledPayload.IssueUID)
	assert.Equal(t, "bug", unlabeledPayload.Label)
	_, err = store.RemoveLabelAndEvent(ctx, fixture.Issue.ID, db.LabelEventParams{
		EventType: "issue.unlabeled", Label: "bug", Actor: "label-author",
	})
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkChangeLabels(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "change-labels-project")
	if err != nil {
		return err
	}
	// Imported issues keep the updated_at they are given, so a store that
	// skips the touch, or touches on a no-op, leaves a visible difference.
	importedAt := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	imported, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "tracker", Actor: "label-author",
		Items: []db.ImportItem{
			{
				ExternalID: "swap", Title: "swap labels", Author: "label-author", Status: "open",
				CreatedAt: importedAt, UpdatedAt: importedAt, Labels: []string{"ready-for-agent"},
			},
			{
				ExternalID: "settled", Title: "already swapped", Author: "label-author", Status: "open",
				CreatedAt: importedAt, UpdatedAt: importedAt, Labels: []string{"ready-for-human"},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("import fixtures: %w", err)
	}
	require.Len(t, imported.Items, 2)
	importedIssue := func(i int) db.Issue {
		t.Helper()
		issue, err := store.IssueByShortID(ctx, project.ID, imported.Items[i].IssueShortID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.True(t, issue.UpdatedAt.Equal(importedAt), "fixture keeps the imported updated_at")
		return issue
	}
	before, settled := importedIssue(0), importedIssue(1)
	issueID := before.ID
	labelNames := func() []string {
		t.Helper()
		rows, err := store.LabelsByIssue(ctx, issueID)
		require.NoError(t, err)
		names := make([]string, 0, len(rows))
		for _, row := range rows {
			names = append(names, row.Label)
		}
		return names
	}
	eventCount := func() int {
		t.Helper()
		events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 1000})
		require.NoError(t, err)
		return len(events)
	}
	labelEventPayload := func(e db.Event) (label, updatedAt string) {
		t.Helper()
		var payload struct {
			IssueUID  string `json:"issue_uid"`
			Label     string `json:"label"`
			UpdatedAt string `json:"updated_at"`
		}
		require.NoError(t, json.Unmarshal([]byte(e.Payload), &payload))
		assert.Equal(t, before.UID, payload.IssueUID)
		return payload.Label, payload.UpdatedAt
	}

	params := db.ChangeLabelsParams{
		Add:    []string{"ready-for-human"},
		Remove: []string{"ready-for-agent"},
		Actor:  "label-author",
	}
	labels, events, err := store.ChangeLabelsAndEvents(ctx, issueID, params)
	if err != nil {
		return fmt.Errorf("swap labels: %w", err)
	}
	assert.Equal(t, []string{"ready-for-human"}, labels)
	require.Len(t, events, 2)
	assert.Equal(t, "issue.unlabeled", events[0].Type)
	assert.Equal(t, "issue.labeled", events[1].Type)
	assert.Equal(t, "label-author", events[0].Actor)
	assert.Equal(t, "label-author", events[1].Actor)
	removedLabel, removedAt := labelEventPayload(events[0])
	addedLabel, addedAt := labelEventPayload(events[1])
	assert.Equal(t, "ready-for-agent", removedLabel)
	assert.Equal(t, "ready-for-human", addedLabel)
	assert.Equal(t, removedAt, addedAt, "events of one call share a timestamp")
	assert.Less(t, events[0].ID, events[1].ID)
	assert.Equal(t, []string{"ready-for-human"}, labelNames())
	after, err := store.IssueByID(ctx, issueID)
	require.NoError(t, err)
	touchedAt, err := time.Parse(time.RFC3339Nano, addedAt)
	require.NoError(t, err)
	assert.True(t, after.UpdatedAt.Equal(touchedAt), "updated_at %v is the call's timestamp %s", after.UpdatedAt, addedAt)
	assert.True(t, after.UpdatedAt.After(before.UpdatedAt), "updated_at must move")
	assert.Equal(t, before.Revision+1, after.Revision, "label edits advance revision")

	eventsBeforeNoop := eventCount()
	labels, events, err = store.ChangeLabelsAndEvents(ctx, settled.ID, params)
	if err != nil {
		return fmt.Errorf("swap already applied: %w", err)
	}
	assert.Equal(t, []string{"ready-for-human"}, labels)
	assert.Empty(t, events)
	assert.Equal(t, eventsBeforeNoop, eventCount())
	unchanged, err := store.IssueByID(ctx, settled.ID)
	require.NoError(t, err)
	assert.True(t, unchanged.UpdatedAt.Equal(importedAt), "no-op call must not touch updated_at")
	assert.Equal(t, settled.Revision, unchanged.Revision, "no-op call must not bump revision")

	labels, events, err = store.ChangeLabelsAndEvents(ctx, issueID, db.ChangeLabelsParams{
		Remove: []string{"ready-for-human"}, Actor: "label-author",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{}, labels, "no labels is an empty slice, not nil")
	assert.Len(t, events, 1)
	_, err = store.AddLabel(ctx, issueID, "ready-for-human", "label-author")
	require.NoError(t, err)

	eventsBeforeInvalid := eventCount()
	_, events, err = store.ChangeLabelsAndEvents(ctx, issueID, db.ChangeLabelsParams{
		Add:    []string{"fine-label", "Not Valid!"},
		Remove: []string{"ready-for-human"},
		Actor:  "label-author",
	})
	assert.ErrorIs(t, err, db.ErrLabelInvalid)
	assert.Empty(t, events)
	assert.Equal(t, []string{"ready-for-human"}, labelNames(), "invalid add must roll back earlier changes")
	assert.Equal(t, eventsBeforeInvalid, eventCount())

	_, _, err = store.ChangeLabelsAndEvents(ctx, issueID+1_000_000, params)
	assert.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkLinksAndRelationshipProjections(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	primary, err := createIssueFixture(ctx, store, "relationship-project", "open child", "link-author", nil)
	if err != nil {
		return err
	}
	closedChild, err := createFixtureIssue(ctx, store, primary.Project.ID, "closed child", "link-author", nil)
	if err != nil {
		return err
	}
	blocker, err := createFixtureIssue(ctx, store, primary.Project.ID, "blocker", "link-author", nil)
	if err != nil {
		return err
	}
	relatedA, err := createFixtureIssue(ctx, store, primary.Project.ID, "related a", "link-author", nil)
	if err != nil {
		return err
	}
	eventSource, err := createFixtureIssue(ctx, store, primary.Project.ID, "event source", "link-author", nil)
	if err != nil {
		return err
	}
	alternateParent, err := createFixtureIssue(ctx, store, primary.Project.ID, "alternate parent", "link-author", nil)
	if err != nil {
		return err
	}

	other, err := createIssueFixture(ctx, store, "peer-relationship-project", "cross-project parent", "link-author", nil)
	if err != nil {
		return err
	}
	blocked, err := createFixtureIssue(ctx, store, other.Project.ID, "blocked issue", "link-author", nil)
	if err != nil {
		return err
	}
	relatedB, err := createFixtureIssue(ctx, store, other.Project.ID, "related b", "link-author", nil)
	if err != nil {
		return err
	}
	eventTarget, err := createFixtureIssue(ctx, store, other.Project.ID, "event target", "link-author", nil)
	if err != nil {
		return err
	}

	parentLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: primary.Issue.ID,
		ToIssueID:   other.Issue.ID,
		Type:        "parent",
		Author:      "link-author",
	})
	if err != nil {
		return fmt.Errorf("create cross-project parent link: %w", err)
	}
	assert.NotZero(t, parentLink.ID)
	assert.Equal(t, primary.Issue.UID, parentLink.FromIssueUID)
	assert.Equal(t, other.Issue.UID, parentLink.ToIssueUID)
	assert.Equal(t, "parent", parentLink.Type)
	assert.False(t, parentLink.CreatedAt.IsZero())
	closedParentLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: closedChild.ID, ToIssueID: other.Issue.ID, Type: "parent", Author: "link-author",
	})
	if err != nil {
		return fmt.Errorf("create second child link: %w", err)
	}

	byID, err := store.LinkByID(ctx, parentLink.ID)
	if err != nil {
		return fmt.Errorf("link by ID: %w", err)
	}
	byEndpoints, err := store.LinkByEndpoints(ctx, primary.Issue.ID, other.Issue.ID, "parent")
	if err != nil {
		return fmt.Errorf("link by endpoints: %w", err)
	}
	assert.Equal(t, parentLink, byID)
	assert.Equal(t, parentLink, byEndpoints)
	_, err = store.LinkByID(ctx, parentLink.ID+100000)
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.LinkByEndpoints(ctx, primary.Issue.ID, other.Issue.ID, "blocks")
	assert.ErrorIs(t, err, db.ErrNotFound)

	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: primary.Issue.ID, ToIssueID: other.Issue.ID, Type: "parent", Author: "link-author",
	})
	assert.ErrorIs(t, err, db.ErrLinkExists)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: primary.Issue.ID, ToIssueID: alternateParent.ID, Type: "parent", Author: "link-author",
	})
	assert.ErrorIs(t, err, db.ErrParentAlreadySet)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: primary.Issue.ID, ToIssueID: primary.Issue.ID, Type: "related", Author: "link-author",
	})
	assert.ErrorIs(t, err, db.ErrSelfLink)

	parent, err := store.ParentOf(ctx, primary.Issue.ID)
	if err != nil {
		return fmt.Errorf("parent of child: %w", err)
	}
	assert.Equal(t, other.Issue.ID, parent.ToIssueID)
	relationships, err := store.RelationshipsByIssues(ctx, []int64{primary.Issue.ID, closedChild.ID, blocker.ID})
	if err != nil {
		return fmt.Errorf("relationships by issues: %w", err)
	}
	require.NotNil(t, relationships[primary.Issue.ID].ParentIssueID)
	assert.Equal(t, other.Issue.ID, *relationships[primary.Issue.ID].ParentIssueID)
	require.NotNil(t, relationships[closedChild.ID].ParentIssueID)
	assert.Equal(t, other.Issue.ID, *relationships[closedChild.ID].ParentIssueID)
	assert.Nil(t, relationships[blocker.ID].ParentIssueID)
	parentShortIDs, err := store.ParentShortIDsByIssues(ctx, []int64{primary.Issue.ID, closedChild.ID})
	if err != nil {
		return fmt.Errorf("parent short IDs: %w", err)
	}
	assert.Equal(t, map[int64]string{
		primary.Issue.ID: other.Issue.ShortID,
		closedChild.ID:   other.Issue.ShortID,
	}, parentShortIDs)
	// Scoped clients must not learn relationship endpoints in projects outside
	// their admitted project set. Legacy close auditing uses this lookup to
	// render the current parent, so both backends must hide this cross-project
	// parent for a caller admitted only to the child's project.
	scopedParentShortIDs, err := store.ParentShortIDsByIssues(
		db.WithAuthorizedProjects(ctx, []string{primary.Project.UID}),
		[]int64{primary.Issue.ID, closedChild.ID},
	)
	if err != nil {
		return fmt.Errorf("scoped parent short IDs: %w", err)
	}
	assert.Empty(t, scopedParentShortIDs,
		"scoped parent lookup must not expose short IDs in an inaccessible project")

	_, _, _, err = store.CloseIssue(ctx, closedChild.ID, "done", "link-author", "", nil)
	if err != nil {
		return fmt.Errorf("close child: %w", err)
	}
	relationships, err = store.RelationshipsByIssues(ctx, []int64{other.Issue.ID})
	if err != nil {
		return fmt.Errorf("child relationships: %w", err)
	}
	assert.Equal(t, db.ChildCounts{Open: 1, Total: 2}, relationships[other.Issue.ID].Children)
	children, err := store.ChildrenOfIssue(ctx, other.Issue.ID)
	if err != nil {
		return fmt.Errorf("children of issue: %w", err)
	}
	require.Len(t, children, 2)
	assert.Equal(t, []int64{closedChild.ID, primary.Issue.ID}, []int64{children[0].ID, children[1].ID})
	openChildren, totalOpen, err := store.OpenChildrenOf(ctx, other.Issue.ID, 1)
	if err != nil {
		return fmt.Errorf("open children: %w", err)
	}
	assert.Equal(t, 1, totalOpen)
	require.Len(t, openChildren, 1)
	assert.Equal(t, primary.Issue.ID, openChildren[0].ID)
	parentLinks, err := store.LinksByIssue(ctx, other.Issue.ID)
	if err != nil {
		return fmt.Errorf("links by issue: %w", err)
	}
	require.Len(t, parentLinks, 2)

	blockLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: blocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "link-author",
	})
	if err != nil {
		return fmt.Errorf("create blocks link: %w", err)
	}
	assert.NotZero(t, blockLink.ID)
	relationships, err = store.RelationshipsByIssues(ctx, []int64{blocker.ID, blocked.ID})
	if err != nil {
		return fmt.Errorf("block relationships: %w", err)
	}
	assert.Equal(t, []int64{blocked.ID}, relationships[blocker.ID].Blocks)
	assert.Equal(t, []int64{blocker.ID}, relationships[blocked.ID].BlockedBy)
	assert.True(t, relationships[blocked.ID].ActivelyBlocked)
	_, _, _, err = store.CloseIssue(ctx, blocker.ID, "done", "link-author", "", nil)
	if err != nil {
		return fmt.Errorf("close blocker: %w", err)
	}
	relationships, err = store.RelationshipsByIssues(ctx, []int64{blocked.ID})
	if err != nil {
		return fmt.Errorf("relationships after blocker close: %w", err)
	}
	assert.False(t, relationships[blocked.ID].ActivelyBlocked)

	relatedLink, err := store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: relatedA.ID, ToIssueID: relatedB.ID, Type: "related", Author: "link-author",
	})
	if err != nil {
		return fmt.Errorf("create related link: %w", err)
	}
	assert.NotZero(t, relatedLink.ID)
	relationships, err = store.RelationshipsByIssues(ctx, []int64{relatedA.ID, relatedB.ID})
	if err != nil {
		return fmt.Errorf("related relationships: %w", err)
	}
	assert.Equal(t, []int64{relatedB.ID}, relationships[relatedA.ID].Related)
	assert.Equal(t, []int64{relatedA.ID}, relationships[relatedB.ID].Related)

	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: other.Issue.ID,
		ToIssueID:   primary.Issue.ID,
		Type:        "parent",
		Author:      "link-author",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: other.Issue.ID,
		FromShortID:  other.Issue.ShortID,
		FromUID:      other.Issue.UID,
		ToShortID:    primary.Issue.ShortID,
		ToUID:        primary.Issue.UID,
		Actor:        "link-author",
	})
	assert.ErrorIs(t, err, db.ErrParentCycle)

	eventLink, linkedEvent, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: eventSource.ID,
		ToIssueID:   eventTarget.ID,
		Type:        "related",
		Author:      "link-author",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: eventSource.ID,
		FromShortID:  eventSource.ShortID,
		FromUID:      eventSource.UID,
		ToShortID:    eventTarget.ShortID,
		ToUID:        eventTarget.UID,
	})
	if err != nil {
		return fmt.Errorf("create link and event: %w", err)
	}
	assert.Equal(t, "link-author", eventLink.Author)
	assert.Equal(t, "issue.linked", linkedEvent.Type)
	assert.Equal(t, "link-author", linkedEvent.Actor)
	require.NotNil(t, linkedEvent.RelatedIssueID)
	assert.Equal(t, eventTarget.ID, *linkedEvent.RelatedIssueID)
	var linkedPayload struct {
		LinkID  int64  `json:"link_id"`
		Type    string `json:"type"`
		FromUID string `json:"from_uid"`
		ToUID   string `json:"to_uid"`
	}
	require.NoError(t, json.Unmarshal([]byte(linkedEvent.Payload), &linkedPayload))
	assert.Equal(t, eventLink.ID, linkedPayload.LinkID)
	assert.Equal(t, "related", linkedPayload.Type)
	assert.Equal(t, eventSource.UID, linkedPayload.FromUID)
	assert.Equal(t, eventTarget.UID, linkedPayload.ToUID)

	unlinkedEvent, err := store.DeleteLinkAndEvent(ctx, eventLink, db.LinkEventParams{
		EventType:    "issue.unlinked",
		EventIssueID: eventSource.ID,
		FromShortID:  eventSource.ShortID,
		FromUID:      eventSource.UID,
		ToShortID:    eventTarget.ShortID,
		ToUID:        eventTarget.UID,
		Actor:        "unlink-author",
	})
	if err != nil {
		return fmt.Errorf("delete link and event: %w", err)
	}
	assert.Equal(t, "issue.unlinked", unlinkedEvent.Type)
	assert.Equal(t, "unlink-author", unlinkedEvent.Actor)
	_, err = store.LinkByID(ctx, eventLink.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.DeleteLinkAndEvent(ctx, eventLink, db.LinkEventParams{
		EventType: "issue.unlinked", EventIssueID: eventSource.ID, Actor: "unlink-author",
	})
	assert.ErrorIs(t, err, db.ErrNotFound)

	if err := store.DeleteLinkByID(ctx, closedParentLink.ID); err != nil {
		return fmt.Errorf("delete link by ID: %w", err)
	}
	err = store.DeleteLinkByID(ctx, closedParentLink.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.ParentOf(ctx, closedChild.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)

	emptyRelationships, err := store.RelationshipsByIssues(ctx, nil)
	if err != nil {
		return fmt.Errorf("empty relationship projection: %w", err)
	}
	assert.Empty(t, emptyRelationships)
	return nil
}

func checkReadyQueuesAndDiscovery(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	alice := "alice"
	primary, err := createIssueFixture(
		ctx, store, "discovery-project", "login crash", "discovery-author", &alice,
	)
	if err != nil {
		return err
	}
	newBody := "browser failure"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{
		IssueID: primary.Issue.ID, Body: &newBody, Actor: "discovery-author",
	})
	if err != nil {
		return fmt.Errorf("add discovery body: %w", err)
	}
	_, err = store.AddLabel(ctx, primary.Issue.ID, "bug", "discovery-author")
	if err != nil {
		return fmt.Errorf("add bug label: %w", err)
	}
	_, err = store.AddLabel(ctx, primary.Issue.ID, "p0", "discovery-author")
	if err != nil {
		return fmt.Errorf("add priority label: %w", err)
	}
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: primary.Issue.ID,
		Actor:   "discovery-author",
		Patch: map[string]jsontext.Value{
			"lane": jsontext.Value(`"deploy"`),
		},
	})
	if err != nil {
		return fmt.Errorf("add discovery metadata: %w", err)
	}
	blocker, err := createFixtureIssue(ctx, store, primary.Project.ID, "open dependency", "discovery-author", nil)
	if err != nil {
		return err
	}
	blocked, err := createFixtureIssue(ctx, store, primary.Project.ID, "login blocked", "discovery-author", nil)
	if err != nil {
		return err
	}
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: blocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "discovery-author",
	})
	if err != nil {
		return fmt.Errorf("create readiness blocker: %w", err)
	}
	closed, err := createFixtureIssue(ctx, store, primary.Project.ID, "login closed", "discovery-author", nil)
	if err != nil {
		return err
	}
	_, _, _, err = store.CloseIssue(ctx, closed.ID, "done", "discovery-author", "", nil)
	if err != nil {
		return fmt.Errorf("close discovery issue: %w", err)
	}
	deleted, err := createFixtureIssue(ctx, store, primary.Project.ID, "deletedtoken", "discovery-author", nil)
	if err != nil {
		return err
	}
	_, _, _, err = store.SoftDeleteIssue(ctx, deleted.ID, "discovery-author", "")
	if err != nil {
		return fmt.Errorf("delete discovery issue: %w", err)
	}
	other, err := createIssueFixture(ctx, store, "other-discovery-project", "login elsewhere", "discovery-author", nil)
	if err != nil {
		return err
	}
	someday, err := createFixtureIssue(ctx, store, primary.Project.ID, "someday parked", "discovery-author", nil)
	if err != nil {
		return err
	}
	somedayFalse, err := createFixtureIssue(ctx, store, primary.Project.ID, "someday false", "discovery-author", nil)
	if err != nil {
		return err
	}
	futureScheduled, err := createFixtureIssue(ctx, store, primary.Project.ID, "future scheduled", "discovery-author", nil)
	if err != nil {
		return err
	}
	todayScheduled, err := createFixtureIssue(ctx, store, primary.Project.ID, "today scheduled", "discovery-author", nil)
	if err != nil {
		return err
	}
	pastScheduled, err := createFixtureIssue(ctx, store, primary.Project.ID, "past scheduled", "discovery-author", nil)
	if err != nil {
		return err
	}
	westScheduled, err := createFixtureIssue(ctx, store, primary.Project.ID, "west scheduled", "discovery-author", nil)
	if err != nil {
		return err
	}
	eastScheduled, err := createFixtureIssue(ctx, store, primary.Project.ID, "east scheduled", "discovery-author", nil)
	if err != nil {
		return err
	}
	pastInstant, err := createFixtureIssue(ctx, store, primary.Project.ID, "past instant", "discovery-author", nil)
	if err != nil {
		return err
	}
	futureInstant, err := createFixtureIssue(ctx, store, primary.Project.ID, "future instant", "discovery-author", nil)
	if err != nil {
		return err
	}
	legacyRecurrenceIssue, err := createFixtureIssue(
		ctx, store, primary.Project.ID, "legacy recurrence timezone", "discovery-author", nil,
	)
	if err != nil {
		return err
	}
	_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: legacyRecurrenceIssue.ID,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: primary.Project.ID, Actor: "discovery-author", Rule: "FREQ=DAILY;COUNT=2",
			DTStart: "2026-09-01", Timezone: "America/Los_Angeles",
			Template: db.RecurrenceTemplate{Title: "legacy recurrence timezone"},
		},
	})
	if err != nil {
		return fmt.Errorf("attach legacy recurrence issue: %w", err)
	}
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: legacyRecurrenceIssue.ID, Actor: "discovery-author",
		Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`null`)},
	})
	if err != nil {
		return fmt.Errorf("remove legacy recurrence issue timezone: %w", err)
	}
	patchMetadata := func(issue db.Issue, patch map[string]jsontext.Value) error {
		_, patchErr := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID,
			Actor:   "discovery-author",
			Patch:   patch,
		})
		return patchErr
	}
	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	today := now.UTC()
	if err := patchMetadata(someday, map[string]jsontext.Value{"someday": jsontext.Value(`true`)}); err != nil {
		return fmt.Errorf("park someday issue: %w", err)
	}
	if err := patchMetadata(somedayFalse, map[string]jsontext.Value{"someday": jsontext.Value(`false`)}); err != nil {
		return fmt.Errorf("set false someday metadata: %w", err)
	}
	if err := patchMetadata(futureScheduled, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.AddDate(1, 0, 0).Format(time.DateOnly))),
	}); err != nil {
		return fmt.Errorf("schedule future issue: %w", err)
	}
	if err := patchMetadata(todayScheduled, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.Format(time.DateOnly))),
	}); err != nil {
		return fmt.Errorf("schedule today issue: %w", err)
	}
	if err := patchMetadata(pastScheduled, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.AddDate(-1, 0, 0).Format(time.DateOnly))),
	}); err != nil {
		return fmt.Errorf("schedule past issue: %w", err)
	}
	if err := patchMetadata(westScheduled, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T09:00"`),
		"timezone":     jsontext.Value(`"America/Los_Angeles"`),
	}); err != nil {
		return fmt.Errorf("schedule west-zone issue: %w", err)
	}
	if err := patchMetadata(eastScheduled, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T09:00"`),
		"timezone":     jsontext.Value(`"Asia/Tokyo"`),
	}); err != nil {
		return fmt.Errorf("schedule east-zone issue: %w", err)
	}
	if err := patchMetadata(pastInstant, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:30:00Z"`),
	}); err != nil {
		return fmt.Errorf("schedule due instant: %w", err)
	}
	if err := patchMetadata(futureInstant, map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:31:00Z"`),
	}); err != nil {
		return fmt.Errorf("schedule future instant: %w", err)
	}

	ready, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{At: now})
	if err != nil {
		return fmt.Errorf("ready issues: %w", err)
	}
	assert.Contains(t, issueIDs(ready), primary.Issue.ID)
	assert.Contains(t, issueIDs(ready), blocker.ID)
	assert.NotContains(t, issueIDs(ready), blocked.ID)
	assert.NotContains(t, issueIDs(ready), closed.ID)
	assert.NotContains(t, issueIDs(ready), deleted.ID)
	assert.NotContains(t, issueIDs(ready), someday.ID)
	assert.NotContains(t, issueIDs(ready), futureScheduled.ID)
	assert.Contains(t, issueIDs(ready), somedayFalse.ID)
	assert.Contains(t, issueIDs(ready), todayScheduled.ID)
	assert.Contains(t, issueIDs(ready), pastScheduled.ID)
	assert.NotContains(t, issueIDs(ready), westScheduled.ID)
	assert.Contains(t, issueIDs(ready), eastScheduled.ID)
	assert.Contains(t, issueIDs(ready), pastInstant.ID)
	assert.NotContains(t, issueIDs(ready), futureInstant.ID)
	assert.NotContains(t, issueIDs(ready), legacyRecurrenceIssue.ID,
		"a linked recurrence timezone must precede the daemon or UTC fallback")
	defaultZoneReady, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{
		At: now, DefaultTimezone: "America/Los_Angeles",
	})
	if err != nil {
		return fmt.Errorf("ready issues with default timezone: %w", err)
	}
	assert.NotContains(t, issueIDs(defaultZoneReady), todayScheduled.ID)
	assert.Contains(t, issueIDs(defaultZoneReady), eastScheduled.ID,
		"an issue timezone must override the daemon default")
	owned, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{Owner: "alice"})
	if err != nil {
		return fmt.Errorf("ready issues by owner: %w", err)
	}
	require.Len(t, owned, 1)
	assert.Equal(t, primary.Issue.ID, owned[0].ID)
	unowned, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{Unowned: true})
	if err != nil {
		return fmt.Errorf("ready unowned issues: %w", err)
	}
	assert.NotContains(t, issueIDs(unowned), primary.Issue.ID)
	withLabels, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{
		Labels: []string{"BUG", "p0"},
	})
	if err != nil {
		return fmt.Errorf("ready issues by labels: %w", err)
	}
	require.Len(t, withLabels, 1)
	assert.Equal(t, primary.Issue.ID, withLabels[0].ID)
	withoutBug, err := store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{
		ExcludeLabels: []string{"BUG"},
	})
	if err != nil {
		return fmt.Errorf("ready issues excluding labels: %w", err)
	}
	assert.NotContains(t, issueIDs(withoutBug), primary.Issue.ID)
	limited, err := store.ReadyIssues(ctx, primary.Project.ID, 1, db.ReadyIssuesFilter{At: now})
	if err != nil {
		return fmt.Errorf("limited ready issues: %w", err)
	}
	require.Len(t, limited, 1)
	assert.NotEqual(t, futureInstant.ID, limited[0].ID, "a parked first row must not consume the limit")

	global, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{At: now})
	if err != nil {
		return fmt.Errorf("global ready issues: %w", err)
	}
	globalIDs := readyGlobalIssueIDs(global)
	assert.Contains(t, globalIDs, primary.Issue.ID)
	assert.Contains(t, globalIDs, other.Issue.ID)
	assert.NotContains(t, globalIDs, blocked.ID)
	assert.NotContains(t, globalIDs, someday.ID)
	assert.NotContains(t, globalIDs, futureScheduled.ID)
	assert.Contains(t, globalIDs, somedayFalse.ID)
	assert.Contains(t, globalIDs, todayScheduled.ID)
	assert.Contains(t, globalIDs, pastScheduled.ID)
	assert.NotContains(t, globalIDs, westScheduled.ID)
	assert.Contains(t, globalIDs, eastScheduled.ID)
	assert.Contains(t, globalIDs, pastInstant.ID)
	assert.NotContains(t, globalIDs, futureInstant.ID)
	assert.NotContains(t, globalIDs, legacyRecurrenceIssue.ID)
	for _, row := range global {
		if row.ID == other.Issue.ID {
			assert.Equal(t, other.Project.Name, row.ProjectName)
		}
	}
	globalByLabel, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{Labels: []string{"BUG"}})
	if err != nil {
		return fmt.Errorf("global ready issues by label: %w", err)
	}
	require.Len(t, globalByLabel, 1)
	assert.Equal(t, primary.Issue.ID, globalByLabel[0].ID)
	globalUnowned, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{Unowned: true})
	if err != nil {
		return fmt.Errorf("global ready unowned issues: %w", err)
	}
	globalUnownedIDs := readyGlobalIssueIDs(globalUnowned)
	assert.Contains(t, globalUnownedIDs, blocker.ID)
	assert.Contains(t, globalUnownedIDs, other.Issue.ID)
	assert.NotContains(t, globalUnownedIDs, primary.Issue.ID)
	globalByOwner, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{Owner: "alice"})
	if err != nil {
		return fmt.Errorf("global ready issues by owner: %w", err)
	}
	require.Len(t, globalByOwner, 1)
	assert.Equal(t, primary.Issue.ID, globalByOwner[0].ID)
	globalWithoutBug, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{ExcludeLabels: []string{"bug"}})
	if err != nil {
		return fmt.Errorf("global ready issues excluding label: %w", err)
	}
	globalWithoutBugIDs := readyGlobalIssueIDs(globalWithoutBug)
	assert.NotContains(t, globalWithoutBugIDs, primary.Issue.ID)
	assert.Contains(t, globalWithoutBugIDs, other.Issue.ID)
	globalLimited, err := store.ReadyIssuesGlobal(ctx, 1, db.ReadyIssuesFilter{Unowned: true})
	if err != nil {
		return fmt.Errorf("global ready issues limited: %w", err)
	}
	require.Len(t, globalLimited, 1)
	globalListByOwnerAndLabels, err := store.ListAllIssues(ctx, db.ListAllIssuesParams{
		Status: "open", Owner: "alice", Labels: []string{"BUG", "p0"},
	})
	if err != nil {
		return fmt.Errorf("global list issues by owner and labels: %w", err)
	}
	require.Len(t, globalListByOwnerAndLabels, 1)
	assert.Equal(t, primary.Issue.ID, globalListByOwnerAndLabels[0].ID)
	globalListUnowned, err := store.ListAllIssues(ctx, db.ListAllIssuesParams{Unowned: true})
	if err != nil {
		return fmt.Errorf("global list unowned issues: %w", err)
	}
	assert.NotContains(t, issueIDs(globalListUnowned), primary.Issue.ID)
	globalListWithoutBug, err := store.ListAllIssues(ctx, db.ListAllIssuesParams{ExcludeLabels: []string{"BUG"}})
	if err != nil {
		return fmt.Errorf("global list issues excluding label: %w", err)
	}
	assert.NotContains(t, issueIDs(globalListWithoutBug), primary.Issue.ID)
	assert.Contains(t, issueIDs(globalListWithoutBug), other.Issue.ID)
	globalListByMetadata, err := store.ListAllIssues(ctx, db.ListAllIssuesParams{
		Meta: []db.MetaFilter{{Key: "lane", Value: "deploy", HasValue: true}},
	})
	if err != nil {
		return fmt.Errorf("global list issues by metadata: %w", err)
	}
	require.Len(t, globalListByMetadata, 1)
	assert.Equal(t, primary.Issue.ID, globalListByMetadata[0].ID)
	_, _, _, err = store.CloseIssue(ctx, blocker.ID, "done", "discovery-author", "", nil)
	if err != nil {
		return fmt.Errorf("close readiness blocker: %w", err)
	}
	ready, err = store.ReadyIssues(ctx, primary.Project.ID, 0, db.ReadyIssuesFilter{At: now})
	if err != nil {
		return fmt.Errorf("ready issues after blocker close: %w", err)
	}
	assert.Contains(t, issueIDs(ready), blocked.ID)

	comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: primary.Issue.ID, Author: "discovery-author", Body: "watermelon note",
	})
	if err != nil {
		return fmt.Errorf("create searchable comment: %w", err)
	}
	assert.NotZero(t, comment.ID)
	andMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "login browser", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search all terms: %w", err)
	}
	require.Len(t, andMatches, 1)
	assert.Equal(t, primary.Issue.ID, andMatches[0].Issue.ID)
	assert.Equal(t, []string{"title", "body"}, andMatches[0].MatchedIn)
	commentMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "watermelon", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search comments: %w", err)
	}
	require.Len(t, commentMatches, 1)
	assert.Equal(t, []string{"comments"}, commentMatches[0].MatchedIn)
	require.NoError(t, store.SearchComments(ctx, db.SearchFTSParams{ProjectID: primary.Project.ID, Query: "watermelon"}, commentMatches))
	require.NotNil(t, commentMatches[0].MatchedComment)
	assert.Equal(t, comment.UID, commentMatches[0].MatchedComment.UID)
	assert.Equal(t, "watermelon note", commentMatches[0].MatchedComment.Excerpt)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: primary.Issue.ID, Author: "discovery-author", Body: "safari timeout",
	})
	if err != nil {
		return fmt.Errorf("create second searchable comment: %w", err)
	}
	splitMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "login watermelon safari", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search across comment documents: %w", err)
	}
	require.Len(t, splitMatches, 1)
	assert.Equal(t, primary.Issue.ID, splitMatches[0].Issue.ID)
	assert.Equal(t, []string{"title", "comments"}, splitMatches[0].MatchedIn)
	assert.Nil(t, splitMatches[0].MatchedComment)
	bodyMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "browser watermelon", Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, bodyMatches, 1)
	assert.Equal(t, []string{"body", "comments"}, bodyMatches[0].MatchedIn)
	assert.Nil(t, bodyMatches[0].MatchedComment)
	t.Run("split comment match", func(t *testing.T) {
		for range 2 {
			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: primary.Project.ID, Query: "safari watermelon"})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.NoError(t, store.SearchComments(ctx, db.SearchFTSParams{ProjectID: primary.Project.ID, Query: "safari watermelon"}, hits))
			require.NotNil(t, hits[0].MatchedComment)
			assert.Equal(t, comment.UID, hits[0].MatchedComment.UID)
			assert.Equal(t, "watermelon note", hits[0].MatchedComment.Excerpt)
		}
	})
	var distinctTerms []string
	for n := range 500 {
		distinctTerms = append(distinctTerms, fmt.Sprintf("searchterm%d", n))
	}
	distinctQuery := strings.Join(distinctTerms, " ")
	distinctIssue, err := createFixtureIssue(ctx, store, primary.Project.ID, distinctQuery, "discovery-author", nil)
	if err != nil {
		return err
	}
	t.Run("long distinct terms", func(t *testing.T) {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: primary.Project.ID, Query: distinctQuery})
		require.NoError(t, err)
		require.Equal(t, []int64{distinctIssue.ID}, searchCandidateIDs(hits))
		hits, err = store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: primary.Project.ID, Query: distinctQuery + " absenttoken"})
		require.NoError(t, err)
		require.Empty(t, hits)
	})
	anyMatches, err := store.SearchFTSAny(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "login absenttoken", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search any term: %w", err)
	}
	assert.Contains(t, searchCandidateIDs(anyMatches), primary.Issue.ID)
	assert.Contains(t, searchCandidateIDs(anyMatches), blocked.ID)

	noiseProject, err := store.CreateProject(ctx, "comment-noise-project")
	if err != nil {
		return fmt.Errorf("create comment noise project: %w", err)
	}
	original, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: noiseProject.ID, Title: "login", Body: "crash", Author: "tester",
	})
	if err != nil {
		return fmt.Errorf("create original issue: %w", err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: noiseProject.ID, Title: "unrelated task", Author: "tester",
	})
	if err != nil {
		return fmt.Errorf("create comment noise issue: %w", err)
	}
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, Body: "login crash", Author: "tester",
	})
	if err != nil {
		return fmt.Errorf("create matching noise comment: %w", err)
	}
	noiseMatches, err := store.SearchFTSAny(ctx, db.SearchFTSParams{
		ProjectID: noiseProject.ID, Query: "login crash", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search amid comment noise: %w", err)
	}
	require.Len(t, noiseMatches, 1)
	assert.Equal(t, original.ID, noiseMatches[0].Issue.ID)
	assert.Equal(t, []string{"title", "body"}, noiseMatches[0].MatchedIn)

	sparse, err := createFixtureIssue(ctx, store, primary.Project.ID, "ranktoken once", "discovery-author", nil)
	if err != nil {
		return err
	}
	dense, err := createFixtureIssue(ctx, store, primary.Project.ID,
		"ranktoken ranktoken ranktoken", "discovery-author", nil)
	if err != nil {
		return err
	}
	ranked, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "ranktoken", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search relevance ranking: %w", err)
	}
	require.Len(t, ranked, 2)
	assert.Equal(t, dense.ID, ranked[0].Issue.ID)
	assert.Equal(t, sparse.ID, ranked[1].Issue.ID)
	assert.GreaterOrEqual(t, ranked[0].Score, ranked[1].Score)
	deletedMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "deletedtoken", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("search excluding deleted: %w", err)
	}
	assert.Empty(t, deletedMatches)
	deletedMatches, err = store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "deletedtoken", Limit: 20, IncludeDeleted: true,
	})
	if err != nil {
		return fmt.Errorf("search including deleted: %w", err)
	}
	require.Len(t, deletedMatches, 1)
	assert.Equal(t, deleted.ID, deletedMatches[0].Issue.ID)
	blankMatches, err := store.SearchFTS(ctx, db.SearchFTSParams{
		ProjectID: primary.Project.ID, Query: "   ", Limit: 20,
	})
	if err != nil {
		return fmt.Errorf("blank search: %w", err)
	}
	assert.Empty(t, blankMatches)

	// Label filters narrow FTS candidates inside the SQL, before LIMIT is
	// applied, with the same semantics as ListIssues: AND across Labels,
	// exclusion for ExcludeLabels, case-insensitive on both.
	alpha, err := createFixtureIssue(ctx, store, primary.Project.ID, "alpha payment gateway", "discovery-author", nil)
	if err != nil {
		return err
	}
	if _, err := store.AddLabel(ctx, alpha.ID, "bug", "discovery-author"); err != nil {
		return fmt.Errorf("label alpha bug: %w", err)
	}
	if _, err := store.AddLabel(ctx, alpha.ID, "urgent", "discovery-author"); err != nil {
		return fmt.Errorf("label alpha urgent: %w", err)
	}
	beta, err := createFixtureIssue(ctx, store, primary.Project.ID, "beta payment gateway", "discovery-author", nil)
	if err != nil {
		return err
	}
	if _, err := store.AddLabel(ctx, beta.ID, "bug", "discovery-author"); err != nil {
		return fmt.Errorf("label beta bug: %w", err)
	}
	// gamma's title is the bare query so it is the shortest matching document
	// and therefore the top-ranked hit on both backends; the limit case below
	// depends on the unlabeled issue ranking first.
	gamma, err := createFixtureIssue(ctx, store, primary.Project.ID, "payment gateway", "discovery-author", nil)
	if err != nil {
		return err
	}
	gatewayQuery := db.SearchFTSParams{ProjectID: primary.Project.ID, Query: "payment gateway", Limit: 20}

	unfiltered, err := store.SearchFTS(ctx, gatewayQuery)
	if err != nil {
		return fmt.Errorf("search gateways unfiltered: %w", err)
	}
	assert.ElementsMatch(t, []int64{alpha.ID, beta.ID, gamma.ID}, searchCandidateIDs(unfiltered))

	byLabel := gatewayQuery
	byLabel.Labels = []string{"BUG"}
	labeled, err := store.SearchFTS(ctx, byLabel)
	if err != nil {
		return fmt.Errorf("search gateways by label: %w", err)
	}
	assert.ElementsMatch(t, []int64{alpha.ID, beta.ID}, searchCandidateIDs(labeled))

	byBothLabels := gatewayQuery
	byBothLabels.Labels = []string{"bug", "urgent"}
	bothLabeled, err := store.SearchFTS(ctx, byBothLabels)
	if err != nil {
		return fmt.Errorf("search gateways by all labels: %w", err)
	}
	assert.ElementsMatch(t, []int64{alpha.ID}, searchCandidateIDs(bothLabeled))

	withoutUrgent := gatewayQuery
	withoutUrgent.ExcludeLabels = []string{"urgent"}
	notUrgent, err := store.SearchFTS(ctx, withoutUrgent)
	if err != nil {
		return fmt.Errorf("search gateways excluding label: %w", err)
	}
	assert.ElementsMatch(t, []int64{beta.ID, gamma.ID}, searchCandidateIDs(notUrgent))

	bugNotUrgent := gatewayQuery
	bugNotUrgent.Labels = []string{"bug"}
	bugNotUrgent.ExcludeLabels = []string{"urgent"}
	included, err := store.SearchFTS(ctx, bugNotUrgent)
	if err != nil {
		return fmt.Errorf("search gateways including and excluding labels: %w", err)
	}
	assert.ElementsMatch(t, []int64{beta.ID}, searchCandidateIDs(included))

	// Filtering happens before LIMIT: a limit of 1 spends its single row on a
	// matching issue rather than dropping the match for an unlabeled one.
	//
	// This only bites if the unlabeled issue outranks the labeled ones, so
	// that a filter-after-LIMIT implementation would take gamma and then
	// filter it away to nothing. gamma's title is the bare query, making it
	// the shortest matching document and the top hit on every backend; pin
	// that here so a future fixture edit cannot silently defang the case.
	topHit := gatewayQuery
	topHit.Limit = 1
	unlabeledFirst, err := store.SearchFTS(ctx, topHit)
	if err != nil {
		return fmt.Errorf("search gateways top hit: %w", err)
	}
	require.Len(t, unlabeledFirst, 1)
	require.Equal(t, gamma.ID, unlabeledFirst[0].Issue.ID,
		"unlabeled gamma must rank first, or the limit case below cannot detect filter-after-LIMIT")

	limitedByLabel := gatewayQuery
	limitedByLabel.Labels = []string{"bug"}
	limitedByLabel.Limit = 1
	limitedLabeled, err := store.SearchFTS(ctx, limitedByLabel)
	if err != nil {
		return fmt.Errorf("search gateways by label with limit: %w", err)
	}
	require.Len(t, limitedLabeled, 1)
	assert.Contains(t, []int64{alpha.ID, beta.ID}, limitedLabeled[0].Issue.ID)

	anyBothLabels, err := store.SearchFTSAny(ctx, byBothLabels)
	if err != nil {
		return fmt.Errorf("search any by all labels: %w", err)
	}
	assert.ElementsMatch(t, []int64{alpha.ID}, searchCandidateIDs(anyBothLabels))
	anyWithoutUrgent, err := store.SearchFTSAny(ctx, withoutUrgent)
	if err != nil {
		return fmt.Errorf("search any excluding label: %w", err)
	}
	assert.ElementsMatch(t, []int64{beta.ID, gamma.ID}, searchCandidateIDs(anyWithoutUrgent))

	qualifiers, err := store.IssueQualifiersByUIDs(ctx, []string{
		primary.Issue.UID, other.Issue.UID, "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		return fmt.Errorf("issue qualifiers: %w", err)
	}
	assert.Equal(t, db.IssueQualifier{
		ProjectID: primary.Project.ID, ProjectName: primary.Project.Name, ShortID: primary.Issue.ShortID,
	}, qualifiers[primary.Issue.UID])
	assert.Equal(t, db.IssueQualifier{
		ProjectID: other.Project.ID, ProjectName: other.Project.Name, ShortID: other.Issue.ShortID,
	}, qualifiers[other.Issue.UID])
	assert.NotContains(t, qualifiers, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	emptyQualifiers, err := store.IssueQualifiersByUIDs(ctx, nil)
	if err != nil {
		return fmt.Errorf("empty issue qualifiers: %w", err)
	}
	assert.Empty(t, emptyQualifiers)

	firstPage, err := store.ListIssueContent(ctx, 0, 2)
	if err != nil {
		return fmt.Errorf("first issue content page: %w", err)
	}
	require.Len(t, firstPage, 2)
	assert.Less(t, firstPage[0].ID, firstPage[1].ID)
	secondPage, err := store.ListIssueContent(ctx, firstPage[1].ID, 100)
	if err != nil {
		return fmt.Errorf("second issue content page: %w", err)
	}
	for _, content := range append(firstPage, secondPage...) {
		assert.NotEqual(t, deleted.ID, content.ID)
		assert.NotEmpty(t, content.ProjectUID)
	}
	return nil
}

func checkSearchTokenizerWords(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	tagged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "login 🧪", Author: "tester"})
	require.NoError(t, err)
	plain, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "login", Author: "tester"})
	require.NoError(t, err)
	t.Run("comment excerpt", func(t *testing.T) {
		body := strings.Repeat("context ", 60) + strings.Repeat("界", 210) + " (CAFÉ!)\nStraße " + strings.Repeat("tail ", 60)
		comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: plain.ID, Author: "tester", Body: body})
		require.NoError(t, err)
		queries := map[string]string{"cafe": "CAFÉ"}
		if backend.Name == "postgres" {
			queries["strasse"] = "Straße"
		}
		for query, spelling := range queries {
			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.NoError(t, store.SearchComments(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query}, hits))
			match := hits[0].MatchedComment
			require.NotNil(t, match)
			assert.Equal(t, comment.UID, match.UID)
			assert.Contains(t, match.SuffixPeerUIDs, comment.UID)
			assert.Contains(t, match.Excerpt, spelling)
			assert.NotContains(t, match.Excerpt, "<b>")
			assert.False(t, strings.ContainsAny(match.Excerpt, "\n\r\t\x01\x02"))
			assert.LessOrEqual(t, len([]rune(match.Excerpt)), 160)
		}
	})
	t.Run("comment excerpt marker collision", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, query string
		}{
			{"substring", strings.Repeat("文", 210) + "配送方式確認", "方式"},
			{"long", "before \x01+\x02 " + strings.Repeat("x", 200) + " zephyrmarker after", "zephyrmarker"},
			{"literal signs", "before \x01+\x02 plus \x01-\x02 minus quartzmarker after", "quartzmarker"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: plain.ID, Author: "tester", Body: tc.body})
				require.NoError(t, err)
				hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.query})
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.NotNil(t, hits[0].MatchedComment)
				require.NoError(t, store.SearchComments(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.query}, hits))
				excerpt := hits[0].MatchedComment.Excerpt
				assert.Contains(t, excerpt, tc.query)
				assert.NotContains(t, excerpt, "\x01")
				assert.NotContains(t, excerpt, "\x02")
				if tc.name == "literal signs" {
					assert.Contains(t, excerpt, "+ plus - minus")
				}
			})
		}
	})
	var emojiIDs []int64
	mixedIDs := []int64{tagged.ID, plain.ID}
	if backend.SearchIndexesEmoji {
		emojiIDs = []int64{tagged.ID}
		mixedIDs = emojiIDs
	}
	for name, search := range map[string]func(context.Context, db.SearchFTSParams) ([]db.SearchCandidate, error){
		"all": store.SearchFTS, "any": store.SearchFTSAny,
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				query    string
				all, any []int64
			}{
				{"🧪", emojiIDs, emojiIDs},
				{"!!!", nil, nil},
				{"login !!!", []int64{tagged.ID, plain.ID}, []int64{tagged.ID, plain.ID}},
				{"login 🧪 !!!", mixedIDs, []int64{tagged.ID, plain.ID}},
			} {
				t.Run(tc.query, func(t *testing.T) {
					want := tc.all
					if name == "any" {
						want = tc.any
					}
					hits, err := search(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.query})
					require.NoError(t, err)
					assert.ElementsMatch(t, want, searchCandidateIDs(hits))
				})
			}
		})
	}
	return nil
}

func checkSearchCJK(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	create := func(projectID int64, title, body string) int64 {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: title, Body: body, Author: "tester"})
		require.NoError(t, err)
		return issue.ID
	}
	zh := create(project.ID, "修复登录页面崩溃问题", "사용자설정화면")
	ja := create(project.ID, "ログイン画面がクラッシュする", "")
	create(other.ID, "修复登录页面", "")
	closed := create(project.ID, "修复登录页面", "")
	_, _, _, err = store.CloseIssue(ctx, closed, "done", "tester", "", nil)
	require.NoError(t, err)
	check := func(query string, id int64, fields ...string) {
		t.Helper()
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query, Status: "open"})
		require.NoError(t, err, query)
		if id == 0 {
			assert.Empty(t, hits, query)
			return
		}
		require.Len(t, hits, 1, query)
		assert.Equal(t, id, hits[0].Issue.ID, query)
		assert.Equal(t, fields, hits[0].MatchedIn, query)
	}
	th := create(project.ID, "แก้ไขข้อผิดพลาดในการเข้าสู่ระบบ", "")
	check("แก้ไข", th, "title")
	check("เข้าสู่ระบบ", th, "title")
	check("แกไข", 0)
	check("๒๕๖๗", create(project.ID, "ปีงบประมาณ๒๕๖๗", ""), "title")
	check("ໄຂ", create(project.ID, "ແກ້ໄຂບັນຫາ", ""), "title")
	km := create(project.ID, "ការស្វែងរក", "")
	check("ស្វែង", km, "title")
	check("។", 0)
	check("။", 0)
	check("ស្វែង ។", km, "title")
	check("ស្វែង។", km, "title")
	check("ချက်", create(project.ID, "အချက်အလက်ရှာဖွေခြင်း", ""), "title")
	check("登录", zh, "title")
	check("ログイン", ja, "title")
	check("クラッシュ", ja, "title")
	check("登录。", zh, "title")
	check("登录……", zh, "title")
	check("「登录」", zh, "title")
	check("설정", zh, "body")
	if backend.SearchIndexesEmoji {
		check("登录🧪", 0)
	}
	mixed := create(project.ID, "接口API超时", "")
	check("API超时", mixed, "title")
	check("API", 0)
	price := create(project.ID, "価格は㌔単位", "")
	create(project.ID, "login", "")
	check("login ㌔", 0)
	if backend.Name == "sqlite" {
		create(project.ID, "前É登录後", "")
		check("É登录 é登录", 0)
		check("é登录 É登录", 0)
	}
	check("㌔", price, "title")
	create(project.ID, "API登录", "")
	single, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "API登录"})
	require.NoError(t, err)
	require.Len(t, single, 1)
	repeated, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "API登录 api登录"})
	require.NoError(t, err)
	require.Len(t, repeated, 1)
	assert.Equal(t, single[0].Score, repeated[0].Score)
	check("api，登录", 0)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: zh, Author: "tester", Body: "API 请求超时了"})
	require.NoError(t, err)
	check("请求", zh, "comments")
	check("api 登录", zh, "title", "comments")
	check("missing 登录", 0)
	create(project.ID, "修复注册，apiculture", "")
	check("注册，api", 0)
	registration := create(project.ID, "修复注册流程 api", "")
	check("注册,api", registration, "title")
	check("注册，api", registration, "title")
	create(project.ID, "learn C", "中 example")
	create(project.ID, "C unrelated 中", "")
	check("C#中", 0)
	sharp := create(project.ID, "学习C#中文", "")
	check("C#中", sharp, "title")
	check("C#中 C++中", 0)
	create(project.ID, "使用CSS布局", "")
	check("用C#", 0)
	create(project.ID, "Internet开发计划", "")
	check(".NET开发", 0)
	cost := create(project.ID, "价格是1,000元", "")
	check("1,000元", cost, "title")
	timeout := create(project.ID, "修复登录API timeout", "")
	check("登录API,timeout", timeout, "title")
	node := create(project.ID, "升级node.js版本", "")
	check("node.js版", node, "title")
	accented := create(project.ID, "accented", "前café登录後")
	check("café登录", accented, "body")

	create(project.ID, "body only", "页面刷新失败")
	title := create(project.ID, "页面刷新失败", "")
	newer := create(project.ID, "newer", "")
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: newer, Author: "tester", Body: "页面刷新失败"})
	require.NoError(t, err)
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "刷新", Limit: 1})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, title, hits[0].Issue.ID)
	return nil
}

func checkSearchPaths(t *testing.T, store db.Storage) error {
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	create := func(title, body string) int64 {
		t.Helper()
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: body, Author: "tester"})
		require.NoError(t, err)
		return issue.ID
	}
	auth := create("Fix auth/session.go", "com.example.MenuService.save")
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: auth, Author: "tester", Body: "web/src/App.svelte"})
	require.NoError(t, err)
	check := func(query string, id int64, field string) {
		t.Helper()
		hits, err := store.SearchFTS(t.Context(), db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err, query)
		require.Len(t, hits, 1, query)
		assert.Equal(t, id, hits[0].Issue.ID, query)
		assert.Equal(t, []string{field}, hits[0].MatchedIn, query)
	}
	check("session_go", auth, "title")
	api := create("GET /api/v1/users", "session-2.go")
	create("auth/obsession.gopher", "go ... ends in session")
	trace := create("session of the go", strings.Repeat("go ", 300)+"trace/frame.go")
	create("ends in session", "go starts here")
	check("session.go", auth, "title")
	check("MenuService", auth, "body")
	check("App.svelte", auth, "comments")
	check("2.go", api, "body")
	check("trace/frame.go", trace, "body")
	hits, err := store.SearchFTS(t.Context(), db.SearchFTSParams{ProjectID: project.ID, Query: "session.go,MenuService,App.svelte"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, auth, hits[0].Issue.ID)
	hits, err = store.SearchFTSAny(t.Context(), db.SearchFTSParams{ProjectID: project.ID, Query: "session.go,absent"})
	require.NoError(t, err)
	ids := make([]int64, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Issue.ID)
	}
	assert.Contains(t, ids, auth)
	return nil
}
