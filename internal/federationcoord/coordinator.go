// Package federationcoord serializes endpoint changes with project-scoped
// federation transport work inside one daemon process.
package federationcoord

import (
	"context"
	"errors"
	"strconv"
	"sync"
)

var projectGates sync.Map
var heldRequests sync.Map

type heldSet struct {
	mu       sync.Mutex
	requests map[chan struct{}]context.CancelFunc
}

// rwGate is a writer-preferring reader-writer gate whose blocking acquires
// respect context cancellation. Waiter channels are allocated per blocked
// caller and cleared on wake so no channel outlives its caller's synctest
// bubble across tests.
type rwGate struct {
	mu             sync.Mutex
	readers        int
	writing        bool
	writersWaiting int
	waiters        map[chan struct{}]struct{}
}

func newRWGate() *rwGate {
	return &rwGate{}
}

func (g *rwGate) broadcastLocked() {
	for ch := range g.waiters {
		close(ch)
	}
	clear(g.waiters)
}

func (g *rwGate) addWaiterLocked() chan struct{} {
	ch := make(chan struct{})
	if g.waiters == nil {
		g.waiters = make(map[chan struct{}]struct{})
	}
	g.waiters[ch] = struct{}{}
	return ch
}

func (g *rwGate) rlock(ctx context.Context) error {
	for {
		g.mu.Lock()
		if !g.writing && g.writersWaiting == 0 {
			g.readers++
			g.mu.Unlock()
			return nil
		}
		ch := g.addWaiterLocked()
		g.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			g.mu.Lock()
			delete(g.waiters, ch)
			g.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (g *rwGate) tryRLock() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writing || g.writersWaiting > 0 {
		return false
	}
	g.readers++
	return true
}

func (g *rwGate) runlock() {
	g.mu.Lock()
	g.readers--
	if g.readers == 0 {
		g.broadcastLocked()
	}
	g.mu.Unlock()
}

func (g *rwGate) lock(ctx context.Context) error {
	g.mu.Lock()
	g.writersWaiting++
	for g.writing || g.readers > 0 {
		ch := g.addWaiterLocked()
		g.mu.Unlock()
		select {
		case <-ch:
			g.mu.Lock()
		case <-ctx.Done():
			g.mu.Lock()
			delete(g.waiters, ch)
			g.writersWaiting--
			if g.writersWaiting == 0 && !g.writing {
				g.broadcastLocked()
			}
			g.mu.Unlock()
			return ctx.Err()
		}
	}
	g.writersWaiting--
	g.writing = true
	g.mu.Unlock()
	return nil
}

func (g *rwGate) unlock() {
	g.mu.Lock()
	g.writing = false
	g.broadcastLocked()
	g.mu.Unlock()
}

// BeginHeld registers a request while its caller holds the sync gate.
func BeginHeld(key string, cancel context.CancelFunc) func() {
	value, _ := heldRequests.LoadOrStore(key, &heldSet{requests: make(map[chan struct{}]context.CancelFunc)})
	held := value.(*heldSet)
	done := make(chan struct{})
	held.mu.Lock()
	held.requests[done] = cancel
	held.mu.Unlock()
	return func() {
		held.mu.Lock()
		delete(held.requests, done)
		close(done)
		held.mu.Unlock()
	}
}

// Key identifies one project in one durable daemon instance.
func Key(instanceUID string, projectID int64) string {
	return instanceUID + "\x00" + strconv.FormatInt(projectID, 10)
}

// BeginSync admits one shared transport operation. The returned function must
// be called when all remote responses and local commits are complete.
func BeginSync(
	ctx context.Context,
	key string,
	backend any,
	projectID int64,
) (func(), error) {
	gate := gateFor(key)
	if err := gate.rlock(ctx); err != nil {
		return nil, err
	}
	backendRelease := func() {}
	if locker, ok := backend.(interface {
		AcquireFederationProjectSharedLock(context.Context, int64) (func(), error)
	}); ok {
		var err error
		backendRelease, err = locker.AcquireFederationProjectSharedLock(ctx, projectID)
		if err != nil {
			gate.runlock()
			return nil, err
		}
	}
	return coordinatedRelease(backendRelease, gate.runlock), nil
}

// ErrBusy asks an interactive caller to retry after an endpoint change finishes.
var ErrBusy = errors.New("federation endpoint is busy; retry shortly")

// TryBeginSync admits shared transport without waiting behind a local rebind.
func TryBeginSync(ctx context.Context, key string, backend any, projectID int64) (func(), error) {
	gate := gateFor(key)
	if !gate.tryRLock() {
		return nil, ErrBusy
	}
	backendRelease := func() {}
	if locker, ok := backend.(interface {
		TryAcquireFederationProjectSharedLock(context.Context, int64) (func(), bool, error)
	}); ok {
		release, acquired, err := locker.TryAcquireFederationProjectSharedLock(ctx, projectID)
		if err != nil {
			gate.runlock()
			return nil, err
		}
		if !acquired {
			gate.runlock()
			return nil, ErrBusy
		}
		backendRelease = release
	}
	return coordinatedRelease(backendRelease, gate.runlock), nil
}

// BeginRebind drains existing transport operations and prevents new ones from
// starting until the returned function is called.
func BeginRebind(
	ctx context.Context,
	key string,
	backend any,
	projectID int64,
) (func(), error) {
	gate := gateFor(key)
	if err := gate.lock(ctx); err != nil {
		return nil, err
	}
	if value, ok := heldRequests.Load(key); ok {
		held := value.(*heldSet)
		held.mu.Lock()
		pending := make([]chan struct{}, 0, len(held.requests))
		for done, cancel := range held.requests {
			cancel()
			pending = append(pending, done)
		}
		held.mu.Unlock()
		for _, done := range pending {
			select {
			case <-done:
			case <-ctx.Done():
				gate.unlock()
				return nil, ctx.Err()
			}
		}
	}
	backendRelease := func() {}
	if locker, ok := backend.(interface {
		AcquireFederationProjectExclusiveLock(context.Context, int64) (func(), error)
	}); ok {
		var err error
		backendRelease, err = locker.AcquireFederationProjectExclusiveLock(ctx, projectID)
		if err != nil {
			gate.unlock()
			return nil, err
		}
	}
	return coordinatedRelease(backendRelease, gate.unlock), nil
}

func coordinatedRelease(backendRelease, localRelease func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			backendRelease()
			localRelease()
		})
	}
}

func gateFor(key string) *rwGate {
	if existing, ok := projectGates.Load(key); ok {
		return existing.(*rwGate)
	}
	gate, _ := projectGates.LoadOrStore(key, newRWGate())
	return gate.(*rwGate)
}
