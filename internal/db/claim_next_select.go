package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SelectReady reads growing prefixes of a stable ready queue. A live lease
// can exclude a candidate, so try each row once until one is taken.
func SelectReady(ctx context.Context, read func(int) ([]Issue, error), try func(Issue) (bool, error)) error {
	for seen, limit := 0, 1; ; seen, limit = limit, limit*2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		issues, err := read(limit)
		if err != nil {
			return err
		}
		for i := seen; i < len(issues); i++ {
			taken, err := try(issues[i])
			if err != nil || taken {
				return err
			}
		}
		if len(issues) < limit {
			return nil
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
