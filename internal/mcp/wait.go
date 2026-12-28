package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/wait"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	// maxWaitConcurrentPolls caps simultaneous daemon reads per wait call so
	// multi-ref waits cannot fan out into a request storm.
	maxWaitConcurrentPolls = 4
	// waitSinglePollTimeout bounds one poll attempt so stalled reads release
	// concurrency slots for other watched issues before the wait deadline.
	waitSinglePollTimeout = 5 * time.Second
)

type waitTarget struct {
	uid       string
	recipient string
	evaluator wait.Evaluator
	missing   error
	state     WaitState
}

func (h toolHandlers) wait(ctx context.Context, _ *sdkmcp.CallToolRequest, input WaitInput) (*sdkmcp.CallToolResult, WaitOutput, error) {
	if len(input.Refs) == 0 || len(input.Refs) > maximumResultLimit {
		return nil, WaitOutput{}, fmt.Errorf("refs must contain between 1 and %d issue references", maximumResultLimit)
	}
	until, status := strings.TrimSpace(input.Until), strings.TrimSpace(input.Status)
	if until == "" && status == "" {
		status = "closed"
	}
	if input.For != "" && until != "reply" {
		return nil, WaitOutput{}, errors.New("for requires until=reply")
	}
	timeout := input.TimeoutSeconds
	if timeout == 0 {
		timeout = 30
	}
	waitContext, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	h = h.withLongRunningClient()
	explicitRecipient := input.For
	if until == "reply" && explicitRecipient != "" {
		var err error
		explicitRecipient, err = notification.NormalizeRecipient(explicitRecipient)
		if err != nil {
			return nil, WaitOutput{}, err
		}
	}

	if until != "" {
		return h.waitUntil(ctx, waitContext, input, until, explicitRecipient)
	}

	return h.waitStatus(ctx, waitContext, input, status)
}

// waitStatus polls candidates with bounded concurrency while collecting their latest states.
func (h toolHandlers) waitStatus(parent, ctx context.Context, input WaitInput, status string) (*sdkmcp.CallToolResult, WaitOutput, error) {
	type result struct {
		index  int
		target waitTarget
		err    error
		epoch  uint64
	}
	type candidate struct {
		target   waitTarget
		failures int
	}
	pollCtx, cancel := context.WithCancel(ctx)
	var workers, timers sync.WaitGroup
	var epoch atomic.Uint64
	defer func() { cancel(); workers.Wait(); timers.Wait() }()
	results := make(chan result, len(input.Refs))
	readTimeout := waitReadTimeout(pollCtx, len(input.Refs))
	candidates := make([]candidate, len(input.Refs))
	ready := make(chan int, len(input.Refs))
	for i := range input.Refs {
		ready <- i
	}
	for range min(len(input.Refs), maxWaitConcurrentPolls) {
		workers.Go(func() {
			for {
				var i int
				select {
				case i = <-ready:
				case <-pollCtx.Done():
					return
				}
				generation := epoch.Load()
				c := &candidates[i]
				var err error
				c.target, err = h.pollWaitTargetBounded(pollCtx, readTimeout, input.Refs[i], c.target, "", status, "")
				if err == nil {
					c.failures = 0
				} else if !permanentWaitError(err) {
					c.failures++
				}
				if err == nil || permanentWaitError(err) || c.failures >= wait.MaxConsecutiveFailures {
					select {
					case results <- result{i, c.target, err, generation}:
					case <-pollCtx.Done():
						return
					}
					if err != nil {
						continue
					}
				}
				delay := waitPollDelay(err)
				timers.Go(func() {
					select {
					case <-pollCtx.Done():
					case <-time.After(delay):
						select {
						case ready <- i:
						case <-pollCtx.Done():
						}
					}
				})
			}
		})
	}
	targets := make([]waitTarget, len(input.Refs))
	seen := make([]bool, len(input.Refs))
	pending := len(targets)
	for {
		states := make([]WaitState, 0, len(targets))
		matches := 0
		for _, target := range targets {
			if target.state.Ref != "" {
				states = append(states, target.state)
			}
			if target.state.Matched {
				matches++
			}
		}
		if parent.Err() != nil {
			return nil, WaitOutput{}, parent.Err()
		}
		if pending == 0 && (input.Any && matches > 0 || matches == len(targets)) {
			return successResult(), WaitOutput{Reason: "matched", States: states}, nil
		}
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil, WaitOutput{}, parent.Err()
			}
			reason := "timeout"
			if input.Any && matches > 0 {
				reason = "matched"
			}
			return successResult(), WaitOutput{Reason: reason, States: states}, nil
		case res := <-results:
			if res.err != nil {
				if ctx.Err() != nil {
					continue
				}
				return nil, WaitOutput{}, res.err
			}
			if !input.Any && !res.target.state.Matched {
				epoch.Add(1)
				clear(seen)
				pending = len(targets)
			}
			// A read started before the last nonmatch cannot complete this snapshot.
			if (input.Any || res.epoch == epoch.Load()) && !seen[res.index] {
				seen[res.index] = true
				pending--
			}
			targets[res.index] = res.target
		}
	}

}

// waitUntil polls candidates with bounded concurrency so stalled reads cannot starve others.
func (h toolHandlers) waitUntil(parent, ctx context.Context, input WaitInput, until, recipient string) (*sdkmcp.CallToolResult, WaitOutput, error) {
	type result struct {
		index  int
		target waitTarget
		err    error
	}
	type candidate struct {
		target   waitTarget
		failures int
	}
	pollCtx, cancel := context.WithCancel(ctx)
	var workers, timers sync.WaitGroup
	defer func() { cancel(); workers.Wait(); timers.Wait() }()
	results := make(chan result, len(input.Refs))
	readTimeout := waitReadTimeout(pollCtx, len(input.Refs))
	candidates := make([]candidate, len(input.Refs))
	ready := make(chan int, len(input.Refs))
	for i := range input.Refs {
		ready <- i
	}
	for range min(len(input.Refs), maxWaitConcurrentPolls) {
		workers.Go(func() {
			for {
				var i int
				select {
				case i = <-ready:
				case <-pollCtx.Done():
					return
				}
				c := &candidates[i]
				var err error
				c.target, err = h.pollWaitTargetBounded(pollCtx, readTimeout, input.Refs[i], c.target, until, "", recipient)
				if err == nil {
					c.failures = 0
				} else if !permanentWaitError(err) {
					c.failures++
				}
				if err == nil || permanentWaitError(err) || c.failures >= wait.MaxConsecutiveFailures {
					select {
					case results <- result{i, c.target, err}:
					case <-pollCtx.Done():
						return
					}
					if err != nil || c.target.state.Matched {
						continue
					}
				}
				delay := waitPollDelay(err)
				timers.Go(func() {
					select {
					case <-pollCtx.Done():
					case <-time.After(delay):
						select {
						case ready <- i:
						case <-pollCtx.Done():
						}
					}
				})
			}
		})
	}
	targets := make([]waitTarget, len(input.Refs))
	remaining := len(targets)
	var firstErr error
	var inputErr error
	states := func() []WaitState {
		out := make([]WaitState, 0, len(targets))
		for _, target := range targets {
			if target.missing == nil && target.state.Ref != "" {
				out = append(out, target.state)
			}
		}
		return out
	}
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil, WaitOutput{}, parent.Err()
			}
			if inputErr != nil {
				return nil, WaitOutput{}, inputErr
			}
			return successResult(), WaitOutput{Reason: "timeout", States: states()}, nil
		case res := <-results:
			if parent.Err() != nil {
				return nil, WaitOutput{}, parent.Err()
			}
			if res.err != nil && ctx.Err() != nil {
				if inputErr != nil {
					return nil, WaitOutput{}, inputErr
				}
				return successResult(), WaitOutput{Reason: "timeout", States: states()}, nil
			}
			if res.err != nil {
				if !input.Any {
					return nil, WaitOutput{}, res.err
				}
				res.target.missing = res.err
				if res.target.uid == "" && permanentWaitError(res.err) && inputErr == nil {
					inputErr = res.err
				}
				if firstErr == nil {
					firstErr = res.err
				}
				remaining--
			} else if res.target.state.Matched {
				remaining--
			}
			targets[res.index] = res.target
			if res.target.state.Matched && input.Any {
				return successResult(), WaitOutput{Reason: "matched", States: states()}, nil
			}
			if remaining == 0 {
				if input.Any {
					return nil, WaitOutput{}, firstErr
				}
				return successResult(), WaitOutput{Reason: "matched", States: states()}, nil
			}
		}
	}
}

func waitPollDelay(err error) time.Duration {
	if err != nil {
		return wait.DefaultPollInterval
	}
	return 250 * time.Millisecond
}

func permanentWaitError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	status := kataclient.StatusCode(err)
	if status != 0 {
		return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
	}
	_, network := errors.AsType[net.Error](err)
	return !network
}

func waitReadTimeout(ctx context.Context, totalRefs int) time.Duration {
	if totalRefs <= maxWaitConcurrentPolls {
		return waitSinglePollTimeout
	}
	batches := (totalRefs + maxWaitConcurrentPolls - 1) / maxWaitConcurrentPolls
	timeout := waitSinglePollTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			// Reserve one extra wave so even after (batches-1) stalled waves,
			// the final wave still gets a full read budget before the deadline.
			perWave := remaining / time.Duration(batches+1)
			if perWave < timeout {
				timeout = max(time.Millisecond, perWave)
			}
		}
	}
	return timeout
}

func (h toolHandlers) pollWaitTargetBounded(ctx context.Context, readTimeout time.Duration, raw string, target waitTarget, until, status, explicitRecipient string) (waitTarget, error) {
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	return h.pollWaitTarget(readCtx, raw, target, until, status, explicitRecipient)
}

func (h toolHandlers) pollWaitTarget(ctx context.Context, raw string, target waitTarget, until, status, explicitRecipient string) (waitTarget, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, raw, false)
	if err != nil {
		return target, err
	}
	includeDeleted := until == ""
	shown, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
		Query:      &generated.ShowIssueQuery{IncludeDeleted: &includeDeleted},
	})
	if err != nil {
		return target, err
	}
	project, err = h.currentIssueProject(ctx, project, issueFromShow(shown.Issue))
	if err != nil {
		return target, err
	}
	if target.uid != "" && target.uid != shown.Issue.UID {
		return target, errors.New("issue identity changed while waiting")
	}
	target.uid = shown.Issue.UID
	state := WaitState{Ref: project.Name + "#" + shown.Issue.ShortID, Status: shown.Issue.Status}
	if shown.Issue.DeletedAt != nil {
		state.Status = "deleted"
	}
	if until == "" {
		state.Matched = state.Status == status
	} else {
		attention, _ := shown.Issue.Metadata["work.attention"].(string)
		var reply, answer []byte
		var key string
		if until == "reply" && shown.Issue.Status != "closed" {
			recipient := explicitRecipient
			if recipient == "" {
				recipient = target.recipient
			}
			if recipient == "" {
				requestedActor := h.options.Actor
				resolved, err := h.options.Client.GetProjectNotificationActor(ctx, &generated.GetProjectNotificationActorRequestOptions{
					PathParams: &generated.GetProjectNotificationActorPath{ProjectID: project.ID},
					Query:      &generated.GetProjectNotificationActorQuery{RequestedActor: &requestedActor},
				})
				if err != nil {
					if h.notificationRouteUnsupported(ctx, err) {
						return target, errors.New("daemon does not support project notification actor lookup; use an explicit for recipient with until=reply")
					}
					return target, err
				}
				recipient, err = notification.NormalizeRecipient(notification.Address(strings.TrimSpace(resolved.EffectiveActor), strings.TrimSpace(h.options.Teammate)))
				if err != nil {
					return target, err
				}
			}
			target.recipient = recipient
			key = notification.MetadataKey(recipient)
			answer, err = json.Marshal(shown.Issue.Metadata[notification.AnswerKey(key)])
			if err != nil {
				return target, err
			}
			reply, err = json.Marshal(shown.Issue.Metadata[key])
			if err != nil {
				return target, err
			}
		}
		var change *wait.Change
		state.Matched, state.Reason, change = target.evaluator.Eval(until, shown.Issue.Status, attention, key, reply, answer)
		if change != nil {
			state.Change = *change
		}
		if state.Reason == "attention" {
			state.Attention = attention
			state.AttentionMsg, _ = shown.Issue.Metadata["work.attention_msg"].(string)
		}
	}
	target.state = state
	return target, nil
}

func (h toolHandlers) notificationRouteUnsupported(ctx context.Context, err error) bool {
	status := kataclient.StatusCode(err)
	if status == http.StatusNotFound {
		_, structured := errors.AsType[generated.ErrorEnvelope](err)
		return !structured
	}
	if status == http.StatusForbidden {
		if envelope, ok := errors.AsType[generated.ErrorEnvelope](err); ok && envelope.ErrorData.Code == "scoped_operation_forbidden" {
			supported, verErr := h.daemonSupportsAPIVersion(ctx, "0.90.0")
			return verErr == nil && !supported
		}
	}
	return false
}
