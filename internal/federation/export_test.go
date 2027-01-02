package federation

import (
	"time"

	"go.kenn.io/kata/internal/db"
)

// SetRelayMaxAcceptEnvelopesForTest overrides the maximum relay accept batch
// size for the duration of a test and returns a restore function.
func SetRelayMaxAcceptEnvelopesForTest(limit int) func() {
	previous := db.SetRelayMaxAcceptEnvelopes(limit)
	return func() { db.SetRelayMaxAcceptEnvelopes(previous) }
}

// SetRelaySyncTurnBudgetForTest lowers the batches one relay sync turn moves
// per stream and the deliveries per batch, so a small project exceeds a turn.
func SetRelaySyncTurnBudgetForTest(batches, batchLimit int) func() {
	previousBatches, previousLimit := relaySyncTurnBatches, relaySyncBatchLimit
	relaySyncTurnBatches, relaySyncBatchLimit = batches, batchLimit
	return func() { relaySyncTurnBatches, relaySyncBatchLimit = previousBatches, previousLimit }
}

// SetRelayPushBatchBodyBytesForTest overrides the relay push request byte
// budget for the duration of a test and returns a restore function.
func SetRelayPushBatchBodyBytesForTest(limit int) func() {
	previous := relayPushBatchBodyBytes
	relayPushBatchBodyBytes = limit
	return func() { relayPushBatchBodyBytes = previous }
}

// SetEmbeddingProducerClockForTest replaces the clock that bounds how long a
// pending artifact offer defers local fill.
func SetEmbeddingProducerClockForTest(now func() time.Time) func() {
	previous := producerNow
	producerNow = now
	return func() { producerNow = previous }
}

// SetRefusalClockForTest replaces the clock that schedules this runner's relay
// refusal retries.
func (r *Runner) SetRefusalClockForTest(now func() time.Time) { r.refusalClock = now }

// SetDebounceTimerForTest replaces the timer this runner starts when a wake
// reaches it while it waits for its interval.
func (r *Runner) SetDebounceTimerForTest(newTimer func(time.Duration) Timer) {
	r.debounceTimer = newTimer
}
