package httpd_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestBroadcaster_SubscribeAndUnsubLifecycle(t *testing.T) {
	b := httpd.NewEventBroadcaster()
	sub := b.Subscribe(httpd.SubFilter{})
	sub.Unsub()
	// Calling Unsub twice must be safe — closes only once.
	sub.Unsub()
	daemontest.AssertChannelClosed(t, sub.Ch, time.Second, "sub.Ch after Unsub")
}

func TestBroadcaster_BroadcastFansToMatchingFiltersOnly(t *testing.T) {
	b := httpd.NewEventBroadcaster()
	all := b.Subscribe(httpd.SubFilter{})
	a := b.Subscribe(httpd.SubFilter{ProjectID: 1})
	other := b.Subscribe(httpd.SubFilter{ProjectID: 2})
	defer all.Unsub()
	defer a.Unsub()
	defer other.Unsub()

	daemontest.BroadcastEvent(b, 1, 100)

	gotAll := daemontest.ReceiveMsg(t, all.Ch, time.Second, "cross-project subscriber")
	assert.Equal(t, httpd.StreamKindEvent, gotAll.Kind)
	assert.Equal(t, int64(100), gotAll.Event.ID)

	gotA := daemontest.ReceiveMsg(t, a.Ch, time.Second, "project-1 subscriber")
	assert.Equal(t, int64(100), gotA.Event.ID)

	daemontest.AssertNoReceive(t, other.Ch, 50*time.Millisecond, "project-2 subscriber must not receive a project-1 event") //nolint:kennlint // deadlinetest: bounded absence checks that project-2 subscriber must not receive a project-1 event
}

func TestBroadcaster_ResetFansToAllMatchingFilters(t *testing.T) {
	b := httpd.NewEventBroadcaster()
	all := b.Subscribe(httpd.SubFilter{})
	a := b.Subscribe(httpd.SubFilter{ProjectID: 1})
	projects := b.Subscribe(httpd.SubFilter{Projects: map[int64]string{2: "project"}})
	defer all.Unsub()
	defer a.Unsub()
	defer projects.Unsub()

	b.Broadcast(httpd.NewResetMsg(1, 999))

	for i, ch := range []<-chan httpd.StreamMsg{all.Ch, a.Ch} {
		got := daemontest.ReceiveMsg(t, ch, time.Second, "reset subscriber")
		assert.Equalf(t, httpd.StreamKindReset, got.Kind, "subscriber %d", i)
		assert.Equalf(t, int64(999), got.ResetID, "subscriber %d", i)
	}
	b.Broadcast(httpd.NewResetMsg(0, 0))
	for i, ch := range []<-chan httpd.StreamMsg{all.Ch, a.Ch, projects.Ch} {
		got := daemontest.ReceiveMsg(t, ch, time.Second, "global reset subscriber")
		assert.Equalf(t, httpd.StreamKindReset, got.Kind, "subscriber %d", i)
		assert.Zero(t, got.ResetID)
	}
}

func TestBroadcaster_OverflowDisconnectsSlowSubscriberOnly(t *testing.T) {
	b := httpd.NewEventBroadcaster()
	slow := b.Subscribe(httpd.SubFilter{})
	fast := b.Subscribe(httpd.SubFilter{})
	defer fast.Unsub()
	// Don't Unsub slow. Nobody reads it, so 300 events overflow its buffer of 256
	// and the broadcaster closes it. Each event is read from fast at once.
	for i := range int64(300) {
		daemontest.BroadcastEvent(b, 1, i+1)
		select {
		case _, ok := <-fast.Ch:
			require.True(t, ok, "event %d must reach the subscriber that keeps up", i+1)
		default:
			require.Fail(t, "a subscriber that keeps up must receive every event")
		}
	}

	daemontest.AssertChannelClosed(t, slow.Ch, time.Second, "slow subscriber's channel must close on overflow")
}

func TestBroadcaster_RaceFuzz(t *testing.T) {
	// -race coverage for concurrent Subscribe/Broadcast/Unsub.
	// The test asserts no goroutine leaks (every Unsub completes) and no
	// data races (caught by -race). Without -race, the test still verifies
	// the wg.Wait() returns within the deadline (no deadlock).
	b := httpd.NewEventBroadcaster()
	var wg sync.WaitGroup
	const N = 200
	for i := range N {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sub := b.Subscribe(httpd.SubFilter{ProjectID: int64(i % 5)})
			drain := make(chan struct{})
			go func() {
				for range sub.Ch { //nolint:revive // empty body: drain only, values discarded
				}
				close(drain)
			}()
			//nolint:kennlint // sleeptest: The delay lets broadcasts overlap the subscription; no signal marks that race.
			time.Sleep(time.Microsecond)
			sub.Unsub()
			<-drain
		}(i)
	}
	for i := range N {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			evt := &db.Event{ID: int64(i + 1), ProjectID: int64(i % 5), Type: "issue.created"}
			b.Broadcast(httpd.NewEventMsg(evt.ProjectID, *evt))
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		// expected: all goroutines completed cleanly
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		t.Fatal("race fuzz did not complete within 10s — possible deadlock")
	}
}

func TestBroadcaster_MoveWakesSourceWithoutUnrelatedOverflow(t *testing.T) {
	broadcaster := httpd.NewEventBroadcaster()
	source := broadcaster.Subscribe(httpd.SubFilter{ProjectID: 1, ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAVA"})
	destination := broadcaster.Subscribe(httpd.SubFilter{ProjectID: 2, ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAVB"})
	defer source.Unsub()
	defer destination.Unsub()
	for i := range 300 {
		broadcaster.Broadcast(httpd.NewEventMsg(3, db.Event{ID: int64(i + 1), ProjectID: 3, Type: "issue.updated", Payload: `{"from_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVA"}`}))
	}
	broadcaster.Broadcast(httpd.NewResetMsg(3, 300))
	broadcaster.Broadcast(httpd.NewEventMsg(1, db.Event{ID: 301, ProjectID: 1, Type: "issue.updated"}))
	broadcaster.Broadcast(httpd.NewEventMsg(2, db.Event{ID: 302, ProjectID: 2, Type: "issue.moved", Payload: `{"from_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVA","to_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVB"}`}))
	own := daemontest.ReceiveMsg(t, source.Ch, time.Second, "source issue event after unrelated burst")
	assert.Equal(t, int64(301), own.Event.ID)
	moved := daemontest.ReceiveMsg(t, source.Ch, time.Second, "source move departure")
	assert.Equal(t, int64(302), moved.Event.ID)
	arrived := daemontest.ReceiveMsg(t, destination.Ch, time.Second, "destination move arrival")
	assert.Equal(t, int64(302), arrived.Event.ID)
	select {
	case extra := <-source.Ch:
		t.Fatalf("unexpected source delivery: %+v", extra)
	default:
	}
	select {
	case extra := <-destination.Ch:
		t.Fatalf("unexpected destination delivery: %+v", extra)
	default:
	}
}

// Projection wakeups are internal and cannot enter ordinary event consumers.
func TestBroadcasterInboxProjectionWakeIsPrivate(t *testing.T) {
	b := httpd.NewEventBroadcaster()
	ordinary := b.Subscribe(httpd.SubFilter{})
	inbox := b.Subscribe(httpd.SubFilter{Inbox: true})
	defer ordinary.Unsub()
	defer inbox.Unsub()
	b.InvalidateInbox()
	daemontest.ReceiveMsg(t, inbox.Ch, time.Second, "inbox projection wake")
	select {
	case msg := <-ordinary.Ch:
		t.Fatalf("private projection wake reached an ordinary subscriber: %+v", msg)
	default:
	}
}
