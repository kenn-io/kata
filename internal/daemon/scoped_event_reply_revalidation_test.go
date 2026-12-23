package daemon

import (
	"context"
	"testing"

	"go.kenn.io/kata/internal/testfix"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestScopedReplyTargetReparentedDuringProjectionFailsBufferedResponse(t *testing.T) {
	fixture := testfix.NewLateReplyTarget(t)
	ctx := lateReplyContext(t, fixture)
	principal, ok := PrincipalFromContext(ctx)
	require.True(t, ok)
	require.NotNil(t, principal.Scope)
	allowed, _, err := issueScopedEventMembership(ctx, fixture.Store, *principal.Scope)
	require.NoError(t, err)

	store := &reparentAfterReplyLookupStore{Storage: fixture.Store, parentLinkID: fixture.ParentLinkID}
	projected, visible, err := projectIssueScopedEvents(
		ctx, store, []db.Event{fixture.Event}, allowed, fixture.Project.UID,
	)
	require.NoError(t, err)
	require.Equal(t, []bool{true}, visible)
	require.Contains(t, projected[0].Payload, fixture.TargetUID)

	// Poll and snapshot responses are buffered. The response guard must know
	// about the target resolved during projection and reject it after its move.
	err = validateScopedResponse(ctx, store, *principal.Scope)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 404, apiErr.Status)
}

func TestScopedSSERechecksLateReplyTargetAfterProjection(t *testing.T) {
	fixture := testfix.NewLateReplyTarget(t)
	ctx := lateReplyContext(t, fixture)
	principal, ok := PrincipalFromContext(ctx)
	require.True(t, ok)
	require.NotNil(t, principal.Scope)
	allowed, _, err := issueScopedEventMembership(ctx, fixture.Store, *principal.Scope)
	require.NoError(t, err)

	store := &reparentAfterReplyLookupStore{Storage: fixture.Store, parentLinkID: fixture.ParentLinkID}
	projected, visible, err := projectIssueScopedEvents(
		ctx, store, []db.Event{fixture.Event}, allowed, fixture.Project.UID,
	)
	require.NoError(t, err)
	require.Equal(t, []bool{true}, visible)
	require.Contains(t, projected[0].Payload, fixture.TargetUID)
	// The event has no related-issue envelope because its target arrived after
	// event creation. SSE must resolve the payload target again before writing.
	require.Nil(t, projected[0].RelatedIssueID)

	stillVisible, err := scopedEventStillVisible(ctx, store, projected[0])
	require.NoError(t, err)
	require.False(t, stillVisible)
}

func TestScopedReplyEnvelopeTargetPurgedDuringLookupFailsBufferedResponse(t *testing.T) {
	fixture := testfix.NewLateReplyTarget(t)
	ctx := lateReplyContext(t, fixture)
	_, event, err := fixture.Store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: fixture.Source.ID, Author: "worker-a", Body: "Reply after target arrived",
		ReplyToUID: fixture.TargetUID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	require.NotNil(t, event.RelatedIssueID)
	require.NotNil(t, event.RelatedIssueUID)
	require.NotNil(t, event.RelatedIssueShortID)

	principal, ok := PrincipalFromContext(ctx)
	require.True(t, ok)
	require.NotNil(t, principal.Scope)
	allowed, _, err := issueScopedEventMembership(ctx, fixture.Store, *principal.Scope)
	require.NoError(t, err)

	store := &purgeBeforeReplyLookupStore{Storage: fixture.Store, issueID: *event.RelatedIssueID}
	projected, visible, err := projectIssueScopedEvents(
		ctx, store, []db.Event{event}, allowed, fixture.Project.UID,
	)
	require.NoError(t, err)
	require.Equal(t, []bool{true}, visible)
	require.NotNil(t, projected[0].RelatedIssueUID)
	require.Equal(t, *event.RelatedIssueUID, *projected[0].RelatedIssueUID)
	require.NotContains(t, projected[0].Payload, fixture.TargetUID)
	require.NotNil(t, projected[0].RelatedIssueShortID)
	require.Equal(t, *event.RelatedIssueShortID, *projected[0].RelatedIssueShortID)
	require.Contains(t, db.IssueScopeTargets(ctx), *event.RelatedIssueID,
		"captured envelope targets must be registered even when their comment disappears before lookup")

	err = validateScopedResponse(ctx, store, *principal.Scope)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 404, apiErr.Status)
}

type purgeBeforeReplyLookupStore struct {
	db.Storage
	issueID int64
	purged  bool
}

func (s *purgeBeforeReplyLookupStore) CommentIssueIDsByUIDs(
	ctx context.Context, uids []string,
) (map[string]int64, error) {
	if !s.purged {
		s.purged = true
		if _, err := s.PurgeIssue(ctx, s.issueID, "worker-a", nil); err != nil {
			return nil, err
		}
	}
	//lint:ignore QF1008 The embedded storage call avoids recursively dispatching to this test override.
	return s.Storage.CommentIssueIDsByUIDs(ctx, uids)
}

// lateReplyContext authorizes the fixture's scoped reader.
func lateReplyContext(t *testing.T, fixture testfix.LateReplyTarget) context.Context {
	t.Helper()
	return db.WithIssueScopeTargets(WithPrincipal(t.Context(), principalFromAPIToken(fixture.Token)))
}

type reparentAfterReplyLookupStore struct {
	db.Storage
	parentLinkID int64
	changed      bool
}

func (s *reparentAfterReplyLookupStore) CommentIssueIDsByUIDs(
	ctx context.Context, uids []string,
) (map[string]int64, error) {
	owners, err := s.Storage.CommentIssueIDsByUIDs(ctx, uids)
	if err != nil {
		return nil, err
	}
	if !s.changed {
		s.changed = true
		if err := s.DeleteLinkByID(ctx, s.parentLinkID); err != nil {
			return nil, err
		}
	}
	return owners, nil
}
