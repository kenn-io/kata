package storetest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// Complete hydration before delivering the move, so only release-time access
// revision revalidation can prevent the admitted response escaping its scope.
type projectAccessAfterClaimReadStore struct {
	db.Storage
	issueUID  string
	afterRead func() error
}

func (s *projectAccessAfterClaimReadStore) ListPendingClaimRequestsForIssue(ctx context.Context, projectID int64, issueUID string, limit int) ([]db.PendingClaimRequest, error) {
	pending, err := s.Storage.ListPendingClaimRequestsForIssue(ctx, projectID, issueUID, limit)
	if err == nil && issueUID == s.issueUID && s.afterRead != nil {
		after := s.afterRead
		s.afterRead = nil
		err = after()
	}
	return pending, err
}

func TestProjectAccessRechecksCompletedReadAfterFederationMoveReplay(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		hidden := projectAccessHiddenProject(t, store, "replay-hidden")
		_, err := store.SetTeamMembership(t.Context(), f.Team.UID, "other-member", true, "admin")
		require.NoError(t, err)
		for _, project := range []db.Project{f.Private, hidden} {
			_, err := store.EnableProjectFederation(t.Context(), project.ID, "member")
			require.NoError(t, err)
		}
		baselineStatus, _, baselineRaw := f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s", f.Private.ID, f.Issue.ShortID), "member", nil, nil)
		require.Equal(t, http.StatusOK, baselineStatus, string(baselineRaw))

		origin, err := uid.New()
		require.NoError(t, err)
		eventUID, err := uid.New()
		require.NoError(t, err)
		at := time.Now().UTC().Add(time.Second).Truncate(time.Millisecond)
		payload, err := json.Marshal(map[string]any{"issue_uid": f.Issue.UID, "from_project_uid": f.Private.UID, "from_short_id": f.Issue.ShortID, "to_project_uid": hidden.UID, "to_short_id": f.Issue.ShortID, "updated_at": at.Format(time.RFC3339Nano), "snapshot": map[string]string{"uid": f.Issue.UID, "short_id": f.Issue.ShortID, "title": f.Issue.Title, "body": f.Issue.Body, "author": "member", "status": "open"}})
		require.NoError(t, err)
		event := db.RemoteEvent{EventUID: eventUID, OriginInstanceUID: origin, ProjectUID: hidden.UID, ProjectName: hidden.Name, IssueUID: &f.Issue.UID, Type: "issue.moved", Actor: "other-member", Payload: jsontext.Value(payload), HLCPhysicalMS: at.UnixMilli(), CreatedAt: at}
		event.ContentHash, err = db.RemoteEventContentHash(event)
		require.NoError(t, err)
		replayed := false
		var replayErr error
		wrapped := &projectAccessAfterClaimReadStore{Storage: store, issueUID: f.Issue.UID}
		wrapped.afterRead = func() error {
			_, err := store.IngestFederationEvents(t.Context(), db.FederationIngestParams{ProjectID: hidden.ID, SpokeInstanceUID: origin, BoundActor: "other-member", EventFeatures: feddb.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}}})
			replayErr = err
			replayed = err == nil
			return err
		}
		f = projectAccessFixtureWithStorage(t, f, wrapped)
		status, _, raw := f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s", f.Private.ID, f.Issue.ShortID), "member", nil, nil)
		require.NoError(t, replayErr, "replay callback")
		require.True(t, replayed, "the incoming move commits after hydration and before response release: status=%d body=%s", status, raw)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.NotContains(t, string(raw), daemontest.ProjectAccessCanary)
	})
}
