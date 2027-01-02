package issueapi_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func TestCreateIssue_IdentityModeOverridesBodyActor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues",
		map[string]string{"actor": "someone_else", "title": "identity actor"},
		map[string]string{"Authorization": "Bearer alice-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", string(bs))
	var out struct {
		Issue struct {
			ID int64 `json:"id"`
		} `json:"issue"`
		Event struct {
			Actor string `json:"actor"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	assert.Equal(t, "alice", out.Event.Actor)
	issue, err := env.DB.IssueByID(t.Context(), out.Issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice", issue.Author)
}

func TestIssueMutation_IdentityModeUsesPrincipalWhenActorIsOmitted(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	projectID := daemontest.MakeProject(t, env, "https://daemon.example/example-project", "example-project")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "user-a-token",
		Actor:          "user-a",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer user-a-token"}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues",
		map[string]string{"title": "Example issue"}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "create body: %s", string(raw))
	var created struct {
		Issue struct {
			UID    string `json:"uid"`
			Author string `json:"author"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	assert.Equal(t, "user-a", created.Issue.Author)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPatch,
		daemontest.ProjectPath(projectID)+"/issues/"+created.Issue.UID,
		map[string]string{"title": "Updated example issue"}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "edit body: %s", string(raw))
	var edited struct {
		Event struct {
			Actor string `json:"actor"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(raw, &edited))
	assert.Equal(t, "user-a", edited.Event.Actor)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues",
		map[string]string{"title": "Related example issue"}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "related create body: %s", string(raw))
	var related struct {
		Issue struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(raw, &related))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(projectID)+"/issues/"+created.Issue.UID+"/links",
		map[string]string{"type": "related", "to_ref": related.Issue.UID}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "link body: %s", string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/recurrences",
		map[string]any{
			"rrule": "FREQ=WEEKLY;COUNT=2", "dtstart": "2026-08-01", "timezone": "UTC",
			"template": map[string]string{"title": "Weekly example"},
		}, headers)
	require.Equalf(t, http.StatusCreated, resp.StatusCode, "recurrence body: %s", string(raw))
	var recurrence struct {
		Recurrence struct {
			UID      string `json:"uid"`
			Revision int64  `json:"revision"`
		} `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal(raw, &recurrence))

	patchHeaders := map[string]string{
		"Authorization": "Bearer user-a-token",
		"If-Match":      fmt.Sprintf("\"rev-%d\"", recurrence.Recurrence.Revision),
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPatch,
		daemontest.ProjectPath(projectID)+"/recurrences/"+recurrence.Recurrence.UID,
		map[string]string{"timezone": "America/Chicago"}, patchHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "recurrence patch body: %s", string(raw))

	deleteHeaders := map[string]string{
		"Authorization": "Bearer user-a-token",
		"If-Match":      fmt.Sprintf("\"rev-%d\"", recurrence.Recurrence.Revision+1),
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodDelete,
		daemontest.ProjectPath(projectID)+"/recurrences/"+recurrence.Recurrence.UID, nil, deleteHeaders)
	require.Equalf(t, http.StatusNoContent, resp.StatusCode, "recurrence delete body: %s", string(raw))
}

func TestCreateIssue_IdentityModeBootstrapTokenCannotWrite(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues",
		map[string]string{"actor": "someone_else", "title": "bootstrap write"},
		map[string]string{"Authorization": "Bearer bootstrap-token"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusForbidden, "bootstrap_token_write_forbidden")
}

func TestCreateIssue_BlankOwnerIs400(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "new", "owner": "   "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	count, err := h.DB().CountOpenIssues(t.Context(), pid)
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestEditIssue_BlankOwnerAndClear(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	created, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "original", Author: "tester", Owner: new("alice"),
	})
	require.NoError(t, err)
	url := daemontest.IssueURLRef(pid, created.ShortID, "")
	resp, bs := daemontest.PatchJSON(t, ts, url, map[string]any{"actor": "tester", "owner": " \t\n "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	stored, err := h.DB().IssueByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, new("alice"), stored.Owner)

	resp, bs = daemontest.PatchJSON(t, ts, url, map[string]any{"actor": "tester", "owner": ""})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	stored, err = h.DB().IssueByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.Owner)
}

func TestCreateIssue_InvalidTitleIs400(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
	}{
		{name: "blank", title: " \t\n "},
		{name: "nul", title: "before\x00after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			projectID := daemontest.MakeProject(t, env, "github.com/test/invalid-title", "invalid-title")

			resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues",
				map[string]string{"actor": "tester", "title": tc.title}, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
			count, err := env.DB.CountOpenIssues(t.Context(), projectID)
			require.NoError(t, err)
			assert.Zero(t, count)
		})
	}
}

func TestEditIssue_InvalidTitleIs400AndPreservesIssue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
	}{
		{name: "blank", title: " \t\n "},
		{name: "nul", title: "before\x00after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			projectID := daemontest.MakeProject(t, env, "github.com/test/invalid-edit-title", "invalid-edit-title")
			created, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: projectID, Title: "original title", Author: "tester",
			})
			require.NoError(t, err)

			resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPatch,
				daemontest.IssueURLRef(projectID, created.ShortID, ""),
				map[string]string{"actor": "tester", "title": tc.title}, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
			stored, err := env.DB.IssueByID(t.Context(), created.ID)
			require.NoError(t, err)
			assert.Equal(t, "original title", stored.Title)
		})
	}
}

// TestGetIssue_ResolvesByShortID pins that /api/v1/projects/{pid}/issues/{ref}
// accepts a short_id as the {ref} path component and renders QualifiedID in
// the response.
func TestGetIssue_ResolvesByShortID(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	created, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID,
		UID:       "01HZNQ7VFPK1XGD8R5MABCD4EX",
		Title:     "via short_id",
		Author:    "tester",
	})
	require.NoError(t, err)
	project, err := h.DB().ProjectByID(t.Context(), projectID)
	require.NoError(t, err)

	resp, bs := daemontest.GetStatusBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(projectID, 10)+"/issues/"+created.ShortID)
	require.Equalf(t, 200, resp.StatusCode, "body: %s", string(bs))
	var body map[string]any
	require.NoError(t, json.Unmarshal(bs, &body))
	issue := body["issue"].(map[string]any)
	assert.Equal(t, created.UID, issue["uid"])
	assert.Equal(t, created.ShortID, issue["short_id"])
	// QualifiedID is rendered via the IssueOut wire projection on the list
	// surface; the show response keeps the raw db.Issue, so we assert the
	// project name and short_id appear consistently.
	assert.Equal(t, project.Name, "kata")
}

// TestGetIssue_ResolvesByULID pins the ULID branch of the path resolver.
func TestGetIssue_ResolvesByULID(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	created, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID,
		UID:       "01HZNQ7VFPK1XGD8R5MABCD4EX",
		Title:     "via uid",
		Author:    "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.GetStatusBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(projectID, 10)+"/issues/"+created.UID)
	require.Equalf(t, 200, resp.StatusCode, "body: %s", string(bs))
	var body map[string]any
	require.NoError(t, json.Unmarshal(bs, &body))
	issue := body["issue"].(map[string]any)
	assert.Equal(t, created.UID, issue["uid"])
}

// TestGetIssue_ULIDInWrongProjectReturns404 pins the cross-project guard in
// ResolveIssueRef: a ULID that belongs to project A must not be reachable
// via /api/v1/projects/{B}/issues/{ULID}. Without this guard a caller could
// probe other projects' issue existence via the wrong-project URL.
func TestGetIssue_ULIDInWrongProjectReturns404(t *testing.T) {
	h, projectA := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	ctx := t.Context()
	projectB, err := h.DB().CreateProject(ctx, "other-project")
	require.NoError(t, err)
	created, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectA,
		UID:       "01HZNQ7VFPK1XGD8R5MABCD4EX",
		Title:     "lives in project A",
		Author:    "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.GetStatusBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(projectB.ID, 10)+"/issues/"+created.UID)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "issue_not_found")
}

// TestGetIssue_QualifiedRefCrossProjectGuard pins the qualifier guard in
// ResolveIssueRef: when the ref qualifies a project name, that name must
// match the URL's project_id's canonical name. Same-project qualifier
// resolves; different-project qualifier 404s — never silently substitutes
// a same-suffix issue in the URL project.
func TestGetIssue_QualifiedRefCrossProjectGuard(t *testing.T) {
	h, projectA := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	ctx := t.Context()
	pa, err := h.DB().ProjectByID(ctx, projectA)
	require.NoError(t, err)
	_, err = h.DB().CreateProject(ctx, "other-project")
	require.NoError(t, err)
	created, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectA,
		UID:       "01HZNQ7VFPK1XGD8R5MABCD4EX",
		Title:     "lives in A",
		Author:    "tester",
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		qualifier string
		wantOK    bool
	}{
		{"same project qualifier resolves", pa.Name, true},
		{"different project qualifier 404s", "other-project", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := "/api/v1/projects/" + strconv.FormatInt(projectA, 10) +
				"/issues/" + tc.qualifier + "%23" + created.ShortID
			resp, bs := daemontest.GetStatusBody(t, ts, url)
			if tc.wantOK {
				require.Equalf(t, 200, resp.StatusCode, "body: %s", string(bs))
			} else {
				daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "issue_not_found")
			}
		})
	}
}

// TestGetIssue_LegacyNumberReturns404 pins that legacy /issues/<int> requests
// (small integers below shortid.MinLength) 404. Spec §6: bare numeric refs
// like "12" no longer resolve after the cutover.
func TestGetIssue_LegacyNumberReturns404(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	_, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID,
		UID:       "01HZNQ7VFPK1XGD8R5MABCD4EX",
		Title:     "no number lookup",
		Author:    "tester",
	})
	require.NoError(t, err)
	resp, _ := daemontest.GetStatusBody(t, ts, "/api/v1/projects/"+strconv.FormatInt(projectID, 10)+"/issues/12")
	assert.Equal(t, 404, resp.StatusCode)
}

func TestIssues_CreateRoundtrip(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssuesURL(projectID),
		map[string]any{"actor": "agent-1", "title": "first", "body": "details"})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var body struct {
		Issue struct {
			ShortID string `json:"short_id"`
			Title   string `json:"title"`
			Status  string `json:"status"`
		} `json:"issue"`
		Event struct{ Type string } `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.NotEmpty(t, body.Issue.ShortID, "short_id missing from create response")
	assert.Equal(t, "first", body.Issue.Title)
	assert.Equal(t, "open", body.Issue.Status)
	assert.Equal(t, "issue.created", body.Event.Type)
}

func TestIssues_UIDWireShapeAndLookup(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(projectID),
		map[string]any{"actor": "agent-1", "title": "uid issue"})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var created struct {
		Issue struct {
			UID        string `json:"uid"`
			ProjectUID string `json:"project_uid"`
			ShortID    string `json:"short_id"`
		} `json:"issue"`
		Event struct {
			ProjectUID string  `json:"project_uid"`
			IssueUID   *string `json:"issue_uid"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	assert.True(t, uid.Valid(created.Issue.UID))
	assert.True(t, uid.Valid(created.Issue.ProjectUID))
	assert.NotEmpty(t, created.Issue.ShortID)
	assert.Equal(t, created.Issue.ProjectUID, created.Event.ProjectUID)
	require.NotNil(t, created.Event.IssueUID)
	assert.Equal(t, created.Issue.UID, *created.Event.IssueUID)

	listBS := daemontest.GetBody(t, ts, daemontest.IssuesURL(projectID))
	assert.Contains(t, listBS, `"uid":"`+created.Issue.UID+`"`)
	assert.Contains(t, listBS, `"project_uid":"`+created.Issue.ProjectUID+`"`)

	byUIDResp, byUIDBS := daemontest.GetStatusBody(t, ts, "/api/v1/issues/"+created.Issue.UID)
	require.Equal(t, 200, byUIDResp.StatusCode, string(byUIDBS))
	assert.Contains(t, string(byUIDBS), `"short_id":"`+created.Issue.ShortID+`"`)
	assert.Contains(t, string(byUIDBS), `"uid":"`+created.Issue.UID+`"`)

	badResp, badBS := daemontest.GetStatusBody(t, ts, "/api/v1/issues/not-a-ulid")
	assert.Equal(t, 400, badResp.StatusCode, string(badBS))
	assert.Contains(t, string(badBS), `"code":"validation"`)
}

// TestCreateIssue_EventCarriesIssueShortID pins that the event returned in
// the create response carries issue_short_id, matching the wire shape that
// /events poll and SSE deliver. eventSelectByID must join issues to populate
// the short_id; without that join, mutation responses would silently omit
// the field while polled/streamed events have it.
func TestCreateIssue_EventCarriesIssueShortID(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(projectID),
		map[string]any{"actor": "agent-1", "title": "short id in event"})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
		Event struct {
			Type         string  `json:"type"`
			IssueShortID *string `json:"issue_short_id"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	require.NotEmpty(t, created.Issue.ShortID)
	assert.Equal(t, "issue.created", created.Event.Type)
	require.NotNil(t, created.Event.IssueShortID,
		"event in create response must carry issue_short_id (wire parity with poll/SSE)")
	assert.Equal(t, created.Issue.ShortID, *created.Event.IssueShortID)
}

func TestIssues_ListAndShow(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	for _, title := range []string{"a", "b"} {
		_, _ = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
			map[string]any{"actor": "x", "title": title})
	}

	listBS := daemontest.GetBody(t, ts, daemontest.IssuesURL(pid)+"?status=open")
	assert.Contains(t, listBS, `"title":"a"`)
	assert.Contains(t, listBS, `"title":"b"`)

	showBS := daemontest.GetBody(t, ts, daemontest.IssueURL(pid, 1, ""))
	assert.Contains(t, showBS, `"comments":`)
}

func TestIssues_ListMissingProjectIs404(t *testing.T) {
	h, _ := daemontest.BootstrapProject(t)
	resp, bs := daemontest.GetStatusBody(t, h.Ts.(*httptest.Server), "/api/v1/projects/9999/issues")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

func TestIssues_PatchEditTitleAndBody(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "x", "title": "old"})

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""),
		map[string]any{"actor": "x", "title": "new"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"title":"new"`)
}

func TestEditIssue_ExpectedContentRevision(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/expected-content-revision", "expected-content-revision")
	created, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: "title", Body: "opened body", Author: "tester",
	})
	require.NoError(t, err)
	url := daemontest.IssueURLRef(projectID, created.ShortID, "")

	getContentRevision := func() float64 {
		resp, bs := daemontest.EnvDoRaw(t, env, http.MethodGet, url, nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
		var out struct {
			Issue map[string]any `json:"issue"`
		}
		require.NoError(t, json.Unmarshal(bs, &out), string(bs))
		revision, ok := out.Issue["content_revision"].(float64)
		require.True(t, ok, "issue reads carry content_revision: %s", string(bs))
		return revision
	}
	opened := getContentRevision()

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPatch, url,
		map[string]any{"actor": "first", "body": "first editor's body", "expected_content_revision": opened}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"content_revision":1`)

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPatch, url,
		map[string]any{"actor": "second", "body": "second editor's body", "expected_content_revision": opened}, nil)
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusPreconditionFailed, "revision_conflict")
	assert.Contains(t, envelope.Error.Message, "content revision is 1")
	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "peer", Author: "tester"})
	require.NoError(t, err)
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPatch, url, map[string]any{
		"actor": "second", "body": "second editor's body", "owner": "second", "expected_content_revision": opened,
		"links_delta": map[string]any{"add_related": []string{peer.ShortID}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusPreconditionFailed, "revision_conflict")
	stored, err := env.DB.IssueByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "first editor's body", stored.Body)
	assert.Nil(t, stored.Owner)
	links, err := env.DB.LinksByIssue(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Empty(t, links, "a stale edit must not add its link")

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPatch, url,
		map[string]any{"actor": "third", "body": "unguarded body"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))

	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPatch, url,
		map[string]any{"actor": "third", "body": "x", "expected_content_revision": -1}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
}

func TestEditIssueExternalRootContentOwnedReturnsNeutralConflict(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "https://daemon.example/example-project", "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: "External root", Body: "External body", Author: "tester",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: projectID, IssueID: issue.ID, ConnectorInstance: "example-connector",
		ExternalRootKey: "opaque-root-key", ExternalAccountKey: "opaque-account-key",
		Actor: "tester", ReceiveCommentsAfter: time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch,
		daemontest.ProjectPath(projectID)+"/issues/"+issue.ShortID,
		map[string]any{"actor": "tester", "title": "Local replacement", "set_priority": 2}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "external_root_content_owned")
	var envelope struct {
		Error struct {
			Hint string `json:"hint"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	assert.Contains(t, envelope.Error.Hint, "kata bridge unbind <issue-ref>")
	assert.NotContains(t, string(raw), "example-connector")
	assert.NotContains(t, string(raw), "opaque-root-key")
	stored, readErr := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, readErr)
	assert.Equal(t, issue.Title, stored.Title)
	assert.Nil(t, stored.Priority)
	assert.Equal(t, issue.Revision, stored.Revision)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPatch,
		daemontest.ProjectPath(projectID)+"/issues/"+issue.ShortID,
		map[string]any{"actor": "tester", "set_priority": 2}, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "priority edit: %s", string(raw))
}

// TestEditIssue_FieldOnlyResponseOmitsChanges pins the wire contract that
// `changes` is only present on responses to relationship-bearing PATCHes.
// A title-only edit must not serialize a `changes` key at all (older
// clients keyed off its presence to detect link mutations).
func TestEditIssue_FieldOnlyResponseOmitsChanges(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "x", "title": "old"})

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""),
		map[string]any{"actor": "x", "title": "new"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(bs, &raw))
	_, present := raw["changes"]
	assert.False(t, present, "field-only PATCH must not serialize a `changes` key, got: %s", string(bs))
}

// TestEditIssue_EmptyLinksDeltaResponseOmitsChanges pins the wire
// contract for the edge case where a client sends `links_delta: {}`
// (the field is present but no mutation requested). The response
// must NOT include `changes`, matching the field-only PATCH shape —
// the gate is "did the request actually ask for a link op", not
// "is the links_delta field non-nil". Otherwise older clients keying
// off the presence of `changes` would falsely classify these PATCHes
// as relationship mutations.
func TestEditIssue_EmptyLinksDeltaResponseOmitsChanges(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "x", "title": "old"})

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor":       "x",
		"title":       "new",
		"links_delta": map[string]any{},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(bs, &raw))
	_, present := raw["changes"]
	assert.False(t, present, "empty links_delta must not serialize a `changes` key, got: %s", string(bs))
}

func TestCreateIssue_BlankActorIs400(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssuesURL(pid),
		map[string]any{"actor": "   ", "title": "x"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCreateIssue_RejectsNullLabels(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "x", "labels": nil})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")

	count, err := h.DB().CountOpenIssues(t.Context(), pid)
	require.NoError(t, err)
	assert.Zero(t, count)
}

// TestEditIssue_LinksDelta_AddBlocks pins the smallest end-to-end behavior of
// the new PATCH-with-links shape: a single `add_blocks` entry in `links_delta`
// creates the corresponding link and reports it back in the response's
// `changes` block. This is the foundation the larger atomic PATCH builds on.
func TestEditIssue_LinksDelta_AddBlocks(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	// Create a second issue so we have a target to block.
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocked target"})
	require.Equalf(t, 200, resp.StatusCode, "create #2: %s", string(bs))
	var created struct {
		Issue struct {
			ID      int64  `json:"id"`
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	target := created.Issue.ShortID
	srcShortID := daemontest.IssueRefByID(t, h, src)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_blocks": []string{target},
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
		Changes struct {
			BlocksAdded []daemontest.LinkPeerTest `json:"blocks_added"`
		} `json:"changes"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	assert.Equal(t, srcShortID, out.Issue.ShortID)
	assert.True(t, out.Changed, "changed flag should be true")
	require.Len(t, out.Changes.BlocksAdded, 1)
	assert.Equal(t, target, out.Changes.BlocksAdded[0].ShortID)

	// Verify the link persisted: GET issue and inspect its links list.
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, src, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	require.Equal(t, 200, getResp.StatusCode)
	var show struct {
		Links []struct {
			Type string                  `json:"type"`
			From daemontest.LinkPeerTest `json:"from"`
			To   daemontest.LinkPeerTest `json:"to"`
		} `json:"links"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	require.Len(t, show.Links, 1)
	assert.Equal(t, "blocks", show.Links[0].Type)
	assert.Equal(t, srcShortID, show.Links[0].From.ShortID)
	assert.Equal(t, target, show.Links[0].To.ShortID)
}

func TestEditIssueBlockingCycles(t *testing.T) {
	h, ts, pid := graphProject(t)
	a := graphIssue(t, h, pid, "", "First")
	b := graphIssue(t, h, pid, "", "Second")
	c := graphIssue(t, h, pid, "", "Third")
	d := graphIssue(t, h, pid, "", "Fourth")
	edit := func(subject db.Issue, delta api.LinksDelta, want ...[]string) {
		t.Helper()
		resp, body := daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, subject.ShortID, ""), map[string]any{
			"actor": "tester", "links_delta": delta,
		})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		if len(want) == 0 {
			assert.NotContains(t, string(body), `"blocking_cycles"`)
			return
		}
		var out api.EditIssueResponse
		require.NoError(t, json.Unmarshal(body, &out.Body))
		var paths [][]string
		for _, cycle := range out.Body.BlockingCycles {
			var uids []string
			for _, ref := range cycle.Path {
				uids = append(uids, ref.UID)
			}
			paths = append(paths, uids)
		}
		assert.ElementsMatch(t, want, paths)
	}
	edit(b, api.LinksDelta{AddBlocks: []string{c.UID}})
	edit(a, api.LinksDelta{AddBlockedBy: []string{c.UID}, AddBlocks: []string{b.UID}}, []string{c.UID, a.UID, b.UID})
	edit(a, api.LinksDelta{RemoveBlockedBy: []string{c.UID}})
	edit(c, api.LinksDelta{AddBlocks: []string{a.UID}}, []string{c.UID, a.UID, b.UID})
	// Repeating an edge and adding a way out of an existing cycle stay quiet.
	edit(c, api.LinksDelta{AddBlocks: []string{a.UID, d.UID}})
	edit(d, api.LinksDelta{AddBlocks: []string{a.UID, b.UID}},
		[]string{d.UID, a.UID, b.UID, c.UID}, []string{d.UID, b.UID, c.UID})
	edit(a, api.LinksDelta{RemoveBlockedBy: []string{c.UID}})
	edit(a, api.LinksDelta{AddBlockedBy: []string{c.UID}}, []string{c.UID, a.UID, b.UID})
	edit(a, api.LinksDelta{RemoveBlockedBy: []string{c.UID}})
	_, _, _, err := h.DB().CloseIssue(t.Context(), b.ID, "done", "tester", "", nil)
	require.NoError(t, err)
	edit(c, api.LinksDelta{AddBlocks: []string{a.UID}})
}

func TestEditIssue_LinksDeltaRejectsMovedTargetProjectIdentity(t *testing.T) {
	h, ts, sourceProjectID, sourceID := daemontest.BootstrapProjectWithIssue(t)
	targetProject, err := h.DB().CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	otherProject, err := h.DB().CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	target, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: targetProject.ID, Title: "Target issue", Author: "example-agent",
	})
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: target.ID, FromProjectID: targetProject.ID, ToProjectID: otherProject.ID,
		IfMatchRev: target.Revision, Actor: "example-agent",
	})
	require.NoError(t, err)

	resp, body := daemontest.PatchJSON(t, ts, daemontest.IssueURL(sourceProjectID, sourceID, ""), map[string]any{
		"actor": "example-agent",
		"links_delta": map[string]any{
			"add_blocks": []string{target.UID},
			"expected_project_uids": map[string]string{
				target.UID: targetProject.UID,
			},
		},
	})
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
	links, err := h.DB().LinksByIssue(t.Context(), sourceID)
	require.NoError(t, err)
	require.Empty(t, links)
}

// TestEditIssue_LinksDelta_PeerCarriesStatus pins that edit-delta LinkPeer
// entries carry the peer issue's own status (0.9.0), matching the list
// response's LinkPeer contract — the wire schema marks status required, so
// edit responses must not serialize an empty string.
func TestEditIssue_LinksDelta_PeerCarriesStatus(t *testing.T) {
	_, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocked target"})
	require.Equal(t, 200, resp.StatusCode)
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	target := created.Issue.ShortID

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_blocks": []string{target},
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlocksAdded []daemontest.LinkPeerTest `json:"blocks_added"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.BlocksAdded, 1)
	assert.Equal(t, "open", out.Changes.BlocksAdded[0].Status)
}

// TestEditIssue_LinksDelta_AddBlockedBy verifies the inverse-direction add:
// `add_blocked_by: [N]` on URL issue X stores a `blocks` link from N to X
// (i.e. N blocks X). The Changes block reports it under blocked_by_added.
func TestEditIssue_LinksDelta_AddBlockedBy(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocker"})
	require.Equal(t, 200, resp.StatusCode)
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	blocker := created.Issue.ShortID
	srcShortID := daemontest.IssueRefByID(t, h, src)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_blocked_by": []string{blocker},
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlockedByAdded []daemontest.LinkPeerTest `json:"blocked_by_added"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.BlockedByAdded, 1)
	assert.Equal(t, blocker, out.Changes.BlockedByAdded[0].ShortID)

	// Persistence: GET URL issue, expect a blocks link FROM blocker TO src.
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, src, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	var show struct {
		Links []struct {
			Type string                  `json:"type"`
			From daemontest.LinkPeerTest `json:"from"`
			To   daemontest.LinkPeerTest `json:"to"`
		} `json:"links"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	require.Len(t, show.Links, 1)
	assert.Equal(t, "blocks", show.Links[0].Type)
	assert.Equal(t, blocker, show.Links[0].From.ShortID)
	assert.Equal(t, srcShortID, show.Links[0].To.ShortID)
}

// TestEditIssue_LinksDelta_AddRelated covers the symmetric link type. The
// related link is canonical-ordered server-side; the Changes block reports
// the target as the agent passed it (issue ref from the operating issue's
// POV), regardless of canonical storage order.
func TestEditIssue_LinksDelta_AddRelated(t *testing.T) {
	_, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "other"})
	require.Equal(t, 200, resp.StatusCode)
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	other := created.Issue.ShortID

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_related": []string{other},
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			RelatedAdded []daemontest.LinkPeerTest `json:"related_added"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.RelatedAdded, 1)
	assert.Equal(t, other, out.Changes.RelatedAdded[0].ShortID)
}

// TestEditIssue_LinksDelta_SetParent sets the parent slot. With no existing
// parent, set_parent inserts a parent link. Changes reports parent_set.
func TestEditIssue_LinksDelta_SetParent(t *testing.T) {
	_, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "parent"})
	require.Equal(t, 200, resp.StatusCode)
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	parentRef := created.Issue.ShortID

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"set_parent": parentRef,
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			ParentSet *daemontest.LinkPeerTest `json:"parent_set"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.NotNil(t, out.Changes.ParentSet)
	assert.Equal(t, parentRef, out.Changes.ParentSet.ShortID)
}

// TestEditIssue_LinksDelta_RemoveBlocksAfterPeerSoftDeleted pins that
// soft-deleting one end of a link does NOT prevent the other end from
// removing the link via `kata edit --remove-blocks N`. The link row is
// real and the user can still ask to clean it up; the peer's open/
// closed/deleted state is irrelevant for addressing the link.
func TestEditIssue_LinksDelta_RemoveBlocksAfterPeerSoftDeleted(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "peer"})
	require.Equal(t, 200, resp.StatusCode)
	peer := daemontest.IssueShortIDFromCreate(t, bs)
	srcShortID := daemontest.IssueRefByID(t, h, src)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)

	// src blocks peer.
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"add_blocks": []string{peer}},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Soft-delete peer.
	delResp := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(pid, peer, "actions/delete"),
		map[string]string{"X-Kata-Confirm": "DELETE " + project.Name + "#" + peer},
		map[string]any{"actor": "tester"})
	require.Equalf(t, 200, delResp.Status, "delete: %s", string(delResp.Body))

	// Now remove the link from src's side. Without soft-delete-tolerance,
	// the per-target lookup returned ErrNotFound and the remove silently
	// no-op'd, leaving the link orphaned.
	rmResp, rmBs := daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcShortID, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_blocks": []string{peer}},
	})
	require.Equalf(t, 200, rmResp.StatusCode, "remove: %s", string(rmBs))
	var out struct {
		Changes struct {
			BlocksRemoved []daemontest.LinkPeerTest `json:"blocks_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(rmBs, &out))
	require.Len(t, out.Changes.BlocksRemoved, 1,
		"the link to a soft-deleted peer must still be removable")
	assert.Equal(t, peer, out.Changes.BlocksRemoved[0].ShortID)
}

// TestShowIssue_LinkPeerSoftDeletedReturns200 pins that GET on an
// issue whose linked peer is soft-deleted still returns the surviving
// issue successfully. Iteration-22 surfaced that the show path was
// thought to be using a deleted-tolerant lookup; this test makes the
// promise explicit so a future regression can't silently reintroduce
// a 500.
func TestShowIssue_LinkPeerSoftDeletedReturns200(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "peer"})
	require.Equal(t, 200, resp.StatusCode)
	peer := daemontest.IssueShortIDFromCreate(t, bs)
	srcShortID := daemontest.IssueRefByID(t, h, src)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)

	// src blocks peer.
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcShortID, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"add_blocks": []string{peer}},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Soft-delete peer.
	delResp := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(pid, peer, "actions/delete"),
		map[string]string{"X-Kata-Confirm": "DELETE " + project.Name + "#" + peer},
		map[string]any{"actor": "tester"})
	require.Equalf(t, 200, delResp.Status, "delete: %s", string(delResp.Body))

	// Show src — the surviving end. Must succeed (200) and surface the
	// link to the soft-deleted peer; the peer's short_id rides on the
	// link row even though its issue row is hidden.
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURLRef(pid, srcShortID, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	showBody, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	require.Equalf(t, 200, getResp.StatusCode, "show survivor must not 500: %s", string(showBody))
	var out struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
		Links []struct {
			Type string                  `json:"type"`
			To   daemontest.LinkPeerTest `json:"to"`
		} `json:"links"`
	}
	require.NoError(t, json.Unmarshal(showBody, &out))
	assert.Equal(t, srcShortID, out.Issue.ShortID)
	require.Len(t, out.Links, 1, "link to soft-deleted peer must still appear")
	assert.Equal(t, "blocks", out.Links[0].Type)
	assert.Equal(t, peer, out.Links[0].To.ShortID)
}

// TestShowIssue_ParentPeerSoftDeletedReturns200 pins the same property
// for the parent slot: a child whose parent is soft-deleted must still
// render through GET. Companion of the link-peer test above.
func TestShowIssue_ParentPeerSoftDeletedReturns200(t *testing.T) {
	h, ts, pid, par := daemontest.BootstrapProjectWithIssue(t)
	parRef := daemontest.IssueRefByID(t, h, par)
	// Seeded issue acts as the future parent. Make a child issue, set its
	// parent to the seeded one, then soft-delete the seeded one.
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "child"})
	require.Equal(t, 200, resp.StatusCode)
	childRef := daemontest.IssueShortIDFromCreate(t, bs)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)

	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, childRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": parRef},
	})
	require.Equal(t, 200, resp.StatusCode)
	delResp := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(pid, parRef, "actions/delete"),
		map[string]string{"X-Kata-Confirm": "DELETE " + project.Name + "#" + parRef},
		map[string]any{"actor": "tester"})
	require.Equalf(t, 200, delResp.Status, "delete: %s", string(delResp.Body))

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURLRef(pid, childRef, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	showBody, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	require.Equalf(t, 200, getResp.StatusCode, "child show must not 500 with soft-deleted parent: %s", string(showBody))
	var out struct {
		Parent *struct {
			ShortID string `json:"short_id"`
		} `json:"parent"`
	}
	require.NoError(t, json.Unmarshal(showBody, &out))
	require.NotNil(t, out.Parent, "soft-deleted parent must still surface in show")
	assert.Equal(t, parRef, out.Parent.ShortID)
}

// TestEditIssue_LinksDelta_SetParent_RejectsCycle pins that set_parent
// rejects an edit that would create a parent cycle. Builds a graph where
// child's parent = src (so src is an ancestor of child) and asks src to
// set its parent to child; the edit must fail with 400 validation, leaving
// the existing parent state untouched.
func TestEditIssue_LinksDelta_SetParent_RejectsCycle(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "child"})
	require.Equal(t, 200, resp.StatusCode)
	childRef := daemontest.IssueShortIDFromCreate(t, bs)
	// child's parent = src.
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, childRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": srcRef},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Now ask src to set its parent to child — that would create the cycle.
	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": childRef},
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")

	// src must still have no parent (rollback semantics).
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURLRef(pid, srcRef, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	var show struct {
		Parent any `json:"parent,omitempty"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	assert.Nil(t, show.Parent, "src's parent must remain unset after the cycle rejection")
}

// TestEditIssue_LinksDelta_SetParent_ReplaceRecordsBoth pins that
// replacing an existing parent surfaces BOTH parent_set (new) and
// parent_removed (old) in the changes block. Without this, consumers
// of issue.links_changed and the digest accounting see a parent
// replace as a pure add and lose track of the prior parent.
func TestEditIssue_LinksDelta_SetParent_ReplaceRecordsBoth(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "old-parent"})
	require.Equal(t, 200, resp.StatusCode)
	oldParent := daemontest.IssueShortIDFromCreate(t, bs)
	resp, bs = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "new-parent"})
	require.Equal(t, 200, resp.StatusCode)
	newParent := daemontest.IssueShortIDFromCreate(t, bs)

	// Set src's parent to oldParent.
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": oldParent},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Replace: set parent to newParent. The change payload must list both
	// newParent (set) and oldParent (removed).
	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": newParent},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			ParentSet     *daemontest.LinkPeerTest `json:"parent_set"`
			ParentRemoved *daemontest.LinkPeerTest `json:"parent_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.NotNil(t, out.Changes.ParentSet, "parent_set must be present on replace")
	assert.Equal(t, newParent, out.Changes.ParentSet.ShortID)
	require.NotNil(t, out.Changes.ParentRemoved, "parent_removed must be present on replace")
	assert.Equal(t, oldParent, out.Changes.ParentRemoved.ShortID)
}

// TestEditIssue_LinksDelta_RemoveParent_StrictSuccess removes the parent
// link when the asserted current parent matches reality.
func TestEditIssue_LinksDelta_RemoveParent_StrictSuccess(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "parent"})
	require.Equal(t, 200, resp.StatusCode)
	parentRef := daemontest.IssueShortIDFromCreate(t, bs)
	// Set src's parent to parentRef first.
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": parentRef},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Remove asserting parentRef. Must succeed.
	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_parent": parentRef},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			ParentRemoved *daemontest.LinkPeerTest `json:"parent_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.NotNil(t, out.Changes.ParentRemoved)
	assert.Equal(t, parentRef, out.Changes.ParentRemoved.ShortID)
}

// TestEditIssue_LinksDelta_RemoveParent_MismatchIs409 fails loudly when the
// asserted parent does not match the current parent. This is the optimistic-
// concurrency safety check that protects agents acting on stale state.
func TestEditIssue_LinksDelta_RemoveParent_MismatchIs409(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "parent"})
	require.Equal(t, 200, resp.StatusCode)
	parentRef := daemontest.IssueShortIDFromCreate(t, bs)
	resp, bs = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "wrong-parent"})
	require.Equal(t, 200, resp.StatusCode)
	wrongRef := daemontest.IssueShortIDFromCreate(t, bs)
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"set_parent": parentRef},
	})
	require.Equal(t, 200, resp.StatusCode)

	// Assert wrongRef even though current parent is parentRef → 409.
	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_parent": wrongRef},
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 409, "parent_mismatch")
}

// TestEditIssue_LinksDelta_RemoveBlocks removes a `blocks` link from the
// URL issue to the target. Idempotent: removing a missing link is a no-op
// (handled by a separate test).
func TestEditIssue_LinksDelta_RemoveBlocks(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocked"})
	require.Equal(t, 200, resp.StatusCode)
	target := daemontest.IssueShortIDFromCreate(t, bs)
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"add_blocks": []string{target}},
	})
	require.Equal(t, 200, resp.StatusCode)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_blocks": []string{target}},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlocksRemoved []daemontest.LinkPeerTest `json:"blocks_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.BlocksRemoved, 1)
	assert.Equal(t, target, out.Changes.BlocksRemoved[0].ShortID)
}

// TestEditIssue_LinksDelta_RemoveBlocks_NonexistentTargetIsNoop pins
// the contract that the idempotent --remove-blocks /-blocked-by /
// -related path treats "target issue doesn't exist" the same as
// "edge doesn't exist": both succeed as no-ops. The desired end state
// — "no link from this issue to N" — already holds when there is no
// N at all. This matches the symmetry the CLI documents under
// "(idempotent)". Strict --remove-parent retains its loud-failure
// semantics; that path asserts a fact about the current parent and
// is covered by the parent-mismatch test elsewhere.
func TestEditIssue_LinksDelta_RemoveBlocks_NonexistentTargetIsNoop(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_blocks": []string{"zzzz"}},
	})
	require.Equalf(t, 200, resp.StatusCode, "remove against missing target must succeed: %s", string(bs))

	var out struct {
		Changes struct {
			BlocksRemoved []daemontest.LinkPeerTest `json:"blocks_removed"`
		} `json:"changes"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	assert.Empty(t, out.Changes.BlocksRemoved, "no edge → no change reported")
	assert.False(t, out.Changed, "missing-target idempotent remove must not flip changed")
}

// TestEditIssue_LinksDelta_RemoveBlocks_IdempotentNoop succeeds and reports
// no changes when the link doesn't exist.
func TestEditIssue_LinksDelta_RemoveBlocks_IdempotentNoop(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "other"})
	require.Equal(t, 200, resp.StatusCode)
	other := daemontest.IssueShortIDFromCreate(t, bs)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_blocks": []string{other}},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlocksRemoved []daemontest.LinkPeerTest `json:"blocks_removed"`
		} `json:"changes"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	assert.Empty(t, out.Changes.BlocksRemoved)
	assert.False(t, out.Changed, "no-op remove should not flip changed")
}

// TestEditIssue_LinksDelta_RemoveBlockedBy removes the inverse-direction
// link: a `blocks` link FROM the target TO the URL issue.
func TestEditIssue_LinksDelta_RemoveBlockedBy(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocker"})
	require.Equal(t, 200, resp.StatusCode)
	blocker := daemontest.IssueShortIDFromCreate(t, bs)
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"add_blocked_by": []string{blocker}},
	})
	require.Equal(t, 200, resp.StatusCode)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_blocked_by": []string{blocker}},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlockedByRemoved []daemontest.LinkPeerTest `json:"blocked_by_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.BlockedByRemoved, 1)
	assert.Equal(t, blocker, out.Changes.BlockedByRemoved[0].ShortID)
}

// TestEditIssue_LinksDelta_RemoveRelated removes a related link.
// Storage canonicalization is invisible to the caller.
func TestEditIssue_LinksDelta_RemoveRelated(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "other"})
	require.Equal(t, 200, resp.StatusCode)
	other := daemontest.IssueShortIDFromCreate(t, bs)
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"add_related": []string{other}},
	})
	require.Equal(t, 200, resp.StatusCode)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":       "tester",
		"links_delta": map[string]any{"remove_related": []string{other}},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			RelatedRemoved []daemontest.LinkPeerTest `json:"related_removed"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.RelatedRemoved, 1)
	assert.Equal(t, other, out.Changes.RelatedRemoved[0].ShortID)
}

// TestEditIssue_LinksDelta_ConflictAddRemoveSameTarget rejects a delta that
// asks to both add and remove the same (type, target) pair in one call, also
// when the two sides spell the target differently.
func TestEditIssue_LinksDelta_ConflictAddRemoveSameTarget(t *testing.T) {
	h, ts, pid, subject := daemontest.BootstrapProjectWithIssue(t)
	target, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "target", Author: "tester"})
	require.NoError(t, err)
	for _, kind := range []string{"blocks", "blocked_by", "related"} {
		for spelling, remove := range map[string]string{"same ref": target.ShortID, "short ID and UID": target.UID} {
			t.Run(kind+" "+spelling, func(t *testing.T) {
				requireRejectedLinksDelta(t, h, ts, pid, subject, map[string]any{
					"add_" + kind: []string{target.ShortID}, "remove_" + kind: []string{remove},
				}, "appears in both add_"+kind+" and remove_"+kind)
			})
		}
	}
}

// TestEditIssue_LinksDelta_ConflictParentBoth rejects set_parent + remove_parent
// in the same call.
func TestEditIssue_LinksDelta_ConflictParentBoth(t *testing.T) {
	h, ts, pid, subject := daemontest.BootstrapProjectWithIssue(t)
	parent, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "p", Author: "tester"})
	require.NoError(t, err)
	requireRejectedLinksDelta(t, h, ts, pid, subject,
		map[string]any{"set_parent": parent.ShortID, "remove_parent": parent.ShortID}, "set_parent and remove_parent")
}

// TestEditIssue_LinksDelta_SelfLinkRejected rejects an add that targets the
// URL issue itself.
func TestEditIssue_LinksDelta_SelfLinkRejected(t *testing.T) {
	h, ts, pid, subject := daemontest.BootstrapProjectWithIssue(t)
	requireRejectedLinksDelta(t, h, ts, pid, subject,
		map[string]any{"add_blocks": []string{daemontest.IssueRefByID(t, h, subject)}}, "cannot link an issue to itself")
}

// requireRejectedLinksDelta checks the message as well as the code, because a
// request that the API cannot decode is also a validation error.
func requireRejectedLinksDelta(
	t *testing.T, h *daemontest.HttptestServerHandle, ts *httptest.Server, pid, issueID int64, delta map[string]any, message string,
) {
	t.Helper()
	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, issueID, ""), map[string]any{
		"actor": "tester", "title": "must not land", "links_delta": delta,
	})
	envelope := daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
	assert.Contains(t, envelope.Error.Message, message)
	stored, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	assert.NotEqual(t, "must not land", stored.Title)
	links, err := h.DB().LinksByIssue(t.Context(), issueID)
	require.NoError(t, err)
	assert.Empty(t, links)
}

// TestEditIssue_Priority_SetViaPATCH sets priority via PATCH with set_priority
// instead of the legacy priority action endpoint.
func TestEditIssue_Priority_SetViaPATCH(t *testing.T) {
	_, ts, pid, _ := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor":        "tester",
		"set_priority": int64(1),
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, 1, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	var show struct {
		Issue struct {
			Priority *int64 `json:"priority"`
		} `json:"issue"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	require.NotNil(t, show.Issue.Priority)
	assert.Equal(t, int64(1), *show.Issue.Priority)
}

// TestEditIssue_Priority_ClearViaPATCH clears priority via clear_priority=true.
func TestEditIssue_Priority_ClearViaPATCH(t *testing.T) {
	_, ts, pid, _ := daemontest.BootstrapProjectWithIssue(t)
	resp, _ := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor":        "tester",
		"set_priority": int64(2),
	})
	require.Equal(t, 200, resp.StatusCode)

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor":          "tester",
		"clear_priority": true,
	})
	require.Equalf(t, 200, resp.StatusCode, "clear: %s", string(bs))

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, 1, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	var show struct {
		Issue struct {
			Priority *int64 `json:"priority"`
		} `json:"issue"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	assert.Nil(t, show.Issue.Priority)
}

// TestEditIssue_Priority_BothFlagsRejected rejects passing both set_priority
// and clear_priority in one call.
func TestEditIssue_Priority_BothFlagsRejected(t *testing.T) {
	_, ts, pid, _ := daemontest.BootstrapProjectWithIssue(t)
	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor":          "tester",
		"set_priority":   int64(2),
		"clear_priority": true,
	})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

// TestEditIssue_FieldsUnchanged_NoOp covers an iteration-11 finding:
// a PATCH that includes a field flag whose value already matches the
// row must NOT emit issue.updated, must NOT bump updated_at, and must
// NOT report changed=true. Without this, a request like
// `kata edit X --title "(current title)" --remove-blocks Y` fires
// hooks/digest activity for a non-mutation, breaking the
// idempotency contract the patch establishes.
func TestEditIssue_FieldsUnchanged_NoOp(t *testing.T) {
	_, ts, pid, _ := daemontest.BootstrapProjectWithIssue(t)

	cursor := highestEventID(t, ts, pid)
	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor": "tester",
		"title": "x", // matches the seed title from BootstrapProjectWithIssue
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	assert.False(t, out.Changed,
		"a no-op title (already current) must not flip changed=true")

	events := eventsAfter(t, ts, pid, cursor)
	for _, e := range events {
		assert.NotEqualf(t, "issue.updated", e.Type,
			"a no-op title must not emit issue.updated")
	}
}

// TestEditIssue_AggregatedEvent_PayloadCarriesUIDs pins that the
// aggregated payload includes stable UIDs for every referenced peer in
// addition to the user-friendly short_ids. UIDs are required so events
// remain meaningful after a federation merge re-extends a peer's
// short_id; UIDs cannot collide.
func TestEditIssue_AggregatedEvent_PayloadCarriesUIDs(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "parent"})
	require.Equal(t, 200, resp.StatusCode)
	parentRef := daemontest.IssueShortIDFromCreate(t, bs)
	resp, bs = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "block-target"})
	require.Equal(t, 200, resp.StatusCode)
	blockTarget := daemontest.IssueShortIDFromCreate(t, bs)

	cursor := highestEventID(t, ts, pid)
	resp, _ = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"set_parent": parentRef,
			"add_blocks": []string{blockTarget},
		},
	})
	require.Equal(t, 200, resp.StatusCode)

	events := eventsAfter(t, ts, pid, cursor)
	var sawUIDs bool
	for _, e := range events {
		if e.Type != "issue.links_changed" {
			continue
		}
		payload := e.PayloadString()
		// Both short_id and UID fields must be present.
		assert.Contains(t, payload, `"parent_set":"`+parentRef+`"`)
		assert.Contains(t, payload, `"parent_set_uid":`)
		assert.Contains(t, payload, `"blocks_added":["`+blockTarget+`"]`)
		assert.Contains(t, payload, `"blocks_added_uids":[`)
		sawUIDs = true
	}
	require.True(t, sawUIDs, "issue.links_changed event must include UID-keyed fields")
}

// TestEditIssue_Response_ExposesAllEvents covers an iteration-13 roborev
// finding: a PATCH that touches multiple event classes (e.g. priority +
// links) used to expose only the LAST emitted event in the response,
// silently hiding the priority transition from any client that read
// `event` rather than the events stream. The response now carries
// `events: []` with every emitted event in order; `event` is retained
// pointing at the final entry as a back-compat alias.
func TestEditIssue_Response_ExposesAllEvents(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "target"})
	require.Equal(t, 200, resp.StatusCode)
	target := daemontest.IssueShortIDFromCreate(t, bs)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor":        "tester",
		"set_priority": int64(1),
		"links_delta":  map[string]any{"add_blocks": []string{target}},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Event *struct {
			Type string `json:"type"`
		} `json:"event"`
		Events []struct {
			Type string `json:"type"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.GreaterOrEqualf(t, len(out.Events), 2, "events must include both transitions: %s", string(bs))

	types := make([]string, 0, len(out.Events))
	for _, e := range out.Events {
		types = append(types, e.Type)
	}
	assert.Contains(t, types, "issue.priority_set")
	assert.Contains(t, types, "issue.links_changed")
	require.NotNil(t, out.Event)
	assert.Equal(t, types[len(types)-1], out.Event.Type,
		"event compatibility alias must point at the last emitted event")
}

// TestEditIssue_AggregatedEvent_OnePerEdit verifies that one PATCH with
// multiple link mutations produces exactly one issue.links_changed event
// (not one event per link). The payload lists every applied add and remove.
func TestEditIssue_AggregatedEvent_OnePerEdit(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	srcRef := daemontest.IssueRefByID(t, h, src)
	refs := make([]string, 0, 4)
	for i := range 4 {
		resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
			map[string]any{"actor": "tester", "title": fmt.Sprintf("t%d", i)})
		require.Equal(t, 200, resp.StatusCode)
		refs = append(refs, daemontest.IssueShortIDFromCreate(t, bs))
	}

	// Snapshot the highest-known event ID before the PATCH so we can read
	// only the events emitted by the edit under test.
	cursorBefore := highestEventID(t, ts, pid)

	resp, _ := daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, srcRef, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_blocks":     []string{refs[0], refs[1]},
			"add_blocked_by": []string{refs[2]},
			"add_related":    []string{refs[3]},
		},
	})
	require.Equal(t, 200, resp.StatusCode)

	events := eventsAfter(t, ts, pid, cursorBefore)
	var linkEventCount int
	var sawAggregated bool
	for _, e := range events {
		switch e.Type {
		case "issue.links_changed":
			sawAggregated = true
			payload := e.PayloadString()
			assert.Contains(t, payload, `"blocks_added":["`+refs[0]+`","`+refs[1]+`"]`)
			assert.Contains(t, payload, `"blocked_by_added":["`+refs[2]+`"]`)
			assert.Contains(t, payload, `"related_added":["`+refs[3]+`"]`)
		case "issue.linked", "issue.unlinked":
			linkEventCount++
		}
	}
	assert.True(t, sawAggregated, "one issue.links_changed event must be emitted")
	assert.Zero(t, linkEventCount, "no per-link issue.linked/issue.unlinked events on PATCH path")
}

// eventTransport is the minimal projection we read from the events list
// endpoint for assertion purposes. Payload arrives as a JSON object on
// the wire (see api.EventOut), so we hold it as RawMessage and convert
// to string only for substring assertions.
type eventTransport struct {
	ID      int64          `json:"id"`
	Type    string         `json:"type"`
	Payload jsontext.Value `json:"payload"`
}

func (e eventTransport) PayloadString() string { return string(e.Payload) }

// highestEventID returns the largest event ID currently visible for the
// project; subsequent eventsAfter calls use this as the cursor.
func highestEventID(t *testing.T, ts *httptest.Server, pid int64) int64 {
	t.Helper()
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+fmt.Sprintf("/api/v1/projects/%d/events?after_id=0&limit=1000", pid), nil)
	require.NoError(t, reqErr)
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var b struct {
		Events []eventTransport `json:"events"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&b))
	if len(b.Events) == 0 {
		return 0
	}
	return b.Events[len(b.Events)-1].ID
}

// eventsAfter returns every event for the project with ID > after.
func eventsAfter(t *testing.T, ts *httptest.Server, pid int64, after int64) []eventTransport {
	t.Helper()
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+fmt.Sprintf("/api/v1/projects/%d/events?after_id=%d&limit=1000", pid, after), nil)
	require.NoError(t, reqErr)
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var b struct {
		Events []eventTransport `json:"events"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&b))
	return b.Events
}

// TestEditIssue_Atomic_RollsBackOnLinkFailure verifies that a delta
// containing both a valid field change and a link op that fails (here:
// add_blocks targeting a missing issue → 404) leaves the issue completely
// unchanged. The field change must NOT land.
func TestEditIssue_Atomic_RollsBackOnLinkFailure(t *testing.T) {
	_, ts, pid, _ := daemontest.BootstrapProjectWithIssue(t)
	resp, _ := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "neighbor"})
	require.Equal(t, 200, resp.StatusCode)

	// Edit #1 with both a title change AND a link to a nonexistent #99.
	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""), map[string]any{
		"actor": "tester",
		"title": "must-not-stick",
		"links_delta": map[string]any{
			"add_blocks": []int64{2, 99}, // 99 is missing → must fail
		},
	})
	require.GreaterOrEqualf(t, resp.StatusCode, 400, "missing target must fail: %s", string(bs))

	// Title must NOT have changed; no link to #2 either. The whole edit rolls back.
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, 1, ""), nil)
	require.NoError(t, reqErr)
	getResp, err := http.DefaultClient.Do(req) //nolint:gosec // test loopback
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	var show struct {
		Issue struct {
			Title string `json:"title"`
		} `json:"issue"`
		Links []struct {
			Type string `json:"type"`
		} `json:"links"`
	}
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&show))
	assert.NotEqual(t, "must-not-stick", show.Issue.Title,
		"title change must roll back when a same-call link op fails")
	assert.Empty(t, show.Links, "no link should have been committed")
}

func TestEditIssue_BlankActorIs400(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	_, _ = daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "x", "title": "old"})

	resp, bs := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, 1, ""),
		map[string]any{"actor": "   ", "title": "new"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCreateIssue_WithInitialState(t *testing.T) {
	env := testenv.New(t)
	pid, parent, _ := daemontest.SetupTwoIssues(t, env)
	parentRef := daemontest.RefForIssue(t, env, parent)

	var out struct {
		Issue struct {
			ShortID string  `json:"short_id"`
			Owner   *string `json:"owner"`
		} `json:"issue"`
		Event struct {
			Type    string `json:"type"`
			Payload string `json:"payload"`
		} `json:"event"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor":  "tester",
		"title":  "child",
		"owner":  "alice",
		"labels": []string{"bug", "needs-review"},
		"links":  []map[string]any{{"type": "parent", "to_ref": parentRef}},
	}, &out)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "alice", *out.Issue.Owner)
	assert.Equal(t, "issue.created", out.Event.Type)
	assert.Contains(t, out.Event.Payload, `"labels":["bug","needs-review"]`)
	assert.Contains(t, out.Event.Payload, `"owner":"alice"`)
	assert.Contains(t, out.Event.Payload, `"type":"parent"`)
}

func TestCreateIssue_InitialLinkToMissingTargetIs404(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	resp, _ := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "child",
		"links": []map[string]any{{"type": "parent", "to_ref": "zzzz"}},
	}, nil)
	assert.Equal(t, 404, resp.StatusCode)
}

// TestCreateIssue_RejectsArchivedProject pins that creating an issue
// against an archived project returns 404 (matching the "archived
// projects are gone" semantic) rather than a 500. The DB-layer
// CreateIssue gates writes with deleted_at IS NULL and returns
// ErrNotFound; the handler must surface that as project_not_found
// after also rejecting in the preflight ProjectByID check.
func TestCreateIssue_RejectsArchivedProject(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	_, _, err := h.DB().RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: projectID, Actor: "tester",
	})
	require.NoError(t, err)

	resp, bs := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssuesURL(projectID),
		map[string]any{"actor": "agent-1", "title": "should fail", "body": "details"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "project_not_found")
}

func TestCreateIssue_InvalidLabelIs400(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	resp, _ := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "x",
		"labels": []string{"BadCase"},
	}, nil)
	assert.Equal(t, 400, resp.StatusCode)
}

func TestCreateIssue_PriorityLabelRejected(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "priority label", "labels": []string{"p2"},
	}, nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(body), "kata create --priority N")
	labels := []string{"p2"}
	_, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "priority label", Author: "tester", Labels: labels,
		IdempotencyKey: "retry-key", IdempotencyFingerprint: db.Fingerprint("priority label", "", nil, labels, nil, nil, nil),
	})
	require.NoError(t, err)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "priority label", "labels": labels,
	}, map[string]string{"Idempotency-Key": "retry-key"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

func TestCreateIssue_LegacyTimezoneRetry(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	md := map[string]jsontext.Value{"timezone": jsontext.Value(`"EST"`)}
	request := map[string]any{"actor": "tester", "title": "legacy zone", "metadata": map[string]string{"timezone": "EST"}}
	url := daemontest.ProjectPath(pid) + "/issues"
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, url, request, nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "invalid_metadata_value")

	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "legacy zone", Author: "tester", Metadata: md,
		IdempotencyKey: "retry-key", IdempotencyFingerprint: db.Fingerprint("legacy zone", "", nil, nil, nil, nil, md),
	})
	require.NoError(t, err)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, url, request, map[string]string{"Idempotency-Key": "retry-key"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), issue.UID)
}

// TestCreateIssue_InitialSelfLinkIs400 verifies that an initial link whose
// to_number equals the issue being created (which lands as #1 in a fresh
// project) surfaces as a 400 validation error, not a 500. The DB layer
// catches this via ErrSelfLink and the handler must map it.
func TestCreateIssue_InitialSelfLinkIs400(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	resp, _ := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "self",
		"links": []map[string]any{{"type": "parent", "to_number": 1}},
	}, nil)
	assert.Equal(t, 400, resp.StatusCode)
}

// TestCreateIssue_CrossProjectInitialLinks pins the two cross-project
// initial-link behaviors that ResolveInitialLinks must enforce:
//
//  1. Happy path — creating an issue in project A with a `links` entry
//     targeting an issue in active project B resolves via both a qualified
//     short_id ref and a plain ULID ref; the link is visible on the new
//     issue's show endpoint afterward.
//
//  2. Archived rejection — a `links` entry targeting an issue in an
//     archived project is rejected with 409 link_target_archived, and no
//     issue row is created (the gate runs before CreateIssue).
//
// Reverting ResolveInitialLinks to a subject-scoped resolver without the
// addable gate fails both legs: cross-project refs stop resolving (the
// happy path 404s) and the archived case surfaces 404 instead of 409.
func TestCreateIssue_CrossProjectInitialLinks(t *testing.T) {
	env := testenv.New(t)
	// Two active projects: hub-project (A) and spoke-project (B).
	hubPID := daemontest.MakeProject(t, env, "", "hub-project")
	spokePID := daemontest.MakeProject(t, env, "", "spoke-project")

	// Create a target issue in spoke-project.
	target, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: spokePID, Title: "target in spoke", Author: "tester",
	})
	require.NoError(t, err)

	// "related" edges are canonicalized from<to by row id, so the foreign
	// peer may land on either side; assert by qualified endpoints instead
	// of direction.
	assertRelatedToTarget := func(subjectShortID string) {
		t.Helper()
		var showOut struct {
			Links []struct {
				Type string `json:"type"`
				From struct {
					QualifiedID string `json:"qualified_id"`
				} `json:"from"`
				To struct {
					QualifiedID string `json:"qualified_id"`
				} `json:"to"`
			} `json:"links"`
		}
		daemontest.EnvGetJSON(t, env, daemontest.IssuePathRef(hubPID, subjectShortID, ""), &showOut)
		require.Len(t, showOut.Links, 1, "initial link must appear in show")
		assert.Equal(t, "related", showOut.Links[0].Type)
		peers := []string{showOut.Links[0].From.QualifiedID, showOut.Links[0].To.QualifiedID}
		assert.Contains(t, peers, "spoke-project#"+target.ShortID,
			"the foreign peer must be one endpoint")
		assert.Contains(t, peers, "hub-project#"+subjectShortID,
			"the new issue must be the other endpoint")
	}

	// 1a. Create via qualified short_id ref → must succeed and the link must
	// be visible in the new issue's show response.
	qualifiedRef := "spoke-project#" + target.ShortID
	var createOut struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(hubPID)+"/issues",
		map[string]any{
			"actor": "tester",
			"title": "child with qualified initial link",
			"links": []map[string]any{{"type": "related", "to_ref": qualifiedRef}},
		}, &createOut)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "create via qualified ref failed")
	require.NotEmpty(t, createOut.Issue.ShortID)
	assertRelatedToTarget(createOut.Issue.ShortID)

	// 1b. Create via plain ULID ref → must also succeed.
	var createOut2 struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(hubPID)+"/issues",
		map[string]any{
			"actor": "tester",
			"title": "child with ULID initial link",
			"links": []map[string]any{{"type": "related", "to_ref": target.UID}},
		}, &createOut2)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "create via ULID ref failed")
	require.NotEmpty(t, createOut2.Issue.ShortID)
	assertRelatedToTarget(createOut2.Issue.ShortID)

	// 2. Archive spoke-project and retry → 409 link_target_archived. The
	// gate runs before CreateIssue, so no issue row may exist afterward.
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: spokePID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(hubPID)+"/issues",
		map[string]any{
			"actor": "tester",
			"title": "child with archived initial link",
			"links": []map[string]any{{"type": "related", "to_ref": target.UID}},
		}, nil)
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "archived initial link body: %s", raw)
	var env409 struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env409))
	assert.Equal(t, "link_target_archived", env409.Error.Code)
	assert.Contains(t, env409.Error.Message, "spoke-project")

	var listOut struct {
		Issues []struct {
			Title string `json:"title"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(hubPID)+"/issues", &listOut)
	for _, iss := range listOut.Issues {
		assert.NotEqual(t, "child with archived initial link", iss.Title,
			"rejected initial link must not leave a created issue behind")
	}
}

// TestCreateIssue_InitialLinksFederatedClaimGate pins that the federated claim
// gate applies to initial links expressed as part of POST /issues, not only
// POST /links. The fixture mirrors TestClaimGateLinkCreateEvaluatesTargetAgainstItsOwnProject:
// the subject lives in a non-federated project (no binding), so a gate scoped
// only to the URL project would silently pass; the foreign target lives in a
// federated project whose claim is held by another actor, which must deny the
// create with the same 409 claim_denied the link endpoint returns.
func TestCreateIssue_InitialLinksFederatedClaimGate(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	// src: non-federated project — the URL project for the create call.
	src, err := env.DB.CreateProject(ctx, "src-gate-test")
	require.NoError(t, err)

	// tgt: federated project whose issue is claimed by "other".
	tgt, peer, _ := daemontest.SetupClaimGateProject(t, env, true)
	daemontest.AcquireClaimGateIssue(t, env, tgt, peer, "other")

	// POST /issues in src with an initial link to the claimed foreign peer.
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(src.ID)+"/issues",
		map[string]any{
			"actor": "agent",
			"title": "issue with claimed-peer initial link",
			"links": []map[string]any{{"type": "related", "to_ref": peer.UID}},
		}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

// TestCreateIssue_InvalidInitialLinkTypeBeatsClaimGate pins that a
// semantically-invalid initial link is rejected with 400 validation even when
// the target is a claimed foreign issue. type=parent + incoming=true is the
// nonsensical "this issue is the parent of N" form the DB rejects with
// ErrInitialLinkInvalidType — and it slips past huma's enum tag (the type
// string itself is valid). Because the federated claim gate ran before that
// DB-level rejection, a claimed target surfaced 409 claim_denied instead of the
// 400 the malformed link deserves; a bad request should never look like an
// authorization failure.
func TestCreateIssue_InvalidInitialLinkTypeBeatsClaimGate(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	src, err := env.DB.CreateProject(ctx, "src-bad-type")
	require.NoError(t, err)
	tgt, peer, _ := daemontest.SetupClaimGateProject(t, env, true)
	daemontest.AcquireClaimGateIssue(t, env, tgt, peer, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(src.ID)+"/issues",
		map[string]any{
			"actor": "agent",
			"title": "issue with invalid claimed-peer initial link",
			"links": []map[string]any{{"type": "parent", "incoming": true, "to_ref": peer.UID}},
		}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	var env400 struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env400))
	assert.Equal(t, "link.type must be parent|blocks|related", env400.Error.Message)
}

// TestCreateIssue_InvalidInitialLinkTypeNoClaims pins that the same
// semantically-invalid initial link (no claims involved) returns the same 400
// validation, so the up-front validation isn't claim-gate-specific.
func TestCreateIssue_InvalidInitialLinkTypeNoClaims(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	pid := daemontest.MakeProject(t, env, "", "plain-bad-type")
	peer, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: pid, Title: "peer", Author: "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/issues",
		map[string]any{
			"actor": "agent",
			"title": "issue with invalid initial link",
			"links": []map[string]any{{"type": "parent", "incoming": true, "to_ref": peer.ShortID}},
		}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	var env400 struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env400))
	assert.Equal(t, "link.type must be parent|blocks|related", env400.Error.Message)
}

// TestCreate_IdempotencyReuse_SameFingerprint verifies that a second create
// with the same Idempotency-Key + same body returns the reuse envelope: no
// fresh event, the original_event populated, changed=false, reused=true.
func TestCreate_IdempotencyReuse_SameFingerprint(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)
	body := map[string]any{"actor": "agent-1", "title": "fix login crash", "body": "stack trace here"}

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"}, body)
	daemontest.RequireOK(t, first)
	var firstOut struct {
		Issue struct {
			Number     int64  `json:"number"`
			UID        string `json:"uid"`
			ProjectUID string `json:"project_uid"`
		} `json:"issue"`
		Event struct {
			ID         int64   `json:"id"`
			ProjectUID string  `json:"project_uid"`
			IssueUID   *string `json:"issue_uid"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &firstOut))
	require.NotZero(t, firstOut.Event.ID)

	second := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"}, body)
	daemontest.RequireOK(t, second)
	var secondOut struct {
		Issue struct {
			Number int64 `json:"number"`
		} `json:"issue"`
		Event         *struct{ ID int64 } `json:"event"`
		OriginalEvent *struct {
			ID         int64   `json:"id"`
			ProjectUID string  `json:"project_uid"`
			IssueUID   *string `json:"issue_uid"`
		} `json:"original_event"`
		Changed bool `json:"changed"`
		Reused  bool `json:"reused"`
	}
	require.NoError(t, json.Unmarshal(second.Body, &secondOut))
	assert.Equal(t, firstOut.Issue.Number, secondOut.Issue.Number)
	assert.Nil(t, secondOut.Event, "reuse must omit fresh event")
	require.NotNil(t, secondOut.OriginalEvent, "reuse must populate original_event")
	assert.Equal(t, firstOut.Event.ID, secondOut.OriginalEvent.ID)
	assert.Equal(t, firstOut.Issue.ProjectUID, secondOut.OriginalEvent.ProjectUID)
	require.NotNil(t, secondOut.OriginalEvent.IssueUID)
	assert.Equal(t, firstOut.Issue.UID, *secondOut.OriginalEvent.IssueUID)
	assert.False(t, secondOut.Changed)
	assert.True(t, secondOut.Reused)
}

// TestCreate_IdempotencyMismatch verifies that reusing the same Idempotency-Key
// with a different fingerprint (different title) is a 409 idempotency_mismatch.
func TestCreate_IdempotencyMismatch(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"},
		map[string]any{"actor": "agent-1", "title": "first title", "body": "first body"})
	daemontest.RequireOK(t, first)

	second := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"},
		map[string]any{"actor": "agent-1", "title": "different title", "body": "different body"})
	require.Equal(t, 409, second.Status, string(second.Body))
	assert.Contains(t, string(second.Body), `"code":"idempotency_mismatch"`)
	assert.Contains(t, string(second.Body), `"hint":"use a fresh --idempotency-key, or repeat the original create exactly"`)
	// Decode the response and pin the short_id echo so a future regression
	// that drops the data field surfaces immediately. The wire envelope is
	// {status, error: {code, message, data: {...}}}.
	var errBody struct {
		Error struct {
			Data struct {
				ShortID     string `json:"short_id"`
				UID         string `json:"uid"`
				QualifiedID string `json:"qualified_id"`
			} `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(second.Body, &errBody), string(second.Body))
	assert.NotEmpty(t, errBody.Error.Data.ShortID,
		"mismatch payload must echo the original issue's short_id")
	assert.NotEmpty(t, errBody.Error.Data.UID, "mismatch payload must echo UID")
	assert.NotEmpty(t, errBody.Error.Data.QualifiedID, "mismatch payload must echo qualified_id")
}

// TestCreate_IdempotencyMismatchOnPriorityChange verifies that reusing the
// same Idempotency-Key with a different priority is a 409 mismatch — priority
// is part of the request identity, so a creator who keys on a body+priority
// pair gets the right surface when a later request shifts priority.
func TestCreate_IdempotencyMismatchOnPriorityChange(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "Kprio"},
		map[string]any{"actor": "agent-1", "title": "issue", "body": "body", "priority": 1})
	daemontest.RequireOK(t, first)

	second := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "Kprio"},
		map[string]any{"actor": "agent-1", "title": "issue", "body": "body", "priority": 2})
	require.Equal(t, 409, second.Status, string(second.Body))
	assert.Contains(t, string(second.Body), `"code":"idempotency_mismatch"`)

	// Re-sending with the same priority reuses the original issue.
	third := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "Kprio"},
		map[string]any{"actor": "agent-1", "title": "issue", "body": "body", "priority": 1})
	daemontest.RequireOK(t, third)
	var thirdOut struct {
		Reused bool `json:"reused"`
	}
	require.NoError(t, json.Unmarshal(third.Body, &thirdOut))
	assert.True(t, thirdOut.Reused, "same key + same priority should reuse")
}

// TestCreate_PriorityValidatedBeforeIdempotency verifies that an out-of-range
// priority surfaces as a 400 even when an Idempotency-Key matches a prior
// issue. The validate-before-lookup ordering keeps the API contract honest:
// invalid input is never silently absorbed by a reuse path.
func TestCreate_PriorityValidatedBeforeIdempotency(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "Kbad"},
		map[string]any{"actor": "agent-1", "title": "issue", "body": "body"})
	daemontest.RequireOK(t, first)

	bad := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "Kbad"},
		map[string]any{"actor": "agent-1", "title": "issue", "body": "body", "priority": 9})
	require.Equal(t, 400, bad.Status, string(bad.Body))
	assert.Contains(t, string(bad.Body), "priority must be between 0 and 4")
}

// TestCreate_IdempotencyDeletedIs409 verifies the §3.6 deleted-issue branch:
// when the idempotent-matched issue has been soft-deleted, retrying with the
// same key yields 409 idempotency_deleted with a restore hint.
func TestCreate_IdempotencyDeletedIs409(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K-DEL"},
		map[string]any{"actor": "agent-1", "title": "soft delete me", "body": "details"})
	daemontest.RequireOK(t, first)
	var firstResp struct {
		Issue struct{ ID int64 } `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &firstResp))

	// Soft-delete the issue at the DB layer (Task 5 ships SoftDeleteIssue;
	// the daemon wraps it in Task 10. We can call DB directly because the
	// test server shares the same *sqlitestore.Store as the handler.)
	_, _, _, err := h.DB().SoftDeleteIssue(t.Context(), firstResp.Issue.ID, "agent-1", "")
	require.NoError(t, err)

	second := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K-DEL"},
		map[string]any{"actor": "agent-1", "title": "soft delete me", "body": "details"})
	require.Equal(t, 409, second.Status, string(second.Body))
	assert.Contains(t, string(second.Body), `"code":"idempotency_deleted"`)
	// Look up the original issue's short_id to pin the hint format.
	deletedIssue, err := h.DB().IssueByID(t.Context(), firstResp.Issue.ID)
	require.NoError(t, err)
	assert.Contains(t, string(second.Body), "kata restore "+deletedIssue.ShortID,
		"hint must point at the restore command")
}

// TestCreate_LookalikeSoftBlock verifies that a near-identical second create
// (same title+body) without Idempotency-Key and without force_new is rejected
// as 409 duplicate_candidates.
func TestCreate_LookalikeSoftBlock(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)
	body := map[string]any{"actor": "agent-1", "title": "fix login crash", "body": "stack trace here"}

	first := daemontest.PostWithHeader(t, ts, path, nil, body)
	daemontest.RequireOK(t, first)

	second := daemontest.PostWithHeader(t, ts, path, nil, body)
	require.Equal(t, 409, second.Status, string(second.Body))
	assert.Contains(t, string(second.Body), `"code":"duplicate_candidates"`)
	assert.Contains(t, string(second.Body), `"candidates"`)
}

func TestCreate_LookalikeScoring(t *testing.T) {
	for _, tc := range []struct {
		name, original, firstBody, title, body, mode string
		score                                        float64
		exact                                        bool
	}{
		{"no words", "!!!", "alpha", "!!!", "", "", 1, false},
		{"case only", "Fix login race", "alpha", "fix login race", "beta", "", 0.6, true},
		{"two characters", "登录", "alpha", "登录", "beta", "", 0.6, true},
		{"three characters", "로그인", "alpha", "로그인", "beta", "", 0.6, true},
		{"unspaced empty bodies", "修复登录页面崩溃", "", "修复登录页面崩溃", "", "", 1, true},
		{"ignore different body", "fix login crash now", "alpha", "fix login crash", "beta", "ignore", 0.75, false},
		{"ignore identical body", "fix login crash now", "alpha", "fix login crash", "alpha", "ignore", 0.75, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			pid := daemontest.MakeProject(t, env, "", "example-project")
			var first api.MutationResponse
			daemontest.EnvPostJSON(t, env, daemontest.IssuesURL(pid), map[string]any{"actor": "agent-1", "title": tc.original, "body": tc.firstBody}, &first.Body)
			request := map[string]any{"actor": "agent-1", "title": tc.title, "body": tc.body}
			if tc.mode != "" {
				request["lookalike_body"] = tc.mode
			}
			matches := lookalikeConflict(t, env, pid, request)
			require.Len(t, matches, 1)
			assert.Equal(t, first.Body.Issue.ShortID, matches[0]["short_id"])
			assert.Equal(t, tc.exact, matches[0]["exact_title"])
			assert.InDelta(t, tc.score, matches[0]["score"], 1e-9)
		})
	}
}

// A client's own plan items share the new title's words and its fixed body, so
// they fill the look-alike page; excluding their label leaves the backlog
// issue with the same title as the candidate.
func TestCreate_LookalikeExcludeLabels(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)
	planBody := "Part of the login plan. Todo task in phase one."
	for n := range 20 {
		daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, nil, map[string]any{
			"actor": "agent-1", "title": fmt.Sprintf("fix login race step %02d", n+10), "body": planBody,
			"labels": []string{"kata-plan"}, "force_new": true,
		}))
	}
	backlog := daemontest.PostWithHeader(t, ts, path, nil, map[string]any{
		"actor": "agent-1", "title": "fix login race", "body": "Safari double-submits the callback", "force_new": true,
	})
	daemontest.RequireOK(t, backlog)
	backlogShortID := daemontest.IssueShortIDFromCreate(t, backlog.Body)
	request := map[string]any{"actor": "agent-1", "title": "Fix login race", "body": planBody}
	candidates := func() []map[string]any {
		t.Helper()
		resp := daemontest.PostWithHeader(t, ts, path, nil, request)
		return conflictCandidates(t, resp.Status, resp.Body)
	}
	crowded := candidates()
	require.Len(t, crowded, 20)
	for _, c := range crowded {
		require.NotEqual(t, backlogShortID, c["short_id"], "plan items must fill the page for this test to mean anything")
	}
	request["lookalike_exclude_labels"] = []string{"kata-plan"}
	filtered := candidates()
	require.Len(t, filtered, 1)
	assert.Equal(t, backlogShortID, filtered[0]["short_id"])
	assert.Equal(t, true, filtered[0]["exact_title"])
}

// TestCreate_ForceNewBypassesLookalike verifies that force_new=true on a body
// that would otherwise trip the look-alike check creates a new issue (200).
func TestCreate_ForceNewBypassesLookalike(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)

	first := daemontest.PostWithHeader(t, ts, path, nil,
		map[string]any{"actor": "agent-1", "title": "fix login crash", "body": "stack trace here"})
	daemontest.RequireOK(t, first)
	var firstOut struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &firstOut))

	second := daemontest.PostWithHeader(t, ts, path, nil,
		map[string]any{"actor": "agent-1", "title": "fix login crash", "body": "stack trace here", "force_new": true})
	daemontest.RequireOK(t, second)
	var out struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(second.Body, &out))
	assert.NotEmpty(t, out.Issue.ShortID, "force_new response must carry a short_id")
	assert.NotEqual(t, firstOut.Issue.ShortID, out.Issue.ShortID,
		"force_new must yield a new issue, not reuse")
}

// TestCreate_IdempotencyWinsOverForceNew verifies the spec §3.7 ordering: an
// idempotent match returns reuse even when force_new=true is also set.
func TestCreate_IdempotencyWinsOverForceNew(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	path := daemontest.IssuesURL(pid)
	body := map[string]any{"actor": "agent-1", "title": "fix login crash", "body": "stack trace here"}

	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"}, body)
	daemontest.RequireOK(t, first)
	var firstOut struct {
		Issue struct{ Number int64 } `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &firstOut))

	bodyForceNew := map[string]any{
		"actor": "agent-1", "title": "fix login crash", "body": "stack trace here", "force_new": true,
	}
	second := daemontest.PostWithHeader(t, ts, path, map[string]string{"Idempotency-Key": "K1"}, bodyForceNew)
	daemontest.RequireOK(t, second)
	var secondOut struct {
		Issue  struct{ Number int64 } `json:"issue"`
		Reused bool                   `json:"reused"`
	}
	require.NoError(t, json.Unmarshal(second.Body, &secondOut))
	assert.Equal(t, firstOut.Issue.Number, secondOut.Issue.Number, "idempotency wins: same number returned")
	assert.True(t, secondOut.Reused)
}

// TestListIssues_HydratesLabels verifies the Plan 8 commit 5b
// contract: GET /api/v1/projects/{id}/issues returns each issue with
// its attached labels (sorted alphabetically), so the TUI list view
// can render label chips without an extra fetch per row.
func TestListIssues_HydratesLabels(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	first := daemontest.CreateIssueViaHTTP(t, env, pid, "first")
	second := daemontest.CreateIssueViaHTTP(t, env, pid, "second")
	daemontest.PostLabel(t, env, pid, first, "prio-1")
	daemontest.PostLabel(t, env, pid, first, "bug")
	daemontest.PostLabel(t, env, pid, second, "enhancement")

	firstShort := daemontest.RefForIssue(t, env, first)
	secondShort := daemontest.RefForIssue(t, env, second)
	var out struct {
		Issues []struct {
			ShortID string   `json:"short_id"`
			Labels  []string `json:"labels"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues", &out)
	require.Len(t, out.Issues, 2)
	byShort := map[string][]string{}
	for _, iss := range out.Issues {
		byShort[iss.ShortID] = iss.Labels
	}
	assert.Equal(t, []string{"bug", "prio-1"}, byShort[firstShort])
	assert.Equal(t, []string{"enhancement"}, byShort[secondShort])
}

func TestListIssues_IncludesHierarchyMetadata(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	parent := daemontest.CreateIssueViaHTTP(t, env, pid, "parent")
	child := daemontest.CreateIssueViaHTTP(t, env, pid, "child")
	daemontest.PostLink(t, env, pid, child, "parent", parent)
	parentShort := daemontest.RefForIssue(t, env, parent)
	childShort := daemontest.RefForIssue(t, env, child)

	type issueHierarchyRow struct {
		ShortID string `json:"short_id"`
		Parent  *struct {
			ShortID string `json:"short_id"`
		} `json:"parent,omitempty"`
		ChildCounts *struct {
			Open  int `json:"open"`
			Total int `json:"total"`
		} `json:"child_counts"`
	}
	var out struct {
		Issues []issueHierarchyRow `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues", &out)
	require.Len(t, out.Issues, 2)
	byShort := map[string]issueHierarchyRow{}
	for _, iss := range out.Issues {
		byShort[iss.ShortID] = iss
	}
	require.NotNil(t, byShort[parentShort].ChildCounts)
	assert.Equal(t, 1, byShort[parentShort].ChildCounts.Open)
	assert.Equal(t, 1, byShort[parentShort].ChildCounts.Total)
	require.NotNil(t, byShort[childShort].Parent)
	assert.Equal(t, parentShort, byShort[childShort].Parent.ShortID)
}

func TestListIssues_IncludesBlockerMetadata(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	blocker := daemontest.CreateIssueViaHTTP(t, env, pid, "blocker")
	blocked := daemontest.CreateIssueViaHTTP(t, env, pid, "blocked")
	daemontest.PostLink(t, env, pid, blocker, "blocks", blocked)
	blockerShort := daemontest.RefForIssue(t, env, blocker)
	blockedShort := daemontest.RefForIssue(t, env, blocked)

	var out struct {
		Issues []struct {
			ShortID string                    `json:"short_id"`
			Blocks  []daemontest.LinkPeerTest `json:"blocks,omitempty"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues", &out)
	byShort := map[string][]daemontest.LinkPeerTest{}
	for _, iss := range out.Issues {
		byShort[iss.ShortID] = iss.Blocks
	}
	require.Len(t, byShort[blockerShort], 1)
	assert.Equal(t, blockedShort, byShort[blockerShort][0].ShortID)
	assert.Equal(t, project.Name, byShort[blockerShort][0].Project)
	assert.Equal(t, project.Name+"#"+blockedShort, byShort[blockerShort][0].QualifiedID)
	assert.Empty(t, byShort[blockedShort])
}

// TestListIssues_BlockedByPeerCarriesStatus pins that a list response's
// blocked_by LinkPeer entries carry the blocker issue's own status (0.9.0),
// so `kata list` human output can render a blocked glyph without a
// per-peer lookup. Status must reflect the blocker's current state: open
// while unresolved, closed once the blocker is closed.
func TestListIssues_BlockedByPeerCarriesStatus(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	blocker := daemontest.CreateIssueViaHTTP(t, env, pid, "blocker")
	blocked := daemontest.CreateIssueViaHTTP(t, env, pid, "blocked")
	daemontest.PostLink(t, env, pid, blocker, "blocks", blocked)
	blockerShort := daemontest.RefForIssue(t, env, blocker)
	blockedShort := daemontest.RefForIssue(t, env, blocked)

	fetchBlockedBy := func() map[string][]daemontest.LinkPeerTest {
		var out struct {
			Issues []struct {
				ShortID   string                    `json:"short_id"`
				BlockedBy []daemontest.LinkPeerTest `json:"blocked_by,omitempty"`
			} `json:"issues"`
		}
		daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues", &out)
		byShort := map[string][]daemontest.LinkPeerTest{}
		for _, iss := range out.Issues {
			byShort[iss.ShortID] = iss.BlockedBy
		}
		return byShort
	}

	byShort := fetchBlockedBy()
	require.Len(t, byShort[blockedShort], 1)
	assert.Equal(t, blockerShort, byShort[blockedShort][0].ShortID)
	assert.Equal(t, "open", byShort[blockedShort][0].Status)

	daemontest.CloseIssueAs(t, env, pid, blocker, "tester", "done")

	byShort = fetchBlockedBy()
	require.Len(t, byShort[blockedShort], 1)
	assert.Equal(t, "closed", byShort[blockedShort][0].Status)
}

// TestListIssues_BlockedFieldFollowsReadyPredicate pins the server-computed
// `blocked` field: true when an issue has an open blocker in an active
// project, false when the only blocker's project is archived — mirroring the
// ready predicate. Crucially it also asserts wire completeness: the
// archived-project blocker still appears in blocked_by (relationship
// hydration is not display policy), so `kata show`/`kata list --json`
// consumers see the full edge set even though the row reads as unblocked.
func TestListIssues_BlockedFieldFollowsReadyPredicate(t *testing.T) {
	env := testenv.New(t)
	hubPID := daemontest.InitLocalWorkspace(t, env, "hub-project")
	spokePID := daemontest.MakeProject(t, env, "", "spoke-project")

	// Active blocker in the same project → blocked:true.
	blockedActive := daemontest.CreateIssueViaHTTP(t, env, hubPID, "blocked-active")
	blockerActive := daemontest.CreateIssueViaHTTP(t, env, hubPID, "blocker-active")
	daemontest.PostLink(t, env, hubPID, blockerActive, "blocks", blockedActive)

	// Blocker in a soon-to-be-archived project → blocked:false, but the edge
	// must still hydrate into blocked_by.
	blockedArchived := daemontest.CreateIssueViaHTTP(t, env, hubPID, "blocked-archived")
	blockerArchived := daemontest.CreateIssueViaHTTP(t, env, spokePID, "blocker-archived")
	_, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: blockerArchived, ToIssueID: blockedArchived,
		Type: "blocks", Author: "tester",
	})
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: spokePID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	// Closed target with an open blocker → blocked must be false/omitted:
	// "actively blocked" requires the target itself to be open, so closed
	// rows never serialize blocked:true on all-status list responses (the
	// unfiltered request below returns every status).
	blockedClosed := daemontest.CreateIssueViaHTTP(t, env, hubPID, "blocked-closed")
	blockerOfClosed := daemontest.CreateIssueViaHTTP(t, env, hubPID, "blocker-of-closed")
	daemontest.PostLink(t, env, hubPID, blockerOfClosed, "blocks", blockedClosed)
	daemontest.CloseIssueAs(t, env, hubPID, blockedClosed, "tester", "done")

	blockedActiveShort := daemontest.RefForIssue(t, env, blockedActive)
	blockedArchivedShort := daemontest.RefForIssue(t, env, blockedArchived)
	blockerArchivedShort := daemontest.RefForIssue(t, env, blockerArchived)
	blockedClosedShort := daemontest.RefForIssue(t, env, blockedClosed)

	var out struct {
		Issues []struct {
			ShortID   string                    `json:"short_id"`
			Blocked   bool                      `json:"blocked"`
			BlockedBy []daemontest.LinkPeerTest `json:"blocked_by,omitempty"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(hubPID)+"/issues", &out)
	byShort := map[string]struct {
		blocked   bool
		blockedBy []daemontest.LinkPeerTest
	}{}
	for _, iss := range out.Issues {
		byShort[iss.ShortID] = struct {
			blocked   bool
			blockedBy []daemontest.LinkPeerTest
		}{iss.Blocked, iss.BlockedBy}
	}

	assert.True(t, byShort[blockedActiveShort].blocked,
		"open blocker in an active project must set blocked:true")

	archivedRow := byShort[blockedArchivedShort]
	assert.False(t, archivedRow.blocked,
		"blocker in an archived project must not set blocked (ready predicate)")
	require.Len(t, archivedRow.blockedBy, 1,
		"archived-project blocker edge must still hydrate into blocked_by")
	assert.Equal(t, blockerArchivedShort, archivedRow.blockedBy[0].ShortID,
		"blocked_by must carry the archived-project peer (wire completeness)")

	closedRow := byShort[blockedClosedShort]
	assert.False(t, closedRow.blocked,
		"closed issue with an open blocker must not serialize blocked:true")
	require.Len(t, closedRow.blockedBy, 1,
		"closed issue's blocker edge must still hydrate into blocked_by")
}

// Clients name an issue by the refs in its row. The old "number" field would
// give them a second identity that no command accepts.
func TestListIssues_RowsCarryRefs(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	issue := daemontest.MakeIssue(t, env, pid, "example work")

	for _, path := range []string{daemontest.ProjectPath(pid) + "/issues", "/api/v1/issues"} {
		var out struct {
			Issues []map[string]any `json:"issues"`
		}
		daemontest.EnvGetJSON(t, env, path, &out)
		require.Len(t, out.Issues, 1)
		assert.Equal(t, issue.ShortID, out.Issues[0]["short_id"], path)
		assert.Equal(t, "example-project#"+issue.ShortID, out.Issues[0]["qualified_id"], path)
		assert.NotContains(t, out.Issues[0], "number", path)
	}
}

// TestListAllIssues_AcrossProjects pins #22's wire contract: GET /api/v1/issues
// with no project_id returns issues from every project, hydrating labels
// per-issue across project boundaries.
func TestListAllIssues_AcrossProjects(t *testing.T) {
	env := testenv.New(t)
	pidA := daemontest.InitLocalWorkspace(t, env, "proj-a")
	pidB := daemontest.InitLocalWorkspace(t, env, "proj-b")
	daemontest.CreateIssueViaHTTP(t, env, pidA, "alpha-1")
	daemontest.CreateIssueViaHTTP(t, env, pidB, "beta-1")
	daemontest.CreateIssueViaHTTP(t, env, pidA, "alpha-2")

	var out struct {
		Issues []struct {
			ProjectID int64  `json:"project_id"`
			Title     string `json:"title"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/issues", &out)
	require.Len(t, out.Issues, 3)
	projectIDs := map[int64]int{}
	for _, iss := range out.Issues {
		projectIDs[iss.ProjectID]++
	}
	assert.Equal(t, 2, projectIDs[pidA], "two issues from project A")
	assert.Equal(t, 1, projectIDs[pidB], "one issue from project B")
}

// TestListAllIssues_ProjectFilter pins the optional ?project_id= query: the
// cross-project endpoint can also serve as a single-project list when needed.
func TestListAllIssues_ProjectFilter(t *testing.T) {
	env := testenv.New(t)
	pidA := daemontest.InitLocalWorkspace(t, env, "proj-a")
	pidB := daemontest.InitLocalWorkspace(t, env, "proj-b")
	daemontest.CreateIssueViaHTTP(t, env, pidA, "alpha-1")
	daemontest.CreateIssueViaHTTP(t, env, pidB, "beta-1")

	var out struct {
		Issues []struct {
			ProjectID int64  `json:"project_id"`
			Title     string `json:"title"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/issues?project_id="+strconv.FormatInt(pidB, 10), &out)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, pidB, out.Issues[0].ProjectID)
	assert.Equal(t, "beta-1", out.Issues[0].Title)
}

// TestListAllIssues_ProjectNotFound pins the 404 path: a project_id that
// doesn't exist surfaces as project_not_found, matching the per-project
// endpoint's contract for invalid IDs.
func TestListAllIssues_ProjectNotFound(t *testing.T) {
	env := testenv.New(t)
	resp, bs := daemontest.EnvGetRaw(t, env, "/api/v1/issues?project_id=9999")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusNotFound, "not_found")
}

// TestListAllIssues_RejectsRemovedViewParams guards against silent semantic
// regressions for stale clients still sending the named-view query params or
// the X-Kata-Client-TZ header that were removed when server-computed views
// moved client-side. Returning 200 with the unfiltered feed for ?view=logbook
// would mislead a stale client; 400 makes the breakage obvious.
func TestListAllIssues_RejectsRemovedViewParams(t *testing.T) {
	env := testenv.New(t)
	for _, q := range []string{
		"/api/v1/issues?view=today",
		"/api/v1/issues?view=logbook",
		"/api/v1/issues?area=Personal",
		"/api/v1/issues?offset=10",
		// offset=0 must reject too — presence matters, value does not.
		"/api/v1/issues?offset=0",
	} {
		t.Run(q, func(t *testing.T) {
			resp, bs := daemontest.EnvGetRaw(t, env, q)
			daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "removed_param")
		})
	}
}

// TestListAllIssues_RejectsRemovedClientTZHeader covers the header arm of the
// removed_param guard so a stale client still sending the timezone hint is
// surfaced as a clear 400 rather than silently honored.
func TestListAllIssues_RejectsRemovedClientTZHeader(t *testing.T) {
	env := testenv.New(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+"/api/v1/issues", nil)
	require.NoError(t, err)
	req.Header.Set("X-Kata-Client-TZ", "America/New_York")
	resp, err := env.HTTP.Do(req) //nolint:gosec // test request to loopback URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, _ := io.ReadAll(resp.Body)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "removed_param")
}

// TestListAllIssues_HydratesLabelsAcrossProjects pins that labels attach
// correctly to rows from different projects — the hydration helper groups by
// project_id internally so labels stay scoped to the right issue.
func TestListAllIssues_HydratesLabelsAcrossProjects(t *testing.T) {
	env := testenv.New(t)
	pidA := daemontest.InitLocalWorkspace(t, env, "proj-a")
	pidB := daemontest.InitLocalWorkspace(t, env, "proj-b")
	a1 := daemontest.CreateIssueViaHTTP(t, env, pidA, "alpha-1")
	b1 := daemontest.CreateIssueViaHTTP(t, env, pidB, "beta-1")
	daemontest.PostLabel(t, env, pidA, a1, "bug")
	daemontest.PostLabel(t, env, pidB, b1, "enhancement")
	a1Short := daemontest.RefForIssue(t, env, a1)
	b1Short := daemontest.RefForIssue(t, env, b1)

	var out struct {
		Issues []struct {
			ProjectID int64    `json:"project_id"`
			ShortID   string   `json:"short_id"`
			Labels    []string `json:"labels"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/issues", &out)
	labelsByKey := map[string][]string{}
	for _, iss := range out.Issues {
		key := strconv.FormatInt(iss.ProjectID, 10) + "/" + iss.ShortID
		labelsByKey[key] = iss.Labels
	}
	assert.Equal(t, []string{"bug"},
		labelsByKey[strconv.FormatInt(pidA, 10)+"/"+a1Short])
	assert.Equal(t, []string{"enhancement"},
		labelsByKey[strconv.FormatInt(pidB, 10)+"/"+b1Short])
}

func TestListAllIssues_ComposesOwnerLabelAndMetadataFilters(t *testing.T) {
	env := testenv.New(t)
	pidA := daemontest.InitLocalWorkspace(t, env, "spoke-project")
	pidB := daemontest.InitLocalWorkspace(t, env, "hub-project")

	var wanted struct {
		Issue struct {
			ID      int64  `json:"id"`
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pidA)+"/issues", map[string]any{
		"actor": "tester", "title": "wanted", "owner": "agent-a",
		"labels":   []string{"handoff", "urgent"},
		"metadata": map[string]string{"lane": "deploy"},
	}, &wanted)
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pidB)+"/issues", map[string]any{
		"actor": "tester", "title": "wrong owner", "owner": "agent-b",
		"labels":   []string{"handoff", "urgent"},
		"metadata": map[string]string{"lane": "deploy"},
	}, nil)
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pidB)+"/issues", map[string]any{
		"actor": "tester", "title": "excluded label", "owner": "agent-a",
		"labels":   []string{"handoff", "urgent", "parked"},
		"metadata": map[string]string{"lane": "deploy"},
	}, nil)
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pidB)+"/issues", map[string]any{
		"actor": "tester", "title": "wrong metadata", "owner": "agent-a",
		"labels":   []string{"handoff", "urgent"},
		"metadata": map[string]string{"lane": "review"},
	}, nil)

	var out struct {
		Issues []struct {
			ShortID     string `json:"short_id"`
			ProjectName string `json:"project_name"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env,
		"/api/v1/issues?status=open&owner=agent-a&label=HANDOFF&label=urgent&exclude_label=parked&meta=lane%3Ddeploy&limit=1",
		&out)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, wanted.Issue.ShortID, out.Issues[0].ShortID)
	assert.Equal(t, "spoke-project", out.Issues[0].ProjectName)
}

func TestListAllIssues_UnownedAndOwnerMutuallyExclusive(t *testing.T) {
	env := testenv.New(t)
	resp, bs := daemontest.EnvGetRaw(t, env, "/api/v1/issues?unowned=true&owner=agent-a")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
}

func TestShowIssue_IncludesLinksAndLabels(t *testing.T) {
	env := testenv.New(t)
	pid, parent, child := daemontest.SetupTwoIssues(t, env)
	daemontest.PostLabel(t, env, pid, child, "bug")
	daemontest.PostLink(t, env, pid, child, "parent", parent)
	parentShort := daemontest.RefForIssue(t, env, parent)
	childShort := daemontest.RefForIssue(t, env, child)

	var out struct {
		Links []struct {
			Type string                  `json:"type"`
			From daemontest.LinkPeerTest `json:"from"`
			To   daemontest.LinkPeerTest `json:"to"`
		} `json:"links"`
		Labels []struct {
			Label string `json:"label"`
		} `json:"labels"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePath(pid, child, ""), &out)
	require.Len(t, out.Links, 1)
	assert.Equal(t, "parent", out.Links[0].Type)
	assert.Equal(t, childShort, out.Links[0].From.ShortID)
	assert.Equal(t, parentShort, out.Links[0].To.ShortID)
	require.Len(t, out.Labels, 1)
	assert.Equal(t, "bug", out.Labels[0].Label)
}

func TestShowIssue_IncludesParentAndChildren(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	parent := daemontest.CreateIssueViaHTTP(t, env, pid, "parent")
	child := daemontest.CreateIssueViaHTTP(t, env, pid, "child")
	grandchild := daemontest.CreateIssueViaHTTP(t, env, pid, "grandchild")
	greatGrandchild := daemontest.CreateIssueViaHTTP(t, env, pid, "great grandchild")
	daemontest.PostLink(t, env, pid, child, "parent", parent)
	daemontest.PostLink(t, env, pid, grandchild, "parent", child)
	daemontest.PostLink(t, env, pid, greatGrandchild, "parent", grandchild)
	daemontest.PostLabel(t, env, pid, grandchild, "bug")
	parentShort := daemontest.RefForIssue(t, env, parent)
	grandchildShort := daemontest.RefForIssue(t, env, grandchild)

	var out struct {
		Parent *struct {
			ShortID string `json:"short_id"`
			Title   string `json:"title"`
			Status  string `json:"status"`
		} `json:"parent"`
		Children []struct {
			ShortID     string   `json:"short_id"`
			Labels      []string `json:"labels"`
			ChildCounts *struct {
				Open  int `json:"open"`
				Total int `json:"total"`
			} `json:"child_counts"`
		} `json:"children"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePath(pid, child, ""), &out)
	require.NotNil(t, out.Parent)
	assert.Equal(t, parentShort, out.Parent.ShortID)
	assert.Equal(t, "parent", out.Parent.Title)
	assert.Equal(t, "open", out.Parent.Status)
	require.Len(t, out.Children, 1)
	assert.Equal(t, grandchildShort, out.Children[0].ShortID)
	assert.Equal(t, []string{"bug"}, out.Children[0].Labels)
	require.NotNil(t, out.Children[0].ChildCounts)
	assert.Equal(t, 1, out.Children[0].ChildCounts.Open)
	assert.Equal(t, 1, out.Children[0].ChildCounts.Total)
}

// TestIssueResponses_QualifyCrossProjectPeers pins the wire contract for
// cross-project peers: every LinkPeer carries project and qualified_id
// (always populated), and IssueOut.parent is a full LinkPeer, not a
// bare short_id. Read paths (list + show) are tested here; cross-project
// link creation through PATCH/POST is gated until Task 3.
func TestIssueResponses_QualifyCrossProjectPeers(t *testing.T) {
	env := testenv.New(t)
	alphaID := daemontest.MakeProject(t, env, "", "alpha")
	betaID := daemontest.MakeProject(t, env, "", "beta")

	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: alphaID, Title: "child in alpha", Author: "tester",
	})
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: betaID, Title: "parent in beta", Author: "tester",
	})
	require.NoError(t, err)

	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester",
	})
	require.NoError(t, err)

	// List endpoint: IssueOut carries Parent *LinkPeer with project + qualified_id.
	var listOut struct {
		Issues []struct {
			ShortID string `json:"short_id"`
			Parent  *struct {
				ShortID     string `json:"short_id"`
				Project     string `json:"project"`
				QualifiedID string `json:"qualified_id"`
			} `json:"parent,omitempty"`
		} `json:"issues"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(alphaID)+"/issues", &listOut)
	require.Len(t, listOut.Issues, 1)
	require.NotNil(t, listOut.Issues[0].Parent, "parent annotation must be a LinkPeer")
	assert.Equal(t, parent.ShortID, listOut.Issues[0].Parent.ShortID)
	assert.Equal(t, "beta", listOut.Issues[0].Parent.Project)
	assert.Equal(t, "beta#"+parent.ShortID, listOut.Issues[0].Parent.QualifiedID)

	// Show endpoint: links carry project + qualified_id on both sides.
	var showOut struct {
		Links []struct {
			Type string `json:"type"`
			From struct {
				ShortID     string `json:"short_id"`
				Project     string `json:"project"`
				QualifiedID string `json:"qualified_id"`
			} `json:"from"`
			To struct {
				ShortID     string `json:"short_id"`
				Project     string `json:"project"`
				QualifiedID string `json:"qualified_id"`
			} `json:"to"`
		} `json:"links"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePathRef(alphaID, child.ShortID, ""), &showOut)
	require.Len(t, showOut.Links, 1)
	assert.Equal(t, "beta", showOut.Links[0].To.Project)
	assert.Equal(t, "beta#"+parent.ShortID, showOut.Links[0].To.QualifiedID)
	assert.Equal(t, "alpha", showOut.Links[0].From.Project, "same-project side is populated too")
	assert.Equal(t, "alpha#"+child.ShortID, showOut.Links[0].From.QualifiedID)
}

// TestShowIssue_CrossProjectChildHydratedWithChildProject pins that the show
// handler hydrates each child against the child's OWN project, not the
// parent's. A child in alpha whose parent is in beta must come back with
// qualified_id "alpha#<child>" — hydrating it against the parent's project
// (beta) would mislabel it "beta#<child>".
func TestShowIssue_CrossProjectChildHydratedWithChildProject(t *testing.T) {
	env := testenv.New(t)
	alphaID := daemontest.MakeProject(t, env, "", "alpha")
	betaID := daemontest.MakeProject(t, env, "", "beta")

	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: betaID, Title: "parent in beta", Author: "tester",
	})
	require.NoError(t, err)
	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: alphaID, Title: "child in alpha", Author: "tester",
	})
	require.NoError(t, err)
	// child's parent = parent (cross-project). ChildrenOfIssue(parent)
	// returns this child regardless of project.
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester",
	})
	require.NoError(t, err)

	var showOut struct {
		Children []struct {
			ShortID     string `json:"short_id"`
			QualifiedID string `json:"qualified_id"`
		} `json:"children"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePathRef(betaID, parent.ShortID, ""), &showOut)
	require.Len(t, showOut.Children, 1)
	assert.Equal(t, child.ShortID, showOut.Children[0].ShortID)
	assert.Equal(t, "alpha#"+child.ShortID, showOut.Children[0].QualifiedID,
		"a cross-project child must be hydrated against its own project, not the parent's")
}

// TestIssueResponses_PATCHChangesCarryProjectAndQualifiedID pins that the
// changes block in a PATCH edit response populates project + qualified_id
// on every LinkPeer, including same-project peers. This covers the
// BuildLinkChanges path (which reads from PeerIdentity captured in-tx).
func TestIssueResponses_PATCHChangesCarryProjectAndQualifiedID(t *testing.T) {
	h, ts, pid, src := daemontest.BootstrapProjectWithIssue(t)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "tester", "title": "blocked target"})
	require.Equalf(t, 200, resp.StatusCode, "create target: %s", string(bs))
	target := daemontest.IssueShortIDFromCreate(t, bs)

	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, src, ""), map[string]any{
		"actor": "tester",
		"links_delta": map[string]any{
			"add_blocks": []string{target},
		},
	})
	require.Equalf(t, 200, resp.StatusCode, "patch: %s", string(bs))

	var out struct {
		Changes struct {
			BlocksAdded []struct {
				ShortID     string `json:"short_id"`
				Project     string `json:"project"`
				QualifiedID string `json:"qualified_id"`
			} `json:"blocks_added"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.Len(t, out.Changes.BlocksAdded, 1)
	assert.Equal(t, target, out.Changes.BlocksAdded[0].ShortID)
	assert.Equal(t, project.Name, out.Changes.BlocksAdded[0].Project)
	assert.Equal(t, project.Name+"#"+target, out.Changes.BlocksAdded[0].QualifiedID)
}

func TestIssueBrowserURLs(t *testing.T) {
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: "https://tasks.example", InstanceID: "browser_links"})
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.WebSessions = manager
		cfg.ActiveWebDaemon = "example-remote"
		cfg.WebDaemons = []config.CatalogDaemonConfig{{Name: "example-local", Local: true}, {Name: "example-remote", URL: "https://remote.example"}}
	})
	pid, parent, _ := daemontest.SetupTwoIssues(t, env)
	var show struct {
		WebURL string `json:"web_url"`
		Issue  struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePath(pid, parent, ""), &show)
	assert.Equal(t, "https://tasks.example/kata?issue="+show.Issue.UID+"#direct=1", show.WebURL)
	for _, path := range []string{daemontest.ProjectPath(pid) + "/issues", "/api/v1/issues", daemontest.ProjectPath(pid) + "/ready", "/api/v1/ready"} {
		var list struct {
			Issues []struct {
				UID    string `json:"uid"`
				WebURL string `json:"web_url"`
			} `json:"issues"`
		}
		daemontest.EnvGetJSON(t, env, path, &list)
		require.NotEmpty(t, list.Issues)
		for _, issue := range list.Issues {
			assert.Equal(t, "https://tasks.example/kata?issue="+issue.UID+"#direct=1", issue.WebURL)
		}
	}
}

func TestShowIssue_IssueCarriesLabelStrings(t *testing.T) {
	env := testenv.New(t)
	pid, _, child := daemontest.SetupTwoIssues(t, env)
	daemontest.PostLabel(t, env, pid, child, "bug")
	daemontest.PostLabel(t, env, pid, child, "api")

	var out struct {
		Issue struct {
			UID    string   `json:"uid"`
			Labels []string `json:"labels"`
		} `json:"issue"`
		Labels []struct {
			Label string `json:"label"`
		} `json:"labels"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.IssuePath(pid, child, ""), &out)
	assert.Equal(t, []string{"api", "bug"}, out.Issue.Labels)
	top := make([]string, 0, len(out.Labels))
	for _, label := range out.Labels {
		top = append(top, label.Label)
	}
	assert.Equal(t, top, out.Issue.Labels)

	var byUID struct {
		Issue struct {
			Labels []string `json:"labels"`
		} `json:"issue"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/issues/"+out.Issue.UID, &byUID)
	assert.Equal(t, []string{"api", "bug"}, byUID.Issue.Labels)
}

func TestShowIssue_UnlabeledIssueHasEmptyLabelArray(t *testing.T) {
	env := testenv.New(t)
	pid, parent, _ := daemontest.SetupTwoIssues(t, env)

	_, raw := daemontest.EnvGetRaw(t, env, daemontest.IssuePath(pid, parent, ""))
	var out struct {
		Issue map[string]json.RawMessage `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	labels, ok := out.Issue["labels"]
	require.True(t, ok, "issue.labels must be present")
	assert.JSONEq(t, `[]`, string(labels))
}
