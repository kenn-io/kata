package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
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

// ReadNextClaim compares the recorded expiry with the current assignment.
func ReadNextClaim(row *sql.Row, lookup func(string) (Issue, error)) (ClaimResult, error) {
	var uid, payload string
	if err := row.Scan(&uid, &payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ClaimResult{}, nil
		}
		return ClaimResult{}, err
	}
	var recorded struct {
		Fingerprint string    `json:"idempotency_fingerprint"`
		Expiry      time.Time `json:"assignment_expires_on"`
	}
	if err := json.Unmarshal([]byte(payload), &recorded); err != nil {
		return ClaimResult{}, err
	}
	if recorded.Fingerprint == "" {
		return ClaimResult{}, fmt.Errorf("missing claim fingerprint")
	}
	result := ClaimResult{ReplayFingerprint: recorded.Fingerprint}
	issue, err := lookup(uid)
	if errors.Is(err, ErrNotFound) || issue.DeletedAt != nil {
		return result, nil
	}
	result.Issue = issue
	result.AssignmentCurrent = issue.AssignmentExpiresOn != nil && issue.AssignmentExpiresOn.Equal(recorded.Expiry)
	return result, err
}
