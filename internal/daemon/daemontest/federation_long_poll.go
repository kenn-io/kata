package daemontest

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// FederationReadProbe wraps a hub store to count the ReadFederation calls that
// have returned and to run a hook before a chosen call. Polls read on server
// goroutines while the test watches, so mu guards every field.
type FederationReadProbe struct {
	db.Storage
	mu       sync.Mutex
	started  int
	returned int
	last     db.FederationReadResult
	changed  chan struct{}
	before   func(read int) error
}

// NewFederationReadProbe wraps store.
func NewFederationReadProbe(store db.Storage) *FederationReadProbe {
	return &FederationReadProbe{Storage: store, changed: make(chan struct{})}
}

// PollWakeSecretBus is the wake bus a store shared by several hub processes
// implements.
type PollWakeSecretBus interface {
	feddb.FederationPollWakeBus
	FederationPollWakeSecret(context.Context) ([]byte, error)
}

// HubStore returns the probe as the hub's store. A store shared by several hub
// processes must stay a wake bus, or the server never starts the bridge that
// carries their wakeups.
func (p *FederationReadProbe) HubStore() db.Storage {
	if bus, ok := p.Storage.(PollWakeSecretBus); ok {
		return struct {
			*FederationReadProbe
			PollWakeSecretBus
		}{p, bus}
	}
	return p
}

// BeforeRead runs hook before each later ReadFederation call, with the call's
// 1-based number.
func (p *FederationReadProbe) BeforeRead(hook func(read int) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.before = hook
}

// ReadFederation runs the hook, reads from the wrapped store, and records the
// result.
func (p *FederationReadProbe) ReadFederation(ctx context.Context, params db.FederationReadParams) (db.FederationReadResult, error) {
	p.mu.Lock()
	p.started++
	read, before := p.started, p.before
	p.mu.Unlock()
	if before != nil {
		if err := before(read); err != nil {
			return db.FederationReadResult{}, err
		}
	}
	result, err := p.Storage.ReadFederation(ctx, params)
	p.mu.Lock()
	p.returned++
	p.last = result
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	return result, err
}

// ReadsReturned returns how many ReadFederation calls have returned.
func (p *FederationReadProbe) ReadsReturned() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.returned
}

// LastResult returns the result of the latest ReadFederation call.
func (p *FederationReadProbe) LastResult() db.FederationReadResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

// WaitForReads blocks until n ReadFederation calls have returned.
func (p *FederationReadProbe) WaitForReads(t testing.TB, n int) {
	t.Helper()
	//nolint:kennlint // deadlinetest: bounds a read made by a hub handler reached over real HTTP.
	deadline := time.After(10 * time.Second)
	for {
		p.mu.Lock()
		returned, changed := p.returned, p.changed
		p.mu.Unlock()
		if returned >= n {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("the hub returned %d federation reads, want %d", returned, n)
		}
	}
}

// LongPollResult is one answered federation long poll.
type LongPollResult struct {
	// err is set when the request itself failed; the other fields are then
	// empty.
	Err     error
	Status  int
	Header  http.Header
	Body    PollBodyForTest
	Raw     []byte
	Elapsed time.Duration
}

// PollBodyForTest is the part of an events poll response that tests check.
type PollBodyForTest struct {
	Events []struct {
		EventID int64  `json:"event_id"`
		Type    string `json:"type"`
	} `json:"events"`
	NextAfterID   int64 `json:"next_after_id"`
	ResetRequired bool  `json:"reset_required"`
}
