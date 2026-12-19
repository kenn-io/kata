package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"time"

	"go.kenn.io/kata/pkg/client/generated"
)

// Inbox is the current readable inbox. Oversized contains identifiers only.
type Inbox struct {
	Recipient string
	Requests  []generated.InboxRequest
	Oversized []string
}

// WatchInboxOptions selects the exact recipient and optional project.
type WatchInboxOptions struct {
	For       string
	ProjectID *int64
}

// WatchInbox connects before reading and yields the current inbox when a reread
// differs. If oversized candidates are present, every reread is yielded because
// their contents cannot be compared. Frames coalesce, so intermediate states can
// be missed. A federated
// change stored before materialization can be missed until another frame or a
// reconnect. Oversized requests appear only as identifiers. Break or cancel to
// stop; stream and read errors are yielded as the final error. Repeated resets
// at the same position reconnect after a cancellable delay.
func (c *Client) WatchInbox(ctx context.Context, opts WatchInboxOptions) iter.Seq2[Inbox, error] {
	return func(yield func(Inbox, error) bool) {
		var previous Inbox
		havePrevious := false
		var cursor int64
		var lastReset *int64
		var resetDelay time.Duration
		for {
			reconnect := func() bool {
				streamCtx, cancel := context.WithCancel(ctx)
				resp, err := c.openEvents(streamCtx, EventsOptions{ProjectID: opts.ProjectID, LastEventID: cursor})
				if err != nil {
					cancel()
					yield(Inbox{}, err)
					return false
				}
				wake := make(chan struct{}, 1)
				done := make(chan struct{})
				var terminalErr error
				var reset *ResetRequired
				go func() {
					defer close(done)
					reader := frameReader{br: bufio.NewReader(resp.Body)}
					for {
						ev, err := reader.next()
						if err != nil {
							terminalErr = err
							return
						}
						if ev.Reset != nil {
							reset = ev.Reset
							return
						}
						select {
						case wake <- struct{}{}:
						default:
						}
					}
				}()
				defer func() { cancel(); _ = resp.Body.Close(); <-done }()
				read := func() bool {
					current, err := c.readInbox(ctx, opts)
					if err != nil {
						yield(Inbox{}, err)
						return false
					}
					if !havePrevious || len(current.Oversized) > 0 || !reflect.DeepEqual(previous, current) {
						previous, havePrevious = current, true
						previous.Requests = slices.Clone(current.Requests)
						for i := range previous.Requests {
							r := &previous.Requests[i]
							if r.Broadcast != nil {
								r.Broadcast = new(*r.Broadcast)
							}
							if r.Kind != nil {
								r.Kind = new(*r.Kind)
							}
							if r.Re != nil {
								r.Re = new(*r.Re)
							}
							if r.Teammate != nil {
								r.Teammate = new(*r.Teammate)
							}
							if r.WebURL != nil {
								r.WebURL = new(*r.WebURL)
							}
						}
						previous.Oversized = slices.Clone(current.Oversized)
						if !yield(current, nil) {
							return false
						}
					}
					return true
				}
				if !read() {
					return false
				}
				for {
					select {
					case <-ctx.Done():
						yield(Inbox{}, ctx.Err())
						return false
					case <-wake:
						if !read() {
							return false
						}
					case <-done:
						if ctx.Err() != nil {
							yield(Inbox{}, ctx.Err())
							return false
						}
						if reset == nil {
							select {
							case <-wake:
								if !read() {
									return false
								}
							default:
							}
							yield(Inbox{}, terminalErr)
							return false
						}
						if lastReset != nil && *lastReset == reset.ResetAfterID {
							resetDelay = time.Second
						} else {
							resetDelay = 0
						}
						cursor = reset.ResetAfterID
						lastReset = &cursor
						return true
					}
				}
			}()
			if !reconnect {
				return
			}
			if resetDelay > 0 {
				timer := time.NewTimer(resetDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					yield(Inbox{}, ctx.Err())
					return
				case <-timer.C:
				}
			}
		}
	}
}

func (c *Client) readInbox(ctx context.Context, opts WatchInboxOptions) (Inbox, error) {
	result := Inbox{Requests: []generated.InboxRequest{}}
	limit := int64(100)
	query := &generated.ListInboxQuery{For: opts.For, ProjectID: opts.ProjectID, Limit: &limit}
	for {
		page, err := c.ListInbox(ctx, &generated.ListInboxRequestOptions{Query: query})
		if err != nil {
			var tooLarge *ResponseTooLargeError
			if errors.As(err, &tooLarge) && tooLarge.StatusCode >= 200 && tooLarge.StatusCode < 300 && limit > 1 {
				limit = max(1, limit/2)
				continue
			}
			return Inbox{}, err
		}
		result.Recipient = page.Recipient
		result.Requests = append(result.Requests, page.Requests...)
		result.Oversized = append(result.Oversized, page.Oversized...)
		hasCursor := page.NextCursor != nil && *page.NextCursor != ""
		if page.Complete && !page.Truncated && !hasCursor {
			return result, nil
		}
		if page.Complete || !page.Truncated || !hasCursor || (query.Cursor != nil && *query.Cursor == *page.NextCursor) {
			return Inbox{}, fmt.Errorf("inconsistent inbox pagination; check daemon compatibility")
		}
		query.Cursor = page.NextCursor
	}
}
