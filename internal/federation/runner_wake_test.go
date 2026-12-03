package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// spokeResults records which spokes the runner finished a turn for, in order.
type spokeResults struct {
	mu   sync.Mutex
	seen []int64
	next chan int64
}

func newSpokeResults() *spokeResults {
	return &spokeResults{next: make(chan int64, 128)}
}

func (s *spokeResults) record(projectID int64, _ error) {
	s.mu.Lock()
	s.seen = append(s.seen, projectID)
	s.mu.Unlock()
	s.next <- projectID
}

func (s *spokeResults) await(t *testing.T, want ...int64) {
	t.Helper()
	remaining := map[int64]bool{}
	for _, id := range want {
		remaining[id] = true
	}
	for len(remaining) > 0 {
		select {
		case id := <-s.next:
			delete(remaining, id)
		case <-time.After(10 * time.Second):
			t.Fatalf("spoke turns still missing: %v", remaining)
		}
	}
}

func (s *spokeResults) since(start int) []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.seen[start:]...)
}

func (s *spokeResults) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// newWakeRunner returns a runner whose wake debounce lasts until the test
// fires it. The runner starts a debounce only while it waits between passes,
// so receiving one also proves the previous pass finished.
func newWakeRunner(t *testing.T, spoke *testenv.Env, wake *WakeQueue, results *spokeResults) (*Runner, <-chan heldTimer) {
	t.Helper()
	runner := &Runner{
		DB:            spoke.DB,
		Interval:      time.Hour,
		Wake:          wake,
		OnSpokeResult: results.record,
		OnError:       func(err error) { t.Errorf("federation runner: %v", err) },
	}
	debounces := make(chan heldTimer, 1)
	runner.SetDebounceTimerForTest(func(time.Duration) Timer {
		timer := heldTimer{fire: make(chan time.Time, 1)}
		debounces <- timer
		return timer
	})
	return runner, debounces
}

func awaitDebounce(t *testing.T, debounces <-chan heldTimer) heldTimer {
	t.Helper()
	select {
	case timer := <-debounces:
		return timer
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not return to waiting for a wake")
		return heldTimer{}
	}
}

func TestRunnerProjectWakeSyncsOnlyThatProject(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	counter := newCountingHub(t, hub.URL)
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, counter.URL, 2)
	a, b := bound[0], bound[1]

	wake := NewWakeQueue()
	results := newSpokeResults()
	runner, debounces := newWakeRunner(t, spoke, wake, results)
	ctx := t.Context()
	go func() { _ = runner.Run(ctx) }()
	results.await(t, a.spoke.ID, b.spoke.ID)
	start := results.len()
	counter.reset()

	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: a.spoke.ID, Title: "pushed on wake", Author: "tester"})
	require.NoError(t, err)
	wake.WakeProject(a.spoke.ID)
	awaitDebounce(t, debounces).fire <- time.Now()
	results.await(t, a.spoke.ID)
	wake.WakeProject(b.spoke.ID)
	next := awaitDebounce(t, debounces)

	_, err = hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "the woken project pushes its pending event")
	_, byProject := counter.counts()
	assert.Positive(t, byProject[a.hub.ID])
	assert.Zero(t, byProject[b.hub.ID], "a wake for one project does not contact the hub about another")
	// The hub's held poll can answer the push and give the project another
	// turn, so only the absence of the other project is fixed.
	assert.NotContains(t, results.since(start), b.spoke.ID)

	next.fire <- time.Now()
	results.await(t, b.spoke.ID)
}

func TestRunnerKeepsEveryProjectWakeThatArrivesBeforeAPass(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 3)
	a, b, c := bound[0], bound[1], bound[2]

	wake := NewWakeQueue()
	results := newSpokeResults()
	runner, debounces := newWakeRunner(t, spoke, wake, results)
	ctx := t.Context()
	go func() { _ = runner.Run(ctx) }()
	results.await(t, a.spoke.ID, b.spoke.ID, c.spoke.ID)
	start := results.len()

	wake.WakeProject(a.spoke.ID)
	timer := awaitDebounce(t, debounces)
	wake.WakeProject(b.spoke.ID)
	timer.fire <- time.Now()
	results.await(t, a.spoke.ID, b.spoke.ID)
	wake.WakeAll()
	timer = awaitDebounce(t, debounces)
	assert.ElementsMatch(t, []int64{a.spoke.ID, b.spoke.ID}, results.since(start), "both project wakes reach one pass")

	wake.WakeProject(a.spoke.ID)
	timer.fire <- time.Now()
	results.await(t, a.spoke.ID, b.spoke.ID, c.spoke.ID)
	wake.WakeAll()
	awaitDebounce(t, debounces)
	assert.ElementsMatch(t, []int64{a.spoke.ID, b.spoke.ID, a.spoke.ID, b.spoke.ID, c.spoke.ID}, results.since(start),
		"a wake for every spoke absorbs a later project wake")
}

// listFailStore fails as many binding listings as the test arms and reports
// each failure on failed.
type listFailStore struct {
	db.Storage
	failures atomic.Int32
	failed   chan struct{}
}

func (s *listFailStore) ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error) {
	if s.failures.Load() > 0 {
		s.failures.Add(-1)
		s.failed <- struct{}{}
		return nil, errors.New("database unavailable")
	}
	return s.Storage.ListFederationBindings(ctx)
}

func (s *listFailStore) awaitFailure(t *testing.T) {
	t.Helper()
	select {
	case <-s.failed:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not list its bindings")
	}
}

// A pass that a wake started and that cannot list its bindings queues its
// wakes again once, so the write syncs before the interval. A second failure
// leaves them for the interval, so a broken database does not keep the runner
// retrying.
func TestRunnerRetriesAWakeOnceWhenListingFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		// wake wakes project a; it returns the projects the pass serves.
		wake func(wake *WakeQueue, a, b int64) []int64
	}{
		{name: "project wake", wake: func(wake *WakeQueue, a, _ int64) []int64 { wake.WakeProject(a); return []int64{a} }},
		{name: "wake for every spoke", wake: func(wake *WakeQueue, a, b int64) []int64 { wake.WakeAll(); return []int64{a, b} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := testenv.New(t)
			spoke := testenv.New(t)
			t.Setenv("KATA_HOME", t.TempDir())
			bound := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 2)
			a, b := bound[0], bound[1]

			wake := NewWakeQueue()
			results := newSpokeResults()
			runner, debounces := newWakeRunner(t, spoke, wake, results)
			store := &listFailStore{Storage: spoke.DB, failed: make(chan struct{}, 2)}
			runner.DB = store
			runner.OnError = func(error) {}
			ctx := t.Context()
			go func() { _ = runner.Run(ctx) }()
			results.await(t, a.spoke.ID, b.spoke.ID)

			store.failures.Store(1)
			served := tc.wake(wake, a.spoke.ID, b.spoke.ID)
			awaitDebounce(t, debounces).fire <- time.Now()
			store.awaitFailure(t)
			awaitDebounce(t, debounces).fire <- time.Now()
			results.await(t, served...)

			store.failures.Store(2)
			start := results.len()
			tc.wake(wake, a.spoke.ID, b.spoke.ID)
			awaitDebounce(t, debounces).fire <- time.Now()
			store.awaitFailure(t)
			awaitDebounce(t, debounces).fire <- time.Now()
			store.awaitFailure(t)
			wake.WakeProject(b.spoke.ID)
			awaitDebounce(t, debounces).fire <- time.Now()
			results.await(t, b.spoke.ID)
			assert.Equal(t, []int64{b.spoke.ID}, results.since(start), "a wake whose retry also failed waits for the interval")
		})
	}
}

// listHookStore runs afterList once, right after a pass lists its bindings,
// and fails that listing when afterList returns an error.
type listHookStore struct {
	db.Storage
	once      sync.Once
	afterList func() error
}

func (s *listHookStore) ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error) {
	bindings, err := s.Storage.ListFederationBindings(ctx)
	var hookErr error
	s.once.Do(func() { hookErr = s.afterList() })
	if hookErr != nil {
		return nil, hookErr
	}
	return bindings, err
}

// A full pass that ends early or misses a wake does not leave a queued wake
// waiting for the next interval.
func TestRunnerKeepsWakesAFullPassDidNotServe(t *testing.T) {
	for _, tc := range []struct {
		name string
		// afterList runs once, after the first pass lists its bindings.
		afterList func(*WakeQueue) error
		// turns is how many turns the project gets without an interval.
		turns int
	}{
		{
			// A write queued before the first pass still syncs soon when that
			// pass fails before it reaches any spoke.
			name:      "listing fails",
			afterList: func(*WakeQueue) error { return errors.New("database unavailable") },
			turns:     1,
		},
		{
			// A wake for every spoke, such as a join, that arrives after the
			// listing gets a pass of its own, because the listing may not
			// include the joined binding.
			name:      "wake arrives after listing",
			afterList: func(wake *WakeQueue) error { wake.WakeAll(); return nil },
			turns:     2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := testenv.New(t)
			spoke := testenv.New(t)
			t.Setenv("KATA_HOME", t.TempDir())
			a := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 1)[0]

			wake := NewWakeQueue()
			wake.WakeProject(a.spoke.ID)
			results := newSpokeResults()
			runner := &Runner{
				DB:            &listHookStore{Storage: spoke.DB, afterList: func() error { return tc.afterList(wake) }},
				Interval:      time.Hour,
				Wake:          wake,
				Debounce:      time.Millisecond,
				OnSpokeResult: results.record,
			}
			go func() { _ = runner.Run(t.Context()) }()
			for range tc.turns {
				results.await(t, a.spoke.ID)
			}
		})
	}
}

func TestRunnerWakePushesMoveIntoLowerIDProjectBeforeTheInterval(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 2)
	// The runner serves bindings in project ID order, so the destination
	// takes its turn before the source.
	destination, source := bound[0], bound[1]
	require.Less(t, destination.spoke.ID, source.spoke.ID)

	wake := NewWakeQueue()
	results := newSpokeResults()
	runner, debounces := newWakeRunner(t, spoke, wake, results)
	ctx := t.Context()
	go func() { _ = runner.Run(ctx) }()
	results.await(t, destination.spoke.ID, source.spoke.ID)

	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.spoke.ID, Title: "moved before its first push", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.spoke.ID, ToProjectID: destination.spoke.ID,
		IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	// The daemon wakes the source for the creation, and both projects for the move.
	wake.WakeProject(source.spoke.ID)
	wake.WakeProject(destination.spoke.ID)
	awaitDebounce(t, debounces).fire <- time.Now()
	results.await(t, destination.spoke.ID, source.spoke.ID)
	// The runner debounces this wake only after the pass ends.
	wake.WakeAll()
	awaitDebounce(t, debounces)

	got, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "the hub has the issue before the next interval")
	assert.Equal(t, destination.hub.ID, got.ProjectID, "the hub has the move before the next interval")
}

// Moves that depend on other moves reach the hub in the pass that follows
// them. Projects are numbered in ID order, which is the order the runner
// serves them in.
func TestRunnerWakePushesDependentMovesBeforeTheInterval(t *testing.T) {
	type move struct{ from, to int }
	cases := []struct {
		name string
		// issues lists, per issue, the project it is created in and the moves
		// made before the next push.
		issues [][]move
	}{
		{
			name:   "a chain of moves into lower IDs",
			issues: [][]move{{{from: 2, to: 1}, {from: 1, to: 0}}},
		},
		{
			name:   "each destination waits on a later source",
			issues: [][]move{{{from: 1, to: 0}}, {{from: 2, to: 1}}},
		},
		{
			name:   "a destination waits on a pushed source and a refused one",
			issues: [][]move{{{from: 2, to: 0}}, {{from: 3, to: 1}, {from: 1, to: 0}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := testenv.New(t)
			spoke := testenv.New(t)
			t.Setenv("KATA_HOME", t.TempDir())
			bound := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 4)
			ids := make([]int64, 0, len(bound))
			for _, project := range bound {
				ids = append(ids, project.spoke.ID)
			}
			require.IsIncreasing(t, ids)

			wake := NewWakeQueue()
			results := newSpokeResults()
			runner, debounces := newWakeRunner(t, spoke, wake, results)
			ctx := t.Context()
			go func() { _ = runner.Run(ctx) }()
			results.await(t, ids...)

			type want struct {
				uid     string
				project int64
			}
			var wants []want
			for _, moves := range tc.issues {
				issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: bound[moves[0].from].spoke.ID, Title: "moved before its first push", Author: "tester",
				})
				require.NoError(t, err)
				for _, step := range moves {
					out, err := spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
						IssueID: issue.ID, FromProjectID: bound[step.from].spoke.ID, ToProjectID: bound[step.to].spoke.ID,
						IfMatchRev: issue.Revision, Actor: "tester",
					})
					require.NoError(t, err)
					issue = out.Issue
				}
				wants = append(wants, want{uid: issue.UID, project: bound[moves[len(moves)-1].to].hub.ID})
			}
			// The daemon wakes every project for a move.
			wake.WakeAll()
			awaitDebounce(t, debounces).fire <- time.Now()
			results.await(t, ids[0])
			// The pass took its wakes before its first turn, so the runner
			// debounces this one only after the pass ends.
			wake.WakeAll()
			awaitDebounce(t, debounces)

			for _, w := range wants {
				got, err := hub.DB.IssueByUID(ctx, w.uid, db.IncludeDeletedNo)
				require.NoError(t, err, "the hub has the issue before the next interval")
				assert.Equal(t, w.project, got.ProjectID, "the hub has the move before the next interval")
			}
		})
	}
}

// Only the hub's refusal of a move push sends a turn back for a retry in the
// same pass. A 404 from another request, or a hub that asked the spoke to
// wait, leaves the turn to the retry schedule.
func TestPendingMoveSourcesNeedsAMovePushRefusal(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, hub.URL, 2)
	destination, source := bound[0], bound[1]
	ctx := t.Context()
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.spoke.ID, Title: "moved before its first push", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.spoke.ID, ToProjectID: destination.spoke.ID,
		IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)

	pushRefused := &HubStatusError{Path: "/api/v1/projects/7/federation/events:ingest", StatusCode: 404}
	claimMissing := &HubStatusError{Path: "/api/v1/projects/7/issues/abc4/actions/claim", StatusCode: 404}
	cases := []struct {
		name string
		err  error
		want map[string]bool
	}{
		{name: "push refused", err: pushRefused, want: map[string]bool{source.hub.UID: true}},
		{name: "claim missing", err: claimMissing},
		{
			name: "claim missing and hub unavailable",
			err:  errors.Join(claimMissing, &HubStatusError{Path: pushRefused.Path, StatusCode: 503}),
		},
		{
			name: "push refused and claim unauthorized",
			err:  errors.Join(&HubStatusError{Path: claimMissing.Path, StatusCode: 401}, pushRefused),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pendingMoveSources(ctx, spoke.DB, destination.spoke.ID, tc.err)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A source whose events reach the hub counts as pushed even when its turn
// also fails to record the result of an offline claim retry.
func TestRunnerWakePushesMoveWhenTheSourceClaimRetryFails(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/lease/") {
			http.Error(w, "claim unavailable", http.StatusInternalServerError)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, front.URL, 2)
	destination, source := bound[0], bound[1]
	require.Less(t, destination.spoke.ID, source.spoke.ID)

	wake := NewWakeQueue()
	results := newSpokeResults()
	runner, debounces := newWakeRunner(t, spoke, wake, results)
	failures := make(chan error, 1)
	runner.OnError = func(err error) {
		select {
		case failures <- err:
		default:
		}
	}
	runner.DB = failingClaimAttemptStore{spoke.DB}
	ctx := t.Context()
	go func() { _ = runner.Run(ctx) }()
	results.await(t, destination.spoke.ID, source.spoke.ID)

	claimed, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.spoke.ID, Title: "claimed before its first push", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, source.spoke.ID, claimed.ShortID, "tester"))
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.spoke.ID, Title: "moved before its first push", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.spoke.ID, ToProjectID: destination.spoke.ID,
		IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	wake.WakeAll()
	awaitDebounce(t, debounces).fire <- time.Now()
	results.await(t, destination.spoke.ID, source.spoke.ID)
	select {
	case err := <-failures:
		require.ErrorContains(t, err, "disk full")
	case <-time.After(10 * time.Second):
		t.Fatal("claim failure was not reported")
	}
	// The runner debounces this wake only after the pass ends.
	wake.WakeAll()
	awaitDebounce(t, debounces)

	got, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "the hub has the issue before the next interval")
	assert.Equal(t, destination.hub.ID, got.ProjectID, "the hub has the move before the next interval")
}

// A source whose events reach the hub counts as pushed even when its pull
// fails afterwards, so the move it unblocks still lands in the same pass.
func TestRunnerWakePushesMoveWhenTheSourcePullFails(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var sourcePullPath atomic.Value
	sourcePullPath.Store("")
	var failPulls atomic.Bool
	var failedPulls atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failPulls.Load() && r.Method == http.MethodGet && r.URL.Path == sourcePullPath.Load() && !r.URL.Query().Has("wait") {
			failedPulls.Add(1)
			http.Error(w, "pull unavailable", http.StatusInternalServerError)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	bound := bindSpokeProjects(t, hub.DB, spoke.DB, front.URL, 2)
	destination, source := bound[0], bound[1]
	require.Less(t, destination.spoke.ID, source.spoke.ID)
	sourcePullPath.Store(fmt.Sprintf("/api/v1/projects/%d/federation/events", source.hub.ID))

	wake := NewWakeQueue()
	results := newSpokeResults()
	runner, debounces := newWakeRunner(t, spoke, wake, results)
	runner.OnError = func(error) {}
	ctx := t.Context()
	go func() { _ = runner.Run(ctx) }()
	results.await(t, destination.spoke.ID, source.spoke.ID)

	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.spoke.ID, Title: "moved before its first push", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.spoke.ID, ToProjectID: destination.spoke.ID,
		IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	// A pull that never finished makes the source pull again in its next
	// turn, even while the hub holds its poll.
	require.NoError(t, spoke.DB.RecordFederationSyncPullStarted(ctx, source.spoke.ID, time.Now().UTC()))
	failPulls.Store(true)
	wake.WakeAll()
	awaitDebounce(t, debounces).fire <- time.Now()
	results.await(t, destination.spoke.ID, source.spoke.ID)
	// The runner debounces this wake only after the pass ends.
	wake.WakeAll()
	awaitDebounce(t, debounces)

	require.Positive(t, failedPulls.Load(), "the source's pull failed")
	got, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "the hub has the issue before the next interval")
	assert.Equal(t, destination.hub.ID, got.ProjectID, "the hub has the move before the next interval")
}
