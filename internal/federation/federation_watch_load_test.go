package federation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// quietSpokeProjects is how many projects one spoke binds at one hub in the
// benchmark below.
const quietSpokeProjects = 50

// quietTestProjects is how many projects the quiet-spoke test binds. A hub on
// one CPU holds at most 32 polls, so a poll per project stays within that.
const quietTestProjects = 32

// quietBinding is one hub project a spoke binds, with its pull token and the
// hub's current cursor for it.
type quietBinding struct {
	hubProjectID int64
	token        string
	cursor       int64
}

// newQuietSpoke binds one spoke to projects projects on one hub, all through
// the harness's address.
func newQuietSpoke(tb testing.TB, watches bool, projects int) (*hubSpokeHarness, []quietBinding) {
	tb.Helper()
	h := newHubSpokeHarness(tb, false)
	h.watches.Store(watches)
	bindings := []quietBinding{{hubProjectID: h.hubProject.ID, token: h.pullToken}}
	for i := 1; i < projects; i++ {
		name := fmt.Sprintf("quiet-project-%02d", i)
		_, hub := h.addBinding(tb, name, h.url)
		bindings = append(bindings, quietBinding{hubProjectID: hub.ID, token: name + "-pull-token"})
	}
	for i := range bindings {
		var body struct {
			NextAfterID int64 `json:"next_after_id"`
		}
		status := quietHubCall(tb, http.MethodGet, h.hubURL+"/api/v1/projects/"+strconv.FormatInt(bindings[i].hubProjectID, 10)+
			"/federation/events?after_id=0", bindings[i].token, nil, &body)
		require.Equal(tb, http.StatusOK, status)
		bindings[i].cursor = body.NextAfterID
	}
	return h, bindings
}

func quietHubCall(tb testing.TB, method, url, token string, body, out any) int {
	tb.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(tb, err)
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(tb.Context(), method, url, reader)
	require.NoError(tb, err)
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request) //nolint:gosec // test-owned loopback hub
	require.NoError(tb, err)
	defer func() { _ = response.Body.Close() }()
	// Read the whole body so the client reuses its connection.
	raw, err := io.ReadAll(response.Body)
	require.NoError(tb, err)
	if out != nil && response.StatusCode == http.StatusOK {
		require.NoError(tb, json.Unmarshal(raw, out))
	}
	return response.StatusCode
}

func (f *hubFront) heldRequests() int {
	f.heldMu.Lock()
	defer f.heldMu.Unlock()
	return f.held
}

func (f *hubFront) peakHeldRequests() int {
	f.heldMu.Lock()
	defer f.heldMu.Unlock()
	return f.peakHeld
}

func (f *hubFront) resetPeakHeld() {
	f.heldMu.Lock()
	defer f.heldMu.Unlock()
	f.peakHeld = f.held
}

// An idle spoke bound to many projects at one hub keeps one request open
// there when the hub takes watches, instead of one per project. Peak
// concurrency for per-project polls is measured under the hub's full hold so
// 1-second renewal gaps between staggered watchers cannot keep one project
// between polls for the whole window; request volume is then compared over a
// fixed window with a 1-second hold.
func TestQuietSpokeHoldsOneRequestAtAHubThatTakesWatches(t *testing.T) {
	const window = 3 * time.Second
	runFirstPass := func(t *testing.T, h *hubSpokeHarness) func() {
		t.Helper()
		type spokeTurnResult struct {
			id  int64
			err error
		}
		turns := make(chan spokeTurnResult, 2*quietTestProjects)
		var errMu sync.Mutex
		var runnerErrs []error
		stopRunner := h.startConfiguredRunner(t, &Runner{
			DB:       h.spokeDB,
			Interval: time.Hour,
			OnError: func(err error) {
				errMu.Lock()
				runnerErrs = append(runnerErrs, err)
				errMu.Unlock()
			},
			OnSpokeResult: func(id int64, err error) { turns <- spokeTurnResult{id: id, err: err} },
		})
		for range quietTestProjects {
			select {
			case turn := <-turns:
				require.NoErrorf(t, turn.err, "first runner pass failed for project %d", turn.id)
			case <-time.After(30 * time.Second):
				t.Fatal("the first runner pass did not finish")
			}
		}
		var checked sync.Once
		stop := func() {
			stopRunner()
			checked.Do(func() {
				errMu.Lock()
				defer errMu.Unlock()
				require.Empty(t, runnerErrs, "runner reported errors while idle")
			})
		}
		t.Cleanup(stop)
		return stop
	}
	var pollPeak, watchPeak int
	var pollRequests, watchRequests, watchesSent int64
	t.Run("held poll per project", func(t *testing.T) {
		h, _ := newQuietSpoke(t, false, quietTestProjects)
		// Measure peak concurrency under the hub's default hold so staggered
		// 1-second renewals cannot leave one watcher outside the proxy for the
		// entire sample window.
		stop := runFirstPass(t, h)
		//nolint:kennlint // sleeptest: the 32 watchers reach the hub over real HTTP.
		require.Eventually(t, func() bool {
			return h.heldRequests() == quietTestProjects
		}, 30*time.Second, 10*time.Millisecond, "without watches the spoke holds a poll per project")
		pollPeak = h.peakHeldRequests()
		stop()
		//nolint:kennlint // sleeptest: wait for canceled held polls to unwind before measuring 1s holds.
		require.Eventually(t, func() bool {
			return h.heldRequests() == 0
		}, 10*time.Second, 10*time.Millisecond)

		h.holdSeconds.Store(1)
		pollsBefore := h.pollsWithWait.Load()
		stop = runFirstPass(t, h)
		//nolint:kennlint // sleeptest: wait for every watcher to enter its 1s hold loop before sampling.
		require.Eventually(t, func() bool {
			return h.pollsWithWait.Load()-pollsBefore >= quietTestProjects
		}, 30*time.Second, 10*time.Millisecond)
		before := h.requests.Load()
		//nolint:kennlint // sleeptest: measures the requests a quiet spoke sends over real HTTP in a fixed window.
		time.Sleep(window)
		pollRequests = h.requests.Load() - before
		stop()
	})
	t.Run("one watch", func(t *testing.T) {
		h, _ := newQuietSpoke(t, true, quietTestProjects)
		h.holdSeconds.Store(1)
		stop := runFirstPass(t, h)
		//nolint:kennlint // sleeptest: wait for the spoke to send a held watch over real HTTP.
		require.Eventually(t, func() bool {
			return h.watchRequestsWithWait.Load() > 0
		}, 30*time.Second, 10*time.Millisecond, "the spoke never asked the hub to hold a watch")
		//nolint:kennlint // sleeptest: the watchers reach the hub over real HTTP and settle into their steady hold.
		time.Sleep(2 * time.Second)
		h.resetPeakHeld()
		before, watchesBefore := h.requests.Load(), h.watchRequests.Load()
		//nolint:kennlint // sleeptest: measures the requests a quiet spoke sends over real HTTP in a fixed window.
		time.Sleep(window)
		watchPeak = h.peakHeldRequests()
		watchRequests = h.requests.Load() - before
		watchesSent = h.watchRequests.Load() - watchesBefore
		stop()
	})
	t.Logf("%d projects over %s with a 1s hold: held poll per project: %d open at once, %d requests; one watch: %d open at once, %d requests",
		quietTestProjects, window, pollPeak, pollRequests, watchPeak, watchRequests)
	require.Equal(t, quietTestProjects, pollPeak, "without watches the spoke holds a poll per project")
	require.Positive(t, watchesSent, "the spoke keeps watching while its projects are quiet")
	require.GreaterOrEqual(t, watchPeak, 1, "the spoke keeps a watch open while its projects are quiet")
	require.LessOrEqual(t, watchPeak, 2, "a reissued watch may overlap the one it replaces, but never more")
	require.Less(t, watchRequests*10, pollRequests, "one watch sends far fewer requests than a poll per project")
}

// A spoke whose interval is far shorter than the hub's hold still sends no
// plain poll for a binding that a held watch covers. A pass that runs in the
// short gap between two holds may poll, at most once per binding per hold.
// Each pass's own debug line is the record of its choice; the hub's arrival
// times cannot show it, because a poll chosen in a gap can reach the hub
// after the next hold starts.
func TestQuietSpokeSendsNoPlainPollWhileTheHubHoldsItsWatch(t *testing.T) {
	const (
		projects = 8
		hold     = 2 * time.Second
		// passes is how many interval passes the test measures, about three
		// seconds at the interval below: longer than one hold.
		passes = 30
	)
	logs := captureDebugLog(t)
	h, _ := newQuietSpoke(t, true, projects)
	h.holdSeconds.Store(int64(hold / time.Second))
	turns := make(chan int64, 4*projects)
	// A full channel drops the turn, so the runner never blocks on a test that
	// has stopped reading; a dropped turn only makes the test wait longer.
	h.startConfiguredRunner(t, &Runner{DB: h.spokeDB, Interval: 100 * time.Millisecond, OnSpokeResult: func(id int64, _ error) {
		select {
		case turns <- id:
		default:
		}
	}})
	awaitPasses := func(count int, phase string) {
		for range count * projects {
			select {
			case <-turns:
			case <-time.After(10 * time.Second):
				t.Fatalf("the runner stopped its interval passes during %s", phase)
			}
		}
	}
	awaitPasses(1, "the first pass")
	// Several more passes let every binding join the watch and the hub hold it.
	awaitPasses(5, "the watch setup")
	require.Positive(t, h.watchRequestsWithWait.Load(), "the spoke never asked the hub to hold a watch")
	h.resetPeakHeld()
	watchesBefore, logged, plainBefore := h.watchRequestsWithWait.Load(), len(logs.hubPolls(t)), h.pollsWithoutWait.Load()
	awaitPasses(passes, "the measurement")
	watchesDuring, polls := h.watchRequestsWithWait.Load()-watchesBefore, logs.hubPolls(t)[logged:]
	t.Logf("%d projects over %d passes (%d hub watches) with a 100ms interval and a %s hold: %d plain polls chosen, %d reached the hub",
		projects, passes, watchesDuring, hold, len(polls), h.pollsWithoutWait.Load()-plainBefore)
	require.GreaterOrEqual(t, h.peakHeldRequests(), 1, "the hub did not hold the spoke's watch during the passes")
	perBinding := map[int64]int{}
	for _, poll := range polls {
		require.Equal(t, "no poll held", poll.reason, "project %d polled the hub while a held watch covered it", poll.projectID)
		perBinding[poll.projectID]++
	}
	holds := int(watchesDuring) + 1
	for projectID, count := range perBinding {
		require.LessOrEqual(t, count, holds, "project %d polled more often than the hub renewed its hold", projectID)
	}
}

// BenchmarkQuietRoundAtHub times one round of asking the hub whether any of
// 50 quiet projects has work, once through a poll per project and once through
// one watch. Neither asks the hub to wait, so the time is the round trip over
// loopback: the hub's work plus the client's.
func BenchmarkQuietRoundAtHub(b *testing.B) {
	h, bindings := newQuietSpoke(b, true, quietSpokeProjects)
	project := func(binding quietBinding) string {
		return h.hubURL + "/api/v1/projects/" + strconv.FormatInt(binding.hubProjectID, 10)
	}
	b.Run("poll per project", func(b *testing.B) {
		for b.Loop() {
			for _, binding := range bindings {
				var page struct {
					Events        []json.RawMessage `json:"events"`
					ResetRequired bool              `json:"reset_required"`
				}
				status := quietHubCall(b, http.MethodGet, project(binding)+"/federation/events?limit=1&after_id="+strconv.FormatInt(binding.cursor, 10), binding.token, nil, &page)
				require.Equal(b, http.StatusOK, status)
				require.Empty(b, page.Events)
				require.False(b, page.ResetRequired)
			}
		}
		b.ReportMetric(float64(len(bindings)), "requests/op")
	})
	b.Run("one watch", func(b *testing.B) {
		lead, others := bindings[0], make([]map[string]any, 0, len(bindings)-1)
		for _, binding := range bindings[1:] {
			others = append(others, map[string]any{"project_id": binding.hubProjectID, "after_id": binding.cursor, "token": binding.token})
		}
		body := map[string]any{"after_id": lead.cursor, "projects": others}
		for b.Loop() {
			var answer struct {
				Ready     []int64 `json:"ready"`
				Unwatched []int64 `json:"unwatched"`
			}
			status := quietHubCall(b, http.MethodPost, project(lead)+"/federation/events:watch", lead.token, body, &answer)
			require.Equal(b, http.StatusOK, status)
			require.Empty(b, answer.Ready)
			require.Empty(b, answer.Unwatched)
		}
		b.ReportMetric(1, "requests/op")
	})
}
