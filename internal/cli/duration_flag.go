package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DurationFlag is a pflag.Value for duration flags that keeps Go's
// units-required grammar but fails with guidance instead of the stock
// parser error. The common mistake — agents especially — is a bare number
// ("--timeout 1800"); bare numbers stay rejected because they are ambiguous
// (seconds? milliseconds?), but the error suggests the seconds spelling
// instead of just naming the parse failure.
type DurationFlag struct {
	D *time.Duration
}

func (f DurationFlag) String() string {
	if f.D == nil {
		return "0s"
	}
	return f.D.String()
}

// Set parses a duration, and explains the unit when s is a bare number.
func (f DurationFlag) Set(s string) error {
	trimmed := strings.TrimSpace(s)
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		if _, numErr := strconv.ParseFloat(trimmed, 64); numErr == nil {
			return fmt.Errorf("missing unit in duration %q: did you mean %q? (units: s, m, h)",
				trimmed, trimmed+"s")
		}
		return fmt.Errorf("invalid duration %q: use a Go duration such as 30s, 5m, or 1h30m", trimmed)
	}
	*f.D = d
	return nil
}

// Type names the flag's type in help.
func (f DurationFlag) Type() string { return "duration" }
