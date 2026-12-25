package storetest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/uid"
)

// D24: omitted enrollment tokens use the saved hub credential without writing it.
func TestAdoptionPreflightEmptyTokenUsesSavedCredential(t *testing.T) {
	t.Setenv("TEST_REPLICA_SIGNING_KEY", strings.Repeat("k", 64))
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		for _, name := range []string{"supporting hub", "explicit signing", "replaced during probe", "removed during probe", "no saved credential", "different origin", "different project", "session-free"} {
			t.Run(name, func(t *testing.T) {
				projectUID, err := uid.New()
				require.NoError(t, err)
				hubUID, err := uid.New()
				require.NoError(t, err)
				project, err := store.CreateProjectWithUID(t.Context(), "spoke-"+projectUID, projectUID)
				require.NoError(t, err)
				daemontest.AdoptionRun(t, store, project, name != "session-free")
				before, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				cursor, err := store.MaxEventID(t.Context())
				require.NoError(t, err)
				runs, err := store.ListCronRuns(t.Context(), db.CronRunList{ProjectID: project.ID})
				require.NoError(t, err)
				credentials := daemontest.NewReplicaCredentialStore()
				var calls atomic.Int32
				var saved, replacement config.FederationCredential
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					switch name {
					case "replaced during probe":
						credentials.Put(hubUID, replacement)
					case "removed during probe":
						_ = credentials.DeleteFederationCredential(t.Context(), hubUID)
					}
					w.Header().Set(feddb.EventFeaturesHeader, feddb.SupportedEventFeatures)
					_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, hubUID)
				}))
				t.Cleanup(server.Close)
				params := daemontest.AdoptionParams(project, server.URL)
				params.HubProjectUID = hubUID
				saved = params.Credential
				saved.Signing = &signingpolicy.Source{KeyID: "saved", KeyEnv: "TEST_REPLICA_SIGNING_KEY", HubURL: server.URL}
				if name == "different origin" {
					saved.HubURL = "http://other.example"
				}
				if name == "different project" {
					saved.HubProjectID++
				}
				replacement = saved
				replacement.Token = "replacement-token"
				if name != "no saved credential" && name != "session-free" {
					credentials.Put(hubUID, saved)
				}
				params.Credential.Token = ""
				if name == "explicit signing" {
					params.Credential.Signing = &signingpolicy.Source{KeyID: "requested", KeyEnv: "TEST_REPLICA_SIGNING_KEY", HubURL: server.URL}
				}
				params.HubClientFactory = func(_ context.Context, c config.FederationCredential) (*http.Client, error) {
					require.Equal(t, saved, c)
					return server.Client(), nil
				}
				_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
				success := name == "supporting hub" || name == "explicit signing" || name == "session-free"
				if success {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
					if name == "replaced during probe" || name == "removed during probe" {
						require.Contains(t, err.Error(), "federation credential changed while contacting the hub")
					}
					current, e := store.ProjectByID(t.Context(), project.ID)
					require.NoError(t, e)
					require.Equal(t, project, current)
					_, e = store.FederationBindingByProject(t.Context(), project.ID)
					require.ErrorIs(t, e, db.ErrNotFound)
					after, e := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
					require.NoError(t, e)
					require.Equal(t, before, after)
					afterCursor, e := store.MaxEventID(t.Context())
					require.NoError(t, e)
					require.Equal(t, cursor, afterCursor)
					afterRuns, e := store.ListCronRuns(t.Context(), db.CronRunList{ProjectID: project.ID})
					require.NoError(t, e)
					require.Equal(t, runs, afterRuns)
				}
				if name == "no saved credential" || name == "different origin" || name == "different project" || name == "session-free" {
					require.Zero(t, calls.Load())
				} else {
					require.EqualValues(t, 1, calls.Load())
				}
				currentCredential, found, err := credentials.FederationCredential(t.Context(), hubUID)
				require.NoError(t, err)
				if name == "no saved credential" || name == "session-free" || name == "removed during probe" {
					require.False(t, found)
				} else {
					require.True(t, found)
					if name == "replaced during probe" {
						require.Equal(t, replacement, currentCredential)
					} else {
						require.Equal(t, saved, currentCredential)
					}
				}
				require.Zero(t, credentials.StoreCalls)
				require.Zero(t, credentials.RekeyCalls)
			})
		}
	})
}
