package storetest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

type countingPushStore struct {
	daemontest.StorageWithTx
	calls int
}

func (s *countingPushStore) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, afterID int64, limit int) ([]db.Event, error) {
	s.calls++
	return s.StorageWithTx.PendingFederationPushEvents(ctx, projectID, origin, afterID, limit)
}

// Rejoin re-offers local-origin history, even after a later summary clears sessions.
func TestRejoinRetainedSessionFeatures(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		projectUID, err := uid.New()
		require.NoError(t, err)
		project, err := store.CreateProjectWithUID(t.Context(), "spoke-"+projectUID, projectUID)
		require.NoError(t, err)
		_, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated issue", Author: "worker"})
		require.NoError(t, err)
		in := daemontest.AdoptionRun(t, store, project, true)
		in.Summary = cron.Summary{Version: 1}
		_, err = store.ObserveCronRun(t.Context(), in)
		require.NoError(t, err)
		before, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		var features atomic.Value
		features.Store(db.CronEventFeature)
		var gets atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			gets.Add(1)
			w.Header().Set(feddb.EventFeaturesHeader, features.Load().(string))
			_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, project.UID)
		}))
		t.Cleanup(server.Close)
		params := daemontest.RejoinParams(project, server.URL)
		params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return server.Client(), nil }
		credentials := daemontest.NewReplicaCredentialStore()
		credentials.Put(project.UID, params.Credential)
		counted := &countingPushStore{StorageWithTx: store.(daemontest.StorageWithTx)}
		_, err = replica.EnsureFederationReplica(t.Context(), counted, credentials, nil, params)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.Zero(t, counted.calls, "rejoin preflight must query cron.run.* in SQL instead of paging all pending events")
		require.Contains(t, err.Error(), feddb.CronRunSessionsEventFeature)
		require.EqualValues(t, 1, gets.Load())
		current, err := store.ProjectByID(t.Context(), project.ID)
		require.NoError(t, err)
		require.Equal(t, project, current)
		_, err = store.FederationBindingByProject(t.Context(), project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
		credential, found, err := credentials.FederationCredential(t.Context(), project.UID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, params.Credential, credential)
		require.Zero(t, credentials.StoreCalls)
		require.Zero(t, credentials.RekeyCalls)
		after, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		require.Equal(t, before, after)
		features.Store(feddb.SupportedEventFeatures)
		result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
		require.NoError(t, err)
		require.Equal(t, project.UID, result.Project.UID)
		binding, err := store.FederationBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		require.True(t, binding.PushEnabled)
		require.Zero(t, binding.PushCursorEventID)
	})
}
