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
		flight := p.refresh
		if flight == nil {
			flight = &daemonRefresh{done: make(chan struct{})}
			p.refresh = flight
			// Other requests may still need this refresh after the first
			// caller leaves. fetch bounds the helper's lifetime independently.
			go p.refreshLease(context.WithoutCancel(ctx), flight)
		}
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			// Recheck the lease in case a 401 already retired it.
		}
	}
}

func (p *daemonProvider) refreshLease(ctx context.Context, flight *daemonRefresh) {
	lease, err := p.fetch(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = lease
	p.refresh = nil
	flight.err = err
	close(flight.done)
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
		ttl := lease.expiresAt.Sub(now)
		if ttl <= 0 {
			return nil, errors.New("daemon credential_provider: expired token")
		}
		// Leave time for the request to reach the daemon on either clock.
		early := min(30*time.Second, ttl/10)
		lease.expiresAt = lease.expiresAt.Add(-early)
		lease.deadline = now.Add(ttl - early)
	}
	return lease, nil
}

func runDaemonProvider(parent context.Context, args []string, endpoint string) ([]byte, error) {
	input, err := json.Marshal(struct {
		Version  int    `json:"version"`
		Endpoint string `json:"endpoint"`
	}{Version: 1, Endpoint: endpoint})
	if err != nil {
		return nil, errors.New("cannot encode credential_provider request")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := consolewindow.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	out := providerOutput{cancel: cancel}
	cmd.Stdout = &out
	// Stderr uses the null device. Never include helper output,
	// arguments or OS command errors (which can contain them) in diagnostics.
	err = processtree.Run(ctx, cmd, processtree.Options{})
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
