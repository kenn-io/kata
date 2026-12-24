package eventapi

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func runInboxStream(hctx huma.Context, cfg httpd.Config, recipient string, projectID int64) {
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
	sub := cfg.Broadcaster.Subscribe(httpd.SubFilter{Inbox: true})
	defer func() { sub.Unsub() }()
	// Each successful read replaces the authority the next checks run under.
	readCtx := base
	read := func() ([sha256.Size]byte, error) {
		ctx, err := revalidateEventStreamAuthority(base, cfg.DB)
		if err != nil {
			return [sha256.Size]byte{}, err
		}
		ctx = db.WithIssueScopeTargets(db.WithExposedIssues(ctx))
		if httpd.HostAccessGoverns(ctx) {
			ctx, err = httpd.AuthorizeAdditionalHostOperation(ctx, "listInbox")
			if err != nil {
				return [sha256.Size]byte{}, err
			}
		}
		digest, err := issueapi.InboxDigest(ctx, cfg, recipient, projectID)
		if err != nil {
			return [sha256.Size]byte{}, err
		}
		readCtx = ctx //nolint:fatcontext // Each read starts from base, so contexts do not nest.
		return digest, nil
	}
	validate := func(ctx context.Context) error {
		if _, err := revalidateEventStreamFrameAuthority(ctx, cfg.DB); err != nil {
			return err
		}
		if httpd.HostAccessGoverns(ctx) {
			if _, err := httpd.AuthorizeAdditionalHostOperation(ctx, "listInbox"); err != nil {
				return err
			}
		}
		if scope := httpd.IssueScopeFromContext(ctx); scope != nil {
			if err := httpd.ValidateScopedResponse(ctx, cfg.DB, *scope); err != nil {
				return err
			}
		}
		if decision, _ := ctx.Value(httpd.ProjectAccessContextKey{}).(*httpd.ProjectAccessDecision); decision != nil {
			return decision.RevalidateRelease(ctx)
		}
		return nil
	}
	previous, err := read()
	if err != nil {
		writeInboxBaselineError(w, err)
		return
	}
	if err := validate(readCtx); err != nil {
		writeInboxBaselineError(w, err)
		return
	}
	hctx.SetHeader("Kata-Inbox-Stream", "1")
	hctx.SetHeader("Content-Type", "text/event-stream")
	hctx.SetHeader("Cache-Control", "private, no-cache")
	hctx.SetHeader("Connection", "keep-alive")
	if !writeSSEFrame(w, flusher, []byte("event: inbox.ready\ndata: {}\n\n")) {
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
			dirty := !open || inboxWakeMayMatter(readCtx, msg, recipient, projectID)
			if !open {
				sub.Unsub()
				sub = cfg.Broadcaster.Subscribe(httpd.SubFilter{Inbox: true})
			}
			// Collapse a burst into one read; a closed channel is replaced before
			// reading so updates during the rebuild cannot fall into a gap.
		draining:
			for open {
				select {
				case next, more := <-sub.Ch:
					if !more {
						sub.Unsub()
						sub = cfg.Broadcaster.Subscribe(httpd.SubFilter{Inbox: true})
						dirty = true
						break draining
					}
					dirty = dirty || inboxWakeMayMatter(readCtx, next, recipient, projectID)
				default:
					break draining
				}
			}
			if !dirty {
				continue
			}
			current, err := read()
			if err != nil {
				return
			}
			if previous == current {
				continue
			}
			if err := validate(readCtx); err != nil {
				return
			}
			previous = current
			if !writeSSEFrame(w, flusher, []byte("event: inbox.changed\ndata: {}\n\n")) {
				return
			}
		}
	}
}

func writeInboxBaselineError(w http.ResponseWriter, err error) {
	if mapped, ok := errors.AsType[*api.APIError](err); ok {
		api.WriteEnvelope(w, mapped.Status, mapped.Code, mapped.Message)
		return
	}
	api.WriteEnvelope(w, http.StatusInternalServerError, "internal", "internal server error")
}

// A blocker can reopen outside the selected project.
func inboxWakeMayMatter(ctx context.Context, msg httpd.StreamMsg, recipient string, projectID int64) bool {
	if msg.Kind != httpd.StreamKindEvent || msg.Event == nil {
		return true
	}
	switch msg.Event.Type {
	case "issue.commented", "issue.comment_edited":
		return projectID == 0 || msg.ProjectID == 0 || msg.ProjectID == projectID
	}
	if httpd.NotificationReadRestricted(ctx) || msg.Event.Type != "issue.metadata_updated" {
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
