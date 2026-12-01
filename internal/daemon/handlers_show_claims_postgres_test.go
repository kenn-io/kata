package daemon_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

func TestShowIssueClaimHubRetryAfterPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	var issues []db.Issue
	for range 30 {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "issue", Author: "tester"})
		require.NoError(t, err)
		issues = append(issues, issue)
		at := time.Now().UTC()
		claim := showIssueCachedClaim(issue, "cached-holder", at)
		claim.ClaimUID = issue.UID
		require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
			Held: true, Holder: db.ClaimPrincipal{HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4CD", Holder: "cached-holder", ClientKind: "cli"}, Claim: claim, HubNow: at,
		}))
	}
	var calls atomic.Int64
	var recovering atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := calls.Add(1)
		if recovering.Load() {
			if call == 2 {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "busy", http.StatusTooManyRequests)
				return
			}
			now := time.Now().UTC()
			_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{
				Held: true, Holder: api.ClaimPrincipalOut{HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", Holder: "fresh-holder", ClientKind: "cli"},
				Claim: showIssueClaimOut(issues[0], "fresh-holder", now), HubNow: now,
			})
			return
		}
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	t.Cleanup(hub.Close)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4AA", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "claim-token", Capabilities: "claim"}))
	server := daemon.NewServer(daemon.ServerConfig{DB: store})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	for _, issue := range issues {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+issuePathRef(project.ID, issue.ShortID, ""), nil)
		require.NoError(t, err)
		resp, err := httpServer.Client().Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body showIssueClaimBody
		require.NoError(t, json.Unmarshal(raw, &body))
		require.NotNil(t, body.Claim)
		assert.Equal(t, "cached-holder", body.Claim.Holder)
		_, err = store.ClaimStatusRefreshError(ctx, project.ID, issue.UID)
		assert.ErrorIs(t, err, db.ErrNotFound)
	}
	assert.EqualValues(t, 1, calls.Load())

	// A new daemon has no outstanding hub wait; its first request starts a
	// short wait that must expire for the same issue that received the 429.
	recovering.Store(true)
	recoveryServer := daemon.NewServer(daemon.ServerConfig{DB: store})
	t.Cleanup(func() { require.NoError(t, recoveryServer.Close()) })
	recoveryHTTP := httptest.NewServer(recoveryServer.Handler())
	t.Cleanup(recoveryHTTP.Close)
	show := func() showIssueClaimBody {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, recoveryHTTP.URL+issuePathRef(project.ID, issues[0].ShortID, ""), nil)
		require.NoError(t, err)
		resp, err := recoveryHTTP.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var body showIssueClaimBody
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		return body
	}
	first := show()
	require.NotNil(t, first.Claim)
	assert.Equal(t, "cached-holder", first.Claim.Holder)
	require.Eventually(t, func() bool {
		body := show()
		return body.Claim != nil && body.Claim.Holder == "fresh-holder"
	}, 3*time.Second, 100*time.Millisecond)
	assert.EqualValues(t, 3, calls.Load())
}
