package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	clientinternal "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

type inboxSnapshot struct {
	public     string
	private    [sha256.Size]byte
	projection *inboxProjection
	restricted bool
}

// readInboxSnapshot hashes only authorized output and retains no request bodies.
func readInboxSnapshot(ctx context.Context, cfg ServerConfig, recipient string, projectID int64) (inboxSnapshot, error) {
	var public clientinternal.InboxSnapshotAccumulator
	private := newInboxProjection()
	cursor := ""
	seen := map[string]bool{}
	for {
		page, err := readInboxPage(ctx, cfg, &api.ListInboxRequest{For: recipient, ProjectID: projectID, Limit: 100, Cursor: cursor}, private)
		if err != nil {
			return inboxSnapshot{}, err
		}
		for _, row := range page.Body.Requests {
			public.AddRequest(snapshotRequest(row))
		}
		for _, id := range page.Body.Oversized {
			public.AddOversized(id)
		}
		next := page.Body.NextCursor
		if page.Body.Complete && !page.Body.Truncated && next == "" {
			result := inboxSnapshot{public: public.Sum(), projection: private, restricted: notificationReadRestricted(ctx)}
			copy(result.private[:], private.Sum(nil))
			return result, nil
		}
		if page.Body.Complete || !page.Body.Truncated || next == "" || seen[next] {
			return inboxSnapshot{}, fmt.Errorf("inconsistent inbox pagination")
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
	read := func() (inboxSnapshot, context.Context, error) {
		ctx, err := revalidateEventStreamAuthority(base, cfg.DB)
		if err != nil {
			return inboxSnapshot{}, nil, err
		}
		ctx = db.WithIssueScopeTargets(db.WithExposedIssues(ctx))
		if hostAccessGoverns(ctx) {
			ctx, err = authorizeAdditionalHostOperation(ctx, "listInbox")
			if err != nil {
				return inboxSnapshot{}, nil, err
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
		writeInboxBaselineError(w, err)
		return
	}
	if err := validate(readCtx); err != nil {
		writeInboxBaselineError(w, err)
		return
	}
	hctx.SetHeader("Content-Type", "text/event-stream")
	hctx.SetHeader("Cache-Control", "private, no-cache")
	hctx.SetHeader("Connection", "keep-alive")
	if !writeSSEFrame(w, flusher, []byte(fmt.Sprintf("event: inbox.ready\ndata: {\"snapshot\":\"%s\"}\n\n", previous.public))) {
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
			dirty := !open || inboxWakeMayMatter(previous, msg, projectID, recipient)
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
					dirty = dirty || inboxWakeMayMatter(previous, next, projectID, recipient)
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
			readCtx = nextCtx //nolint:fatcontext // Freshly revalidated context replaces the previous snapshot authority.
			if inboxUnchanged(&previous, current) {
				continue
			}
			if err := validate(readCtx); err != nil {
				return
			}
			if !writeSSEFrame(w, flusher, []byte(fmt.Sprintf("event: inbox.changed\ndata: {\"snapshot\":\"%s\"}\n\n", current.public))) {
				return
			}
		}
	}
}

func inboxUnchanged(previous *inboxSnapshot, current inboxSnapshot) bool {
	unchanged := previous.public == current.public && previous.private == current.private
	*previous = current
	return unchanged
}

func writeInboxBaselineError(w http.ResponseWriter, err error) {
	if mapped, ok := errors.AsType[*api.APIError](err); ok {
		api.WriteEnvelope(w, mapped.Status, mapped.Code, mapped.Message)
		return
	}
	api.WriteEnvelope(w, http.StatusInternalServerError, "internal", "internal server error")
}

// An unrestricted single-project inbox cannot depend on ordinary activity in
// another project. Moves and resets remain conservative; scoped readers may
// depend on references and ancestors outside the selected project.
func inboxWakeMayMatter(snapshot inboxSnapshot, msg StreamMsg, projectID int64, recipient string) bool {
	if snapshot.restricted || msg.Kind != StreamKindEvent || msg.Event == nil {
		return true
	}
	if projectID != 0 && msg.ProjectID != projectID && msg.Event.Type != "issue.moved" {
		return false
	}
	if msg.Event.Type == "issue.commented" {
		return snapshot.projection.commentMayMatter(msg)
	}
	if msg.Event.Type == "issue.updated" {
		return snapshot.projection.titleMayMatter(msg)
	}
	return inboxMetadataMayMatter(msg, recipient)
}

func inboxMetadataMayMatter(msg StreamMsg, recipient string) bool {
	if msg.Event.Type != "issue.metadata_updated" {
		return true
	}
	var payload struct {
		Diff map[string]jsontext.Value `json:"diff"`
	}
	if json.Unmarshal([]byte(msg.Event.Payload), &payload) == nil && payload.Diff != nil {
		_, present := payload.Diff[notification.MetadataKey(recipient)]
		return present
	}
	return true
}
