package reminderssync

import (
	"context"
)

// AuthorizeAndLists requests Reminders permission and then discovers the
// available lists. Authorization returns no payload; list discovery is kept as
// a separate call so callers never have to invent a native list identity.
func (c *Client) AuthorizeAndLists(ctx context.Context) ([]List, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.call == nil {
		return nil, blocked("Reminders native client is unavailable")
	}
	if raw, err := c.invoke(ctx, "authorize", "", "", "", "", false); err != nil {
		return nil, err
	} else if len(raw) != 0 {
		return nil, malformedNativeError("authorize", "Reminders authorization returned an unexpected result")
	}
	return (&clientSession{client: c}).Lists(ctx)
}
