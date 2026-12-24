package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	filter := p.ReadyFilter(p.Now)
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
	var uid, fingerprint string
	if err := row.Scan(&uid, &fingerprint); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ClaimResult{}, nil
		}
		return ClaimResult{}, err
	}
	if fingerprint == "" {
		return ClaimResult{}, fmt.Errorf("missing claim fingerprint")
	}
	result := ClaimResult{ReplayFingerprint: fingerprint}
	issue, err := lookup(uid)
	if errors.Is(err, ErrNotFound) || issue.DeletedAt != nil {
		return result, nil
	}
	result.Issue = issue
	return result, err
}
