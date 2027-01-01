package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

func openDirectPushCoalesceFixture(
	t *testing.T,
	handler http.HandlerFunc,
) (db.Storage, db.Project, db.FederationBinding, config.FederationCredential, db.Event) {
	t.Helper()
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	store, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               server.URL,
		HubProjectID:         99,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL:       server.URL,
		HubProjectID: 99,
		Token:        "test-token",
		Capabilities: "claim,push",
	}
	_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Fresh issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	return store, project, binding, cred, event
}

func TestDirectSpokePushFlightCoalescing(t *testing.T) {
	t.Run("targeted-waiter-wakes-on-cursor-progress-before-leader-finishes", func(t *testing.T) {
		store, _, binding, _, event := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused", http.StatusInternalServerError)
		})
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			leaderBinding := binding
			flight, finishLeader, acquired, err := acquireDirectPushFlight(ctx, store, &leaderBinding, 0)
			require.NoError(t, err)
			require.True(t, acquired)

			waiterDone := make(chan error, 1)
			var waiterAcquired atomic.Bool
			var waiterCursor atomic.Int64
			go func() {
				waiterBinding := binding
				_, _, got, waiterErr := acquireDirectPushFlight(ctx, store, &waiterBinding, event.ID)
				waiterAcquired.Store(got)
				waiterCursor.Store(waiterBinding.PushCursorEventID)
				waiterDone <- waiterErr
			}()
			synctest.Wait()

			// Leader advances cursor past target while continuing to drain later pages.
			flight.notifyProgress(event.ID)
			require.NoError(t, <-waiterDone)
			require.False(t, waiterAcquired.Load(), "waiter must not take a second push flight")
			require.Equal(t, event.ID, waiterCursor.Load())

			// Leader is still active until finishLeader is called.
			finishLeader(nil)
		})
	})

	t.Run("waiter-learns-that-earlier-work-is-held", func(t *testing.T) {
		store, _, binding, _, event := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused", http.StatusInternalServerError)
		})
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			leaderBinding := binding
			flight, finishLeader, acquired, err := acquireDirectPushFlight(ctx, store, &leaderBinding, 0)
			require.NoError(t, err)
			require.True(t, acquired)
			waiterDone := make(chan error, 1)
			go func() {
				waiterBinding := binding
				_, _, _, waiterErr := acquireDirectPushFlight(ctx, store, &waiterBinding, event.ID)
				waiterDone <- waiterErr
			}()
			synctest.Wait()

			// The hub has the awaited event, but the cursor stays behind it.
			flight.deliverOutOfOrder(ErrFederationPushQuarantined)
			flight.notifyAcked(0, []int64{event.ID})
			require.ErrorIs(t, <-waiterDone, ErrFederationPushQuarantined)
			finishLeader(nil)
		})
	})

	t.Run("waiter-cancels-while-parked-without-disrupting-leader", func(t *testing.T) {
		store, _, binding, _, event := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused", http.StatusInternalServerError)
		})
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			leaderBinding := binding
			_, finishLeader, acquired, err := acquireDirectPushFlight(ctx, store, &leaderBinding, 0)
			require.NoError(t, err)
			require.True(t, acquired)

			waiterCtx, cancelWaiter := context.WithCancel(ctx)
			waiterDone := make(chan error, 1)
			go func() {
				waiterBinding := binding
				_, _, _, waiterErr := acquireDirectPushFlight(waiterCtx, store, &waiterBinding, event.ID)
				waiterDone <- waiterErr
			}()
			synctest.Wait()

			cancelWaiter()
			require.ErrorIs(t, <-waiterDone, context.Canceled)
			finishLeader(nil)
		})
	})

	t.Run("leader-busy-propagates-to-waiter-without-retrying", func(t *testing.T) {
		store, _, binding, _, event := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused", http.StatusInternalServerError)
		})
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			leaderBinding := binding
			_, finishLeader, acquired, err := acquireDirectPushFlight(ctx, store, &leaderBinding, 0)
			require.NoError(t, err)
			require.True(t, acquired)

			waiterDone := make(chan error, 1)
			go func() {
				waiterBinding := binding
				_, _, waiterAcquired, waiterErr := acquireDirectPushFlight(ctx, store, &waiterBinding, event.ID)
				require.False(t, waiterAcquired)
				waiterDone <- waiterErr
			}()
			synctest.Wait()

			busyErr := &HubStatusError{
				StatusCode: http.StatusTooManyRequests,
				Body:       `{"status":429,"error":{"code":"admission_limited","message":"hub busy"}}`,
				RetryAfter: 5 * time.Second,
			}
			finishLeader(busyErr)

			var got *HubStatusError
			require.ErrorAs(t, <-waiterDone, &got)
			require.Equal(t, http.StatusTooManyRequests, got.StatusCode)
			require.Equal(t, 5*time.Second, got.RetryAfter)
		})
	})

	t.Run("canceled-leader-hands-off-to-parked-waiter", func(t *testing.T) {
		store, _, binding, _, event := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unused", http.StatusInternalServerError)
		})
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			leaderBinding := binding
			_, finishLeader, acquired, err := acquireDirectPushFlight(ctx, store, &leaderBinding, 0)
			require.NoError(t, err)
			require.True(t, acquired)

			waiterAcquired := make(chan func(error), 1)
			waiterErrCh := make(chan error, 1)
			go func() {
				waiterBinding := binding
				_, finishWaiter, got, waiterErr := acquireDirectPushFlight(ctx, store, &waiterBinding, event.ID)
				if waiterErr != nil {
					waiterErrCh <- waiterErr
					return
				}
				if !got {
					waiterErrCh <- context.Canceled
					return
				}
				waiterAcquired <- finishWaiter
			}()
			synctest.Wait()

			finishLeader(context.Canceled)
			select {
			case finishWaiter := <-waiterAcquired:
				finishWaiter(nil)
			case err := <-waiterErrCh:
				t.Fatalf("expected waiter to take over canceled flight, got error: %v", err)
			}
		})
	})

	t.Run("end-to-end-claim-push-wakes-after-page-1-while-page-2-stalls", func(t *testing.T) {
		SetPushPageLimitForTest(t, 1)
		ctx := t.Context()
		page1Entered := make(chan struct{})
		page1Release := make(chan struct{})
		page2Entered := make(chan struct{})
		page2Release := make(chan struct{})
		stop := make(chan struct{})
		var ingests atomic.Int32

		store, project, binding, cred, firstEvent := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
				http.NotFound(w, r)
				return
			}
			var req api.FederationIngestEventsRequestBody
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			call := ingests.Add(1)
			switch call {
			case 1:
				close(page1Entered)
				select {
				case <-page1Release:
				case <-r.Context().Done():
					return
				case <-stop:
					return
				}
			case 2:
				close(page2Entered)
				select {
				case <-page2Release:
				case <-r.Context().Done():
					return
				case <-stop:
					return
				}
			}
			lastID := req.Events[len(req.Events)-1].EventID
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(req.Events),
				PushCursorEventID: lastID,
			})
		})
		t.Cleanup(func() { close(stop) })

		// Create a second issue so the full-drain background push has 2 pages.
		for i := range 2 {
			_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Later " + strconv.Itoa(i), Author: "tester",
			})
			require.NoError(t, err)
		}

		leaderClient, err := NewClient(ctx, cred.HubURL, cred.Token, clientpkg.Opts{})
		require.NoError(t, err)
		leaderDone := make(chan error, 1)
		go func() {
			leaderDone <- PushDirectSpoke(ctx, store, binding, cred.HubProjectID, leaderClient)
		}()
		<-page1Entered

		waiterDone := make(chan error, 1)
		pushPending := DirectSpokePushPending(store, nil)
		go func() {
			waiterDone <- pushPending(db.WithFederationPushThrough(ctx, firstEvent.ID), binding, cred)
		}()

		// Wait until the targeted claim push has joined the active leader flight
		// before letting page 1 finish, so the test deterministically exercises
		// flight coalescing rather than a post-page-1 fast path.
		require.NoError(t, WaitDirectPushWaiterForTest(ctx, store.InstanceUID(), binding.ProjectID))

		// Release page 1 (which includes firstEvent) while keeping page 2 blocked.
		close(page1Release)
		<-page2Entered

		// Claim push MUST return immediately once page 1 acknowledged firstEvent,
		// without waiting for page 2 to finish.
		require.NoError(t, <-waiterDone)

		close(page2Release)
		require.NoError(t, <-leaderDone)
		require.EqualValues(t, 3, ingests.Load(), "background push drained 3 single-event pages with zero duplicate claim ingests")
	})

	t.Run("end-to-end-claim-push-wakes-after-partial-refusal-accepts-target-while-page-2-stalls", func(t *testing.T) {
		SetPushPageLimitForTest(t, 2)
		ctx := t.Context()
		page1Entered := make(chan struct{})
		page1Release := make(chan struct{})
		page2Entered := make(chan struct{})
		page2Release := make(chan struct{})
		stop := make(chan struct{})
		var ingests atomic.Int32

		store, project, binding, cred, refusedEvent := openDirectPushCoalesceFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
				http.NotFound(w, r)
				return
			}
			var req api.FederationIngestEventsRequestBody
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			call := ingests.Add(1)
			switch call {
			case 1:
				close(page1Entered)
				select {
				case <-page1Release:
				case <-r.Context().Done():
					return
				case <-stop:
					return
				}
				// Refuse event 0 while accepting event 1 so PushCursorEventID
				// stays at 0 and event 1 is acknowledged individually.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
					Accepted:          len(req.Events) - 1,
					PushCursorEventID: 0,
					RefusedEvents: []api.FederationIngestRefusedEvent{{
						EventUID: req.Events[0].EventUID,
						EventID:  req.Events[0].EventID,
						Code:     db.UnsupportedEventFeaturesCode,
						Message:  "unrelated event refused",
					}},
				})
				return
			case 2:
				close(page2Entered)
				select {
				case <-page2Release:
				case <-r.Context().Done():
					return
				case <-stop:
					return
				}
			}
			lastID := req.Events[len(req.Events)-1].EventID
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(req.Events),
				PushCursorEventID: lastID,
			})
		})
		t.Cleanup(func() { close(stop) })

		// Create the target issue (event 2 in page 1) and a later issue (page 2).
		targetIssue, targetEvent, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Target claim issue", Author: "tester",
		})
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Page 2 issue", Author: "tester",
		})
		require.NoError(t, err)

		leaderClient, err := NewClient(ctx, cred.HubURL, cred.Token, clientpkg.Opts{})
		require.NoError(t, err)
		leaderDone := make(chan error, 1)
		go func() {
			leaderDone <- PushDirectSpoke(ctx, store, binding, cred.HubProjectID, leaderClient)
		}()
		<-page1Entered

		waiterDone := make(chan error, 1)
		pushPending := DirectSpokePushPending(store, nil)
		go func() {
			waiterDone <- pushPending(db.WithFederationPushThrough(ctx, targetEvent.ID), binding, cred)
		}()
		require.NoError(t, WaitDirectPushWaiterForTest(ctx, store.InstanceUID(), binding.ProjectID))

		// Release page 1 (refuses refusedEvent, individually accepts targetEvent)
		// while keeping page 2 blocked.
		close(page1Release)
		<-page2Entered

		// Claim push MUST wake as soon as targetEvent is individually acknowledged,
		// without waiting for stalled page 2.
		require.NoError(t, <-waiterDone)

		// Target issue is no longer pending push, while refusedEvent stays unacked.
		pendingTarget, err := db.PendingFederationMaterializingEventID(ctx, store, project.ID, 0, targetIssue.UID)
		require.NoError(t, err)
		require.Zero(t, pendingTarget)
		pendingEvents, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), 0, 10)
		require.NoError(t, err)
		require.NotEmpty(t, pendingEvents)
		require.Equal(t, refusedEvent.UID, pendingEvents[0].UID)

		close(page2Release)
		leaderErr := <-leaderDone
		require.Error(t, leaderErr)
		require.Contains(t, leaderErr.Error(), "refused")
		require.EqualValues(t, 2, ingests.Load())
	})
}
