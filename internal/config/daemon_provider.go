package config

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/processtree"
)

// A provider belongs to one selected catalog entry. Its API and streaming
// clients share leases, including the result of a concurrent refresh.
type daemonProvider struct {
	run     func(context.Context) ([]byte, error)
	mu      sync.Mutex
	current *daemonLease
	refresh *daemonRefresh
}

type daemonRefresh struct {
	done chan struct{}
	err  error
}

type daemonLease struct {
	token               string
	expiresAt, deadline time.Time
}

func (l *daemonLease) valid(now time.Time) bool {
	// The parsed RFC3339 date has no monotonic component. Comparing both
	// clocks accounts for suspend and for a wall clock that moved backwards.
	return l != nil && (l.expiresAt.IsZero() || now.Before(l.expiresAt) && now.Before(l.deadline))
}

func (p *daemonProvider) acquire(ctx context.Context) (*daemonLease, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if lease := p.current; lease.valid(time.Now()) {
			p.mu.Unlock()
			return lease, nil
		}
		if flight := p.refresh; flight != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-flight.done:
				if flight.err != nil {
					return nil, flight.err
				}
				continue // A 401 may already have retired the new lease.
			}
		}
		flight := &daemonRefresh{done: make(chan struct{})}
		p.refresh = flight
		p.mu.Unlock()

		lease, err := p.fetch(ctx)
		p.mu.Lock()
		p.current = lease
		p.refresh = nil
		flight.err = err
		close(flight.done)
		p.mu.Unlock()
		return lease, err
	}
}

func (p *daemonProvider) invalidate(lease *daemonLease) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == lease {
		p.current = nil
	}
}

func (p *daemonProvider) fetch(parent context.Context) (*daemonLease, error) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	data, err := p.run(ctx)
	if err != nil {
		return nil, fmt.Errorf("daemon credential_provider: %w", err)
	}
	var response struct {
		Version   int            `json:"version"`
		Token     string         `json:"token"`
		ExpiresAt jsontext.Value `json:"expires_at"`
	}
	if json.Unmarshal(data, &response, json.RejectUnknownMembers(true)) != nil || response.Version != 1 ||
		response.Token == "" || strings.ContainsFunc(response.Token, func(r rune) bool { return r < '!' || r > '~' }) {
		return nil, errors.New("daemon credential_provider: invalid version 1 token response")
	}
	lease := &daemonLease{token: response.Token}
	if len(response.ExpiresAt) > 0 {
		if json.Unmarshal(response.ExpiresAt, &lease.expiresAt) != nil {
			return nil, errors.New("daemon credential_provider: invalid expires_at")
		}
		now := time.Now()
		if !lease.expiresAt.After(now) {
			return nil, errors.New("daemon credential_provider: expired token")
		}
		lease.deadline = now.Add(lease.expiresAt.Sub(now))
	}
	return lease, nil
}

func runDaemonProvider(parent context.Context, args []string) ([]byte, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := consolewindow.CommandContext(ctx, args[0], args[1:]...)
	out := providerOutput{cancel: cancel}
	cmd.Stdout = &out
	// Stdin and stderr use the null device. Never include helper output,
	// arguments or OS command errors (which can contain them) in diagnostics.
	err := processtree.Run(ctx, cmd, processtree.Options{})
	if out.overflow {
		return nil, errors.New("stdout exceeds 16 KiB")
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	if err != nil {
		return nil, errors.New("command failed")
	}
	return out.buf.Bytes(), nil
}

type providerOutput struct {
	buf      bytes.Buffer
	cancel   context.CancelFunc
	overflow bool
}

func (o *providerOutput) Write(data []byte) (int, error) {
	if len(data) > 16*1024-o.buf.Len() {
		o.overflow = true
		o.cancel()
		return 0, errors.New("credential_provider output too large")
	}
	return o.buf.Write(data)
}
