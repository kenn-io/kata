package cron

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// RuntimeBeatLimit bounds the heartbeat request, independently of run evidence.
const RuntimeBeatLimit = 8 * 1024

// RuntimeBeat is self-reported evidence, never activation or execution authority.
type RuntimeBeat struct {
	Label           string `json:"label"`
	Adapter         string `json:"adapter"`
	AdapterVersion  string `json:"adapter_version,omitempty"`
	IntervalSeconds int    `json:"interval_seconds,omitempty" default:"60" minimum:"10" maximum:"3600"`
	State           string `json:"state,omitempty" default:"active" enum:"active,stopping"`
}

// Runtime adds server-owned attribution and observation times to a beat.
type Runtime struct {
	RuntimeBeat
	UID         string    `json:"runtime_uid"`
	Actor       string    `json:"actor"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Status      string    `json:"status" enum:"live,expired"`
}

// RuntimeWarning describes observed evidence rather than scheduler eligibility.
type RuntimeWarning struct {
	Code    string `json:"code"`
	Adapter string `json:"adapter,omitempty"`
	Message string `json:"message"`
}

// RuntimeInventory describes only the advertisements retained by this daemon.
type RuntimeInventory struct {
	DaemonStartedAt time.Time        `json:"daemon_started_at"`
	Runtimes        []Runtime        `json:"runtimes"`
	Warnings        []RuntimeWarning `json:"warnings"`
}

var runtimeToken = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// NormalizeRuntimeBeat validates a runtime heartbeat and applies defaults.
func NormalizeRuntimeBeat(b RuntimeBeat) (RuntimeBeat, error) {
	invalid := func(field string) (RuntimeBeat, error) {
		return RuntimeBeat{}, fmt.Errorf("%w: invalid runtime %s", ErrInvalid, field)
	}
	if len(b.Label) > 256 || strings.TrimSpace(b.Label) == "" || !utf8.ValidString(b.Label) {
		return invalid("label")
	}
	if !runtimeToken.MatchString(b.Adapter) {
		return invalid("adapter")
	}
	if len(b.AdapterVersion) > 64 {
		return invalid("adapter_version")
	}
	for _, c := range []byte(b.AdapterVersion) {
		if c < 32 || c > 126 {
			return invalid("adapter_version")
		}
	}
	if b.IntervalSeconds == 0 {
		b.IntervalSeconds = 60
	}
	if b.IntervalSeconds < 10 || b.IntervalSeconds > 3600 {
		return invalid("interval_seconds")
	}
	if b.State == "" {
		b.State = "active"
	}
	if b.State != "active" && b.State != "stopping" {
		return invalid("state")
	}
	return b, nil
}

// RuntimeStatus uses a half-open liveness interval; a stopping beat expires immediately.
func RuntimeStatus(r Runtime, now time.Time) string {
	if r.State == "stopping" || !now.Before(r.ExpiresAt) {
		return "expired"
	}
	return "live"
}

// EvaluateRuntimes returns deterministic observations and adapter version warnings.
func EvaluateRuntimes(entries []Runtime, now, startedAt time.Time) RuntimeInventory {
	out := RuntimeInventory{DaemonStartedAt: startedAt, Runtimes: make([]Runtime, 0, len(entries)), Warnings: []RuntimeWarning{}}
	versions := map[string][]string{}
	for _, r := range entries {
		r.Status = RuntimeStatus(r, now)
		out.Runtimes = append(out.Runtimes, r)
		if r.Status == "live" && r.AdapterVersion != "" {
			versions[r.Adapter] = append(versions[r.Adapter], r.AdapterVersion)
		}
	}
	slices.SortFunc(out.Runtimes, func(a, b Runtime) int {
		if n := cmp.Compare(a.Label, b.Label); n != 0 {
			return n
		}
		return cmp.Compare(a.UID, b.UID)
	})
	for adapter, values := range versions {
		slices.Sort(values)
		values = slices.Compact(values)
		if len(values) > 1 {
			out.Warnings = append(out.Warnings, RuntimeWarning{
				Code:    "adapter_version_skew",
				Adapter: adapter,
				Message: fmt.Sprintf("adapter %s advertises versions %s", adapter, strings.Join(values, ", ")),
			})
		}
	}
	slices.SortFunc(out.Warnings, func(a, b RuntimeWarning) int {
		if n := cmp.Compare(a.Code, b.Code); n != 0 {
			return n
		}
		return cmp.Compare(a.Adapter, b.Adapter)
	})
	return out
}
