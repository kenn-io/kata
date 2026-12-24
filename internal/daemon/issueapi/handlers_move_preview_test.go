package issueapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestMoveIssue_Preview(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.Hooks = sink })
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer sub.Unsub()
	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":true}`, tgt.UID)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, `"rev-1"`, resp.Header.Get("ETag"))
	assert.Contains(t, string(raw), `"changed":false`)
	assert.Contains(t, string(raw), `"event_id":0`)
	assert.NotContains(t, string(raw), `"new_short_id"`)
	stored, err := env.DB.IssueByID(t.Context(), iss.ID)
	require.NoError(t, err)
	assert.Equal(t, iss, stored)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, cursor, after)
	assert.Empty(t, sink.Snapshot())
	select {
	case event := <-sub.Ch:
		t.Fatalf("preview broadcast %+v", event)
	default:
	}
}

func TestMoveIssue_SingleLeavesDescendants(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(fmt.Sprint(single), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			src, tgt, iss := daemontest.SeedMovePair(t, env)
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: src.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: iss.ID}}})
			require.NoError(t, err)
			root, err := env.DB.IssueByID(t.Context(), iss.ID)
			require.NoError(t, err)
			wantMoved, wantChildProject := []string{iss.UID, child.UID}, tgt.ID
			if single {
				wantMoved, wantChildProject = []string{iss.UID}, src.ID
			}
			for _, dry := range []bool{true, false} {
				body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":%t,"single":%t}`, tgt.UID, dry, single)
				resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, fmt.Sprintf(`"rev-%d"`, root.Revision))
				raw := daemontest.ReadClose(t, resp)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
				var out struct {
					Issues []db.Issue `json:"issues"`
				}
				require.NoError(t, json.Unmarshal(raw, &out))
				var moved []string
				for _, issue := range out.Issues {
					moved = append(moved, issue.UID)
				}
				assert.Equal(t, wantMoved, moved, "dry run: %t", dry)
			}
			stored, err := env.DB.IssueByID(t.Context(), child.ID)
			require.NoError(t, err)
			assert.Equal(t, wantChildProject, stored.ProjectID)
		})
	}
}

func TestMoveIssue_PreviewValidation(t *testing.T) {
	cases := []struct {
		name, ifMatch string
		status        int
		prepare       func(*testing.T, *testenv.Env, db.Project, db.Project, db.Issue)
	}{
		{name: "valid revision", ifMatch: `"rev-1"`, status: 200},
		{name: "stale revision", ifMatch: `"rev-99"`, status: 412},
		{name: "malformed revision", ifMatch: `"bad"`, status: 400},
		{name: "source archived", status: 404, prepare: func(t *testing.T, e *testenv.Env, s, _ db.Project, _ db.Issue) {
			_, _, err := e.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: s.ID, Actor: "tester", Force: true})
			require.NoError(t, err)
		}},
		{name: "target archived", status: 404, prepare: func(t *testing.T, e *testenv.Env, _, d db.Project, _ db.Issue) {
			_, _, err := e.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: d.ID, Actor: "tester", Force: true})
			require.NoError(t, err)
		}},
		{name: "recurrence", status: 409, prepare: func(t *testing.T, e *testenv.Env, s, _ db.Project, i db.Issue) {
			r, _, err := e.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{ProjectID: s.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2026-09-28", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "recurring"}})
			require.NoError(t, err)
			_, err = e.DB.ExecContext(t.Context(), `UPDATE issues SET recurrence_id=?, occurrence_key='2026-09-28' WHERE id=?`, r.ID, i.ID)
			require.NoError(t, err)
		}},
		{name: "federation", status: 409, prepare: func(t *testing.T, e *testenv.Env, s, _ db.Project, _ db.Issue) {
			_, err := e.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: s.ID, Role: db.FederationRoleHub, HubProjectUID: s.UID, Enabled: true})
			require.NoError(t, err)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			src, tgt, iss := daemontest.SeedMovePair(t, env)
			if c.prepare != nil {
				c.prepare(t, env, src, tgt, iss)
			}
			body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":true}`, tgt.UID)
			resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, c.ifMatch)
			raw := daemontest.ReadClose(t, resp)
			assert.Equal(t, c.status, resp.StatusCode, string(raw))
		})
	}
}

func TestMoveIssue_PreviewRequiresAuthentication(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":true}`, tgt.UID)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, moveURL(env, src.ID, iss.ShortID), strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw := daemontest.ReadClose(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))
}

func TestMoveIssue_PreviewRejectsSameProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	src, _, iss := daemontest.SeedMovePair(t, env)
	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q,"dry_run":true}`, src.UID)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, src.ID, iss.ShortID), body, "")
	raw := daemontest.ReadClose(t, resp)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), `"code":"same_project"`)
}

func TestMoveIssue_PreviewDoesNotWidenScopedTokenAuthority(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	src, tgt, iss := daemontest.SeedMovePair(t, env)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: src.UID, RootIssueUID: iss.UID},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	body := fmt.Sprintf(`{"to_project_uid":%q,"dry_run":true}`, tgt.UID)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, moveURL(env, src.ID, iss.ShortID), strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer worker-token")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw := daemontest.ReadClose(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))
}

func TestMoveIssue_TreePublishesEachEvent(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.Hooks = sink })
	source, target, root := daemontest.SeedMovePair(t, env)
	child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
	require.NoError(t, err)
	root, err = env.DB.IssueByID(t.Context(), root.ID)
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer sub.Unsub()
	body := fmt.Sprintf(`{"actor":"tester","to_project_uid":%q}`, target.UID)
	resp := daemontest.DoPostWithIfMatch(t, env, moveURL(env, source.ID, root.ShortID), body, fmt.Sprintf(`"rev-%d"`, root.Revision))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	events := sink.Snapshot()
	require.Len(t, events, 2)
	require.Equal(t, root.UID, *events[0].IssueUID)
	require.Equal(t, child.UID, *events[1].IssueUID)
	for _, expected := range events {
		select {
		case msg := <-sub.Ch:
			require.Equal(t, expected.ID, msg.Event.ID)
		case <-time.After(time.Second):
			t.Fatal("missing moved event")
		}
	}
}

// Contract: writes using an old reference publish in the current project.
func TestMoveIssue_OldReferencePublishesToCurrentProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	source, target, issue := daemontest.SeedMovePair(t, env)
	_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: target.ID})
	defer sub.Unsub()
	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/comments", env.URL, source.ID, issue.ShortID)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","body":"continued work"}`, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	select {
	case msg := <-sub.Ch:
		require.Equal(t, target.ID, msg.ProjectID)
	case <-time.After(time.Second):
		t.Fatal("old-reference write did not publish to current project")
	}
}
