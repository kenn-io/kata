package federation_test

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayBridgeSplitsPushRequestsBelowProxyLimit(t *testing.T) {
	ctx := t.Context()
	root := newRelayMatrixNode(t, "sqlite", "root-member")
	relay := newRelayMatrixNode(t, "sqlite", "relay-member")
	project, err := root.Store.CreateProject(ctx, "proxy-sized-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))

	// Wrap root HTTP handler in a reverse proxy that enforces a strict request
	// body limit, returning nginx-style 413 HTML when exceeded.
	const softBatchLimit = 4 << 10
	const proxyLimit = 6 << 10
	var (
		mu              sync.Mutex
		acceptBodySizes []int
		rejectLimit     atomic.Int64
	)
	rejectLimit.Store(proxyLimit)
	rootHandler := root.HTTP.Config.Handler
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
			body, readErr := io.ReadAll(r.Body)
			require.NoError(t, readErr)
			mu.Lock()
			acceptBodySizes = append(acceptBodySizes, len(body))
			mu.Unlock()
			if limit := rejectLimit.Load(); limit > 0 && int64(len(body)) > limit {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(w, "<html><head><title>413 Request Entity Too Large</title></head><body><h1>413 Request Entity Too Large</h1><hr><center>nginx</center></body></html>")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		rootHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	root.HTTP = proxy

	enrollRelayMatrixReplica(t, root, relay, "proxy-sized-alias", false)
	syncRelayMatrixNode(t, relay)
	t.Cleanup(federation.SetRelayPushBatchBodyBytesForTest(softBatchLimit))

	// Create 8 offline tasks with ~1.4 KiB bodies (including characters JSON v1
	// HTML-escapes) on the bridge so the combined batch far exceeds the 6 KiB
	// proxy limit, while split batches stay under the 4 KiB soft cap.
	longBody := strings.Repeat("bridge <offline> & description > text ", 38)
	for i := range 8 {
		_, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: relay.Project.ID,
			Title:     fmt.Sprintf("Offline bridge task %d", i),
			Body:      longBody,
			Author:    "relay-member",
		})
		require.NoError(t, err)
	}

	mu.Lock()
	acceptBodySizes = nil
	mu.Unlock()

	runner := &federation.Runner{DB: relay.Store, Credentials: relay.Credentials}
	for range 4 {
		require.NoError(t, runner.RunOnce(ctx))
	}

	issues, err := root.Store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, issues, 8, "all offline bridge tasks must reach the hub through the size-limited proxy")

	mu.Lock()
	sizes := append([]int(nil), acceptBodySizes...)
	mu.Unlock()
	require.Greater(t, len(sizes), 1, "backlog must be split across multiple relay:accept requests")
	for _, size := range sizes {
		assert.LessOrEqual(t, size, softBatchLimit, "each split request must stay within the soft batch byte limit")
	}

	// A single change larger than the soft limit goes alone. When the proxy
	// rejects it with 413 HTML, the error clearly explains the proxy size refusal
	// instead of dumping raw HTML; once the proxy limit is raised, it arrives.
	oversizedBody := strings.Repeat("oversized single task payload ", 220)
	_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: relay.Project.ID,
		Title:     "Oversized single task",
		Body:      oversizedBody,
		Author:    "relay-member",
	})
	require.NoError(t, err)
	_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: relay.Project.ID,
		Title:     "Small follow-up task",
		Body:      "short",
		Author:    "relay-member",
	})
	require.NoError(t, err)

	mu.Lock()
	acceptBodySizes = nil
	mu.Unlock()

	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	cred, ok, err := relay.Credentials.FederationCredential(ctx, relay.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	pushErr := federation.SyncFederationOnce(ctx, relay.Store, binding, cred)
	require.Error(t, pushErr)
	assert.Contains(t, pushErr.Error(), "413")
	assert.Contains(t, pushErr.Error(), "proxy")
	assert.NotContains(t, pushErr.Error(), "<html>", "proxy HTML body must not leak into status errors")

	status, err := relay.Store.FederationSyncStatusByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastError)
	assert.Contains(t, *status.LastError, "413")
	assert.Contains(t, *status.LastError, "proxy")
	assert.NotContains(t, *status.LastError, "<html>")

	// Raise the proxy limit and verify the oversized change goes alone, followed
	// by the small follow-up task.
	rejectLimit.Store(64 << 10)
	mu.Lock()
	acceptBodySizes = nil
	mu.Unlock()
	for range 2 {
		require.NoError(t, runner.RunOnce(ctx))
	}

	issues, err = root.Store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, issues, 10, "both oversized and follow-up tasks must arrive once the proxy accepts the single large request")

	mu.Lock()
	sizes = append([]int(nil), acceptBodySizes...)
	mu.Unlock()
	require.GreaterOrEqual(t, len(sizes), 2, "oversized single event must be sent alone before the follow-up event")
	assert.Greater(t, sizes[0], softBatchLimit, "the oversized event goes alone")
	assert.LessOrEqual(t, sizes[1], softBatchLimit, "the follow-up event goes in a separate request")
}

func TestHubStatusError413Formatting(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "nginx html",
			body: "<html><head><title>413 Request Entity Too Large</title></head><body>nginx</body></html>",
		},
		{
			name: "plain text",
			body: "413 Request Entity Too Large",
		},
		{
			name: "huma problem json",
			body: `{"title":"Request Entity Too Large","status":413,"detail":"request body too large"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &federation.HubStatusError{
				Path:       "/api/v1/projects/1/federation/relay:accept",
				StatusCode: http.StatusRequestEntityTooLarge,
				Body:       tc.body,
			}
			assert.Contains(t, err.Error(), "413")
			assert.Contains(t, err.Error(), "proxy")
			assert.NotContains(t, err.Error(), "<html>")
		})
	}

	kataErr := &federation.HubStatusError{
		Path:       "/api/v1/projects/1/federation/relay:accept",
		StatusCode: http.StatusRequestEntityTooLarge,
		Body:       `{"status":413,"error":{"code":"body_too_large","message":"federation body is too large"}}`,
	}
	assert.Contains(t, kataErr.Error(), `"code":"body_too_large"`, "structured Kata 413 envelopes must stay parseable")
}
