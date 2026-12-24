package storetest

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

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
)

func runConcurrentPriorityEditCheck(t *testing.T, baseURL string, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "shared-project")
	require.NoError(t, err)
	prio3 := int64(3)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "race priority", Priority: &prio3, Author: "automation",
	})
	require.NoError(t, err)

	path := daemontest.IssueRoute(project.ID, issue.ShortID, "")
	etag := daemontest.RevETag(issue.Revision)
	type outcome struct {
		priority int64
		status   int
		body     []byte
		err      error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, targetPriority := range []int64{1, 2} {
		go func(p int64) {
			ready.Done()
			<-start
			payload, mErr := json.Marshal(map[string]any{"actor": "automation", "set_priority": p})
			if mErr != nil {
				results <- outcome{priority: p, err: mErr}
				return
			}
			req, rErr := http.NewRequestWithContext(ctx, http.MethodPatch, baseURL+path, bytes.NewReader(payload))
			if rErr != nil {
				results <- outcome{priority: p, err: rErr}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", etag)
			resp, doErr := http.DefaultClient.Do(req) //nolint:gosec // httptest URL is test-controlled
			if doErr != nil {
				results <- outcome{priority: p, err: doErr}
				return
			}
			raw, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			if readErr != nil {
				results <- outcome{priority: p, err: readErr}
				return
			}
			if closeErr != nil {
				results <- outcome{priority: p, err: closeErr}
				return
			}
			results <- outcome{priority: p, status: resp.StatusCode, body: raw}
		}(targetPriority)
	}
	ready.Wait()
	close(start)

	var winnerPriority int64
	wins, conflicts := 0, 0
	for range 2 {
		res := <-results
		require.NoError(t, res.err)
		switch res.status {
		case http.StatusOK:
			wins++
			winnerPriority = res.priority
		case http.StatusPreconditionFailed:
			conflicts++
			daemontest.AssertAPIError(t, res.status, res.body, http.StatusPreconditionFailed, "revision_conflict")
		default:
			t.Fatalf("unexpected status %d for priority %d: %s", res.status, res.priority, res.body)
		}
	}
	require.Equal(t, 1, wins, "exactly one concurrent priority edit must succeed")
	require.Equal(t, 1, conflicts, "the losing concurrent priority edit must return 412 revision_conflict")

	stored, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.Priority)
	assert.Equal(t, winnerPriority, *stored.Priority)
	assert.Equal(t, issue.Revision+1, stored.Revision)
}

func TestConcurrentIssuePriorityIfMatchSQLite(t *testing.T) {
	env := testenv.New(t)
	runConcurrentPriorityEditCheck(t, env.URL, env.DB)
}

func TestConcurrentIssuePriorityIfMatchPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	srv := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = srv.Close() })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	runConcurrentPriorityEditCheck(t, httpSrv.URL, store)
}

type beforeLinkLookupStore struct {
	db.Storage
	before func(linkID int64)
}

func (s *beforeLinkLookupStore) LinkByID(ctx context.Context, linkID int64) (db.Link, error) {
	if s.before != nil {
		fn := s.before
		s.before = nil
		fn(linkID)
	}
	return s.Storage.LinkByID(ctx, linkID)
}

func runDeleteLinkMissingIfMatchOrderingCheck(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "shared-project")
	require.NoError(t, err)
	src, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "source", Author: "tester",
	})
	require.NoError(t, err)
	dst, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "target", Author: "tester",
	})
	require.NoError(t, err)
	link, _, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: src.ID, ToIssueID: dst.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: src.ID,
			FromShortID: src.ShortID, FromUID: src.UID,
			ToShortID: dst.ShortID, ToUID: dst.UID, Actor: "tester",
		})
	require.NoError(t, err)
	srcBefore := daemontest.ReadIssueRevision(t, store, src.ID)

	// Simulate a concurrent DELETE committing between activeIssueByRef and LinkByID:
	// the link disappears and src.Revision advances before LinkByID runs.
	wrapped := &beforeLinkLookupStore{
		Storage: store,
		before: func(linkID int64) {
			require.Equal(t, link.ID, linkID)
			_, delErr := store.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{
				EventType: "issue.unlinked", EventIssueID: src.ID,
				FromShortID: src.ShortID, FromUID: src.UID,
				ToShortID: dst.ShortID, ToUID: dst.UID,
				Actor: "racer", IfMatchRev: &srcBefore.Revision,
			})
			require.NoError(t, delErr)
		},
	}
	srv := daemon.NewServer(httpd.Config{DB: wrapped, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = srv.Close() })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	delPath := fmt.Sprintf("%s?actor=worker", daemontest.IssueRoute(project.ID, src.ShortID, fmt.Sprintf("links/%d", link.ID)))

	// Guarded delete with the pre-race revision must return 412 revision_conflict.
	resp, raw := daemontest.DoRawWithExplicitHeader(t, httpSrv.URL, http.MethodDelete, delPath, nil,
		map[string]string{"If-Match": daemontest.RevETag(srcBefore.Revision)})
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")
	assert.Contains(t, string(raw), fmt.Sprintf("issue revision is %d", srcBefore.Revision+1))

	// Guarded delete with the current revision for a genuinely missing link returns 200 changed=false.
	srcAfter := daemontest.ReadIssueRevision(t, store, src.ID)
	resp, raw = daemontest.DoRawWithExplicitHeader(t, httpSrv.URL, http.MethodDelete, delPath, nil,
		map[string]string{"If-Match": daemontest.RevETag(srcAfter.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var guardedNoop struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &guardedNoop))
	assert.False(t, guardedNoop.Changed)
	assert.Equal(t, srcAfter.Revision, daemontest.ReadIssueRevision(t, store, src.ID).Revision)

	// Unguarded delete when the link is missing remains idempotent 200 changed=false.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, httpSrv.URL, http.MethodDelete, delPath, nil, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var unguardedNoop struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &unguardedNoop))
	assert.False(t, unguardedNoop.Changed)
}

func runConcurrentDeleteLinkCheck(t *testing.T, baseURL string, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-delete-project")
	require.NoError(t, err)
	src, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "race unlink src", Author: "automation",
	})
	require.NoError(t, err)
	dst, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "race unlink dst", Author: "automation",
	})
	require.NoError(t, err)
	link, _, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: src.ID, ToIssueID: dst.ID, Type: "blocks", Author: "automation"},
		db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: src.ID,
			FromShortID: src.ShortID, FromUID: src.UID,
			ToShortID: dst.ShortID, ToUID: dst.UID, Actor: "automation",
		})
	require.NoError(t, err)
	srcBefore := daemontest.ReadIssueRevision(t, store, src.ID)
	path := fmt.Sprintf("%s?actor=automation", daemontest.IssueRoute(project.ID, src.ShortID, fmt.Sprintf("links/%d", link.ID)))
	etag := daemontest.RevETag(srcBefore.Revision)

	type outcome struct {
		status int
		body   []byte
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			req, rErr := http.NewRequestWithContext(ctx, http.MethodDelete, baseURL+path, nil)
			if rErr != nil {
				results <- outcome{err: rErr}
				return
			}
			req.Header.Set("If-Match", etag)
			resp, doErr := http.DefaultClient.Do(req) //nolint:gosec // httptest URL is test-controlled
			if doErr != nil {
				results <- outcome{err: doErr}
				return
			}
			raw, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			if readErr != nil {
				results <- outcome{err: readErr}
				return
			}
			if closeErr != nil {
				results <- outcome{err: closeErr}
				return
			}
			results <- outcome{status: resp.StatusCode, body: raw}
		}()
	}
	ready.Wait()
	close(start)

	wins, conflicts := 0, 0
	for range 2 {
		res := <-results
		require.NoError(t, res.err)
		switch res.status {
		case http.StatusOK:
			wins++
		case http.StatusPreconditionFailed:
			conflicts++
			daemontest.AssertAPIError(t, res.status, res.body, http.StatusPreconditionFailed, "revision_conflict")
		default:
			t.Fatalf("unexpected status %d: %s", res.status, res.body)
		}
	}
	require.Equal(t, 1, wins, "exactly one concurrent guarded link delete must succeed")
	require.Equal(t, 1, conflicts, "the losing concurrent guarded link delete must return 412 revision_conflict")
	assert.Equal(t, srcBefore.Revision+1, daemontest.ReadIssueRevision(t, store, src.ID).Revision)
}

func TestDeleteLinkIfMatchConcurrentMissingLinkOrderingSQLite(t *testing.T) {
	env := testenv.New(t)
	runDeleteLinkMissingIfMatchOrderingCheck(t, env.DB)
	runConcurrentDeleteLinkCheck(t, env.URL, env.DB)
}

func TestDeleteLinkIfMatchConcurrentMissingLinkOrderingPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	runDeleteLinkMissingIfMatchOrderingCheck(t, store)

	srv := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = srv.Close() })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	runConcurrentDeleteLinkCheck(t, httpSrv.URL, store)
}
