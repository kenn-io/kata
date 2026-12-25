package linearsync

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// OpenStatus opens a scoped status session for durable reconciliation.
func (a *Adapter) OpenStatus(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	if a.fetcher == nil {
		return nil, blockedStatus("linear adapter requires fetcher")
	}
	c, err := bindingConfig(b)
	if err != nil {
		return nil, statusReadError(err)
	}
	s, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return nil, statusReadError(err)
	}
	if _, err := verifyScope(ctx, s, c); err != nil {
		return nil, statusReadError(err)
	}
	status, ok := s.(StatusSession)
	if !ok {
		return nil, blockedStatus("Linear session does not support two-way status")
	}
	return &linearStatusRun{session: s, status: status, config: c, adapter: a, bindingID: b.ID}, nil
}

type linearStatusRun struct {
	session     Session
	status      StatusSession
	config      Config
	cache       statusSchema
	adapter     *Adapter
	bindingID   int64
	prefetched  map[string]issuesync.StatusObservation
	prefetchErr error
}

func mappingID(m db.IssueStatusMapping) (string, error) {
	if !strings.HasPrefix(m.Mapping.ExternalID, "issue:") {
		return "", blockedStatus("invalid Linear mapping identity")
	}
	id, err := CanonicalID(strings.TrimPrefix(m.Mapping.ExternalID, "issue:"))
	return id, statusReadError(err)
}
func (r *linearStatusRun) PrefetchStatuses(ctx context.Context, mappings []db.IssueStatusMapping) {
	r.prefetched = nil
	r.prefetchErr = nil
	var missing []string
	for _, m := range mappings {
		id, err := mappingID(m)
		if err != nil {
			continue
		}
		if r.adapter != nil && r.adapter.hasObservation(r.bindingID, r.config.SourceKey(), id, m.State.Observed) {
			continue
		}
		missing = append(missing, id)
	}
	s, ok := r.session.(*clientSession)
	if !ok || len(missing) == 0 {
		return
	}
	prefetched, err := s.ReadStatuses(ctx, r.config, missing, &r.cache)
	r.prefetched = prefetched
	if limited, ok := errors.AsType[*issuesync.StatusError](err); ok && limited != nil && limited.RetryAfter > 0 && !limited.Ambiguous {
		r.prefetchErr = err
	}
}
func (r *linearStatusRun) ReadStatus(ctx context.Context, m db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	id, err := mappingID(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	if r.adapter != nil {
		if obs, ok := r.adapter.takeObservation(r.bindingID, r.config.SourceKey(), id, m.State.Observed); ok {
			return obs, nil
		}
	}
	if obs, ok := r.prefetched[id]; ok {
		return obs, nil
	}
	if r.prefetchErr != nil {
		return issuesync.StatusObservation{}, r.prefetchErr
	}
	if s, ok := r.session.(*clientSession); ok {
		obs, _, err := s.readStatusCached(ctx, r.config, id, &r.cache)
		return obs, err
	}
	return r.status.ReadStatus(ctx, r.config, id)
}
func (r *linearStatusRun) WriteStatus(ctx context.Context, m db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	id, err := mappingID(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	return r.status.WriteStatus(ctx, r.config, id, desired, admit)
}

var (
	_ issuesync.StatusAdapter     = (*Adapter)(nil)
	_ issuesync.StatusPrefetchRun = (*linearStatusRun)(nil)
)
