package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestIssueWriteRoutesHonorOptionalIfMatch(t *testing.T) {
	type routeCase struct {
		name      string
		setup     func(t *testing.T, env *testenv.Env, project db.Project) (issue db.Issue, method, path string, body any)
		assertRan func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, raw []byte)
	}

	cases := []routeCase{
		{
			name: "edit priority",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "edit me", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPatch, daemontest.IssueRoute(project.ID, iss.ShortID, ""),
					map[string]any{"actor": "worker", "set_priority": 1}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				require.NotNil(t, after.Priority)
				assert.Equal(t, int64(1), *after.Priority)
				assert.Equal(t, beforeRev+1, after.Revision)
			},
		},
		{
			name: "reopen",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "reopen me", Author: "tester",
				})
				require.NoError(t, err)
				closed, _, changed, err := env.DB.CloseIssue(t.Context(), iss.ID, "done", "tester", "done", nil)
				require.NoError(t, err)
				require.True(t, changed)
				return closed, http.MethodPost, daemontest.IssueRoute(project.ID, closed.ShortID, "actions/reopen"),
					map[string]any{"actor": "worker"}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, "open", after.Status)
				assert.Equal(t, beforeRev+1, after.Revision)
			},
		},
		{
			name: "create link",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "source", Author: "tester",
				})
				require.NoError(t, err)
				peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "target", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "links"),
					map[string]any{"actor": "worker", "type": "blocks", "to_ref": peer.ShortID}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, beforeRev+1, after.Revision)
				links, err := env.DB.LinksByIssue(t.Context(), issueID)
				require.NoError(t, err)
				assert.Len(t, links, 1)
			},
		},
		{
			name: "delete link",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "source", Author: "tester",
				})
				require.NoError(t, err)
				peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "target", Author: "tester",
				})
				require.NoError(t, err)
				link, _, err := env.DB.CreateLinkAndEvent(t.Context(),
					db.CreateLinkParams{FromIssueID: iss.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester"},
					db.LinkEventParams{
						EventType: "issue.linked", EventIssueID: iss.ID,
						FromShortID: iss.ShortID, FromUID: iss.UID,
						ToShortID: peer.ShortID, ToUID: peer.UID, Actor: "tester",
					})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodDelete,
					fmt.Sprintf("%s?actor=worker", daemontest.IssueRoute(project.ID, current.ShortID, fmt.Sprintf("links/%d", link.ID))),
					nil
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, beforeRev+1, after.Revision)
				links, err := env.DB.LinksByIssue(t.Context(), issueID)
				require.NoError(t, err)
				assert.Empty(t, links)
			},
		},
		{
			name: "add label",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "label me", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "labels"),
					map[string]any{"actor": "worker", "label": "review-ready"}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, beforeRev+1, after.Revision)
				assert.Equal(t, []string{"review-ready"}, issueLabelNames(t, env, issueID))
			},
		},
		{
			name: "update labels batch",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "batch label me", Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = env.DB.AddLabelAndEvent(t.Context(), iss.ID, db.LabelEventParams{
					EventType: "issue.labeled", Label: "old", Actor: "tester",
				})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodPatch, daemontest.IssueRoute(project.ID, current.ShortID, "labels"),
					map[string]any{"actor": "worker", "add": []string{"new"}, "remove": []string{"old"}}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, beforeRev+1, after.Revision)
				assert.Equal(t, []string{"new"}, issueLabelNames(t, env, issueID))
			},
		},
		{
			name: "remove label",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "unlabel me", Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = env.DB.AddLabelAndEvent(t.Context(), iss.ID, db.LabelEventParams{
					EventType: "issue.labeled", Label: "review-ready", Actor: "tester",
				})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodDelete,
					fmt.Sprintf("%s?actor=worker", daemontest.IssueRoute(project.ID, current.ShortID, "labels/review-ready")),
					nil
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Equal(t, beforeRev+1, after.Revision)
				assert.Empty(t, issueLabelNames(t, env, issueID))
			},
		},
		{
			name: "assign",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "assign me", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/assign"),
					map[string]any{"actor": "worker", "owner": "alice"}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				require.NotNil(t, after.Owner)
				assert.Equal(t, "alice", *after.Owner)
				assert.Equal(t, beforeRev+1, after.Revision)
			},
		},
		{
			name: "unassign",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				owner := "alice"
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "unassign me", Author: "tester", Owner: &owner,
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/unassign"),
					map[string]any{"actor": "worker"}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				assert.Nil(t, after.Owner)
				assert.Equal(t, beforeRev+1, after.Revision)
			},
		},
		{
			name: "priority action",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "prioritize me", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/priority"),
					map[string]any{"actor": "worker", "priority": 2}
			},
			assertRan: func(t *testing.T, env *testenv.Env, issueID int64, beforeRev int64, _ []byte) {
				after := daemontest.ReadIssueRevision(t, env.DB, issueID)
				require.NotNil(t, after.Priority)
				assert.Equal(t, int64(2), *after.Priority)
				assert.Equal(t, beforeRev+1, after.Revision)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("present empty If-Match returns 400 and writes nothing", func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "shared-project")
				iss, method, path, body := tc.setup(t, env, project)
				eventsBefore, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)

				resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": ""})
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")

				after := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				assert.Equal(t, iss.Revision, after.Revision)
				eventsAfter, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				assert.Len(t, eventsAfter, len(eventsBefore))
			})

			t.Run("malformed If-Match returns 400 and writes nothing", func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "shared-project")
				iss, method, path, body := tc.setup(t, env, project)

				resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": `"bogus"`})
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")

				after := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				assert.Equal(t, iss.Revision, after.Revision)
			})

			t.Run("stale If-Match returns 412 revision_conflict and writes nothing", func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "shared-project")
				iss, method, path, body := tc.setup(t, env, project)
				eventsBefore, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)

				resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": daemontest.RevETag(iss.Revision + 99)})
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")
				assert.Contains(t, string(raw), fmt.Sprintf("issue revision is %d", iss.Revision))

				after := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				assert.Equal(t, iss.Revision, after.Revision)
				eventsAfter, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				assert.Len(t, eventsAfter, len(eventsBefore))
			})

			t.Run("matching If-Match succeeds and advances revision", func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "shared-project")
				iss, method, path, body := tc.setup(t, env, project)

				resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": daemontest.RevETag(iss.Revision)})
				require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
				tc.assertRan(t, env, iss.ID, iss.Revision, raw)
			})

			t.Run("absent If-Match succeeds unconditionally", func(t *testing.T) {
				env := testenv.New(t)
				project := daemontest.SeedProject(t, env, "shared-project")
				iss, method, path, body := tc.setup(t, env, project)

				resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, nil)
				require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
				tc.assertRan(t, env, iss.ID, iss.Revision, raw)
			})
		})
	}
}

func TestLinkMutationsAdvanceBothEndpointsAndBlockStalePeerWrites(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "shared-project")
	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "child", Author: "tester",
	})
	require.NoError(t, err)
	parentA, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "parent-a", Author: "tester",
	})
	require.NoError(t, err)
	parentB, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "parent-b", Author: "tester",
	})
	require.NoError(t, err)

	parentARev0 := parentA.Revision
	parentBRev0 := parentB.Revision

	// POST /links child -> parentA advances both child and parentA.
	resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
		daemontest.IssueRoute(project.ID, child.ShortID, "links"),
		map[string]any{"actor": "worker", "type": "parent", "to_ref": parentA.ShortID},
		map[string]string{"If-Match": daemontest.RevETag(child.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	childAfterLink := daemontest.ReadIssueRevision(t, env.DB, child.ID)
	parentAAfterLink := daemontest.ReadIssueRevision(t, env.DB, parentA.ID)
	assert.Equal(t, child.Revision+1, childAfterLink.Revision)
	assert.Equal(t, parentARev0+1, parentAAfterLink.Revision)

	// A stale If-Match on parentA (captured before child linked to it) must be rejected.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPatch,
		daemontest.IssueRoute(project.ID, parentA.ShortID, ""),
		map[string]any{"actor": "worker", "set_priority": 1},
		map[string]string{"If-Match": daemontest.RevETag(parentARev0)})
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")

	// POST /links replace=true swaps parentA -> parentB, advancing child, parentA, and parentB.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
		daemontest.IssueRoute(project.ID, child.ShortID, "links"),
		map[string]any{"actor": "worker", "type": "parent", "to_ref": parentB.ShortID, "replace": true},
		map[string]string{"If-Match": daemontest.RevETag(childAfterLink.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var replaceOut struct {
		Link struct {
			ID int64 `json:"id"`
		} `json:"link"`
	}
	require.NoError(t, json.Unmarshal(raw, &replaceOut))

	childAfterReplace := daemontest.ReadIssueRevision(t, env.DB, child.ID)
	parentAAfterReplace := daemontest.ReadIssueRevision(t, env.DB, parentA.ID)
	parentBAfterReplace := daemontest.ReadIssueRevision(t, env.DB, parentB.ID)
	assert.Equal(t, childAfterLink.Revision+1, childAfterReplace.Revision)
	assert.Equal(t, parentAAfterLink.Revision+1, parentAAfterReplace.Revision)
	assert.Equal(t, parentBRev0+1, parentBAfterReplace.Revision)

	// DELETE /links/{id} removes child -> parentB, advancing both child and parentB.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodDelete,
		fmt.Sprintf("%s?actor=worker", daemontest.IssueRoute(project.ID, child.ShortID, fmt.Sprintf("links/%d", replaceOut.Link.ID))),
		nil, map[string]string{"If-Match": daemontest.RevETag(childAfterReplace.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	childAfterDelete := daemontest.ReadIssueRevision(t, env.DB, child.ID)
	parentBAfterDelete := daemontest.ReadIssueRevision(t, env.DB, parentB.ID)
	assert.Equal(t, childAfterReplace.Revision+1, childAfterDelete.Revision)
	assert.Equal(t, parentBAfterReplace.Revision+1, parentBAfterDelete.Revision)
}

func TestEditIssuePreservesExpectedContentRevisionAlongsideIfMatch(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "shared-project")
	iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "original", Body: "body-0", Author: "tester",
	})
	require.NoError(t, err)

	// Title-only edit with matching If-Match and expected_content_revision advances
	// content_revision while leaving revision unchanged.
	resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPatch,
		daemontest.IssueRoute(project.ID, iss.ShortID, ""),
		map[string]any{
			"actor":                     "worker",
			"title":                     "updated-title",
			"expected_content_revision": iss.ContentRevision,
		},
		map[string]string{"If-Match": daemontest.RevETag(iss.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	afterTitle := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
	assert.Equal(t, iss.Revision, afterTitle.Revision)
	assert.Equal(t, iss.ContentRevision+1, afterTitle.ContentRevision)

	// Fresh If-Match with stale expected_content_revision fails with 412 and writes nothing.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPatch,
		daemontest.IssueRoute(project.ID, iss.ShortID, ""),
		map[string]any{
			"actor":                     "worker",
			"set_priority":              1,
			"expected_content_revision": iss.ContentRevision,
		},
		map[string]string{"If-Match": daemontest.RevETag(afterTitle.Revision)})
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")
	assert.Nil(t, daemontest.ReadIssueRevision(t, env.DB, iss.ID).Priority)

	// Label change advances revision without changing content_revision.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
		daemontest.IssueRoute(project.ID, iss.ShortID, "labels"),
		map[string]any{"actor": "worker", "label": "review-ready"},
		map[string]string{"If-Match": daemontest.RevETag(afterTitle.Revision)})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	afterLabel := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
	assert.Equal(t, afterTitle.Revision+1, afterLabel.Revision)
	assert.Equal(t, afterTitle.ContentRevision, afterLabel.ContentRevision)

	// Stale If-Match with fresh expected_content_revision fails with 412 and writes nothing.
	resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPatch,
		daemontest.IssueRoute(project.ID, iss.ShortID, ""),
		map[string]any{
			"actor":                     "worker",
			"body":                      "must-not-write",
			"expected_content_revision": afterLabel.ContentRevision,
		},
		map[string]string{"If-Match": daemontest.RevETag(afterTitle.Revision)})
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")
	assert.Equal(t, "body-0", daemontest.ReadIssueRevision(t, env.DB, iss.ID).Body)
}

func TestIssueWriteRoutesNoOpIfMatch(t *testing.T) {
	type noopCase struct {
		name  string
		setup func(t *testing.T, env *testenv.Env, project db.Project) (issue db.Issue, method, path string, body any)
	}

	cases := []noopCase{
		{
			name: "edit priority unchanged",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				p := int64(2)
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "same prio", Priority: &p, Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPatch, daemontest.IssueRoute(project.ID, iss.ShortID, ""),
					map[string]any{"actor": "worker", "set_priority": 2}
			},
		},
		{
			name: "priority action unchanged",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				p := int64(2)
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "same prio action", Priority: &p, Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/priority"),
					map[string]any{"actor": "worker", "priority": 2}
			},
		},
		{
			name: "reopen already open",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "already open", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/reopen"),
					map[string]any{"actor": "worker"}
			},
		},
		{
			name: "add existing label",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "labeled", Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = env.DB.AddLabelAndEvent(t.Context(), iss.ID, db.LabelEventParams{
					EventType: "issue.labeled", Label: "existing", Actor: "tester",
				})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodPost, daemontest.IssueRoute(project.ID, current.ShortID, "labels"),
					map[string]any{"actor": "worker", "label": "existing"}
			},
		},
		{
			name: "batch labels no-op",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "labeled", Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = env.DB.AddLabelAndEvent(t.Context(), iss.ID, db.LabelEventParams{
					EventType: "issue.labeled", Label: "existing", Actor: "tester",
				})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodPatch, daemontest.IssueRoute(project.ID, current.ShortID, "labels"),
					map[string]any{"actor": "worker", "add": []string{"existing"}, "remove": []string{"absent"}}
			},
		},
		{
			name: "remove absent label",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "unlabeled", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodDelete,
					fmt.Sprintf("%s?actor=worker", daemontest.IssueRoute(project.ID, iss.ShortID, "labels/absent")),
					nil
			},
		},
		{
			name: "create duplicate link",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "src", Author: "tester",
				})
				require.NoError(t, err)
				peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "dst", Author: "tester",
				})
				require.NoError(t, err)
				_, _, err = env.DB.CreateLinkAndEvent(t.Context(),
					db.CreateLinkParams{FromIssueID: iss.ID, ToIssueID: peer.ID, Type: "blocks", Author: "tester"},
					db.LinkEventParams{
						EventType: "issue.linked", EventIssueID: iss.ID,
						FromShortID: iss.ShortID, FromUID: iss.UID,
						ToShortID: peer.ShortID, ToUID: peer.UID, Actor: "tester",
					})
				require.NoError(t, err)
				current := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
				return current, http.MethodPost, daemontest.IssueRoute(project.ID, current.ShortID, "links"),
					map[string]any{"actor": "worker", "type": "blocks", "to_ref": peer.ShortID}
			},
		},
		{
			name: "assign same owner",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				owner := "alice"
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "owned", Owner: &owner, Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/assign"),
					map[string]any{"actor": "worker", "owner": "alice"}
			},
		},
		{
			name: "unassign already unowned",
			setup: func(t *testing.T, env *testenv.Env, project db.Project) (db.Issue, string, string, any) {
				iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Title: "unowned", Author: "tester",
				})
				require.NoError(t, err)
				return iss, http.MethodPost, daemontest.IssueRoute(project.ID, iss.ShortID, "actions/unassign"),
					map[string]any{"actor": "worker"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			project := daemontest.SeedProject(t, env, "shared-project")
			iss, method, path, body := tc.setup(t, env, project)

			// Stale If-Match must still be rejected with 412 even when the write would be a no-op.
			resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": daemontest.RevETag(iss.Revision + 5)})
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")

			// Matching If-Match succeeds without bumping revision.
			resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, method, path, body, map[string]string{"If-Match": daemontest.RevETag(iss.Revision)})
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
			after := daemontest.ReadIssueRevision(t, env.DB, iss.ID)
			assert.Equal(t, iss.Revision, after.Revision, "no-op write must not bump revision")
		})
	}
}

func TestCreateIssueWithInitialLinksAdvancesTargetRevisionAndRejectsStaleIfMatch(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "shared-project")
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "parent", Author: "tester",
	})
	require.NoError(t, err)
	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "peer", Author: "tester",
	})
	require.NoError(t, err)

	// Create a new issue linked to both parent and peer (and linking to parent twice via parent + blocks).
	resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/issues", project.ID),
		map[string]any{
			"actor": "worker",
			"title": "child with initial links",
			"links": []map[string]any{
				{"type": "parent", "to_ref": parent.ShortID},
				{"type": "blocks", "to_ref": parent.ShortID},
				{"type": "blocks", "to_ref": peer.ShortID},
			},
		}, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var created struct {
		Issue struct {
			ID       int64 `json:"id"`
			Revision int64 `json:"revision"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	assert.Equal(t, int64(1), created.Issue.Revision, "new issue must keep starting revision 1")

	parentAfter := daemontest.ReadIssueRevision(t, env.DB, parent.ID)
	peerAfter := daemontest.ReadIssueRevision(t, env.DB, peer.ID)
	assert.Equal(t, parent.Revision+1, parentAfter.Revision, "parent revision must advance once")
	assert.True(t, parentAfter.UpdatedAt.Equal(parent.UpdatedAt), "parent updated_at must stay unchanged")
	assert.Equal(t, peer.Revision+1, peerAfter.Revision, "peer revision must advance once")
	assert.True(t, peerAfter.UpdatedAt.Equal(peer.UpdatedAt), "peer updated_at must stay unchanged")

	// Stale If-Match edit on linked targets must fail with 412 revision_conflict.
	for _, target := range []db.Issue{parent, peer} {
		resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPatch,
			daemontest.IssueRoute(project.ID, target.ShortID, ""),
			map[string]any{"actor": "worker", "set_priority": 1},
			map[string]string{"If-Match": daemontest.RevETag(target.Revision)})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")
	}
}

func TestCreateLinkDuplicateWithMatchingIfMatchSkipsTargetClaimAndReadOnly(t *testing.T) {
	t.Run("target leased by another actor", func(t *testing.T) {
		env := testenv.New(t)
		sourceProject, src := daemontest.CreateClaimHubIssueNamed(t, env, "link-dup-src-project")
		targetProject, dst := daemontest.CreateClaimHubIssueNamed(t, env, "link-dup-dst-project")
		otherTarget, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: targetProject.ID, Title: "other claimed target", Author: "worker",
		})
		require.NoError(t, err)
		_, _, err = env.DB.CreateLinkAndEvent(t.Context(),
			db.CreateLinkParams{FromIssueID: src.ID, ToIssueID: dst.ID, Type: "blocks", Author: "worker"},
			db.LinkEventParams{
				EventType: "issue.linked", EventIssueID: src.ID,
				FromShortID: src.ShortID, FromUID: src.UID,
				ToShortID: dst.ShortID, ToUID: dst.UID, Actor: "worker",
			})
		require.NoError(t, err)
		srcAfter := daemontest.ReadIssueRevision(t, env.DB, src.ID)

		// Another actor claims both targets after the first link already exists.
		daemontest.AcquireClaimGateIssue(t, env, targetProject, dst, "other-holder")
		daemontest.AcquireClaimGateIssue(t, env, targetProject, otherTarget, "other-holder")

		// Duplicate link with matching If-Match must return 200 changed=false.
		resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
			daemontest.IssueRoute(sourceProject.ID, src.ShortID, "links"),
			map[string]any{"actor": "worker", "type": "blocks", "to_ref": targetProject.Name + "#" + dst.ShortID},
			map[string]string{"If-Match": daemontest.RevETag(srcAfter.Revision)})
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
		var dupOut struct {
			Changed bool `json:"changed"`
		}
		require.NoError(t, json.Unmarshal(raw, &dupOut))
		assert.False(t, dupOut.Changed)
		assert.Equal(t, srcAfter.Revision, daemontest.ReadIssueRevision(t, env.DB, src.ID).Revision)

		// Duplicate link with stale If-Match must still return 412 revision_conflict.
		resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
			daemontest.IssueRoute(sourceProject.ID, src.ShortID, "links"),
			map[string]any{"actor": "worker", "type": "blocks", "to_ref": targetProject.Name + "#" + dst.ShortID},
			map[string]string{"If-Match": daemontest.RevETag(srcAfter.Revision + 5)})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusPreconditionFailed, "revision_conflict")

		// A genuinely new link to the claimed target still returns 409 claim_denied.
		resp, raw = daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
			daemontest.IssueRoute(sourceProject.ID, src.ShortID, "links"),
			map[string]any{"actor": "worker", "type": "blocks", "to_ref": targetProject.Name + "#" + otherTarget.ShortID},
			map[string]string{"If-Match": daemontest.RevETag(srcAfter.Revision)})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	})

	t.Run("target project is a read-only hub replica", func(t *testing.T) {
		env := testenv.New(t)
		sourceProject := daemontest.SeedProject(t, env, "local-src-project")
		targetProject := daemontest.SeedProject(t, env, "replica-dst-project")
		src, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: sourceProject.ID, Title: "local src", Author: "worker",
		})
		require.NoError(t, err)
		dst, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: targetProject.ID, Title: "replica dst", Author: "worker",
		})
		require.NoError(t, err)
		_, _, err = env.DB.CreateLinkAndEvent(t.Context(),
			db.CreateLinkParams{FromIssueID: src.ID, ToIssueID: dst.ID, Type: "blocks", Author: "worker"},
			db.LinkEventParams{
				EventType: "issue.linked", EventIssueID: src.ID,
				FromShortID: src.ShortID, FromUID: src.UID,
				ToShortID: dst.ShortID, ToUID: dst.UID, Actor: "worker",
			})
		require.NoError(t, err)
		srcAfter := daemontest.ReadIssueRevision(t, env.DB, src.ID)

		// Turn targetProject into a read-only spoke replica (PushEnabled=false).
		_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
			ProjectID: targetProject.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: targetProject.UID,
			Enabled: true, PushEnabled: false, Actor: "worker",
		})
		require.NoError(t, err)

		// Duplicate link with matching If-Match returns 200 changed=false.
		resp, raw := daemontest.DoRawWithExplicitHeader(t, env.URL, http.MethodPost,
			daemontest.IssueRoute(sourceProject.ID, src.ShortID, "links"),
			map[string]any{"actor": "worker", "type": "blocks", "to_ref": targetProject.Name + "#" + dst.ShortID},
			map[string]string{"If-Match": daemontest.RevETag(srcAfter.Revision)})
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
		var dupOut struct {
			Changed bool `json:"changed"`
		}
		require.NoError(t, json.Unmarshal(raw, &dupOut))
		assert.False(t, dupOut.Changed)
	})
}
