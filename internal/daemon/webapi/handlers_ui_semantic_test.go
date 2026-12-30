package webapi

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

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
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
	return daemontest.MappedVectorEmbedClient(t, "m", 4, uiSemanticVector)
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

func uiSemanticSessions(t *testing.T, writable bool) *httpd.WebSessionManager {
	t.Helper()
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a", Writable: writable, Updates: "sse",
	})
	require.NoError(t, err)
	return manager
}

// uiSemanticServer serves cfg on a browser listener and returns a sign-in
// whose snapshot reader is bound to one principal.
func uiSemanticServer(t *testing.T, cfg httpd.Config) func(httpd.Principal) uiSemanticRead {
	t.Helper()
	if cfg.WebSessions == nil {
		cfg.WebSessions = uiSemanticSessions(t, true)
	}
	cfg.StartedAt = time.Now().UTC()
	server := testenv.NewServer(cfg)
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123",
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	manager := cfg.WebSessions
	return func(principal httpd.Principal) uiSemanticRead {
		t.Helper()
		issued, err := manager.IssueSession(principal, "/kata")
		require.NoError(t, err)
		return func(query url.Values, ifNoneMatch string) uiSemanticSnapshot {
			t.Helper()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"http://127.0.0.1:27123/api/v1/ui/snapshot?"+query.Encode(), nil)
			req.Host = "127.0.0.1:27123"
			req.RemoteAddr = "127.0.0.1:40123"
			req.Header.Set(httpd.WebSessionHeader, issued.Session)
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
	store := testfix.OpenStore(t)
	login, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "example-workspace")
	require.NoError(t, err)
	f := uiSemanticFixture{store: store, idx: daemontest.OpenTestVectorIndex(t), emb: uiSemanticEmbedClient(t), login: login, other: other}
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
	require.NoError(t, search.NewReconciler(f.store, f.idx, f.emb, search.ReconcilerConfig{BatchSize: 64}).ReconcileOnce(t.Context()))
}

func (f uiSemanticFixture) config() httpd.Config {
	return httpd.Config{DB: f.store, VectorIndex: f.idx, Embedder: f.emb}
}

func uiSearch(view, text string) url.Values {
	return url.Values{"view": {view}, "text": {text}}
}

var uiWebLocal = httpd.Principal{Kind: httpd.PrincipalWebLocal}

func TestUISnapshotSearchFindsTasksByMeaningAcrossProjects(t *testing.T) {
	f := newUISemanticFixture(t)
	for i := range 21 {
		issue := f.create(t, f.other.ID, fmt.Sprintf("Rate limit endpoint %02d", i))
		if i < 12 {
			_, _, _, err := f.store.CloseIssue(t.Context(), issue.ID, "done", "tester", "", nil)
			require.NoError(t, err)
		}
	}
	f.fill(t)
	var queries atomic.Int64
	cfg := f.config()
	cfg.Embedder = daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == uiSemanticQuery {
			queries.Add(1)
		}
		return uiSemanticVector(text)
	})
	read := uiSemanticServer(t, cfg)(uiWebLocal)

	open := read(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, open.status)
	assert.Len(t, open.titles, 10)
	assert.Contains(t, open.titles, uiSemanticTarget)
	assert.Equal(t, true, open.capabilities["search_by_meaning"])
	assert.EqualValues(t, 1, queries.Load(), "one embedding serves every project")

	all := uiSearch("all-open", uiSemanticQuery)
	all.Set("status", "all")
	got := read(all, "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Len(t, got.titles, 21)
	assert.Contains(t, got.titles, uiSemanticTarget)

	queries.Store(0)
	none := uiSearch("all-open", uiSemanticQuery)
	none.Set("label", "unused")
	got = read(none, "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Empty(t, got.titles)
	assert.Zero(t, queries.Load(), "nothing to match, so the query is not embedded")
}

func TestUISnapshotSearchByMeaningFillsInOnlyWhenWordsMatchNothing(t *testing.T) {
	f := newUISemanticFixture(t)
	const word = "Notes: stop brute force attacks"
	f.create(t, f.other.ID, word)
	f.fill(t)
	var queries atomic.Int64
	cfg := f.config()
	cfg.Embedder = daemontest.MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		if text == uiSemanticQuery {
			queries.Add(1)
		}
		return uiSemanticVector(text)
	})
	got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Equal(t, []string{word}, got.titles)
	assert.Zero(t, queries.Load(), "the words match, so the query is not embedded")
}

func TestUISnapshotSearchByMeaningFailureStillAnswers(t *testing.T) {
	f := newUISemanticFixture(t)
	f.fill(t)
	cfg := f.config()
	cfg.Embedder = daemontest.FailingEmbedClient(t, http.StatusInternalServerError)
	got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, got.status)
	assert.Empty(t, got.titles)
}

func TestUIMeaningMatchesAfterTurnOff(t *testing.T) {
	f := newUISemanticFixture(t)
	cfg := f.config()
	cfg.UIStore = f.store
	cfg.CurrentSearch = func() httpd.SearchState { return httpd.SearchState{} }
	ids, err := uiMeaningMatches(t.Context(), cfg, db.UISnapshotQuery{View: "all-open", Text: uiSemanticQuery})
	require.NoError(t, err)
	require.Nil(t, ids)
}

func TestUISnapshotSearchByMeaningEnabledLive(t *testing.T) {
	f := newUISemanticFixture(t)
	f.fill(t)
	var state httpd.SearchState
	read := uiSemanticServer(t, httpd.Config{DB: f.store, CurrentSearch: func() httpd.SearchState { return state }})(uiWebLocal)
	query := uiSearch("all-open", uiSemanticQuery)
	before := read(query, "")
	require.Empty(t, before.titles)
	state = f.config().Search()
	after := read(query, before.etag)
	require.Equal(t, http.StatusOK, after.status)
	require.Equal(t, []string{uiSemanticTarget}, after.titles)
	require.NotEqual(t, before.capabilities, after.capabilities)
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

func TestUISnapshotSearchByMeaningIsForThisComputersBrowser(t *testing.T) {
	t.Run("signed-in principal", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		signIn := uiSemanticServer(t, f.config())
		local := signIn(uiWebLocal)
		signedIn := signIn(httpd.Principal{Kind: httpd.PrincipalStaticToken})

		require.Equal(t, []string{uiSemanticTarget}, local(uiSearch("all-open", uiSemanticQuery), "").titles)
		got := signedIn(uiSearch("all-open", uiSemanticQuery), "")
		require.Equal(t, http.StatusOK, got.status)
		assert.Empty(t, got.titles)
		assert.NotContains(t, got.capabilities, "search_by_meaning")
	})

	t.Run("no embedder", func(t *testing.T) {
		f := newUISemanticFixture(t)
		f.fill(t)
		cfg := f.config()
		cfg.Embedder = nil
		got := uiSemanticServer(t, cfg)(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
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

func TestDenseCommentThreadRetriesBeforeFiltering(t *testing.T) {
	f := newUISemanticFixture(t)
	ctx := t.Context()
	search.SetCandidateLimitsForTest(t, 4, 8)
	dense := f.create(t, f.other.ID, "long discussion")
	target := f.create(t, f.other.ID, "decision")
	_, err := f.store.AddLabel(ctx, target.ID, "important", "tester")
	require.NoError(t, err)
	p := search.HybridParams{
		ProjectID: f.other.ID, Requested: "semantic", Query: uiSemanticQuery, Limit: 1,
		Labels: []string{"important"},
	}
	for i := range 4 + 1 {
		id, body := dense.ID, fmt.Sprintf("Rate limit path %d", i)
		if i == 4 {
			id, body = target.ID, uiSemanticTarget
		}
		_, _, err = f.store.CreateComment(ctx, db.CreateCommentParams{IssueID: id, Author: "tester", Body: body})
		require.NoError(t, err)
	}
	f.idx.SetCommentEmbeddings(true)
	f.fill(t)
	res, err := search.Hybrid(ctx, f.store, f.idx, f.emb, p)
	require.NoError(t, err)
	require.False(t, res.Degraded)
	require.Len(t, res.Hits, 1)
	require.Equal(t, target.UID, res.Hits[0].Issue.UID)
}

func TestUISnapshotSearchByCommentMeaning(t *testing.T) {
	f := newUISemanticFixture(t)
	issue := f.create(t, f.other.ID, "decision")
	_, _, err := f.store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: uiSemanticTarget})
	require.NoError(t, err)
	f.idx.SetCommentEmbeddings(true)
	f.fill(t)
	snapshot := uiSemanticServer(t, f.config())(uiWebLocal)(uiSearch("all-open", uiSemanticQuery), "")
	require.Equal(t, http.StatusOK, snapshot.status)
	require.Contains(t, snapshot.titles, issue.Title)
}
