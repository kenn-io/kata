package daemon_test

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

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestCreateConcurrentIdempotencyAcrossPostgresDaemons(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	firstStore, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = firstStore.Close() })
	secondStore, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = secondStore.Close() })
	project, err := firstStore.CreateProject(ctx, "idempotency-project")
	require.NoError(t, err)

	firstDaemon := daemon.NewServer(daemon.ServerConfig{
		DB: firstStore, StartedAt: time.Now().UTC(),
	})
	t.Cleanup(func() { _ = firstDaemon.Close() })
	firstServer := httptest.NewServer(firstDaemon.Handler())
	t.Cleanup(firstServer.Close)
	secondDaemon := daemon.NewServer(daemon.ServerConfig{
		DB: secondStore, StartedAt: time.Now().UTC(),
	})
	t.Cleanup(func() { _ = secondDaemon.Close() })
	secondServer := httptest.NewServer(secondDaemon.Handler())
	t.Cleanup(secondServer.Close)

	const requestCount = 16
	start := make(chan struct{})
	results := make(chan concurrentCreateResult, requestCount)
	var ready sync.WaitGroup
	ready.Add(requestCount)
	for i := range requestCount {
		baseURL := firstServer.URL
		if i%2 == 1 {
			baseURL = secondServer.URL
		}
		go func() {
			ready.Done()
			<-start
			results <- postConcurrentCreate(ctx, baseURL, project.ID)
		}()
	}
	ready.Wait()
	close(start)

	uids := make(map[string]struct{})
	changed := 0
	reused := 0
	for range requestCount {
		result := <-results
		require.NoError(t, result.err)
		require.Equalf(t, http.StatusOK, result.status, "response: %s", result.body)
		var body struct {
			Issue struct {
				UID string `json:"uid"`
			} `json:"issue"`
			Changed bool `json:"changed"`
			Reused  bool `json:"reused"`
		}
		require.NoError(t, json.Unmarshal(result.body, &body))
		require.NotEmpty(t, body.Issue.UID)
		uids[body.Issue.UID] = struct{}{}
		if body.Changed {
			changed++
		}
		if body.Reused {
			reused++
		}
	}
	assert.Len(t, uids, 1)
	assert.Equal(t, 1, changed)
	assert.Equal(t, requestCount-1, reused)

	issues, err := firstStore.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	assert.Len(t, issues, 1)
	events, err := firstStore.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	createdEvents := 0
	for _, event := range events {
		if event.Type == "issue.created" {
			createdEvents++
		}
	}
	assert.Equal(t, 1, createdEvents)
}

func TestPostgresCreateInvalidTitlesReturnBadRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "invalid-title-project")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	for _, title := range []string{" \t\n ", "before\x00after"} {
		payload, err := json.Marshal(map[string]string{"actor": "worker", "title": title})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			httpServer.URL+issuesURL(project.ID), bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // httptest URL is test-controlled
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "response: %s", body)
	}
	count, err := store.CountOpenIssues(ctx, project.ID)
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestCreateConcurrentDistinctIdempotencyKeysWithBoundedPostgresPool(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "bounded-pool-project")
	require.NoError(t, err)
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "initial-link target",
		Author:    "worker",
	})
	require.NoError(t, err)

	const requestCount = 4
	observed := newObservedMutationStore(store)
	server := daemon.NewServer(daemon.ServerConfig{
		DB: observed, StartedAt: time.Now().UTC(),
	})
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make(chan concurrentCreateResult, requestCount)
	var ready sync.WaitGroup
	ready.Add(requestCount)
	for i := range requestCount {
		go func() {
			ready.Done()
			<-start
			key := fmt.Sprintf("distinct-request-%02d", i)
			results <- postConcurrentCreateWithKey(
				requestCtx, httpServer.URL, project.ID, key, key, peer.UID,
			)
		}()
	}
	ready.Wait()
	close(start)

	succeeded := 0
	for range requestCount {
		result := <-results
		if result.err == nil && result.status == http.StatusOK {
			succeeded++
		}
	}
	assert.Equal(t, requestCount, succeeded,
		"distinct keys must not exhaust the bounded idempotency pool")
	assert.Equal(t, requestCount, observed.federationLockArrivals(),
		"every create must take the federation project shared lock")
}

type observedMutationStore struct {
	db.Storage
	coordinator interface {
		AcquireFederationProjectSharedLock(context.Context, int64) (func(), error)
	}
	mu             sync.Mutex
	federationLock int
}

func newObservedMutationStore(store *pgstore.Store) *observedMutationStore {
	return &observedMutationStore{Storage: store, coordinator: store}
}

func (s *observedMutationStore) AcquireFederationProjectSharedLock(
	ctx context.Context,
	projectID int64,
) (func(), error) {
	s.mu.Lock()
	s.federationLock++
	s.mu.Unlock()
	return s.coordinator.AcquireFederationProjectSharedLock(ctx, projectID)
}

func (s *observedMutationStore) federationLockArrivals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.federationLock
}

type concurrentCreateResult struct {
	status int
	body   []byte
	err    error
}

func postConcurrentCreate(ctx context.Context, baseURL string, projectID int64) concurrentCreateResult {
	return postConcurrentCreateWithKey(ctx, baseURL, projectID,
		"concurrent-request", "retry-safe create", "")
}

func postConcurrentCreateWithKey(
	ctx context.Context,
	baseURL string,
	projectID int64,
	key, title, linkRef string,
) concurrentCreateResult {
	requestBody := map[string]any{
		"actor": "worker", "title": title, "body": "one logical request", "force_new": true,
	}
	if linkRef != "" {
		requestBody["links"] = []map[string]any{{"type": "related", "to_ref": linkRef}}
	}
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return concurrentCreateResult{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+issuesURL(projectID), bytes.NewReader(payload))
	if err != nil {
		return concurrentCreateResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return concurrentCreateResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return concurrentCreateResult{status: resp.StatusCode, body: body, err: err}
}

// This checks the API contract; the pgstore predicate-lock test detects the reported retry.
func TestConcurrentCreatesAcrossPostgresDaemonsPreserveEventOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	stores := make([]*pgstore.Store, 2)
	servers := make([]*httptest.Server, 2)
	projects := make([]db.Project, 2)
	for i := range stores {
		var err error
		stores[i], err = pgstore.Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = stores[i].Close() })
		projects[i], err = stores[i].CreateProject(ctx, fmt.Sprintf("concurrent-project-%d", i))
		require.NoError(t, err)
		d := daemon.NewServer(daemon.ServerConfig{DB: stores[i], StartedAt: time.Now().UTC()})
		t.Cleanup(func() { _ = d.Close() })
		servers[i] = httptest.NewServer(d.Handler())
		t.Cleanup(servers[i].Close)
	}

	barrier, err := stores[0].BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = barrier.Rollback() })
	_, err = barrier.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(current_schema()), hashtext('events_sequence'))`)
	require.NoError(t, err)
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	results := make(chan concurrentCreateResult, 2)
	for i := range stores {
		go func() {
			key := fmt.Sprintf("create-%d", i)
			results <- postConcurrentCreateWithKey(requestCtx, servers[i].URL, projects[i].ID, key, key, "")
		}()
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting int
		err := stores[0].QueryRowContext(waitCtx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND classid=(hashtext(current_schema())::bigint & 4294967295)::oid AND objid=(hashtext('events_sequence')::bigint & 4294967295)::oid`).Scan(&waiting)
		require.NoError(t, err)
		if waiting >= 2 {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("creates did not reach the event lock")
		case <-ticker.C:
		}
	}
	require.NoError(t, barrier.Rollback())
	uids := make(map[string]bool)
	for range stores {
		result := <-results
		require.NoError(t, result.err)
		require.Equalf(t, http.StatusOK, result.status, "response: %s", result.body)
		var body struct {
			Issue struct {
				UID string `json:"uid"`
			} `json:"issue"`
			Changed bool `json:"changed"`
		}
		require.NoError(t, json.Unmarshal(result.body, &body))
		require.True(t, body.Changed)
		require.NotEmpty(t, body.Issue.UID)
		uids[body.Issue.UID] = true
	}
	require.Len(t, uids, 2)
	var events []db.Event
	var cursor int64
	for {
		page, err := stores[0].EventsAfter(ctx, db.EventsAfterParams{AfterID: cursor, Types: []string{"issue.created"}, Limit: 1})
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Greater(t, page[0].ID, cursor)
		cursor = page[0].ID
		events = append(events, page[0])
	}
	require.Len(t, events, 2)
	for _, event := range events {
		require.NotNil(t, event.IssueUID)
		require.True(t, uids[*event.IssueUID])
		delete(uids, *event.IssueUID)
	}
	require.Empty(t, uids)
	require.Greater(t, db.CompareEventHLC(db.EventHLCTimestamp{PhysicalMS: events[1].HLCPhysicalMS, Counter: events[1].HLCCounter}, db.EventHLCTimestamp{PhysicalMS: events[0].HLCPhysicalMS, Counter: events[0].HLCCounter}), 0)
}
