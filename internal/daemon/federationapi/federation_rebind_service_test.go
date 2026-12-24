package federationapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

type rebindBlockingClaimCommitStore struct {
	db.Storage
	commitStarted chan struct{}
	commitRelease chan struct{}
}

func (s rebindBlockingClaimCommitStore) ApplyClaimStatus(
	ctx context.Context,
	projectID int64,
	issueUID string,
	status db.ClaimStatus,
) error {
	close(s.commitStarted)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.commitRelease:
	}
	return s.Storage.ApplyClaimStatus(ctx, projectID, issueUID, status)
}

func TestRebindFederationReplicaWaitsForImmediateClaimForwardCommit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		suffix string
		body   []byte
	}{
		{name: "acquire", method: http.MethodPost, suffix: "lease/actions/acquire", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","claim_kind":"hard"}`)},
		{name: "renew", method: http.MethodPost, suffix: "lease/actions/renew", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","ttl_seconds":300}`)},
		{name: "release", method: http.MethodPost, suffix: "lease/actions/release", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","reason":"done"}`)},
		{name: "status", method: http.MethodGet, suffix: "lease"},
		{name: "show refresh", method: http.MethodGet},
		{name: "claim gate refresh", method: http.MethodPatch, body: []byte(`{"actor":"sync-agent","title":"updated title"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			commitStarted := make(chan struct{})
			commitRelease := make(chan struct{})
			var releaseOnce sync.Once
			releaseCommit := func() { releaseOnce.Do(func() { close(commitRelease) }) }
			t.Cleanup(releaseCommit)

			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "claim target",
				Author:    "tester",
			})
			require.NoError(t, err)

			now := time.Now().UTC()
			claim := &api.IssueClaimOut{
				ClaimUID:          daemontest.ReplicaLocalProjectUID,
				ProjectID:         42,
				IssueUID:          issue.UID,
				Holder:            "sync-agent",
				HolderInstanceUID: store.InstanceUID(),
				ClientKind:        "cli",
				ClaimKind:         "hard",
				AcquiredAt:        now,
				Revision:          1,
				UpdatedAt:         now,
			}
			oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
						Held: true,
						Holder: api.ClaimPrincipalOut{
							HolderInstanceUID: store.InstanceUID(), Holder: "sync-agent", ClientKind: "cli",
						},
						Claim: claim, HubNow: now,
					}))
					return
				}
				require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{
					Granted: true,
					Holder: api.ClaimPrincipalOut{
						HolderInstanceUID: store.InstanceUID(), Holder: "sync-agent", ClientKind: "cli",
					},
					Claim: claim,
				}))
			}))
			t.Cleanup(oldHub.Close)

			binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke,
				HubURL: oldHub.URL, HubProjectID: 42, HubProjectUID: project.UID,
				ReplayHorizonEventID: 1, PushEnabled: true, Actor: "sync-agent",
				AllowInsecure: true, Enabled: true,
			})
			require.NoError(t, err)
			credentials := daemontest.NewReplicaCredentialStore()
			credential := daemontest.RebindCredential(oldHub.URL, false, false)
			credential.Capabilities = "claim"
			credentials.Put(project.UID, credential)

			blockingStore := rebindBlockingClaimCommitStore{
				Storage: store, commitStarted: commitStarted, commitRelease: commitRelease,
			}
			server := daemontest.StartTestServer(t, httpd.Config{
				DB: blockingStore, StartedAt: now, FederationCredentials: credentials,
				FederationCatalog: []config.CatalogDaemonConfig{{
					Name: "primary-hub", URL: daemontest.RebindTargetURL,
				}},
				FederationRebindFetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
					return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
				},
			})
			claimPath := daemontest.IssuePathRef(project.ID, issue.ShortID, tc.suffix)
			claimDone := make(chan error, 1)
			go func() {
				req, requestErr := http.NewRequestWithContext(
					ctx, tc.method, server.URL+claimPath, bytes.NewReader(tc.body),
				)
				if requestErr != nil {
					claimDone <- requestErr
					return
				}
				if len(tc.body) > 0 {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, requestErr := http.DefaultClient.Do(req)
				if requestErr != nil {
					claimDone <- requestErr
					return
				}
				_, copyErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if copyErr != nil {
					claimDone <- copyErr
					return
				}
				if closeErr != nil {
					claimDone <- closeErr
					return
				}
				if resp.StatusCode != http.StatusOK {
					claimDone <- fmt.Errorf("claim request returned HTTP %d", resp.StatusCode)
					return
				}
				claimDone <- nil
			}()

			select {
			case <-commitStarted:
			case <-time.After(time.Second):
				t.Fatal("forwarded claim response did not reach its local commit")
			}

			rebindDone := make(chan error, 1)
			go func() {
				req, requestErr := http.NewRequestWithContext(
					ctx,
					http.MethodPost,
					fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/rebind", server.URL, project.ID),
					bytes.NewBufferString(`{"hub_catalog":"primary-hub"}`),
				)
				if requestErr != nil {
					rebindDone <- requestErr
					return
				}
				req.Header.Set("Content-Type", "application/json")
				resp, requestErr := http.DefaultClient.Do(req)
				if requestErr != nil {
					rebindDone <- requestErr
					return
				}
				_, copyErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if copyErr != nil {
					rebindDone <- copyErr
					return
				}
				if closeErr != nil {
					rebindDone <- closeErr
					return
				}
				if resp.StatusCode != http.StatusOK {
					rebindDone <- fmt.Errorf("rebind request returned HTTP %d", resp.StatusCode)
					return
				}
				rebindDone <- nil
			}()

			select {
			case rebindErr := <-rebindDone:
				releaseCommit()
				t.Fatalf("rebind completed before the forwarded claim committed: %v", rebindErr)
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; releaseCommit holds the forwarded claim, so the rebind must not complete
			}

			releaseCommit()
			require.NoError(t, <-claimDone)
			require.NoError(t, <-rebindDone)
			converged, err := store.FederationBindingByProject(ctx, binding.ProjectID)
			require.NoError(t, err)
			assert.Equal(t, daemontest.RebindTargetURL, converged.HubURL)
		})
	}
}
