package eventapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

type blockingResponseWriter struct {
	header  http.Header
	body    bytes.Buffer
	entered chan struct{}
	release chan struct{}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(int)     {}
func (w *blockingResponseWriter) Write(body []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.body.Write(body)
}
func (w *blockingResponseWriter) Flush() {}

type maxJumpStorage struct {
	db.Storage
	maxCalls atomic.Int64
}

type issueByIDCountingStorage struct {
	db.Storage
	issueByIDCalls atomic.Int64
}

func (s *issueByIDCountingStorage) IssueByID(ctx context.Context, id int64) (db.Issue, error) {
	s.issueByIDCalls.Add(1)
	return s.Storage.IssueByID(ctx, id)
}

func TestReadVisibleEventsDoesNotHydrateUIDsWithoutCompoundLinkEvents(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	_ = testfix.CreateIssue(t, store, project.ID, "Child", &root)
	expiresAt := time.Now().UTC().Add(time.Hour)
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	wrapped := &issueByIDCountingStorage{Storage: store}
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(token))

	_, _, _, err = readVisibleEvents(ctx, wrapped, db.EventsAfterParams{ProjectID: project.ID, Limit: 100}, 0)

	require.NoError(t, err)
	require.Zero(t, wrapped.issueByIDCalls.Load(),
		"ordinary event pages should not perform one UID lookup per allowed issue")
}

func (s *maxJumpStorage) MaxEventID(_ context.Context) (int64, error) {
	s.maxCalls.Add(1)
	return 999999, nil
}

func TestReadVisibleEventsNeverJumpsToSeparateMaxRead(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	expiresAt := time.Now().UTC().Add(time.Hour)
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	wrapped := &maxJumpStorage{Storage: store}
	ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind: httpd.PrincipalDBToken, Actor: token.Actor, TokenID: token.ID,
		Scope: token.Scope, ExpiresAt: token.ExpiresAt,
	})

	_, cursor, resetTo, err := readVisibleEvents(ctx, wrapped, db.EventsAfterParams{ProjectID: project.ID, Limit: 100}, 0)

	require.NoError(t, err)
	require.Zero(t, resetTo)
	require.NotEqual(t, int64(999999), cursor)
	require.Zero(t, wrapped.maxCalls.Load())
}

// purgedWindowStorage simulates the SSE live-drain race where a purge
// commits after the live phase's PurgeResetCheck but before the scoped scan:
// every durable event in (AfterID, ThroughID] is already deleted when
// EventsAfter runs, so the window reads back empty.
type purgedWindowStorage struct {
	db.Storage
	windowReads atomic.Int64
}

func (s *purgedWindowStorage) EventsAfter(ctx context.Context, p db.EventsAfterParams) ([]db.Event, error) {
	if p.ThroughID > 0 && p.AfterID < p.ThroughID {
		s.windowReads.Add(1)
		return nil, nil
	}
	return s.Storage.EventsAfter(ctx, p)
}

func TestReadVisibleEventsScopedEmptyWindowAdvancesCursorToThroughID(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	through, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Greater(t, through, int64(0))
	lastSent := through - 1
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	wrapped := &purgedWindowStorage{Storage: store}

	rows, scannedTo, resetTo, err := readVisibleEvents(ctx, wrapped, db.EventsAfterParams{
		AfterID: lastSent, ProjectID: project.ID, ThroughID: through, Limit: sseLiveBatch,
	}, 0)

	require.NoError(t, err)
	require.Zero(t, resetTo)
	require.Empty(t, rows)
	require.Equal(t, int64(1), wrapped.windowReads.Load(),
		"an emptied window must be settled by a single batch read")
	require.Equal(t, through, scannedTo,
		"an emptied scoped window must advance the cursor to throughID so the live drain loop terminates")
}

func TestLivePhaseScopedPurgedWindowTerminatesDrain(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	through, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Greater(t, through, int64(0))
	lastSent := through - 1

	ctx, cancel := context.WithCancel(httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root))))
	defer cancel()
	wrapped := &purgedWindowStorage{Storage: store}
	response := httptest.NewRecorder()
	messages := make(chan httpd.StreamMsg, 1)
	messages <- httpd.NewEventMsg(project.ID, db.Event{ID: through})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runLivePhase(ctx, livePhaseDeps{
			w: response, flusher: response, cfg: httpd.Config{DB: wrapped}, ch: messages,
		}, project.ID, lastSent)
	}()

	//nolint:kennlint // sleeptest: The live phase counts the read in the store and sends no signal.
	require.Eventually(t, func() bool { return wrapped.windowReads.Load() >= 1 },
		5*time.Second, time.Millisecond, "live phase must consume the wakeup")
	//nolint:kennlint // sleeptest: Absence window for a second read, which must not happen.
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, int64(1), wrapped.windowReads.Load(),
		"a purged wakeup window must not be re-queried in an unbounded loop")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("live phase did not return after context cancellation")
	}
}

func TestScopedEventFrameDoesNotBlockWritesWhileClientStalls(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, store, project.ID, "Child", &root)
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	writer := &blockingResponseWriter{
		header: make(http.Header), entered: make(chan struct{}), release: make(chan struct{}),
	}
	done := make(chan bool, 1)
	go func() {
		done <- writeRevalidatedEventFrame(ctx, store, writer, writer, db.Event{
			ID: 17, ProjectUID: project.UID, IssueID: &child.ID, Type: "issue.updated",
		})
	}()
	<-writer.entered

	mutationDone := make(chan error, 1)
	go func() {
		_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: child.ID, Author: "coordinator", Body: "Progress continues",
		})
		mutationDone <- err
	}()
	defer close(writer.release)
	select {
	case err := <-mutationDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("stalled event client blocked an independent mutation")
	}
	t.Cleanup(func() { require.True(t, <-done) })
}

func TestScopedPollBoundsHiddenEventScanAndResumesCursor(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	hidden := testfix.CreateIssue(t, store, project.ID, "Outside", nil)
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	afterID, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	const scanLimit = 5
	for range scanLimit + 1 {
		_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: hidden.ID, Author: "coordinator", Body: "Hidden progress",
		})
		require.NoError(t, err)
	}
	_, visible, err := store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: root.ID, Author: "coordinator", Body: "Visible progress",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: root.ID, Author: "coordinator", Body: "Next page",
	})
	require.NoError(t, err)
	for _, filter := range []db.EventTypeFilter{{}, {Prefixes: []string{"issue."}}} {
		cfg := httpd.Config{DB: store, ScopedPollScanLimit: scanLimit}
		first, err := doPollEvents(ctx, cfg, afterID, api.OptionalInt{IsSet: true, Value: 1}, project.ID, filter)
		require.NoError(t, err)
		require.False(t, first.Body.ResetRequired)
		require.Empty(t, first.Body.Events, "a page must stop scanning hidden rows within its work budget")
		require.Greater(t, first.Body.NextAfterID, afterID)
		require.Less(t, first.Body.NextAfterID, visible.ID)
		second, err := doPollEvents(ctx, cfg, first.Body.NextAfterID, api.OptionalInt{IsSet: true, Value: 1}, project.ID, filter)
		require.NoError(t, err)
		require.Len(t, second.Body.Events, 1)
		require.Equal(t, visible.ID, second.Body.Events[0].EventID)
		require.Equal(t, visible.ID, second.Body.NextAfterID)
	}
}

func TestProjectRestrictedPollScansForSparseMatches(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	private, err := store.CreateProject(t.Context(), "hidden-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	moving := testfix.CreateIssue(t, store, project.ID, "Moving", nil)
	afterID, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	comment := func(times int) {
		t.Helper()
		for range times {
			_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
				IssueID: root.ID, Author: "tester", Body: "Progress",
			})
			require.NoError(t, err)
		}
	}
	comment(3)
	_, closed, _, err := store.CloseIssueWithEvents(t.Context(), root.ID, "done", "tester", "Finished the work.", nil)
	require.NoError(t, err)
	require.Len(t, closed, 1)
	comment(1)
	// Leaving the caller's projects turns this event into a reset.
	moved, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: moving.ID, FromProjectID: project.ID, ToProjectID: private.ID, IfMatchRev: moving.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	comment(5)
	_, reopened, _, err := store.ReopenIssue(t.Context(), root.ID, "tester")
	require.NoError(t, err)
	require.NotNil(t, reopened)

	ctx := db.WithAuthorizedProjects(t.Context(), []string{project.UID})
	poll := func(after int64, eventType string) api.PollEventsBody {
		t.Helper()
		page, err := doPollEvents(ctx, httpd.Config{DB: store, ScopedPollScanLimit: 4}, after,
			api.OptionalInt{IsSet: true, Value: 1}, 0, db.EventTypeFilter{Prefixes: []string{eventType}})
		require.NoError(t, err)
		return page.Body
	}

	page := poll(afterID, "issue.closed")
	require.Len(t, page.Events, 1, "a page must look past omitted rows within its budget")
	require.Equal(t, closed[0].ID, page.Events[0].EventID)
	require.Equal(t, closed[0].ID, page.NextAfterID, "the cursor must not pass rows after a full page")

	page = poll(closed[0].ID, "issue.reopened")
	require.True(t, page.ResetRequired, "a reset must win over the filter")
	require.Equal(t, moved.EventID, page.ResetAfterID)

	page = poll(moved.EventID, "issue.reopened")
	require.False(t, page.ResetRequired)
	require.Empty(t, page.Events, "the scan must stop at its budget")
	require.Equal(t, moved.EventID+4, page.NextAfterID, "an exhausted budget must still advance the cursor")
	page = poll(page.NextAfterID, "issue.reopened")
	require.Len(t, page.Events, 1)
	require.Equal(t, reopened.ID, page.Events[0].EventID)
	require.Equal(t, reopened.ID, page.NextAfterID)
}

type reparentBeforeEventsStorage struct {
	db.Storage
	childID int64
	rootID  int64
}

func (s *reparentBeforeEventsStorage) EventsAfter(ctx context.Context, params db.EventsAfterParams) ([]db.Event, error) {
	_, err := s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID: s.childID, Actor: "coordinator", RemoveParent: &s.rootID,
	})
	if err != nil {
		return nil, err
	}
	_, _, err = s.CreateComment(ctx, db.CreateCommentParams{
		IssueID: s.childID, Author: "coordinator", Body: "Outside progress",
	})
	if err != nil {
		return nil, err
	}
	return s.Storage.EventsAfter(ctx, params)
}

func TestScopedPollAuthorizesMembershipAfterReadingEvents(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, store, project.ID, "Child", &root)
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	afterID, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	wrapped := &reparentBeforeEventsStorage{Storage: store, childID: child.ID, rootID: root.ID}
	response, err := doPollEvents(ctx, httpd.Config{DB: wrapped}, afterID, api.OptionalInt{}, project.ID, db.EventTypeFilter{})
	require.NoError(t, err)
	require.Empty(t, response.Body.Events, "events written after a child leaves the subtree must stay hidden")
	require.True(t, response.Body.ResetRequired)
}

func TestReadVisibleEventsBudgetsHiddenRows(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	hiddenProject, err := store.CreateProject(t.Context(), "hidden-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Granted root", nil)
	hidden := testfix.CreateIssue(t, store, hiddenProject.ID, "Unrelated issue", nil)
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: hidden.ID, Author: "coordinator", Body: "Unrelated update",
	})
	require.NoError(t, err)

	// Repeat a real emitter's hidden event in one fixture write so replay
	// exceeds its 10k-row budget without thousands of mutation transactions.
	_, err = store.ExecContext(t.Context(), `
		WITH RECURSIVE copies(n) AS (
			VALUES(1) UNION ALL SELECT n + 1 FROM copies WHERE n < ?
		)
		INSERT INTO events(uid, origin_instance_uid, project_id, project_name,
			issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
		SELECT printf('%026d', n), origin_instance_uid, project_id, project_name,
			issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
		FROM events CROSS JOIN copies WHERE events.id = ?`, sseDrainCap+2, event.ID)
	require.NoError(t, err)
	through, err := store.MaxEventID(t.Context())
	require.NoError(t, err)

	t.Run("project-restricted scans count excluded rows", func(t *testing.T) {
		restricted := db.WithAuthorizedProjects(t.Context(), []string{hiddenProject.UID})
		filter := db.EventTypeFilter{ExcludePrefixes: []string{"issue."}}
		rows, _, reset, err := readVisibleEvents(restricted, store, db.EventsAfterParams{
			AfterID: event.ID, ThroughID: through, Limit: sseDrainCap + 1, TypeFilter: filter,
		}, 0)
		require.NoError(t, err)
		require.Empty(t, rows)
		require.Equal(t, through, reset)
	})

	for _, tc := range []struct {
		name       string
		after      int64
		through    int64
		limit      int
		pollBudget int
		wantCursor int64
		wantReset  int64
	}{
		{"poll partial cursor", event.ID, 0, httpd.PollLimitDefault, httpd.PollLimitMax, event.ID + httpd.PollLimitMax, 0},
		{"poll resumes", event.ID + httpd.PollLimitMax, 0, httpd.PollLimitDefault, httpd.PollLimitMax, event.ID + 2*httpd.PollLimitMax, 0},
		{"SSE replay resets", event.ID, through, sseDrainCap + 1, 0, through, through},
		{"SSE live resets", event.ID, through, sseLiveBatch, 0, through, through},
		{"SSE completed window", through - sseLiveBatch, through, sseLiveBatch, 0, through, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, cursor, resetTo, err := readVisibleEvents(ctx, store, db.EventsAfterParams{
				AfterID: tc.after, ProjectID: project.ID, ThroughID: tc.through, Limit: tc.limit,
			}, tc.pollBudget)
			require.NoError(t, err)
			require.Empty(t, rows)
			require.Equal(t, tc.wantCursor, cursor)
			require.Equal(t, tc.wantReset, resetTo)
		})
	}
}
