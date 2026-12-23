package storetest

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestRelayCrossProjectLinksHTTP(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		ctx := t.Context()
		_, err := store.EnableProjectFederation(ctx, f.Private.ID, "admin")
		require.NoError(t, err)
		other, err := store.CreateProject(ctx, "other-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "Other issue", Author: "admin"})
		require.NoError(t, err)
		_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: f.Issue.ID, Type: "parent", Author: "admin"})
		require.NoError(t, err)
		_, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		server := daemon.NewServer(httpd.Config{DB: store, RootSigning: httpd.NewRootSigning(db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		endpoint := httptest.NewServer(server.Handler())
		t.Cleanup(endpoint.Close)
		f.Server = endpoint
		status, _, raw := f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation?relay_protocol_version=1", f.Private.ID), "member", nil, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Equal(t, "relay_cross_project_links", daemontest.BridgeErrorCode(t, raw))
		// Ordinary federation metadata still supports legacy cross-project links.
		status, _, raw = f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation", f.Private.ID), "member", nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
	})
}

func TestRelayCrossProjectLinksHTTPProjectGone(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, err := store.EnableProjectFederation(t.Context(), f.Private.ID, "admin")
		require.NoError(t, err)
		server := daemon.NewServer(httpd.Config{DB: daemontest.RelayLinkCheckStore{Storage: store, Err: db.ErrNotFound}, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		endpoint := httptest.NewServer(server.Handler())
		t.Cleanup(endpoint.Close)
		f.Server = endpoint
		status, _, raw := f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation?relay_protocol_version=1", f.Private.ID), "member", nil, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.Equal(t, "project_not_found", daemontest.BridgeErrorCode(t, raw), "a vanished project is not a federation credential failure")
	})
}
