package federationapi_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestProviderStatusReadsOneSnapshotAndKeepsProjectIdentity(t *testing.T) {
	credentials := daemontest.NewReplicaCredentialStore()
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.FederationCredentials = credentials })
	original, err := env.DB.CreateProject(t.Context(), "original")
	require.NoError(t, err)
	pending, err := env.DB.CreateProject(t.Context(), "pending")
	require.NoError(t, err)
	_, _, _, err = env.DB.RenameProjectAndEvent(t.Context(), original.ID, "renamed", "Example User")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "original")
	require.NoError(t, err)
	credentials.Credentials[original.UID] = config.FederationCredential{
		ManagedByConfig: true, SpokeProjectName: "original", Token: "synthetic-token",
		Provider: &config.FederationProviderCredential{LocalProjectUID: original.UID, Status: "approval_required"},
	}
	// The credential was rekeyed before local attachment finished.
	credentials.Credentials[daemontest.ReplicaHubProjectUID] = config.FederationCredential{
		ManagedByConfig: true, SpokeProjectName: "pending",
		Provider: &config.FederationProviderCredential{LocalProjectUID: pending.UID, Status: "ready"},
	}
	_, _, _, err = env.DB.RenameProjectAndEvent(t.Context(), pending.ID, "renamed-pending", "Example User")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "pending")
	require.NoError(t, err)
	var body api.FederationStatusBody
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &body)
	require.Len(t, body.Statuses, 2)
	assert.ElementsMatch(t, []string{"renamed", "renamed-pending"}, []string{body.Statuses[0].ProjectName, body.Statuses[1].ProjectName})
	assert.Nil(t, body.Statuses[0].CredentialExpiresAt)
	assert.Nil(t, body.Statuses[1].CredentialExpiresAt)
	assert.Equal(t, 1, credentials.ListCalls)
	assert.Zero(t, credentials.ReadCalls, "provider status must not reread each project's secret file")
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: original.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example/tasks",
		HubProjectID: 7, HubProjectUID: original.UID, ReplayHorizonEventID: 1, Enabled: true,
	})
	require.NoError(t, err)
	credentials.ListCalls = 0
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &body)
	require.Len(t, body.Statuses, 2)
	assert.Equal(t, 1, credentials.ListCalls)
	assert.Zero(t, credentials.ReadCalls, "bound providers use the same snapshot as pending ones")
}

func TestProviderPendingCredentialBlocksClaimForwarding(t *testing.T) {
	credentials := daemontest.NewReplicaCredentialStore()
	var hubHits atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(hub.Close)
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.FederationCredentials = credentials })
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Claim target", Author: "Example User"})
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: 7, HubProjectUID: project.UID, ReplayHorizonEventID: 1,
		AllowInsecure: true, Enabled: true, PushEnabled: true, Actor: "Example User",
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		cred       config.FederationCredential
		wantStatus string
	}{
		{
			name: "ended confirmed",
			cred: config.FederationCredential{
				HubURL: hub.URL, HubProjectID: 7, Token: "ended-token", Actor: "Example User",
				AllowInsecure: true, Provider: &config.FederationProviderCredential{Status: "ready", EndedConfirmed: true},
			},
			wantStatus: "pending",
		},
		{
			name: "denied",
			cred: config.FederationCredential{
				HubURL: hub.URL, HubProjectID: 7, Token: "denied-token", Actor: "Example User",
				AllowInsecure: true, Provider: &config.FederationProviderCredential{Status: "denied"},
			},
			wantStatus: "denied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubHits.Store(0)
			credentials.Credentials[project.UID] = tc.cred
			var statusBody api.FederationStatusBody
			daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &statusBody)
			require.Len(t, statusBody.Statuses, 1)
			assert.Equal(t, tc.wantStatus, statusBody.Statuses[0].ProviderStatus)

			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", project.ID, issue.ShortID), map[string]any{"actor": "Example User", "ttl_seconds": 300}, nil)
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Contains(t, string(raw), `"federation_offline"`)
			assert.Zero(t, hubHits.Load(), "claim forwarding must not contact hub while provider credential is pending")
		})
	}

	// Verify the fake hub is reachable once the provider credential is ready.
	hubHits.Store(0)
	credentials.Credentials[project.UID] = config.FederationCredential{
		HubURL: hub.URL, HubProjectID: 7, Token: "ready-token", Actor: "Example User",
		AllowInsecure: true, Provider: &config.FederationProviderCredential{Status: "ready"},
	}
	_, _ = daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", project.ID, issue.ShortID), map[string]any{"actor": "Example User", "ttl_seconds": 300}, nil)
	assert.Equal(t, int32(1), hubHits.Load(), "ready credential must reach the fake hub")
}

func TestFederationStatusIncludesPerProjectReconciliation(t *testing.T) {
	attemptedAt := time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)
	credentials := daemontest.NewReplicaCredentialStore()
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationCredentials = credentials
		cfg.FederationConfigProjectStatus = func(spokeProject string) (api.FederationConfigReconciliationStatus, bool) {
			if spokeProject != "drafts" && spokeProject != "requested" {
				return api.FederationConfigReconciliationStatus{}, false
			}
			return api.FederationConfigReconciliationStatus{
				State:             "pending",
				LastErrorCategory: "provider_failed",
				LastAttemptAt:     &attemptedAt,
			}, true
		}
	})
	// A mapping Kata has not saved a credential for yet.
	_, err := env.DB.CreateProject(t.Context(), "drafts")
	require.NoError(t, err)
	// A mapping whose request is saved, which status already lists.
	requested, err := env.DB.CreateProject(t.Context(), "requested")
	require.NoError(t, err)
	credentials.Credentials[requested.UID] = config.FederationCredential{
		ManagedByConfig: true, SpokeProjectName: "requested", Token: "synthetic-token",
		Provider: &config.FederationProviderCredential{LocalProjectUID: requested.UID, Status: "pending"},
	}
	_, err = env.DB.CreateProject(t.Context(), "unrelated")
	require.NoError(t, err)

	var body api.FederationStatusBody
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &body)
	require.Len(t, body.Statuses, 2)
	for _, status := range body.Statuses {
		assert.Contains(t, []string{"drafts", "requested"}, status.ProjectName)
		require.NotNil(t, status.Reconciliation, status.ProjectName)
		assert.Equal(t, "pending", status.Reconciliation.State)
		assert.Equal(t, "provider_failed", status.Reconciliation.LastErrorCategory)
		require.NotNil(t, status.Reconciliation.LastAttemptAt)
		assert.True(t, attemptedAt.Equal(*status.Reconciliation.LastAttemptAt))
	}

	var single api.FederationStatusBody
	daemontest.EnvGetJSON(t, env, fmt.Sprintf("/api/v1/projects/%d/federation/status", requested.ID), &single)
	require.Len(t, single.Statuses, 1)
	assert.Equal(t, requested.ID, single.Statuses[0].ProjectID)
	assert.Equal(t, requested.UID, single.Statuses[0].ProjectUID)
	assert.Equal(t, "requested", single.Statuses[0].ProjectName)
	require.NotNil(t, single.Statuses[0].Reconciliation)
	assert.Equal(t, "pending", single.Statuses[0].Reconciliation.State)
	assert.Equal(t, "provider_failed", single.Statuses[0].Reconciliation.LastErrorCategory)
	require.NotNil(t, single.Statuses[0].Reconciliation.LastAttemptAt)
	assert.True(t, attemptedAt.Equal(*single.Statuses[0].Reconciliation.LastAttemptAt))
}

type recordingEnrollmentHostAccess struct {
	requests []httpd.HostAccessRequest
}

func (r *recordingEnrollmentHostAccess) Authorize(
	_ context.Context,
	request httpd.HostAccessRequest,
) (httpd.HostAccessDecision, error) {
	r.requests = append(r.requests, request)
	return httpd.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

func TestFederationEnableAndMetadata(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "baseline",
		Author:    "tester",
	})
	require.NoError(t, err)

	var enabled api.ProjectFederationBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/enable",
		map[string]any{"actor": "tester"}, &enabled)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, project.ID, enabled.ProjectID)
	assert.Equal(t, project.UID, enabled.ProjectUID)
	assert.Equal(t, project.Name, enabled.ProjectName)
	assert.Greater(t, enabled.ReplayHorizonEventID, int64(0))
	assert.GreaterOrEqual(t, enabled.BaselineThroughEventID, enabled.ReplayHorizonEventID)
	assertFederationEventCount(t, env.DB, "project.federation_enabled", 1)
	assertFederationEventCount(t, env.DB, "issue.snapshot", 1)

	var enabledAgain api.ProjectFederationBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/enable",
		map[string]any{"actor": "tester"}, &enabledAgain)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, enabled, enabledAgain)
	assertFederationEventCount(t, env.DB, "project.federation_enabled", 1)
	assertFederationEventCount(t, env.DB, "issue.snapshot", 1)

	var got api.ProjectFederationBody
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/federation", &got)
	assert.Equal(t, enabled, got)
}

func TestFederationEnableAllowsGitHubSyncedProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID:       project.ID,
		Provider:        "github",
		SourceKey:       "github:R_example_repo_1",
		RemoteID:        "R_example_repo_1",
		DisplayName:     "example-org/example-repo",
		Config:          daemontest.MustDaemonGitHubSyncConfig(t, "github.com", "example-org", "example-repo", 1001),
		IntervalSeconds: 300,
	})
	require.NoError(t, err)

	var enabled api.ProjectFederationBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/enable",
		map[string]any{"actor": "tester"}, &enabled)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, project.ID, enabled.ProjectID)
	assert.Equal(t, project.UID, enabled.ProjectUID)
	assertFederationEventCount(t, env.DB, "project.federation_enabled", 1)
}

func TestFederationEnableIdentityModeBootstrapTokenCannotWrite(t *testing.T) {
	for _, state := range []string{"absent", "disabled", "spoke"} {
		t.Run(state, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
			ctx := t.Context()
			project, err := env.DB.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			if state == "disabled" {
				binding, err := env.DB.EnableProjectFederation(ctx, project.ID, "member")
				require.NoError(t, err)
				binding.Enabled = false
				_, err = env.DB.UpsertFederationBinding(ctx, binding)
				require.NoError(t, err)
			}
			if state == "spoke" {
				hub, err := env.DB.CreateProject(ctx, "other-hub-project")
				require.NoError(t, err)
				_, err = env.DB.EnableProjectFederation(ctx, hub.ID, "member")
				require.NoError(t, err)
				_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: hub.ID, HubProjectUID: hub.UID, Enabled: true,
				})
				require.NoError(t, err)
			}
			before, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			bindingBefore, bindingErr := env.DB.FederationBindingByProject(ctx, project.ID)
			if state == "absent" {
				require.ErrorIs(t, bindingErr, db.ErrNotFound)
			} else {
				require.NoError(t, bindingErr)
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
				daemontest.ProjectPath(project.ID)+"/federation/enable",
				map[string]any{"actor": "spoofed"}, daemontest.Bearer("bootstrap-token"))
			if state == "absent" {
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "bootstrap_token_write_forbidden")
				assert.Contains(t, string(raw), "kata federation enable")
				assert.Contains(t, string(raw), "account token")
			} else {
				// An account-token enable cannot turn a disabled hub or a spoke
				// binding into an enabled hub, so do not suggest one.
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_not_enabled")
				assert.NotContains(t, string(raw), "kata federation enable")
			}
			after, err := env.DB.MaxEventID(ctx)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			bindingAfter, err := env.DB.FederationBindingByProject(ctx, project.ID)
			if state == "absent" {
				require.ErrorIs(t, err, db.ErrNotFound)
			} else {
				require.NoError(t, err)
				assert.Equal(t, bindingBefore, bindingAfter)
			}
			grants, err := env.DB.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			assert.Empty(t, grants)
		})
	}
}

func TestFederationEnableIdentityModeBootstrapPreservesProjectNotFound(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
			project, err := env.DB.CreateProject(t.Context(), "hub-project")
			require.NoError(t, err)
			if enabled {
				_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "member")
				require.NoError(t, err)
			}
			_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "member"})
			require.NoError(t, err)

			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/enable",
				map[string]any{"actor": "member"}, daemontest.Bearer("bootstrap-token"))
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusNotFound, "project_not_found")
		})
	}
}

func TestFederationEnableIdentityModeBootstrapReadsEnabledHub(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "member")
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/enable",
		map[string]any{"actor": "member"}, daemontest.Bearer("bootstrap-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var metadata api.ProjectFederationBody
	require.NoError(t, json.Unmarshal(raw, &metadata))
	assert.Equal(t, project.ID, metadata.ProjectID)
	assert.Equal(t, project.UID, metadata.ProjectUID)
	assert.Equal(t, project.Name, metadata.ProjectName)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestFederationEnableIdentityModeUsesDBTokenActor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/enable",
		map[string]any{"actor": "spoofed"},
		daemontest.Bearer("alice-token"))

	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	var actor string
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT actor
		  FROM events
		 WHERE project_id = ? AND type = 'project.federation_enabled'`,
		project.ID).Scan(&actor))
	assert.Equal(t, "alice", actor)
}

func TestFederationMetadataRecoversBaselineAfterPurgeReset(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "purged issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	purgeLog, err := env.DB.PurgeIssue(ctx, issue.ID, "tester", nil)
	require.NoError(t, err)
	require.NotNil(t, purgeLog.PurgeResetAfterEventID)

	var got api.ProjectFederationBody
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/federation", &got)

	assert.Greater(t, got.ReplayHorizonEventID, *purgeLog.PurgeResetAfterEventID)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, got.ReplayHorizonEventID, binding.ReplayHorizonEventID)
}

func TestFederationReplicaCreatesProjectAndBinding(t *testing.T) {
	env := testenv.New(t)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer sub.Unsub()

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "manual-agent",
		"token":                   "hub-token",
	}, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "federation replica project broadcast")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.created", msg.Event.Type)
	assert.Equal(t, out.Project.ID, msg.ProjectID)

	assert.Equal(t, "hub", out.Project.Name)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", out.Project.UID)
	assert.Equal(t, string(db.FederationRoleSpoke), out.Binding.Role)
	assert.Equal(t, int64(42), out.Binding.HubProjectID)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", out.Binding.HubProjectUID)
	assert.Equal(t, int64(9), out.Binding.ReplayHorizonEventID)
	assert.Equal(t, int64(8), out.Binding.PullCursorEventID)
	assert.Equal(t, "manual-agent", out.Binding.Actor)

	binding, err := env.DB.FederationBindingByProject(t.Context(), out.Project.ID)
	require.NoError(t, err)
	assert.Equal(t, "manual-agent", binding.Actor)

	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "hub-token", creds.Projects[out.Project.UID].Token)
	assert.Equal(t, "http://127.0.0.1:7373", creds.Projects[out.Project.UID].HubURL)
	assert.Equal(t, int64(42), creds.Projects[out.Project.UID].HubProjectID)
	assert.Equal(t, "manual-agent", creds.Projects[out.Project.UID].Actor)
	assert.False(t, creds.Projects[out.Project.UID].ManagedByConfig)
	assert.Empty(t, creds.Projects[out.Project.UID].HubCatalog)
	assert.Empty(t, creds.Projects[out.Project.UID].HubProjectName)
	assert.Empty(t, creds.Projects[out.Project.UID].RequestedActor)
}

// A later join turns push off only when the caller says so. A caller that
// leaves the field out, for example to replace the token, changes nothing.
func TestCreateFederationReplicaChangesPushOnlyWhenRequested(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke-project",
		"replay_horizon_event_id": 9,
		"actor":                   "sync-agent",
		"token":                   "first-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}
	join := func() api.CreateFederationReplicaResponseBody {
		t.Helper()
		var out api.CreateFederationReplicaResponseBody
		resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &out)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return out
	}
	first := join()
	require.True(t, first.Binding.PushEnabled)
	_, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: first.Project.ID, Title: "unsent", Author: "sync-agent"})
	require.NoError(t, err)

	delete(body, "push_enabled")
	body["token"] = "second-token"
	kept := join()
	assert.True(t, kept.Binding.PushEnabled)
	assert.False(t, kept.PushTurnedOff)

	// A token that can only pull is enough once push is off.
	body["push_enabled"] = false
	body["capabilities"] = "pull"
	stopped := join()
	assert.False(t, stopped.Binding.PushEnabled)
	assert.True(t, stopped.PushTurnedOff)
	assert.Equal(t, int64(1), stopped.UnsentChangeCount)

	repeated := join()
	assert.False(t, repeated.PushTurnedOff)
	assert.Equal(t, int64(1), repeated.UnsentChangeCount)
	var status api.FederationStatusBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &status)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, status.Statuses, 1)
	assert.Equal(t, int64(1), status.Statuses[0].PendingPushCount, "status shows the held change")
	assert.Empty(t, status.Statuses[0].ResetBlocker, "a hub reset keeps a single-project unsent issue")

	// A held move into the project would be deleted by reset, so status reports pending_push.
	body["push_enabled"] = true
	body["capabilities"] = "pull,push"
	_ = join()
	sourceProject, err := env.DB.CreateProject(t.Context(), "spoke-source")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: sourceProject.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 43, HubProjectUID: sourceProject.UID, ReplayHorizonEventID: 1,
		PushEnabled: true, Actor: "sync-agent", Enabled: true,
	})
	require.NoError(t, err)
	moved, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sourceProject.ID, Title: "moved in", Author: "sync-agent"})
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: moved.ID, FromProjectID: sourceProject.ID, ToProjectID: first.Project.ID,
		IfMatchRev: moved.Revision, Actor: "sync-agent",
	})
	require.NoError(t, err)
	body["push_enabled"] = false
	body["capabilities"] = "pull"
	_ = join()
	var blockedStatus api.FederationStatusBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &blockedStatus)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var spokeStatus *api.FederationProjectStatus
	for i := range blockedStatus.Statuses {
		if blockedStatus.Statuses[i].ProjectID == first.Project.ID {
			spokeStatus = &blockedStatus.Statuses[i]
		}
	}
	require.NotNil(t, spokeStatus)
	assert.Equal(t, "pending_push", spokeStatus.ResetBlocker, "a hub reset would delete the unsent moved issue")
}

// While push is off, a hub reset keeps an edit that the hub refused, so the
// quarantine must not look like a reset blocker.
func TestFederationStatusResetBlockerIgnoresKeptEdits(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "sent", Author: "sync-agent"})
	require.NoError(t, err)
	sent, err := env.DB.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	binding, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 1, PushCursorEventID: sent, PushEnabled: true, Actor: "sync-agent", Enabled: true,
	})
	require.NoError(t, err)
	_, refused, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "sync-agent", Body: "refused"})
	require.NoError(t, err)
	_, err = env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: refused.ID, LastEventID: refused.ID, EventUIDs: []string{refused.UID}, Error: "refused", CreatedAt: time.Now()})
	require.NoError(t, err)
	status := func() api.FederationProjectStatus {
		t.Helper()
		var body api.FederationStatusBody
		resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, body.Statuses, 1)
		return body.Statuses[0]
	}
	assert.Equal(t, "quarantine", status().ResetBlocker)
	binding.PushEnabled = false
	_, err = env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	stopped := status()
	assert.Empty(t, stopped.ResetBlocker)
	assert.Equal(t, int64(1), stopped.PendingPushCount)
	assert.Len(t, stopped.ActiveQuarantines, 1)
}

// config.toml turns push on again at the next restart, so a join cannot turn
// it off for a project that it maps, whatever name the request gives.
func TestCreateFederationReplicaKeepsConfiguredPushOn(t *testing.T) {
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationConfigManages = func(name string) bool { return name == "spoke-project" }
	})
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke-project",
		"replay_horizon_event_id": 9,
		"actor":                   "sync-agent",
		"token":                   "first-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}
	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body["push_enabled"] = false
	for _, name := range []string{"spoke-project", "another-name"} {
		body["project_name"] = name
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)
		assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
		assert.Contains(t, string(raw), "config.toml")
	}
	binding, err := env.DB.FederationBindingByProject(t.Context(), out.Project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled)
}

func TestCreateFederationReplicaRejectsInvalidCertificateBeforeBinding(t *testing.T) {
	env := testenv.New(t)
	for _, tc := range []struct{ url, certificate string }{
		{"https://kata.example.test", ""},
		{"https://kata.example.test", "-----BEGIN PRIVATE KEY-----\nYQ==\n-----END PRIVATE KEY-----"},
		{"http://127.0.0.1:8443", "invalid"},
	} {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
			"hub_url": tc.url, "certificate": tc.certificate, "hub_project_id": 42,
			"hub_project_uid": "01HZNQ7VFPK1XGD8R5MABCD4EX", "project_name": "hub-project",
			"replay_horizon_event_id": 9, "actor": "example-user", "token": "project-token",
		}, nil)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
		assert.NotContains(t, string(raw), "PRIVATE KEY")
		assert.NotContains(t, string(raw), "project-token")
	}
	_, err := env.DB.ProjectByName(t.Context(), "hub-project")
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestCreateFederationReplicaRoutePreservesHubURLPathPrefix(t *testing.T) {
	env := testenv.New(t)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "https://daemon.example/kata/hub/",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub-project",
		"replay_horizon_event_id": 9,
		"actor":                   "manual-agent",
		"token":                   "hub-token",
	}, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "https://daemon.example/kata/hub", out.Binding.HubURL)
}

func TestCreateFederationReplicaAcceptsCanonicalEquivalentHubEndpoint(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://LOCALHOST:80/api/v1",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub-project",
		"replay_horizon_event_id": 9,
		"actor":                   "sync-agent",
		"token":                   "first-token",
		"capabilities":            "pull",
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body["hub_url"] = "http://localhost/api/v1/"
	body["token"] = "replacement-token"

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)

	assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "replacement-token", creds.Projects["01HZNQ7VFPK1XGD8R5MABCD4EX"].Token)
}

func TestFederationRebindHandlerUsesNamedServerCatalog(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	ctx := t.Context()
	project, err := d.Db.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	_, err = d.Db.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "http://192.0.2.10:7777", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 10, PullCursorEventID: 11,
		PushEnabled: true, PushCursorEventID: 12,
		Actor: "sync-agent", AllowInsecure: true, Enabled: true,
	})
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, config.FederationCredential{
		HubURL: "http://192.0.2.10:7777", HubProjectID: 42,
		Token: "enrollment-secret", Capabilities: "pull,push",
		Actor: "sync-agent", AllowInsecure: true,
	})
	var fetchCalls int
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now, FederationCredentials: credentials,
		FederationCatalog: []config.CatalogDaemonConfig{{
			Name: "primary-hub", URL: "https://hub.example/reverse-proxy",
			Token: "catalog-admin-secret",
		}},
		FederationRebindFetchMetadata: func(_ context.Context, hubURL, token string, hubProjectID int64) (api.ProjectFederationBody, error) {
			fetchCalls++
			assert.Equal(t, "https://hub.example/reverse-proxy", hubURL)
			assert.Equal(t, "enrollment-secret", token)
			assert.Equal(t, int64(42), hubProjectID)
			return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
		},
	})

	resp, body := daemontest.DoReq(t, ts, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/rebind", project.ID),
		map[string]any{"hub_catalog": "primary-hub"}, nil)

	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, 1, fetchCalls)
	var output api.RebindFederationReplicaResponseBody
	require.NoError(t, json.Unmarshal(body, &output))
	assert.Equal(t, project.ID, output.Project.ID)
	assert.Equal(t, "http://192.0.2.10:7777", output.OldOrigin)
	assert.Equal(t, "https://hub.example", output.NewOrigin)
	assert.Equal(t, "rebound", output.State)
	var rawOutput struct {
		Project map[string]jsontext.Value `json:"project"`
	}
	require.NoError(t, json.Unmarshal(body, &rawOutput))
	assert.ElementsMatch(t, []string{"id", "uid", "name"}, daemontest.MapKeys(rawOutput.Project))
	assert.NotContains(t, string(body), "reverse-proxy")
	assert.NotContains(t, string(body), "enrollment-secret")
	assert.NotContains(t, string(body), "catalog-admin-secret")
}

func TestFederationRebindHandlerRejectsUnknownOrDuplicateCatalog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog []config.CatalogDaemonConfig
	}{
		{name: "unknown", catalog: []config.CatalogDaemonConfig{{Name: "another-hub", URL: "https://hub.example"}}},
		{name: "duplicate", catalog: []config.CatalogDaemonConfig{
			{Name: "primary-hub", URL: "https://one.example"},
			{Name: "primary-hub", URL: "https://two.example"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			project, err := d.Db.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			_, err = d.Db.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			fetchCalls := 0
			ts := daemontest.StartTestServer(t, httpd.Config{
				DB: d.Db, StartedAt: d.Now, FederationCatalog: tc.catalog,
				FederationRebindFetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
					fetchCalls++
					return api.ProjectFederationBody{}, nil
				},
			})

			resp, body := daemontest.DoReq(t, ts, http.MethodPost,
				fmt.Sprintf("/api/v1/federation/replicas/%d/actions/rebind", project.ID),
				map[string]any{"hub_catalog": "primary-hub"}, nil)

			daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
			assert.Zero(t, fetchCalls)
		})
	}
}

func TestFederationRebindHandlerRejectsHubBinding(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	ctx := t.Context()
	project, err := d.Db.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = d.Db.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now,
		FederationCatalog: []config.CatalogDaemonConfig{{Name: "primary-hub", URL: "https://hub.example"}},
	})

	resp, body := daemontest.DoReq(t, ts, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/rebind", project.ID),
		map[string]any{"hub_catalog": "primary-hub"}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusConflict, "not_a_spoke")
}

func TestCreateFederationReplicaRejectsCredentialConflictWithoutOverwrite(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://hub.example",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub-project",
		"replay_horizon_event_id": 9,
		"actor":                   "sync-agent",
		"token":                   "first-token",
		"capabilities":            "pull",
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	conflicting := config.FederationCredential{
		HubURL:       "https://different-hub.example",
		HubProjectID: 73,
		Token:        "keep-this-token",
		Capabilities: "pull",
		Actor:        "manual-agent",
	}
	require.NoError(t, config.WriteFederationCredential("01HZNQ7VFPK1XGD8R5MABCD4EX", conflicting))
	body["token"] = "must-not-overwrite"

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_credential_conflict")
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, conflicting, creds.Projects["01HZNQ7VFPK1XGD8R5MABCD4EX"])
}

func TestFederationReplicaRejectsIssueSyncedLocalProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID:       project.ID,
		Provider:        "github",
		SourceKey:       "github:R_example_repo_1",
		RemoteID:        "R_example_repo_1",
		DisplayName:     "example-org/example-repo",
		Config:          daemontest.MustDaemonGitHubSyncConfig(t, "github.com", "example-org", "example-repo", 1001),
		IntervalSeconds: 300,
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         project.UID,
		"project_name":            project.Name,
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
	}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_sync_federation_conflict")
	assert.Contains(t, string(raw), "run GitHub sync on the federation hub")
	assert.Contains(t, string(raw), "spoke")
}

func TestFederationReplicaRejectsExternalRootLocalProject(t *testing.T) {
	for _, test := range []struct {
		name          string
		adoptExisting bool
	}{
		{name: "binding"},
		{name: "adoption", adoptExisting: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			project, err := env.DB.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Externally rooted issue", Author: "tester",
			})
			require.NoError(t, err)
			issueID := issue.ID
			_, err = env.DB.UpsertImportMapping(ctx, db.ImportMappingParams{
				Source: "connector:notes", ExternalID: "root-one", ObjectType: "issue",
				ProjectID: project.ID, IssueID: &issueID,
			})
			require.NoError(t, err)
			_, _, err = env.DB.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
				ProjectID: project.ID, IssueID: issue.ID,
				ConnectorInstance: "notes", ExternalRootKey: "root-one",
				ExternalAccountKey: "opaque-account", Actor: "tester",
				ReceiveCommentsAfter: time.Now().UTC(),
			})
			require.NoError(t, err)

			body := map[string]any{
				"hub_url":                 "http://127.0.0.1:7373",
				"hub_project_id":          42,
				"hub_project_uid":         project.UID,
				"project_name":            project.Name,
				"replay_horizon_event_id": 9,
				"actor":                   "tester",
				"adopt_existing":          test.adoptExisting,
			}
			if test.adoptExisting {
				body["push_enabled"] = true
				body["capabilities"] = "pull,push"
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)

			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "external_root_federation_conflict")
			assert.Contains(t, string(raw), "external root")
			assert.Contains(t, string(raw), "read-only spoke")
		})
	}
}

func TestFederationReplicaSetupIsIdempotentAndUsesJSONTags(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
	}
	var first api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &first)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(raw), `"role":"spoke"`)
	assert.Contains(t, string(raw), `"hub_project_id":42`)
	assert.NotContains(t, string(raw), `"Role"`)
	assert.NotContains(t, string(raw), `"HubProjectID"`)

	projects, err := env.DB.ListProjects(t.Context())
	require.NoError(t, err)
	assert.Len(t, projects, 1)
	binding, err := env.DB.FederationBindingByProject(t.Context(), first.Project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(8), binding.PullCursorEventID)
}

func TestFederationReplicaSetupRejoinWithNewReplayHorizonPreservesExistingBinding(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
		"token":                   "first-token",
	}
	var first api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, env.DB.AdvanceFederationPullCursor(t.Context(), first.Project.ID, 11))

	body["replay_horizon_event_id"] = int64(12)
	body["token"] = "second-token"
	var second api.CreateFederationReplicaResponseBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &second)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int64(9), second.Binding.ReplayHorizonEventID)
	assert.Equal(t, int64(11), second.Binding.PullCursorEventID)
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "second-token", creds.Projects[first.Project.UID].Token)
}

func TestFederationReplicaSetupRejectsIncompatibleRetry(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "original-token",
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body["hub_project_id"] = int64(43)
	body["token"] = "wrong-token"

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, string(raw), `"code":"federation_binding_conflict"`)
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "original-token", creds.Projects["01HZNQ7VFPK1XGD8R5MABCD4EX"].Token)
	assert.Equal(t, int64(42), creds.Projects["01HZNQ7VFPK1XGD8R5MABCD4EX"].HubProjectID)
}

func TestFederationReplicaSetupPushEnabledWritesCredentialAndEnablesPush(t *testing.T) {
	env := testenv.New(t)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Binding.PushEnabled)

	binding, err := env.DB.FederationBindingByProject(t.Context(), out.Project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled)
	assert.Zero(t, binding.PushCursorEventID)

	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "push-token", creds.Projects[out.Project.UID].Token)
}

func TestFederationReplicaSetupRejectsPushEnabledWithoutPushCapability(t *testing.T) {
	env := testenv.New(t)

	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "pull-token",
		"capabilities":            "pull",
		"push_enabled":            true,
	}, nil)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestFederationReplicaSetupAdoptsExistingProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProjectWithUID(ctx, "spoke", "01HZNQ7VFPK1XGD8R5MABCD4EA")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local issue",
		Author:    "tester",
	})
	require.NoError(t, err)

	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}
	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Adopted)
	assert.Equal(t, int64(1), out.AdoptionSnapshotCount)
	assert.Equal(t, project.ID, out.Project.ID)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", out.Project.UID)
	assert.True(t, out.Binding.PushEnabled)
	assert.Equal(t, int64(42), out.Binding.HubProjectID)

	adopted, err := env.DB.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", adopted.UID)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", binding.HubProjectUID)

	var retry api.CreateFederationReplicaResponseBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &retry)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, retry.Adopted)

	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "push-token", creds.Projects[out.Project.UID].Token)
}

func TestFederationReplicaSetupMapsAtomicRekeyConflictTo409WithoutMutation(t *testing.T) {
	credentials := daemontest.NewReplicaCredentialStore()
	wakes := 0
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationCredentials = credentials
		cfg.FederationWake = func() { wakes++ }
	})
	ctx := t.Context()
	project, err := env.DB.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	source := config.FederationCredential{
		HubURL:       "http://hub.example",
		HubProjectID: 42,
		Token:        "source-token",
		Capabilities: "pull,push",
		Actor:        "sync-agent",
	}
	credentials.Put(project.UID, source)
	credentials.RekeyErr = config.ErrFederationCredentialConflict

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 source.HubURL,
		"hub_project_id":          source.HubProjectID,
		"hub_project_uid":         daemontest.ReplicaHubProjectUID,
		"project_name":            project.Name,
		"replay_horizon_event_id": 9,
		"actor":                   source.Actor,
		"token":                   source.Token,
		"capabilities":            source.Capabilities,
		"push_enabled":            true,
		"adopt_existing":          true,
	}, nil)

	daemontest.AssertAPIError(
		t, resp.StatusCode, raw,
		http.StatusConflict, "federation_credential_conflict",
	)
	unchanged, projectErr := env.DB.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaLocalProjectUID, unchanged.UID)
	_, bindingErr := env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	stored, found, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	require.True(t, found)
	assert.Equal(t, source, stored)
	assert.Zero(t, wakes)
}

func TestFederationReplicaSetupAdoptExistingBindsUnboundProjectWithHubUID(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProjectWithUID(ctx, "spoke", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "existing",
		Author:    "tester",
	})
	require.NoError(t, err)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Adopted)
	assert.Equal(t, int64(1), out.AdoptionSnapshotCount)
	assert.Equal(t, project.ID, out.Project.ID)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", out.Binding.HubProjectUID)
	assert.Equal(t, "wesm", out.Binding.Actor)
	assert.True(t, out.Binding.PushEnabled)
	events, err := env.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "issue.snapshot", events[0].Type)
	assert.Equal(t, "wesm", events[0].Actor)
}

func TestFederationReplicaSetupRejectsInvalidHubProjectUID(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "!!!!!!!!!!!!!!!!!!!!!!!!!!",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, nil)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "response: %s", raw)
	assert.Contains(t, string(raw), "hub_project_uid must be a valid UID")
}

func TestFederationReplicaSetupAdoptExistingRejectsArchivedProjectWithHubUID(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProjectWithUID(ctx, "spoke", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "tester"})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, nil)

	assert.Equal(t, http.StatusConflict, resp.StatusCode, "response: %s", raw)
	assert.Contains(t, string(raw), "federation_project_collision")
}

func TestFederationReplicaSetupAdoptExistingRejectsHubUIDBoundToDifferentProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	bound, err := env.DB.CreateProjectWithUID(ctx, "already-bound", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            bound.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EX",
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	spoke, err := env.DB.CreateProjectWithUID(ctx, "spoke", "01HZNQ7VFPK1XGD8R5MABCD4EA")
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, nil)

	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "federation_project_collision")
	assert.Contains(t, string(raw), "already-bound")
	assert.Contains(t, string(raw), "spoke")
	unchanged, err := env.DB.ProjectByID(ctx, spoke.ID)
	require.NoError(t, err)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EA", unchanged.UID)
	_, err = env.DB.FederationBindingByProject(ctx, spoke.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationReplicaSetupAdoptExistingRequiresPullAndPushCapabilities(t *testing.T) {
	tests := []struct {
		name         string
		capabilities string
	}{
		{name: "missing push", capabilities: "pull"},
		{name: "missing pull", capabilities: "push"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			_, err := env.DB.CreateProjectWithUID(ctx, "spoke", "01HZNQ7VFPK1XGD8R5MABCD4EA")
			require.NoError(t, err)

			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
				"hub_url":                 "http://127.0.0.1:7373",
				"hub_project_id":          42,
				"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
				"project_name":            "spoke",
				"replay_horizon_event_id": 9,
				"actor":                   "wesm",
				"token":                   "push-token",
				"capabilities":            tt.capabilities,
				"push_enabled":            true,
				"adopt_existing":          true,
			}, nil)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
			assert.Contains(t, string(raw), "federation_capability_mismatch")
		})
	}
}

func TestFederationReplicaSetupAdoptExistingRejectsMissingLocalProject(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "typo-spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, nil)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "federation_project_not_found")
	projects, err := env.DB.ListProjects(t.Context())
	require.NoError(t, err)
	assert.Empty(t, projects)
}

func TestFederationReplicaSetupRejectsCredentialDowngradeOnPushBinding(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}
	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body["token"] = "pull-token"
	body["capabilities"] = "pull"
	delete(body, "push_enabled") // push stays on, so the token must still allow it
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, nil)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "push-token", creds.Projects[out.Project.UID].Token)
	assert.Equal(t, "pull,push", creds.Projects[out.Project.UID].Capabilities)
}

func TestFederationReplicaSetupPushRetryPreservesHigherCursors(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}
	var first api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, env.DB.AdvanceFederationPullCursor(t.Context(), first.Project.ID, 99))
	require.NoError(t, env.DB.AdvanceFederationPushCursor(t.Context(), first.Project.ID, 0))
	res, err := env.DB.ExecContext(t.Context(), `
		INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at
		)
		VALUES(
			'01HZNQ7VFPK1XGD8R5MABCD4EW', ?, ?, ?,
			'project.metadata_updated', 'tester', '{}', 1, 0,
			'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
			'2026-05-23T12:00:00.000Z'
		)`,
		env.DB.InstanceUID(), first.Project.ID, first.Project.Name)
	require.NoError(t, err)
	pendingEventID, err := res.LastInsertId()
	require.NoError(t, err)
	require.Greater(t, pendingEventID, int64(0))

	var second api.CreateFederationReplicaResponseBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &second)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	assert.True(t, second.Binding.PushEnabled)
	assert.Equal(t, int64(99), second.Binding.PullCursorEventID)
	assert.Equal(t, int64(0), second.Binding.PushCursorEventID)
}

func TestFederationReplicaSetupPushDisabledRemainsReadOnly(t *testing.T) {
	env := testenv.New(t)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"push_enabled":            false,
	}, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, out.Binding.PushEnabled)

	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(out.Project.ID)+"/issues", map[string]any{
		"title": "local write",
		"actor": "tester",
	}, nil)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestFederationReplicaSetupCanRepairLegacyBlankActorBinding(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProjectWithUID(ctx, "hub", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EX",
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          false,
		Actor:                "",
		Enabled:              true,
	})
	require.NoError(t, err)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "wesm", out.Binding.Actor)
	assert.True(t, out.Binding.PushEnabled)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, "wesm", binding.Actor)
	assert.True(t, binding.PushEnabled)
}

func TestFederationReplicaSetupCanUpgradePhase1BindingToPush(t *testing.T) {
	env := testenv.New(t)
	body := map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "push-token",
	}
	var first api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, first.Binding.PushEnabled)
	res, err := env.DB.ExecContext(t.Context(), `
		INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at
		)
		VALUES(
			'01HZNQ7VFPK1XGD8R5MABCD4EZ', ?, ?, ?,
			'project.metadata_updated', 'tester', '{}', 1, 0,
			'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
			'2026-05-23T12:00:00.000Z'
		)`,
		env.DB.InstanceUID(), first.Project.ID, first.Project.Name)
	require.NoError(t, err)
	localEventID, err := res.LastInsertId()
	require.NoError(t, err)
	body["push_enabled"] = true
	body["capabilities"] = "pull,push"

	var upgraded api.CreateFederationReplicaResponseBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", body, &upgraded)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	assert.True(t, upgraded.Binding.PushEnabled)
	assert.Equal(t, localEventID, upgraded.Binding.PushCursorEventID)
}

// TestFederationReplicaSetupRebindsUnboundUIDHolder: an unbound local project
// already holding the hub project UID under the same name is rebound, not
// refused. This is the post-leave rejoin state and also the recovery path for
// a partially-failed join (project created, binding upsert never ran).
func TestFederationReplicaSetupRebindsUnboundUIDHolder(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	holder, err := env.DB.CreateProjectWithUID(ctx, "hub", "01HZNQ7VFPK1XGD8R5MABCD4EX")
	require.NoError(t, err)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "hub",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
	}, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, holder.ID, out.Project.ID, "must rebind the holder, not create a new project")
	binding, err := env.DB.FederationBindingByProject(ctx, holder.ID)
	require.NoError(t, err)
	assert.False(t, binding.PushEnabled, "pull-only join must not enable push")
	assert.Equal(t, int64(8), binding.PullCursorEventID)
}

func TestFederationReplicaSetupValidatesProjectName(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "bad\nname",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
	}, nil)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(raw), "validation")
}

func TestFederationReplicaSetupRejectsNameCollisionWithDifferentUID(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	_, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://127.0.0.1:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
	}, nil)

	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "federation_project_collision")
	assert.Contains(t, string(raw), "--adopt-existing --push")
}

func TestFederatedSpokeMutationReturnsReadOnlyError(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Enabled:              true,
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/issues", map[string]any{
		"title": "local write",
		"actor": "tester",
	}, nil)

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, string(raw), "federated_read_only")
}

func TestFederationAuthConfiguredBearerStillProtectsCRUDAndEnrollmentSetup(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects", nil, nil)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, string(raw), "auth_required")

	resp, _ = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects", nil, daemontest.Bearer("admin-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body := map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull,push",
		"token":              "setup-token",
		"actor":              "alice",
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", body, nil)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, string(raw), "auth_required")

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", body, daemontest.Bearer("admin-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "admin bearer should authorize enrollment setup: %s", raw)
}

func TestFederationStatusNoBindingsIsEmpty(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "local")
	require.NoError(t, err)

	var global federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &global)
	assert.Empty(t, global.Statuses)

	var scoped federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/federation/status", &scoped)
	assert.Empty(t, scoped.Statuses)
}

func TestFederationStatusHistoryStartsAt(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	project, err := hub.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	initial, err := hub.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	refreshed, ok, err := hub.DB.RefreshProjectFederationBaseline(ctx, project.ID, "tester")
	require.NoError(t, err)
	require.True(t, ok)
	events, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, AfterID: initial.ReplayHorizonEventID - 1, ThroughID: refreshed.ReplayHorizonEventID, Limit: 2})
	require.NoError(t, err)
	require.Len(t, events, 2)
	var status api.FederationStatusBody
	daemontest.EnvGetJSON(t, hub, "/api/v1/federation/status", &status)
	require.Len(t, status.Statuses, 1)
	require.Nil(t, status.Statuses[0].HistoryStartsAt)

	first := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	next := first.AddDate(0, 1, 0)
	for _, tc := range []struct {
		name                      string
		beforePull, reset, second bool
		want                      *time.Time
	}{
		{name: "held both baselines", second: true, want: &first},
		{name: "reset", reset: true, second: true, want: &next},
		{name: "before first pull", beforePull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			spoke, _ := newSpokeProject(t, env)
			insert := func(event db.RemoteEvent, at time.Time) {
				t.Helper()
				event.ProjectUID = spoke.UID
				event.CreatedAt = at
				hash, err := db.RemoteEventContentHash(event)
				require.NoError(t, err)
				event.ContentHash = hash
				_, err = env.DB.InsertRemoteEvents(ctx, spoke.ID, []db.RemoteEvent{event})
				require.NoError(t, err)
			}
			if !tc.beforePull {
				insert(db.RemoteEvent{
					EventUID: "01HZNQ7VFPK1XGD8R5MABCD4EC", OriginInstanceUID: events[0].OriginInstanceUID,
					ProjectName: spoke.Name, Type: "project.renamed", Actor: "tester",
					Payload: jsontext.Value(`{}`), HLCPhysicalMS: first.Add(-time.Hour).UnixMilli(),
				}, first.Add(-time.Hour))
				insert(db.RemoteEventFromStored(events[0]), first)
			}
			if tc.reset {
				require.NoError(t, env.DB.ResetFederatedProject(ctx, spoke.ID, 20, 19))
			}
			if tc.second {
				insert(db.RemoteEventFromStored(events[1]), next)
			}
			var got api.FederationStatusBody
			daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)
			require.Len(t, got.Statuses, 1)
			require.Equal(t, tc.want, got.Statuses[0].HistoryStartsAt)
		})
	}
}

func TestFederationStatusSpokeIncludesCursorsQueuesAndLastSync(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    12,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	issue, localEvent, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local push",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(ctx, `
		INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
		)
		VALUES(
			'01HZNQ7VFPK1XGD8R5MABCD4PY', ?, ?, ?,
			'project.removed', 'tester', '{}', 1, 0,
			'dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd'
		)`,
		env.DB.InstanceUID(), project.ID, project.Name)
	require.NoError(t, err)
	lastPull := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	lastPush := time.Date(2026, 5, 23, 12, 5, 0, 0, time.UTC)
	lastErrorAt := time.Date(2026, 5, 23, 12, 7, 0, 0, time.UTC)
	require.NoError(t, env.DB.RecordFederationSyncPullSuccess(ctx, project.ID, lastPull))
	require.NoError(t, env.DB.RecordFederationSyncPushSuccess(ctx, project.ID, lastPush))
	require.NoError(t, env.DB.RecordFederationSyncError(ctx, project.ID, errors.New("hub offline"), lastErrorAt))
	_, err = env.DB.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: daemontest.FederationTestSpokeUID,
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Purpose:   "edit",
		Now:       lastPull,
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, project.ID, status.ProjectID)
	assert.Equal(t, project.UID, status.ProjectUID)
	assert.Equal(t, "spoke", status.ProjectName)
	assert.Equal(t, "spoke", status.Role)
	assert.True(t, status.Enabled)
	assert.True(t, status.PushEnabled)
	assert.Equal(t, int64(12), status.PullCursorEventID)
	assert.Equal(t, int64(0), status.PushCursorEventID)
	assert.Equal(t, int64(1), status.PendingPushCount)
	assert.Equal(t, localEvent.ID, status.PendingPushHighWaterEventID)
	assert.Equal(t, int64(1), status.PendingClaimCount)
	assert.Equal(t, int64(0), status.EnrollmentCount)
	assert.Equal(t, int64(0), status.LiveClaimCount)
	assert.Equal(t, int64(0), status.UnresolvedViolationCount)
	assert.Equal(t, int64(0), status.RecentViolationCount)
	require.NotNil(t, status.LastPullSuccessAt)
	assert.True(t, lastPull.Equal(*status.LastPullSuccessAt))
	require.NotNil(t, status.LastPushSuccessAt)
	assert.True(t, lastPush.Equal(*status.LastPushSuccessAt))
	require.NotNil(t, status.LastSuccessfulSyncAt)
	assert.True(t, lastPush.Equal(*status.LastSuccessfulSyncAt))
	require.NotNil(t, status.LastErrorAt)
	assert.True(t, lastErrorAt.Equal(*status.LastErrorAt))
	require.NotNil(t, status.LastError)
	assert.Equal(t, "hub offline", *status.LastError)
	assert.LessOrEqual(t, localEvent.ID, status.PendingPushHighWaterEventID)
}

func TestFederationStatusReadableHubErrors(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	pull := &federation.HubStatusError{Path: "/pull", StatusCode: http.StatusConflict, Body: `{"status":409,"error":{"code":"federation_cursor_ahead","message":"cursor ahead"}}`}
	joined := errors.Join(errors.New("push unavailable"), pull)
	require.NoError(t, env.DB.RecordFederationSyncError(t.Context(), project.ID, joined, time.Now()))
	quarantine := &federation.HubStatusError{Path: "/pull", StatusCode: http.StatusBadRequest, Body: `{"status":400,"error":{"code":"relay_invalid","message":"recipient upgrade pending"}}`}
	_, err = env.DB.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPull, FirstEventID: 1, LastEventID: 1, EventUIDs: []string{"evt-1"}, Error: quarantine.Error(), CreatedAt: time.Now()})
	require.NoError(t, err)
	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)
	require.Len(t, got.Statuses, 1)
	require.NotNil(t, got.Statuses[0].LastError)
	assert.NotEqual(t, joined.Error(), *got.Statuses[0].LastError)
	require.Len(t, got.Statuses[0].ActiveQuarantines, 1)
	assert.NotEqual(t, quarantine.Error(), got.Statuses[0].ActiveQuarantines[0].Error)
}

// A reader decides what a failed sync needs from each hub error's code, so it
// never has to parse the display text in last_error.
func TestFederationStatusLastHubErrors(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	refused := &federation.HubStatusError{Path: "/pull", StatusCode: http.StatusForbidden, Body: `{"status":403,"error":{"code":"auth_invalid","message":"federation credential is not currently authorized"}}`}
	unsupported := &federation.HubStatusError{Path: "/push", StatusCode: http.StatusConflict, Body: `{"status":409,"error":{"code":"unsupported","message":"upgrade","hint":"Run kata upgrade","data":{"features":["cron"]}}}`}
	require.NoError(t, env.DB.RecordFederationSyncError(t.Context(), project.ID, errors.Join(errors.New("push unavailable"), refused, errors.New(`relay replied {"retry":true}`), unsupported), time.Now()))

	read := func(query string) json.RawMessage {
		var body struct {
			Statuses []struct {
				LastHubErrors json.RawMessage `json:"last_hub_errors"`
			} `json:"statuses"`
		}
		daemontest.EnvGetJSON(t, env, fmt.Sprintf("/api/v1/projects/%d/federation/status%s", project.ID, query), &body)
		require.Len(t, body.Statuses, 1)
		return body.Statuses[0].LastHubErrors
	}
	assert.JSONEq(t, `[
		{"code":"auth_invalid","message":"federation credential is not currently authorized"},
		{"code":"unsupported","message":"upgrade","hint":"Run kata upgrade","data":{"features":["cron"]}}
	]`, string(read("")))
	assert.Empty(t, read("?omit_errors=true"), "omit_errors removes hub error messages with the rest of the error text")
}

func TestFederationStatusSpokeIncludesBindingAndCredentialMetadata(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.internal:7777",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EX",
		ReplayHorizonEventID: 9,
		Actor:                "wesm",
		PushEnabled:          true,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:        "http://hub.internal:7777",
		HubProjectID:  42,
		Token:         "secret-enrollment-token",
		Capabilities:  "claim,pull,push",
		Actor:         "wesm",
		AllowInsecure: true,
	}))

	_, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/federation/status", nil, nil)
	assert.NotContains(t, string(raw), "secret-enrollment-token")
	assert.NotContains(t, string(raw), "token_hash")

	var got federationStatusBodyForTest
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, "wesm", status.BoundActor)
	assert.Equal(t, "http://hub.internal:7777", status.HubURL)
	assert.Equal(t, int64(42), status.HubProjectID)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", status.HubProjectUID)
	assert.Equal(t, "claim,pull,push", status.Capabilities)
	assert.True(t, status.AllowInsecure)
	assert.Equal(t, "present", status.CredentialStatus)
}

// The catalog name comes from the credential, so status shows it only to a
// daemon owner and only while that credential belongs to the bound hub.
func TestFederationStatusHubCatalog(t *testing.T) {
	for _, tc := range []struct {
		name         string
		actor        string
		credentialID int64
		want         string
	}{
		{name: "owner", actor: "admin", credentialID: 42, want: "example-hub"},
		{name: "project member", actor: "member", credentialID: 42},
		{name: "credential for another hub project", actor: "admin", credentialID: 43},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			f := daemontest.NewProjectAccessFixture(t, env.DB)
			_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
				ProjectID: f.Public.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 42, HubProjectUID: f.Public.UID, Actor: "sync-agent", Enabled: true,
			})
			require.NoError(t, err)
			require.NoError(t, config.WriteFederationCredential(f.Public.UID, config.FederationCredential{
				HubURL: "https://hub.example/", HubProjectID: tc.credentialID, Token: "spoke-token", HubCatalog: "example-hub",
			}))

			code, _, raw := f.Request(t, http.MethodGet, daemontest.ProjectPath(f.Public.ID)+"/federation/status", tc.actor, nil, nil)
			require.Equal(t, http.StatusOK, code, string(raw))
			var body api.FederationStatusBody
			require.NoError(t, json.Unmarshal(raw, &body))
			require.Len(t, body.Statuses, 1)
			assert.Equal(t, "https://hub.example", body.Statuses[0].HubURL)
			assert.Equal(t, tc.want, body.Statuses[0].HubCatalog)
		})
	}
}

func TestFederationStatusCredentialMissingDoesNotLookSecure(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.internal:7777",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EX",
		ReplayHorizonEventID: 9,
		Actor:                "wesm",
		Enabled:              true,
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, "missing", status.CredentialStatus)
	assert.False(t, status.AllowInsecure)
}

func TestFederationStatusCredentialUnreadableDoesNotExposeDefaults(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.internal:7777",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EX",
		ReplayHorizonEventID: 9,
		Actor:                "wesm",
		Enabled:              true,
	})
	require.NoError(t, err)
	path, err := config.FederationCredentialsPath()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("[projects."), 0o600))

	_, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/federation/status", nil, nil)
	assert.NotContains(t, string(raw), "secret")
	assert.NotContains(t, string(raw), "token")

	var got federationStatusBodyForTest
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, "unreadable", status.CredentialStatus)
	assert.False(t, status.AllowInsecure)
}

func TestFederationStatusIncludesActiveQuarantine(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    12,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	createdAt := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	q, err := env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7", "evt-8", "evt-9"},
		Error:        "hub rejected batch",
		CreatedAt:    createdAt,
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, int64(1), status.ActiveQuarantineCount)
	assert.Equal(t, "quarantine", status.ResetBlocker)
	require.Len(t, status.ActiveQuarantines, 1)
	assert.Equal(t, q.ID, status.ActiveQuarantines[0].ID)
	assert.Equal(t, "push", status.ActiveQuarantines[0].Direction)
	assert.Equal(t, int64(7), status.ActiveQuarantines[0].FirstEventID)
	assert.Equal(t, int64(9), status.ActiveQuarantines[0].LastEventID)
	assert.Equal(t, []string{"evt-7", "evt-8", "evt-9"}, status.ActiveQuarantines[0].EventUIDs)
	assert.Equal(t, "hub rejected batch", status.ActiveQuarantines[0].Error)
	assert.True(t, createdAt.Equal(status.ActiveQuarantines[0].CreatedAt))
}

func TestFederationQuarantineSkipRequiresConfirmAndAdvancesCursor(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, q := createPushQuarantineFixture(t, env)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/skip", project.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "intentional skip",
	}, nil)
	require.Equal(t, http.StatusPreconditionFailed, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "confirm_required")

	var out api.FederationQuarantineSummary
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "intentional skip",
	}, map[string]string{"X-Kata-Confirm": fmt.Sprintf("SKIP FEDERATION BATCH %d", q.ID)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, q.ID, out.ID)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, q.LastEventID, binding.PushCursorEventID)
}

func TestFederationQuarantineRetryRequiresConfirmAndLeavesCursor(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, q := createPushQuarantineFixture(t, env)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/retry", project.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "hub upgraded",
	}, nil)
	require.Equal(t, http.StatusPreconditionFailed, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "confirm_required")

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "hub upgraded",
	}, map[string]string{"X-Kata-Confirm": fmt.Sprintf("SKIP FEDERATION BATCH %d", q.ID)})
	require.Equal(t, http.StatusPreconditionFailed, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "confirm_mismatch")

	var out api.FederationQuarantineSummary
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "hub upgraded",
	}, map[string]string{"X-Kata-Confirm": fmt.Sprintf("RETRY FEDERATION BATCH %d", q.ID)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, q.ID, out.ID)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID)
	_, err = env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	var skipReason string
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT skip_reason
		  FROM federation_quarantine
		 WHERE id = ?`,
		q.ID).Scan(&skipReason))
	assert.Equal(t, "retry: hub upgraded", skipReason)
}

func TestFederationQuarantineRetryRejectsPullQuarantine(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    12,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	q, err := env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPull,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "hub replay failed",
		CreatedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/retry", project.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "try pull",
	}, map[string]string{"X-Kata-Confirm": fmt.Sprintf("RETRY FEDERATION BATCH %d", q.ID)})

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_quarantine_retry_unsupported")
	active, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPull)
	require.NoError(t, err)
	assert.Nil(t, active.SkippedAt)
}

func TestFederationQuarantineSkipIdentityModeBootstrapTokenCannotWrite(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, q := createPushQuarantineFixture(t, env)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/skip", project.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "spoofed",
		"reason": "intentional skip",
	}, map[string]string{
		"Authorization":  "Bearer bootstrap-token",
		"X-Kata-Confirm": fmt.Sprintf("SKIP FEDERATION BATCH %d", q.ID),
	})

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "bootstrap_token_write_forbidden")
	active, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	assert.Nil(t, active.SkippedAt)
}

func TestFederationQuarantineSkipIdentityModeUsesDBTokenActor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, q := createPushQuarantineFixture(t, env)
	_, _, err := env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/skip", project.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "spoofed",
		"reason": "intentional skip",
	}, map[string]string{
		"Authorization":  "Bearer alice-token",
		"X-Kata-Confirm": fmt.Sprintf("SKIP FEDERATION BATCH %d", q.ID),
	})

	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	var skippedBy string
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT skipped_by
		  FROM federation_quarantine
		 WHERE id = ?`,
		q.ID).Scan(&skippedBy))
	assert.Equal(t, "alice", skippedBy)
}

func TestFederationQuarantineSkipRejectsWrongProjectWithoutMutation(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(ctx, "other")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    12,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	q, err := env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "hub rejected batch",
		CreatedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/quarantine/%d/skip", other.ID, q.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"actor":  "operator",
		"reason": "intentional skip",
	}, map[string]string{"X-Kata-Confirm": fmt.Sprintf("SKIP FEDERATION BATCH %d", q.ID)})

	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	active, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	assert.Nil(t, active.SkippedAt)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID)
}

func TestFederationStatusHubIncludesEnrollmentsClaimsAndViolations(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claimed hub issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "project-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull,push,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: daemontest.FederationTestSpokeUID,
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Purpose:   "edit",
		Now:       time.Date(2026, 5, 23, 13, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, project.ID, status.ProjectID)
	assert.Equal(t, "hub", status.Role)
	assert.True(t, status.Enabled)
	assert.False(t, status.PushEnabled)
	assert.Equal(t, int64(1), status.EnrollmentCount)
	assert.Equal(t, int64(1), status.LiveClaimCount)
	assert.Equal(t, int64(0), status.PendingPushCount)
	assert.Equal(t, int64(0), status.PendingClaimCount)
	assert.Equal(t, int64(0), status.UnresolvedViolationCount)
	assert.Equal(t, int64(0), status.RecentViolationCount)
}

func TestFederationStatusGlobalSkipsArchivedFederatedProjects(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	active := daemontest.CreateFederatedHubProject(t, env, "active-hub")
	archived := daemontest.CreateFederatedHubProject(t, env, "archived-hub")
	_, _, err := env.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archived.ID,
		Actor:     "tester",
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, "/api/v1/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	assert.Equal(t, active.ID, got.Statuses[0].ProjectID)
	assert.Equal(t, "active-hub", got.Statuses[0].ProjectName)
}

func TestFederationStatusDoesNotCountExpiredTimedClaimAsLive(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "expired timed claim",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: daemontest.FederationTestSpokeUID,
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Hour,
		Purpose:   "edit",
		Now:       time.Now().UTC().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	var got federationStatusBodyForTest
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/federation/status", &got)

	require.Len(t, got.Statuses, 1)
	assert.Equal(t, int64(0), got.Statuses[0].LiveClaimCount)
}

func TestFederationStatusUsesAdminBearerNotEnrollmentBearer(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	enrollment, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "enrollment-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/federation/status", nil, nil)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "missing bearer response: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/federation/status", nil, daemontest.Bearer(enrollment.Token))
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "enrollment bearer response: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/federation/status", nil, daemontest.Bearer("admin-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "admin bearer response: %s", raw)
}

func TestFederationEnrollmentExplicitTokenCreatesRowAndHidesHash(t *testing.T) {
	for _, identityMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("identity=%t", identityMode), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("owner-fixture"), func(cfg *httpd.Config) { cfg.Auth.RequireTokenIdentity = identityMode })
			var requestedProjectID *int64
			var account db.APIToken
			if identityMode {
				project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
				requestedProjectID = &project.ID
				var err error
				account, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "account-fixture", Actor: "alice", AdminActor: "bootstrap"})
				require.NoError(t, err)
			}

			request := map[string]any{
				"spoke_instance_uid":              daemontest.FederationTestSpokeUID,
				"project_id":                      requestedProjectID,
				"capabilities":                    "push,pull",
				"token":                           "explicit-enrollment-token",
				"actor":                           "alice",
				"allow_adoption_snapshot_authors": false,
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, daemontest.Bearer("owner-fixture"))
			require.Equal(t, http.StatusOK, resp.StatusCode, "create enrollment response: %s", raw)
			assert.NotContains(t, string(raw), "token_hash")

			var out api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(raw, &out))
			assert.Positive(t, out.ID)
			assert.Equal(t, daemontest.FederationTestSpokeUID, out.SpokeInstanceUID)
			assert.Equal(t, requestedProjectID, out.ProjectID)
			assert.Equal(t, "pull,push", out.Capabilities)
			assert.Equal(t, "alice", out.Actor)
			assert.Equal(t, "explicit-enrollment-token", out.Token)

			var (
				tokenHash    string
				projectID    sql.NullInt64
				capabilities string
				actor        string
				allowMarker  int
			)
			require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT token_hash, project_id, capabilities, bound_actor, allow_adoption_snapshot_authors
		  FROM federation_enrollments
		 WHERE id = ?`, out.ID).Scan(&tokenHash, &projectID, &capabilities, &actor, &allowMarker))
			assert.Equal(t, db.FederationTokenHash("explicit-enrollment-token"), tokenHash)
			assert.Equal(t, identityMode, projectID.Valid)
			if out.ProjectID != nil {
				assert.Equal(t, *out.ProjectID, projectID.Int64)
			}
			assert.Equal(t, "pull,push", capabilities)
			assert.Equal(t, "alice", actor)
			assert.Equal(t, 0, allowMarker)

			if identityMode {
				_, _, err := env.DB.RevokeAPIToken(t.Context(), account.ID, "bootstrap")
				require.NoError(t, err)
			}

			request["capabilities"] = "pull,push"
			replayResp, replayRaw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, daemontest.Bearer("owner-fixture"))
			require.Equal(t, http.StatusOK, replayResp.StatusCode, "replay enrollment response: %s", replayRaw)
			var replayed api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(replayRaw, &replayed))
			assert.Equal(t, out, replayed)

			if identityMode {
				grant, err := env.DB.AuthorizeFederationToken(t.Context(), replayed.Token, *requestedProjectID, "pull")
				require.NoError(t, err)
				assert.Equal(t, out.ID, grant.ID)
			}

			var count int
			require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		  FROM federation_enrollments
		 WHERE token_hash = ?`, db.FederationTokenHash("explicit-enrollment-token")).Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestRotateFederationEnrollment(t *testing.T) {
	previousAuthToken, hadAuthToken := os.LookupEnv("KATA_AUTH_TOKEN")
	require.NoError(t, os.Unsetenv("KATA_AUTH_TOKEN"))
	t.Cleanup(func() {
		if hadAuthToken {
			require.NoError(t, os.Setenv("KATA_AUTH_TOKEN", previousAuthToken))
			return
		}
		require.NoError(t, os.Unsetenv("KATA_AUTH_TOKEN"))
	})
	assertRotationRejectedWithoutMutation := func(
		t *testing.T,
		store *sqlitestore.Store,
		oldEnrollmentID int64,
		replacementToken string,
	) {
		t.Helper()
		var oldRevokedAt sql.NullString
		require.NoError(t, store.QueryRowContext(t.Context(),
			`SELECT revoked_at FROM federation_enrollments WHERE id = ?`, oldEnrollmentID,
		).Scan(&oldRevokedAt))
		assert.False(t, oldRevokedAt.Valid)

		var replacementCount int
		require.NoError(t, store.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash = ?`,
			db.FederationTokenHash(replacementToken),
		).Scan(&replacementCount))
		assert.Zero(t, replacementCount)
	}

	t.Run("admin bearer rotates and exact replay is secret safe", func(t *testing.T) {
		for _, identityMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("identity=%t", identityMode), func(t *testing.T) {
				env := testenv.New(t, testenv.WithAuthToken("rotation-admin-token"), func(cfg *httpd.Config) { cfg.Auth.RequireTokenIdentity = identityMode })
				ctx := t.Context()
				project, err := env.DB.CreateProject(ctx, "rotation-admin-project")
				require.NoError(t, err)
				var account db.APIToken
				if identityMode {
					_, err = env.DB.EnableProjectFederation(ctx, project.ID, "alice")
					require.NoError(t, err)
					account, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "rotation-account-fixture", Actor: "alice", AdminActor: "bootstrap"})
					require.NoError(t, err)
					_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "rotation-other-account-fixture", Actor: "bob", AdminActor: "bootstrap"})
					require.NoError(t, err)
				}

				old, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
					Token: "rotation-http-old-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
					ProjectID: &project.ID, Capabilities: "pull", Actor: "alice",
				})
				require.NoError(t, err)
				request := map[string]any{ //nolint:gosec // test-only bearer token
					"spoke_instance_uid": daemontest.FederationTestSpokeUID,
					"project_id":         project.ID,
					"capabilities":       "push,pull",
					"token":              "rotation-http-replacement-token",
					"actor":              "alice",
				}

				resp, raw := daemontest.EnvDoRaw(
					t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate", request, nil,
				)
				daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusUnauthorized, "auth_required")

				resp, raw = daemontest.EnvDoRaw(
					t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
					request, daemontest.Bearer("rotation-admin-token"),
				)
				require.Equal(t, http.StatusOK, resp.StatusCode, "rotation response: %s", raw)
				assert.NotContains(t, string(raw), "token_hash")
				var rotated api.FederationEnrollmentOut
				require.NoError(t, json.Unmarshal(raw, &rotated))
				assert.Positive(t, rotated.ID)
				assert.Equal(t, "alice", rotated.Actor)
				assert.Equal(t, "rotation-http-replacement-token", rotated.Token)

				var oldRevokedAt sql.NullString
				require.NoError(t, env.DB.QueryRowContext(t.Context(),
					`SELECT revoked_at FROM federation_enrollments WHERE id = ?`, old.Enrollment.ID,
				).Scan(&oldRevokedAt))
				assert.True(t, oldRevokedAt.Valid)

				if identityMode {
					_, _, err = env.DB.RevokeAPIToken(ctx, account.ID, "bootstrap")
					require.NoError(t, err)
				}

				replayResp, replayRaw := daemontest.EnvDoRaw(
					t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
					request, daemontest.Bearer("rotation-admin-token"),
				)
				require.Equal(t, http.StatusOK, replayResp.StatusCode, "rotation replay response: %s", replayRaw)
				assert.NotContains(t, string(replayRaw), "token_hash")
				var replayed api.FederationEnrollmentOut
				require.NoError(t, json.Unmarshal(replayRaw, &replayed))
				assert.Equal(t, rotated, replayed)
				if identityMode {
					grant, err := env.DB.AuthorizeFederationToken(ctx, replayed.Token, project.ID, "pull")
					require.NoError(t, err)
					assert.Equal(t, rotated.ID, grant.ID)
				}

				activeBeforeConflict, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
					Token: "rotation-http-conflict-survivor", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
					ProjectID: &project.ID, Capabilities: "pull", Actor: "alice",
				})
				require.NoError(t, err)
				request["actor"] = "bob"
				conflictResp, conflictRaw := daemontest.EnvDoRaw(
					t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
					request, daemontest.Bearer("rotation-admin-token"),
				)
				daemontest.AssertAPIError(
					t, conflictResp.StatusCode, conflictRaw,
					http.StatusConflict, "federation_enrollment_token_conflict",
				)
				assert.NotContains(t, string(conflictRaw), "token_hash")
				assert.NotContains(t, string(conflictRaw), "rotation-http-replacement-token")

				var survivorRevokedAt sql.NullString
				require.NoError(t, env.DB.QueryRowContext(t.Context(),
					`SELECT revoked_at FROM federation_enrollments WHERE id = ?`,
					activeBeforeConflict.Enrollment.ID,
				).Scan(&survivorRevokedAt))
				assert.False(t, survivorRevokedAt.Valid)
			})
		}
	})

	t.Run("account token cannot rotate a legacy grant", func(t *testing.T) {
		env := testenv.New(
			t,
			testenv.WithAuthToken("rotation-bootstrap-token"),
			testenv.WithRequireTokenIdentity(),
		)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "rotation-identity-project")
		require.NoError(t, err)
		_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: "rotation-alice-token",
			Actor:          "alice",
			AdminActor:     db.BootstrapActor,
		})
		require.NoError(t, err)
		old, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token: "rotation-identity-old-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
			ProjectID: &project.ID, Capabilities: "pull", Actor: "alice",
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(
			t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
			map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID,
				"project_id":         project.ID,
				"capabilities":       "pull",
				"token":              "rotation-identity-replacement-token",
				"actor":              "mallory",
			},
			daemontest.Bearer("rotation-alice-token"),
		)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "federation_enrollment_requires_relay")
		var revokedAt sql.NullString
		require.NoError(t, env.DB.QueryRowContext(t.Context(),
			`SELECT revoked_at FROM federation_enrollments WHERE id = ?`, old.Enrollment.ID,
		).Scan(&revokedAt))
		assert.False(t, revokedAt.Valid, "a rejected rotation must preserve the existing legacy grant")
		var replacementCount int
		require.NoError(t, env.DB.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash = ?`,
			db.FederationTokenHash("rotation-identity-replacement-token"),
		).Scan(&replacementCount))
		assert.Zero(t, replacementCount, "a rejected account-token rotation must not create a legacy grant")
	})

	t.Run("static bearer rejects reserved body actor", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("rotation-admin-token"))
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "rotation-reserved-actor-project")
		require.NoError(t, err)
		old, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
			Token: "rotation-reserved-actor-old-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
			ProjectID: &project.ID, Capabilities: "pull", Actor: "alice",
		})
		require.NoError(t, err)
		replacementToken := "rotation-reserved-actor-replacement-token"

		resp, raw := daemontest.EnvDoRaw(
			t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
			map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID,
				"project_id":         project.ID,
				"capabilities":       "pull",
				"token":              replacementToken,
				"actor":              db.BootstrapActor,
			},
			daemontest.Bearer("rotation-admin-token"),
		)

		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
		assertRotationRejectedWithoutMutation(t, env.DB, old.Enrollment.ID, replacementToken)
	})

	t.Run("missing trusted proxy actor cannot rotate with a body actor", func(t *testing.T) {
		server, store, _ := daemontest.StartBearerProxyTestServer(
			t,
			"X-Kata-Actor",
			daemontest.BearerProxyOpts{Token: "rotation-proxy-guard-token"},
		)
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "rotation-proxy-guard-project")
		require.NoError(t, err)
		old, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
			Token: "rotation-proxy-guard-old-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
			ProjectID: &project.ID, Capabilities: "pull", Actor: "alice",
		})
		require.NoError(t, err)
		replacementToken := "rotation-proxy-guard-replacement-token"

		resp, raw := daemontest.DoReq(
			t, server, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
			map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID,
				"project_id":         project.ID,
				"capabilities":       "pull",
				"token":              replacementToken,
				"actor":              "alice",
			},
			daemontest.Bearer("rotation-proxy-guard-token"),
		)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "actor_header_required")
		assertRotationRejectedWithoutMutation(t, store, old.Enrollment.ID, replacementToken)
	})

	t.Run("mounted host authorization matches create project scope", func(t *testing.T) {
		ctx := t.Context()
		store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(ctx, "rotation-mounted-project")
		require.NoError(t, err)

		access := &recordingEnrollmentHostAccess{}
		server := testenv.NewServer(httpd.Config{DB: store, HostAccess: access})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		mountedHandler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			principalCtx := httpd.WithPrincipal(request.Context(), httpd.Principal{
				Kind: httpd.PrincipalHost, Subject: "mounted-subject", Actor: "mounted-actor",
			})
			server.Handler().ServeHTTP(w, request.WithContext(principalCtx))
		})
		httpServer := httptest.NewServer(mountedHandler)
		t.Cleanup(httpServer.Close)
		env := &testenv.Env{URL: httpServer.URL, HTTP: httpServer.Client(), DB: store}

		createResp, createRaw := daemontest.EnvDoRaw(
			t, env, http.MethodPost, "/api/v1/federation/enrollments",
			map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID,
				"project_id":         project.ID,
				"capabilities":       "pull",
				"token":              "rotation-mounted-old-token",
				"actor":              "ignored-create-actor",
			},
			nil,
		)
		require.Equal(t, http.StatusOK, createResp.StatusCode, "mounted create response: %s", createRaw)

		rotateResp, rotateRaw := daemontest.EnvDoRaw(
			t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate",
			map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID,
				"project_id":         project.ID,
				"capabilities":       "pull",
				"token":              "rotation-mounted-replacement-token",
				"actor":              "ignored-rotate-actor",
			},
			nil,
		)
		require.Equal(t, http.StatusOK, rotateResp.StatusCode, "mounted rotate response: %s", rotateRaw)
		assert.NotContains(t, string(rotateRaw), "token_hash")
		var rotated struct {
			Actor string `json:"actor"`
		}
		require.NoError(t, json.Unmarshal(rotateRaw, &rotated))
		assert.Equal(t, "mounted-actor", rotated.Actor)

		require.Len(t, access.requests, 2)
		createAccess := access.requests[0]
		rotateAccess := access.requests[1]
		assert.Equal(t, "createFederationEnrollment", createAccess.Operation.ID)
		assert.Equal(t, "rotateFederationEnrollment", rotateAccess.Operation.ID)
		assert.Equal(t, []int64{project.ID}, createAccess.Operation.ProjectIDs)
		assert.Equal(t, createAccess.Operation.ProjectIDs, rotateAccess.Operation.ProjectIDs)
		assert.False(t, createAccess.Operation.AllProjects)
		assert.Equal(t, createAccess.Operation.AllProjects, rotateAccess.Operation.AllProjects)
		assert.Equal(t, createAccess.Operation.Policy, rotateAccess.Operation.Policy)
	})
}

func TestTrustedProxyMembersCannotManageLegacyFederationEnrollments(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		server, store, _ := daemontest.StartBearerProxyTestServer(
			t,
			"X-Kata-Actor",
			daemontest.BearerProxyOpts{Token: "federation-enrollment-proxy-token"}, //nolint:gosec // Test-only proxy credential.
		)
		project, err := store.CreateProject(t.Context(), "proxy-enrollment-project")
		require.NoError(t, err)
		headers := daemontest.Bearer("federation-enrollment-proxy-token")
		headers["X-Kata-Actor"] = "project-member"
		response, raw := daemontest.DoReq(t, server, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{ //nolint:gosec // Fixed test-only enrollment token.
			"spoke_instance_uid": daemontest.FederationTestSpokeUID,
			"project_id":         project.ID,
			"capabilities":       "pull",
			"token":              "proxy-member-created-grant",
			"actor":              "project-member",
		}, headers)
		daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusNotFound, "not_found")
		var count int
		require.NoError(t, store.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash=?`,
			db.FederationTokenHash("proxy-member-created-grant"),
		).Scan(&count))
		assert.Zero(t, count)
	})

	t.Run("rotate", func(t *testing.T) {
		server, store, _ := daemontest.StartBearerProxyTestServer(
			t,
			"X-Kata-Actor",
			daemontest.BearerProxyOpts{Token: "federation-enrollment-rotate-proxy-token"}, //nolint:gosec // Test-only proxy credential.
		)
		project, err := store.CreateProject(t.Context(), "proxy-rotate-project")
		require.NoError(t, err)
		old, err := store.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
			Token: "proxy-member-old-grant", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
			ProjectID: &project.ID, Capabilities: "pull", Actor: "project-member",
		})
		require.NoError(t, err)
		headers := daemontest.Bearer("federation-enrollment-rotate-proxy-token")
		headers["X-Kata-Actor"] = "project-member"
		response, raw := daemontest.DoReq(t, server, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate", map[string]any{
			"spoke_instance_uid": daemontest.FederationTestSpokeUID,
			"project_id":         project.ID,
			"capabilities":       "pull",
			"token":              "proxy-member-replacement-grant",
			"actor":              "project-member",
		}, headers)
		daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusNotFound, "not_found")
		var revokedAt sql.NullString
		require.NoError(t, store.QueryRowContext(t.Context(),
			`SELECT revoked_at FROM federation_enrollments WHERE id=?`, old.Enrollment.ID,
		).Scan(&revokedAt))
		assert.False(t, revokedAt.Valid)
		var count int
		require.NoError(t, store.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash=?`,
			db.FederationTokenHash("proxy-member-replacement-grant"),
		).Scan(&count))
		assert.Zero(t, count)
	})
}

func TestFederationEnrollmentExplicitTokenMismatchReturnsConflict(t *testing.T) {
	env := testenv.New(t)
	request := map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull",
		"token":              "mismatch-enrollment-token",
		"actor":              "alice",
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "create enrollment response: %s", raw)

	request["actor"] = "bob"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_enrollment_token_conflict")
	assert.NotContains(t, string(raw), "mismatch-enrollment-token")
}

func TestFederationEnrollmentRevokedExplicitTokenReturnsConflict(t *testing.T) {
	env := testenv.New(t)
	request := map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull",
		"token":              "revoked-enrollment-token",
		"actor":              "alice",
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "create enrollment response: %s", raw)
	var created struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	require.NoError(t, env.DB.RevokeFederationEnrollment(t.Context(), created.ID))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_enrollment_token_conflict")
	assert.NotContains(t, string(raw), "revoked-enrollment-token")
}

func TestFederationEnrollmentRejectsWildcardAdoptionSnapshotAuthorMarker(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid":              daemontest.FederationTestSpokeUID,
		"project_id":                      nil,
		"capabilities":                    "push,pull",
		"token":                           "wildcard-adoption-token",
		"actor":                           "alice",
		"allow_adoption_snapshot_authors": true,
	}, nil)

	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "create enrollment response: %s", raw)
	assert.Contains(t, string(raw), "project_id")
}

func TestFederationEnrollmentIdentityModeRequiresRelayForAccountToken(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	project, err := env.DB.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	request := map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         project.ID,
		"capabilities":       "pull",
		"token":              "identity-enrollment-token",
		"actor":              "mallory",
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", request, daemontest.Bearer("alice-token"))
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "federation_enrollment_requires_relay")
	var count int
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		  FROM federation_enrollments
		 WHERE token_hash = ?`, db.FederationTokenHash("identity-enrollment-token")).Scan(&count))
	assert.Zero(t, count, "account tokens cannot leave a legacy grant without issuer lifetime enforcement")
}

func TestFederationEnrollmentStaticBearerRejectsReservedBodyActor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("enrollment-admin-token"))
	token := "reserved-actor-enrollment-token"

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull",
		"token":              token,
		"actor":              db.BootstrapActor,
	}, daemontest.Bearer("enrollment-admin-token"))

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	var count int
	require.NoError(t, env.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash = ?`,
		db.FederationTokenHash(token),
	).Scan(&count))
	assert.Zero(t, count)
}

func TestFederationEnrollmentOmittedTokenReturnsGeneratedPlaintextOnce(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         project.ID,
		"capabilities":       "pull",
		"actor":              "alice",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "create enrollment response: %s", raw)
	assert.NotContains(t, string(raw), "token_hash")

	var out struct {
		ID      int64  `json:"id"`
		Token   string `json:"token"`
		Project *int64 `json:"project_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotEmpty(t, out.Token)
	require.NotNil(t, out.Project)
	assert.Equal(t, project.ID, *out.Project)

	enrollment, err := env.DB.AuthorizeFederationToken(ctx, out.Token, project.ID, "pull")
	require.NoError(t, err)
	assert.Equal(t, daemontest.FederationTestSpokeUID, enrollment.SpokeInstanceUID)

	var tokenHash string
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT token_hash
		  FROM federation_enrollments
		 WHERE id = ?`, out.ID).Scan(&tokenHash))
	assert.Equal(t, db.FederationTokenHash(out.Token), tokenHash)
	assert.NotEqual(t, out.Token, tokenHash)
}

func TestFederationEnrollmentNullProjectIDCreatesWildcardGrant(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull",
		"token":              "wildcard-token",
		"actor":              "alice",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "create enrollment response: %s", raw)

	var out struct {
		ID        int64  `json:"id"`
		ProjectID *int64 `json:"project_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Nil(t, out.ProjectID)

	var projectID sql.NullInt64
	require.NoError(t, env.DB.QueryRowContext(t.Context(), `
		SELECT project_id
		  FROM federation_enrollments
		 WHERE id = ?`, out.ID).Scan(&projectID))
	assert.False(t, projectID.Valid)
}

func TestFederationEnrollmentInvalidCapabilitiesReturnsValidation(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         nil,
		"capabilities":       "pull,admin",
		"token":              "bad-capability-token",
		"actor":              "alice",
	}, nil)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(raw), "validation")
}

func TestFederationAuthTransportPathsRequireEnrollmentBearer(t *testing.T) {
	for _, tc := range federationTransportCases() {
		t.Run(tc.name+"/missing", func(t *testing.T) {
			env := testenv.New(t)
			resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, nil)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s response: %s", tc.name, raw)
			assert.Contains(t, string(raw), "auth_required")
			assert.Contains(t, string(raw), "Authorization bearer required")
			assert.NotContains(t, string(raw), "Bearer <token>")
		})

		t.Run(tc.name+"/unknown", func(t *testing.T) {
			env := testenv.New(t)
			resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, daemontest.Bearer("unknown-federation-token"))
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s response: %s", tc.name, raw)
			assert.Contains(t, string(raw), "auth_invalid")
		})

		t.Run(tc.name+"/admin-bearer", func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("admin-token"))
			resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, daemontest.Bearer("admin-token"))
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s response: %s", tc.name, raw)
			assert.Contains(t, string(raw), "auth_invalid")
		})
	}
}

func TestFederationAuthValidEnrollmentTokenReachesTransportHandlers(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "transport-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/events?after_id=0", nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "pull response: %s", raw)
	assert.Contains(t, string(raw), `"events"`)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(), daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "ingest response: %s", raw)
	var out struct {
		Accepted          int64 `json:"accepted"`
		Duplicates        int64 `json:"duplicates"`
		PushCursorEventID int64 `json:"push_cursor_event_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, int64(0), out.Accepted)
	assert.Equal(t, int64(0), out.Duplicates)
	assert.Equal(t, int64(0), out.PushCursorEventID)
	assert.NotContains(t, string(raw), "spoke_instance_uid")
}

func TestFederationIngestRejectsInvalidCredentialBeforeReadingBody(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	project, err := d.Db.CreateProject(t.Context(), "hub")
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: d.Db, StartedAt: d.Now})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	body := &failingReadBody{}
	request := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		body,
	)
	request.Header.Set("Authorization", "Bearer invalid-credential")
	request.Header.Set("Content-Type", "application/json")
	request.ContentLength = 64 << 20
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assert.Equal(t, http.StatusForbidden, response.Code)
	assert.Contains(t, response.Body.String(), "auth_invalid")
	assert.Zero(t, body.reads, "credential rejection must precede request-body decoding")
}

func TestFederationIngestRejectsInvalidProjectBeforeReadingBody(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	server := testenv.NewServer(httpd.Config{DB: d.Db, StartedAt: d.Now})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	body := &failingReadBody{}
	request := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/projects/not-a-number/federation/events:ingest",
		body,
	)
	request.Header.Set("Authorization", "Bearer invalid-credential")
	request.Header.Set("Content-Type", "application/json")
	request.ContentLength = 64 << 20
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), "validation")
	assert.Zero(t, body.reads, "path rejection must precede request-body decoding")
}

type failingReadBody struct {
	reads int
}

func (b *failingReadBody) Read([]byte) (int, error) {
	b.reads++
	return 0, errors.New("body must not be read before authentication")
}

func TestFederationIngestRejectsSnapshotHistoricalAuthorWithoutAdoptionIntent(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "snapshot-transport-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := federationRemoteIssueSnapshotEvent(t, project, daemontest.FederationTestSpokeUID, "forged-author")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(17), ev)),
		daemontest.Bearer(created.Token))

	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "ingest response: %s", raw)
	assert.Contains(t, string(raw), "validation")
	assertFederationEventCount(t, env.DB, "issue.snapshot", 0)
}

func TestFederationPullRequiresZonedDateFeature(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	_, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "zoned schedule", Author: "tester",
		Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)},
	})
	require.NoError(t, err)
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	headers := daemontest.Bearer(created.Token)
	headers[db.EventFeaturesHeader] = db.IssueDateZoneEventFeature
	path := daemontest.ProjectPath(project.ID) + "/federation/events?after_id=0&limit=100"
	first, firstRaw := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ProjectPath(project.ID)+"/federation/events?after_id=0&limit=1", nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, first.StatusCode, string(firstRaw))
	assert.Empty(t, first.Header.Get(db.RequiredEventFeaturesHeader))
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "unsupported_event_features")
	assert.Contains(t, string(raw), db.IssueDateZoneEventFeature)
	assert.NotContains(t, string(raw), "2026-09-02[Europe/Paris]")

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Contains(t, resp.Header.Get(db.RequiredEventFeaturesHeader), db.IssueDateZoneEventFeature)
	assert.Contains(t, string(raw), "2026-09-02[Europe/Paris]")
}

func TestFederationTransportPullMatchesProjectPollBody(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	_, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local hub event",
		Author:    "tester",
	})
	require.NoError(t, err)
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "pull-parity-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	normalResp, normalRaw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/events?after_id=0&limit=100", nil, nil)
	require.Equal(t, http.StatusOK, normalResp.StatusCode, "normal poll response: %s", normalRaw)
	federationResp, federationRaw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/events?after_id=0&limit=100", nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, federationResp.StatusCode, "federation poll response: %s", federationRaw)

	var normal, federated api.PollEventsBody
	require.NoError(t, json.Unmarshal(normalRaw, &normal))
	require.NoError(t, json.Unmarshal(federationRaw, &federated))
	assert.Equal(t, normal, federated)
}

func TestNegotiatedRelayCredentialCannotUseLegacyFederationEvents(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	shared, err := env.DB.CreateProject(ctx, "shared-project")
	require.NoError(t, err)
	private, err := env.DB.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	from, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "shared issue", Author: "member"})
	require.NoError(t, err)
	to, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: private.ID, Title: "private issue", Author: "member"})
	require.NoError(t, err)
	link, _, err := env.DB.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "member",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "member",
	})
	require.NoError(t, err)
	_, err = env.DB.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{
		EventType: "issue.unlinked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "member",
	})
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, shared.ID, "admin")
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, private.ID, "admin")
	require.NoError(t, err)

	parent, _, err := env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "member", AdminActor: "admin", PlaintextToken: "relay-parent-test-token", // #nosec G101 -- synthetic parent token used only by this test.
	})
	require.NoError(t, err)
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: shared.UID, AuthorityUID: env.DB.InstanceUID(),
		KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
	}))
	//nolint:gosec // Synthetic relay credential used only by this test.
	relay, err := env.DB.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: shared.ID, ParentTokenID: parent.ID, SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProtocolVersion: db.RelayProtocolVersion, Token: "negotiated-relay-test-token", ServeDownstream: true,
	})
	require.NoError(t, err)
	legacy, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token: "owner-issued-legacy-poll-token", SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EB",
		ProjectID: &shared.ID, Capabilities: "pull", Actor: "member",
	})
	require.NoError(t, err)

	path := daemontest.ProjectPath(shared.ID) + "/federation/events?after_id=0&limit=100"
	legacyResp, legacyBody := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, daemontest.Bearer(legacy.Token))
	require.Equal(t, http.StatusOK, legacyResp.StatusCode, string(legacyBody))
	require.Contains(t, string(legacyBody), to.UID, "owner-issued legacy enrollment retains its historical stream")

	relayResp, relayBody := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, daemontest.Bearer(relay.Token))
	if relayResp.StatusCode == http.StatusOK {
		assert.Contains(t, string(relayBody), to.UID, "current behavior leaks the cross-project link endpoint")
	}
	assert.Equal(t, http.StatusForbidden, relayResp.StatusCode, "negotiated relay tokens must use the relay event protocol")

	ingestResp, ingestBody := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(shared.ID)+"/federation/events:ingest", daemontest.FederationIngestBody(), daemontest.Bearer(relay.Token))
	assert.Equal(t, http.StatusForbidden, ingestResp.StatusCode, "negotiated relay tokens must not enter legacy ingestion")
	assert.NotContains(t, string(ingestBody), "accepted")
}

func TestFederationTransportRejectsWrongCapability(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	pullOnly, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "pull-only-transport-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	pushOnly, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "push-only-transport-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(), daemontest.Bearer(pullOnly.Token))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "pull-only ingest response: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/events", nil, daemontest.Bearer(pushOnly.Token))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "push-only pull response: %s", raw)
}

func TestFederationMetadataTransportUsesEnrollmentPullAuth(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "metadata-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/metadata", nil, nil)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "missing metadata response: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/metadata", nil, daemontest.Bearer("admin-token"))
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "admin metadata response: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/metadata", nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "enrollment metadata response: %s", raw)
	var out api.ProjectFederationBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, project.ID, out.ProjectID)
	assert.Equal(t, project.UID, out.ProjectUID)
}

func TestFederationIngestPersistsBroadcastsAndReturnsAck(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "ingest-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(17), ev))
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	beforeEvents := countEvents(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "ingest response: %s", raw)
	var out struct {
		Accepted          int64 `json:"accepted"`
		Duplicates        int64 `json:"duplicates"`
		PushCursorEventID int64 `json:"push_cursor_event_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, int64(1), out.Accepted)
	assert.Equal(t, int64(0), out.Duplicates)
	assert.Equal(t, int64(17), out.PushCursorEventID)
	assert.Equal(t, beforeEvents+1, countEvents(t, env.DB))

	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "federation ingest broadcast")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, project.ID, msg.ProjectID)
	assert.Equal(t, ev.EventUID, msg.Event.UID)
	assert.Equal(t, "issue.created", msg.Event.Type)

	issue, err := env.DB.IssueByShortID(ctx, project.ID, "cd4ec", db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "spoke work", issue.Title)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "duplicate retry response: %s", raw)
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, int64(0), out.Accepted)
	assert.Equal(t, int64(1), out.Duplicates)
	assert.Equal(t, int64(17), out.PushCursorEventID)
	daemontest.AssertNoReceive(t, sub.Ch, 100*time.Millisecond, "duplicate ingest should not rebroadcast") //nolint:kennlint // deadlinetest: bounded absence checks that duplicate ingest should not rebroadcast
}

func TestFederationIngestRejectsFutureSchemaVersion(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "future-schema-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := map[string]any{
		"schema_version": db.CurrentSchemaVersion() + 1,
		"events":         []any{daemontest.FederationIngestEnvelope(t, int64(17), ev)},
	}
	beforeEvents := countEvents(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "future schema response: %s", raw)
	assert.Contains(t, string(raw), "schema_version")
	var errBody api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &errBody))
	assert.Equal(t, "unsupported_federation_schema", errBody.Error.Code)
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
}

func TestFederationIngestRejectsMissingSchemaVersion(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "missing-schema",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := map[string]any{"events": []any{daemontest.FederationIngestEnvelope(t, int64(17), ev)}}
	beforeEvents := countEvents(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "missing schema response: %s", raw)
	assert.Contains(t, string(raw), "schema_version")
	var errBody api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &errBody))
	assert.Equal(t, "validation", errBody.Error.Code)
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
}

func TestFederationIngestRejectsZeroSchemaVersion(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "zero-schema",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := map[string]any{
		"schema_version": 0,
		"events":         []any{daemontest.FederationIngestEnvelope(t, int64(17), ev)},
	}
	beforeEvents := countEvents(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "zero schema response: %s", raw)
	assert.Contains(t, string(raw), "schema_version")
	var errBody api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &errBody))
	assert.Equal(t, "invalid_federation_schema", errBody.Error.Code)
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
}

func TestFederationIngestInvalidBatchReturnsErrorAndDoesNotBroadcast(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "invalid-ingest-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(18), ev))
	body["events"].([]any)[0].(map[string]any)["content_hash"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	beforeEvents := countEvents(t, env.DB)
	beforeIssues := countIssues(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "invalid ingest response: %s", raw)
	assert.Contains(t, string(raw), "validation")
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
	assert.Equal(t, beforeIssues, countIssues(t, env.DB))
	daemontest.AssertNoReceive(t, sub.Ch, 100*time.Millisecond, "invalid ingest should not broadcast") //nolint:kennlint // deadlinetest: bounded absence checks that invalid ingest should not broadcast
}

func TestFederationIngestMalformedWorkflowReturnsValidation(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID, Capabilities: "push", Actor: "tester",
	})
	require.NoError(t, err)
	event := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	event.Type = "cron.workflow.created"
	event.Payload = jsontext.Value(`{"definition":{"steps":[{"kind":null}]}}`)
	body := daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, 18, event))
	before := countEvents(t, env.DB)
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "response: %s", raw)
	var envelope api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.Equal(t, "validation", envelope.Error.Code)
	require.Equal(t, before, countEvents(t, env.DB))
}

func TestFederationIngestRejectsInvalidSourceCursor(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "invalid-cursor-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	ev := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	body := daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(0), ev))
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	beforeEvents := countEvents(t, env.DB)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest", body, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "invalid cursor response: %s", raw)
	assert.Contains(t, string(raw), "validation")
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
	daemontest.AssertNoReceive(t, sub.Ch, 100*time.Millisecond, "invalid cursor should not broadcast") //nolint:kennlint // deadlinetest: bounded absence checks that invalid cursor should not broadcast
}

func TestFederationAuthProjectScopedTokenRejectsNonFederatedProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "plain")
	require.NoError(t, err)
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "plain-project-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	beforeEvents := countEvents(t, env.DB)
	beforeIssues := countIssues(t, env.DB)

	for _, tc := range federationTransportCasesForProjectWithIngestBody(project) {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, daemontest.Bearer(created.Token))

			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s response: %s", tc.name, raw)
			assert.Contains(t, string(raw), "auth_invalid")
			assert.Equal(t, beforeEvents, countEvents(t, env.DB), "%s should not insert events", tc.name)
			assert.Equal(t, beforeIssues, countIssues(t, env.DB), "%s should not fold issues", tc.name)
		})
	}
}

func TestFederationEnrollmentRevokedEnrollmentNoLongerAuthorizesTransport(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "revoked-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	require.NoError(t, env.DB.RevokeFederationEnrollment(ctx, created.Enrollment.ID))
	beforeEvents := countEvents(t, env.DB)

	for _, tc := range federationTransportCasesForProject(project.ID) {
		resp, raw := daemontest.EnvDoRaw(t, env, tc.method, tc.path, tc.body, daemontest.Bearer(created.Token))
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s response: %s", tc.name, raw)
		assert.Contains(t, string(raw), "auth_invalid")
	}
	assert.Equal(t, beforeEvents, countEvents(t, env.DB))
}

func assertFederationEventCount(t *testing.T, store *sqlitestore.Store, eventType string, expected int) {
	t.Helper()
	var got int
	require.NoError(t, store.QueryRowContext(t.Context(),
		`SELECT count(*) FROM events WHERE type = ?`, eventType).Scan(&got))
	assert.Equal(t, expected, got)
}

func createPushQuarantineFixture(t *testing.T, env *testenv.Env) (db.Project, db.FederationQuarantine) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    12,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, event, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "refused", Author: "tester"})
	require.NoError(t, err)
	q, err := env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: event.ID,
		LastEventID:  event.ID,
		EventUIDs:    []string{event.UID},
		Error:        "hub rejected batch",
		CreatedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)
	return project, q
}

func countEvents(t *testing.T, store *sqlitestore.Store) int {
	t.Helper()
	var got int
	require.NoError(t, store.QueryRowContext(t.Context(), `SELECT count(*) FROM events`).Scan(&got))
	return got
}

func countIssues(t *testing.T, store *sqlitestore.Store) int {
	t.Helper()
	var got int
	require.NoError(t, store.QueryRowContext(t.Context(), `SELECT count(*) FROM issues`).Scan(&got))
	return got
}

func federationRemoteIssueSnapshotEvent(
	t *testing.T,
	project db.Project,
	spokeUID string,
	payloadAuthor string,
) db.RemoteEvent {
	t.Helper()
	issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EE"
	createdAt := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	payload := jsontext.Value(`{"uid":"` + issueUID + `","short_id":"cd4ee","title":"spoke snapshot","body":"","author":"` + payloadAuthor + `","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	ev := db.RemoteEvent{
		EventUID:          "01HZNQ7VFPK1XGD8R5MABCD4ED",
		OriginInstanceUID: spokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &issueUID,
		Type:              "issue.snapshot",
		Actor:             "tester",
		HLCPhysicalMS:     1,
		HLCCounter:        0,
		Payload:           payload,
		CreatedAt:         createdAt,
	}
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Payload:           ev.Payload,
	})
	require.NoError(t, err)
	ev.ContentHash = hash
	return ev
}

type federationStatusBodyForTest struct {
	Statuses []struct {
		ProjectID                   int64  `json:"project_id"`
		ProjectUID                  string `json:"project_uid"`
		ProjectName                 string `json:"project_name"`
		Role                        string `json:"role"`
		Enabled                     bool   `json:"enabled"`
		PushEnabled                 bool   `json:"push_enabled"`
		BoundActor                  string `json:"bound_actor,omitempty"`
		HubURL                      string `json:"hub_url,omitempty"`
		HubProjectID                int64  `json:"hub_project_id,omitempty"`
		HubProjectUID               string `json:"hub_project_uid,omitempty"`
		Capabilities                string `json:"capabilities,omitempty"`
		AllowInsecure               bool   `json:"allow_insecure,omitempty"`
		CredentialStatus            string `json:"credential_status,omitempty"`
		PullCursorEventID           int64  `json:"pull_cursor_event_id"`
		PushCursorEventID           int64  `json:"push_cursor_event_id"`
		PendingPushCount            int64  `json:"pending_push_count"`
		PendingPushHighWaterEventID int64  `json:"pending_push_high_water_event_id"`
		EnrollmentCount             int64  `json:"enrollment_count"`
		LiveClaimCount              int64  `json:"live_claim_count"`
		PendingClaimCount           int64  `json:"pending_claim_count"`
		ActiveQuarantineCount       int64  `json:"active_quarantine_count"`
		ResetBlocker                string `json:"reset_blocker,omitempty"`
		ActiveQuarantines           []struct {
			ID           int64     `json:"id"`
			Direction    string    `json:"direction"`
			FirstEventID int64     `json:"first_event_id"`
			LastEventID  int64     `json:"last_event_id"`
			EventUIDs    []string  `json:"event_uids"`
			Error        string    `json:"error"`
			CreatedAt    time.Time `json:"created_at"`
		} `json:"active_quarantines"`
		UnresolvedViolationCount int64      `json:"unresolved_violation_count"`
		RecentViolationCount     int64      `json:"recent_violation_count"`
		LastSuccessfulSyncAt     *time.Time `json:"last_successful_sync_at,omitempty"`
		LastPullSuccessAt        *time.Time `json:"last_pull_success_at,omitempty"`
		LastPushSuccessAt        *time.Time `json:"last_push_success_at,omitempty"`
		LastErrorAt              *time.Time `json:"last_error_at,omitempty"`
		LastError                *string    `json:"last_error,omitempty"`
	} `json:"statuses"`
}

type federationTransportCase struct {
	name   string
	method string
	path   string
	body   any
}

func federationTransportCases() []federationTransportCase {
	return federationTransportCasesForProject(1)
}

func federationTransportCasesForProject(projectID int64) []federationTransportCase {
	base := daemontest.ProjectPath(projectID)
	return []federationTransportCase{
		{
			name:   "pull",
			method: http.MethodGet,
			path:   base + "/federation/events",
		},
		{
			name:   "push",
			method: http.MethodPost,
			path:   base + "/federation/events:ingest",
			body:   daemontest.FederationIngestBody(),
		},
	}
}

func federationTransportCasesForProjectWithIngestBody(project db.Project) []federationTransportCase {
	cases := federationTransportCasesForProject(project.ID)
	cases[1].body = map[string]any{
		"schema_version": db.CurrentSchemaVersion(),
		"events": []map[string]any{{
			"event_id":            1,
			"event_uid":           "01HZNQ7VFPK1XGD8R5MABCD4EB",
			"origin_instance_uid": daemontest.FederationTestSpokeUID,
			"type":                "issue.snapshot",
			"project_uid":         project.UID,
			"project_name":        project.Name,
			"issue_uid":           "01HZNQ7VFPK1XGD8R5MABCD4EC",
			"actor":               "tester",
			"hlc_physical_ms":     1,
			"hlc_counter":         0,
			"content_hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"payload": map[string]any{
				"uid":        "01HZNQ7VFPK1XGD8R5MABCD4EC",
				"short_id":   "ABCD4EC",
				"title":      "remote",
				"body":       "",
				"author":     "tester",
				"status":     "open",
				"metadata":   map[string]any{},
				"created_at": "2026-05-23T12:00:00.000Z",
			},
			"created_at": "2026-05-23T12:00:00.000Z",
		}},
	}
	return cases
}

func newSpokeProject(t *testing.T, env *testenv.Env) (db.Project, db.FederationBinding) {
	t.Helper()
	ctx := t.Context()
	// Use CreateProject so the daemon generates a valid UID; read it back for credential ops.
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Actor:                "wesm",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       "http://127.0.0.1:7373",
		HubProjectID: 42,
		Token:        "spoke-token",
		Actor:        "wesm",
	}))
	return project, binding
}

func newSpokeProjectWithOpenIssue(t *testing.T, env *testenv.Env) (db.Project, db.FederationBinding) {
	t.Helper()
	ctx := t.Context()
	// Create the issue before the binding so the spoke read-only guard doesn't block it.
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "open issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	binding, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Actor:                "wesm",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       "http://127.0.0.1:7373",
		HubProjectID: 42,
		Token:        "spoke-token",
		Actor:        "wesm",
	}))
	return project, binding
}

func TestLeaveFederationReplicaRouteDetach(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	project, _ := newSpokeProject(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "wesm"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}

	if _, err := env.DB.FederationBindingByProject(ctx, project.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("binding should be gone: %v", err)
	}
	if got := config.FederationCredentialMetadataFor(project.UID).Status; got != "missing" {
		t.Fatalf("credential should be cleaned, got %q", got)
	}
}

func TestLeaveFederationReplicaRouteAbortReleasesPreparedLeave(t *testing.T) {
	env := testenv.New(t)
	project, binding := newSpokeProject(t, env)
	binding.PushEnabled = true
	binding, err := env.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID)
	preparationID := prepareLeaveThroughRoute(t, env, path)
	require.True(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))

	for _, body := range []map[string]any{
		{"disposition": "detach", "actor": "wesm", "prepare": true, "abort": true, "preparation_id": preparationID},
		{"disposition": "detach", "actor": "wesm", "abort": true},
		{"disposition": "detach", "actor": "wesm", "preparation_id": preparationID},
	} {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	}
	require.True(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name),
		"a rejected abort must not release the preparation")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"disposition": "detach", "actor": "wesm", "abort": true, "preparation_id": preparationID}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	assert.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))
	stored, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, binding.Enabled, stored.Enabled, "abort restores the original enabled state")
	assert.Equal(t, binding.PushEnabled, stored.PushEnabled, "abort restores the original push state")
	assert.Equal(t, binding.PushCursorEventID, stored.PushCursorEventID, "abort must preserve push progress")
	_, pushedEvent, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "write after failed leave", Author: "wesm",
	})
	require.NoError(t, err, "writes must resume after the hub revoke fails and the leave is aborted")
	page, err := env.DB.ReadFederation(t.Context(), db.FederationReadParams{
		ProjectID: project.ID, AfterID: binding.PushCursorEventID, Limit: 100, Features: db.SupportedEventFeatures,
	})
	require.NoError(t, err)
	foundPushEvent := false
	for _, event := range page.Events {
		if event.UID == pushedEvent.UID {
			foundPushEvent = true
			break
		}
	}
	assert.True(t, foundPushEvent, "the restored push stream must expose events written after abort")
}

func TestLeaveFederationReplicaRouteAbortKeepsFenceUntilFinalPreparation(t *testing.T) {
	env := testenv.New(t)
	project, binding := newSpokeProject(t, env)
	binding.PushEnabled = true
	binding, err := env.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID)
	first := prepareLeaveThroughRoute(t, env, path)
	second := prepareLeaveThroughRoute(t, env, path)
	require.NotEqual(t, first, second)

	for _, preparationID := range []string{first, second} {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path,
			map[string]any{"disposition": "detach", "actor": "wesm", "abort": true, "preparation_id": preparationID}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
		stored, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		if preparationID == first {
			assert.False(t, stored.PushEnabled, "the first abort must retain another leave's write fence")
			assert.True(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))
		} else {
			assert.Equal(t, binding.Enabled, stored.Enabled)
			assert.Equal(t, binding.PushEnabled, stored.PushEnabled, "the final abort restores the original push state")
			assert.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))
		}
	}
}

func TestLeaveFederationReplicaRouteAbortRefusesStartedTeardown(t *testing.T) {
	env := testenv.New(t)
	project, _ := newSpokeProject(t, env)
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID)
	preparationID := prepareLeaveThroughRoute(t, env, path)
	_, err := env.DB.LeaveFederationReplica(t.Context(), project.ID)
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"disposition": "detach", "actor": "wesm", "abort": true, "preparation_id": preparationID}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "federation_leave_started")
	assert.True(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))
}

// A client names its preparation before prepare, so after a lost response it
// can retry prepare with the same ID and one abort releases the leave.
func TestLeaveFederationReplicaRouteAbortsClientNamedPreparation(t *testing.T) {
	env := testenv.New(t)
	project, _ := newSpokeProject(t, env)
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
		"disposition": "detach", "actor": "wesm", "prepare": true, "preparation_id": strings.Repeat("x", 129),
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	require.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name),
		"an oversized preparation ID must not prepare a leave")

	for range 2 {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{
			"disposition": "detach", "actor": "wesm", "prepare": true, "preparation_id": "client-preparation",
		}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
		var prepared struct {
			PreparationID string `json:"preparation_id"`
		}
		require.NoError(t, json.Unmarshal(raw, &prepared))
		require.Equal(t, "client-preparation", prepared.PreparationID)
	}
	require.True(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"disposition": "detach", "actor": "wesm", "abort": true, "preparation_id": "client-preparation"}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	assert.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name))
}

// prepareLeaveThroughRoute runs the prepare phase and returns the preparation
// ID that its abort must echo.
func prepareLeaveThroughRoute(t *testing.T, env *testenv.Env, path string) string {
	t.Helper()
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"disposition": "detach", "actor": "wesm", "prepare": true}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	var prepared struct {
		PreparationID string `json:"preparation_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &prepared))
	require.NotEmpty(t, prepared.PreparationID, "prepare must identify its preparation")
	return prepared.PreparationID
}

func TestLeaveFederationReplicaManagedConflictRemainsRetryable(t *testing.T) {
	delegate := daemontest.NewReplicaCredentialStore()
	manual := config.FederationCredential{
		HubURL:       "http://hub.example",
		HubProjectID: 42,
		Token:        "manual-token",
		Actor:        "example-actor",
	}
	credentials := &daemontest.ManagedCleanupConflictCredentialStore{
		ReplicaCredentialStore: delegate,
		Replacement:            manual,
		ConflictOnDelete:       true,
	}
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationCredentials = credentials
	})
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		Enabled:              true,
	})
	require.NoError(t, err)
	expected := manual
	expected.Token = "managed-token"
	expected.ManagedByConfig = true
	expected.SpokeProjectName = project.Name
	reservation := config.FederationManagedCredentialReservation{
		ProjectUID: project.UID,
		Credential: expected,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, reservation))

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "example-actor"}, nil)

	daemontest.AssertAPIError(
		t, resp.StatusCode, raw,
		http.StatusConflict, "federation_credential_conflict",
	)
	assert.Contains(t, string(raw), "resolve the credential conflict")
	_, bindingErr := env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	stored, found, readErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, manual, stored)
	assert.Equal(t, 1, credentials.ManagedDeleteCallCount())

	// Resolve the manual edit back to the exact managed reservation and retry.
	// The binding is already gone, so reaching exact cleanup again proves the
	// leave path is resumable independently of detach state.
	credentials.Put(project.UID, expected)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "example-actor"}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, "response: %s", raw)
	_, found, readErr = credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, readErr)
	assert.False(t, found)
	assert.Equal(t, 2, credentials.ManagedDeleteCallCount())
}

func TestLeaveFederationReplicaWaitsForEnsureCredentialPersistence(t *testing.T) {
	credentials := daemontest.NewReplicaCredentialStoreBarrier()
	defer credentials.ReleaseStore()
	wakes := make(chan struct{}, 2)
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationCredentials = credentials
		cfg.FederationWake = func() { wakes <- struct{}{} }
	})
	ctx := t.Context()
	params := daemontest.ReplicaServiceParams()
	params.PushEnabled = false
	ensureDone := make(chan error, 1)
	go func() {
		_, err := replica.EnsureFederationReplica(
			ctx, env.DB, credentials, func() { wakes <- struct{}{} }, params,
		)
		ensureDone <- err
	}()

	select {
	case <-credentials.StoreStarted:
	case <-time.After(time.Second):
		t.Fatal("ensure did not reach credential persistence")
	}
	project, err := env.DB.ProjectByUID(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, db.FederationRoleSpoke, binding.Role)

	type leaveResponse struct {
		status int
		body   []byte
	}
	leaveDone := make(chan leaveResponse, 1)
	go func() {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "detach", "actor": "sync-agent"}, nil)
		leaveDone <- leaveResponse{status: resp.StatusCode, body: raw}
	}()

	returnedBeforePersistence := false
	var leave leaveResponse
	select {
	case leave = <-leaveDone:
		returnedBeforePersistence = true
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; releaseStore holds credential persistence, so leave must not return
	}
	credentials.ReleaseStore()
	require.NoError(t, <-ensureDone)
	if !returnedBeforePersistence {
		select {
		case leave = <-leaveDone:
		case <-time.After(time.Second):
			t.Fatal("leave did not resume after ensure credential persistence")
		}
	}

	assert.False(t, returnedBeforePersistence, "leave crossed ensure's binding-to-credential critical section")
	require.Equal(t, http.StatusOK, leave.status, "leave response: %s", leave.body)
	_, bindingErr := env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	_, found, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	assert.False(t, found, "leave must not strand a credential after detaching")
	assert.Len(t, wakes, 2)
}

// TestFederationReplicaPersistsAllowInsecureOnBinding: the join body's
// allow_insecure opt-in must be recorded on the binding itself, not only in
// the credential file — the binding is what survives a credential loss, and
// leave needs the opt-in to rebuild the hub revoke transport.
func TestFederationReplicaPersistsAllowInsecureOnBinding(t *testing.T) {
	env := testenv.New(t)

	var out api.CreateFederationReplicaResponseBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 "http://hub.internal:7373",
		"hub_project_id":          42,
		"hub_project_uid":         "01HZNQ7VFPK1XGD8R5MABCD4EX",
		"project_name":            "spoke-project",
		"replay_horizon_event_id": 9,
		"actor":                   "tester",
		"token":                   "spoke-token",
		"allow_insecure":          true,
	}, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	binding, err := env.DB.FederationBindingByProject(t.Context(), out.Project.ID)
	require.NoError(t, err)
	assert.True(t, binding.AllowInsecure, "join must persist allow_insecure on the binding")
}

// TestFederationStatusAllowInsecureBindingOrCredential: status must report the
// allow_insecure opt-in when EITHER local record holds it. The binding is the
// durable source (it survives credential loss during leave recovery); the
// credential keeps legacy bindings created before the flag was persisted
// working.
func TestFederationStatusAllowInsecureBindingOrCredential(t *testing.T) {
	t.Run("binding opt-in survives a missing credential", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://hub.internal:7373",
			HubProjectID:         42,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 9,
			AllowInsecure:        true,
			Enabled:              true,
		})
		require.NoError(t, err)
		// No credential on disk: the partial-leave recovery state.

		var body api.FederationStatusBody
		resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, body.Statuses, 1)
		assert.Equal(t, "missing", body.Statuses[0].CredentialStatus)
		assert.True(t, body.Statuses[0].AllowInsecure,
			"binding allow_insecure must surface in status when the credential is gone")
	})

	t.Run("legacy credential opt-in still surfaces", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		// Pre-persistence binding: allow_insecure lives only in the credential.
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://hub.internal:7373",
			HubProjectID:         42,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 9,
			Enabled:              true,
		})
		require.NoError(t, err)
		// Trailing slash: the same-hub check must use the leave client's URL
		// normalization, not exact string equality.
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:        "http://hub.internal:7373/",
			HubProjectID:  42,
			Token:         "spoke-token",
			AllowInsecure: true,
		}))

		var body api.FederationStatusBody
		resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, body.Statuses, 1)
		assert.True(t, body.Statuses[0].AllowInsecure,
			"credential allow_insecure must still surface for legacy bindings")
	})

	t.Run("stale credential for a different hub does not leak its opt-in", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		// Binding points at hub B with no transport opt-in...
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://hub-b.internal:7373",
			HubProjectID:         43,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 9,
			Enabled:              true,
		})
		require.NoError(t, err)
		// ...while a stale credential from an older hub A enrollment (e.g. a
		// tokenless rejoin skipped the credential rewrite) still carries one.
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:        "http://hub-a.internal:7373",
			HubProjectID:  42,
			Token:         "stale-token",
			AllowInsecure: true,
		}))

		var body api.FederationStatusBody
		resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, body.Statuses, 1)
		assert.False(t, body.Statuses[0].AllowInsecure,
			"a different hub's credential opt-in must not authorize plaintext bearer to this binding's hub")
	})
}

// TestLeaveFederationReplicaRoutePreflight: preflight=true validates what the
// real call would refuse — most importantly an archive's open-issue refusal —
// without mutating anything, so leave clients can check archive eligibility
// BEFORE the irreversible hub revoke.
func TestLeaveFederationReplicaRoutePreflight(t *testing.T) {
	t.Run("archive open-issue refusal mutates nothing", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, _ := newSpokeProjectWithOpenIssue(t, env)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "archive", "actor": "tester", "preflight": true}, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("want 409 preflight refusal, got %d body=%s", resp.StatusCode, raw)
		}
		if !strings.Contains(string(raw), "project_has_open_issues") {
			t.Fatalf("want project_has_open_issues, got %s", raw)
		}
		assert.Contains(t, string(raw), `"hint":"close the open issues first, or pass --force"`)
		if _, err := env.DB.FederationBindingByProject(ctx, project.ID); err != nil {
			t.Fatalf("binding must be untouched by preflight: %v", err)
		}
		alive, err := env.DB.ProjectByName(ctx, project.Name)
		require.NoError(t, err)
		require.Nil(t, alive.DeletedAt, "preflight must not archive")
		if got := config.FederationCredentialMetadataFor(project.UID).Status; got != "present" {
			t.Fatalf("credential must be untouched by preflight, got %q", got)
		}
	})

	t.Run("force passes without mutating", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, _ := newSpokeProjectWithOpenIssue(t, env)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "archive", "actor": "tester", "preflight": true, "force": true}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200 forced preflight, got %d body=%s", resp.StatusCode, raw)
		}
		var body struct {
			Archived bool `json:"archived"`
			Detached bool `json:"detached"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		if body.Archived || body.Detached {
			t.Fatalf("preflight must not claim work happened, body=%s", raw)
		}
		if _, err := env.DB.FederationBindingByProject(ctx, project.ID); err != nil {
			t.Fatalf("binding must be untouched by preflight: %v", err)
		}
	})

	t.Run("already-archived target passes for the resume", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, _ := newSpokeProject(t, env)
		_, _, err := env.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester",
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "archive", "actor": "tester", "preflight": true}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("archived resume preflight should pass, got %d body=%s", resp.StatusCode, raw)
		}
		if _, err := env.DB.FederationBindingByProject(ctx, project.ID); err != nil {
			t.Fatalf("binding must be untouched by preflight: %v", err)
		}
	})
}

// TestFederationStatusIncludeArchived: the status list hides archived
// projects by default; include=archived surfaces their bindings so the CLI
// leave can run the bound path (idempotent hub revoke + teardown) for spokes
// archived via projects remove or a partial archive-leave.
func TestFederationStatusIncludeArchived(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, _ := newSpokeProject(t, env)
	_, _, err := env.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "tester",
	})
	require.NoError(t, err)

	var hidden api.FederationStatusBody
	resp := daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status", nil, &hidden)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, hidden.Statuses, "archived projects stay hidden by default")

	var shown api.FederationStatusBody
	resp = daemontest.EnvDoJSON(t, env, http.MethodGet, "/api/v1/federation/status?include=archived", nil, &shown)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, shown.Statuses, 1, "include=archived must surface the archived binding")
	assert.Equal(t, project.ID, shown.Statuses[0].ProjectID)
}

// TestLeaveFederationReplicaRouteResumeCleansStaleCredential covers the
// idempotent resume: a prior leave deleted the binding but failed before the
// credential delete. The route must still delete the stale credential and
// report detached=false, since nothing was detached on this call.
func TestLeaveFederationReplicaRouteResumeCleansStaleCredential(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       "http://127.0.0.1:7373",
		HubProjectID: 42,
		Token:        "spoke-token",
	}))

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "tester"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}

	var body struct {
		Detached bool `json:"detached"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	if body.Detached {
		t.Fatalf("resume leave must report detached=false, body=%s", raw)
	}
	if got := config.FederationCredentialMetadataFor(project.UID).Status; got != "missing" {
		t.Fatalf("stale credential should be cleaned, got %q", got)
	}
}

func TestLeaveFederationReplicaRouteArchiveRefusesOpenIssues(t *testing.T) {
	env := testenv.New(t)

	project, _ := newSpokeProjectWithOpenIssue(t, env)

	// archive without force should 409 due to open issues.
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "actor": "wesm"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("want 409 for open issues, got %d body=%s", resp.StatusCode, raw)
	}

	// archive with force should succeed.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "force": true, "actor": "wesm"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 with force, got %d body=%s", resp.StatusCode, raw)
	}
}

func TestLeaveFederationReplicaRouteArchiveDoesNotCreateRelayDebt(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, binding := newSpokeProject(t, env)
	binding.PushEnabled = true
	binding, err := env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
	}))
	_, err = env.DB.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000007",
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, env.DB.InstanceUID()}, LocalActor: binding.Actor, ResetEpoch: 1,
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "actor": binding.Actor}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Archived bool `json:"archived"`
		Detached bool `json:"detached"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.True(t, body.Archived)
	require.True(t, body.Detached)
	archived, err := env.DB.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, archived.DeletedAt)
	_, err = env.DB.FederationBindingByProject(ctx, project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

// TestLeaveFederationReplicaRouteArchiveOpenIssuesDoesNotDetach is the Fix 6
// preflight guarantee: an archive (no force) on a spoke WITH open issues must
// 409 BEFORE detaching, leaving the binding AND the stored credential intact so
// the spoke is not left in a "detached-but-not-archived" partial state.
func TestLeaveFederationReplicaRouteArchiveOpenIssuesDoesNotDetach(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	project, _ := newSpokeProjectWithOpenIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "actor": "example-actor"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("want 409 for open issues, got %d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "project_has_open_issues") {
		t.Fatalf("want project_has_open_issues code, got %s", raw)
	}
	assert.Contains(t, string(raw), `"hint":"close the open issues first, or pass --force"`)

	// The binding must still be present (no detach happened).
	if _, err := env.DB.FederationBindingByProject(ctx, project.ID); err != nil {
		t.Fatalf("binding should still be present after refused archive: %v", err)
	}
	// The stored credential must still be present (not cleaned).
	if got := config.FederationCredentialMetadataFor(project.UID).Status; got == "missing" {
		t.Fatalf("credential should still be present after refused archive, got %q", got)
	}
}

// TestCreateFederationReplicaRejoinsAfterLeave is the round-trip contract:
// enroll -> leave -> enroll must work. After leave, the local project still
// carries the hub project UID with no binding; a fresh join for that hub
// project must rebind it (rejoin), not refuse it as a collision.
func TestCreateFederationReplicaRejoinsAfterLeave(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	project, binding := newSpokeProject(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "wesm"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "leave: %s", raw)

	var out api.CreateFederationReplicaResponseBody
	jresp := daemontest.EnvDoJSON(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 binding.HubURL,
		"hub_project_id":          binding.HubProjectID,
		"hub_project_uid":         binding.HubProjectUID,
		"project_name":            project.Name,
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "rejoin-token",
		"capabilities":            "pull,push",
		"push_enabled":            true,
	}, &out)
	require.Equal(t, http.StatusOK, jresp.StatusCode, "rejoin must succeed after leave")

	assert.Equal(t, project.ID, out.Project.ID,
		"rejoin must bind the existing UID-holder, not create a new project")
	rebound, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.True(t, rebound.PushEnabled)
	assert.Equal(t, int64(0), rebound.PushCursorEventID,
		"rejoin must re-offer local-origin events from 0 so the hub dedups what it has and absorbs standalone-era edits")
	assert.Equal(t, int64(8), rebound.PullCursorEventID,
		"rejoin restarts pull just below the replay horizon")
	assert.Equal(t, "present", config.FederationCredentialMetadataFor(project.UID).Status)
}

// TestCreateFederationReplicaRejoinNameMismatchIsActionable: when the hub
// project UID is held by a local project under a different name (the holder
// previously left), a join for another name must refuse with an error that
// names the holder and explains how to rejoin, and must not bind anything.
func TestCreateFederationReplicaRejoinNameMismatchIsActionable(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()

	project, binding := newSpokeProject(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "detach", "actor": "wesm"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "leave: %s", raw)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 binding.HubURL,
		"hub_project_id":          binding.HubProjectID,
		"hub_project_uid":         binding.HubProjectUID,
		"project_name":            "hub-project",
		"replay_horizon_event_id": 9,
		"actor":                   "wesm",
		"token":                   "rejoin-token",
	}, nil)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, string(raw), "spoke-project", "error must name the local UID-holder")
	assert.Contains(t, string(raw), "previously left", "error must explain this is a rejoin situation")
	assert.Contains(t, string(raw), "--project", "error must carry the recovery command hint")
	if _, err := env.DB.FederationBindingByProject(ctx, project.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("name-mismatch rejoin must not bind anything: %v", err)
	}
}

// TestLeaveFederationReplicaRouteMissingProjectReturns404 confirms the leave
// route returns the generic project-authorization 404 for a missing target,
// without exposing handler-specific project metadata.
func TestLeaveFederationReplicaRouteMissingProjectReturns404(t *testing.T) {
	env := testenv.New(t)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		"/api/v1/federation/replicas/999999/actions/leave",
		map[string]any{"disposition": "detach", "actor": "example-actor"}, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 for missing project, got %d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"code":"not_found"`) {
		t.Fatalf("want generic not_found code in body, got %s", raw)
	}
}

// TestLeaveFederationReplicaRouteArchiveAlreadyArchived guards re-running a
// completed `--delete` leave: the archive step hits ErrProjectAlreadyArchived
// and the binding-less detach is idempotent. The route must treat that as a
// successful resume with nothing left to do — archived=false and
// detached=false (this call did neither) — not refuse with a 409 that would
// block credential cleanup after a partial failure.
func TestLeaveFederationReplicaRouteArchiveAlreadyArchived(t *testing.T) {
	env := testenv.New(t)

	project, _ := newSpokeProject(t, env)

	// First archive leave: detach + archive succeed (no open issues).
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "actor": "wesm"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 on first archive, got %d body=%s", resp.StatusCode, raw)
	}

	// Second archive leave on the now-archived (binding-less) project resumes
	// idempotently and reports that nothing was archived or detached.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
		map[string]any{"disposition": "archive", "actor": "wesm"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 resume on re-archive, got %d body=%s", resp.StatusCode, raw)
	}
	var body struct {
		Archived bool `json:"archived"`
		Detached bool `json:"detached"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	if body.Archived || body.Detached {
		t.Fatalf("re-archive resume must report archived=false detached=false, body=%s", raw)
	}
}

// TestLeaveFederationReplicaRouteArchiveResumeFinishesTeardown covers retrying
// an archive-leave whose archive committed but whose later steps failed: the
// retry must not be refused as project_already_archived; it still detaches a
// surviving binding and deletes the stale credential.
func TestLeaveFederationReplicaRouteArchiveResumeFinishesTeardown(t *testing.T) {
	t.Run("binding survived the partial failure", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, _ := newSpokeProject(t, env)
		// Archive directly (RemoveProject has no federation guard), leaving the
		// binding and credential in place — the state after a leave that
		// committed the archive and then failed.
		_, _, err := env.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester",
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "archive", "actor": "tester"}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200 resume, got %d body=%s", resp.StatusCode, raw)
		}
		var body struct {
			Archived bool `json:"archived"`
			Detached bool `json:"detached"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		if body.Archived {
			t.Fatalf("resume must not claim this call archived, body=%s", raw)
		}
		if !body.Detached {
			t.Fatalf("resume should detach the surviving binding, body=%s", raw)
		}
		if _, err := env.DB.FederationBindingByProject(ctx, project.ID); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("binding should be gone after resume: %v", err)
		}
		if got := config.FederationCredentialMetadataFor(project.UID).Status; got != "missing" {
			t.Fatalf("stale credential should be cleaned, got %q", got)
		}
	})

	t.Run("only the credential survived the partial failure", func(t *testing.T) {
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       "http://127.0.0.1:7373",
			HubProjectID: 42,
			Token:        "spoke-token",
		}))
		_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester",
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", project.ID),
			map[string]any{"disposition": "archive", "actor": "tester"}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200 resume, got %d body=%s", resp.StatusCode, raw)
		}
		if got := config.FederationCredentialMetadataFor(project.UID).Status; got != "missing" {
			t.Fatalf("stale credential should be cleaned, got %q", got)
		}
	})
}

func TestFederationEnrollmentJoinInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, supplied, origin, caps, wantHubURL string
		adopt, insecure                          bool
	}{
		{name: "supplied URL with lease alias", supplied: "https://HUB.example:443/", caps: "lease,pull,push", wantHubURL: "https://hub.example", adopt: true},
		{name: "reverse proxy API prefix", supplied: "https://hub.example/tasks", caps: "pull", wantHubURL: "https://hub.example/tasks"},
		{name: "browser origin is not a federation address", origin: "https://browser.example", caps: "claim,pull"},
		{name: "explicit private HTTP", supplied: "http://hub.example", caps: "pull,push", wantHubURL: "http://hub.example", insecure: true},
		{name: "without URL compatibility", caps: "pull"},
		{name: "inferred loopback origin is not runnable remotely", origin: "http://127.0.0.1:7373", caps: "pull"},
		{name: "explicit loopback URL remains usable", supplied: "http://127.0.0.1:7373", caps: "pull", wantHubURL: "http://127.0.0.1:7373"},
		{name: "without pull is not runnable", supplied: "https://hub.example", caps: "push", wantHubURL: "https://hub.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, func(cfg *httpd.Config) {
				if tc.origin != "" {
					manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: tc.origin, InstanceID: "enrollment_join"})
					require.NoError(t, err)
					cfg.WebSessions = manager
				}
			})
			project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": tc.caps,
				"token": "join-token", "actor": "Example User", "hub_url": tc.supplied, "allow_insecure": tc.insecure,
				"allow_adoption_snapshot_authors": tc.adopt,
			}, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
			var out map[string]any
			require.NoError(t, json.Unmarshal(raw, &out))
			join, ok := out["join"].(map[string]any)
			require.True(t, ok, "project-scoped response must include join data: %s", raw)
			expectedCaps := map[string]string{"lease,pull,push": "claim,pull,push", "claim,pull": "claim,pull", "pull,push": "pull,push", "pull": "pull", "push": "push"}[tc.caps]
			assert.Equal(t, expectedCaps, out["capabilities"])
			assert.Equal(t, expectedCaps, join["capabilities"])
			assert.Equal(t, float64(project.ID), join["hub_project_id"])
			assert.Equal(t, project.UID, join["hub_project_uid"])
			assert.Equal(t, "hub-project", join["project_name"])
			assert.Equal(t, "join-token", out["token"])
			assert.Equal(t, out["token"], join["token"])
			assert.Equal(t, out["project_id"], join["hub_project_id"])
			assert.Equal(t, "Example User", join["actor"])
			assert.Equal(t, tc.adopt, join["adopt_existing"])
			assert.Equal(t, strings.Contains(tc.caps, "push"), join["push_enabled"])
			_, hasBaseline := join["baseline_through_event_id"]
			assert.True(t, hasBaseline, "zero baseline must be included")
			_, hasHorizon := join["replay_horizon_event_id"]
			assert.True(t, hasHorizon)
			assert.Equal(t, tc.wantHubURL, join["hub_url"])
			if tc.wantHubURL == "" || tc.caps == "push" {
				assert.Empty(t, join["join_command"])
			} else {
				command, ok := join["join_command"].(string)
				require.True(t, ok)
				assert.Contains(t, command, "kata federation join --project hub-project --hub-url "+tc.wantHubURL)
				assert.Contains(t, command, "--actor 'Example User'")
				assert.Equal(t, tc.insecure, strings.Contains(command, "--allow-insecure"))
				assert.Equal(t, tc.adopt, strings.Contains(command, "--adopt-existing"))
			}
			if strings.Contains(tc.caps, "lease") {
				grant, err := env.DB.AuthorizeFederationToken(t.Context(), "join-token", project.ID, "claim")
				require.NoError(t, err)
				assert.Equal(t, "claim,pull,push", grant.Capabilities)
			}
		})
	}
}

func TestFederationEnrollmentInvalidHubURLDoesNotIssueGrant(t *testing.T) {
	for _, hubURL := range []string{"file:///tmp/hub", "https://user:secret@hub.example", "https://hub.example?token=x", "https://hub.example#fragment", "https://hub.example:0", "http://hub.example"} {
		t.Run(hubURL, func(t *testing.T) {
			env := testenv.New(t)
			project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": "pull", "actor": "tester", "hub_url": hubURL,
			}, nil)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s", raw)
			grants, err := env.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			assert.Empty(t, grants)
		})
	}
}

func TestFederationEnrollmentWildcardOmitsJoinInstructions(t *testing.T) {
	env := testenv.New(t)
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": nil, "capabilities": "lease,pull", "actor": "tester", "hub_url": "https://hub.example",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "claim,pull", out["capabilities"])
	_, hasJoin := out["join"]
	assert.False(t, hasJoin)
}

// Fail the post-commit spoke-name read while retaining the real enrollment store.
type enrollmentMetadataFailureStore struct{ db.Storage }

func (s enrollmentMetadataFailureStore) ListFederationSpokeNames(context.Context) (map[string]string, error) {
	return nil, errors.New("metadata unavailable")
}

func TestFederationEnrollmentSpokeNameFailureReturnsCreatedGrant(t *testing.T) {
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.DB = enrollmentMetadataFailureStore{cfg.DB} })
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": "pull", "actor": "tester",
	}, nil)
	if assert.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw) {
		var out api.FederationEnrollmentOut
		require.NoError(t, json.Unmarshal(raw, &out))
		assert.NotEmpty(t, out.Token, "the response must return the token for the committed enrollment")
	}
	grants, err := env.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	assert.Len(t, grants, 1, "the enrollment transaction committed before optional response metadata failed")
}

func TestFederationEnrollmentRotationSpokeNameFailureReturnsCreatedGrant(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("rotation-admin-token"), func(cfg *httpd.Config) {
		cfg.DB = enrollmentMetadataFailureStore{cfg.DB}
	})
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	_, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token: "old-enrollment-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	const replacementToken = "replacement-enrollment-token" //nolint:gosec // test-only bearer token
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments/actions/rotate", map[string]any{
		"spoke_instance_uid": daemontest.FederationTestSpokeUID,
		"project_id":         project.ID,
		"capabilities":       "pull",
		"token":              replacementToken,
		"actor":              "tester",
	}, daemontest.Bearer("rotation-admin-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
	var out api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, replacementToken, out.Token)
	active, err := env.DB.AuthorizeFederationToken(t.Context(), out.Token, project.ID, "pull")
	require.NoError(t, err)
	assert.Equal(t, out.ID, active.ID)
}

func TestFederationMetadataRequiresEnabledHub(t *testing.T) {
	for _, tc := range []struct {
		name    string
		role    db.FederationRole
		enabled bool
	}{
		{name: "disabled hub", role: db.FederationRoleHub},
		{name: "spoke", role: db.FederationRoleSpoke, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
			grant, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
				Token: "metadata-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "pull", Actor: "tester",
			})
			require.NoError(t, err)
			binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
			require.NoError(t, err)
			binding.Role, binding.Enabled = tc.role, tc.enabled
			if tc.role == db.FederationRoleSpoke {
				binding.HubURL, binding.HubProjectID, binding.HubProjectUID = "https://hub.example", 42, project.UID
			}
			_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
			require.NoError(t, err)
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ProjectPath(project.ID)+"/federation/metadata", nil, daemontest.Bearer(grant.Token))
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, "%s", raw)
			resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": "pull", "actor": "tester", "hub_url": "https://hub.example",
			}, nil)
			assert.Equal(t, http.StatusConflict, resp.StatusCode, "%s", raw)
			grants, err := env.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			assert.Len(t, grants, 1, "rejected enrollment must not create a second grant")
		})
	}
}

func TestFederationEnrollmentLegacyWithoutOriginMayPrecedeEnable(t *testing.T) {
	for _, origin := range []string{"", "https://hub.example"} {
		t.Run("configured_origin="+origin, func(t *testing.T) {
			env := testenv.New(t, func(cfg *httpd.Config) {
				if origin != "" {
					manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: origin, InstanceID: "legacy_enrollment"})
					require.NoError(t, err)
					cfg.WebSessions = manager
				}
			})
			project, err := env.DB.CreateProject(t.Context(), "hub-project")
			require.NoError(t, err)
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": "pull", "actor": "tester",
			}, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
			var out api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(raw, &out))
			assert.NotEmpty(t, out.Token)
			assert.Nil(t, out.Join)
		})
	}
}

func TestFederationEnrollmentPrivateHTTPRequiresExplicitOptIn(t *testing.T) {
	for _, allowInsecure := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow_insecure=%t", allowInsecure), func(t *testing.T) {
			env := testenv.New(t)
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
			t.Setenv("KATA_ALLOW_INSECURE", "")
			project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID,
				"capabilities": "pull", "actor": "example-agent", "hub_url": "http://192.168.1.10:7777",
				"allow_insecure": allowInsecure,
			}, nil)
			if !allowInsecure {
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
				var failure struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(raw, &failure))
				assert.Contains(t, failure.Error.Message, "allow_insecure=true")
				grants, err := env.DB.ListFederationEnrollments(t.Context())
				require.NoError(t, err)
				assert.Empty(t, grants, "reject the request before issuing a durable token")
				return
			}
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
			var out api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(raw, &out))
			require.NotNil(t, out.Join)
			assert.Contains(t, out.Join.JoinCommand, "--allow-insecure")
			// Client construction validates the target without making a connection.
			_, err := federation.NewClient(t.Context(), out.Join.HubURL, out.Join.Token, clientpkg.Opts{AllowInsecure: out.Join.AllowInsecure})
			require.NoError(t, err)
		})
	}
}

// A committed ingest must publish retained transaction events even when an
// unrelated response-only event lookup would fail.
type ingestEventReadFailureStore struct{ db.Storage }

func (s ingestEventReadFailureStore) EventsByUIDs(context.Context, int64, []string) ([]db.Event, error) {
	return nil, errors.New("event lookup unavailable")
}

func TestFederationIngestRetainsCommittedEvents(t *testing.T) {
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.DB = ingestEventReadFailureStore{cfg.DB} })
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	created, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "ingest-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "push", Actor: "tester"})
	require.NoError(t, err)
	event := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/events:ingest", daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(17), event)), daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, response.StatusCode, "%s", raw)
	message := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "retained ingest event")
	require.NotNil(t, message.Event)
	require.Equal(t, event.EventUID, message.Event.UID)
}

type retainedPeerIngestEventsStore struct {
	db.Storage
	events *[]db.Event
}

func (s retainedPeerIngestEventsStore) IngestFederationEvents(_ context.Context, _ db.FederationIngestParams) (db.FederationIngestResult, error) {
	return db.FederationIngestResult{Accepted: 1, Events: *s.events}, nil
}
func TestFederationIngestPublishesCommittedPeerEvents(t *testing.T) {
	var retained []db.Event
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.DB = retainedPeerIngestEventsStore{Storage: cfg.DB, events: &retained}
	})
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	peer, err := env.DB.CreateProject(t.Context(), "peer-project")
	require.NoError(t, err)
	_, event, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: peer.ID, Title: "Peer evidence", Author: "worker"})
	require.NoError(t, err)
	retained = []db.Event{event}
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "ingest-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "push", Actor: "tester"})
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: peer.ID})
	defer sub.Unsub()
	remote := daemontest.FederationRemoteIssueCreatedEvent(t, project, daemontest.FederationTestSpokeUID)
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/events:ingest", daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, int64(17), remote)), daemontest.Bearer(enrollment.Token))
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	message := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "committed peer event")
	require.Equal(t, peer.ID, message.ProjectID)
	require.Equal(t, event.UID, message.Event.UID)
}

func TestFederationEnrollmentRequiredSigningJoinInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, supplied, external, want   string
		required, insecure, wantInsecure bool
	}{
		{"required without supplied hub URL", "", "https://daemon.example/federation", "https://daemon.example/federation", true, false, false},
		{"required with supplied hub URL", "http://127.0.0.1:7777", "https://daemon.example/federation", "https://daemon.example/federation", true, true, false},
		{"required ignores malformed hub URL", "://bad", "https://daemon.example/federation", "https://daemon.example/federation", true, true, false},
		{"optional", "http://127.0.0.1:7777", "https://daemon.example/federation", "http://127.0.0.1:7777", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, _ := testenv.FederationSigning(t, tc.external, "key-a")
			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.FederationSigningRequired = tc.required
				cfg.FederationSigning = verifier
			})
			project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, "/api/v1/federation/enrollments", map[string]any{
				"spoke_instance_uid": daemontest.FederationTestSpokeUID, "project_id": project.ID, "capabilities": "pull", "token": "join-token", "actor": "tester", "hub_url": tc.supplied, "allow_insecure": tc.insecure,
			}, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s", raw)
			var out api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(raw, &out))
			require.NotNil(t, out.Join)
			assert.Equal(t, tc.want, out.Join.HubURL)
			assert.Equal(t, tc.wantInsecure, out.Join.AllowInsecure)
			assert.Equal(t, tc.required, strings.Contains(out.Join.JoinCommand, "--signing-key-id"))
			assert.Equal(t, tc.wantInsecure, strings.Contains(out.Join.JoinCommand, "--allow-insecure"))
		})
	}
}
