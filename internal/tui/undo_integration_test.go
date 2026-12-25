package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCommentFormPreventsUndoingEarlierEdit(t *testing.T) {
	for _, kind := range []string{"plain", "reply"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			base := NewClient(env.URL, env.HTTP)
			project, err := base.EnsureProject(ctx, "example:project", "alice")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Example", Body: "before", Author: "alice",
			})
			require.NoError(t, err)
			_, err = base.AddComment(ctx, project.ID, issue.UID, "Original finding", "alice")
			require.NoError(t, err)
			comments, err := base.ListComments(ctx, project.ID, issue.UID)
			require.NoError(t, err)
			require.Len(t, comments, 1)

			client := newConnectedUndoClient(t, base)
			m := initialModel(Options{})
			m.api = client
			m.view = viewDetail
			m.list.actor = "alice"
			m.detail = detailModel{scopePID: project.ID, activeTab: tabComments,
				issue: &Issue{UID: issue.UID, ShortID: issue.ShortID, Status: "open"}, comments: comments}
			edited, err := client.EditBody(ctx, project.ID, issue.UID, "after", "alice", nil)
			require.NoError(t, err)
			updated, _ := m.Update(mutationDoneMsg{resp: edited})
			m = updated.(Model)
			require.Len(t, m.undoHistory.entries, 1)
			if kind == "plain" {
				m = m.openCommentForm()
			} else {
				m = m.openTypedReplyForm(kind)
			}
			m.input.fields[0].area.SetValue("Follow-up finding")
			m, cmd := m.commitFormInput(inputCommentForm)
			require.NotNil(t, cmd)
			result := cmd().(mutationDoneMsg)
			require.NoError(t, result.err)
			updated, _ = m.Update(result)
			m = updated.(Model)
			require.Equal(t, inputNone, m.input.kind)
			comments, err = base.ListComments(ctx, project.ID, issue.UID)
			require.NoError(t, err)
			require.Len(t, comments, 2)
			require.Equal(t, "Follow-up finding", comments[1].Body)
			if kind == "reply" {
				require.NotNil(t, comments[1].Reply)
				require.Equal(t, comments[0].UID, comments[1].Reply.UID)
			}

			updated, cmd = m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
			m = updated.(Model)
			require.NotNil(t, cmd)
			if m.undoInFlight {
				updated, _ = m.Update(cmd())
				m = updated.(Model)
			}
			current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "after", current.Body, "Undo must stop at the newly added comment")
			require.Contains(t, m.toast.text, "nothing to undo: comment addition cannot be undone")
		})
	}
}

func TestTypedReplyPreflightFailurePreservesUndo(t *testing.T) {
	for _, failure := range []string{"old daemon", "health transport", "health server", "comment transport"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			project, err := env.DB.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Example", Body: "before", Author: "alice",
			})
			require.NoError(t, err)
			transport := env.HTTP.Transport
			if transport == nil {
				transport = http.DefaultTransport
			}
			var commentPosts atomic.Int32
			// Only the reply's preflight sees the broken health probe; the
			// later undo is a guarded save and needs a readable version.
			var healthBroken atomic.Bool
			transportErr := errors.New("request transport failed")
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/health" && (failure == "old daemon" || healthBroken.Load()) {
					switch failure {
					case "old daemon":
						return &http.Response{StatusCode: http.StatusOK, Request: r,
							Header: http.Header{"Content-Type": {"application/json"}},
							Body:   io.NopCloser(strings.NewReader(`{"ok":true,"api_schema_version":"0.27.0"}`))}, nil
					case "health transport":
						return nil, transportErr
					case "health server":
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: r,
							Header: http.Header{"Content-Type": {"application/json"}},
							Body:   io.NopCloser(strings.NewReader(`{"error":{"code":"unavailable","message":"health unavailable"}}`))}, nil
					}
				}
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
					commentPosts.Add(1)
					return nil, transportErr
				}
				return transport.RoundTrip(r)
			})}
			client := newConnectedUndoClient(t, NewClient(env.URL, hc))
			m := initialModel(Options{})
			m.api = client
			m.view = viewList
			edited, err := client.EditBody(ctx, project.ID, issue.UID, "after", "alice", nil)
			require.NoError(t, err)
			updated, _ := m.Update(mutationDoneMsg{resp: edited})
			m = updated.(Model)
			healthBroken.Store(true)
			response, err := client.AddCommentReply(ctx, project.ID, issue.UID, "Reply", "alice", "c:abcdef", "reply", false, "reply-key")
			healthBroken.Store(false)
			require.Error(t, err)
			if failure == "health transport" || failure == "comment transport" {
				require.ErrorIs(t, err, transportErr)
			}
			updated, _ = m.Update(mutationDoneMsg{resp: response, err: err})
			m = updated.(Model)
			updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
			m = updated.(Model)
			require.NotNil(t, cmd)
			if m.undoInFlight {
				updated, _ = m.Update(cmd())
				m = updated.(Model)
			}
			current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			if failure == "comment transport" {
				require.Equal(t, int32(1), commentPosts.Load())
				require.Equal(t, "after", current.Body)
				require.Contains(t, m.toast.text, "previous action's outcome is unknown")
			} else {
				require.Zero(t, commentPosts.Load(), "the reply failed before its write request")
				require.Equal(t, "before", current.Body, "Undo must still restore the earlier edit")
				require.Contains(t, m.toast.text, "undid body.edit")
			}
		})
	}
}

func TestUndoClientRealDaemonCloseAndParentLink(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Parent", Author: "alice"})
	require.NoError(t, err)
	child, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Child", Author: "alice"})
	require.NoError(t, err)
	client := newConnectedUndoClient(t, NewClient(env.URL, env.HTTP))

	closed, err := client.Close(ctx, project.ID, child.UID, "alice")
	require.NoError(t, err)
	require.NotNil(t, closed.undo.entry)
	closed.undo.complete()
	closeOutcome := client.undo(ctx, *closed.undo.entry, undoOptions{})
	require.NoError(t, closeOutcome.err)
	require.True(t, closeOutcome.changed)
	closeOutcome.attempt.complete()
	reopened, err := env.DB.IssueByUID(ctx, child.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "open", reopened.Status)

	linked, err := client.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: parent.UID}, "alice")
	require.NoError(t, err)
	require.NotNil(t, linked.undo.entry)
	require.NotNil(t, linked.undo.entry.link)
	require.Positive(t, linked.undo.entry.link.ID)
	linked.undo.complete()
	linkOutcome := client.undo(ctx, *linked.undo.entry, undoOptions{})
	require.NoError(t, linkOutcome.err)
	require.True(t, linkOutcome.changed)
	linkOutcome.attempt.complete()
	links, err := client.ListLinks(ctx, project.ID, child.UID)
	require.NoError(t, err)
	require.Empty(t, links)
}

func TestModelRealDaemonReplaceParentAndUndo(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	oldParent, newParent, child := create("Old parent"), create("New parent"), create("Child")
	client := newConnectedUndoClient(t, NewClient(env.URL, env.HTTP))
	m := initialModel(Options{})
	m.api = client
	m.view = viewDetail
	m.projectsByID = map[int64]string{project.ID: project.Name}
	priority := int64(1)
	edited, err := client.SetPriority(ctx, project.ID, oldParent.UID, &priority, "alice")
	require.NoError(t, err)
	m = recordMutation(m, edited)
	linked, err := client.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: oldParent.UID}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, linked)
	parentUID := func() string {
		detail, err := client.GetIssueDetail(ctx, project.ID, child.UID)
		require.NoError(t, err)
		require.NotNil(t, detail.Parent)
		return detail.Parent.UID
	}

	detail, err := client.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	m.detail.issue, m.detail.parent = detail.Issue, detail.Parent
	m.detail.scopePID, m.detail.actor = project.ID, "alice"
	m, cmd := updateModel(m, runeKey('p'))
	require.NotNil(t, cmd)
	m, _ = updateModel(m, cmd())
	for _, r := range newParent.ShortID {
		m, _ = updateModel(m, runeKey(r))
	}
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, cmd, "nothing is written until the user confirms")
	view := stripANSI(m.renderActiveConfirmModal())
	require.Contains(t, view, "#"+oldParent.ShortID)
	require.Contains(t, view, "#"+newParent.ShortID)

	m, cmd = updateModel(m, runeKey('y'))
	require.NotNil(t, cmd)
	m, _ = updateModel(m, cmd())
	require.Equal(t, newParent.UID, parentUID())

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")
	require.Equal(t, oldParent.UID, parentUID())

	// The restored link has a new ID; the older entry must still undo it.
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")
	detail, err = client.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	require.Nil(t, detail.Parent)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
}

// reparentingAPI lets another client move the issue just before a write lands.
type reparentingAPI struct {
	*Client
	before func()
}

func (a *reparentingAPI) AddLink(ctx context.Context, projectID int64, ref string, body LinkBody, actor string) (*MutationResp, error) {
	if a.before != nil {
		a.before()
		a.before = nil
	}
	return a.Client.AddLink(ctx, projectID, ref, body, actor)
}

func TestModelRealDaemonReplaceParentKeepsConcurrentChange(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	first, second, other, child := create("First"), create("Second"), create("Other"), create("Child")
	base := NewClient(env.URL, env.HTTP)
	api := &reparentingAPI{Client: base}
	client := newConnectedUndoClient(t, api)
	_, err = base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: first.UID}, "alice")
	require.NoError(t, err)
	otherClientMoves := func(to db.Issue) {
		_, err := base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: to.UID, Replace: true}, "bob")
		require.NoError(t, err)
	}
	read := func() *IssueDetail {
		detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
		require.NoError(t, err)
		require.NotNil(t, detail.Parent)
		return detail
	}
	m := initialModel(Options{})
	m.api = client
	m.view = viewDetail
	m.projectsByID = map[int64]string{project.ID: project.Name}
	m.detail.scopePID, m.detail.actor = project.ID, "alice"
	replaceWith := func(ref string) tea.Cmd {
		detail := read()
		m.detail.issue, m.detail.parent = detail.Issue, detail.Parent
		var cmd tea.Cmd
		m, cmd = updateModel(m, runeKey('p'))
		m, _ = updateModel(m, cmd())
		for _, r := range ref {
			m, _ = updateModel(m, runeKey(r))
		}
		m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		return cmd
	}

	// Retyping the current parent asks nothing and changes nothing.
	cmd := replaceWith(first.ShortID)
	require.NotNil(t, cmd)
	require.Equal(t, modalNone, m.modal)
	m, _ = updateModel(m, cmd())
	require.Equal(t, first.UID, read().Parent.UID)

	require.Nil(t, replaceWith(second.ShortID))
	otherClientMoves(other)
	m, cmd = updateModel(m, runeKey('y'))
	require.NotNil(t, cmd)
	m, _ = updateModel(m, cmd())
	require.Equal(t, other.UID, read().Parent.UID)
	require.NotEmpty(t, m.input.err)
	m.input = inputState{}

	require.Nil(t, replaceWith(second.ShortID))
	m, cmd = updateModel(m, runeKey('y'))
	m, _ = updateModel(m, cmd())
	require.Equal(t, second.UID, read().Parent.UID)

	// The other client moves the issue between undo's check and its write.
	api.before = func() { otherClientMoves(first) }
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "issue changed since the action")
	require.Equal(t, first.UID, read().Parent.UID)
}

func TestModelRealDaemonUndoParentSwapThenReplaceBeforeRefresh(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	first, second, third, child := create("First"), create("Second"), create("Third"), create("Child")
	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)
	_, err = base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: first.UID}, "alice")
	require.NoError(t, err)
	read := func() *IssueDetail {
		detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
		require.NoError(t, err)
		require.NotNil(t, detail.Parent)
		return detail
	}
	m := initialModel(Options{})
	m.api = client
	m.view = viewDetail
	m.projectsByID = map[int64]string{project.ID: project.Name}
	m.detail.scopePID, m.detail.actor = project.ID, "alice"
	replaceWith := func(ref string) {
		var cmd tea.Cmd
		m, cmd = updateModel(m, runeKey('p'))
		m, _ = updateModel(m, cmd())
		for _, r := range ref {
			m, _ = updateModel(m, runeKey(r))
		}
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m, cmd = updateModel(m, runeKey('y'))
		require.NotNil(t, cmd)
		m, _ = updateModel(m, cmd())
	}

	priority := int64(1)
	resp, err := client.SetPriority(ctx, project.ID, child.UID, &priority, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)
	detail := read()
	m.detail.issue, m.detail.parent = detail.Issue, detail.Parent
	replaceWith(second.ShortID)
	require.Equal(t, second.UID, read().Parent.UID)

	// The view has refreshed after the swap, then undo's refresh is still pending.
	detail = read()
	m.detail.issue, m.detail.parent = detail.Issue, detail.Parent
	m = runUndoKey(t, m)
	require.Equal(t, first.UID, read().Parent.UID)

	replaceWith(third.ShortID)
	require.Equal(t, first.UID, read().Parent.UID, "a confirmation naming the old parent must not write")

	// A second undo must not make the stale parent look current.
	m.input = inputState{}
	m = runUndoKey(t, m)
	require.Nil(t, read().Issue.Priority)
	replaceWith(third.ShortID)
	require.Equal(t, first.UID, read().Parent.UID, "a confirmation naming the old parent must not write")
}

func TestModelRealDaemonUndoParentAddKeepsConcurrentRemoval(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	first, second, child := create("First"), create("Second"), create("Child")
	base := NewClient(env.URL, env.HTTP)
	api := &reparentingAPI{Client: base}
	client := newConnectedUndoClient(t, api)
	seeded, err := base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: first.UID}, "alice")
	require.NoError(t, err)
	m := initialModel(Options{})
	m.api = client
	m.view = viewList

	api.before = func() {
		_, err := base.RemoveLink(ctx, project.ID, child.UID, seeded.Link.ID, "bob")
		require.NoError(t, err)
	}
	added, err := client.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: second.UID}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, added)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")
	detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	require.Nil(t, detail.Parent)
}

func TestModelRealDaemonUndoParentSwapDropsUnavailableParent(t *testing.T) {
	for _, gone := range []string{"deleted", "archived"} {
		t.Run(gone, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			project, err := env.DB.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			parents, err := env.DB.CreateProject(ctx, "parent-project")
			require.NoError(t, err)
			create := issueCreator(t, env)
			first := create(parents.ID, "First")
			second, child, unrelated := create(project.ID, "Second"), create(project.ID, "Child"), create(project.ID, "Unrelated")
			base := NewClient(env.URL, env.HTTP)
			client := newConnectedUndoClient(t, base)
			_, err = base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: first.UID}, "alice")
			require.NoError(t, err)
			m := initialModel(Options{})
			m.api = client
			m.view = viewList
			priority := int64(1)
			edited, err := client.SetPriority(ctx, project.ID, unrelated.UID, &priority, "alice")
			require.NoError(t, err)
			m = recordMutation(m, edited)
			detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
			require.NoError(t, err)
			swapped, err := client.AddLink(ctx, project.ID, child.UID, LinkBody{
				Type: "parent", ToRef: second.UID, Replace: true, IfMatchRevision: detail.Issue.Revision,
			}, "alice")
			require.NoError(t, err)
			m = recordMutation(m, swapped)

			if gone == "deleted" {
				_, _, _, err = env.DB.SoftDeleteIssue(ctx, first.ID, "bob", "example reason")
			} else {
				_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: parents.ID, Actor: "bob", Force: true})
			}
			require.NoError(t, err)

			m = runUndoKey(t, m)
			require.Contains(t, m.toast.text, "previous parent is no longer available")
			m = runUndoKey(t, m)
			require.Contains(t, m.toast.text, "undid priority.set")
		})
	}
}

func TestUndoClientRealDaemonScopedReopenRequiresEvidence(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Assigned work", Author: "alice"})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "alice", "", nil)
	require.NoError(t, err)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{ //nolint:gosec // Deterministic test credential.
		PlaintextToken: "scoped-undo-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issue.UID},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	transport := env.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Header.Set("Authorization", "Bearer scoped-undo-token")
		return transport.RoundTrip(clone)
	})}
	client := newConnectedUndoClient(t, NewClient(env.URL, hc))
	reopened, err := client.Reopen(ctx, project.ID, issue.UID, "worker-a")
	require.NoError(t, err)
	require.NotNil(t, reopened.undo.entry)
	reopened.undo.complete()
	entry := *reopened.undo.entry
	preflight := client.undo(ctx, entry, undoOptions{evidenceRequired: true})
	require.True(t, preflight.needsEvidence)
	require.False(t, preflight.changed)
	preflight.attempt.complete()
	outcome := client.undo(ctx, entry, undoOptions{evidenceRequired: true, evidence: &CloseInput{Actor: "worker-a", Reason: "done",
		Message:  "Completed the assigned work and verified it.",
		Evidence: []api.Evidence{{Type: api.EvidenceTest, Command: "go test ./internal/tui"}},
	}})
	require.NoError(t, outcome.err)
	require.True(t, outcome.changed)
	outcome.attempt.complete()
	closed, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", closed.Status)
}

func TestUndoClientRealDaemonBodyConflictWithoutRevisionChange(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example", Body: "before", Author: "alice"})
	require.NoError(t, err)
	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)
	edited, err := client.EditBody(ctx, project.ID, issue.UID, "after", "alice", nil)
	require.NoError(t, err)
	require.NotNil(t, edited.undo.entry)
	entry := *edited.undo.entry
	edited.undo.complete()
	external, err := base.EditBody(ctx, project.ID, issue.UID, "someone else's text", "bob", nil)
	require.NoError(t, err)
	require.Equal(t, entry.revision, external.Issue.Revision)
	outcome := client.undo(ctx, entry, undoOptions{})
	require.Contains(t, outcome.conflict, "body")
	require.False(t, outcome.changed)
	outcome.attempt.complete()
	current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "someone else's text", current.Body)
}

func TestUndoClientRealDaemonDetectsStatusChangedAwayAndBack(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Example", Author: "alice",
	})
	require.NoError(t, err)
	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)
	closed, err := client.Close(ctx, project.ID, issue.UID, "alice")
	require.NoError(t, err)
	entry := *closed.undo.entry
	closed.undo.complete()
	_, err = base.Reopen(ctx, project.ID, issue.UID, "bob")
	require.NoError(t, err)
	reclosed, err := base.Close(ctx, project.ID, issue.UID, "bob")
	require.NoError(t, err)
	require.Equal(t, entry.after.Status, reclosed.Issue.Status)
	require.Equal(t, entry.after.ClosedReason, reclosed.Issue.ClosedReason)
	outcome := client.undo(ctx, entry, undoOptions{})
	defer outcome.attempt.complete()
	require.NotEmpty(t, outcome.conflict)
	require.False(t, outcome.changed)
	current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
}

// A body save made against the content revision the editor opened at is
// refused once another client has edited the body, writes nothing, and a
// save that names no revision still goes through.
func TestClientEditBodyRefusesStaleContentRevision(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example", Body: "before", Author: "alice"})
	require.NoError(t, err)
	client := NewClient(env.URL, env.HTTP)

	opened, err := client.GetIssueDetail(ctx, project.ID, issue.UID)
	require.NoError(t, err)
	revision := opened.Issue.ContentRevision

	_, err = client.EditBody(ctx, project.ID, issue.UID, "other client's text", "bob", &revision)
	require.NoError(t, err)

	_, err = client.EditBody(ctx, project.ID, issue.UID, "stale editor's text", "alice", &revision)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusPreconditionFailed, apiErr.Status)
	require.Equal(t, "revision_conflict", apiErr.Code)
	current, err := env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "other client's text", current.Body)

	resp, err := client.EditBody(ctx, project.ID, issue.UID, "unguarded text", "alice", nil)
	require.NoError(t, err)
	require.True(t, resp.Changed)
	current, err = env.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "unguarded text", current.Body)
}

// Against a daemon older than 0.53.0 the body save carries no
// expected_content_revision (the daemon would reject the unknown field) and
// succeeds as it did before the field existed.
func TestClientEditBodyOmitsContentRevisionForOlderDaemon(t *testing.T) {
	revision := int64(3)
	for _, tc := range []struct {
		version string
		sent    bool
	}{{"0.52.0", false}, {"0.53.0", true}} {
		t.Run(tc.version, func(t *testing.T) {
			var raw map[string]any
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					respondJSON(t, w, map[string]any{"ok": true, "api_schema_version": tc.version})
					return
				}
				require.Equal(t, http.MethodPatch, r.Method)
				require.NoError(t, json.UnmarshalRead(r.Body, &raw))
				respondJSON(t, w, map[string]any{"issue": map[string]any{"uid": "u"}, "changed": true})
			})
			resp, err := c.EditBody(t.Context(), 7, "abc4", "new body", "alice", &revision)
			require.NoError(t, err)
			require.True(t, resp.Changed)
			require.Equal(t, "new body", raw["body"])
			_, sent := raw["expected_content_revision"]
			require.Equal(t, tc.sent, sent)
		})
	}
}

// healthDownClient returns a client whose daemon answers the health probe
// with status and fails the test when a PATCH reaches it.
func healthDownClient(t *testing.T, healthBody map[string]any, status int) *Client {
	t.Helper()
	return newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.WriteHeader(status)
			if healthBody != nil {
				respondJSON(t, w, healthBody)
			}
			return
		}
		t.Errorf("unexpected %s %s: no write may follow a failed version check", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
}

// When the daemon's version cannot be read, a guarded body save fails with
// that error instead of going out without the guard.
func TestClientEditBodyFailsWhenVersionUnknown(t *testing.T) {
	revision := int64(3)
	for name, c := range map[string]*Client{
		"health fails":      healthDownClient(t, nil, http.StatusInternalServerError),
		"no schema version": healthDownClient(t, map[string]any{"ok": true}, http.StatusOK),
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := c.EditBody(t.Context(), 7, "abc4", "new body", "alice", &revision)
			require.Error(t, err)
			require.Nil(t, resp)
			require.Contains(t, err.Error(), "daemon API "+contentRevisionAPIVersion)
			var preflight *mutationPreflightError
			require.ErrorAs(t, err, &preflight)
			require.False(t, ambiguousWriteError(err))
		})
	}
}

// The body editor's save surfaces the failed version check and sends no write.
func TestFormBodySaveFailsWhenVersionUnknown(t *testing.T) {
	c := healthDownClient(t, nil, http.StatusInternalServerError)
	msg := dispatchFormEditBody(c, formTarget{projectID: 7, issueShortID: "abc4", contentRevision: 3}, "new body", "alice", 1)().(mutationDoneMsg)
	require.Error(t, msg.err)
	require.Nil(t, msg.resp)
}

// healthDownUndoAPI routes the body write through a real client so the undo
// meets the version check.
type healthDownUndoAPI struct {
	*undoTestAPI
	client *Client
}

func (h *healthDownUndoAPI) EditBody(ctx context.Context, projectID int64, ref, body, actor string, expected *int64) (*MutationResp, error) {
	return h.client.EditBody(ctx, projectID, ref, body, actor, expected)
}

// A body undo whose version check fails reports the error and writes nothing.
func TestUndoClientBodyFailsWhenVersionUnknown(t *testing.T) {
	uid := "01JZ0000000000000000000001"
	current := Issue{UID: uid, ProjectID: 7, Body: "after", Revision: 4}
	entry := undoEntry{kind: "body.edit", uid: uid, projectID: 7, revision: 4, instanceUID: "instance-1", actor: "bob",
		before: Issue{Body: "before"}, after: Issue{Body: "after"}}
	api := &healthDownUndoAPI{undoTestAPI: &undoTestAPI{issue: current}, client: healthDownClient(t, nil, http.StatusInternalServerError)}
	outcome := newConnectedUndoClient(t, api).undo(t.Context(), entry, undoOptions{})
	require.Error(t, outcome.err)
	require.False(t, outcome.changed)
	require.Empty(t, outcome.conflict)
	require.NotNil(t, outcome.attempt)
	require.False(t, outcome.attempt.unknown, "no write was sent, so the outcome is known")
}

// A body save whose version check fails is not an uncertain write: the undo
// attempt stays known, so history is kept and the save can be retried.
func TestUndoClientBodySaveVersionCheckFailureKeepsHistory(t *testing.T) {
	uid := "01JZ0000000000000000000001"
	api := &healthDownUndoAPI{undoTestAPI: &undoTestAPI{issue: Issue{UID: uid, ProjectID: 7, Body: "after", Revision: 4}}, client: healthDownClient(t, nil, http.StatusInternalServerError)}
	revision := int64(3)
	resp, err := newConnectedUndoClient(t, api).EditBody(t.Context(), 7, uid, "new body", "bob", &revision)
	require.Error(t, err)
	require.NotNil(t, resp)
	require.NotNil(t, resp.undo)
	require.False(t, resp.undo.unknown, "no write was sent, so the outcome is known")
}

func runUndoKey(t *testing.T, m Model) Model {
	t.Helper()
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	m = updated.(Model)
	require.NotNil(t, cmd)
	if m.undoInFlight {
		updated, _ = m.Update(cmd())
		m = updated.(Model)
	}
	return m
}

func recordMutation(m Model, resp *MutationResp) Model {
	updated, _ := m.Update(mutationDoneMsg{resp: resp})
	return updated.(Model)
}

func TestModelRealDaemonConsecutiveUndosOnPriorityLabelsAndLinks(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issueA, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Issue A", Author: "alice"})
	require.NoError(t, err)
	issueB, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Issue B", Author: "alice"})
	require.NoError(t, err)

	client := newConnectedUndoClient(t, NewClient(env.URL, env.HTTP))
	m := initialModel(Options{})
	m.api = client
	m.view = viewList

	p1, p2, p3 := int64(1), int64(2), int64(3)
	resp, err := client.SetPriority(ctx, project.ID, issueA.UID, &p1, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.SetPriority(ctx, project.ID, issueA.UID, &p2, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.SetPriority(ctx, project.ID, issueA.UID, &p3, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.AddLabel(ctx, project.ID, issueA.UID, "urgent", "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.RemoveLabel(ctx, project.ID, issueA.UID, "urgent", "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.AddLink(ctx, project.ID, issueA.UID, LinkBody{Type: "blocks", ToRef: issueB.UID}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	require.Len(t, m.undoHistory.entries, 6)

	// Undo link.add
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")
	links, err := client.ListLinks(ctx, project.ID, issueA.UID)
	require.NoError(t, err)
	require.Empty(t, links)

	// Undo label.remove -> label "urgent" restored
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid label.remove")
	detail, err := client.GetIssueDetail(ctx, project.ID, issueA.UID)
	require.NoError(t, err)
	require.Equal(t, []string{"urgent"}, detail.Issue.Labels)

	// Undo label.add -> labels empty
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid label.add")
	detail, err = client.GetIssueDetail(ctx, project.ID, issueA.UID)
	require.NoError(t, err)
	require.Empty(t, detail.Issue.Labels)

	// Undo three consecutive priority edits: p3 -> p2 -> p1 -> nil
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
	got, err := env.DB.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, got.Priority)
	require.Equal(t, p2, *got.Priority)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
	got, err = env.DB.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, got.Priority)
	require.Equal(t, p1, *got.Priority)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
	got, err = env.DB.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, got.Priority)
	require.Empty(t, m.undoHistory.entries)
}

func TestModelRealDaemonLinkUndoRebasesPeerHistory(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issueA, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Issue A", Author: "alice"})
	require.NoError(t, err)
	issueB, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Issue B", Author: "alice"})
	require.NoError(t, err)

	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)
	m := initialModel(Options{})
	m.api = client
	m.view = viewList

	// Edit B twice, then link A -> B, then undo the link and both edits on B.
	p1, p2 := int64(1), int64(2)
	resp, err := client.SetPriority(ctx, project.ID, issueB.UID, &p1, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.SetPriority(ctx, project.ID, issueB.UID, &p2, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.AddLink(ctx, project.ID, issueA.UID, LinkBody{Type: "blocks", ToRef: issueB.UID}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
	gotB, err := env.DB.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, gotB.Priority)
	require.Equal(t, p1, *gotB.Priority)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
	gotB, err = env.DB.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, gotB.Priority)

	// External edit on B between link add and link undo must still conflict.
	resp, err = client.SetPriority(ctx, project.ID, issueB.UID, &p1, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	resp, err = client.AddLink(ctx, project.ID, issueA.UID, LinkBody{Type: "blocks", ToRef: issueB.UID}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, resp)

	_, err = base.Assign(ctx, project.ID, issueB.UID, "bob", "bob")
	require.NoError(t, err)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid link.add")

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "skipped undo")
	require.Contains(t, m.toast.text, "issue changed since the action")
	gotB, err = env.DB.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, gotB.Priority)
	require.Equal(t, p1, *gotB.Priority)
}

// "add blocker" records the typed issue as blocking the open one, warns when
// the two then block each other, and undo removes that link.
func TestModelRealDaemonAddBlockerAndUndo(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	create := issueCreator(t, env)
	local := create(project.ID, "Fix the failing test")
	foreign := create(other.ID, "Fix the shared library")
	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)

	for name, tc := range map[string]struct {
		typed   string
		blocker db.Issue
		reverse bool
	}{
		"same project":    {typed: "#" + local.ShortID, blocker: local},
		"other project":   {typed: "other-project#" + foreign.ShortID, blocker: foreign},
		"ULID":            {typed: foreign.UID, blocker: foreign},
		"already blocked": {typed: local.ShortID, blocker: local, reverse: true},
	} {
		t.Run(name, func(t *testing.T) {
			open := create(project.ID, "Deploy the release")
			want := 1
			if tc.reverse {
				want = 2
				_, err := base.AddLink(ctx, project.ID, open.UID, LinkBody{Type: "blocks", ToRef: tc.blocker.UID}, "alice")
				require.NoError(t, err)
			}
			detail, err := base.GetIssueDetail(ctx, project.ID, open.UID)
			require.NoError(t, err)
			m := initialModel(Options{})
			m.api = client
			m.view = viewDetail
			m.detail.issue, m.detail.scopePID, m.detail.actor = detail.Issue, project.ID, "alice"

			_, cmd := m.detail.dispatchPanelPromptCommit(client, inputBlockerPrompt, tc.typed, 0)
			require.NotNil(t, cmd)
			updated, _ := m.Update(cmd())
			m = updated.(Model)
			require.NoError(t, m.detail.err)
			status := "linked #" + open.ShortID
			if tc.reverse {
				status += "; it and #" + local.ShortID + " block each other, so neither can be ready"
			}
			require.Equal(t, status, m.detail.status)
			links, err := base.ListLinks(ctx, project.ID, open.UID)
			require.NoError(t, err)
			require.Len(t, links, want)
			require.True(t, slices.ContainsFunc(links, func(l LinkEntry) bool {
				return l.Type == "blocks" && l.From.UID == tc.blocker.UID && l.To.UID == open.UID
			}))

			m = runUndoKey(t, m)
			require.Contains(t, m.toast.text, "undid link.add")
			links, err = base.ListLinks(ctx, project.ID, open.UID)
			require.NoError(t, err)
			require.Len(t, links, want-1)
		})
	}
}

func TestModelRealDaemonReplaceParentWithSameShortIDFromOwnProject(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	parents, err := env.DB.CreateProject(ctx, "parent-project")
	require.NoError(t, err)
	create := func(projectID int64, uid, title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, UID: uid, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	// Both parents share a short ID, each in its own project.
	foreign := create(parents.ID, "01ARZ3NDEKTSV4RRFFQ69G5FAV", "Foreign parent")
	local := create(project.ID, "01BRZ3NDEKTSV4RRFFQ69G5FAV", "Local parent")
	require.Equal(t, foreign.ShortID, local.ShortID)
	child := create(project.ID, "", "Child")
	base := NewClient(env.URL, env.HTTP)
	_, err = base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: foreign.UID}, "alice")
	require.NoError(t, err)
	detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	m := initialModel(Options{})
	m.api = newConnectedUndoClient(t, base)
	m.view = viewDetail
	m.projectsByID = map[int64]string{project.ID: project.Name}
	m.detail.issue, m.detail.parent = detail.Issue, detail.Parent
	m.detail.scopePID, m.detail.actor = project.ID, "alice"

	m, cmd := updateModel(m, runeKey('p'))
	require.NotNil(t, cmd)
	m, _ = updateModel(m, cmd())
	for _, r := range local.ShortID {
		m, _ = updateModel(m, runeKey(r))
	}
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Nil(t, cmd, "nothing is written until the user confirms")
	require.Contains(t, stripANSI(m.renderActiveConfirmModal()),
		"Replace parent parent-project#"+foreign.ShortID+" with #"+local.ShortID+"?")

	m, cmd = updateModel(m, runeKey('y'))
	require.NotNil(t, cmd)
	_, _ = updateModel(m, cmd())
	detail, err = base.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	require.NotNil(t, detail.Parent)
	require.Equal(t, local.UID, detail.Parent.UID)
}

func TestModelRealDaemonUndoParentSwapDropsParentNowBelow(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
	first, second, child, unrelated := create("First"), create("Second"), create("Child"), create("Unrelated")
	grandchild := create("Grandchild")
	base := NewClient(env.URL, env.HTTP)
	client := newConnectedUndoClient(t, base)
	_, err = base.AddLink(ctx, project.ID, child.UID, LinkBody{Type: "parent", ToRef: first.UID}, "alice")
	require.NoError(t, err)
	m := initialModel(Options{})
	m.api = client
	m.view = viewList
	priority := int64(1)
	edited, err := client.SetPriority(ctx, project.ID, unrelated.UID, &priority, "alice")
	require.NoError(t, err)
	m = recordMutation(m, edited)
	_, err = base.AddLink(ctx, project.ID, grandchild.UID, LinkBody{Type: "parent", ToRef: child.UID}, "alice")
	require.NoError(t, err)
	detail, err := base.GetIssueDetail(ctx, project.ID, child.UID)
	require.NoError(t, err)
	swapped, err := client.AddLink(ctx, project.ID, child.UID, LinkBody{
		Type: "parent", ToRef: second.UID, Replace: true, IfMatchRevision: detail.Issue.Revision,
	}, "alice")
	require.NoError(t, err)
	m = recordMutation(m, swapped)

	// Moving the old parent below the grandchild leaves the child's revision alone.
	_, err = base.AddLink(ctx, project.ID, first.UID, LinkBody{Type: "parent", ToRef: grandchild.UID}, "bob")
	require.NoError(t, err)

	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "previous parent is now below this issue")
	m = runUndoKey(t, m)
	require.Contains(t, m.toast.text, "undid priority.set")
}

// issueCreator returns a factory for alice's issues in any project of env.
func issueCreator(t *testing.T, env *testenv.Env) func(projectID int64, title string) db.Issue {
	t.Helper()
	return func(projectID int64, title string) db.Issue {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "alice"})
		require.NoError(t, err)
		return issue
	}
}
