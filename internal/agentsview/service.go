package agentsview

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/transcript"
)

// ErrTotalOverflow indicates that the total cannot fit in an int64.
var ErrTotalOverflow = errors.New("usage total cannot be represented")

// ErrDisabled indicates that no usage source is enabled.
var ErrDisabled = errors.New("usage source disabled")

// Total describes the aggregate cost and completeness of a run.
type Total struct {
	State            string `json:"state" enum:"complete,partial,unknown,no_sessions"`
	CostMicrodollars *int64 `json:"cost_microdollars,omitempty"`
	Estimated        bool   `json:"estimated"`
}

// RunSession combines a recorded session with its live usage.
type RunSession struct {
	Agent     string  `json:"agent"`
	SessionID string  `json:"session_id"`
	Step      *string `json:"step,omitempty"`
	URL       string  `json:"url,omitempty"`
	SessionUsage
}

// RunUsage contains the live usage for a recorded run.
type RunUsage struct {
	RunUID string `json:"run_uid"`
	Total
	SessionsIncomplete bool         `json:"sessions_incomplete"`
	FetchedAt          time.Time    `json:"fetched_at"`
	Sessions           []RunSession `json:"sessions"`
}

func aggregate(sessions []SessionUsage, incomplete bool) (Total, error) {
	result := Total{State: "unknown"}
	var sum int64
	seen := make(map[string]bool)
	priced, partial := false, incomplete
	for _, item := range sessions {
		if item.State != "priced" {
			partial = true
			continue
		}
		priced = true
		if seen[item.CanonicalSessionID] {
			continue
		}
		seen[item.CanonicalSessionID] = true
		if item.CostMicrodollars == nil || *item.CostMicrodollars > math.MaxInt64-sum {
			return Total{}, ErrTotalOverflow
		}
		sum += *item.CostMicrodollars
		if item.CostSource == "computed" || item.CostSource == "mixed" {
			result.Estimated = true
		}
	}
	if priced {
		result.State = "complete"
		if partial {
			result.State = "partial"
		}
		result.CostMicrodollars = &sum
	}
	return result, nil
}

type generation struct{ client *Client }

func newGeneration(client *Client) *generation { return &generation{client: client} }

// Service owns a single global four-slot limit even across credential reloads.
type Service struct {
	mu         sync.RWMutex
	cfg        config.ResolvedAgentsView
	current    *generation
	slots      chan struct{}
	probeSlots chan struct{}
}

// NewService creates a usage service for the resolved configuration.
func NewService(cfg config.ResolvedAgentsView, trustPrivate bool) (*Service, error) {
	s := &Service{cfg: cfg, slots: make(chan struct{}, 4), probeSlots: make(chan struct{}, 1)}
	if cfg.Enabled() {
		client, err := NewClient(cfg, trustPrivate)
		if err != nil {
			return nil, err
		}
		s.current = newGeneration(client)
	}
	return s, nil
}

// Enabled reports whether a usage source is active.
func (s *Service) Enabled() bool { s.mu.RLock(); defer s.mu.RUnlock(); return s.current != nil }

// Reload swaps credentials only for the same targets.
// It returns false when a restart is required to change targets or enablement.
func (s *Service) Reload(cfg config.ResolvedAgentsView, trustPrivate bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sameTarget(s.cfg, cfg) {
		return false, nil
	}
	if !cfg.Enabled() {
		return true, nil
	}
	client, err := NewClient(cfg, trustPrivate)
	if err != nil {
		return false, err
	}
	s.cfg = cfg
	s.current = newGeneration(client)
	return true, nil
}

// Usage looks up and aggregates the recorded sessions for a run.
func (s *Service) Usage(ctx context.Context, uid string, summary cron.Summary) (RunUsage, error) {
	s.mu.RLock()
	gen, cfg := s.current, s.cfg
	s.mu.RUnlock()
	if gen == nil {
		return RunUsage{}, ErrDisabled
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result := RunUsage{RunUID: uid, FetchedAt: time.Now().UTC(), Sessions: []RunSession{}}
	result.SessionsIncomplete = summary.SessionsIncomplete != nil && *summary.SessionsIncomplete
	if summary.Sessions == nil || len(*summary.Sessions) == 0 {
		result.State = "no_sessions"
		if result.SessionsIncomplete {
			result.State = "unknown"
		}
		return result, nil
	}
	entries := *summary.Sessions
	result.Sessions = make([]RunSession, len(entries))
	facts := make([]SessionUsage, len(entries))
	state := gen.bounded(ctx, s.slots, func(ctx context.Context) SessionUsage { return SessionUsage{State: gen.client.versionState(ctx)} }).State
	var wg sync.WaitGroup
	for i, entry := range entries {
		wg.Add(1)
		go func(i int, entry cron.Session) {
			defer wg.Done()
			link, _ := (transcript.Transcript{Agent: entry.Agent, SessionID: entry.SessionID}).Link(cfg.BrowserURL)
			fact := SessionUsage{State: state}
			if state == "" {
				fact = gen.bounded(ctx, s.slots, func(ctx context.Context) SessionUsage {
					fact, _ := gen.client.lookup(ctx, entry.SessionID, &entry.Agent)
					return fact
				})
			}
			facts[i] = fact
			result.Sessions[i] = RunSession{Agent: entry.Agent, SessionID: entry.SessionID, Step: entry.Step, URL: link, SessionUsage: fact}
		}(i, entry)
	}
	wg.Wait()
	total, err := aggregate(facts, result.SessionsIncomplete)
	if err != nil {
		return RunUsage{}, err
	}
	result.Total = total
	return result, nil
}

func (g *generation) bounded(ctx context.Context, slots chan struct{}, call func(context.Context) SessionUsage) SessionUsage {
	failure := func() SessionUsage {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return SessionUsage{State: "budget_exhausted"}
		}
		return SessionUsage{State: "unavailable"}
	}
	if ctx.Err() != nil {
		return failure()
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return failure()
	}
	defer func() { <-slots }()
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	fact := call(lookup)
	if ctx.Err() != nil {
		return failure()
	}
	return fact
}

// Probe performs the operator's explicit on-demand diagnostic, not a startup probe.
func (s *Service) Probe(ctx context.Context) string {
	s.mu.RLock()
	gen := s.current
	s.mu.RUnlock()
	if gen == nil {
		return "off"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	select {
	case s.probeSlots <- struct{}{}:
	case <-ctx.Done():
		return "unreachable"
	}
	defer func() { <-s.probeSlots }()
	return gen.client.Probe(ctx)
}

// SameTarget compares only the configuration that cannot change on reload.
func (s *Service) SameTarget(cfg config.ResolvedAgentsView) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sameTarget(s.cfg, cfg)
}

func sameTarget(a, b config.ResolvedAgentsView) bool {
	return a.URL == b.URL && a.BrowserURL == b.BrowserURL
}
