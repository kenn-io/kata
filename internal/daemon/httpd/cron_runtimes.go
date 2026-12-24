package httpd

import (
	"errors"
	"sync"
	"time"

	"go.kenn.io/kata/internal/cron"
)

const defaultMaxRuntimes = 4096

// ErrCronRuntimeLimit reports that the cron runtime registry is full.
var ErrCronRuntimeLimit = errors.New("cron runtime inventory is full")

type cronRuntimeKey struct {
	projectID int64
	uid       string
}

// CronRuntimeRegistry belongs to one server lifetime, independent of persisted events.
// By default it retains at most 4096 observations across the daemon.
type CronRuntimeRegistry struct {
	mu         sync.Mutex
	entries    map[cronRuntimeKey]cron.Runtime
	startedAt  time.Time
	clock      func() time.Time
	MaxEntries int
}

// NewCronRuntimeRegistry uses an injected clock for deterministic expiry tests.
func NewCronRuntimeRegistry(startedAt time.Time, clock func() time.Time) *CronRuntimeRegistry {
	if clock == nil {
		clock = time.Now
	}
	if startedAt.IsZero() {
		startedAt = clock().UTC()
	}
	return &CronRuntimeRegistry{
		entries:    map[cronRuntimeKey]cron.Runtime{},
		startedAt:  startedAt,
		clock:      clock,
		MaxEntries: defaultMaxRuntimes,
	}
}

func (r *CronRuntimeRegistry) prune(now time.Time) {
	for k, v := range r.entries {
		if !now.Before(v.ExpiresAt.Add(24 * time.Hour)) {
			delete(r.entries, k)
		}
	}
}

// evictOldestExpired removes the oldest expired observation. Caller holds r.mu.
func (r *CronRuntimeRegistry) evictOldestExpired(now time.Time) bool {
	var candidate cronRuntimeKey
	var oldest time.Time
	found := false
	for key, value := range r.entries {
		if cron.RuntimeStatus(value, now) != "expired" {
			continue
		}
		if !found || value.ExpiresAt.Before(oldest) || value.ExpiresAt.Equal(oldest) && (key.projectID < candidate.projectID || key.projectID == candidate.projectID && key.uid < candidate.uid) {
			candidate, oldest, found = key, value.ExpiresAt, true
		}
	}
	if found {
		delete(r.entries, candidate)
	}
	return found
}

// Beat validates and records one runtime heartbeat.
func (r *CronRuntimeRegistry) Beat(projectID int64, id, actor string, b cron.RuntimeBeat) (cron.Runtime, error) {
	b, err := cron.NormalizeRuntimeBeat(b)
	if err != nil {
		return cron.Runtime{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock().UTC()
	r.prune(now)
	limit := r.MaxEntries
	if limit <= 0 {
		limit = defaultMaxRuntimes
	}
	key := cronRuntimeKey{projectID, id}
	old, exists := r.entries[key]
	if !exists && len(r.entries) >= limit && !r.evictOldestExpired(now) {
		return cron.Runtime{}, ErrCronRuntimeLimit
	}
	first := old.FirstSeenAt
	if !exists {
		first = now
	}
	v := cron.Runtime{
		RuntimeBeat: b,
		UID:         id,
		Actor:       actor,
		FirstSeenAt: first,
		LastSeenAt:  now,
		ExpiresAt:   now.Add(time.Duration(b.IntervalSeconds) * 3 * time.Second),
	}
	if b.State == "stopping" {
		v.ExpiresAt = now
	}
	v.Status = cron.RuntimeStatus(v, now)
	r.entries[key] = v
	return v, nil
}

// List evaluates a project's retained runtimes without holding the lock.
func (r *CronRuntimeRegistry) List(projectID int64) cron.RuntimeInventory {
	r.mu.Lock()
	now := r.clock().UTC()
	r.prune(now)
	entries := []cron.Runtime{}
	for k, v := range r.entries {
		if k.projectID == projectID {
			entries = append(entries, v)
		}
	}
	r.mu.Unlock()
	return cron.EvaluateRuntimes(entries, now, r.startedAt)
}
