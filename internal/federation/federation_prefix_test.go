package federation_test

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestSyncFederationOlderSpokeReceivesReadablePrefix(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			server := nativeHTTP(t, hub)
			target, err := url.Parse(server.URL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			var older atomic.Bool
			older.Store(true)
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if older.Load() {
					r.Header.Set(db.EventFeaturesHeader, db.CronEventFeature+","+db.IssueMoveEventFeature)
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			project, err := hub.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			hubBinding, err := hub.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.InstanceUID(), ProjectID: &project.ID, Capabilities: "pull", Actor: "worker"})
			require.NoError(t, err)
			local, err := spoke.CreateProjectWithUID(ctx, "spoke-project", project.UID)
			require.NoError(t, err)
			binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: front.URL, HubProjectID: project.ID, HubProjectUID: project.UID, ReplayHorizonEventID: hubBinding.ReplayHorizonEventID, Enabled: true})
			require.NoError(t, err)
			credential := config.FederationCredential{HubURL: front.URL, HubProjectID: project.ID, Token: grant.Token}
			before, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
			require.NoError(t, err)
			zoned, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
			require.NoError(t, err)
			after, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))
			_, err = spoke.IssueByUID(ctx, before.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.IssueByUID(ctx, zoned.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			binding, err = spoke.FederationBindingByProject(ctx, local.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))
			status, err := spoke.FederationSyncStatusByProject(ctx, local.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, db.IssueDateZoneEventFeature)
			older.Store(false)
			binding, err = spoke.FederationBindingByProject(ctx, local.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, credential))
			for _, issue := range []db.Issue{zoned, after} {
				_, err = spoke.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}
