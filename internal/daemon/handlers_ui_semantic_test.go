package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
)

const (
	uiSemanticQuery  = "stop brute force attacks"
	uiSemanticTarget = "Rate limit login attempts"
)

// uiSemanticEmbedClient puts the query and every "Rate limit" document on one
// axis and everything else on another, so only those documents match by
// meaning. The target sits slightly off the axis, so every other "Rate limit"
// document ranks above it.
func uiSemanticEmbedClient(t *testing.T) *embedding.Client {
	t.Helper()
	return mappedVectorEmbedClient(t, "m", 4, uiSemanticVector)
}

func uiSemanticVector(text string) []float32 {
	switch {
	case strings.Contains(text, uiSemanticTarget):
		return []float32{0.8, 0.6, 0, 0}
	case text == uiSemanticQuery || strings.Contains(text, "Rate limit"):
		return []float32{1, 0, 0, 0}
	}
	return []float32{0, 0, 0, 1}
}

type uiSemanticSnapshot struct {
	status       int
	etag         string
	titles       []string
	capabilities map[string]any
}

type uiSemanticRead func(query url.Values, ifNoneMatch string) uiSemanticSnapshot

func uiSemanticSessions(t *testing.T, writable bool) *WebSessionManager {
	t.Helper()
	manager, err := NewWebSessionManager(WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a", Writable: writable, Updates: "sse",
	})
	require.NoError(t, err)
	return manager
}

// uiSemanticServer serves cfg on a browser listener and returns a sign-in
// whose snapshot reader is bound to one principal.
func uiSemanticServer(t *testing.T, cfg ServerConfig) func(Principal) uiSemanticRead {
	t.Helper()
	if cfg.WebSessions == nil {
		cfg.WebSessions = uiSemanticSessions(t, true)
	}
	cfg.StartedAt = time.Now().UTC()
	server := NewServer(cfg)
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123",
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	manager := cfg.WebSessions
	return func(principal Principal) uiSemanticRead {
		t.Helper()
		issued, err := manager.IssueSession(principal, "/kata")
		require.NoError(t, err)
		return func(query url.Values, ifNoneMatch string) uiSemanticSnapshot {
			t.Helper()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"http://127.0.0.1:27123/api/v1/ui/snapshot?"+query.Encode(), nil)
			req.Host = "127.0.0.1:27123"
			req.RemoteAddr = "127.0.0.1:40123"
			req.Header.Set(webSessionHeader, issued.Session)
			req.AddCookie(manager.Cookie(issued.Cookie))
			if ifNoneMatch != "" {
				req.Header.Set("If-None-Match", ifNoneMatch)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			out := uiSemanticSnapshot{status: rec.Code, etag: rec.Header().Get("ETag")}
			if rec.Code != http.StatusOK {
				return out
			}
			var body struct {
				Capabilities map[string]any `json:"capabilities"`
				Collection   []struct {
					Title string `json:"title"`
				} `json:"collection"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			out.capabilities = body.Capabilities
			for _, issue := range body.Collection {
				out.titles = append(out.titles, issue.Title)
			}
			return out
		}
	}
}

type uiSemanticFixture struct {
	store   *sqlitestore.Store
	idx     *vector.Index
	emb     *embedding.Client
	login   db.Project
	other   db.Project
	ratelim db.Issue
}

func newUISemanticFixture(t *testing.T) uiSemanticFixture {
	t.Helper()
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	login, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "example-workspace")
	require.NoError(t, err)
	f := uiSemanticFixture{store: store, idx: openTestVectorIndex(t), emb: uiSemanticEmbedClient(t), login: login, other: other}
	f.ratelim = f.create(t, login.ID, uiSemanticTarget)
	f.create(t, other.ID, "Buy a domain")
	return f
}

func (f uiSemanticFixture) create(t *testing.T, projectID int64, title string) db.Issue {
	t.Helper()
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "tester"})
	require.NoError(t, err)
	return issue
}

func (f uiSemanticFixture) fill(t *testing.T) {
	t.Helper()
	fillGeneration(t.Context(), t, f.store, f.idx, f.emb)
}

func (f uiSemanticFixture) config() ServerConfig {
	return ServerConfig{DB: f.store, VectorIndex: f.idx, Embedder: f.emb}
}

func uiSearch(view, text string) url.Values {
	return url.Values{"view": {view}, "text": {text}}
}

var uiWebLocal = Principal{Kind: PrincipalWebLocal}

func TestUISnapshotSearchFindsTasksByMeaningAcrossProjects(t *testing.T) {
	f := newUISemanticFixture(t)
	f.create(t, f.other.ID, "Notes: stop brute force attacks")
	f.fill(t)
	read := uiSemanticServer(t, f.config())(uiWebLocal)

	got := read(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, got.status)
	assert.ElementsMatch(t, []string{uiSemanticTarget, "Notes: stop brute force attacks"}, got.titles)
	assert.Equal(t, true, got.capabilities["search_by_meaning"])
}

func TestUISnapshotSearchKeepsWordsWhenMeaningIsUnavailable(t *testing.T) {
	for name, configure := range map[string]func(*testing.T, *ServerConfig){
		"no embedder": func(_ *testing.T, cfg *ServerConfig) { cfg.Embedder = nil },
		"failing embedder": func(t *testing.T, cfg *ServerConfig) {
			cfg.Embedder = failingEmbedClient(t, http.StatusInternalServerError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUISemanticFixture(t)
			f.create(t, f.other.ID, "Notes: stop brute force attacks")
			f.fill(t)
			cfg := f.config()
			configure(t, &cfg)
			got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
			require.Equal(t, http.StatusOK, got.status)
			assert.Equal(t, []string{"Notes: stop brute force attacks"}, got.titles)
		})
	}
}

func TestUISnapshotSearchRetriesMeaningAfterTheIndexIsReady(t *testing.T) {
	f := newUISemanticFixture(t)
	read := uiSemanticServer(t, f.config())(uiWebLocal)

	before := read(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, before.status)
	require.Empty(t, before.titles)

	f.fill(t)
	after := read(uiSearch("all-open", uiSemanticQuery), before.etag)
	require.Equal(t, http.StatusOK, after.status)
	assert.Equal(t, []string{uiSemanticTarget}, after.titles)
}

func TestUISnapshotSearchByMeaningListsTasksIndexedSinceTheLastRead(t *testing.T) {
	f := newUISemanticFixture(t)
	f.fill(t)
	read := uiSemanticServer(t, f.config())(uiWebLocal)
	const added = "Rate limit password resets"
	f.create(t, f.other.ID, added)

	before := read(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, before.status)
	require.Equal(t, []string{uiSemanticTarget}, before.titles)

	// Indexing records no event, so the durable cursor does not move.
	f.fill(t)
	after := read(uiSearch("all-open", uiSemanticQuery), before.etag)
	require.Equal(t, http.StatusOK, after.status)
	assert.ElementsMatch(t, []string{uiSemanticTarget, added}, after.titles)
}

func TestUISnapshotSearchByMeaningMatchesWithinTheViewsFilters(t *testing.T) {
	f := newUISemanticFixture(t)
	ctx := t.Context()
	for i := range 24 {
		f.create(t, f.other.ID, fmt.Sprintf("Rate limit endpoint %02d", i))
	}
	_, err := f.store.AddLabel(ctx, f.ratelim.ID, "security", "tester")
	require.NoError(t, err)
	owner := "user-a"
	_, _, _, err = f.store.UpdateOwner(ctx, f.ratelim.ID, &owner, "tester")
	require.NoError(t, err)
	f.fill(t)

	var queries atomic.Int64
	cfg := f.config()
	cfg.Embedder = mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == uiSemanticQuery {
			queries.Add(1)
		}
		return uiSemanticVector(text)
	})
	read := uiSemanticServer(t, cfg)(uiWebLocal)

	for name, filter := range map[string][2]string{
		"project": {"project_uid", f.login.UID},
		"label":   {"label", "security"},
		"owner":   {"owner", owner},
	} {
		t.Run(name, func(t *testing.T) {
			query := uiSearch("all-open", uiSemanticQuery)
			query.Set(filter[0], filter[1])
			got := read(query, "")
			require.Equal(t, http.StatusOK, got.status)
			assert.Equal(t, []string{uiSemanticTarget}, got.titles)
		})
	}

	queries.Store(0)
	none := uiSearch("all-open", uiSemanticQuery)
	none.Set("label", "unused")
	got := read(none, "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Empty(t, got.titles)
	assert.Zero(t, queries.Load(), "nothing to match, so the query is not embedded")
}

func TestUISnapshotSearchByMeaningIsForThisComputersBrowser(t *testing.T) {
	t.Run("signed-in principal", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		signIn := uiSemanticServer(t, f.config())
		local := signIn(uiWebLocal)
		signedIn := signIn(Principal{Kind: PrincipalStaticToken})

		require.Equal(t, []string{uiSemanticTarget}, local(uiSearch("all-open", uiSemanticQuery), "").titles)
		got := signedIn(uiSearch("all-open", uiSemanticQuery), "")
		require.Equal(t, http.StatusOK, got.status)
		assert.Empty(t, got.titles)
		assert.NotContains(t, got.capabilities, "search_by_meaning")
	})

	t.Run("read-only access", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		cfg := f.config()
		cfg.InsecureReadonly = true
		cfg.WebSessions = uiSemanticSessions(t, false)
		got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
		require.Equal(t, http.StatusOK, got.status)
		assert.Empty(t, got.titles)
	})

	t.Run("project excluded from embedding", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		cfg := f.config()
		cfg.EmbeddingProjectAllowed = func(_ context.Context, projectUID string) (bool, error) {
			return projectUID != f.login.UID, nil
		}
		got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
		require.Equal(t, http.StatusOK, got.status)
		assert.Empty(t, got.titles)
	})

	t.Run("project shared through a hub", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		_, err := f.store.UpsertFederationBinding(t.Context(), db.FederationBinding{
			ProjectID: f.login.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
			HubProjectID: 1, HubProjectUID: f.login.UID, Enabled: true,
		})
		require.NoError(t, err)
		got := uiSemanticServer(t, f.config())(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
		require.Equal(t, http.StatusOK, got.status)
		assert.Empty(t, got.titles)
	})
}

func TestUISnapshotSearchByMeaningListsTwentyMatchesOfAProjectInTheViewsStatus(t *testing.T) {
	f := newUISemanticFixture(t)
	for i := range 24 {
		issue := f.create(t, f.other.ID, fmt.Sprintf("Rate limit endpoint %02d", i))
		if i < 12 {
			_, _, _, err := f.store.CloseIssue(t.Context(), issue.ID, "done", "tester", "", nil)
			require.NoError(t, err)
		}
	}
	f.fill(t)
	read := uiSemanticServer(t, f.config())(uiWebLocal)

	open := read(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, open.status)
	assert.Len(t, open.titles, 13)

	all := uiSearch("all-open", uiSemanticQuery)
	all.Set("status", "all")
	all.Set("project_uid", f.other.UID)
	assert.Len(t, read(all, "").titles, 20)
}

func TestUISnapshotSearchByMeaningLimitsMatchesPerProject(t *testing.T) {
	f := newUISemanticFixture(t)
	for i := range 24 {
		f.create(t, f.other.ID, fmt.Sprintf("Rate limit endpoint %02d", i))
	}
	f.fill(t)
	var queries atomic.Int64
	cfg := f.config()
	cfg.Embedder = mappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == uiSemanticQuery {
			queries.Add(1)
		}
		return uiSemanticVector(text)
	})

	got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Contains(t, got.titles, uiSemanticTarget)
	assert.Len(t, got.titles, 21)
	assert.EqualValues(t, 1, queries.Load(), "one embedding serves every project")
}
