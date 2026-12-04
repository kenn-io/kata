package components

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestEventWakeWorkerKeepsWakingAfterBroadcasterDropsItsSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broadcaster := daemon.NewEventBroadcaster()
		var wakes atomic.Int32
		worker := newEventWakeWorker("embedding-wake", broadcaster, func() { wakes.Add(1) })

		// One event more than a subscriber can hold makes the broadcaster drop
		// the worker's subscription before the worker has run.
		probe := broadcaster.Subscribe(daemon.SubFilter{})
		defer probe.Unsub()
		overflow := cap(probe.Ch) + 1
		for range overflow {
			broadcaster.Broadcast(daemon.NewEventMsg(1, db.Event{ProjectID: 1}))
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		synctest.Wait()
		require.EqualValues(t, overflow, wakes.Load(),
			"one wake for each event it held, and one for the events it missed")

		broadcaster.Broadcast(daemon.NewEventMsg(1, db.Event{ProjectID: 1}))
		synctest.Wait()
		require.EqualValues(t, overflow+1, wakes.Load(), "an event after the drop was not forwarded")

		cancel()
		require.NoError(t, <-done)
	})
}
