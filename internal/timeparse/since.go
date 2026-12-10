// Package timeparse parses relative or absolute time specifications.
package timeparse

import (
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"go.kenn.io/kata/internal/lazyre"
)

var dayQuantity = lazyre.New(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)$`)

// Since resolves a duration relative to anchor, or parses an RFC3339 instant.
func Since(s string, anchor time.Time) (time.Time, error) {
	t, _, err := parseSince(s, anchor)
	return t, err
}

func parseSince(s string, anchor time.Time) (time.Time, bool, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true, nil
	}
	d, err := Duration(s)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid time spec %q: must be a duration (24h, 7d) or RFC3339 timestamp", s)
	}
	return anchor.Add(-d).UTC(), false, nil
}

// Duration parses a Go duration that may also use a day suffix, such as 7d
// or 1.5d.
func Duration(s string) (time.Duration, error) {
	invalid := func() (time.Duration, error) {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	var d time.Duration
	if before, ok := strings.CutSuffix(s, "d"); ok {
		if !dayQuantity.MatchString(before) {
			return invalid()
		}
		quantity, ok := new(big.Rat).SetString(before)
		if !ok {
			return invalid()
		}
		// Scale before truncating so fractional days retain nanosecond precision.
		quantity.Mul(quantity, big.NewRat(int64(24*time.Hour), 1))
		nanoseconds := new(big.Int).Quo(quantity.Num(), quantity.Denom())
		if !nanoseconds.IsInt64() {
			return invalid()
		}
		d = time.Duration(nanoseconds.Int64())
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return invalid()
		}
	}
	if d == time.Duration(math.MinInt64) {
		return invalid()
	}
	return d, nil
}

// Window resolves a relative start against its end, using one sampled instant
// for both bounds when no end was supplied. Absolute starts retain the
// daemon's default end behavior.
func Window(since, until string, now time.Time) (string, string, error) {
	if since == "" {
		return since, until, nil
	}
	anchor := now
	if until != "" {
		var err error
		anchor, err = time.Parse(time.RFC3339, until)
		if err != nil {
			return "", "", fmt.Errorf("invalid until")
		}
	}
	instant, absolute, err := parseSince(since, anchor)
	if err != nil {
		return "", "", err
	}
	if !absolute && until == "" {
		until = anchor.UTC().Format(time.RFC3339Nano)
	}
	return instant.Format(time.RFC3339Nano), until, nil
}
