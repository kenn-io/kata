package reminderssync

import (
	"context"
	"maps"

	"go.kenn.io/kata/internal/issuesync"
)

// AllowlistFetcher applies the daemon's list grant at every session opening.
// Keeping this guard at the provider boundary protects scheduled, manual,
// status, and publication paths from stale or removed configuration grants.
type AllowlistFetcher struct {
	Inner   Fetcher
	Allowed map[string]struct{}
}

// NewAllowlistFetcher wraps a daemon-owned fetcher with an explicit list
// allowlist. A nil or empty allowlist grants no access.
func NewAllowlistFetcher(inner Fetcher, ids []string) Fetcher {
	allowed := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		allowed[id] = struct{}{}
	}
	if existing, ok := inner.(*AllowlistFetcher); ok {
		if maps.Equal(existing.Allowed, allowed) {
			return existing
		}
		inner = existing.Inner
	}
	return &AllowlistFetcher{Inner: inner, Allowed: allowed}
}

// ForRun denies sessions outside the daemon's current list grant.
func (f *AllowlistFetcher) ForRun(ctx context.Context, c Config) (Session, error) {
	if f == nil || f.Inner == nil {
		return nil, &issuesync.StatusError{Message: "Reminders helper is unavailable", Blocked: true}
	}
	if _, ok := f.Allowed[c.ListID]; !ok {
		return nil, &issuesync.StatusError{Message: "Reminders list is not allowed by the daemon", Blocked: true}
	}
	return f.Inner.ForRun(ctx, c)
}
