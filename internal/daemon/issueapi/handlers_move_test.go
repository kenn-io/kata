package issueapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/kata/internal/api"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// moveURL builds the move action URL for the given source project and issue
// ref so the test bodies stay focused on the request shape rather than path
// construction.
func moveURL(env *testenv.Env, fromPID int64, ref string) string {
	return fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/move", env.URL, fromPID, ref)
}

func TestMoveIssue_HappyPath(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer sub.Unsub()

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	assert.Equal(t, fmt.Sprintf(`"rev-%d"`, iss.Revision+1), resp.Header.Get("ETag"))

	var out struct {
		Issue      db.Issue `json:"issue"`
		EventID    int64    `json:"event_id"`
		NewShortID string   `json:"new_short_id"`
		Changed    bool     `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.True(t, out.Changed)
	assert.Equal(t, tgt.ID, out.Issue.ProjectID)
	assert.Equal(t, out.Issue.ShortID, out.NewShortID)
	assert.NotZero(t, out.EventID)
	assert.Equal(t, iss.Revision+1, out.Issue.Revision)

	// Verify the row really moved.
	stored, err := env.DB.IssueByID(t.Context(), iss.ID)
	require.NoError(t, err)
	assert.Equal(t, tgt.ID, stored.ProjectID)
	assert.Equal(t, out.NewShortID, stored.ShortID)

	committed, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		AfterID: before, ProjectID: tgt.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, committed, 1)
	assert.Equal(t, out.EventID, committed[0].ID)
	assert.Equal(t, "issue.moved", committed[0].Type)

	select {
	case wakeup := <-sub.Ch:
		require.Equal(t, httpd.StreamKindEvent, wakeup.Kind)
		require.NotNil(t, wakeup.Event)
		assert.Equal(t, tgt.ID, wakeup.ProjectID)
		assert.Equal(t, committed[0], *wakeup.Event)
	case <-time.After(time.Second):
		t.Fatal("move committed without publishing its event wakeup")
	}
}

// TestMoveIssue_ImportMappingCollisionReturns409 returns a move-specific
// conflict that identifies the colliding source identity.
func TestMoveIssue_ImportMappingCollisionReturns409(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	tgtIssue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "existing mapped issue", Author: "tester",
	})
	require.NoError(t, err)

	_, err = env.DB.UpsertImportMapping(t.Context(), db.ImportMappingParams{
		Source: "connector", ExternalID: "same", ObjectType: "issue", ProjectID: src.ID, IssueID: &iss.ID,
	})
	require.NoError(t, err)
	_, err = env.DB.UpsertImportMapping(t.Context(), db.ImportMappingParams{
		Source: "connector", ExternalID: "same", ObjectType: "issue", ProjectID: tgt.ID, IssueID: &tgtIssue.ID,
	})
	require.NoError(t, err)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var envelope struct {
		Status int `json:"status"`
		Error  struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
			Data    struct {
				Mappings []db.ProjectMergeImportMappingCollision `json:"mappings"`
			} `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, http.StatusConflict, envelope.Status)
	require.Equal(t, "issue_move_import_mapping_collision", envelope.Error.Code)
	require.Equal(t, "issue has import mappings that already exist in the target project", envelope.Error.Message)
	require.Equal(t, "resolve import mapping collisions before moving", envelope.Error.Hint)
	require.Equal(t, []db.ProjectMergeImportMappingCollision{{
		Source: "connector", ExternalID: "same", ObjectType: "issue",
	}}, envelope.Error.Data.Mappings)
}

func TestMoveIssue_StaleIfMatch_412(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, `"rev-99"`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusPreconditionFailed, resp.StatusCode)
}

// TestMoveIssue_RequestShape_400 collapses the four near-identical request
// validation tests (missing actor / to_project_uid / If-Match, bad If-Match
// format). Each subtest builds the request body and headers from a row in
// the table; the expectation is uniformly 400.
func TestMoveIssue_RequestShape_400(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	fullBody := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	validIfMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)

	cases := []struct {
		name    string
		body    string
		ifMatch string
	}{
		{"missing_actor", fmt.Sprintf(`{"to_project_uid":%q}`, tgt.UID), validIfMatch},
		{"missing_to_project_uid", `{"actor":"tester"}`, validIfMatch},
		{"missing_if_match", fullBody, ""},
		{"bad_if_match_format", fullBody, `"banana"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), c.body, c.ifMatch)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestMoveIssue_SameProject_400 covers the no-op case where to_project_uid
// resolves to the issue's current project. The handler must reject this with
// a 400 envelope rather than letting the DB layer respond with a generic 500.
func TestMoveIssue_SameProject_400(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, _, iss := daemontest.SeedMovePair(t, env)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, src.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	bs, _ := io.ReadAll(resp.Body)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "same_project")
}

func TestMoveIssue_ToProjectUIDNotFound_404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, _, iss := daemontest.SeedMovePair(t, env)

	// A syntactically valid ULID that doesn't resolve to any project.
	body := `{"actor":"tester","to_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestMoveIssue_SourceProjectArchived_404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)

	// Soft-delete the source project directly via SQL so ActiveProjectByID rejects it.
	_, err := env.DB.ExecContext(t.Context(),
		`UPDATE projects SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`,
		src.ID)
	require.NoError(t, err)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestMoveIssue_TargetProjectArchived_404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)

	// Archive the target project.
	_, err := env.DB.ExecContext(t.Context(),
		`UPDATE projects SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`,
		tgt.ID)
	require.NoError(t, err)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestMoveIssue_IssueNotFound_404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, _ := daemontest.SeedMovePair(t, env)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, "zzzz9"), body, `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestMoveIssue_PreservesLinks pins the storage-v16 contract: moving an
// issue never touches its links. Endpoints are row ids and UIDs, both
// stable across a move, so every edge survives verbatim.
func TestMoveIssue_PreservesLinks(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)

	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: src.ID, Title: "peer stays behind", Author: "tester",
	})
	require.NoError(t, err)
	for _, typ := range []string{"parent", "blocks"} {
		_, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: iss.ID, ToIssueID: peer.ID, Type: typ, Author: "tester",
		})
		require.NoError(t, err)
	}

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "move must succeed with links anchored; body: %s", raw)

	links, err := env.DB.LinksByIssue(t.Context(), iss.ID)
	require.NoError(t, err)
	require.Len(t, links, 2, "both links survive the move")
	for _, l := range links {
		assert.Equal(t, iss.UID, l.FromIssueUID, "uid endpoints untouched")
		assert.Equal(t, peer.UID, l.ToIssueUID)
	}
}

func TestMoveIssue_RecurrencePinned_409(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)

	// Pin the issue to a recurrence by inserting a recurrences row and
	// pointing issues.recurrence_id at it. This mirrors the DB-layer test
	// helper.
	res, err := env.DB.ExecContext(t.Context(), `
		INSERT INTO recurrences
		  (uid, project_id, rrule, dtstart, timezone,
		   template_title, template_body,
		   template_labels, template_metadata, author)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"REC00000000000000000000999", src.ID, "FREQ=WEEKLY", "2026-05-11", "UTC",
		"tpl", "", `[]`, `{}`, "tester")
	require.NoError(t, err)
	rid, err := res.LastInsertId()
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(),
		`UPDATE issues SET recurrence_id = ?, occurrence_key = '2026-05-11' WHERE id = ?`,
		rid, iss.ID)
	require.NoError(t, err)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, ifMatch)
	raw := daemontest.ReadClose(t, resp)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "recurrence_pinned")
	var envelope api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &envelope))
	assert.Equal(t, "can't move: repeat history stays here even if repeats stop. Create a new issue in the other project. To move a parent, unlink repeating subtasks", envelope.Error.Message)
	assert.Empty(t, envelope.Error.Hint)
}

func TestMoveIssue_RecurringParentPinned_409(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, parent := daemontest.SeedMovePair(t, env)
	definition := cron.JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 3600},
		Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
		Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Recurring child"},
		Overlap: "allow", Catchup: "latest",
	}
	_, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{
		ProjectID: src.ID, Name: "Recurring job", Actor: "tester", Definition: definition,
	})
	require.NoError(t, err)
	parent, err = env.DB.IssueByID(t.Context(), parent.ID)
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, parent.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, parent.ShortID), body, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "body: %s", raw)

	var env409 struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env409))
	assert.Equal(t, "recurring_parent_pinned", env409.Error.Code)
	current, err := env.DB.IssueByID(t.Context(), parent.ID)
	require.NoError(t, err)
	assert.Equal(t, src.ID, current.ProjectID)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestMoveIssue_StorageConflicts_409(t *testing.T) {
	tests := []struct {
		name string
		code string
		seed func(*testing.T, *testenv.Env, db.Project, db.Project, db.Issue)
	}{
		{
			name: "import mapping collision",
			code: "issue_move_import_mapping_collision",
			seed: func(t *testing.T, env *testenv.Env, src, tgt db.Project, issue db.Issue) {
				peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: tgt.ID, Title: "Target issue", Author: "tester",
				})
				require.NoError(t, err)
				for projectID, issueID := range map[int64]int64{src.ID: issue.ID, tgt.ID: peer.ID} {
					_, err = env.DB.UpsertImportMapping(t.Context(), db.ImportMappingParams{
						Source: "example-import", ExternalID: "same-issue", ObjectType: "issue",
						ProjectID: projectID, IssueID: &issueID,
					})
					require.NoError(t, err)
				}
			},
		},
		{
			name: "active external root claim",
			code: "external_root_claim_active",
			seed: func(t *testing.T, env *testenv.Env, _, _ db.Project, issue db.Issue) {
				now := time.Now().UTC()
				binding, _, err := env.DB.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
					ProjectID: issue.ProjectID, IssueID: issue.ID, ConnectorInstance: "notes",
					ExternalRootKey: "claimed-root", ExternalAccountKey: "example-account",
					Actor: "tester", ReceiveCommentsAfter: now,
				})
				require.NoError(t, err)
				_, claimed, err := env.DB.ClaimExternalRootBinding(
					t.Context(), binding.ID, "move-claim", now, now.Add(-time.Minute),
				)
				require.NoError(t, err)
				require.True(t, claimed)
			},
		},
		{
			name: "external root issue sync conflict",
			code: "external_root_issue_sync_conflict",
			seed: func(t *testing.T, env *testenv.Env, _, tgt db.Project, issue db.Issue) {
				_, _, err := env.DB.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
					ProjectID: issue.ProjectID, IssueID: issue.ID, ConnectorInstance: "notes",
					ExternalRootKey: "synced-root", ExternalAccountKey: "example-account",
					Actor: "tester", ReceiveCommentsAfter: time.Now().UTC(),
				})
				require.NoError(t, err)
				_, err = env.DB.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
					ProjectID: tgt.ID, Provider: "example", SourceKey: "connector:notes",
					RemoteID: "target", DisplayName: "Target sync", Config: []byte(`{}`), IntervalSeconds: 300,
				})
				require.NoError(t, err)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			src, tgt, issue := daemontest.SeedMovePair(t, env)
			test.seed(t, env, src, tgt, issue)

			body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
			ifMatch := fmt.Sprintf(`"rev-%d"`, issue.Revision)
			resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, issue.ShortID), body, ifMatch)
			raw := daemontest.ReadClose(t, resp)
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, test.code)

			if test.code == "issue_move_import_mapping_collision" {
				var envelope struct {
					Error struct {
						Data struct {
							Mappings []db.ProjectMergeImportMappingCollision `json:"mappings"`
						} `json:"data"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(raw, &envelope))
				assert.Equal(t, []db.ProjectMergeImportMappingCollision{{
					Source: "example-import", ExternalID: "same-issue", ObjectType: "issue",
				}}, envelope.Error.Data.Mappings)
			}
		})
	}
}

// TestEditIssue_CrossProjectLinkTargets pins link-target resolution forms via
// the edit path: a foreign ULID and a foreign qualified ref both resolve
// (links span projects since storage v16), set_parent works cross-project, and
// a nonexistent ULID is a plain issue_not_found with no same-project verbiage
// (misses now mean "not found anywhere", and single-token auth makes that no
// leak).
func TestEditIssue_CrossProjectLinkTargets(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	peer1, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "peer one", Author: "tester",
	})
	require.NoError(t, err)
	peer2, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "peer two", Author: "tester",
	})
	require.NoError(t, err)
	peer3, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "peer three", Author: "tester",
	})
	require.NoError(t, err)
	subjectPath := env.URL + daemontest.IssuePathRef(src.ID, iss.ShortID, "")

	// 1. Foreign ULID resolves as an add target.
	body := fmt.Sprintf(`{"actor":"tester","links_delta":{"add_related":[%q]}}`, peer1.UID)
	resp := daemontest.DoPatch(t, env, subjectPath, body, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	// 2. Foreign qualified short_id resolves as an add target.
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"add_blocked_by":[%q]}}`,
		tgt.Name+"#"+peer2.ShortID)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	// 3. Cross-project set_parent via the edit path must work (not only POST
	// /links), and remove_parent must then clean it up.
	qualifiedPeer3 := tgt.Name + "#" + peer3.ShortID
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"set_parent":%q}}`, qualifiedPeer3)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "set_parent body: %s", raw)

	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"remove_parent":%q}}`, qualifiedPeer3)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "remove_parent body: %s", raw)

	// 4. A nonexistent ULID is a plain issue_not_found with no same-project
	// verbiage.
	bogus := `{"actor":"tester","links_delta":{"add_related":["01ZZZZZZZZZZZZZZZZZZZZZZZZ"]}}`
	resp = daemontest.DoPatch(t, env, subjectPath, bogus, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusNotFound, resp.StatusCode, "body: %s", raw)
	var env404 struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env404))
	assert.Equal(t, "issue_not_found", env404.Error.Code)
	assert.Contains(t, env404.Error.Message, "issue not found")
	assert.NotContains(t, env404.Error.Message, "same project")

	// 5. A soft-deleted foreign issue in an active project is resolved with
	// IncludeDeletedNo on the add path, so add_related must 404.
	softDeleted, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "soft-deleted foreign peer", Author: "tester",
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), softDeleted.ID, "tester", "")
	require.NoError(t, err)
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"add_related":[%q]}}`, softDeleted.UID)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusNotFound, resp.StatusCode, "soft-deleted add body: %s", raw)
}

// TestEditIssue_ArchivedPeerRules pins the archived-peer policy: adds reject a
// target in an archived project with 409 link_target_archived (naming the
// project), while removes still resolve archived peers so existing links can
// always be cleaned up.
func TestEditIssue_ArchivedPeerRules(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "peer to archive", Author: "tester",
	})
	require.NoError(t, err)
	subjectPath := env.URL + daemontest.IssuePathRef(src.ID, iss.ShortID, "")

	// 1. Link subject→peer while the peer's project is active.
	body := fmt.Sprintf(`{"actor":"tester","links_delta":{"add_related":[%q]}}`, peer.UID)
	resp := daemontest.DoPatch(t, env, subjectPath, body, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	// 2. Archive the peer's project.
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: tgt.ID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	// 3. A new add against the archived peer is rejected.
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"add_blocks":[%q]}}`, peer.UID)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "body: %s", raw)
	var env409 struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env409))
	assert.Equal(t, "link_target_archived", env409.Error.Code)
	assert.Contains(t, env409.Error.Message, tgt.Name)
	// Remedy belongs in the hint field, not the message.
	assert.Equal(t, "unarchive the project to add links", env409.Error.Hint)

	// 4. Removing the existing link to the archived peer still resolves.
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"remove_related":[%q]}}`, peer.UID)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
}

// TestEditIssue_ArchivedPeerRules_QualifiedRef pins the same archived-peer
// policy as TestEditIssue_ArchivedPeerRules but exercises the QUALIFIED-REF
// form ("project#short_id") instead of the bare ULID. This is the form that
// requires ProjectByNameIncludingArchived: the project lookup must succeed
// so the gate can reject adds and permit removes. Swapping that call to the
// active-only ProjectByName would turn the 409 into a 404 and break this test,
// killing Mutation A.
func TestEditIssue_ArchivedPeerRules_QualifiedRef(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: tgt.ID, Title: "peer via qualified ref", Author: "tester",
	})
	require.NoError(t, err)
	subjectPath := env.URL + daemontest.IssuePathRef(src.ID, iss.ShortID, "")
	qualifiedRef := tgt.Name + "#" + peer.ShortID

	// 1. Link subject→peer via qualified ref while the peer's project is active.
	body := fmt.Sprintf(`{"actor":"tester","links_delta":{"add_related":[%q]}}`, qualifiedRef)
	resp := daemontest.DoPatch(t, env, subjectPath, body, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "initial add body: %s", raw)

	// 2. Archive the peer's project.
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: tgt.ID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	// 3. A new add via qualified ref against the archived peer is rejected with
	// 409 link_target_archived (project resolves via IncludingArchived, then
	// the gate fires). A 404 here would mean the project lookup used the
	// active-only path and lost the archived project entirely.
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"add_blocks":[%q]}}`, qualifiedRef)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "add body: %s", raw)
	var env409 struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env409))
	assert.Equal(t, "link_target_archived", env409.Error.Code)
	assert.Contains(t, env409.Error.Message, tgt.Name)

	// 4. Removing the existing link via qualified ref into the archived project
	// still resolves — tolerant removes must work even when the target project
	// is archived.
	body = fmt.Sprintf(`{"actor":"tester","links_delta":{"remove_related":[%q]}}`, qualifiedRef)
	resp = daemontest.DoPatch(t, env, subjectPath, body, "")
	raw = daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "remove body: %s", raw)
}

func TestMoveIssue_FederationErrorNamesMoveRestriction(t *testing.T) {
	for _, role := range []db.FederationRole{db.FederationRoleHub, db.FederationRoleSpoke} {
		t.Run(string(role), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			src, tgt, iss := daemontest.SeedMovePair(t, env)
			_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
				ProjectID: src.ID, Role: role, HubURL: "https://hub.example",
				HubProjectID: src.ID, HubProjectUID: src.UID, Enabled: true,
			})
			require.NoError(t, err)
			body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
			resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, `"rev-1"`)
			defer func() { _ = resp.Body.Close() }()
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
			assert.Contains(t, string(raw), `"code":"federated_move_unsupported"`)
			assert.Contains(t, string(raw), "cross-project moves involving a federated project are unsupported")
			assert.NotContains(t, string(raw), "spoke project is read-only")
		})
	}
	t.Run("retained history", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("tok"))
		src, tgt, issue := daemontest.SeedMovePair(t, env)
		ctx := t.Context()
		for _, project := range []db.Project{src, tgt} {
			_, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
		}
		_, err := env.DB.LeaveFederationReplica(ctx, src.ID)
		require.NoError(t, err)
		_, event, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "old-actor", Body: "local"})
		require.NoError(t, err)
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: src.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: src.ID, HubProjectUID: src.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		kept, err := env.DB.KeepFederationEventLocal(ctx, src.ID, event.ID)
		require.NoError(t, err)
		require.True(t, kept)
		issue, err = env.DB.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, tgt.UID)
		resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, issue.ShortID), body, fmt.Sprintf(`"rev-%d"`, issue.Revision))
		raw := daemontest.ReadClose(t, resp)
		require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
		assert.Contains(t, string(raw), `"code":"federated_move_unsupported"`)
		assert.Contains(t, string(raw), "project has retained local events after rejoin")
	})
}

func TestMoveIssuePublishesSubtreeEventsOnce(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.Hooks = sink })
	source, target, root := daemontest.SeedMovePair(t, env)
	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: source.ID, Title: "child", Author: "tester",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
	})
	require.NoError(t, err)
	root, err = env.DB.IssueByID(t.Context(), root.ID)
	require.NoError(t, err)
	subscription := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.IssuePathRef(source.ID, root.ShortID, "actions/move"),
		map[string]any{"actor": "tester", "to_project_uid": target.UID},
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, root.Revision)})
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	expected := map[string]bool{root.UID: false, child.UID: false}
	for range 2 {
		select {
		case message := <-subscription.Ch:
			require.NotNil(t, message.Event)
			require.Equal(t, target.ID, message.ProjectID)
			require.Equal(t, "issue.moved", message.Event.Type)
			require.NotNil(t, message.Event.IssueUID)
			uid := *message.Event.IssueUID
			require.Contains(t, expected, uid)
			require.False(t, expected[uid], "each moved issue must be broadcast once")
			expected[uid] = true
		default:
			t.Fatal("missing committed move event")
		}
	}
	select {
	case message := <-subscription.Ch:
		t.Fatalf("duplicate move broadcast: %+v", message)
	default:
	}
	captured := sink.Snapshot()
	require.Len(t, captured, 2, "each moved issue must enqueue its hook event once")
	require.NotEqual(t, captured[0].UID, captured[1].UID)
}

func TestMoveIssueWakesLiveFormerProjectStream(t *testing.T) {
	env := testenv.New(t)
	source, target, issue := daemontest.SeedMovePair(t, env)
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	response := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+fmt.Sprintf("project_id=%d&after_id=%d", source.ID, cursor-1), nil)
	defer func() { _ = response.Body.Close() }()
	framer := daemontest.NewSSEFramer(response.Body)
	initial, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "initial source event must finish draining before the move")
	require.Equal(t, "issue.created", initial.Event)

	// A global wakeup may cover unrelated data, but the durable project filter
	// must still omit that event from this source stream.
	unrelated, event, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "unrelated", Author: "tester"})
	require.NoError(t, err)
	env.Broadcaster.Broadcast(httpd.NewEventMsg(target.ID, event))
	env.Broadcaster.Broadcast(httpd.NewResetMsg(target.ID, event.ID))
	moved, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(source.ID, issue.ShortID, "actions/move"),
		map[string]any{"actor": "tester", "to_project_uid": target.UID},
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, issue.Revision)})
	require.Equal(t, http.StatusOK, moved.StatusCode, string(raw))
	frame, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "former-project live stream must observe the move without another source mutation")
	require.Equal(t, "issue.moved", frame.Event)
	require.Contains(t, frame.Data, issue.UID)
	require.NotContains(t, frame.Data, unrelated.UID)
}

type projectEventReadCounter struct {
	db.Storage
	projectID int64
	reads     atomic.Int64
}

func (s *projectEventReadCounter) EventsAfter(ctx context.Context, query db.EventsAfterParams) ([]db.Event, error) {
	if query.ProjectID == s.projectID {
		s.reads.Add(1)
	}
	return s.Storage.EventsAfter(ctx, query)
}

func TestProjectStreamIgnoresUnrelatedEventWakeups(t *testing.T) {
	var counter *projectEventReadCounter
	env := testenv.New(t, func(cfg *httpd.Config) {
		counter = &projectEventReadCounter{Storage: cfg.DB}
		cfg.DB = counter
	})
	source, target, _ := daemontest.SeedMovePair(t, env)
	counter.projectID = source.ID
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	response := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+fmt.Sprintf("project_id=%d&after_id=%d", source.ID, cursor-1), nil)
	defer func() { _ = response.Body.Close() }()
	framer := daemontest.NewSSEFramer(response.Body)
	initial, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok)
	require.Equal(t, "issue.created", initial.Event)
	before := counter.reads.Load()

	_, foreign, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "unrelated", Author: "tester"})
	require.NoError(t, err)
	for range 20 {
		env.Broadcaster.Broadcast(httpd.NewEventMsg(target.ID, foreign))
	}
	own, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues", source.ID), map[string]any{"actor": "tester", "title": "source update"}, nil)
	require.Equal(t, http.StatusOK, own.StatusCode, string(raw))
	frame, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "source stream must remain available for its own events")
	require.Equal(t, "issue.created", frame.Event)
	require.Contains(t, frame.Data, "source update")
	require.Equal(t, int64(1), counter.reads.Load()-before, "unrelated wakeups must not trigger durable source-event reads")
}

func TestMoveIssue_DisabledSyncOnDescendant(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	source, target, root := daemontest.SeedMovePair(t, env)
	ctx := t.Context()
	child, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
	require.NoError(t, err)
	binding, err := env.DB.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: source.ID, Provider: "notion", SourceKey: "notion:tasks", RemoteID: "tasks", DisplayName: "Example tasks", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = env.DB.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: source.ID, Source: binding.SourceKey, ExternalID: "page-1", ObjectType: "issue", IssueID: &child.ID})
	require.NoError(t, err)
	_, err = env.DB.DisableIssueSyncBindingByID(ctx, binding.ID)
	require.NoError(t, err)
	root, err = env.DB.IssueByID(ctx, root.ID)
	require.NoError(t, err)
	for _, dry := range []bool{true, false} {
		body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":%t}`, target.UID, dry)
		resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, source.ID, root.ShortID), body, fmt.Sprintf(`"rev-%d"`, root.Revision))
		raw := daemontest.ReadClose(t, resp)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_move_sync_conflict")
		require.Contains(t, string(raw), source.Name+"#"+child.ShortID)
		require.Contains(t, string(raw), binding.SourceKey)
	}
}

// Contract: a descendant in an archived project refuses the subtree with a
// conflict that names the descendant, in previews and writes.
func TestMoveIssue_ArchivedDescendantConflict(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	source, target, root := daemontest.SeedMovePair(t, env)
	archived, err := env.DB.CreateProject(t.Context(), "archived")
	require.NoError(t, err)
	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: archived.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
	require.NoError(t, err)
	root, err = env.DB.IssueByID(t.Context(), root.ID)
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: archived.ID, Actor: "tester", Force: true})
	require.NoError(t, err)
	for _, dry := range []bool{true, false} {
		body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":%t}`, target.UID, dry)
		resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, source.ID, root.ShortID), body, fmt.Sprintf(`"rev-%d"`, root.Revision))
		raw := daemontest.ReadClose(t, resp)
		require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Data    struct {
					Descendant db.IssueMoveDescendant `json:"descendant"`
				} `json:"data"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		assert.Equal(t, "issue_move_descendant_archived", envelope.Error.Code)
		assert.Contains(t, envelope.Error.Message, "archived#"+child.ShortID)
		assert.Equal(t, db.IssueMoveDescendant{UID: child.UID, ShortID: child.ShortID, ProjectUID: archived.UID, ProjectName: archived.Name}, envelope.Error.Data.Descendant)
	}
}

func TestMoveIssue_IntoLeftFederatedProject_409(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: tgt.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: tgt.UID, Actor: "tester", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	_, err = env.DB.LeaveFederationReplica(t.Context(), tgt.ID)
	require.NoError(t, err)

	for _, dry := range []bool{true, false} {
		body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":%t}`, tgt.UID, dry)
		resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, fmt.Sprintf(`"rev-%d"`, iss.Revision))
		raw := daemontest.ReadClose(t, resp)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federated_move_unsupported")
		var envelope api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &envelope))
		assert.Equal(t, db.ErrFederatedMoveIntoLeftProject.Error(), envelope.Error.Message)
		assert.Contains(t, envelope.Error.Hint, "reconnect the project first")
	}
}
