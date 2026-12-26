package tui

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"sync"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// undoAttempt travels on a mutation response, even when the write failed.
// The top-level model consumes it before view generation guards apply.
type undoAttempt struct {
	client   *undoClient
	ready    chan struct{}
	entry    *undoEntry
	boundary string
	unknown  bool
}

// undoAttemptOf returns the attempt that an undoClient left on resp, or nil.
func undoAttemptOf(resp *tuiclient.MutationResp) *undoAttempt {
	attempt, _ := resp.Undo.(*undoAttempt)
	return attempt
}

func (a *undoAttempt) complete() {
	if a == nil || a.client == nil {
		return
	}
	a.client.mu.Lock()
	defer a.client.mu.Unlock()
	i := slices.Index(a.client.pending, a)
	if i < 0 {
		return
	}
	a.client.pending = slices.Delete(a.client.pending, i, i+1)
	if i == 0 && len(a.client.pending) > 0 {
		close(a.client.pending[0].ready)
	}
}

// undoClient wraps only the TUI's write methods. Embedding KataAPI forwards
// all reads and unrelated operations to the connected daemon client.
type undoClient struct {
	KataAPI
	mu       sync.Mutex
	pending  []*undoAttempt
	instance tuiclient.InstanceInfo
	epoch    uint64
}

func (c *undoClient) snapshotEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

func (m *Model) advanceMutationEpoch() {
	m.mutationEpoch++
	if c, ok := m.api.(*undoClient); ok {
		c.mu.Lock()
		c.epoch = m.mutationEpoch
		c.mu.Unlock()
	}
}

func newUndoClient(base KataAPI) *undoClient { return &undoClient{KataAPI: base} }

func (c *undoClient) RequestTimeout() time.Duration { return tuiclient.RequestTimeoutFor(c.KataAPI) }

func (c *undoClient) ListCronRuntimes(ctx context.Context, projectID int64) (*generated.RuntimeInventory, error) {
	reader, ok := c.KataAPI.(cronRuntimeAPI)
	if !ok {
		return nil, errors.New("cron runtime client unavailable")
	}
	return reader.ListCronRuntimes(ctx, projectID)
}

func (c *undoClient) CheckDateFilter(ctx context.Context) error {
	api, ok := c.KataAPI.(dateFilterAPI)
	if !ok {
		return errors.New("date filter client unavailable")
	}
	return api.CheckDateFilter(ctx)
}

func (c *undoClient) ListTokens(ctx context.Context) ([]tuiclient.TokenInfo, time.Time, error) {
	audit, ok := c.KataAPI.(credentialAuditAPI)
	if !ok {
		return nil, time.Time{}, errors.New("credential audit client unavailable")
	}
	return audit.ListTokens(ctx)
}

func (c *undoClient) ReopenBacklog(ctx context.Context, projectID int64, ref string) (int, error) {
	api, ok := c.KataAPI.(reopenBacklogAPI)
	if !ok {
		return 0, errors.New("reopen backlog client unavailable")
	}
	return api.ReopenBacklog(ctx, projectID, ref)
}

func (c *undoClient) ReportAppOpened(ctx context.Context) error {
	reporter, ok := c.KataAPI.(appOpenedAPI)
	if !ok {
		return errors.New("telemetry client unavailable")
	}
	return reporter.ReportAppOpened(ctx)
}

// Writes wait until the model has recorded the preceding response. Undo must
// refuse a busy client because its history entry was selected before waiting.
func (c *undoClient) begin(ctx context.Context, wait bool) (*undoAttempt, error) {
	c.mu.Lock()
	if !wait && len(c.pending) > 0 {
		c.mu.Unlock()
		return nil, errors.New("another issue action is in progress")
	}
	attempt := &undoAttempt{client: c, ready: make(chan struct{})}
	c.pending = append(c.pending, attempt)
	if len(c.pending) == 1 {
		close(attempt.ready)
	}
	c.mu.Unlock()
	select {
	case <-attempt.ready:
		return attempt, nil
	case <-ctx.Done():
		attempt.complete()
		return nil, ctx.Err()
	}
}

func (c *undoClient) edit(ctx context.Context, projectID int64, ref, actor, kind string,
	write func(string) (*tuiclient.MutationResp, error),
) (*tuiclient.MutationResp, error) {
	attempt, err := c.begin(ctx, true)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	instance := c.instance
	c.mu.Unlock()
	if instance.InstanceUID == "" {
		return &tuiclient.MutationResp{Undo: attempt}, errors.New("daemon instance identity is unavailable")
	}
	before, err := c.ReadIssue(ctx, projectID, ref)
	if err != nil || before == nil || before.Issue == nil {
		if err == nil {
			err = errors.New("issue preflight returned no issue")
		}
		return &tuiclient.MutationResp{Undo: attempt}, err
	}
	issue := *before.Issue
	if issue.UID == "" {
		return &tuiclient.MutationResp{Undo: attempt}, errors.New("issue preflight returned no UID")
	}
	resp, err := write(issue.UID)
	if resp == nil {
		resp = &tuiclient.MutationResp{}
	}
	resp.Undo = attempt
	if err != nil {
		// A write may have committed before transport or server failure.
		attempt.unknown = ambiguousWriteError(err)
		return resp, err
	}
	if !resp.Changed {
		return resp, nil
	}
	if resp.Issue == nil {
		attempt.boundary = "mutation response did not identify the changed issue"
		return resp, nil
	}
	if resp.Issue.UID != issue.UID || resp.Issue.ProjectID != issue.ProjectID {
		attempt.boundary = "mutation response identified a different issue"
		return resp, nil
	}
	entry := &undoEntry{kind: kind, uid: issue.UID, projectID: projectID,
		projectUID: issue.ProjectUID, actor: actor, before: issue,
		after: *resp.Issue, revision: resp.Issue.Revision, instanceUID: instance.InstanceUID, auth: instance.Auth}
	if kind == "owner.assign" && (issue.AssignmentExpiresOn != nil || resp.Issue.AssignmentExpiresOn != nil) {
		attempt.boundary = "owner edit involving an expiry cannot be undone"
		return resp, nil
	}
	if kind == "close" && (issue.RecurrenceID != nil || before.Lease != nil) {
		if issue.RecurrenceID != nil {
			attempt.boundary = "closing a recurring issue cannot be undone"
		} else {
			attempt.boundary = "closing a leased issue cannot be undone"
		}
		return resp, nil
	}
	if kind == "reopen" {
		if issue.RecurrenceID != nil {
			attempt.boundary = "reopening a recurring issue cannot be undone"
			return resp, nil
		}
		if issue.ClosedReason == nil || *issue.ClosedReason != "done" {
			attempt.boundary = "reopening an issue not closed as done cannot be undone"
			return resp, nil
		}
	}
	if kind == "link.add" {
		if resp.Link == nil || resp.Link.ID == 0 || resp.Link.From.UID == "" || resp.Link.To.UID == "" {
			attempt.boundary = "link response did not identify the created link"
			return resp, nil
		}
		link := *resp.Link
		entry.link = &link
		if link.Type == "parent" && before.Parent != nil {
			entry.priorParent = before.Parent.UID
		}
	}
	attempt.entry = entry
	return resp, nil
}

func (c *undoClient) Close(ctx context.Context, projectID int64, ref, actor string) (*tuiclient.MutationResp, error) {
	return c.edit(ctx, projectID, ref, actor, "close", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.Close(ctx, projectID, uid, actor)
	})
}

func (c *undoClient) AddLink(ctx context.Context, projectID int64, ref string, body tuiclient.LinkBody, actor string) (*tuiclient.MutationResp, error) {
	resp, err := c.edit(ctx, projectID, ref, actor, "link.add", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.AddLink(ctx, projectID, uid, body, actor)
	})
	if resp != nil && undoAttemptOf(resp) != nil && undoAttemptOf(resp).entry != nil {
		entry := undoAttemptOf(resp).entry
		link := entry.link
		if !body.Replace {
			// A parent seen in preflight was removed by someone else.
			entry.priorParent = ""
		}
		validEndpoint := link != nil
		if validEndpoint {
			switch {
			case body.Incoming:
				validEndpoint = link.To.UID == entry.uid
			case body.Type == "related":
				validEndpoint = link.From.UID == entry.uid || link.To.UID == entry.uid
			default:
				validEndpoint = link.From.UID == entry.uid
			}
		}
		if link == nil || link.Type != body.Type || !validEndpoint {
			undoAttemptOf(resp).entry = nil
			undoAttemptOf(resp).boundary = "link response did not match the created link"
		}
	}
	return resp, err
}

func (c *undoClient) Reopen(ctx context.Context, projectID int64, ref, actor string) (*tuiclient.MutationResp, error) {
	return c.edit(ctx, projectID, ref, actor, "reopen", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.Reopen(ctx, projectID, uid, actor)
	})
}

func (c *undoClient) Assign(ctx context.Context, projectID int64, ref, owner, actor string) (*tuiclient.MutationResp, error) {
	return c.edit(ctx, projectID, ref, actor, "owner.assign", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.Assign(ctx, projectID, uid, owner, actor)
	})
}

func (c *undoClient) SetPriority(ctx context.Context, projectID int64, ref string, priority *int64, actor string) (*tuiclient.MutationResp, error) {
	return c.edit(ctx, projectID, ref, actor, "priority.set", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.SetPriority(ctx, projectID, uid, priority, actor)
	})
}

func (c *undoClient) AddLabel(ctx context.Context, projectID int64, ref, label, actor string) (*tuiclient.MutationResp, error) {
	resp, err := c.edit(ctx, projectID, ref, actor, "label.add", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.AddLabel(ctx, projectID, uid, label, actor)
	})
	if resp != nil && undoAttemptOf(resp) != nil && undoAttemptOf(resp).entry != nil {
		undoAttemptOf(resp).entry.label = label
	}
	return resp, err
}

func (c *undoClient) RemoveLabel(ctx context.Context, projectID int64, ref, label, actor string) (*tuiclient.MutationResp, error) {
	resp, err := c.edit(ctx, projectID, ref, actor, "label.remove", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.RemoveLabel(ctx, projectID, uid, label, actor)
	})
	if resp != nil && undoAttemptOf(resp) != nil && undoAttemptOf(resp).entry != nil {
		if db.IsPriorityLabel(label) {
			undoAttemptOf(resp).entry = nil
			undoAttemptOf(resp).boundary = "removing a priority label cannot be undone"
		} else {
			undoAttemptOf(resp).entry.label = label
		}
	}
	return resp, err
}

func (c *undoClient) EditBody(ctx context.Context, projectID int64, ref, body, actor string, expectedContentRevision *int64) (*tuiclient.MutationResp, error) {
	return c.edit(ctx, projectID, ref, actor, "body.edit", func(uid string) (*tuiclient.MutationResp, error) {
		return c.KataAPI.EditBody(ctx, projectID, uid, body, actor, expectedContentRevision)
	})
}

func (c *undoClient) SetDates(ctx context.Context, projectID int64, ref string, in tuiclient.DatesInput) (*tuiclient.MutationResp, error) {
	writer, ok := c.KataAPI.(datesAPI)
	if !ok {
		return nil, errors.New("connected client cannot edit dates")
	}
	return c.edit(ctx, projectID, ref, in.Actor, "dates", func(uid string) (*tuiclient.MutationResp, error) {
		return writer.SetDates(ctx, projectID, uid, in)
	})
}

// MoveIssue previews through to the daemon untouched; a real move is a
// boundary, because the issue's project-qualified reference changes (and its
// short id can too) and earlier edits can no longer be written back to it.
func (c *undoClient) MoveIssue(ctx context.Context, projectID int64, ref string, in tuiclient.MoveInput) (*tuiclient.MutationResp, error) {
	mover, ok := c.KataAPI.(moveAPI)
	if !ok {
		return nil, errors.New("connected client cannot move issues")
	}
	if in.DryRun {
		return mover.MoveIssue(ctx, projectID, ref, in)
	}
	return c.boundaryWrite(ctx, "moving an issue cannot be undone", func() (*tuiclient.MutationResp, error) {
		return mover.MoveIssue(ctx, projectID, ref, in)
	})
}

func (c *undoClient) SaveRecurrence(ctx context.Context, projectID int64, ref string, in tuiclient.RecurrenceInput) (*tuiclient.MutationResp, error) {
	writer, ok := c.KataAPI.(recurrenceAPI)
	if !ok {
		return nil, errors.New("connected client cannot edit recurrences")
	}
	return c.boundaryWrite(ctx, "changing a recurrence cannot be undone", func() (*tuiclient.MutationResp, error) {
		return writer.SaveRecurrence(ctx, projectID, ref, in)
	})
}

func (c *undoClient) CloseWithEvidence(ctx context.Context, projectID int64, ref string, in tuiclient.CloseInput) (*tuiclient.MutationResp, error) {
	closer, ok := c.KataAPI.(evidenceCloseAPI)
	if !ok {
		return nil, errors.New("connected client cannot close with evidence")
	}
	return c.edit(ctx, projectID, ref, in.Actor, "close", func(uid string) (*tuiclient.MutationResp, error) {
		return closer.CloseWithEvidence(ctx, projectID, uid, in)
	})
}

func (c *undoClient) boundaryWrite(ctx context.Context, reason string, write func() (*tuiclient.MutationResp, error)) (*tuiclient.MutationResp, error) {
	attempt, err := c.begin(ctx, true)
	if err != nil {
		return nil, err
	}
	resp, err := write()
	if resp == nil {
		resp = &tuiclient.MutationResp{}
	}
	resp.Undo = attempt
	if err != nil {
		attempt.unknown = ambiguousWriteError(err)
	} else if resp.Changed {
		attempt.boundary = reason
	}
	return resp, err
}

func (c *undoClient) CreateIssue(ctx context.Context, projectID int64, body tuiclient.CreateIssueBody) (*tuiclient.MutationResp, error) {
	return c.boundaryWrite(ctx, "issue creation cannot be undone", func() (*tuiclient.MutationResp, error) {
		return c.KataAPI.CreateIssue(ctx, projectID, body)
	})
}

func (c *undoClient) AddComment(ctx context.Context, projectID int64, ref, body, actor, idempotencyKey string) (*tuiclient.MutationResp, error) {
	return c.boundaryWrite(ctx, "comment addition cannot be undone", func() (*tuiclient.MutationResp, error) {
		return c.KataAPI.AddComment(ctx, projectID, ref, body, actor, idempotencyKey)
	})
}

func (c *undoClient) ClaimTimedAssignment(ctx context.Context, projectID int64, ref, actor string, ttl time.Duration) (*tuiclient.MutationResp, error) {
	return c.boundaryWrite(ctx, "timed assignment cannot be undone", func() (*tuiclient.MutationResp, error) {
		return c.KataAPI.ClaimTimedAssignment(ctx, projectID, ref, actor, ttl)
	})
}

// UploadAttachment and UnlinkAttachment change the issue's metadata and
// revision, so earlier edits can no longer be written back: both are undo
// boundaries. SaveAttachment only reads the daemon and passes straight through.
func (c *undoClient) UploadAttachment(ctx context.Context, projectID int64, ref, actor, path string) (*tuiclient.MutationResp, error) {
	api, ok := c.KataAPI.(attachmentAPI)
	if !ok {
		return nil, errors.New("connected client cannot upload attachments")
	}
	return c.boundaryWrite(ctx, "attaching a file cannot be undone", func() (*tuiclient.MutationResp, error) {
		return api.UploadAttachment(ctx, projectID, ref, actor, path)
	})
}

func (c *undoClient) SaveAttachment(ctx context.Context, projectID int64, ref, attachmentID string, size int64, dest string) error {
	api, ok := c.KataAPI.(attachmentAPI)
	if !ok {
		return errors.New("connected client cannot save attachments")
	}
	return api.SaveAttachment(ctx, projectID, ref, attachmentID, size, dest)
}

func (c *undoClient) UnlinkAttachment(ctx context.Context, projectID int64, ref, attachmentID, actor string, ifMatchRevision int64) (*tuiclient.MutationResp, error) {
	api, ok := c.KataAPI.(attachmentAPI)
	if !ok {
		return nil, errors.New("connected client cannot unlink attachments")
	}
	return c.boundaryWrite(ctx, "unlinking an attachment cannot be undone", func() (*tuiclient.MutationResp, error) {
		return api.UnlinkAttachment(ctx, projectID, ref, attachmentID, actor, ifMatchRevision)
	})
}

func (c *undoClient) ReportScreenViewed(ctx context.Context, screen string) error {
	reporter, ok := c.KataAPI.(screenViewedAPI)
	if !ok {
		return errors.New("telemetry client unavailable")
	}
	return reporter.ReportScreenViewed(ctx, screen)
}

func (c *undoClient) AddCommentReply(ctx context.Context, pid int64, ref, body, actor, target, kind string, force bool, key string) (*tuiclient.MutationResp, error) {
	client, ok := c.KataAPI.(typedCommentAPI)
	if !ok {
		return nil, errors.New("client does not support typed comment replies")
	}
	return c.boundaryWrite(ctx, "comment addition cannot be undone", func() (*tuiclient.MutationResp, error) {
		return client.AddCommentReply(ctx, pid, ref, body, actor, target, kind, force, key)
	})
}

func (c *undoClient) ReportOutcome(ctx context.Context, event, kind string) error {
	if reporter, ok := c.KataAPI.(outcomeAPI); ok {
		return reporter.ReportOutcome(ctx, event, kind)
	}
	return nil
}

func (c *undoClient) ListAttentionRequests(ctx context.Context, projectID *int64, recipient string) ([]tuiclient.AttentionRequest, int, error) {
	api, ok := c.KataAPI.(attentionAPI)
	if !ok {
		return nil, 0, errors.New("attention client unavailable")
	}
	return api.ListAttentionRequests(ctx, projectID, recipient)
}
func (c *undoClient) ClearAttentionRequest(ctx context.Context, projectID int64, ref, key string, raw jsontext.Value, actor string) error {
	api, ok := c.KataAPI.(attentionAPI)
	if !ok {
		return errors.New("attention client unavailable")
	}
	return api.ClearAttentionRequest(ctx, projectID, ref, key, raw, actor)
}

func (c *undoClient) DeleteIssue(ctx context.Context, projectID int64, ref, qualifiedID, actor string) (*tuiclient.MutationResp, error) {
	writer, ok := c.KataAPI.(deleteAPI)
	if !ok {
		return nil, errors.New("connected client cannot delete issues")
	}
	resp, err := c.edit(ctx, projectID, ref, actor, "delete", func(uid string) (*tuiclient.MutationResp, error) {
		return writer.DeleteIssue(ctx, projectID, uid, qualifiedID, actor)
	})
	if resp != nil && undoAttemptOf(resp) != nil && undoAttemptOf(resp).entry != nil {
		undoAttemptOf(resp).entry.before.QualifiedID = qualifiedID
	}
	return resp, err
}

func (c *undoClient) RestoreIssue(ctx context.Context, projectID int64, ref, actor string) (*tuiclient.MutationResp, error) {
	restorer, ok := c.KataAPI.(deleteAPI)
	if !ok {
		return nil, errors.New("connected client cannot restore issues")
	}
	return restorer.RestoreIssue(ctx, projectID, ref, actor)
}
