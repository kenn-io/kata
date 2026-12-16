package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func TestClaimNextReadyEmptyThenClaim(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	path := projectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run-1"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"Queue", "api"}, "exclude_labels": []string{"paused"}}
	resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"issue":null,"events":[],"changed":false}`, string(raw))

	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	mkIssue(t, env, pid, "outside filter")
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "excluded", Author: "tester", Labels: []string{"api", "queue", "paused"}, Priority: new(int64(0)),
	})
	require.NoError(t, err)
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.True(t, out.Changed)
	require.NotNil(t, out.Issue)
	require.Equal(t, issue.UID, out.Issue.UID)
	require.NotEmpty(t, out.Issue.QualifiedID)
	require.ElementsMatch(t, []string{"api", "queue"}, out.Issue.Labels)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "alice", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	require.Len(t, out.Events, 1)
	require.Equal(t, "issue.assigned", out.Events[0].Type)
	require.Equal(t, &out.Events[0], out.Event)
	require.NotContains(t, string(raw), "run-1")
}

func TestClaimNextReadyValidation(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	for _, body := range []map[string]any{
		{"actor": "  "}, {"actor": "alice", "ttl_seconds": 59}, {"actor": "alice", "ttl_seconds": 86401},
	} {
		resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", body, nil)
		require.Equal(t, 400, resp.StatusCode, string(raw))
	}
}

func TestClaimNextReadyInvalidLabels(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "waiting", Author: "tester", Labels: []string{"blocked"},
	})
	require.NoError(t, err)
	for _, field := range []string{"labels", "exclude_labels"} {
		t.Run(field, func(t *testing.T) {
			body := map[string]any{"actor": "alice", field: []string{"blocked "}}
			resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", body, nil)
			assertAPIError(t, resp.StatusCode, raw, 400, "validation")
		})
	}
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
}

func TestClaimNextReadyReplay(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	path := projectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"api", "queue"}, "exclude_labels": []string{"paused", "later"}}
	claim := func() api.ClaimNextReadyIssueResponseBody {
		t.Helper()
		resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var out api.ClaimNextReadyIssueResponseBody
		require.NoError(t, json.Unmarshal(raw, &out))
		require.NotNil(t, out.Issue)
		require.Equal(t, issue.UID, out.Issue.UID)
		if !out.Changed {
			require.Nil(t, out.Event)
			require.Equal(t, []db.Event{}, out.Events)
		}
		return out
	}
	first := claim()
	require.True(t, first.Changed)
	env = testenv.NewFromDB(t, filepath.Join(env.Home, "kata.db"))
	body["labels"] = []string{"QUEUE", "Api", "api"}
	body["exclude_labels"] = []string{"Later", "paused", "later"}
	retry := claim()
	require.False(t, retry.Changed)
	require.Equal(t, first.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
	renewed, err := env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "alice", TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
	retry = claim()
	require.False(t, retry.Changed)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
	for field, value := range map[string]any{"actor": "bob", "ttl_seconds": 301, "labels": []string{}, "exclude_labels": []string{"paused"}} {
		old := body[field]
		body[field] = value
		resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
		assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
		body[field] = old
	}
}

func TestClaimNextReadyLostClaim(t *testing.T) {
	for _, state := range []string{"reassigned", "released", "expired", "closed", "moved", "released and reclaimed", "expired and reclaimed", "reassigned and returned"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			pid := mkProject(t, env, "", "example-project")
			issue := mkIssue(t, env, pid, "first")
			path := projectPath(pid) + "/ready/actions/claim"
			headers := map[string]string{"Idempotency-Key": "run"}
			body := map[string]any{"actor": "alice", "ttl_seconds": 300}
			resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
			require.Equal(t, 200, resp.StatusCode, string(raw))
			current, err := env.DB.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			switch state {
			case "reassigned", "reassigned and returned":
				_, _, _, err = env.DB.UpdateOwner(ctx, issue.ID, new("bob"), "alice")
				if state == "reassigned and returned" {
					require.NoError(t, err)
					_, _, _, err = env.DB.UpdateOwner(ctx, issue.ID, new("alice"), "bob")
				}
			case "released", "released and reclaimed":
				_, _, _, err = env.DB.UpdateOwner(ctx, issue.ID, nil, "alice")
				if state == "released and reclaimed" {
					require.NoError(t, err)
					resp, raw = envDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Idempotency-Key": "another-run"})
					require.Equal(t, 200, resp.StatusCode, string(raw))
					require.Contains(t, string(raw), issue.UID)
				}
			case "expired and reclaimed":
				var result db.ClaimResult
				result, err = env.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
					IssueID: issue.ID, Actor: "alice", TTL: time.Hour, Now: *current.AssignmentExpiresOn,
				})
				require.NoError(t, err)
				require.Len(t, result.Events, 2)
				require.Equal(t, "issue.assignment_expired", result.Events[0].Type)
			case "expired":
				_, err = env.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
					IssueID: issue.ID, Actor: "alice", TTL: time.Minute, Now: time.Now().Add(-time.Hour),
				})
			case "closed":
				_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "alice", "", nil)
			case "moved":
				_, err = env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
					IssueID: issue.ID, FromProjectID: pid, ToProjectID: mkProject(t, env, "", "other-project"),
					IfMatchRev: current.Revision, Actor: "alice",
				})
			}
			require.NoError(t, err)
			mkIssue(t, env, pid, "second")
			before, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
			assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
			after, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestClaimNextReadyUnavailable(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	issue := mkIssue(t, env, pid, "first")
	path := projectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]string{"actor": "alice"}
	resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "alice", "removed")
	require.NoError(t, err)
	next := mkIssue(t, env, pid, "second")
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	// A hard purge removes the receipt along with all the issue's events.
	_, err = env.DB.PurgeIssue(t.Context(), issue.ID, "alice", nil)
	require.NoError(t, err)
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), next.UID)
}

func TestClaimNextReadyScoped(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := mkIssue(t, env, project.ID, "visible")
	hidden := mkIssue(t, env, project.ID, "outside subtree")
	newScopedTokens(t, env, project, root)
	path := projectPath(project.ID) + "/ready/actions/claim"
	headers := map[string]string{"Authorization": "Bearer worker-token", "Idempotency-Key": "run"}
	body := map[string]string{"actor": "spoof"}
	resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NotContains(t, string(raw), "idempotency_key")
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue)
	require.Equal(t, root.UID, out.Issue.UID)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "worker-a", *out.Issue.Owner)
	require.NotNil(t, out.Event)
	require.Empty(t, out.Event.ContentHash)
	headers["Authorization"] = "Bearer coordinator-token"
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
	headers["Idempotency-Key"] = "another"
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), hidden.UID)
	headers["Authorization"] = "Bearer worker-token"
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	require.NotContains(t, string(raw), hidden.UID)
}

func TestClaimNextReadyFederation(t *testing.T) {
	hub, spoke, hp, sp, issue, token := createClaimForwardingPair(t, "claim,pull,push")
	body := map[string]any{"actor": "tester", "ttl_seconds": 300}
	path := projectPath(hp.ID) + "/ready/actions/claim"
	headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "same"}
	body["actor"] = "spoof"
	for _, caps := range []string{"claim", "pull", "invalid"} {
		bad := "invalid"
		if caps != "invalid" {
			instance, err := uid.New()
			require.NoError(t, err)
			bad = createClaimEnrollment(t, hub, hp.ID, instance, caps).Token
		}
		resp, raw := envDoRaw(t, hub, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + bad, "Idempotency-Key": "same"})
		assertAPIError(t, resp.StatusCode, raw, 403, "auth_invalid")
	}
	resp, raw := envDoRaw(t, hub, http.MethodPost, path, map[string]string{"actor": "tester"}, headers)
	require.Equal(t, 400, resp.StatusCode, string(raw))
	var position string
	for _, changed := range []bool{true, false} {
		resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var out struct {
			Assignment map[string]any
			Changed    bool
			Issue      any
			Events     []any
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Nil(t, out.Issue)
		require.Empty(t, out.Events)
		require.Equal(t, changed, out.Changed)
		require.Len(t, out.Assignment, 5)
		require.Equal(t, issue.UID, out.Assignment["issue_uid"])
		require.Equal(t, hp.UID, out.Assignment["project_uid"])
		require.Equal(t, "tester", out.Assignment["owner"])
		require.NotEmpty(t, out.Assignment["assignment_expires_on"])
		require.NotEmpty(t, out.Assignment["event_uid"])
		if changed {
			position = out.Assignment["event_uid"].(string)
		}
		require.Equal(t, position, out.Assignment["event_uid"])
	}
	// The hub stores a project- and spoke-specific receipt, even though
	// the enrollment actor can be shared by several spokes.
	digest := db.ClaimNextReadyKeyDigest(hp.UID, spoke.DB.InstanceUID()+"\x00same")
	receipt, err := hub.DB.LookupIssueMutationIdempotency(t.Context(), hp.ID, "issue.assigned", digest, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, position, receipt.Event.UID)

	// Two full pages of renewals require a final empty read. Replay must
	// still point at the last renewal, not the end of the first page.
	var renewed db.ClaimResult
	now := time.Now()
	for i := range 200 {
		renewed, err = hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: "tester", TTL: time.Hour, Now: now.Add(time.Duration(i) * time.Second),
		})
		require.NoError(t, err)
		require.NotNil(t, renewed.Event)
	}
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var replay api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &replay))
	require.NotNil(t, replay.Assignment)
	require.Equal(t, renewed.Event.UID, replay.Assignment.EventUID)
	require.Equal(t, renewed.Issue.Owner, replay.Assignment.Owner)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, replay.Assignment.AssignmentExpiresOn)
	_, err = hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "another", Force: true, Now: time.Now()})
	require.NoError(t, err)
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
	assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	path = projectPath(sp.ID) + "/ready/actions/claim"
	resp, raw = envDoRaw(t, spoke, http.MethodPost, path, body, nil)
	assertAPIError(t, resp.StatusCode, raw, 400, "validation")
	require.Contains(t, string(raw), "--idempotency-key")
	for _, field := range []string{"labels", "exclude_labels"} {
		invalid := map[string]any{"actor": "tester", "ttl_seconds": 300, field: []string{"blocked "}}
		resp, raw = envDoRaw(t, spoke, http.MethodPost, path, invalid, map[string]string{"Idempotency-Key": "invalid"})
		assertAPIError(t, resp.StatusCode, raw, 400, "validation")
	}
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), sp.ID)
	require.NoError(t, err)
	binding.PushEnabled = false
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	delete(body, "ttl_seconds")
	resp, raw = envDoRaw(t, spoke, http.MethodPost, path, body, nil)
	assertAPIError(t, resp.StatusCode, raw, 409, "federated_read_only")
	current, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
}

type reclaimDuringNextReplay struct{ db.Storage }

func (s reclaimDuringNextReplay) EventsAfter(ctx context.Context, p db.EventsAfterParams) ([]db.Event, error) {
	if p.IssueUID != "" && p.AfterID > 0 {
		issue, err := s.IssueByUID(ctx, p.IssueUID, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if _, err := s.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: "tester", TTL: time.Hour, Now: *issue.AssignmentExpiresOn,
		}); err != nil {
			return nil, err
		}
	}
	return s.Storage.EventsAfter(ctx, p)
}

func TestClaimNextReadyReclaimedWhileResolvingPullPosition(t *testing.T) {
	hub, _, project, _, _, token := createClaimForwardingPair(t, "claim,pull,push", func(cfg *daemon.ServerConfig) {
		cfg.DB = reclaimDuringNextReplay{cfg.DB}
	})
	path := projectPath(project.ID) + "/ready/actions/claim"
	headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "retry"}
	body := map[string]any{"actor": "tester", "ttl_seconds": 300}
	resp, raw := envDoRaw(t, hub, http.MethodPost, path, body, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
	assertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "idempotency_unavailable")
}

func TestClaimNextReadyConcurrent(t *testing.T) {
	for _, key := range []string{"", "shared"} {
		t.Run("key="+key, func(t *testing.T) {
			ts, d := startDefaultTestServer(t)
			project, err := d.db.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			for _, title := range []string{"one", "two"} {
				_, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
				require.NoError(t, err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var results [5]*httptest.ResponseRecorder
			ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, ts.Listener.Addr())
			for i := range results {
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, projectPath(project.ID)+"/ready/actions/claim", strings.NewReader(`{"actor":"alice"}`))
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("Content-Type", "application/json")
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				results[i] = httptest.NewRecorder()
				wg.Go(func() {
					<-start
					ts.Config.Handler.ServeHTTP(results[i], req)
				})
			}
			close(start)
			wg.Wait()
			hits, changes := 0, 0
			seen := map[string]bool{}
			for _, response := range results {
				require.Equal(t, 200, response.Code, response.Body.String())
				var out api.ClaimNextReadyIssueResponseBody
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
				if out.Issue != nil {
					hits++
					seen[out.Issue.UID] = true
				}
				if out.Changed {
					changes++
				}
			}
			if key == "" {
				require.Equal(t, 2, hits)
				require.Len(t, seen, 2)
			} else {
				require.Equal(t, len(results), hits)
				require.Len(t, seen, 1)
			}
			require.Equal(t, len(seen), changes)
		})
	}
}

func TestClaimNextReadySchema(t *testing.T) {
	schema := daemon.OpenAPIDocument().Components.Schemas.Map()["ClaimNextReadyIssueResponseBody"]
	require.NotNil(t, schema)
	require.ElementsMatch(t, []string{"issue", "events", "changed"}, schema.Required)
	require.True(t, schema.Properties["issue"].Nullable)
	require.Contains(t, schema.Properties["issue"].Properties, "qualified_id")
	require.False(t, schema.Properties["events"].Nullable)
}

func TestClaimNextReadyMovedOutsideProjectScope(t *testing.T) {
	env := testenv.New(t)
	f := newProjectAccessFixture(t, env.DB)
	path := projectPath(f.public.ID) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]string{"actor": "member"}
	status, _, raw := f.request(t, http.MethodPost, path, "member", body, headers)
	require.Equal(t, 200, status, string(raw))
	var first api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &first))
	require.NotNil(t, first.Issue)
	_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: first.Issue.ID, FromProjectID: f.public.ID, ToProjectID: f.private.ID, IfMatchRev: first.Issue.Revision, Actor: "admin",
	})
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(t.Context(), f.team.UID, "member", false, "admin")
	require.NoError(t, err)
	mkIssue(t, env, f.public.ID, "still available")
	status, _, raw = f.request(t, http.MethodPost, path, "member", body, headers)
	assertAPIError(t, status, raw, 409, "idempotency_unavailable")
	require.NotContains(t, string(raw), first.Issue.UID)
}

type failedNextClaimHydration struct{ db.Storage }

func (failedNextClaimHydration) LabelsByIssues(context.Context, int64, []int64) (map[int64][]string, error) {
	return nil, errors.New("cannot hydrate")
}

func TestClaimNextReadyPublishesBeforeHydration(t *testing.T) {
	sink := &recordingSink{}
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.Hooks = sink
		cfg.DB = failedNextClaimHydration{cfg.DB}
	})
	pid := mkProject(t, env, "", "example-project")
	issue := mkIssue(t, env, pid, "expired")
	_, err := env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "previous", Now: time.Now().Add(-time.Hour), TTL: time.Minute})
	require.NoError(t, err)
	for range 2 {
		resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", map[string]string{"actor": "alice"}, map[string]string{"Idempotency-Key": "retry"})
		assertAPIError(t, resp.StatusCode, raw, 500, "internal")
	}
	events := sink.snapshot()
	require.Len(t, events, 2)
	require.Equal(t, "issue.assignment_expired", events[0].Type)
	require.Equal(t, "issue.assigned", events[1].Type)
}

func TestClaimNextReadyRefusesSubtreeForward(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	root := mkIssue(t, env, project.ID, "visible")
	newScopedTokens(t, env, project, root)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "worker-a", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(project.ID)+"/ready/actions/claim", map[string]any{"actor": "worker-a", "ttl_seconds": 300}, map[string]string{"Authorization": "Bearer worker-token", "Idempotency-Key": "key"})
	// The scoped-token middleware rejects a domain that became a spoke before dispatch.
	assertAPIError(t, resp.StatusCode, raw, 401, "unauthorized")
}

func TestClaimNextReadyEnrollmentRestrictsBlockerVisibility(t *testing.T) {
	hub, _, hp, _, target, token := createClaimForwardingPair(t, "claim,pull,push")
	other := mkProject(t, hub, "", "other-project")
	blocker := mkIssue(t, hub, other, "private blocker")
	_, err := hub.DB.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: blocker.ID, ToIssueID: target.ID, Type: "blocks", Author: "tester"})
	require.NoError(t, err)
	path := projectPath(hp.ID) + "/ready/actions/claim"
	body := map[string]any{"actor": "tester", "ttl_seconds": 300}
	resp, raw := envDoRaw(t, hub, http.MethodPost, path, body, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"issue":null,"events":[],"changed":false}`, string(raw))
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "key"})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), target.UID)
	require.NotContains(t, string(raw), blocker.UID)
}
