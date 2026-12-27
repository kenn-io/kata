package tui

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

type undoTestAPI struct {
	KataAPI
	issue         tuiclient.Issue
	closeResp     *tuiclient.MutationResp
	closeErr      error
	linkResp      *tuiclient.MutationResp
	closeCalls    int
	priorities    []*int64
	writeResp     *tuiclient.MutationResp
	createResp    *tuiclient.MutationResp
	commentResp   *tuiclient.MutationResp
	timedResp     *tuiclient.MutationResp
	instanceUID   string
	instanceCalls int
	authActor     string
	reopenCalls   int
	reopenAfter   *tuiclient.Issue
	reopenErr     error
	closeAfter    *tuiclient.Issue
	evidenceCalls int
	bodyErr       error
	links         []tuiclient.LinkEntry
	removedLinkID int64
	writes        []string
}

func (f *undoTestAPI) GetInstance(_ context.Context) (tuiclient.InstanceInfo, error) {
	f.instanceCalls++
	uid := f.instanceUID
	if uid == "" {
		uid = "instance-1"
	}
	return tuiclient.InstanceInfo{InstanceUID: uid, Auth: tuiclient.AuthInfo{Actor: f.authActor}}, nil
}

func (f *undoTestAPI) GetIssueDetail(_ context.Context, _ int64, _ string) (*tuiclient.IssueDetail, error) {
	issue := f.issue
	return &tuiclient.IssueDetail{Issue: &issue}, nil
}

func (f *undoTestAPI) ReadIssue(ctx context.Context, projectID int64, ref string) (*tuiclient.IssueDetail, error) {
	return f.GetIssueDetail(ctx, projectID, ref)
}

func (f *undoTestAPI) completeResponse(resp *tuiclient.MutationResp) *tuiclient.MutationResp {
	if resp != nil && resp.Issue != nil {
		if resp.Issue.UID == "" {
			resp.Issue.UID = f.issue.UID
		}
		if resp.Issue.ProjectID == 0 {
			resp.Issue.ProjectID = f.issue.ProjectID
		}
	}
	return resp
}

func (f *undoTestAPI) Close(_ context.Context, _ int64, _, _ string) (*tuiclient.MutationResp, error) {
	f.closeCalls++
	return f.completeResponse(f.closeResp), f.closeErr
}

func (f *undoTestAPI) AddLink(_ context.Context, _ int64, _ string, _ tuiclient.LinkBody, _ string) (*tuiclient.MutationResp, error) {
	return f.completeResponse(f.linkResp), nil
}

func (f *undoTestAPI) ListLinks(_ context.Context, _ int64, _ string) ([]tuiclient.LinkEntry, error) {
	return f.links, nil
}

func (f *undoTestAPI) RemoveLink(_ context.Context, _ int64, _ string, linkID int64, _ string) (*tuiclient.MutationResp, error) {
	f.removedLinkID = linkID
	return f.completeResponse(f.writeResp), nil
}

func (f *undoTestAPI) Reopen(_ context.Context, _ int64, _, _ string) (*tuiclient.MutationResp, error) {
	f.reopenCalls++
	if f.reopenAfter != nil {
		f.issue = *f.reopenAfter
	}
	return f.completeResponse(f.writeResp), f.reopenErr
}

func (f *undoTestAPI) Assign(_ context.Context, _ int64, _, owner, _ string) (*tuiclient.MutationResp, error) {
	f.writes = append(f.writes, "assign "+owner)
	return f.completeResponse(f.writeResp), nil
}

func (f *undoTestAPI) ClaimTimedAssignment(_ context.Context, _ int64, _, _ string, _ time.Duration) (*tuiclient.MutationResp, error) {
	return f.completeResponse(f.timedResp), nil
}

func (f *undoTestAPI) SetPriority(_ context.Context, _ int64, _ string, priority *int64, _ string) (*tuiclient.MutationResp, error) {
	f.priorities = append(f.priorities, priority)
	if priority == nil {
		f.writes = append(f.writes, "priority clear")
	} else {
		f.writes = append(f.writes, fmt.Sprintf("priority %d", *priority))
	}
	return f.completeResponse(f.writeResp), nil
}

func (f *undoTestAPI) AddLabel(_ context.Context, _ int64, _, label, _ string) (*tuiclient.MutationResp, error) {
	f.writes = append(f.writes, "label add "+label)
	return f.completeResponse(f.writeResp), nil
}

func (f *undoTestAPI) RemoveLabel(_ context.Context, _ int64, _, label, _ string) (*tuiclient.MutationResp, error) {
	f.writes = append(f.writes, "label remove "+label)
	return f.completeResponse(f.writeResp), nil
}

func (f *undoTestAPI) EditBody(_ context.Context, _ int64, _, body, _ string, _ *int64) (*tuiclient.MutationResp, error) {
	f.writes = append(f.writes, "body "+body)
	return f.completeResponse(f.writeResp), f.bodyErr
}

func (f *undoTestAPI) CloseWithEvidence(_ context.Context, _ int64, _ string, _ tuiclient.CloseInput) (*tuiclient.MutationResp, error) {
	f.evidenceCalls++
	if f.closeAfter != nil {
		f.issue = *f.closeAfter
	}
	return f.completeResponse(f.closeResp), nil
}

func (f *undoTestAPI) CreateIssue(_ context.Context, _ int64, _ tuiclient.CreateIssueBody) (*tuiclient.MutationResp, error) {
	return f.createResp, nil
}

func (f *undoTestAPI) AddComment(_ context.Context, _ int64, _, _, _, _ string) (*tuiclient.MutationResp, error) {
	return f.commentResp, nil
}

func TestUndoClientRecordsCloseAndBoundsHistory(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, ProjectUID: "01JZ0000000000000000000002", ShortID: "abc4", Status: "open", Revision: 3},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "closed", Revision: 4}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "alice")
	require.NoError(t, err)
	require.Equal(t, 1, f.closeCalls)
	require.NotNil(t, undoAttemptOf(resp))
	require.NotNil(t, undoAttemptOf(resp).entry)
	require.Equal(t, "close", undoAttemptOf(resp).entry.kind)
	require.Equal(t, "01JZ0000000000000000000001", undoAttemptOf(resp).entry.uid)
	require.Equal(t, int64(3), undoAttemptOf(resp).entry.before.Revision)
	require.Equal(t, int64(4), undoAttemptOf(resp).entry.revision)

	var h undoHistory
	for range 21 {
		h.push(*undoAttemptOf(resp).entry)
	}
	require.Len(t, h.entries, 20)
}

func TestUndoClientQueuesSecondWriteUntilCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
			closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed"}, Changed: true}}
		c := newConnectedUndoClient(t, f)
		first, err := c.Close(t.Context(), 7, "abc4", "alice")
		require.NoError(t, err)
		result := make(chan error, 1)
		go func() {
			_, err := c.Close(t.Context(), 7, "def4", "alice")
			result <- err
		}()
		synctest.Wait()
		undoAttemptOf(first).complete()
		require.NoError(t, <-result)
		require.Equal(t, 2, f.closeCalls)
	})
}

func TestUndoClientCreatesBoundaryForRecurringClose(t *testing.T) {
	recurrenceID := int64(11)
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open", RecurrenceID: &recurrenceID},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed"}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "alice")
	require.NoError(t, err)
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Contains(t, undoAttemptOf(resp).boundary, "recurring")
}

func TestUndoClientTimedAssignmentClearsHistory(t *testing.T) {
	f := &undoTestAPI{timedResp: &tuiclient.MutationResp{Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.ClaimTimedAssignment(t.Context(), 7, "abc4", "alice", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, undoAttemptOf(resp))
	require.Contains(t, undoAttemptOf(resp).boundary, "timed assignment")
}

func TestUndoClientOwnerEditWithExpiryCreatesBoundary(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, AssignmentExpiresOn: &expires},
		writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7}, Changed: true}}
	resp, err := newConnectedUndoClient(t, f).Assign(t.Context(), 7, "abc4", "bob", "alice")
	require.NoError(t, err)
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Contains(t, undoAttemptOf(resp).boundary, "expiry")
}

func TestUndoClientRecordsExactCreatedLink(t *testing.T) {
	link := &tuiclient.LinkEntry{ID: 42, Type: "related", From: tuiclient.LinkPeer{UID: "01JZ0000000000000000000001"}, To: tuiclient.LinkPeer{UID: "01JZ0000000000000000000003"}}
	f := &undoTestAPI{issue: tuiclient.Issue{UID: link.From.UID, ProjectID: 7, Status: "open"},
		linkResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: link.From.UID, Status: "open"}, Link: link, Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.AddLink(t.Context(), 7, "abc4", tuiclient.LinkBody{Type: "related", ToRef: "def4"}, "alice")
	require.NoError(t, err)
	require.Equal(t, int64(42), undoAttemptOf(resp).entry.link.ID)
	require.Equal(t, link.To.UID, undoAttemptOf(resp).entry.link.To.UID)
}

func TestUndoClientRecordsSupportedFieldChanges(t *testing.T) {
	owner := "alice"
	priority := int64(0)
	done := "done"
	for _, tc := range []struct {
		name   string
		before tuiclient.Issue
		after  tuiclient.Issue
		kind   string
		call   func(*undoClient) (*tuiclient.MutationResp, error)
	}{
		{"reopen", tuiclient.Issue{Status: "closed", ClosedReason: &done}, tuiclient.Issue{Status: "open"}, "reopen", func(c *undoClient) (*tuiclient.MutationResp, error) { return c.Reopen(t.Context(), 7, "abc4", "bob") }},
		{"assign", tuiclient.Issue{Status: "open"}, tuiclient.Issue{Status: "open", Owner: &owner}, "owner.assign", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.Assign(t.Context(), 7, "abc4", owner, "bob")
		}},
		{"clear owner", tuiclient.Issue{Status: "open", Owner: &owner}, tuiclient.Issue{Status: "open"}, "owner.assign", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.Assign(t.Context(), 7, "abc4", "", "bob")
		}},
		{"priority zero", tuiclient.Issue{Status: "open"}, tuiclient.Issue{Status: "open", Priority: &priority}, "priority.set", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.SetPriority(t.Context(), 7, "abc4", &priority, "bob")
		}},
		{"label add", tuiclient.Issue{Status: "open"}, tuiclient.Issue{Status: "open"}, "label.add", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.AddLabel(t.Context(), 7, "abc4", "urgent", "bob")
		}},
		{"label remove", tuiclient.Issue{Status: "open", Labels: []string{"urgent"}}, tuiclient.Issue{Status: "open"}, "label.remove", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.RemoveLabel(t.Context(), 7, "abc4", "urgent", "bob")
		}},
		{"priority label remove", tuiclient.Issue{Status: "open", Labels: []string{"p2"}}, tuiclient.Issue{Status: "open"}, "", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.RemoveLabel(t.Context(), 7, "abc4", "p2", "bob")
		}},
		{"body", tuiclient.Issue{Status: "open", Body: "before"}, tuiclient.Issue{Status: "open", Body: "after"}, "body.edit", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.EditBody(t.Context(), 7, "abc4", "after", "bob", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.before.UID = "01JZ0000000000000000000001"
			tc.before.ProjectID = 7
			tc.after.UID = tc.before.UID
			tc.after.ProjectID = 7
			f := &undoTestAPI{issue: tc.before, writeResp: &tuiclient.MutationResp{Issue: &tc.after, Changed: true}}
			resp, err := tc.call(newConnectedUndoClient(t, f))
			require.NoError(t, err)
			if tc.kind == "" {
				require.Nil(t, undoAttemptOf(resp).entry)
				require.Equal(t, "removing a priority label cannot be undone", undoAttemptOf(resp).boundary)
				return
			}
			require.NotNil(t, undoAttemptOf(resp).entry)
			require.Equal(t, tc.kind, undoAttemptOf(resp).entry.kind)
			require.Equal(t, tc.before.Body, undoAttemptOf(resp).entry.before.Body)
			require.Equal(t, tc.before.Owner, undoAttemptOf(resp).entry.before.Owner)
			require.Equal(t, tc.before.Priority, undoAttemptOf(resp).entry.before.Priority)
		})
	}
}

func TestUndoClientNoopHasNoEntry(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", Status: "open"},
		writeResp: &tuiclient.MutationResp{Changed: false}}
	resp, err := newConnectedUndoClient(t, f).AddLabel(t.Context(), 7, "abc4", "urgent", "bob")
	require.NoError(t, err)
	require.NotNil(t, undoAttemptOf(resp))
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Empty(t, undoAttemptOf(resp).boundary)
}

func TestUndoClientRecordsEvidenceClose(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", Status: "open"},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed", Revision: 2}, Changed: true}}
	resp, err := newConnectedUndoClient(t, f).CloseWithEvidence(t.Context(), 7, "abc4", tuiclient.CloseInput{Actor: "bob", Reason: "done", Message: "finished"})
	require.NoError(t, err)
	require.Equal(t, "close", undoAttemptOf(resp).entry.kind)
	require.Equal(t, "bob", undoAttemptOf(resp).entry.actor)
}

func TestUndoClientUnsafeWritesClearHistory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		call   func(*undoClient) (*tuiclient.MutationResp, error)
	}{
		{"create", "creation", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.CreateIssue(t.Context(), 7, tuiclient.CreateIssueBody{Title: "new", Actor: "bob"})
		}},
		{"comment", "comment", func(c *undoClient) (*tuiclient.MutationResp, error) {
			return c.AddComment(t.Context(), 7, "abc4", "note", "bob", "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &undoTestAPI{createResp: &tuiclient.MutationResp{Changed: true}, commentResp: &tuiclient.MutationResp{Changed: true}}
			resp, err := tc.call(newConnectedUndoClient(t, f))
			require.NoError(t, err)
			require.Nil(t, undoAttemptOf(resp).entry)
			require.Contains(t, undoAttemptOf(resp).boundary, tc.reason)
		})
	}
}

func TestUndoClientMissingCreatedLinkIsBoundary(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", Status: "open"},
		linkResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "open"}, Changed: true}}
	resp, err := newConnectedUndoClient(t, f).AddLink(t.Context(), 7, "abc4", tuiclient.LinkBody{Type: "parent", ToRef: "def4"}, "bob")
	require.NoError(t, err)
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Contains(t, undoAttemptOf(resp).boundary, "link response")
}

func TestUndoClientWrongIssueMutationResponseIsBoundary(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000009", ProjectID: 7, Status: "closed"}, Changed: true}}
	resp, err := newConnectedUndoClient(t, f).Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err)
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Contains(t, undoAttemptOf(resp).boundary, "different issue")
}

func TestUndoClientUnrelatedCreatedLinkResponseIsBoundary(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		linkResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7}, Changed: true,
			Link: &tuiclient.LinkEntry{ID: 42, Type: "related", From: tuiclient.LinkPeer{UID: "other-1"}, To: tuiclient.LinkPeer{UID: "other-2"}}}}
	resp, err := newConnectedUndoClient(t, f).AddLink(t.Context(), 7, "abc4", tuiclient.LinkBody{Type: "related", ToRef: "def4"}, "bob")
	require.NoError(t, err)
	require.Nil(t, undoAttemptOf(resp).entry)
	require.Contains(t, undoAttemptOf(resp).boundary, "link")
}

func TestModelRecordsCompletedWriteBeforeDetailGenerationGuard(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "closed", Revision: 2}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	m := initialModel(Options{})
	m.api = c
	m.view = viewList
	resp, err := c.Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err)
	updated, _ := m.Update(mutationDoneMsg{origin: "detail", gen: 99, kind: "close", resp: resp})
	m = updated.(Model)
	require.Len(t, m.undoHistory.entries, 1)
	require.Equal(t, "close", m.undoHistory.entries[0].kind)
	_, err = c.Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err, "completion should release the pending write")
}

func TestModelBoundaryClearsPriorUndoActions(t *testing.T) {
	m := initialModel(Options{})
	f := &undoTestAPI{createResp: &tuiclient.MutationResp{Changed: true}}
	c := newConnectedUndoClient(t, f)
	m.api = c
	m.undoHistory.push(undoEntry{kind: "close"})
	resp, err := c.CreateIssue(t.Context(), 7, tuiclient.CreateIssueBody{Title: "new", Actor: "bob"})
	require.NoError(t, err)
	updated, _ := m.Update(mutationDoneMsg{origin: "form", kind: "create", resp: resp})
	m = updated.(Model)
	require.Empty(t, m.undoHistory.entries)
	require.Contains(t, m.undoHistory.boundary, "creation")
}

func TestModelUndoKeyIgnoresActiveInput(t *testing.T) {
	m := initialModel(Options{})
	m.input = newSearchBar(tuiclient.ListFilter{})
	updated, _ := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	require.Empty(t, updated.(Model).undoHistory.entries)
}

func TestUndoClientReopensRecordedCloseAfterFreshStateCheck(t *testing.T) {
	done := "done"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open", Revision: 3},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4}, Changed: true},
		writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "open", Revision: 5}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err)
	entry := *undoAttemptOf(resp).entry
	require.Equal(t, "instance-1", entry.instanceUID)
	undoAttemptOf(resp).complete()
	f.issue = *f.closeResp.Issue
	outcome := c.undo(t.Context(), entry, undoOptions{})
	require.NoError(t, outcome.err)
	require.True(t, outcome.changed)
	require.Equal(t, 1, f.reopenCalls)
}

func TestUndoClientRefusesChangedIssueAndChangedDaemon(t *testing.T) {
	done := "done"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4},
		writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "open"}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	entry := undoEntry{kind: "close", uid: f.issue.UID, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: f.issue, revision: 4}
	other := "wontfix"
	f.issue.ClosedReason = &other
	f.issue.Revision = 8
	outcome := c.undo(t.Context(), entry, undoOptions{})
	require.False(t, outcome.changed)
	require.NotEmpty(t, outcome.conflict)
	require.Equal(t, 0, f.reopenCalls)
	outcome.attempt.complete()
	f.issue = entry.after
	f.instanceUID = "instance-2"
	outcome = c.undo(t.Context(), entry, undoOptions{})
	require.False(t, outcome.changed)
	require.NotEmpty(t, outcome.conflict)
	require.Equal(t, 0, f.reopenCalls)
}

func TestUndoClientRestoresFieldEdits(t *testing.T) {
	owner := "alice"
	priority := int64(0)
	for _, tc := range []struct {
		name    string
		entry   undoEntry
		current tuiclient.Issue
		want    string
	}{
		{"owner", undoEntry{kind: "owner.assign", before: tuiclient.Issue{}, after: tuiclient.Issue{Owner: &owner}}, tuiclient.Issue{Owner: &owner}, "assign "},
		{"priority zero", undoEntry{kind: "priority.set", before: tuiclient.Issue{}, after: tuiclient.Issue{Priority: &priority}}, tuiclient.Issue{Priority: &priority}, "priority clear"},
		{"body", undoEntry{kind: "body.edit", before: tuiclient.Issue{Body: "before"}, after: tuiclient.Issue{Body: "after"}}, tuiclient.Issue{Body: "after"}, "body before"},
		{"label add", undoEntry{kind: "label.add", label: "urgent", before: tuiclient.Issue{}, after: tuiclient.Issue{}}, tuiclient.Issue{Labels: []string{"urgent"}}, "label remove urgent"},
		{"label remove", undoEntry{kind: "label.remove", label: "urgent", before: tuiclient.Issue{Labels: []string{"urgent"}}, after: tuiclient.Issue{}}, tuiclient.Issue{}, "label add urgent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := "01JZ0000000000000000000001"
			tc.current.UID, tc.current.ProjectID, tc.current.Revision = uid, 7, 4
			tc.entry.uid, tc.entry.projectID, tc.entry.revision = uid, 7, 4
			tc.entry.instanceUID, tc.entry.actor = "instance-1", "bob"
			f := &undoTestAPI{issue: tc.current, writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 4}, Changed: true}}
			outcome := newConnectedUndoClient(t, f).undo(t.Context(), tc.entry, undoOptions{})
			require.NoError(t, outcome.err)
			require.True(t, outcome.changed)
			require.Equal(t, []string{tc.want}, f.writes)
		})
	}
}

func TestUndoClientRemovesOnlyExactRecordedLink(t *testing.T) {
	link := tuiclient.LinkEntry{ID: 42, Type: "related", From: tuiclient.LinkPeer{UID: "01JZ0000000000000000000001"}, To: tuiclient.LinkPeer{UID: "01JZ0000000000000000000003"}}
	f := &undoTestAPI{issue: tuiclient.Issue{UID: link.From.UID, ProjectID: 7, Revision: 4}, links: []tuiclient.LinkEntry{link},
		writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 4}, Changed: true}}
	entry := undoEntry{kind: "link.add", uid: link.From.UID, projectID: 7, instanceUID: "instance-1", actor: "bob", revision: 4, link: &link}
	outcome := newConnectedUndoClient(t, f).undo(t.Context(), entry, undoOptions{})
	require.NoError(t, outcome.err)
	require.True(t, outcome.changed)
	require.Equal(t, int64(42), f.removedLinkID)
}

func TestModelUndoKeyReopensLastCloseAndConsumesHistory(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, ShortID: "abc4", Status: "closed", ClosedReason: &done, Revision: 4},
		writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 5}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	m := initialModel(Options{})
	m.api = c
	m.view = viewList
	m.projectsByID[7] = "example-project"
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: f.issue, revision: 4})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	require.NotNil(t, cmd)
	m = updated.(Model)
	result := cmd()
	updated, _ = m.Update(result)
	m = updated.(Model)
	require.Empty(t, m.undoHistory.entries)
	require.Equal(t, 1, f.reopenCalls)
	require.Contains(t, m.toast.text, "example-project#abc4")
}

func TestModelUndoKeySkipsConflictingEntry(t *testing.T) {
	done, other := "done", "wontfix"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, ShortID: "abc4", Status: "closed", ClosedReason: &other, Revision: 4},
		writeResp: &tuiclient.MutationResp{Changed: true, Issue: &tuiclient.Issue{Priority: new(int64(2))}}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.view = viewDetail
	m.undoHistory.push(undoEntry{kind: "priority.set", uid: uid, projectID: 7, instanceUID: "instance-1",
		before: tuiclient.Issue{Priority: new(int64(2))}, after: f.issue, revision: 4})
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: tuiclient.Issue{Status: "closed", ClosedReason: &done}, revision: 4})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	require.NotNil(t, cmd)
	m = updated.(Model)
	updated, _ = m.Update(cmd())
	m = updated.(Model)
	require.Len(t, m.undoHistory.entries, 1)
	require.Equal(t, 0, f.reopenCalls)
	require.Contains(t, m.toast.text, "skipped")
	updated, cmd = m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	require.NotNil(t, cmd)
	updated, _ = updated.(Model).Update(cmd())
	require.Empty(t, updated.(Model).undoHistory.entries)
}

func TestModelUndoReopenOpensDoneEvidenceForm(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, ShortID: "abc4", Status: "open", Revision: 5}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.view = viewList
	m.closeRequiresEvidence = true
	m.undoHistory.push(undoEntry{kind: "reopen", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "closed", ClosedReason: &done, Revision: 4}, after: f.issue, revision: 5})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	require.NotNil(t, cmd)
	updated, _ = updated.(Model).Update(cmd())
	m = updated.(Model)
	require.Equal(t, inputCloseForm, m.input.kind)
	require.Equal(t, "done", m.input.fieldValue(fieldCloseReason))
	require.Equal(t, uid, m.input.target.issueShortID)
	require.Len(t, m.undoHistory.entries, 1)
}

func TestModelUndoReopenSubmitsExistingEvidenceForm(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, ShortID: "abc4", Status: "open", Revision: 5},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 6}, Changed: true}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.view = viewList
	m.closeRequiresEvidence = true
	m.undoHistory.push(undoEntry{kind: "reopen", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "closed", ClosedReason: &done, Revision: 4}, after: f.issue, revision: 5})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	updated, _ = updated.(Model).Update(cmd())
	m = updated.(Model)
	m.input.field(fieldCloseMessage).area.SetValue("Completed after review")
	m.input.field(fieldEvidenceValue).input.SetValue("abc123")
	m, cmd = m.commitFormInput(inputCloseForm)
	require.NotNil(t, cmd)
	updated, _ = m.Update(cmd())
	m = updated.(Model)
	require.Equal(t, inputNone, m.input.kind)
	require.Empty(t, m.undoHistory.entries)
}

func TestModelCancelUndoEvidenceFormKeepsEntry(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{kind: "reopen"})
	m = m.openUndoCloseForm()
	m, _ = m.cancelInput()
	require.Equal(t, inputNone, m.input.kind)
	require.Zero(t, m.undoCloseEntryID)
	require.Len(t, m.undoHistory.entries, 1)
}

func TestModelFooterOffersUndoOnlyWhenHistoryExists(t *testing.T) {
	m := initialModel(Options{})
	m.view = viewList
	m.width, m.height = 100, 35
	m.list.loading = false
	m.list.issues = []tuiclient.Issue{{UID: "01JZ0000000000000000000001", ShortID: "abc4", Title: "Example", Status: "open"}}
	without := m.View().Content
	require.NotContains(t, stripANSI(without), "u undo")
	m.undoHistory.push(undoEntry{kind: "close"})
	with := m.View().Content
	require.Contains(t, stripANSI(with), "u undo")
}

func TestUndoClientDefinitiveRefusalKeepsHistory(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		closeErr: &tuiclient.APIError{Status: 403, Code: "forbidden", Message: "cannot close"}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "bob")
	require.Error(t, err)
	require.NotNil(t, undoAttemptOf(resp))
	require.False(t, undoAttemptOf(resp).unknown)
	m := initialModel(Options{})
	m.api = c
	m.undoHistory.push(undoEntry{kind: "owner.assign"})
	updated, _ := m.Update(mutationDoneMsg{origin: "detail", kind: "close", resp: resp, err: err})
	require.Len(t, updated.(Model).undoHistory.entries, 1)
}

func TestUndoClientTransportFailureClearsHistory(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		closeErr: context.DeadlineExceeded}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "bob")
	require.Error(t, err)
	require.True(t, undoAttemptOf(resp).unknown)
	m := initialModel(Options{})
	m.api = c
	m.undoHistory.push(undoEntry{kind: "owner.assign"})
	updated, _ := m.Update(mutationDoneMsg{origin: "detail", kind: "close", resp: resp, err: err})
	require.Empty(t, updated.(Model).undoHistory.entries)
}

func TestUndoClientRefusesChangedPrincipal(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{authActor: "alice", issue: tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 3},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4}, Changed: true}}
	c := newConnectedUndoClient(t, f)
	resp, err := c.Close(t.Context(), 7, "abc4", "alice")
	require.NoError(t, err)
	entry := *undoAttemptOf(resp).entry
	undoAttemptOf(resp).complete()
	f.issue = *f.closeResp.Issue
	f.authActor = "mallory"
	out := c.undo(t.Context(), entry, undoOptions{})
	require.Contains(t, out.conflict, "principal")
	require.Equal(t, 0, f.reopenCalls)
}

func TestUndoClientAlreadyRestoredConsumesEntryWithoutWrite(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 5}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.view = viewList
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: tuiclient.Issue{Status: "closed", ClosedReason: &done}, revision: 4})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	updated, _ = updated.(Model).Update(cmd())
	require.Empty(t, updated.(Model).undoHistory.entries)
	require.Equal(t, 0, f.reopenCalls)
}

func TestUndoHistoryDoesNotRebaseUnexpectedRevision(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", revision: 4})
	m.rebaseUndoRevisions(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", kind: "close", before: tuiclient.Issue{Revision: 4}},
		&tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 99}})
	require.Equal(t, int64(4), m.undoHistory.entries[0].revision)
}

func TestUndoClientNoopInverseReadbackConsumesRestoredEntry(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4},
		reopenAfter: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 5},
		writeResp:   &tuiclient.MutationResp{Changed: false}}
	entry := undoEntry{kind: "close", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: f.issue, revision: 4}
	out := newConnectedUndoClient(t, f).undo(t.Context(), entry, undoOptions{})
	require.NoError(t, out.err)
	require.True(t, out.already)
	require.False(t, out.changed)
	require.Equal(t, 1, f.reopenCalls)
}

func TestModelChangedPrincipalClearsUndoHistory(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{kind: "close"})
	entryID := m.undoHistory.entries[0].id
	out := undoOutcome{conflict: "daemon principal changed"}
	updated, _ := m.Update(undoDoneMsg{entryID: entryID, outcome: out})
	require.Empty(t, updated.(Model).undoHistory.entries)
}

func TestModelChangedPrincipalClosesUndoEvidenceForm(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{kind: "reopen"})
	m = m.openUndoCloseForm()
	entryID, formGen := m.undoCloseEntryID, m.input.formGen
	updated, _ := m.Update(undoDoneMsg{entryID: entryID, formGen: formGen,
		outcome: undoOutcome{conflict: "daemon principal changed"}})
	m = updated.(Model)
	require.Empty(t, m.undoHistory.entries)
	require.Equal(t, inputNone, m.input.kind)
	require.Zero(t, m.undoCloseEntryID)
}

func TestModelCapabilityRefreshClearsHistoryForChangedPrincipal(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{kind: "close", auth: tuiclient.AuthInfo{Actor: "alice"}})
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{Actor: "bob"}})
	require.Empty(t, m.undoHistory.entries)
	require.Contains(t, m.undoHistory.boundary, "principal")
}

func TestModelDaemonSwitchClearsHistoryAndLateCompletion(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "open"},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: "01JZ0000000000000000000001", ProjectID: 7, Status: "closed"}, Changed: true}}
	oldClient := newConnectedUndoClient(t, f)
	m := initialModel(Options{})
	m.api = oldClient
	m.connGen = 1
	m.undoHistory.push(undoEntry{kind: "owner.assign"})
	m.undoInFlight = true
	resp, err := oldClient.Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err)
	m, _ = m.installDaemonConnection(daemonConnection{api: tuiclient.NewClient("http://daemon.example", nil), init: bootInit{view: viewEmpty}})
	require.Empty(t, m.undoHistory.entries)
	require.False(t, m.undoInFlight)
	updated, _ := m.Update(mutationDoneMsg{connGen: 1, origin: "detail", kind: "close", resp: resp})
	m = updated.(Model)
	require.Empty(t, m.undoHistory.entries)
	_, err = oldClient.Close(t.Context(), 7, "abc4", "bob")
	require.NoError(t, err, "late old completion must release the old client")
}

func TestModelDropsListFetchDispatchedBeforeUndo(t *testing.T) {
	m := initialModel(Options{})
	m.view = viewList
	m.scope = scope{projectID: 7}
	m.list.loading = false
	m.list.issues = []tuiclient.Issue{{UID: "issue-a", Status: "open", Title: "corrected"}}
	m.mutationEpoch = 1
	old := initialFetchMsg{dispatchKey: cacheKey{projectID: 7, limit: queueFetchLimit}, epochSet: true, epoch: 0,
		issues: []tuiclient.Issue{{UID: "issue-a", Status: "closed", Title: "stale"}}}
	updated, _ := m.Update(old)
	require.Equal(t, "corrected", updated.(Model).list.issues[0].Title)
}

func TestModelUndoRefreshesVisibleDetailImmediately(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	m := initialModel(Options{})
	m.view = viewDetail
	m.detail.issue = &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4}
	m.detail.scopePID = 7
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, revision: 4,
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: *m.detail.issue})
	entryID := m.undoHistory.entries[0].id
	updated, _ := m.Update(undoDoneMsg{entryID: entryID,
		outcome: undoOutcome{changed: true, resp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 5}, Changed: true}}})
	m = updated.(Model)
	require.Equal(t, "open", m.detail.issue.Status)
	require.Empty(t, m.undoHistory.entries)
}

func TestUndoHistoryRebasesInterleavedSameIssueEntries(t *testing.T) {
	m := initialModel(Options{})
	m.undoHistory.push(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", revision: 4})
	m.undoHistory.push(undoEntry{uid: "issue-b", projectID: 7, instanceUID: "instance-1", revision: 2})
	m.rebaseUndoRevisions(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", kind: "close",
		before: tuiclient.Issue{Revision: 4}, revision: 5}, &tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 6}})
	require.Equal(t, int64(6), m.undoHistory.entries[0].revision)
	require.Equal(t, int64(2), m.undoHistory.entries[1].revision)
}

func TestModelUndoDefinitiveRefusalKeepsEntry(t *testing.T) {
	done := "done"
	uid := "01JZ0000000000000000000001"
	f := &undoTestAPI{issue: tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done, Revision: 4},
		reopenErr: &tuiclient.APIError{Status: 403, Code: "forbidden", Message: "cannot reopen"}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.view = viewList
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: f.issue, revision: 4})
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	updated, _ = updated.(Model).Update(cmd())
	require.Len(t, updated.(Model).undoHistory.entries, 1)
}

func TestModelUndoRejectsOldDetailResultAfterCorrection(t *testing.T) {
	// Represent a detail request dispatched before the correction.
	oldRequestSeq := nextDetailFetchRequestSeq.Add(1)
	done := "done"
	uid := "01JZ0000000000000000000001"
	m := initialModel(Options{})
	m.view = viewDetail
	m.detail.gen = 8
	m.detail.scopePID = 7
	m.detail.issue = &tuiclient.Issue{UID: uid, ProjectID: 7, ShortID: "abc4", Status: "closed", ClosedReason: &done, Revision: 4}
	m.undoHistory.push(undoEntry{kind: "close", uid: uid, projectID: 7, revision: 4,
		before: tuiclient.Issue{Status: "open", Revision: 3}, after: *m.detail.issue})
	updated, _ := m.Update(undoDoneMsg{entryID: m.undoHistory.entries[0].id,
		outcome: undoOutcome{changed: true, resp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "open", Revision: 5}, Changed: true}}})
	m = updated.(Model)
	old := detailFetchedMsg{gen: 8, requestSeq: oldRequestSeq,
		issue: &tuiclient.Issue{UID: uid, ProjectID: 7, Status: "closed", ClosedReason: &done}}
	updated, _ = m.Update(old)
	require.Equal(t, "open", updated.(Model).detail.issue.Status)
}

func (f *undoTestAPI) ListIssues(context.Context, int64, tuiclient.ListFilter) ([]tuiclient.Issue, error) {
	return []tuiclient.Issue{f.issue}, nil
}

func TestModelReplacesListFetchDispatchedBeforeMutation(t *testing.T) {
	for _, initial := range []bool{true, false} {
		t.Run(map[bool]string{true: "initial", false: "refetch"}[initial], func(t *testing.T) {
			f := &undoTestAPI{issue: tuiclient.Issue{UID: "issue-a", ProjectID: 7, Status: "closed"}}
			m := initialModel(Options{})
			m.api = newConnectedUndoClient(t, f)
			m.view = viewDetail
			m.scope = scope{projectID: 7}
			m.mutationEpoch = 1
			key := m.currentCacheKey()
			var stale tea.Msg = initialFetchMsg{dispatchKey: key, epochSet: true, epoch: 0}
			if !initial {
				stale = refetchedMsg{dispatchKey: key, epochSet: true, epoch: 0}
			}
			updated, cmd := m.Update(stale)
			require.NotNil(t, cmd, "discarded fetch must schedule a replacement without SSE")
			updated, _ = updated.(Model).Update(cmd())
			m = updated.(Model)
			require.False(t, m.list.loading)
			require.Len(t, m.list.issues, 1)
			require.Equal(t, "closed", m.list.issues[0].Status)
		})
	}
}

func TestUndoClientReusesConnectionIdentityForWrites(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "issue-a", ProjectID: 7, Status: "open"},
		closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed"}, Changed: true}}
	m := initialModel(Options{})
	m.api = newUndoClient(f)
	msg := m.fetchAuthCapabilities()()
	m, _ = m.handleAuthCapabilities(msg.(authCapabilitiesMsg))
	resp, err := m.api.Close(t.Context(), 7, "abc4", "alice")
	require.NoError(t, err)
	require.Equal(t, "instance-1", undoAttemptOf(resp).entry.instanceUID)
	require.Equal(t, 1, f.instanceCalls, "write must reuse the connection's identity request")
}

func newConnectedUndoClient(t *testing.T, base KataAPI) *undoClient {
	t.Helper()
	m := initialModel(Options{})
	c := newUndoClient(base)
	m.api = c
	msg := m.fetchAuthCapabilities()().(authCapabilitiesMsg)
	require.NoError(t, msg.err)
	_, _ = m.handleAuthCapabilities(msg)
	return c
}

func TestModelUndoEvidenceConflictSkipsEntry(t *testing.T) {
	f := &undoTestAPI{issue: tuiclient.Issue{UID: "issue-a", ProjectID: 7,
		Status: "closed", ClosedReason: new("wontfix"), Revision: 6}}
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, f)
	m.undoHistory.push(undoEntry{kind: "priority.set"})
	m.undoHistory.push(undoEntry{kind: "reopen", uid: "issue-a", projectID: 7,
		instanceUID: "instance-1", revision: 5,
		before: tuiclient.Issue{Status: "closed", ClosedReason: new("done")}, after: tuiclient.Issue{Status: "open"}})
	m = m.openUndoCloseForm()
	m, cmd := m.dispatchUndoEvidenceClose(tuiclient.CloseInput{Reason: "done", Message: "Completed work"})
	updated, _ := m.Update(cmd())
	m = updated.(Model)
	require.Equal(t, closeRepeatedMessage, m.input.err)
	require.Len(t, m.undoHistory.entries, 1)
	require.Equal(t, "priority.set", m.undoHistory.entries[0].kind)
	require.Contains(t, m.toast.text, "skipped")
}

func TestUndoClientQueuedWriteRespectsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &undoTestAPI{issue: tuiclient.Issue{UID: "issue-a", ProjectID: 7, Status: "open"},
			closeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed"}, Changed: true}}
		c := newConnectedUndoClient(t, f)
		first, err := c.Close(t.Context(), 7, "abc4", "alice")
		require.NoError(t, err)
		defer undoAttemptOf(first).complete()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := c.Close(ctx, 7, "def4", "alice")
			result <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		require.Equal(t, 1, f.closeCalls)
	})
}

func TestUndoClientPreservesWaitingWriteOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &undoTestAPI{issue: tuiclient.Issue{UID: "issue-a", ProjectID: 7, Status: "open"},
			writeResp: &tuiclient.MutationResp{Issue: &tuiclient.Issue{Status: "closed"}, Changed: true}}
		c := newConnectedUndoClient(t, f)
		first, err := c.SetPriority(t.Context(), 7, "abc4", new(int64(1)), "alice")
		require.NoError(t, err)
		results := make(chan error, 2)
		for _, priority := range []int64{2, 3} {
			go func() {
				resp, err := c.SetPriority(t.Context(), 7, "abc4", &priority, "alice")
				if resp != nil {
					undoAttemptOf(resp).complete()
				}
				results <- err
			}()
			synctest.Wait()
		}
		undoAttemptOf(first).complete()
		require.NoError(t, <-results)
		require.NoError(t, <-results)
		require.Equal(t, []*int64{new(int64(1)), new(int64(2)), new(int64(3))}, f.priorities)
	})
}

// A body undo the daemon refuses because another client edited the body in
// the meantime is reported as a changed body, not as a raw API error.
func TestUndoClientBodyRefusedByContentRevisionSaysBodyChanged(t *testing.T) {
	uid := "01JZ0000000000000000000001"
	current := tuiclient.Issue{UID: uid, ProjectID: 7, Body: "after", Revision: 4}
	entry := undoEntry{kind: "body.edit", uid: uid, projectID: 7, revision: 4, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Body: "before"}, after: tuiclient.Issue{Body: "after"}}
	f := &undoTestAPI{issue: current, bodyErr: &tuiclient.APIError{Status: http.StatusPreconditionFailed, Code: "revision_conflict"}}
	outcome := newConnectedUndoClient(t, f).undo(t.Context(), entry, undoOptions{})
	require.NoError(t, outcome.err)
	require.False(t, outcome.changed)
	require.Equal(t, "issue body changed since the action", outcome.conflict)
}

func TestUndoClientRevisionOnlyChangeUsesGenericConflictMessage(t *testing.T) {
	uid := "01JZ0000000000000000000002"
	p1, p2, p3 := int64(1), int64(2), int64(3)
	entry := undoEntry{
		kind: "priority.set", uid: uid, projectID: 7, revision: 4, instanceUID: "instance-1", actor: "bob",
		before: tuiclient.Issue{Priority: &p1}, after: tuiclient.Issue{Priority: &p2},
	}

	// Only revision moved (e.g. another issue linked to this one): report generic issue change.
	revOnly := newConnectedUndoClient(t, &undoTestAPI{
		issue: tuiclient.Issue{UID: uid, ProjectID: 7, Priority: &p2, Revision: 5},
	}).undo(t.Context(), entry, undoOptions{})
	require.NoError(t, revOnly.err)
	require.False(t, revOnly.changed)
	require.Equal(t, "issue changed since the action", revOnly.conflict)

	// Priority itself changed: preserve field-specific conflict message.
	fieldChanged := newConnectedUndoClient(t, &undoTestAPI{
		issue: tuiclient.Issue{UID: uid, ProjectID: 7, Priority: &p3, Revision: 5},
	}).undo(t.Context(), entry, undoOptions{})
	require.NoError(t, fieldChanged.err)
	require.False(t, fieldChanged.changed)
	require.Equal(t, "issue priority changed since the action", fieldChanged.conflict)
}

func TestUndoHistoryRebasesRevisionAdvancingPriorityLabelAndLinkEntries(t *testing.T) {
	for _, kind := range []string{"priority.set", "label.add", "label.remove", "link.add"} {
		t.Run(kind+"/new-daemon", func(t *testing.T) {
			m := initialModel(Options{})
			m.undoHistory.push(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", revision: 4})
			m.rebaseUndoRevisions(
				undoEntry{
					uid: "issue-a", projectID: 7, instanceUID: "instance-1", kind: kind,
					before: tuiclient.Issue{Revision: 4}, after: tuiclient.Issue{Revision: 5}, revision: 5,
				},
				&tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 6}},
			)
			require.Equal(t, int64(6), m.undoHistory.entries[0].revision)
		})

		t.Run(kind+"/old-daemon-concurrent-jump", func(t *testing.T) {
			// A concurrent revision jump on an older daemon must not rebase.
			m := initialModel(Options{})
			m.undoHistory.push(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", revision: 4})
			m.rebaseUndoRevisions(
				undoEntry{
					uid: "issue-a", projectID: 7, instanceUID: "instance-1", kind: kind,
					before: tuiclient.Issue{Revision: 4}, after: tuiclient.Issue{Revision: 4}, revision: 4,
				},
				&tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 5}},
			)
			require.Equal(t, int64(4), m.undoHistory.entries[0].revision)
		})

		t.Run(kind+"/unexpected-jump", func(t *testing.T) {
			m := initialModel(Options{})
			m.undoHistory.push(undoEntry{uid: "issue-a", projectID: 7, instanceUID: "instance-1", revision: 4})
			m.rebaseUndoRevisions(
				undoEntry{
					uid: "issue-a", projectID: 7, instanceUID: "instance-1", kind: kind,
					before: tuiclient.Issue{Revision: 4}, after: tuiclient.Issue{Revision: 5}, revision: 5,
				},
				&tuiclient.MutationResp{Issue: &tuiclient.Issue{Revision: 7}},
			)
			require.Equal(t, int64(4), m.undoHistory.entries[0].revision)
		})
	}
}
