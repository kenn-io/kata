package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SelectReady reads growing prefixes of a stable ready queue. A live lease
// can exclude a candidate, so try each row once until one is taken.
func SelectReady[P any](ctx context.Context, p ClaimNextReadyParams, hub bool,
	read func(int, ReadyIssuesFilter) ([]Issue, error),
	load func(int64) (Issue, P, error),
	gate func(string, ClaimPrincipal, time.Time) error,
	claim func(ClaimOwnerParams, Issue, P) (ClaimResult, error),
) (ClaimResult, error) {
	p.Now = ClaimNow(p.Now)
	filter := p.Filter
	filter.At, filter.PriorityFirst, filter.Unowned = p.Now, true, true
	for seen, limit := 0, 1; ; seen, limit = limit, limit*2 {
		if err := ctx.Err(); err != nil {
			return ClaimResult{}, err
		}
		issues, err := read(limit, filter)
		if err != nil {
			return ClaimResult{}, err
		}
		for i := seen; i < len(issues); i++ {
			// Reload the stored owner that the ready view hides on expiry.
			issue, project, err := load(issues[i].ID)
			if err != nil {
				return ClaimResult{}, err
			}
			if hub {
				err := gate(issue.UID, p.Principal, p.Now)
				if errors.Is(err, ErrClaimDenied) {
					continue
				}
				if err != nil {
					return ClaimResult{}, err
				}
			}
			// Once writing starts, any failure must roll back the whole batch.
			return claim(ClaimOwnerParams{
				IssueID: issue.ID, Actor: p.Actor, IfUnowned: true, TTL: p.TTL,
				IdempotencyKey: p.IdempotencyKey, IdempotencyFingerprint: p.IdempotencyFingerprint, Now: p.Now,
			}, issue, project)
		}
		if len(issues) < limit {
			return ClaimResult{}, nil
		}
	}
}

// ReadNextClaim loads the current issue for a recorded claim.
func ReadNextClaim(row *sql.Row, lookup func(string) (Issue, error)) (ClaimResult, error) {
	var uid string
	var result ClaimResult
	if err := row.Scan(&uid, &result.ReplayActor, &result.ReplayOrigin, &result.ReplayFingerprint); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ClaimResult{}, nil
		}
		return ClaimResult{}, err
	}

	issue, err := lookup(uid)
	if errors.Is(err, ErrNotFound) || issue.DeletedAt != nil {
		return result, nil
	}
	result.Issue = issue
	return result, err
}
