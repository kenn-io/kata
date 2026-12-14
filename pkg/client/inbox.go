package client

import (
	"bufio"
	"context"
	"fmt"
	"iter"
	"reflect"
	"slices"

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
// differs. Frames coalesce, so intermediate states can be missed. A federated
// change stored before materialization can be missed until another frame or a
// reconnect. Oversized requests appear only as identifiers. Break or cancel to
// stop; stream and read errors are yielded as the final error.
func (c *Client) WatchInbox(ctx context.Context, opts WatchInboxOptions) iter.Seq2[Inbox, error] {
	return func(yield func(Inbox, error) bool) {
		var previous Inbox
		havePrevious := false
		var cursor int64
		var lastReset *int64
		for {
			streamCtx, cancel := context.WithCancel(ctx)
			resp, err := c.openEvents(streamCtx, EventsOptions{ProjectID: opts.ProjectID, LastEventID: cursor})
			if err != nil {
				cancel()
				yield(Inbox{}, err)
				return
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
			stop := func() { cancel(); _ = resp.Body.Close(); <-done }
			read := func() bool {
				current, err := c.readInbox(ctx, opts)
				if err != nil {
					yield(Inbox{}, err)
					return false
				}
				if !havePrevious || !reflect.DeepEqual(previous, current) {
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
				stop()
				return
			}
			reconnect := false
			for !reconnect {
				select {
				case <-ctx.Done():
					stop()
					yield(Inbox{}, ctx.Err())
					return
				case <-wake:
					if !read() {
						stop()
						return
					}
				case <-done:
					stop()
					if ctx.Err() != nil {
						yield(Inbox{}, ctx.Err())
						return
					}
					if reset == nil {
						yield(Inbox{}, terminalErr)
						return
					}
					if lastReset != nil && *lastReset == reset.ResetAfterID {
						yield(Inbox{}, fmt.Errorf("inbox stream repeatedly reset to %d", reset.ResetAfterID))
						return
					}
					cursor = reset.ResetAfterID
					lastReset = &cursor
					reconnect = true
				}
			}
		}
	}
}

func (c *Client) readInbox(ctx context.Context, opts WatchInboxOptions) (Inbox, error) {
	result := Inbox{Requests: []generated.InboxRequest{}}
	seen := make(map[string]bool)
	limit := int64(100)
	query := &generated.ListInboxQuery{For: opts.For, ProjectID: opts.ProjectID, Limit: &limit}
	for {
		page, err := c.ListInbox(ctx, &generated.ListInboxRequestOptions{Query: query})
		if err != nil {
			return Inbox{}, err
		}
		result.Recipient = page.Recipient
		for _, request := range page.Requests {
			if !seen[request.IssueUID] {
				result.Requests = append(result.Requests, request)
				seen[request.IssueUID] = true
			}
		}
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
