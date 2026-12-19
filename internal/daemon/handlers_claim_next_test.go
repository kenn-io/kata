package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	require.JSONEq(t, `{"issue":null,"events":[],"changed":false,"held":false}`, string(raw))

	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	mkIssue(t, env, pid, "outside filter")
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "excluded", Author: "tester", Labels: []string{"api", "queue", "paused"}, Priority: new(int64(0)),
	})
	require.NoError(t, err)
	// An empty result leaves the key unused, so retrying it selects again.
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"held":true`)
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
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var retry api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &retry))
	require.False(t, retry.Changed)
	require.True(t, retry.Held)
	require.Equal(t, issue.UID, retry.Issue.UID)
}

func TestClaimNextReadyValidation(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	for _, body := range []map[string]any{
		{"actor": "  ", "ttl_seconds": 300}, {"actor": "alice", "ttl_seconds": 59}, {"actor": "alice", "ttl_seconds": 86401},
	} {
		resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", body, nil)
		require.Equal(t, 400, resp.StatusCode, string(raw))
	}
}

func TestClaimNextReadyIdempotencyKeyLength(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	mkIssue(t, env, pid, "ready")
	path := projectPath(pid) + "/ready/actions/claim"
	body := map[string]any{"actor": "alice", "ttl_seconds": 300}
	key := strings.Repeat("k", 256)
	resp, raw := envDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Idempotency-Key": key + "x"})
	assertAPIError(t, resp.StatusCode, raw, 400, "validation")

	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"held":true`)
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
			body := map[string]any{"actor": "alice", "ttl_seconds": 300, field: []string{"blocked "}}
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
		require.Contains(t, string(raw), `"held":true`)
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
	rewrite, err := env.DB.RewriteAuthorIdentity(t.Context(), db.RewriteAuthorIdentityParams{ProjectID: pid, Actor: "operator", From: "tester", To: "editor"})
	require.NoError(t, err)
	require.True(t, rewrite.Changed)
	require.False(t, claim().Changed)
	for field, value := range map[string]any{"actor": "bob", "ttl_seconds": 301, "labels": []string{}, "exclude_labels": []string{"paused"}} {
		old := body[field]
		body[field] = value
		resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
		assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
		body[field] = old
	}
}

func TestClaimNextReadyLostClaim(t *testing.T) {
	for _, state := range []string{"reassigned", "released", "expired", "closed", "closed and reopened", "provider closed and reopened", "moved", "deleted", "released and reclaimed"} {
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
			require.Contains(t, string(raw), `"held":true`)
			var err error
			switch state {
			case "reassigned":
				_, _, _, err = env.DB.UpdateOwner(ctx, issue.ID, new("bob"), "alice")
			case "released", "released and reclaimed":
				_, _, _, err = env.DB.UpdateOwner(ctx, issue.ID, nil, "alice")
				if state == "released and reclaimed" {
					require.NoError(t, err)
					resp, raw = envDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Idempotency-Key": "another-run"})
					require.Equal(t, 200, resp.StatusCode, string(raw))
					require.Contains(t, string(raw), issue.UID)
				}
			case "expired":
				_, err = env.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
					IssueID: issue.ID, Actor: "alice", TTL: time.Minute, Now: time.Now().Add(-time.Hour),
				})
			case "closed", "closed and reopened":
				_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "alice", "", nil)
				if state == "closed and reopened" {
					require.NoError(t, err)
					_, _, _, err = env.DB.ReopenIssue(ctx, issue.ID, "alice")
				}
			case "provider closed and reopened":
				binding, err := env.DB.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
					ProjectID: pid, Provider: "github", SourceKey: "github:example-repository",
					RemoteID: "example-repository", DisplayName: "example-owner/example-repo", Config: []byte(`{}`), IntervalSeconds: 60,
				})
				require.NoError(t, err)
				mapping, err := env.DB.UpsertImportMapping(ctx, db.ImportMappingParams{
					ProjectID: pid, Source: binding.SourceKey, ObjectType: "issue", ExternalID: "issue-id:123", IssueID: &issue.ID,
				})
				require.NoError(t, err)
				at := time.Now().UTC()
				_, claimed, err := env.DB.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, at, at.Add(-time.Hour))
				require.NoError(t, err)
				require.True(t, claimed)
				for i, status := range []string{"closed", "open"} {
					changed, _, err := env.DB.ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
						Guard:     db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: at},
						MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Status: status,
						Observation: db.IssueStatusObservation{Raw: &status, Version: at.Add(time.Duration(i) * time.Minute)},
					})
					require.NoError(t, err)
					require.True(t, changed)
				}
				current, err := env.DB.IssueByID(ctx, issue.ID)
				require.NoError(t, err)
				require.Equal(t, "open", current.Status)
				require.Equal(t, new("alice"), current.Owner)
				require.Nil(t, current.AssignmentExpiresOn)
			case "deleted":
				_, _, _, err = env.DB.SoftDeleteIssue(ctx, issue.ID, "alice", "removed")
			case "moved":
				current, lookupErr := env.DB.IssueByID(ctx, issue.ID)
				require.NoError(t, lookupErr)
				_, err = env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
					IssueID: issue.ID, FromProjectID: pid, ToProjectID: mkProject(t, env, "", "other-project"),
					IfMatchRev: current.Revision, Actor: "alice",
				})
			}
			require.NoError(t, err)
			next := mkIssue(t, env, pid, "second")
			before, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			resp, raw = envDoRaw(t, env, http.MethodPost, path, body, headers)
			if state == "moved" || state == "deleted" {
				assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
				require.NotContains(t, string(raw), issue.UID)
			} else {
				require.Equal(t, 200, resp.StatusCode, string(raw))
				var out api.ClaimNextReadyIssueResponseBody
				require.NoError(t, json.Unmarshal(raw, &out))
				require.NotNil(t, out.Issue)
				require.Equal(t, issue.UID, out.Issue.UID)
				require.False(t, out.Changed)
				require.Empty(t, out.Events)
				require.Nil(t, out.Event)
				require.Contains(t, string(raw), `"held":false`)
			}
			after, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			if state == "deleted" {
				t.Run("hard purge preserves the key", func(t *testing.T) {
					_, err := env.DB.PurgeIssue(t.Context(), issue.ID, "alice", nil)
					require.NoError(t, err)
					resp, raw := envDoRaw(t, env, http.MethodPost, path, body, headers)
					assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
					current, err := env.DB.IssueByID(ctx, next.ID)
					require.NoError(t, err)
					require.Nil(t, current.Owner)
				})
			}
		})
	}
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
	body := map[string]any{"actor": "spoof", "ttl_seconds": 300}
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
	// With the only visible issue claimed, a keyless request must leave
	// the ready issue outside the token's subtree alone.
	resp, raw = envDoRaw(t, env, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(raw))
	resp, raw = envDoRaw(t, env, http.MethodGet, "/api/v1/events?after_id=0&limit=100", nil, headers)
	require.Equal(t, 200, resp.StatusCode)
	require.Contains(t, string(raw), "issue.assigned")
	require.NotContains(t, string(raw), db.NextClaimResolved)
	require.NotContains(t, string(raw), "idempotency_key")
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
	for _, caps := range []string{"claim", "pull", "claim,pull", "claim,push", "pull,push", "invalid"} {
		bad := "invalid"
		if caps != "invalid" {
			instance, err := uid.New()
			require.NoError(t, err)
			bad = createClaimEnrollment(t, hub, hp.ID, instance, caps).Token
		}
		resp, raw := envDoRaw(t, hub, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + bad, "Idempotency-Key": "same"})
		assertAPIError(t, resp.StatusCode, raw, 403, "auth_invalid")
	}
	untouched, lookupErr := hub.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, lookupErr)
	require.Nil(t, untouched.Owner)
	receipts, lookupErr := hub.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: hp.ID, Types: []string{db.NextClaimResolved}, Limit: 1})
	require.NoError(t, lookupErr)
	require.Empty(t, receipts)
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
	var err error
	// The pull position follows the latest renewal.
	var renewed db.ClaimResult
	now := time.Now()
	for i := range 2 {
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
	require.Equal(t, position, replay.Assignment.OriginalEventUID)
	require.Equal(t, renewed.Issue.Owner, replay.Assignment.Owner)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, replay.Assignment.AssignmentExpiresOn)
	_, err = hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "another", Force: true, Now: time.Now()})
	require.NoError(t, err)
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &replay))
	require.False(t, replay.Held)
	require.NotNil(t, replay.Assignment)
	require.Equal(t, position, replay.Assignment.EventUID)
	require.Equal(t, new("another"), replay.Assignment.Owner)
	path = projectPath(sp.ID) + "/ready/actions/claim"
	body["labels"] = []string{"x"}
	body["exclude_labels"] = []string{"paused"}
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

	resp, raw = envDoRaw(t, spoke, http.MethodPost, path, body, nil)
	assertAPIError(t, resp.StatusCode, raw, 409, "federated_read_only")
	current, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
}

type reclaimDuringNextReplay struct{ db.Storage }

func (s reclaimDuringNextReplay) ClaimNextReady(ctx context.Context, projectID int64, p db.ClaimNextReadyParams) (db.ClaimResult, error) {
	result, err := s.Storage.ClaimNextReady(ctx, projectID, p)
	if err == nil && result.Receipt != nil && result.AssignmentCurrent {
		// A replacement and its renewal occur after the replay snapshot.
		// The hub must not hand the spoke a pull position from that lease.
		at := *result.Issue.AssignmentExpiresOn
		for _, ttl := range []time.Duration{time.Hour, 2 * time.Hour} {
			if _, err := s.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: result.Issue.ID, Actor: p.Actor, TTL: ttl, Now: at}); err != nil {
				return db.ClaimResult{}, err
			}
		}
	}
	return result, err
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
	var first, replay api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &first))
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &replay))
	require.True(t, replay.Held)
	require.Equal(t, first.Assignment, replay.Assignment)
}

func TestClaimNextReadyConcurrent(t *testing.T) {
	// Requests by the same actor share a claim only with an explicit key.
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
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, projectPath(project.ID)+"/ready/actions/claim", strings.NewReader(`{"actor":"alice","ttl_seconds":300}`))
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
	require.ElementsMatch(t, []string{"issue", "events", "changed", "held"}, schema.Required)
	require.True(t, schema.Properties["issue"].Nullable)
	require.Contains(t, schema.Properties["issue"].Properties, "qualified_id")
	require.False(t, schema.Properties["events"].Nullable)
}

type failedNextClaimProjection struct{ db.Storage }

func (failedNextClaimProjection) IssueScopedMembers(context.Context, db.APITokenScope) ([]db.Issue, error) {
	return nil, errors.New("cannot project")
}

func TestClaimNextReadyScopedProjectionFailure(t *testing.T) {
	for _, key := range []string{"", "retry"} {
		t.Run("key="+key, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), func(cfg *daemon.ServerConfig) {
				cfg.DB = failedNextClaimProjection{cfg.DB}
			})
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			root := mkIssue(t, env, project.ID, "visible")
			newScopedTokens(t, env, project, root)
			headers := map[string]string{"Authorization": "Bearer worker-token"}
			if key != "" {
				headers["Idempotency-Key"] = key
			}
			resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(project.ID)+"/ready/actions/claim", map[string]any{"ttl_seconds": 300}, headers)
			failure := assertAPIError(t, resp.StatusCode, raw, 500, "internal")
			current, err := env.DB.IssueByID(t.Context(), root.ID)
			require.NoError(t, err)
			require.Equal(t, new("worker-a"), current.Owner)
			require.Contains(t, failure.Error.Hint, "kata show "+root.UID)
			require.Equal(t, root.UID, failure.Error.Data["issue_uid"])
		})
	}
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
		resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", map[string]any{"actor": "alice", "ttl_seconds": 300}, map[string]string{"Idempotency-Key": "retry"})
		failure := assertAPIError(t, resp.StatusCode, raw, 500, "internal")
		require.Contains(t, failure.Error.Hint, "kata show "+issue.UID)
		require.Equal(t, issue.UID, failure.Error.Data["issue_uid"])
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
	require.JSONEq(t, `{"issue":null,"events":[],"changed":false,"held":false}`, string(raw))
	resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "key"})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), target.UID)
	require.NotContains(t, string(raw), blocker.UID)
}

func TestClaimNextReceiptHiddenFromStream(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	mkIssue(t, env, pid, "first")
	result, err := env.DB.ClaimNextReady(t.Context(), pid, db.ClaimNextReadyParams{Actor: "worker", TTL: time.Hour, IdempotencyKey: "private-key", IdempotencyFingerprint: "request"})
	require.NoError(t, err)
	mkIssue(t, env, pid, "second")
	resp := openSSE(t, env, fmt.Sprintf("project_id=%d&after_id=%d", pid, result.Event.ID), nil)
	defer func() { _ = resp.Body.Close() }()
	frame, ok := newSSEFramer(resp.Body).Next(t, 2*time.Second)
	require.True(t, ok)
	require.Equal(t, "issue.created", frame.event)
}

func TestClaimNextReadyRequiresTTL(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", map[string]string{"actor": "worker"}, nil)
	assertAPIError(t, resp.StatusCode, raw, 400, "validation")
	require.Contains(t, string(raw), "ttl_seconds")
}

func TestClaimNextReadyHostActor(t *testing.T) {
	h := openTestDB(t)
	project, err := h.db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := h.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "work", Author: "tester"})
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: h.db, StartedAt: h.now, HostAccess: allowAllHostAccess{}})
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "agent-a"})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)
	response := postWithHeader(t, ts, projectPath(project.ID)+"/ready/actions/claim", nil, map[string]any{"actor": "agent-a", "ttl_seconds": 300})
	require.Equal(t, http.StatusOK, response.status, string(response.body))
	current, err := h.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, new("agent-a"), current.Owner)
}

func TestClaimNextEnrollmentKey(t *testing.T) {
	hub, _, hp, _, issue, token := createClaimForwardingPair(t, "claim,pull,push")
	mkIssue(t, hub, hp.ID, "another")
	path := projectPath(hp.ID) + "/ready/actions/claim"
	body := map[string]any{"actor": "spoof", "ttl_seconds": 300}
	headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "shared"}
	resp, raw := envDoRaw(t, hub, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	for _, actor := range []string{"tester", "other"} {
		instance, err := uid.New()
		require.NoError(t, err)
		grant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
			Token: instance + "-token", SpokeInstanceUID: instance, ProjectID: &hp.ID, Capabilities: "claim,pull,push", Actor: actor,
		})
		require.NoError(t, err)
		headers["Authorization"] = "Bearer " + grant.Token
		resp, raw = envDoRaw(t, hub, http.MethodPost, path, body, headers)
		assertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
		require.NotContains(t, string(raw), issue.UID)
	}
}

type nextTransportUnavailable struct{ db.Storage }

func (nextTransportUnavailable) AcquireFederationProjectSharedLock(context.Context, int64) (func(), error) {
	return nil, errors.New("coordination unavailable")
}

func TestClaimNextWithoutTransport(t *testing.T) {
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.DB = nextTransportUnavailable{cfg.DB} })
	pid := mkProject(t, env, "", "example-project")
	mkIssue(t, env, pid, "ready")
	resp, raw := envDoRaw(t, env, http.MethodPost, projectPath(pid)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"changed":true`)
}

func TestClaimNextReadyReceiptIsNotDigestActivity(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	mkIssue(t, env, pid, "work")
	now := time.Now()
	digest := func() digestBody {
		return fetchDigest(t, env, pid, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	}
	before := digest()
	_, err := env.DB.ClaimNextReady(t.Context(), pid, db.ClaimNextReadyParams{Actor: "worker", TTL: time.Hour, IdempotencyKey: "key", IdempotencyFingerprint: "request"})
	require.NoError(t, err)
	after := digest()
	require.Equal(t, before.EventCount+1, after.EventCount, "only the assignment counts")
	require.Equal(t, before.Totals.Other, after.Totals.Other)
}
