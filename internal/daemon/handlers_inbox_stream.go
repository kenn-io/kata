package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// readInboxSnapshot exhausts the same authorized candidate pages as the HTTP
// route, retaining full visible values internally even for oversized rows.
func readInboxSnapshot(ctx context.Context, cfg ServerConfig, recipient string, projectID int64) ([]inboxSnapshotRow, error) {
	result := []inboxSnapshotRow{}
	cursor := ""
	seen := map[string]bool{}
	for {
		page, rows, err := readInboxPage(ctx, cfg, &api.ListInboxRequest{For: recipient, ProjectID: projectID, Limit: 100, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		result = append(result, rows...)
		next := page.Body.NextCursor
		if page.Body.Complete && !page.Body.Truncated && next == "" {
			return result, nil
		}
		if page.Body.Complete || !page.Body.Truncated || next == "" || seen[next] {
			return nil, fmt.Errorf("inconsistent inbox pagination")
		}
		seen[next] = true
		cursor = next
	}
}

func runInboxStream(hctx huma.Context, cfg ServerConfig, recipient string, projectID int64) {
	w, ok := hctx.BodyWriter().(http.ResponseWriter)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	base := hctx.Context()
	// Subscribe before every baseline, including after overflow, so a write
	// concurrent with a read is always followed by another comparison.
	sub := cfg.Broadcaster.Subscribe(SubFilter{Inbox: true})
	defer func() { sub.Unsub() }()
	read := func() ([]inboxSnapshotRow, context.Context, error) {
		ctx, err := revalidateEventStreamAuthority(base, cfg.DB)
		if err != nil {
			return nil, nil, err
		}
		ctx = db.WithIssueScopeTargets(db.WithExposedIssues(ctx))
		if hostAccessGoverns(ctx) {
			ctx, err = authorizeAdditionalHostOperation(ctx, "listInbox")
			if err != nil {
				return nil, nil, err
			}
		}
		rows, err := readInboxSnapshot(ctx, cfg, recipient, projectID)
		return rows, ctx, err
	}
	validate := func(ctx context.Context) error {
		if _, err := revalidateEventStreamFrameAuthority(ctx, cfg.DB); err != nil {
			return err
		}
		if hostAccessGoverns(ctx) {
			if _, err := authorizeAdditionalHostOperation(ctx, "listInbox"); err != nil {
				return err
			}
		}
		if scope := issueScopeFromContext(ctx); scope != nil {
			if err := validateScopedResponse(ctx, cfg.DB, *scope); err != nil {
				return err
			}
		}
		if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
			return decision.revalidateRelease(ctx)
		}
		return nil
	}
	previous, readCtx, err := read()
	if err != nil {
		return
	}
	if err = validate(readCtx); err != nil {
		return
	}
	hctx.SetHeader("Content-Type", "text/event-stream")
	hctx.SetHeader("Cache-Control", "private, no-cache")
	hctx.SetHeader("Connection", "keep-alive")
	if !writeSSEFrame(w, flusher, []byte(": connected\n\n")) {
		return
	}
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-base.Done():
			return
		case <-ticker.C:
			if err := validate(readCtx); err != nil {
				return
			}
			if !writeSSEFrame(w, flusher, []byte(": keepalive\n\n")) {
				return
			}
		case msg, open := <-sub.Ch:
			dirty := !open || inboxWakeMayMatter(base, msg, projectID, recipient)
			if !open {
				sub.Unsub()
				sub = cfg.Broadcaster.Subscribe(SubFilter{Inbox: true})
			}
			// Collapse a burst into one read; a closed channel is replaced before
			// reading so updates during the rebuild cannot fall into a gap.
		draining:
			for open {
				select {
				case next, more := <-sub.Ch:
					if !more {
						sub.Unsub()
						sub = cfg.Broadcaster.Subscribe(SubFilter{Inbox: true})
						dirty = true
						break draining
					}
					dirty = dirty || inboxWakeMayMatter(base, next, projectID, recipient)
				default:
					break draining
				}
			}
			if !dirty {
				continue
			}
			current, nextCtx, err := read()
			if err != nil {
				return
			}
			readCtx = nextCtx
			if slices.Equal(previous, current) {
				continue
			}
			if err := validate(readCtx); err != nil {
				return
			}
			if !writeSSEFrame(w, flusher, []byte("event: inbox.changed\ndata: {}\n\n")) {
				return
			}
			previous = current
		}
	}
}

// An unrestricted single-project inbox cannot depend on ordinary activity in
// another project. Moves and resets remain conservative; scoped readers may
// depend on references and ancestors outside the selected project.
func inboxWakeMayMatter(ctx context.Context, msg StreamMsg, projectID int64, recipient string) bool {
	if notificationReadRestricted(ctx) || msg.Kind != StreamKindEvent || msg.Event == nil {
		return true
	}
	if projectID != 0 && msg.ProjectID != projectID && msg.Event.Type != "issue.moved" {
		return false
	}
	if msg.Event.Type == "issue.metadata_updated" {
		var payload struct {
			Diff map[string]jsontext.Value `json:"diff"`
		}
		if json.Unmarshal([]byte(msg.Event.Payload), &payload) == nil && payload.Diff != nil {
			_, present := payload.Diff[notification.MetadataKey(recipient)]
			return present
		}
	}
	return true
}
