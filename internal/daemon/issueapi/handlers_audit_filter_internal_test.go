package issueapi

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// auditHistory records issue changes and audits them. Closes are identified by
// their message, which is unique within a test.
type auditHistory struct {
	t           *testing.T
	store       *sqlitestore.Store
	alpha, beta db.Project
}

func newAuditHistory(t *testing.T) auditHistory {
	t.Helper()
	store, alpha, beta := auditRenderStore(t)
	return auditHistory{t: t, store: store, alpha: alpha, beta: beta}
}

func (h auditHistory) issue(project db.Project, title string) db.Issue {
	h.t.Helper()
	issue, _, err := h.store.CreateIssue(h.t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
	require.NoError(h.t, err)
	return issue
}

func (h auditHistory) setParent(child, parent db.Issue) db.Link {
	h.t.Helper()
	link, err := h.store.CreateLink(h.t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester"})
	require.NoError(h.t, err)
	return link
}

func (h auditHistory) childOf(parent db.Issue, title string) db.Issue {
	h.t.Helper()
	child := h.issue(h.alpha, title)
	h.setParent(child, parent)
	return child
}

func (h auditHistory) close(issue db.Issue, actor, reason, message string, evidence ...db.Evidence) {
	h.t.Helper()
	_, _, changed, err := h.store.CloseIssue(h.t.Context(), issue.ID, reason, actor, message, evidence)
	require.NoError(h.t, err)
	require.True(h.t, changed)
}

func (h auditHistory) reopen(issue db.Issue) {
	h.t.Helper()
	_, _, changed, err := h.store.ReopenIssue(h.t.Context(), issue.ID, "tester")
	require.NoError(h.t, err)
	require.True(h.t, changed)
}

func (h auditHistory) throttle(issue db.Issue, actor string) {
	h.t.Helper()
	_, err := h.store.InsertCloseThrottledEvent(h.t.Context(), issue.ID, actor, db.CloseThrottledPayload{Reason: db.CloseThrottleReasonDuplicateMessage})
	require.NoError(h.t, err)
}

func (h auditHistory) audit(request api.AuditClosesRequest) []api.AuditCloseRow {
	h.t.Helper()
	request.ProjectID = h.alpha.ID
	response, err := doAuditCloses(h.t.Context(), httpd.Config{DB: h.store}, &request)
	require.NoError(h.t, err)
	require.NotNil(h.t, response.Body.Rows, "an empty audit must encode as [], not null")
	return response.Body.Rows
}

func (h auditHistory) closes(request api.AuditClosesRequest) []string {
	h.t.Helper()
	messages := []string{}
	for _, row := range h.audit(request) {
		messages = append(messages, row.Message)
	}
	return messages
}

func TestDoAuditCloses_RejectsUnknownReason(t *testing.T) {
	h := newAuditHistory(t)
	for _, reason := range []string{"wont-fix", "Done"} {
		_, err := doAuditCloses(t.Context(), httpd.Config{DB: h.store}, &api.AuditClosesRequest{ProjectID: h.alpha.ID, Reason: reason})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Contains(t, apiErr.Message, "reason")
	}
}

func TestDoAuditCloses_FiltersByReasonActorAndEvidence(t *testing.T) {
	h := newAuditHistory(t)
	h.close(h.issue(h.alpha, "a"), "agent-a", "done", "with evidence", db.Evidence{Type: "commit", SHA: "abc1234"})
	h.close(h.issue(h.alpha, "b"), "agent-b", "done", "without evidence")
	h.close(h.issue(h.alpha, "c"), "agent-b", "wontfix", "rejected")
	h.close(h.issue(h.beta, "d"), "agent-b", "done", "other project")

	for _, tc := range []struct {
		name    string
		request api.AuditClosesRequest
		want    []string
	}{
		{"no filter", api.AuditClosesRequest{}, []string{"with evidence", "without evidence", "rejected"}},
		{"reason", api.AuditClosesRequest{Reason: "wontfix"}, []string{"rejected"}},
		{"actor", api.AuditClosesRequest{Actor: "agent-b"}, []string{"without evidence", "rejected"}},
		{"actor and reason", api.AuditClosesRequest{Actor: "agent-b", Reason: "done"}, []string{"without evidence"}},
		{"no match", api.AuditClosesRequest{Actor: "agent-a", Reason: "wontfix"}, []string{}},
		// A wontfix close needs no evidence, so it is not suspicious without any.
		{"no evidence", api.AuditClosesRequest{NoEvidence: true}, []string{"without evidence"}},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, h.closes(tc.request)) })
	}

	flags := map[string][]string{}
	for _, row := range h.audit(api.AuditClosesRequest{}) {
		flags[row.Message] = row.Flags
	}
	assert.Equal(t, map[string][]string{"with evidence": nil, "without evidence": {"no-evidence"}, "rejected": nil}, flags)
}

func TestDoAuditCloses_FiltersByTimeWindow(t *testing.T) {
	h := newAuditHistory(t)
	for _, day := range []string{"01", "02", "03"} {
		h.close(h.issue(h.alpha, day), "tester", "done", "day "+day)
		_, err := h.store.ExecContext(t.Context(), `UPDATE events SET created_at = ? WHERE id = (SELECT MAX(id) FROM events)`, "2026-01-"+day+"T12:00:00.000Z")
		require.NoError(t, err)
	}

	assert.Equal(t, []string{"day 02", "day 03"}, h.closes(api.AuditClosesRequest{Since: "2026-01-02T12:00:00Z"}))
	assert.Equal(t, []string{"day 01", "day 02"}, h.closes(api.AuditClosesRequest{Until: "2026-01-02T12:00:00Z"}))
	// 14:00+02:00 is 12:00 UTC.
	assert.Equal(t, []string{"day 02"}, h.closes(api.AuditClosesRequest{Since: "2026-01-02T14:00:00+02:00", Until: "2026-01-02T14:00:00+02:00"}))

	for _, request := range []api.AuditClosesRequest{{Since: "yesterday"}, {Until: "2026-01-02"}} {
		request.ProjectID = h.alpha.ID
		_, err := doAuditCloses(t.Context(), httpd.Config{DB: h.store}, &request)
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Contains(t, apiErr.Message, "must be an RFC3339 timestamp")
	}
}

func TestDoAuditCloses_FiltersByParentRef(t *testing.T) {
	h := newAuditHistory(t)
	local, foreign := h.issue(h.alpha, "local parent"), h.issue(h.beta, "foreign parent")
	h.close(h.childOf(local, "local child"), "tester", "done", "under local")
	h.close(h.childOf(foreign, "child of foreign"), "tester", "done", "under foreign")
	h.close(h.issue(h.alpha, "unrelated"), "tester", "done", "no parent")

	for _, tc := range []struct {
		name, parent string
		want         []string
	}{
		{"short id", local.ShortID, []string{"under local"}},
		{"uid", local.UID, []string{"under local"}},
		{"qualified", "alpha#" + local.ShortID, []string{"under local"}},
		{"qualified foreign", "beta#" + foreign.ShortID, []string{"under foreign"}},
		{"foreign uid", foreign.UID, []string{"under foreign"}},
		// The suffix names an issue in the audited project, but the qualifier
		// asks for another project, so it must not match.
		{"suffix absent from named project", "beta#" + local.ShortID, []string{}},
		{"unknown project", "missing#" + local.ShortID, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, h.closes(api.AuditClosesRequest{Parent: tc.parent}))
		})
	}
}

// The audit is a history: a parent that is deleted later must not hide the
// closes that happened under it.
func TestDoAuditCloses_ParentFilterFindsDeletedParents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(h auditHistory, parent db.Issue) error
	}{
		{"soft-deleted", func(h auditHistory, parent db.Issue) error {
			_, _, _, err := h.store.SoftDeleteIssue(h.t.Context(), parent.ID, "tester", "")
			return err
		}},
		{"purged", func(h auditHistory, parent db.Issue) error {
			_, err := h.store.PurgeIssue(h.t.Context(), parent.ID, "tester", nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAuditHistory(t)
			parent := h.issue(h.alpha, "parent")
			h.close(h.childOf(parent, "child"), "tester", "done", "under parent")
			h.close(h.issue(h.alpha, "unrelated"), "tester", "done", "no parent")
			require.NoError(t, tc.remove(h, parent))

			for _, ref := range []string{parent.ShortID, parent.UID, "alpha#" + parent.ShortID} {
				assert.Equal(t, []string{"under parent"}, h.closes(api.AuditClosesRequest{Parent: ref}), ref)
			}
		})
	}
}

func TestDoAuditCloses_ParentFilterFindsDeletedForeignParent(t *testing.T) {
	h := newAuditHistory(t)
	parent := h.issue(h.beta, "foreign parent")
	h.close(h.childOf(parent, "child"), "tester", "done", "under parent")
	_, _, _, err := h.store.SoftDeleteIssue(t.Context(), parent.ID, "tester", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"under parent"}, h.closes(api.AuditClosesRequest{Parent: "beta#" + parent.ShortID}))
}

// Short ids are unique only within a project, and a purged parent leaves only
// its short id behind. A local parent with the same one, deleted or not, must
// not claim the closes of the purged parent.
func TestDoAuditCloses_ParentFilterIgnoresPurgedForeignParentWithSameShortID(t *testing.T) {
	h := newAuditHistory(t)
	parent := func(project db.Project, uid string) db.Issue {
		issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, UID: uid, ShortIDOverride: "d4ec", Title: "parent", Author: "tester"})
		require.NoError(t, err)
		return issue
	}
	local, foreign := parent(h.alpha, "01HZNQ7VFPK1XGD8R5MABCD4EC"), parent(h.beta, "01HZNQ7VFPK1XGD8R5MABXD4EC")
	h.close(h.childOf(local, "local child"), "tester", "done", "under local")
	h.close(h.childOf(foreign, "child of foreign"), "tester", "done", "under foreign")
	_, err := h.store.PurgeIssue(t.Context(), foreign.ID, "tester", nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"under local"}, h.closes(api.AuditClosesRequest{Parent: local.ShortID}))
	_, _, _, err = h.store.SoftDeleteIssue(t.Context(), local.ID, "tester", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"under local"}, h.closes(api.AuditClosesRequest{Parent: local.ShortID}))
}

// Moving an issue to another parent after its close must not move the close, or
// an agent could hide it from an audit of the first parent.
func TestDoAuditCloses_ParentIsFrozenAtClose(t *testing.T) {
	h := newAuditHistory(t)
	first, second := h.issue(h.alpha, "first parent"), h.issue(h.alpha, "second parent")
	child := h.issue(h.alpha, "child")
	link := h.setParent(child, first)
	h.close(child, "tester", "done", "under first")

	h.reopen(child)
	require.NoError(t, h.store.DeleteLinkByID(t.Context(), link.ID))
	h.setParent(child, second)
	assert.Equal(t, []string{"under first"}, h.closes(api.AuditClosesRequest{Parent: first.ShortID}))
	assert.Empty(t, h.closes(api.AuditClosesRequest{Parent: second.ShortID}))

	h.close(child, "tester", "done", "under second")
	assert.Equal(t, []string{"under first"}, h.closes(api.AuditClosesRequest{Parent: first.ShortID}))
	assert.Equal(t, []string{"under second"}, h.closes(api.AuditClosesRequest{Parent: second.ShortID}))
}

// A refused close marks the next close of that issue, if the refused actor makes
// it. Any close ends the wait, also one by somebody else.
func TestDoAuditCloses_ThrottledFlag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history func(h auditHistory, issue db.Issue)
		request api.AuditClosesRequest
		want    map[string]bool
	}{
		{
			name: "marks the retry and not a later cycle",
			history: func(h auditHistory, issue db.Issue) {
				h.throttle(issue, "agent-a")
				h.close(issue, "agent-a", "done", "retry")
				h.reopen(issue)
				h.close(issue, "agent-a", "done", "second cycle")
			},
			want: map[string]bool{"retry": true, "second cycle": false},
		},
		{
			name: "ignores a refusal after the close",
			history: func(h auditHistory, issue db.Issue) {
				h.close(issue, "agent-a", "done", "first")
				h.reopen(issue)
				h.throttle(issue, "agent-a")
			},
			want: map[string]bool{"first": false},
		},
		{
			name:    "a close by another actor ends the wait",
			history: closeByAnotherActorAfterThrottle,
			want:    map[string]bool{"other actor": false, "second cycle": false},
		},
		{
			name:    "a hidden close still ends the wait under an actor filter",
			history: closeByAnotherActorAfterThrottle,
			request: api.AuditClosesRequest{Actor: "agent-a"},
			want:    map[string]bool{"second cycle": false},
		},
		{
			name: "a refusal on another issue does not count",
			history: func(h auditHistory, issue db.Issue) {
				h.throttle(h.issue(h.alpha, "another issue"), "agent-a")
				h.close(issue, "agent-a", "done", "unrelated")
			},
			want: map[string]bool{"unrelated": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAuditHistory(t)
			tc.history(h, h.issue(h.alpha, "issue"))
			got := map[string]bool{}
			for _, row := range h.audit(tc.request) {
				got[row.Message] = auditFlagsContain(row.Flags, "throttled")
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func closeByAnotherActorAfterThrottle(h auditHistory, issue db.Issue) {
	h.throttle(issue, "agent-a")
	h.close(issue, "agent-b", "done", "other actor")
	h.reopen(issue)
	h.close(issue, "agent-a", "done", "second cycle")
}

func TestAuditAdoptedClose(t *testing.T) {
	h := newAuditHistory(t)
	issue := h.issue(h.alpha, "retry")
	h.throttle(issue, "alice")
	h.close(issue, "alice", "done", "retry")
	before := h.audit(api.AuditClosesRequest{})
	require.Len(t, before, 1)
	require.Contains(t, before[0].Flags, "throttled")
	_, err := h.store.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{ProjectID: h.alpha.ID, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", HubEventFeatures: db.SupportedEventFeatures, Actor: "operator"})
	require.NoError(t, err)
	after := h.audit(api.AuditClosesRequest{})
	require.Len(t, after, 1)
	assert.Contains(t, after[0].Flags, "throttled")
	events, err := h.store.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Limit: 100})
	require.NoError(t, err)
	for _, event := range events {
		assert.NotEqual(t, "issue.close_history", event.Type)
	}
}
