package fedcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/internal/version"
)

func TestFederationJoinMetadataBusy(t *testing.T) {
	for _, tc := range []struct {
		name, body, code, message string
		recover                   bool
		attempts                  int32
	}{
		{"retry", "Rate exceeded.", "", "", true, 2},
		{"busy", "Rate exceeded.", "server_busy", "127.0.0.1 is busy", false, 1},
		{"rule", `{"error":{"code":"sibling_throttle","message":"too many siblings"}}`, "sibling_throttle", "too many siblings", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			previousTransport := http.DefaultTransport
			http.DefaultTransport = clitest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) > 1 && tc.recover {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"project_uid":"project-uid","replay_horizon_event_id":1}`)), Request: req}, nil
				}
				header := make(http.Header)
				if tc.recover {
					header.Set("Retry-After", "5")
				} else {
					header.Set("Retry-After", "60")
				}
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = previousTransport })
			var err error
			synctest.Test(t, func(t *testing.T) {
				_, err = fetchFederationJoinMetadata(t.Context(), federationJoinBundle{HubURL: "http://127.0.0.1", HubProjectID: 1, Token: "token"})
			})
			if tc.recover {
				require.NoError(t, err)
			} else {
				var cliErr *cli.Error
				require.ErrorAs(t, err, &cliErr)
				require.Equal(t, tc.code, cliErr.Code)
				require.Contains(t, cliErr.Message, tc.message)
				if tc.code == api.CodeServerBusy {
					require.Equal(t, cli.KindServerBusy, cliErr.Kind)
					require.Equal(t, cli.ExitDaemonUnavail, cliErr.ExitCode)
				}
			}
			require.Equal(t, tc.attempts, attempts.Load())
		})
	}
}

func TestFederationStatusJSONOutput(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)

	out := realdaemon.RequireCmdOutput(t, env, "--json", "federation", "status")

	var got struct {
		KataAPIVersion int `json:"kata_api_version"`
		Statuses       []struct {
			ProjectID                int64   `json:"project_id"`
			ProjectName              string  `json:"project_name"`
			Role                     string  `json:"role"`
			Enabled                  bool    `json:"enabled"`
			PushEnabled              bool    `json:"push_enabled"`
			PullCursorEventID        int64   `json:"pull_cursor_event_id"`
			PushCursorEventID        int64   `json:"push_cursor_event_id"`
			PendingPushCount         int64   `json:"pending_push_count"`
			PendingClaimCount        int64   `json:"pending_claim_count"`
			LiveClaimCount           int64   `json:"live_claim_count"`
			ActiveQuarantineCount    int64   `json:"active_quarantine_count"`
			ResetBlocker             string  `json:"reset_blocker,omitempty"`
			UnresolvedViolationCount int64   `json:"unresolved_violation_count"`
			RecentViolationCount     int64   `json:"recent_violation_count"`
			LastSuccessfulSyncAt     *string `json:"last_successful_sync_at,omitempty"`
			LastError                *string `json:"last_error,omitempty"`
		} `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, 1, got.KataAPIVersion)
	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, project.ID, status.ProjectID)
	assert.Equal(t, "spoke-cli", status.ProjectName)
	assert.Equal(t, "spoke", status.Role)
	assert.True(t, status.Enabled)
	assert.True(t, status.PushEnabled)
	assert.Equal(t, int64(12), status.PullCursorEventID)
	assert.Equal(t, int64(0), status.PushCursorEventID)
	assert.Equal(t, int64(1), status.PendingPushCount)
	assert.Equal(t, int64(1), status.PendingClaimCount)
	assert.Equal(t, int64(0), status.LiveClaimCount)
	assert.Equal(t, int64(1), status.ActiveQuarantineCount)
	assert.Equal(t, "quarantine", status.ResetBlocker)
	assert.Equal(t, int64(0), status.UnresolvedViolationCount)
	assert.Equal(t, int64(0), status.RecentViolationCount)
	require.NotNil(t, status.LastSuccessfulSyncAt)
	assert.Contains(t, *status.LastSuccessfulSyncAt, "2026-05-23T12:05:00")
	require.NotNil(t, status.LastError)
	assert.Equal(t, "hub offline", *status.LastError)
}

func TestFederationStatusProjectFilter(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	other, err := env.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: other.ID, Role: db.FederationRoleHub, HubProjectUID: other.UID, Enabled: true,
	})
	require.NoError(t, err)

	var all, scoped struct {
		Statuses []map[string]any `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal([]byte(realdaemon.RequireCmdOutput(t, env, "federation", "status", "--format", "json")), &all))
	require.Len(t, all.Statuses, 2)
	require.NoError(t, json.Unmarshal([]byte(realdaemon.RequireCmdOutput(t, env, "federation", "status", "--project", project.Name, "--format", "json")), &scoped))
	require.Len(t, scoped.Statuses, 1)
	var expected []map[string]any
	for _, status := range all.Statuses {
		if status["project_name"] == project.Name {
			expected = append(expected, status)
		}
	}
	assert.Equal(t, expected, scoped.Statuses)

	for _, mode := range []string{"human", "agent"} {
		out := realdaemon.RequireCmdOutput(t, env, "federation", "status", "--project", project.Name, "--format", mode)
		assert.Contains(t, out, project.Name)
		assert.NotContains(t, out, other.Name)
	}
	for _, mode := range []string{"json", "human", "agent"} {
		out, err := realdaemon.RunCmdOutput(t, env, "federation", "status", "--project", "missing-project", "--format", mode)
		_ = clitest.RequireCLIError(t, err, cli.ExitNotFound)
		assert.Empty(t, out)
		assert.Contains(t, err.Error(), "missing-project")
	}
	local, err := env.DB.CreateProject(t.Context(), "local-project")
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "federation", "status", "--project", local.Name)
	_ = clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, err.Error(), "no federation status for project")
}

func TestFederationStatusProjectRenamedDuringLookup(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fmt.Sprintf("/api/v1/projects/%d/federation/status", project.ID) {
			if _, err := env.DB.RenameProject(r.Context(), project.ID, "renamed-project"); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		r.Host = target.Host
		r.Header["X-Forwarded-For"] = nil
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	clientEnv := *env
	clientEnv.URL = server.URL
	out := realdaemon.RequireCmdOutput(t, &clientEnv, "federation", "status", "--project", project.Name, "--format", "json")
	var result struct {
		Statuses []struct {
			ProjectID   int64  `json:"project_id"`
			ProjectName string `json:"project_name"`
		} `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Len(t, result.Statuses, 1)
	assert.Equal(t, project.ID, result.Statuses[0].ProjectID)
	assert.Equal(t, "renamed-project", result.Statuses[0].ProjectName)
}

func TestFederationStatusProjectMember(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID, Actor: "owner", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, env.DB.RecordFederationSyncError(t.Context(), project.ID, errors.New("hub offline"), time.Now()))
	team, _, err := env.DB.CreateTeam(t.Context(), "project-team", "owner")
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(t.Context(), team.UID, "member", true, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "member-token", Actor: "member", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "member-token")
	out := realdaemon.RequireCmdOutput(t, env, "federation", "status", "--project", project.Name, "--format", "json")
	assert.Contains(t, out, project.Name)
	assert.Contains(t, out, "hub offline")
}

func TestFederationStatusProjectAnonymousReadonly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID, Actor: "owner", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, env.DB.RecordFederationSyncError(t.Context(), project.ID, errors.New("hub offline"), time.Now()))
	out := realdaemon.RequireCmdOutput(t, env, "federation", "status", "--project", project.Name)
	assert.Contains(t, out, project.Name)
	assert.Contains(t, out, "hub offline")
}

func TestFederationStatusProjectOlderDaemon(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: other.ID, Role: db.FederationRoleHub, HubProjectUID: other.UID, Enabled: true})
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.45.0"}`))
			return
		}
		r.Host = target.Host
		r.Header["X-Forwarded-For"] = nil
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	older := *env
	older.URL = server.URL
	out := realdaemon.RequireCmdOutput(t, &older, "federation", "status", "--project", project.Name, "--format", "json")
	assert.Contains(t, out, project.Name)
	assert.NotContains(t, out, other.Name)
}

func TestFederationStatusProjectVersionRouting(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		status        int
		global        bool
	}{
		{"older denied", "0.45.0", http.StatusForbidden, true},
		{"older not found", "0.45.0", http.StatusNotFound, true},
		{"current denied", "0.49.0", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var global, lookup atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]string{"api_schema_version": tc.version})
				case "/api/v1/federation/status":
					global.Add(1)
					w.WriteHeader(tc.status)
				case "/api/v1/projects/resolve":
					lookup.Add(1)
					w.WriteHeader(tc.status)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "federation", "status", "--project", "spoke-project")
			require.Error(t, err)
			var ce *cli.Error
			require.ErrorAs(t, err, &ce)
			if tc.global {
				assert.Equal(t, "daemon_api_too_old", ce.Code)
				assert.Contains(t, ce.Message, "upgrade the daemon")
			} else {
				assert.Equal(t, tc.status, ce.HTTPStatus)
			}
			assert.Equal(t, !tc.global, lookup.Load() == 1)
			assert.Equal(t, tc.global, global.Load() == 1)
		})
	}
}

type federationStatusHostAccess struct{}

func (federationStatusHostAccess) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if request.Operation.AllProjects {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{}, nil
}

func TestFederationStatusProjectHostScope(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID, Actor: "owner", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, env.DB.RecordFederationSyncError(t.Context(), project.ID, errors.New("hub offline"), time.Now()))
	daemonServer := daemon.NewServer(httpd.Config{DB: env.DB, StartedAt: time.Now(), HostAccess: federationStatusHostAccess{}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "worker"})
		daemonServer.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	host := *env
	host.URL = server.URL
	out := realdaemon.RequireCmdOutput(t, &host, "federation", "status", "--project", project.Name)
	assert.Contains(t, out, project.Name)
	assert.Contains(t, out, "hub offline")
}

func TestFederationStatusTextOutputIncludesOperatorFields(t *testing.T) {
	env, _ := setupFederationStatusCLIState(t)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "status")

	for _, want := range []string{
		"spoke-cli",
		"role: spoke",
		"enabled: true",
		"push-enabled: true",
		"pull cursor: 12",
		"push cursor: 0",
		"pending push: 1",
		"last successful sync: 2026-05-23T12:05:00Z",
		"last error: 2026-05-23T12:07:00Z hub offline",
		"live leases: 0",
		"pending leases: 1",
		"active quarantine: 1",
		"reset blocker: quarantine",
		"quarantine #",
		"unresolved violations: 0",
		"recent violations: 0",
	} {
		assert.Contains(t, out, want)
	}
}

func TestFederationStatusShowsHub(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL: "http://127.0.0.1:7373", HubProjectID: 42, Token: "spoke-token", HubCatalog: "example-hub",
	}))

	text := realdaemon.RequireCmdOutput(t, env, "federation", "status")
	assert.Contains(t, text, "  hub: http://127.0.0.1:7373\n  hub catalog: example-hub\n")

	agent := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "status")
	assert.Contains(t, agent, " hub_url=http://127.0.0.1:7373 hub_catalog=example-hub")
}

func TestFederationQuarantineListHumanAndShow(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	q, err := env.DB.ActiveFederationQuarantine(
		t.Context(), project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)

	list := realdaemon.RequireCmdOutput(t, env, "federation", "quarantine", "list")
	assert.Contains(t, list, "spoke-cli")
	assert.Contains(t, list, fmt.Sprintf("quarantine #%d", q.ID))
	assert.Contains(t, list, "push events 3-5")
	assert.Contains(t, list, "3 events")
	assert.Contains(t, list, "2026-05-23T12:08:00Z")
	assert.Contains(t, list, "hub rejected batch")

	show := realdaemon.RequireCmdOutput(t, env, "federation", "quarantine", "show", strconv.FormatInt(q.ID, 10))
	assert.Contains(t, show, "spoke-cli")
	assert.Contains(t, show, fmt.Sprintf("quarantine #%d", q.ID))
	for _, uid := range []string{"evt-3", "evt-4", "evt-5"} {
		assert.Contains(t, show, uid)
	}
}

func TestFederationQuarantineListAgentAndJSON(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	q, err := env.DB.ActiveFederationQuarantine(
		t.Context(), project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)

	agent := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "quarantine", "list")
	assert.Contains(t, agent, "OK federation-quarantine-list count=1")
	assert.Contains(t, agent,
		fmt.Sprintf("project=spoke-cli project_id=%d quarantine_id=%d direction=push first_event=3 last_event=5 event_count=3", project.ID, q.ID))
	assert.Contains(t, agent, "error=\"hub rejected batch\"")

	showAgent := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "quarantine", "show", strconv.FormatInt(q.ID, 10))
	assert.Contains(t, showAgent, fmt.Sprintf("OK federation-quarantine-show quarantine_id=%d", q.ID))
	assert.Contains(t, showAgent, "event_uid=evt-3")
	assert.Contains(t, showAgent, "event_uid=evt-4")
	assert.Contains(t, showAgent, "event_uid=evt-5")

	jsonOut := realdaemon.RequireCmdOutput(t, env, "--json", "federation", "quarantine", "list")
	var got struct {
		KataAPIVersion int `json:"kata_api_version"`
		Quarantines    []struct {
			ProjectID   int64    `json:"project_id"`
			ProjectName string   `json:"project_name"`
			ID          int64    `json:"id"`
			EventUIDs   []string `json:"event_uids"`
			Error       string   `json:"error"`
		} `json:"quarantines"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	require.Len(t, got.Quarantines, 1)
	assert.Equal(t, project.ID, got.Quarantines[0].ProjectID)
	assert.Equal(t, "spoke-cli", got.Quarantines[0].ProjectName)
	assert.Equal(t, q.ID, got.Quarantines[0].ID)
	assert.Equal(t, []string{"evt-3", "evt-4", "evt-5"}, got.Quarantines[0].EventUIDs)
	assert.Equal(t, "hub rejected batch", got.Quarantines[0].Error)
}

func TestFederationQuarantineListEmptyAndShowMissing(t *testing.T) {
	env := testenv.New(t)

	human := realdaemon.RequireCmdOutput(t, env, "federation", "quarantine", "list")
	assert.Contains(t, human, "no active federation quarantines")
	agent := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "quarantine", "list")
	assert.Equal(t, "OK federation-quarantine-list count=0\n", agent)

	_, err := realdaemon.RunCmdOutput(t, env, "federation", "quarantine", "show", "99")
	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Equal(t, "federation_quarantine_not_found", ce.Code)
}

func TestFederationStatusIncludesRecentClaimViolations(t *testing.T) {
	env, _, pid, ref := realdaemon.SetupFederatedHubIssue(t, "status violation")
	actor := "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	ctx := t.Context()
	issue, err := env.DB.IssueByShortID(ctx, pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: pid,
		IssueRef:  ref,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: clitest.CLIViolationSpokeUID,
			Holder:            "holder",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	realdaemon.IngestCLIClaimViolation(t, env, pid, issue, actor, "issue.updated", 30)

	out := realdaemon.RequireCmdOutput(t, env, "--json", "federation", "status")

	var got struct {
		Statuses []struct {
			UnresolvedViolationCount int64 `json:"unresolved_violation_count"`
			RecentViolationCount     int64 `json:"recent_violation_count"`
			RecentViolations         []struct {
				ShortID                    string    `json:"short_id"`
				OffendingEventType         string    `json:"offending_event_type"`
				OffendingOriginInstanceUID string    `json:"offending_origin_instance_uid"`
				Actor                      string    `json:"actor"`
				Reason                     string    `json:"reason"`
				At                         time.Time `json:"at"`
			} `json:"recent_violations"`
		} `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Statuses, 1)
	status := got.Statuses[0]
	assert.Equal(t, int64(1), status.UnresolvedViolationCount)
	assert.Equal(t, int64(1), status.RecentViolationCount)
	require.Len(t, status.RecentViolations, 1)
	assert.Equal(t, ref, status.RecentViolations[0].ShortID)
	assert.Equal(t, "issue.updated", status.RecentViolations[0].OffendingEventType)
	assert.Equal(t, clitest.CLIViolationSpokeUID, status.RecentViolations[0].OffendingOriginInstanceUID)
	assert.Equal(t, actor, status.RecentViolations[0].Actor)
	assert.Equal(t, "uncovered_work", status.RecentViolations[0].Reason)
	assert.False(t, status.RecentViolations[0].At.IsZero())

	text := realdaemon.RequireCmdOutput(t, env, "federation", "status")
	assert.Contains(t, text, "unresolved violations: 1")
	assert.Contains(t, text, "recent violations: 1")
	assert.Contains(t, text, ref+" issue.updated by Ana on spoke "+clitest.CLIViolationSpokeUID)
	assert.NotContains(t, text, "member:")
	agent := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "status")
	assert.Contains(t, agent, "actor=Ana")
	assert.NotContains(t, agent, "member:")
}

func TestFederationQuarantineSkipCLI(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	ctx := t.Context()
	other, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	pending, err := env.DB.PendingFederationPushEvents(ctx, project.ID, env.DB.InstanceUID(), 0, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	q, err := env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush,
		FirstEventID: pending[0].ID, LastEventID: pending[0].ID, EventUIDs: []string{pending[0].UID}, Error: "refused",
	})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "quarantine", "skip", strconv.FormatInt(q.ID, 10),
		"--confirm", "SKIP FEDERATION BATCH "+strconv.FormatInt(q.ID, 10),
		"--reason", "operator accepted skip")

	assert.Contains(t, out, fmt.Sprintf("quarantine #%d skipped", q.ID))
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, q.LastEventID, binding.PushCursorEventID)
	active, err := env.DB.ActiveFederationQuarantinesByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, other.ID, active[0].ID)
}

func TestFederationQuarantineSkipCLIAgentMode(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	ctx := t.Context()
	q, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "quarantine", "skip", strconv.FormatInt(q.ID, 10),
		"--confirm", "SKIP FEDERATION BATCH "+strconv.FormatInt(q.ID, 10),
		"--reason", "operator accepted skip")

	assert.Equal(t, fmt.Sprintf("OK federation-quarantine-skip id=%d\n", q.ID), out)
}

func TestFederationQuarantineRetryCLI(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	ctx := t.Context()
	q, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "quarantine", "retry", strconv.FormatInt(q.ID, 10),
		"--confirm", "RETRY FEDERATION BATCH "+strconv.FormatInt(q.ID, 10),
		"--reason", "hub upgraded")

	assert.Contains(t, out, fmt.Sprintf("quarantine #%d released for retry", q.ID))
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

func TestFederationQuarantineRetryCLIAgentMode(t *testing.T) {
	env, project := setupFederationStatusCLIState(t)
	ctx := t.Context()
	q, err := env.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "quarantine", "retry", strconv.FormatInt(q.ID, 10),
		"--confirm", "RETRY FEDERATION BATCH "+strconv.FormatInt(q.ID, 10),
		"--reason", "hub upgraded")

	assert.Equal(t, fmt.Sprintf("OK federation-quarantine-retry id=%d\n", q.ID), out)
}

func TestFederationHelpIsVisible(t *testing.T) {
	rootHelp := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--help"))
	assert.Contains(t, strings.ToLower(rootHelp), "federation")

	out, err := realdaemon.RunCmdOutput(t, nil, "federation", "--help")
	require.NoError(t, err)
	assert.Contains(t, out, "status")
	assert.Contains(t, out, "identity")
	assert.Contains(t, out, "enable")
	assert.Contains(t, out, "enroll")
	assert.Contains(t, out, "enrollments")
	assert.Contains(t, out, "join")
	assert.Contains(t, out, "leave")
	assert.Contains(t, out, "revoke")
	assert.NotContains(t, out, "rewrite-author")
}

func TestFederationIdentityCLIShowsInstanceUID(t *testing.T) {
	env := testenv.New(t)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "identity")

	assert.Contains(t, out, "instance: "+env.DB.InstanceUID())
}

func TestFederationEnableCLIEnablesWorkspaceProject(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)

	out := realdaemon.RunCLI(t, env, dir, "federation", "enable")

	assert.Contains(t, out, "enabled federation for kata")
	binding, err := env.DB.FederationBindingByProject(t.Context(), pid)
	require.NoError(t, err)
	assert.Equal(t, db.FederationRoleHub, binding.Role)
}

func TestFederationEnableCLIResolvesExplicitProjectFlag(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "fedlab")
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "enable", "--project", "fedlab")

	assert.Contains(t, out, "enabled federation for fedlab")
	binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, db.FederationRoleHub, binding.Role)
}

func TestFederationEnableCLIRequiresExactProjectFlagName(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "team/hub-project")
	require.NoError(t, err)

	_, _, err = realdaemon.RunCmdCapture(t, env, "federation", "enable", "--project", "hub-project")

	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, ce.Message, "project hub-project is not registered")
	_, err = env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnableCLIDoesNotCreateProjectFromProjectFlag(t *testing.T) {
	env := testenv.New(t)

	_, _, err := realdaemon.RunCmdCapture(t, env, "federation", "enable", "--project", "missing-project")

	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, ce.Message, "project missing-project is not registered")
	_, err = env.DB.ProjectByName(t.Context(), "missing-project")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnableCLIRejectsSpokeProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7787",
		HubProjectID:         42,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EG",
		ReplayHorizonEventID: 7,
		Enabled:              true,
	})
	require.NoError(t, err)

	_, err = realdaemon.RunCmdOutput(t, env, "federation", "enable", "--project", "spoke")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "spoke")
}

func TestFederationEnrollCLIPrintsJoinCommand(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.RunCLI(t, env, dir, "federation", "enable")
	spokeUID := env.DB.InstanceUID()
	savedArgs := os.Args
	os.Args = []string{"/opt/kata-fedlab"}
	t.Cleanup(func() { os.Args = savedArgs })

	out := realdaemon.RunCLI(t, env, dir, "federation", "enroll",
		"--spoke-instance", spokeUID,
		"--hub-url", env.URL,
		"--actor", "wesm")

	assert.Contains(t, out, "enrolled "+spokeUID+" for kata")
	assert.Contains(t, out, "kata-fedlab federation join")
	assert.NotContains(t, out, "/opt/kata-fedlab federation join")
	assert.NotContains(t, out, "join: kata federation join")
	assert.Contains(t, out, "--hub-url "+env.URL)
	assert.Contains(t, out, "--hub-project-id "+strconv.FormatInt(pid, 10))
	assert.Contains(t, out, "--project kata")
	assert.Contains(t, out, "--actor wesm")
	assert.Contains(t, out, "--push")
	// The single-daemon setup makes the spoke project the hub project itself
	// (same UID), which is the rejoin shape: no adoption is auto-marked.
	assert.NotContains(t, out, "--adopt-existing")
	assert.Contains(t, out, "--token ")
}

func writeHubAdminCatalogEntry(t *testing.T, home, hubURL, token string) {
	t.Helper()
	body := fmt.Sprintf("[[daemon]]\nname = \"hub-admin\"\nurl = %q\ntoken = %q\n", hubURL, token)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600))
}

func TestFederationEnrollCLIUsesHubURLForEnrollmentAndDefaultDaemonForAdoption(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	ctx := t.Context()
	spokeProject, err := spoke.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	spokeUID := spoke.DB.InstanceUID()

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spokeUID,
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "wesm",
	})
	cmd.SetContext(clitest.ContextWithBaseURL(ctx, spoke.URL))

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "--hub-url "+hub.URL)
	assert.Contains(t, out, "--adopt-existing")

	hubProject, err := hub.DB.ProjectByName(ctx, "fedlab")
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	assert.Equal(t, db.FederationRoleHub, hubBinding.Role)
	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NotNil(t, enrollments[0].ProjectID)
	assert.Equal(t, hubProject.ID, *enrollments[0].ProjectID)
	assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)

	_, err = spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnrollCLIExplicitHubTokenIgnoresBrokenLocalAuthFile(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	testenv.New(t)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", filepath.Join(t.TempDir(), "missing-local-token"))

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", "01HZZZZZZZZZZZZZZZZZZZZZ01",
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--capabilities", "pull",
		"--actor", "operator",
	})

	err := cmd.Execute()
	require.NoError(t, err)

	enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
}

func TestFederationEnrollCLIUsesCatalogTokenWhenLocalAuthFileIsBroken(t *testing.T) {
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	localTokenFile := filepath.Join(t.TempDir(), "missing-local-token")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", localTokenFile)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	configBody := fmt.Sprintf(`[auth]
token_file = %q
trust_private_network = true

[[daemon]]
name = "hub"
url = %q
token = "hub-token"
`, localTokenFile, hub.URL)
	require.NoError(t, os.WriteFile(filepath.Join(spoke.Home, "config.toml"), []byte(configBody), 0o600))

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", "01HZZZZZZZZZZZZZZZZZZZZZ01",
		"--hub-url", hub.URL,
		"--capabilities", "pull",
		"--actor", "operator",
	})

	require.NoError(t, cmd.Execute())
	enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
}

func TestFederationEnrollCLIUsesKATAServerAsSpokeForAdoption(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	t.Setenv("KATA_SERVER", spoke.URL)
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "wesm",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "--hub-url "+hub.URL)
	assert.Contains(t, out, "--adopt-existing")

	hubProject, err := hub.DB.ProjectByName(ctx, "fedlab")
	require.NoError(t, err)
	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NotNil(t, enrollments[0].ProjectID)
	assert.Equal(t, hubProject.ID, *enrollments[0].ProjectID)
	assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

func TestFederationEnrollCLIUsesNamedSpokeCatalogAuthForAdoption(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	spoke := testenv.New(t, testenv.WithAuthToken("spoke-token"))
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(hub.Home, "config.toml"), []byte(fmt.Sprintf(`
[[daemon]]
name = "spoke"
url = %q
token = "spoke-token"
[[daemon]]
name = "hub-admin"
url = %q
token = "hub-token"
`, spoke.URL, hub.URL)), 0o600))

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--daemon", "spoke",
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "wesm",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "--hub-url "+hub.URL)
	assert.Contains(t, out, "--adopt-existing")

	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

func TestFederationEnrollCLIExplicitDaemonResolutionFailureErrors(t *testing.T) {
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	writeHubAdminCatalogEntry(t, hub.Home, hub.URL, "hub-token")
	ctx := t.Context()
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--daemon", "missing-spoke",
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", "01HZNQ7VFPK1XGD8R5MABCD4EF",
		"--hub-url", hub.URL,
		"--actor", "operator",
	})

	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-spoke")
	enrollments, listErr := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, listErr)
	assert.Empty(t, enrollments)
}

func TestFederationEnrollCLILocalProfileFailureStopsBeforeEnrollment(t *testing.T) {
	for _, tc := range []struct {
		name          string
		workspaceBind bool
	}{
		{name: "workspace-selected profile", workspaceBind: true},
		{name: "active profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
			clientHome := t.TempDir()
			profileHome := filepath.Join(t.TempDir(), "missing-profile-home")
			workspace := t.TempDir()
			const spokeUID = "01HZZZZZZZZZZZZZZZZZZZZZ01"

			t.Setenv("KATA_HOME", clientHome)
			t.Setenv("KATA_DB", "")
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_AUTH_TOKEN", "hub-token")
			configBody := fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
[[daemon]]
name = "hub-admin"
url = %q
token = "hub-token"
`, profileHome, spokeUID, hub.URL)
			if !tc.workspaceBind {
				configBody = "active_daemon = \"work\"\n" + configBody
			}
			require.NoError(t, os.WriteFile(filepath.Join(clientHome, "config.toml"), []byte(configBody), 0o600))
			if tc.workspaceBind {
				t.Chdir(workspace)
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte("version = 1\n[server]\ndaemon = \"work\"\n"), 0o600))
			} else {
				t.Chdir(workspace)
			}

			cmd := clitest.NewRootCmd()
			cmd.SetArgs([]string{
				"--project", "spoke-project",
				"federation", "enroll",
				"--spoke-instance", spokeUID,
				"--hub-url", hub.URL,
				"--actor", "operator",
			})

			err := cmd.Execute()

			require.Error(t, err)
			assert.Contains(t, err.Error(), "local profile storage unavailable")
			enrollments, listErr := hub.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, listErr)
			assert.Empty(t, enrollments)
			_, projectErr := hub.DB.ProjectByName(t.Context(), "spoke-project")
			assert.ErrorIs(t, projectErr, db.ErrNotFound)
		})
	}
}

func TestFederationEnrollCLIActiveLegacyLocalUsesSelectedSpokeToken(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			if network == "unix" && runtime.GOOS == "windows" {
				t.Skip("Unix runtime fixture is unsupported on Windows")
			}
			t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
			clitest.ResetFlags(t)
			cli.Flags.Workspace = t.TempDir()
			hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
			const spokeUID = "01HZZZZZZZZZZZZZZZZZZZZZ01"
			var apiAuthorizations []string
			var authMu sync.Mutex
			spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/ping" {
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
					return
				}
				authMu.Lock()
				apiAuthorizations = append(apiAuthorizations, r.Header.Get("Authorization"))
				authMu.Unlock()
				if r.Header.Get("Authorization") != "Bearer spoke-token" {
					http.Error(w, "wrong selected spoke credential", http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/v1/instance":
					_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, spokeUID)
				case "/api/v1/projects":
					_, _ = fmt.Fprint(w, `{"projects":[{"name":"spoke-project","uid":"01HZZZZZZZZZZZZZZZZZZZZZ02"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer spoke.Close()

			clientHome := t.TempDir()
			t.Setenv("KATA_HOME", clientHome)
			t.Setenv("KATA_DB", filepath.Join(clientHome, "kata.db"))
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_AUTH_TOKEN", "hub-token")
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "1")
			require.NoError(t, os.WriteFile(filepath.Join(clientHome, "config.toml"), []byte(`active_daemon = "spoke"
[[daemon]]
name = "spoke"
local = true
token = "spoke-token"
[[daemon]]
name = "hub-admin"
url = "`+hub.URL+`"
token = "hub-token"
`), 0600))
			address := strings.TrimPrefix(spoke.URL, "http://")
			if network == "unix" {
				socket, _ := realdaemon.UnixConsumerEndpoint(t, spoke.URL)
				address = "unix://" + socket
			}
			require.NoError(t, clitest.WriteRuntimeFor(clientHome, address))

			cmd := clitest.NewRootCmd()
			var output strings.Builder
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{
				"--project", "spoke-project",
				"federation", "enroll",
				"--spoke-instance", spokeUID,
				"--hub-url", hub.URL,
				"--hub-token-env", "EXAMPLE_HUB_TOKEN",
				"--actor", "operator",
			})
			err := cmd.Execute()

			require.NoError(t, err)
			assert.Contains(t, output.String(), "--adopt-existing")
			authMu.Lock()
			defer authMu.Unlock()
			require.NotEmpty(t, apiAuthorizations, "the active spoke must be probed")
			for _, authorization := range apiAuthorizations {
				assert.Equal(t, "Bearer spoke-token", authorization)
				assert.NotEqual(t, "Bearer hub-token", authorization, "the hub credential must not reach the spoke")
			}
			enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			require.Len(t, enrollments, 1)
			assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors, "the selected spoke credential should permit project adoption detection")
		})
	}
}

func TestFederationEnrollCLIKATAServerSpokeAuthFailureErrors(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	spoke := testenv.New(t, testenv.WithAuthToken("spoke-token"))
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	t.Setenv("KATA_SERVER", spoke.URL)
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "operator",
	})

	err = cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Authorization bearer required")
	_, projectErr := hub.DB.ProjectByName(ctx, "fedlab")
	assert.ErrorIs(t, projectErr, db.ErrNotFound)
	enrollments, listErr := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, listErr)
	assert.Empty(t, enrollments)
}

func TestFederationEnrollCLISameNameAutoAdoptionRequiresMatchingSpokeInstance(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	t.Setenv("KATA_SERVER", spoke.URL)
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	otherSpokeUID, err := katauid.New()
	require.NoError(t, err)
	require.NotEqual(t, spoke.DB.InstanceUID(), otherSpokeUID)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", otherSpokeUID,
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "operator",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.NotContains(t, out, "--adopt-existing")

	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	assert.False(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

func TestFederationEnrollCLIAutoAdoptionRequiresExactSpokeProjectName(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	t.Setenv("KATA_SERVER", spoke.URL)
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "workspace:fedlab")
	require.NoError(t, err)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "operator",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.NotContains(t, out, "--adopt-existing")

	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	assert.False(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

func TestFederationEnrollCLIExplicitAdoptExistingMarksEnrollmentWithoutSameNameSpokeProject(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	t.Setenv("KATA_SERVER", spoke.URL)
	ctx := t.Context()
	_, err := spoke.DB.CreateProject(ctx, "local-project")
	require.NoError(t, err)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "hub-project",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "wesm",
		"--adopt-existing",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "--project hub-project")
	assert.Contains(t, out, "--adopt-existing")

	hubProject, err := hub.DB.ProjectByName(ctx, "hub-project")
	require.NoError(t, err)
	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NotNil(t, enrollments[0].ProjectID)
	assert.Equal(t, hubProject.ID, *enrollments[0].ProjectID)
	assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

func TestFederationEnrollCLIAdoptExistingRequiresPushCapability(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	t.Setenv("KATA_SERVER", spoke.URL)
	cmd := clitest.NewRootCmd()
	cmd.SetArgs([]string{
		"--project", "hub-project",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--actor", "wesm",
		"--capabilities", "pull",
		"--adopt-existing",
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
	})

	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--adopt-existing requires push capability")
}

func TestFederationEnrollCLICreatesMissingProjectFromProjectFlag(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	spokeUID := "01HZNQ7VFPK1XGD8R5MABCD4EF"

	out := realdaemon.RunCLI(t, env, dir,
		"--project", "new-hub-project",
		"federation", "enroll",
		"--spoke-instance", spokeUID,
		"--hub-url", env.URL,
		"--actor", "wesm")

	assert.Contains(t, out, "enrolled "+spokeUID+" for new-hub-project")
	assert.Contains(t, out, "--project new-hub-project")
	project, err := env.DB.ProjectByName(t.Context(), "new-hub-project")
	require.NoError(t, err)
	binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, db.FederationRoleHub, binding.Role)
	enrollments, err := env.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	require.NotNil(t, enrollments[0].ProjectID)
	assert.Equal(t, project.ID, *enrollments[0].ProjectID)
	assert.Equal(t, "wesm", enrollments[0].Actor)
}

func TestFederationEnrollHTTPClientRequiresExplicitAllowInsecureForPlaintextHostname(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")

	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	client, _, err := federationEnrollHTTPClientPolicy(t.Context(), "http://hub.internal:7787", false, "EXAMPLE_HUB_TOKEN")

	require.Error(t, err)
	assert.Nil(t, client)
	assert.Contains(t, err.Error(), "refusing to attach bearer token")
}

func TestFederationEnrollHTTPClientDoesNotSendLocalFileTokenToHub(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	require.NoError(t, os.Unsetenv("KATA_AUTH_TOKEN_FILE"))
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	tokenFile := filepath.Join(home, "local-token")
	clitest.WritePrivateCredentialFixture(t, tokenFile, "local-token-fixture\n")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(fmt.Sprintf("[auth]\ntoken_file = %q\n", tokenFile)), 0o600))

	var gotAuthorization string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hub.Close)

	client, err := federationEnrollHTTPClient(t.Context(), hub.URL, false)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL+"/probe", nil)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()

	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	assert.Empty(t, gotAuthorization)
}

func TestFederationEnrollCLIUsesHubTokenEnv(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspaceOptions(t, testenv.WithAuthToken("hub-admin-fixture"))
	t.Setenv("KATA_AUTH_TOKEN", "local-daemon-fixture")
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-admin-fixture")

	_, err := realdaemon.RunCLICapture(t, env, dir,
		"federation", "enroll",
		"--project", "hub-project",
		"--spoke-instance", "01HZNQ7VFPK1XGD8R5MABCD4EF",
		"--hub-url", env.URL,
		"--capabilities", "pull",
		"--actor", "example-actor",
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--allow-insecure")
	require.NoError(t, err)
}

func TestFederationEnrollCLIExplicitAllowInsecurePrintsJoinFlag(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	spokeUID := "01HZNQ7VFPK1XGD8R5MABCD4EF"

	out := realdaemon.RunCLI(t, env, dir,
		"federation", "enroll",
		"--spoke-instance", spokeUID,
		"--hub-url", env.URL,
		"--actor", "wesm",
		"--allow-insecure")

	assert.Contains(t, out, "--allow-insecure")
}

func TestFederationEnrollCLIPlaintextBearerErrorMentionsAllowInsecure(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")

	_, err := realdaemon.RunCLICapture(t, env, dir,
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", "01HZNQ7VFPK1XGD8R5MABCD4EF",
		"--hub-url", "http://8.8.8.8:7787",
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "wesm")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to attach bearer token")
	assert.Contains(t, err.Error(), "--allow-insecure")
}

func TestFederationEnrollHTTPClientAllowsExplicitInsecurePlaintext(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	client, _, err := federationEnrollHTTPClientPolicy(t.Context(), "http://8.8.8.8:7787", true, "EXAMPLE_HUB_TOKEN")

	require.NoError(t, err)
	require.NotNil(t, client)
}

func TestFederationEnrollHTTPClientNeverReplaysExplicitTokenCrossOrigin(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "")
	const enrollmentToken = "explicit-enrollment-secret"

	for _, status := range []int{
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var (
				mu             sync.Mutex
				targetRequests int
				targetBodies   []string
			)
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				mu.Lock()
				targetRequests++
				targetBodies = append(targetBodies, string(body))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(target.Close)

			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, status) //nolint:gosec // test server intentionally redirects only to another local test server.
			}))
			t.Cleanup(source.Close)

			client, err := federationEnrollHTTPClient(t.Context(), source.URL, true)
			require.NoError(t, err)
			_, _, err = clitest.HTTPDoJSON(
				t.Context(),
				client,
				http.MethodPost,
				source.URL+"/api/v1/federation/enrollments",
				map[string]any{"token": enrollmentToken},
			)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), enrollmentToken)

			mu.Lock()
			defer mu.Unlock()
			assert.Zero(t, targetRequests)
			assert.Empty(t, targetBodies)
		})
	}
}

func TestFederationEnrollHTTPClientFollowsSameOriginRedirect(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "")
	const enrollmentToken = "explicit-enrollment-secret"

	var redirectedBody struct {
		Token string `json:"token"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/federation/enrollments":
			http.Redirect(w, r, "/redirected-enrollment", http.StatusTemporaryRedirect)
		case "/redirected-enrollment":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&redirectedBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":71}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client, err := federationEnrollHTTPClient(t.Context(), server.URL, true)
	require.NoError(t, err)
	status, _, err := clitest.HTTPDoJSON(
		t.Context(),
		client,
		http.MethodPost,
		server.URL+"/api/v1/federation/enrollments",
		map[string]any{"token": enrollmentToken},
	)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, enrollmentToken, redirectedBody.Token)
}

func TestFederationJoinEnrollmentBodyNeverCrossesRedirectOrigin(t *testing.T) {
	for _, status := range []int{
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			testenv.New(t)
			var targetRequests atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(
				w http.ResponseWriter, _ *http.Request,
			) {
				targetRequests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer target.Close()
			source := httptest.NewServer(http.HandlerFunc(func(
				w http.ResponseWriter, r *http.Request,
			) {
				if r.URL.Path == "/api/v1/ping" {
					_, _ = io.WriteString(
						w, `{"ok":true,"service":"kata","version":"test"}`,
					)
					return
				}
				http.Redirect(w, r, target.URL+r.URL.Path, status) //nolint:gosec // Test server intentionally redirects only to another local test server.
			}))
			defer source.Close()
			t.Setenv("KATA_SERVER", source.URL)

			_, err := realdaemon.RunCmdOutput(t, nil, "federation", "join",
				"--project", "spoke-project",
				"--hub-url", "https://daemon.example/hub",
				"--hub-project-id", "42",
				"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
				"--replay-horizon", "7",
				"--token", "planted-enrollment-token",
				"--actor", "user-a",
				"--push")

			require.Error(t, err)
			assert.Zero(t, targetRequests.Load())
			assert.NotContains(t, err.Error(), "planted-enrollment-token")
		})
	}
}

func TestResolveFederationProjectUsesProvidedClientForWorkspaceResolution(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	cli.Flags.Workspace = t.TempDir()
	baseURL := "http://hub.internal:7777"
	called := false
	client := &http.Client{Transport: clitest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, baseURL+"/api/v1/projects/resolve", req.URL.String())
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(
				`{"project":{"id":42,"name":"spoke-project"},"workspace_root":""}`)),
			Request: req,
		}, nil
	})}

	project, err := resolveFederationProject(nil,
		cli.DaemonAPI{Ctx: t.Context(), BaseURL: baseURL, Client: client}, nil, false, "")

	require.NoError(t, err)
	assert.True(t, called)
	assert.Equal(t, cli.ProjectRef{ID: 42, Name: "spoke-project"}, project)
}

func TestFederationSpokeProjectExistsDoesNotAttachHubTokenToSpokeProbe(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	var seenAuth []string
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
		case "/api/v1/projects":
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"fedlab"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(spoke.Close)

	exists := federationSpokeProjectExists(clitest.ContextWithBaseURL(t.Context(), spoke.URL), "fedlab", "")

	require.True(t, exists)
	require.NotEmpty(t, seenAuth)
	assert.Equal(t, []string{""}, seenAuth)
}

func TestFederationSpokeHTTPClientDoesNotUseKATAServerGlobalAuth(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	var gotAuth string
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
		case "/probe":
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(spoke.Close)
	t.Setenv("KATA_SERVER", spoke.URL)

	hc, err := federationSpokeHTTPClient(t.Context(), spoke.URL)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, spoke.URL+"/probe", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Empty(t, gotAuth)
}

func TestFederationSpokePreflightBusy(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	cli.Flags.Daemon = "spoke"
	var calls atomic.Int32
	previousTransport := http.DefaultTransport
	http.DefaultTransport = clitest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Empty(t, r.Header.Get("Authorization"))
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"5"}}, Body: io.NopCloser(strings.NewReader("Rate exceeded")), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"instance_uid":"01HZZZZZZZZZZZZZZZZZZZZZ01"}`)), Request: r}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[[daemon]]\nname = %q\nurl = %q\n", "spoke", "http://127.0.0.1")), 0o600))
	synctest.Test(t, func(t *testing.T) {
		err := federationSpokeProbePreflight(t.Context(), "01HZZZZZZZZZZZZZZZZZZZZZ01")
		require.NoError(t, err)
	})
	require.Equal(t, int32(2), calls.Load())
}

func TestFederationSpokeHTTPClientDoesNotUseNamedDaemonGlobalAuthFallback(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "env-token")
	cli.Flags.Daemon = "spoke"
	var gotAuth string
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(spoke.Close)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "spoke"
url = "`+spoke.URL+`"
`), 0o600))

	hc, err := federationSpokeHTTPClient(t.Context(), spoke.URL)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, spoke.URL+"/probe", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Empty(t, gotAuth)
}

func TestFederationSpokeHTTPClientNamedTokenlessHonorsTrustPrivateNetwork(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	cli.Flags.Daemon = "spoke"
	baseURL := "http://100.64.0.5:7373"
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
trust_private_network = true

[[daemon]]
name = "spoke"
url = "`+baseURL+`"
`), 0o600))

	hc, err := federationSpokeHTTPClient(t.Context(), baseURL)

	require.NoError(t, err)
	assert.NotNil(t, hc)
}

func TestFederationImplicitSpokeTargetAuthMatchingServerPreservesTrust(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
	}))
	t.Cleanup(spoke.Close)
	t.Setenv("KATA_SERVER", spoke.URL)

	auth, err := federationImplicitSpokeTargetAuth(t.Context(), spoke.URL)
	require.NoError(t, err)
	assert.Empty(t, auth.Token)
	assert.True(t, auth.TrustPrivateNetwork)
	assert.False(t, auth.AllowInsecure)

	// Exercise the actual D2 construction boundary: the preserved global trust
	// must make a tokenless plaintext private-IP target legal.
	hc, err := clientpkg.NewHTTPClientForTarget(t.Context(), "http://100.64.0.5:7373", auth, clientpkg.Opts{})
	require.NoError(t, err)
	assert.NotNil(t, hc)
}

func TestFederationImplicitSpokeTargetAuthMatchingLocalConfigPreservesPolicy(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
trust_private_network = true
`), 0o600))
	workspace := t.TempDir()
	cli.Flags.Workspace = workspace
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte(
		"version = 1\n\n[project]\nidentity = \"example.test/spoke-project\"\nname = \"spoke-project\"\n",
	), 0o600))
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
	}))
	t.Cleanup(spoke.Close)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte(
		"version = 1\n\n[server]\nurl = \""+spoke.URL+"\"\nallow_insecure = true\n",
	), 0o600))

	auth, err := federationImplicitSpokeTargetAuth(t.Context(), spoke.URL)

	require.NoError(t, err)
	assert.Empty(t, auth.Token)
	assert.True(t, auth.TrustPrivateNetwork)
	assert.True(t, auth.AllowInsecure)
}

func TestFederationImplicitSpokeTargetAuthMismatchDoesNotResolveActiveTokenEnv(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_UNRELATED_TOKEN", "")
	active := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
	}))
	t.Cleanup(active.Close)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
active_daemon = "unrelated"

[auth]
trust_private_network = true

[[daemon]]
name = "unrelated"
url = "`+active.URL+`"
token_env = "KATA_UNRELATED_TOKEN"
`), 0o600))

	auth, err := federationImplicitSpokeTargetAuth(t.Context(), "http://127.0.0.1:27123")

	require.NoError(t, err)
	assert.Empty(t, auth.Token)
	assert.True(t, auth.TrustPrivateNetwork)
	assert.False(t, auth.AllowInsecure)
}

func TestFederationSpokeHTTPClientNamedDaemonTokenEnvHonorsTrustPrivateNetwork(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SPOKE_TOKEN", "spoke-token")
	cli.Flags.Daemon = "spoke"
	baseURL := "http://100.64.0.5:7373"
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[auth]
trust_private_network = true

[[daemon]]
name = "spoke"
url = "`+baseURL+`"
token_env = "KATA_SPOKE_TOKEN"
`), 0o600))

	hc, err := federationSpokeHTTPClient(t.Context(), baseURL)

	require.NoError(t, err)
	assert.NotNil(t, hc)
}

func TestFederationSpokeProjectExistsUsesReadonlyGETProbe(t *testing.T) {
	spokeUID := "01HZNQ7VFPK1XGD8R5MABCD4EF"
	var seenMethods []string
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethods = append(seenMethods, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet {
			http.Error(w, "readonly", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
		case "/api/v1/instance":
			_, _ = w.Write([]byte(`{"instance_uid":"` + spokeUID + `"}`))
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"fedlab"},{"id":2,"name":"workspace:other"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(spoke.Close)

	exists := federationSpokeProjectExists(clitest.ContextWithBaseURL(t.Context(), spoke.URL), "fedlab", spokeUID)

	require.True(t, exists)
	assert.Equal(t, []string{
		"GET /api/v1/instance",
		"GET /api/v1/projects",
	}, seenMethods)
}

func TestFederationEnrollCLIRequiresPullCapabilityForJoinCommand(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)

	_, err := realdaemon.RunCLICapture(t, env, dir, "federation", "enroll",
		"--spoke-instance", "01HZNQ7VFPK1XGD8R5MABCD4EF",
		"--hub-url", "http://127.0.0.1:7787",
		"--capabilities", "lease")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pull")
}

func TestFederationEnrollCLIUsesResolvedActorWhenAutoEnabling(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)

	realdaemon.RunCLI(t, env, dir, "--as", "alice", "federation", "enroll",
		"--spoke-instance", "01HZNQ7VFPK1XGD8R5MABCD4EF",
		"--hub-url", env.URL,
		"--actor", "alice")

	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		ProjectID: pid,
		Limit:     100,
	})
	require.NoError(t, err)
	for _, event := range events {
		if event.Type == "project.federation_enabled" {
			assert.Equal(t, "alice", event.Actor)
			return
		}
	}
	t.Fatal("project.federation_enabled event not found")
}

func TestFederationJoinCLIRequiresPullCapability(t *testing.T) {
	env := testenv.New(t)

	_, err := realdaemon.RunCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://127.0.0.1:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
		"--replay-horizon", "7",
		"--token", "join-token",
		"--actor", "tester",
		"--capabilities", "lease")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pull")
}

func TestFederationJoinCLIRequiresPushCapabilityWhenPushEnabled(t *testing.T) {
	env := testenv.New(t)

	_, err := realdaemon.RunCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://127.0.0.1:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
		"--replay-horizon", "7",
		"--token", "join-token",
		"--actor", "tester",
		"--capabilities", "pull,lease",
		"--push")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "push")
}

func TestFederationJoinCLIAdoptExistingRequiresPush(t *testing.T) {
	env := testenv.New(t)

	_, err := realdaemon.RunCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://127.0.0.1:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
		"--replay-horizon", "7",
		"--token", "join-token",
		"--actor", "tester",
		"--adopt-existing")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--adopt-existing requires --push")
}

func TestFederationJoinCLIAdoptExistingRequiresPushCapability(t *testing.T) {
	env := testenv.New(t)

	_, err := realdaemon.RunCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://127.0.0.1:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
		"--replay-horizon", "7",
		"--token", "join-token",
		"--actor", "tester",
		"--adopt-existing",
		"--push",
		"--capabilities", "pull,lease")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "push")
}

func TestFederationJoinCLICreatesPushEnabledReplicaAndCredential(t *testing.T) {
	env := testenv.New(t)
	hubProjectUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"

	out := realdaemon.RequireCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://100.64.0.5:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", hubProjectUID,
		"--replay-horizon", "7",
		"--baseline-through", "9",
		"--token", "join-token",
		"--actor", "wesm",
		"--push")

	assert.Contains(t, out, "joined federation project fedlab")
	project, err := env.DB.ProjectByUID(t.Context(), hubProjectUID)
	require.NoError(t, err)
	assert.Equal(t, "fedlab", project.Name)
	binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, db.FederationRoleSpoke, binding.Role)
	assert.True(t, binding.PushEnabled)
	assert.Equal(t, "wesm", binding.Actor)
	assert.Equal(t, int64(42), binding.HubProjectID)
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "join-token", creds.Projects[project.UID].Token)
	assert.Equal(t, "claim,pull,push", creds.Projects[project.UID].Capabilities)
	assert.Equal(t, "wesm", creds.Projects[project.UID].Actor)
}

func TestFederationJoinCLIPersistsAllowInsecureCredential(t *testing.T) {
	env := testenv.New(t)
	hubProjectUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"

	out := realdaemon.RequireCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://tailnet-hub.internal:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", hubProjectUID,
		"--replay-horizon", "7",
		"--token", "join-token",
		"--actor", "wesm",
		"--allow-insecure")

	assert.Contains(t, out, "joined federation project fedlab")
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	got := creds.Projects[hubProjectUID]
	assert.Equal(t, "http://tailnet-hub.internal:7787", got.HubURL)
	assert.True(t, got.AllowInsecure)
}

func TestHydrateFederationJoinMetadataAllowsPlaintextHostnameWithOptIn(t *testing.T) {
	orig := fetchFederationJoinMetadata
	t.Cleanup(func() { fetchFederationJoinMetadata = orig })
	fetchFederationJoinMetadata = func(_ context.Context, bundle federationJoinBundle) (api.ProjectFederationBody, error) {
		assert.Equal(t, "http://tailnet-hub.internal:7787", bundle.HubURL)
		assert.Equal(t, int64(42), bundle.HubProjectID)
		assert.Equal(t, "join-token", bundle.Token)
		assert.True(t, bundle.AllowInsecure)
		return api.ProjectFederationBody{
			ProjectID:              42,
			ProjectUID:             "01HZNQ7VFPK1XGD8R5MABCD4EG",
			ProjectName:            "fedlab",
			ReplayHorizonEventID:   7,
			BaselineThroughEventID: 9,
		}, nil
	}

	bundle := federationJoinBundle{
		HubURL:        "http://tailnet-hub.internal:7787",
		HubProjectID:  42,
		Token:         "join-token",
		AllowInsecure: true,
	}
	err := hydrateFederationJoinMetadata(t.Context(), &bundle)
	require.NoError(t, err)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EG", bundle.HubProjectUID)
}

func TestFederationJoinCLIAdoptExistingOutput(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	hubProjectUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"

	out := realdaemon.RequireCmdOutput(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://100.64.0.5:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", hubProjectUID,
		"--replay-horizon", "7",
		"--baseline-through", "9",
		"--token", "join-token",
		"--actor", "tester",
		"--push",
		"--adopt-existing")

	assert.Contains(t, out, "adopted existing project fedlab into federation")
	assert.Contains(t, out, "queued 1 issue snapshots for hub push; closing records were kept; other local history from before the join was removed")
	assert.Contains(t, out, "future edits remain local-first; acquire leases only for exclusive coordination")
	assert.NotContains(t, out, "require hub leases before edits")
}

func TestFederationJoinCLIAgentOutputIncludesAdoptionFields(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	hubProjectUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://100.64.0.5:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", hubProjectUID,
		"--replay-horizon", "7",
		"--baseline-through", "9",
		"--token", "join-token",
		"--actor", "tester",
		"--push",
		"--adopt-existing")

	assert.Contains(t, out, "adopted=true")
	assert.Contains(t, out, "adoption_snapshots=1")
}

func TestFederationJoinCLIFetchesMissingHubMetadata(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	ctx := t.Context()
	hubProject, err := hub.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(ctx, hubProject.ID, "tester")
	require.NoError(t, err)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "metadata-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, spoke, "federation", "join",
		"--project", "fedlab",
		"--hub-url", hub.URL,
		"--hub-project-id", strconv.FormatInt(hubProject.ID, 10),
		"--token", created.Token,
		"--actor", "tester",
		"--push")

	assert.Contains(t, out, "joined federation project fedlab")
	project, err := spoke.DB.ProjectByUID(ctx, hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, hubProject.ID, binding.HubProjectID)
	assert.Equal(t, db.FederationRoleSpoke, binding.Role)
	assert.True(t, binding.PushEnabled)
}

func TestFederationJoinCLIWarnsWhenPushCapabilityIsNotEnabledLocally(t *testing.T) {
	env := testenv.New(t)

	stdout, stderr, err := realdaemon.RunCmdCapture(t, env, "federation", "join",
		"--project", "fedlab",
		"--hub-url", "http://127.0.0.1:7787",
		"--hub-project-id", "42",
		"--hub-project-uid", "01HZNQ7VFPK1XGD8R5MABCD4EG",
		"--replay-horizon", "7",
		"--baseline-through", "9",
		"--token", "join-token",
		"--actor", "tester",
		"--capabilities", "pull,push,lease")

	require.NoError(t, err)
	assert.Contains(t, stdout, "joined federation project fedlab")
	assert.Contains(t, stderr, "warning:")
	assert.Contains(t, stderr, "push is off for fedlab")
	assert.NotContains(t, stderr, "unsent changes", "nothing made here waits on a first join")
}

func TestFederationJoinAgainWithoutPushStopsSending(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	ctx := t.Context()
	hubProject, err := hub.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(ctx, hubProject.ID, "tester")
	require.NoError(t, err)
	_, err = hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "spoke-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)
	join := func(extra ...string) (string, string) {
		t.Helper()
		stdout, stderr, err := realdaemon.RunCmdCapture(t, spoke, append([]string{"federation", "join",
			"--project", "fedlab", "--hub-url", hub.URL,
			"--hub-project-id", strconv.FormatInt(hubProject.ID, 10),
			"--token", "spoke-token", "--actor", "tester"}, extra...)...)
		require.NoError(t, err, stderr)
		return stdout, stderr
	}
	join("--push")
	project, err := spoke.DB.ProjectByUID(ctx, hubProject.UID)
	require.NoError(t, err)
	pushing, err := spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	credential, found, err := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, err)
	require.True(t, found)
	syncOnce := func() {
		t.Helper()
		require.NoError(t, federation.SyncFederationOnce(ctx, spoke.DB, pushing, credential, credentials))
	}
	private, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "only for me", Author: "tester"})
	require.NoError(t, err)

	_, stderr := join()
	assert.Contains(t, stderr, "push was on for fedlab and is now OFF")
	assert.Contains(t, stderr, "unsent changes: 1")
	assert.Contains(t, stderr, "Join again with --push to turn it back on")
	// The sync still holds the binding it read before push turned off.
	syncOnce()
	_, err = hub.DB.IssueByUID(ctx, private.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)

	join("--push")
	out, _ := join("--agent")
	assert.Contains(t, out, "push_enabled=false push_turned_off=true unsent_changes=1")
	join("--push")
	out, _ = join("--json")
	var body struct {
		Binding struct {
			PushEnabled bool `json:"push_enabled"`
		} `json:"binding"`
		PushTurnedOff     bool  `json:"push_turned_off"`
		UnsentChangeCount int64 `json:"unsent_change_count"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	assert.False(t, body.Binding.PushEnabled)
	assert.True(t, body.PushTurnedOff)
	assert.Equal(t, int64(1), body.UnsentChangeCount)

	_, stderr = join("--push")
	assert.Empty(t, stderr)
	syncOnce()
	arrived, err := hub.DB.IssueByUID(ctx, private.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "only for me", arrived.Title)
}

func TestFederationEnrollmentsListCLIShowsHubEnrollments(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, err = env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "list-token",
		SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF",
		ProjectID:        &project.ID,
		Capabilities:     "pull,push,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "enrollments", "list")

	assert.Contains(t, out, "01HZNQ7VFPK1XGD8R5MABCD4EF")
	assert.Contains(t, out, "project: "+strconv.FormatInt(project.ID, 10))
	assert.Contains(t, out, "capabilities: pull,push,lease")
	assert.Contains(t, out, "active")
	assert.NotContains(t, out, "list-token")
}

func TestFederationRevokeCLIRevokesEnrollment(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	created, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "revoke-token",
		SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF",
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "revoke", strconv.FormatInt(created.Enrollment.ID, 10))

	assert.Contains(t, out, "revoked federation enrollment #"+strconv.FormatInt(created.Enrollment.ID, 10))
	_, err = env.DB.AuthorizeFederationToken(ctx, "revoke-token", 1, "pull")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestResolveHubAdminAuthPrecedence(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "explicit")
	cat := &config.DaemonConfig{Daemons: []config.CatalogDaemonConfig{
		{Name: "hub-daemon", URL: "http://hub.example:7777", Token: "catalog-tok", AllowInsecure: true},
	}}
	got, err := resolveHubAdminAuth(cat, hubAuthInputs{hubURL: "http://hub.example:7777", hubName: "hub-daemon", hubTokenEnv: "EXAMPLE_HUB_TOKEN"}) //nolint:gosec // G101: environment variable name, not a credential.
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.token != "explicit" {
		t.Fatalf("explicit token should win, got %q", got.token)
	}
	if !got.allowInsecure {
		t.Fatalf("same-origin catalog allow_insecure should apply with an explicit token, got %+v", got)
	}
	got, err = resolveHubAdminAuth(cat, hubAuthInputs{hubURL: "http://hub.example:7777", hubName: "hub-daemon"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.token != "catalog-tok" {
		t.Fatalf("catalog token expected, got %q", got.token)
	}
	// allow_insecure unions the binding flag with the SAME-ORIGIN catalog
	// entry's: the entry is the operator's own opt-in for this exact origin
	// and restores the flag when it was lost with the credential.
	if !got.allowInsecure {
		t.Fatalf("same-origin catalog allow_insecure should union in, got %+v", got)
	}
	got, err = resolveHubAdminAuth(cat, hubAuthInputs{hubURL: "http://hub.example:7777"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.token != "catalog-tok" {
		t.Fatalf("url-matched catalog token expected, got %q", got.token)
	}
}

// fakeLeaveHub is a minimal hub stub for federation-leave CLI tests. It serves
// the enrollment list (one active enrollment matching the spoke instance and
// hub project) and records revoke calls so a test can assert revoke-first
// behavior. spokeInstanceUID and hubProjectID are matched by the command.
type fakeLeaveHub struct {
	authToken        string
	spokeInstanceUID string
	hubProjectID     int64
	enrollmentID     int64
	// globalEnrollmentID, when nonzero, is served as an active enrollment with
	// nil project scope (a global grant for the same spoke instance).
	globalEnrollmentID int64
	revokedIDs         []int64
	onList             func()
}

func newFakeLeaveHub(t *testing.T, spokeInstanceUID string, hubProjectID int64) (*fakeLeaveHub, *httptest.Server) {
	t.Helper()
	h := &fakeLeaveHub{spokeInstanceUID: spokeInstanceUID, hubProjectID: hubProjectID, enrollmentID: 7}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.authToken != "" && r.Header.Get("Authorization") != "Bearer "+h.authToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/api/v1/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"kata","version":"test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/federation/enrollments":
			if h.onList != nil {
				h.onList()
			}
			pid := h.hubProjectID
			out := api.ListFederationEnrollmentsBody{Enrollments: []api.FederationEnrollmentOut{{
				ID:               h.enrollmentID,
				SpokeInstanceUID: h.spokeInstanceUID,
				ProjectID:        &pid,
				Capabilities:     "pull,push,claim",
				Actor:            "wesm",
			}}}
			if h.globalEnrollmentID != 0 {
				out.Enrollments = append(out.Enrollments, api.FederationEnrollmentOut{
					ID:               h.globalEnrollmentID,
					SpokeInstanceUID: h.spokeInstanceUID,
					Capabilities:     "pull,push,claim",
					Actor:            "wesm",
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/federation/enrollments/") && strings.HasSuffix(r.URL.Path, "/revoke"):
			idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/federation/enrollments/"), "/revoke")
			id, _ := strconv.ParseInt(idStr, 10, 64)
			h.revokedIDs = append(h.revokedIDs, id)
			_ = json.NewEncoder(w).Encode(api.RevokeFederationEnrollmentBody{ID: id, Revoked: true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return h, srv
}

func TestFederationLeaveDetachRevokesThenTearsDown(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

	out := realdaemon.RequireCmdOutput(t, env, "federation", "leave", "--project", "spoke-project", "--yes")

	// Hub revoke was called for the matching enrollment before teardown.
	require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
	// Local binding is gone afterward: the project is standalone.
	_, err := env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	assert.Contains(t, out, "standalone")
}

func TestFederationLeaveUsesHubTokenEnv(t *testing.T) {
	for _, value := range []string{"hub-admin-fixture", ""} {
		t.Run(value, func(t *testing.T) {
			clitest.ResetFlags(t)
			env := testenv.New(t)
			t.Setenv("EXAMPLE_HUB_TOKEN", value)
			hub, hubServer := newFakeLeaveHub(t, env.DB.InstanceUID(), 42)
			hub.authToken = "hub-admin-fixture"
			project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubServer.URL, 42)
			_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
				"--project", "spoke-project", "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--yes")
			if value == "" {
				require.ErrorContains(t, err, "env:EXAMPLE_HUB_TOKEN: environment variable is unset or empty")
				require.Empty(t, hub.revokedIDs)
				_, err = env.DB.FederationBindingByProject(t.Context(), project.ID)
				require.NoError(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
			_, err = env.DB.FederationBindingByProject(t.Context(), project.ID)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestFederationLeaveHubErrorWrapped(t *testing.T) {
	cli := &cli.Error{Message: "hub error", Hint: "existing guidance"}
	wrapped := fmt.Errorf("outer: %w", cli)
	got := federationLeaveHubError(wrapped)
	require.ErrorIs(t, got, wrapped)
	assert.Contains(t, cli.Hint, "existing guidance")
	assert.Equal(t, 1, strings.Count(cli.Hint, "--local-only"))
}

func TestFederationLeaveEnrollmentListNotFound(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/federation/enrollments" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"resource not found","hint":"\n hub diagnostic\nmore detail"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)
	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hub.URL, 42)
	for _, tc := range []struct {
		flag     string
		explicit bool
	}{
		{flag: "", explicit: false},
		{flag: " ", explicit: false},
		{flag: "TEST_LEAVE_ADMIN_TOKEN", explicit: true},
	} {
		clitest.ResetFlags(t)
		args := []string{"--json", "federation", "leave", "--project", "spoke-project", "--yes"}
		t.Setenv("TEST_LEAVE_ADMIN_TOKEN", "incorrect-token")
		if tc.flag != "" {
			args = append(args, "--hub-token-env", tc.flag)
		}
		_, err := realdaemon.RunCmdOutput(t, env, args...)
		require.Error(t, err)
		var buf bytes.Buffer
		cli.EmitErrorForMode(&buf, err, cli.OutputJSON, true)
		got := clitest.ParseErrorEnvelope(t, buf.Bytes())
		assert.Equal(t, "not_found", got.Error.Kind)
		assert.Equal(t, "hub refused the enrollment list (404): resource not found", got.Error.Message)
		assert.Contains(t, got.Error.Hint, "hub diagnostic\nmore detail")
		for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent} {
			var output bytes.Buffer
			cli.EmitErrorForMode(&output, err, mode, true)
			prefix := "hint:"
			if mode == cli.OutputAgent {
				prefix = "Hint:"
			}
			var hintLine string
			for line := range strings.SplitSeq(output.String(), "\n") {
				if strings.HasPrefix(line, prefix) {
					hintLine = line
				}
			}
			assert.Contains(t, hintLine, "rerun the same command with `--local-only`")
			assert.Contains(t, hintLine, "administrator token")
			assert.Contains(t, hintLine, "--local-only")
			if !tc.explicit {
				assert.Contains(t, hintLine, "--hub-token-env")
			}
			if mode == cli.OutputHuman {
				assert.Contains(t, output.String(), "hub diagnostic\nmore detail")
			}
		}
		assert.Contains(t, got.Error.Hint, "rerun the same command with `--local-only`")
		assert.Contains(t, got.Error.Hint, "administrator token")
		assert.Equal(t, 1, strings.Count(got.Error.Hint, "--local-only"))
		if tc.explicit {
			assert.NotContains(t, got.Error.Hint, "pass --hub-token-env")
		} else {
			assert.Contains(t, got.Error.Hint, "pass --hub-token-env")
		}
	}
	_, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
}

func TestFederationLeaveRecoveryTargetsSelectedProject(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"resource not found","hint":"diagnostic\n--local-only"}}`))
	}))
	t.Cleanup(hub.Close)
	alpha := realdaemon.SeedLeaveSpoke(t, env, "alpha", hub.URL, 42)
	beta := realdaemon.SeedLeaveSpoke(t, env, "beta", hub.URL, 43)
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"beta\"\n"), 0o600))
	_, err := realdaemon.RunCmdOutput(t, env, "--workspace", workspace, "federation", "leave", "alpha", "--delete", "--yes")
	require.Error(t, err)
	cli, ok := errors.AsType[*cli.Error](err)
	require.True(t, ok)
	assert.Contains(t, cli.Hint, "rerun the same command with `--local-only`")
	assert.NotContains(t, cli.Hint, "kata federation leave alpha")
	clitest.ResetFlags(t)
	_, err = realdaemon.RunCmdOutput(t, env, "--workspace", workspace, "federation", "leave", "alpha", "--local-only", "--yes")
	require.NoError(t, err)
	_, err = env.DB.FederationBindingByProject(t.Context(), alpha.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = env.DB.FederationBindingByProject(t.Context(), beta.ID)
	require.NoError(t, err)
}

func TestFederationLeaveEnrollmentListAuthErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/token=%t", status, explicit), func(t *testing.T) {
				clitest.ResetFlags(t)
				env := testenv.New(t)
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"code":"error","message":"hub error","hint":"diagnostic\n--local-only"}}`))
				}))
				t.Cleanup(hub.Close)
				project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hub.URL, 42)
				args := []string{"--json", "federation", "leave", "--project", "spoke-project", "--yes"}
				if explicit {
					t.Setenv("TEST_LEAVE_ADMIN_TOKEN", "incorrect-token")
					args = append(args, "--hub-token-env", "TEST_LEAVE_ADMIN_TOKEN")
				}
				_, err := realdaemon.RunCmdOutput(t, env, args...)
				require.Error(t, err)
				var buf bytes.Buffer
				cli.EmitErrorForMode(&buf, err, cli.OutputJSON, true)
				got := clitest.ParseErrorEnvelope(t, buf.Bytes())
				assert.Contains(t, got.Error.Hint, "rerun the same command with `--local-only`")
				assert.Contains(t, got.Error.Hint, "diagnostic\n--local-only")
				if status == http.StatusInternalServerError {
					assert.Equal(t, "hub error", got.Error.Message)
					assert.NotContains(t, got.Error.Hint, "administrator token")
				} else {
					assert.Equal(t, fmt.Sprintf("hub refused the enrollment list (%d): hub error", status), got.Error.Message)
					assert.NotContains(t, got.Error.Hint, strconv.Itoa(status))
					assert.Contains(t, got.Error.Hint, "administrator token")
					assert.Equal(t, !explicit, strings.Contains(got.Error.Hint, "pass --hub-token-env"))
				}
				for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent} {
					var output bytes.Buffer
					cli.EmitErrorForMode(&output, err, mode, true)
					prefix := "hint:"
					if mode == cli.OutputAgent {
						prefix = "Hint:"
					}
					assert.Contains(t, output.String(), prefix+" rerun the same command with `--local-only`")
					if mode == cli.OutputHuman {
						assert.Contains(t, output.String(), "diagnostic\n--local-only")
					}
				}
				_, err = env.DB.FederationBindingByProject(t.Context(), project.ID)
				require.NoError(t, err)
			})
		}
	}
}

// TestFederationLeaveAbortsOnEnrollmentUIDMismatch: when no active enrollment
// matches this spoke's instance UID but project-scoped enrollment(s) for the
// hub project are still active, "zero matches is success" would silently
// detach and delete the credential while a live token keeps hub access — the
// instance UID can drift from the enrollment's (clone/import refresh, or an
// enroll created with an explicit --spoke-instance). Leave must abort with
// the surviving IDs; --local-only stays the explicit local-teardown path.
func TestFederationLeaveAbortsOnEnrollmentUIDMismatch(t *testing.T) {
	t.Run("aborts before any teardown", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		// The hub's only active enrollment is for a different spoke instance.
		hub, hubSrv := newFakeLeaveHub(t, "01HZNQ7VFPK1XGD8R5MABCD4FF", hubProjectID)
		project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

		_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--yes")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "#7", "the surviving enrollment ID must be named")
		assert.Contains(t, err.Error(), "rerun with --local-only")
		assert.Empty(t, hub.revokedIDs, "a foreign-instance enrollment must not be auto-revoked")
		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, bindErr, "binding must stay intact after the abort")
		assert.Equal(t, "present", config.FederationCredentialMetadataFor(project.UID).Status)
	})

	t.Run("--local-only remains the explicit escape", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		_, hubSrv := newFakeLeaveHub(t, "01HZNQ7VFPK1XGD8R5MABCD4FF", hubProjectID)
		project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

		_, _, err := realdaemon.RunCmdCapture(t, env, "federation", "leave",
			"--project", "spoke-project", "--local-only", "--yes")
		require.NoError(t, err)
		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		assert.ErrorIs(t, bindErr, db.ErrNotFound)
	})
}

func TestFederationLeaveLocalOnlySkipsRevoke(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

	stdout, stderr, err := realdaemon.RunCmdCapture(t, env, "federation", "leave",
		"--project", "spoke-project", "--local-only", "--yes")
	require.NoError(t, err)

	// --local-only must not touch the hub.
	require.Empty(t, hub.revokedIDs)
	// Local teardown still happened.
	_, err = env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	assert.Contains(t, stdout, "standalone")
	assert.Contains(t, stderr, "token remains valid")
}

func TestFederationLeaveDeleteArchivesReplica(t *testing.T) {
	t.Run("no open issues", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
		project := realdaemon.SeedLeaveSpoke(t, env, "spoke project", hubSrv.URL, hubProjectID)

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "spoke project", "--delete", "--yes")

		// Hub revoke happened before archive.
		require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
		// Project is now archived (not resolving as active).
		_, err := env.DB.ProjectByName(ctx, project.Name)
		assert.ErrorIs(t, err, db.ErrNotFound)
		// But it exists in the archive.
		archived, err := env.DB.ProjectByNameIncludingArchived(ctx, project.Name)
		require.NoError(t, err)
		require.NotNil(t, archived.DeletedAt, "project should be archived")
		assert.Contains(t, out, fmt.Sprintf("kata projects restore id:%d", project.ID))
	})

	t.Run("open issue without force returns error", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		_, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
		project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)
		_, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "open issue",
			Author:    "tester",
		})
		require.NoError(t, err)

		_, err = realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--delete", "--yes")

		require.Error(t, err)
		ce := clitest.RequireCLIError(t, err, cli.ExitConflict)
		assert.Contains(t, ce.Message, "open issues")
		// The archive is refused BEFORE the local detach (preflight), so the
		// binding is still present and the project is still active — no
		// "detached-but-not-archived" partial state.
		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, bindErr, "binding should still be present after refused archive")
		alive, dbErr := env.DB.ProjectByName(ctx, project.Name)
		require.NoError(t, dbErr, "project should still be active (not archived)")
		assert.Nil(t, alive.DeletedAt)
	})

	t.Run("open issue with force archives", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
		project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)
		_, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "open issue",
			Author:    "tester",
		})
		require.NoError(t, err)

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--delete", "--force", "--yes")

		require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
		_, err = env.DB.ProjectByName(ctx, project.Name)
		assert.ErrorIs(t, err, db.ErrNotFound)
		assert.Contains(t, out, "archived")
	})
}

func TestFederationLeaveNotASpoke(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	// EnableProjectFederation creates a proper hub binding using the project's UID.
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	// Stand up a fake hub to confirm it gets zero calls.
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), project.ID)
	_ = hubSrv

	_, err = realdaemon.RunCmdOutput(t, env, "federation", "leave", "--project", "hub-project", "--yes")

	require.Error(t, err)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, "not_a_spoke", ce.Code)
	// No hub calls made.
	require.Empty(t, hub.revokedIDs)
}

func TestFederationLeaveHubUnreachableAbortsWithoutLocalOnly(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42

	// Start a server then immediately close it so the URL is syntactically valid
	// but the port is closed when the command runs.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", deadURL, hubProjectID)

	// Without --local-only: should fail because hub is unreachable.
	_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
		"--project", "spoke-project", "--yes")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub revoke failed")
	// Local binding must still be present (teardown was not run).
	_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindErr, "binding should still be present after hub-unreachable abort")
	// The failed leave releases its preparation, so rebind and join work
	// again without restarting the daemon.
	assert.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name),
		"a leave that failed before local teardown must not stay pending")

	// With --local-only: should succeed and tear down the local binding.
	_, _, err = realdaemon.RunCmdCapture(t, env, "federation", "leave",
		"--project", "spoke-project", "--local-only", "--yes")
	require.NoError(t, err)
	_, bindErr = env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindErr, db.ErrNotFound)
}

// The daemon can prepare a leave whose response never reaches the CLI. The
// CLI named that preparation before asking for it, so it still releases it and
// a retried leave starts from an unblocked mapping.
func TestFederationLeaveReleasesPreparationWhoseResponseWasLost(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

	// Forward every request to the daemon, but drop the connection after the
	// daemon answers a successful prepare.
	var lostPrepares atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		forward, err := http.NewRequestWithContext(r.Context(), r.Method, env.URL+r.URL.RequestURI(), bytes.NewReader(body)) //nolint:gosec // G704: forwards to this test's loopback daemon.
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		forward.Header = r.Header.Clone()
		resp, err := env.HTTP.Do(forward) //nolint:gosec // G704: forwards to this test's loopback daemon.
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		var phase struct {
			Prepare bool `json:"prepare"`
		}
		if strings.HasSuffix(r.URL.Path, "/actions/leave") && resp.StatusCode == http.StatusOK &&
			json.Unmarshal(body, &phase) == nil && phase.Prepare {
			lostPrepares.Add(1)
			panic(http.ErrAbortHandler)
		}
		maps.Copy(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(proxy.Close)
	viaProxy := *env
	viaProxy.URL = proxy.URL

	for range 2 {
		_, _, err := realdaemon.RunCmdCapture(t, &viaProxy, "federation", "leave",
			"--project", "spoke-project", "--yes")
		require.Error(t, err)
		assert.False(t, replica.FederationReplicaMappingSuppressed(env.DB, project.Name),
			"a preparation whose response was lost must not keep the mapping pending")
	}

	require.Equal(t, int32(2), lostPrepares.Load(), "both leaves must reach a prepared daemon")
	assert.Empty(t, hub.revokedIDs, "a leave without its prepare response must not revoke")
	_, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err, "the binding must stay after a leave stopped before teardown")
}

func TestFederationLeaveHubDecodeFailureIncludesLocalOnlyRecovery(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-admin-token")
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", filepath.Join(t.TempDir(), "missing-local-token"))
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/federation/enrollments" {
			_, _ = w.Write([]byte(`not-json`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)

	_, err := revokeSpokeEnrollmentsOnHub(t.Context(), spokeLeaveTarget{
		instanceUID:  "spoke-instance",
		hubProjectID: 42,
	}, hubAuthInputs{hubURL: hub.URL, hubTokenEnv: "EXAMPLE_HUB_TOKEN"}) //nolint:gosec // G101: environment variable name, not a credential.

	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub revoke failed")
	assert.Contains(t, err.Error(), "--local-only")
}

// TestFederationLeaveResolvesArchivedProject: an archive-leave retry must be
// able to reach the daemon's idempotent resume by name even though the
// project is archived — active-only resolution would report "not found"
// while detach/credential cleanup is still pending.
func TestFederationLeaveResolvesArchivedProject(t *testing.T) {
	t.Run("stale credential cleaned through the archived project", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		// Partial archive-leave: archive committed, credential delete failed.
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       "http://hub.internal:7373",
			HubProjectID: 42,
			Token:        "stale-token",
		}))
		_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester",
		})
		require.NoError(t, err)

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--yes")

		assert.Contains(t, out, "already standalone")
		assert.Equal(t, "missing", config.FederationCredentialMetadataFor(project.UID).Status,
			"resume cleanup must be reachable for archived projects from the CLI")
	})

	t.Run("surviving binding detached through the archived project", func(t *testing.T) {
		clitest.ResetFlags(t)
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
			Enabled:              true,
		})
		require.NoError(t, err)
		// Partial archive-leave: archive committed, detach never ran. The
		// surviving binding is visible to leave (include=archived), so the
		// retry runs the normal bound path; with the hub unreachable,
		// --local-only completes the local teardown like any bound leave.
		_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester",
		})
		require.NoError(t, err)

		_, _, err = realdaemon.RunCmdCapture(t, env, "federation", "leave",
			"--project", "spoke-project", "--local-only", "--yes")
		require.NoError(t, err)

		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		assert.ErrorIs(t, bindErr, db.ErrNotFound,
			"the surviving binding must be detached on the archived-project retry")
	})
}

// TestFederationLeaveDeletePreflightsArchiveBeforeRevoke: leave --delete must
// validate archive eligibility BEFORE the irreversible hub revoke. A
// predictable open-issue refusal after the revoke would leave the spoke
// locally bound with a revoked hub token, breaking sync until manual
// recovery.
func TestFederationLeaveDeletePreflightsArchiveBeforeRevoke(t *testing.T) {
	seed := func(t *testing.T, env *testenv.Env, hubURL string, hubProjectID int64) db.Project {
		t.Helper()
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		// Open issue created before the binding so the spoke read-only guard
		// does not block it.
		_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "open issue", Author: "tester",
		})
		require.NoError(t, err)
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               hubURL,
			HubProjectID:         hubProjectID,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 9,
			Enabled:              true,
		})
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       hubURL,
			HubProjectID: hubProjectID,
			Token:        "spoke-token",
		}))
		return project
	}

	t.Run("open-issue refusal happens before any revoke", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
		project := seed(t, env, hubSrv.URL, hubProjectID)

		_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--delete", "--yes")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "open issues")
		assert.Empty(t, hub.revokedIDs,
			"the hub enrollment must not be revoked when the archive would be refused")
		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, bindErr, "binding must stay intact after the preflight refusal")
		alive, dbErr := env.DB.ProjectByName(ctx, project.Name)
		require.NoError(t, dbErr)
		assert.Nil(t, alive.DeletedAt)
	})

	t.Run("--force skips the refusal and completes the leave", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		const hubProjectID int64 = 42
		hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
		project := seed(t, env, hubSrv.URL, hubProjectID)

		_ = realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--delete", "--force", "--yes")

		assert.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
		_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
		assert.ErrorIs(t, bindErr, db.ErrNotFound)
		archived, dbErr := env.DB.ProjectByNameIncludingArchived(ctx, project.Name)
		require.NoError(t, dbErr)
		assert.NotNil(t, archived.DeletedAt, "forced archive-leave must archive")
	})
}

// TestFederationLeaveRevokesAfterProjectsRemoveArchive: `kata projects remove`
// archives a federated spoke without revoking its hub enrollment (the remove
// route has no federation guard). Leave on that archived project must still
// run the bound path — revoke the enrollment, then detach — instead of
// classifying the hidden archived binding as standalone and silently
// stranding an active enrollment on the hub. For the archive-leave retry,
// where the enrollment was already revoked, the same pass is an idempotent
// no-op (zero active matches is success).
func TestFederationLeaveRevokesAfterProjectsRemoveArchive(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
	project := realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)
	// Archive the bound spoke directly — the kata projects remove path.
	_, _, err := env.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "tester",
	})
	require.NoError(t, err)

	_ = realdaemon.RequireCmdOutput(t, env, "federation", "leave",
		"--project", "spoke-project", "--yes")

	require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs,
		"leave on an archived bound spoke must still revoke the hub enrollment")
	_, bindErr := env.DB.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindErr, db.ErrNotFound)
	assert.Equal(t, "missing", config.FederationCredentialMetadataFor(project.UID).Status)
}

// TestFederationLeaveAllowInsecureFlag covers the partial-leave recovery state
// where the credential (and with it the recorded allow_insecure opt-in) is
// gone but the binding to a plaintext-hostname overlay hub remains. Without a
// restored opt-in the bearer transport refuses --hub-token-env before any I/O;
// --allow-insecure is the explicit leave-time escape hatch.
func TestFederationLeaveAllowInsecureFlag(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "admin-token")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")

	seed := func(t *testing.T, env *testenv.Env) {
		t.Helper()
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://hub.invalid:7373",
			HubProjectID:         42,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 9,
			Enabled:              true,
		})
		require.NoError(t, err)
		// No credential on disk: the opt-in recorded at join time is lost.
	}

	t.Run("hub token to a plaintext hostname is refused without the opt-in", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		seed(t, env)

		_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--yes")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to attach bearer token",
			"plaintext hostname + bearer token must be refused without allow_insecure")
	})

	t.Run("--allow-insecure restores the transport opt-in", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		seed(t, env)

		_, err := realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "spoke-project", "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--allow-insecure", "--yes")

		// hub.invalid never resolves, so the revoke still fails — but at the
		// network layer, past the bearer-transport refusal.
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "refusing to attach bearer token",
			"--allow-insecure must get past the plaintext bearer refusal")
	})
}

func TestFederationLeaveResumeWhenAlreadyStandalone(t *testing.T) {
	t.Run("delete on no-binding project archives it", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)

		// No hub server needed: no revoke should be attempted.
		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "standalone-project", "--delete", "--yes")

		// Project is archived (no hub contact needed).
		_, err = env.DB.ProjectByName(ctx, project.Name)
		assert.ErrorIs(t, err, db.ErrNotFound)
		archived, err := env.DB.ProjectByNameIncludingArchived(ctx, project.Name)
		require.NoError(t, err)
		require.NotNil(t, archived.DeletedAt, "project should be archived")
		assert.Contains(t, out, "archived")
	})

	t.Run("plain leave on no-binding project prints already standalone", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "standalone-project", "--yes")

		assert.Contains(t, out, "already standalone")
		// Project is still active (not archived).
		alive, err := env.DB.ProjectByName(ctx, project.Name)
		require.NoError(t, err)
		assert.Nil(t, alive.DeletedAt)
	})

	t.Run("plain leave on no-binding project deletes a stale credential", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)
		// A partially failed leave deletes the binding but can leave the hub
		// credential behind; the no-op retry must still complete that cleanup
		// instead of reporting success around it.
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       "http://hub.example:7777",
			HubProjectID: 42,
			Token:        "stale-token",
		}))

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", "standalone-project", "--yes")

		assert.Contains(t, out, "already standalone")
		assert.Equal(t, "missing", config.FederationCredentialMetadataFor(project.UID).Status,
			"stale hub credential must be deleted by the resume path")
	})

	t.Run("plain leave revokes enrollment for pending managed reservation", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)
		hub, hubServer := newFakeLeaveHub(t, env.DB.InstanceUID(), 42)
		reservation := config.FederationManagedCredentialReservation{
			ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX",
			Credential: config.FederationCredential{
				HubURL:           hubServer.URL,
				HubProjectID:     42,
				Token:            "pending-token",
				Capabilities:     "pull,push",
				Actor:            "user-a",
				AllowInsecure:    true,
				ManagedByConfig:  true,
				SpokeProjectName: project.Name,
			},
		}
		require.NoError(t, config.ReserveManagedFederationCredential(reservation))
		hub.onList = func() {
			current, found, readErr := config.FindManagedFederationCredential(project.Name)
			require.NoError(t, readErr)
			require.True(t, found)
			assert.True(t, current.Credential.LeavePending,
				"daemon must durably prepare leave before hub enumeration")
		}

		out := realdaemon.RequireCmdOutput(t, env, "federation", "leave",
			"--project", project.Name, "--yes")

		assert.Contains(t, out, "already standalone")
		assert.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs)
		_, found, readErr := config.FindManagedFederationCredential(project.Name)
		require.NoError(t, readErr)
		assert.False(t, found)
	})

	t.Run("plain leave on no-binding project honors --json", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		_, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)

		out := realdaemon.RequireCmdOutput(t, env, "--json", "federation", "leave",
			"--project", "standalone-project", "--yes")

		// Output must be machine-readable JSON, not the human one-liner.
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &body),
			"standalone no-op must honor --json, got: %s", out)
		assert.Equal(t, false, body["detached"], "no-op did not detach")
		assert.Equal(t, "detach", body["disposition"])
	})

	t.Run("delete on no-binding project requires confirmation without --yes", func(t *testing.T) {
		clitest.ResetFlags(t)
		env := testenv.New(t)
		ctx := t.Context()
		project, err := env.DB.CreateProject(ctx, "standalone-project")
		require.NoError(t, err)

		// No --yes and no TTY: the standalone --delete archive must be
		// confirm-gated, not silently archived.
		_, err = realdaemon.RunCmdOutput(t, env, "federation", "leave",
			"--project", "standalone-project", "--delete")
		require.Error(t, err)
		_ = clitest.RequireCLIError(t, err, cli.ExitConfirm)

		// The project must still be active (the archive was gated, not run).
		alive, dbErr := env.DB.ProjectByName(ctx, project.Name)
		require.NoError(t, dbErr)
		assert.Nil(t, alive.DeletedAt, "archive must not run without confirmation")
	})
}

func setupFederationStatusCLIState(t *testing.T) (*testenv.Env, db.Project) {
	t.Helper()
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-cli")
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
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local push",
		Author:    "tester",
	})
	require.NoError(t, err)
	lastPull := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	lastPush := time.Date(2026, 5, 23, 12, 5, 0, 0, time.UTC)
	lastErrorAt := time.Date(2026, 5, 23, 12, 7, 0, 0, time.UTC)
	require.NoError(t, env.DB.RecordFederationSyncPullSuccess(ctx, project.ID, lastPull))
	require.NoError(t, env.DB.RecordFederationSyncPushSuccess(ctx, project.ID, lastPush))
	require.NoError(t, env.DB.RecordFederationSyncError(ctx, project.ID, errors.New("hub offline"), lastErrorAt))
	_, err = env.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 3,
		LastEventID:  5,
		EventUIDs:    []string{"evt-3", "evt-4", "evt-5"},
		Error:        "hub rejected batch",
		CreatedAt:    lastErrorAt.Add(time.Minute),
	})
	require.NoError(t, err)
	_, err = env.DB.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Purpose:   "edit",
		Now:       lastPull,
	})
	require.NoError(t, err)
	return env, project
}

// TestFederationJoinLeaveJoinRoundTrip is the CLI round-trip contract: a spoke
// that joins, leaves, and joins the same hub project again must come back as a
// working replica. The leave keeps the local project's shared hub UID, so the
// second join exercises the daemon's rejoin path.
func TestFederationJoinLeaveJoinRoundTrip(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	const hubProjectID int64 = 42
	hubProjectUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"
	_, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)

	join := func(token string) string {
		return realdaemon.RequireCmdOutput(t, env, "federation", "join",
			"--project", "fedlab",
			"--hub-url", hubSrv.URL,
			"--hub-project-id", "42",
			"--hub-project-uid", hubProjectUID,
			"--replay-horizon", "7",
			"--token", token,
			"--actor", "wesm",
			"--push")
	}

	join("join-token")
	project, err := env.DB.ProjectByUID(ctx, hubProjectUID)
	require.NoError(t, err)

	realdaemon.RequireCmdOutput(t, env, "federation", "leave", "--project", "fedlab", "--yes")
	_, err = env.DB.FederationBindingByProject(ctx, project.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "leave must remove the binding")

	out := join("rejoin-token")
	assert.Contains(t, out, "joined federation project fedlab")
	binding, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled, "rejoin must honor --push")
	assert.Equal(t, int64(0), binding.PushCursorEventID,
		"rejoin re-offers local-origin events from 0 for hub-side dedup")
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	assert.Equal(t, "rejoin-token", creds.Projects[project.UID].Token,
		"rejoin must store the fresh enrollment token")
}

// TestFederationEnrollCLISameNameUIDHolderPrintsRejoinJoin: when the spoke's
// same-name project already shares the hub project's UID (it previously left
// this federation), enroll must not auto-mark adoption — the printed join is
// a plain rejoin that rebinds without rewriting local event history.
func TestFederationEnrollCLISameNameUIDHolderPrintsRejoinJoin(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	writeHubAdminCatalogEntry(t, spoke.Home, hub.URL, "hub-token")
	t.Setenv("KATA_SERVER", spoke.URL)
	ctx := t.Context()
	hubProject, err := hub.DB.CreateProject(ctx, "fedlab")
	require.NoError(t, err)
	_, err = spoke.DB.CreateProjectWithUID(ctx, "fedlab", hubProject.UID)
	require.NoError(t, err)

	cmd := clitest.NewRootCmd()
	var buf strings.Builder
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--project", "fedlab",
		"federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(),
		"--hub-url", hub.URL,
		"--hub-token-env", "EXAMPLE_HUB_TOKEN",
		"--actor", "operator",
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "federation join")
	assert.NotContains(t, out, "--adopt-existing",
		"a UID-holder rejoin must not be railroaded into adoption")

	enrollments, err := hub.DB.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	require.Len(t, enrollments, 1)
	assert.False(t, enrollments[0].AllowAdoptionSnapshotAuthors)
}

// TestFederationLeaveWarnsAboutActiveGlobalEnrollment: leave revokes the
// project-scoped enrollment but must not silently ignore a matching GLOBAL
// enrollment — it still authorizes the project, yet may serve the spoke's
// other projects, so it is surfaced as a warning instead of auto-revoked.
func TestFederationLeaveWarnsAboutActiveGlobalEnrollment(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	const hubProjectID int64 = 42
	hub, hubSrv := newFakeLeaveHub(t, env.DB.InstanceUID(), hubProjectID)
	hub.globalEnrollmentID = 11
	realdaemon.SeedLeaveSpoke(t, env, "spoke-project", hubSrv.URL, hubProjectID)

	stdout, stderr, err := realdaemon.RunCmdCapture(t, env, "federation", "leave",
		"--project", "spoke-project", "--yes")
	require.NoError(t, err)

	require.Equal(t, []int64{hub.enrollmentID}, hub.revokedIDs,
		"only the project-scoped enrollment is revoked")
	assert.Contains(t, stdout, "standalone")
	assert.Contains(t, stderr, "global enrollment(s) #11")
	assert.Contains(t, stderr, "remain active")
}

// TestEnsureFederationProjectByNameRejects3xx pins the deliberate divergence:
// this one call site errors on any status >= 300, not >= 400. A redirect here
// means the project was not created as asked, and the generic helper's >= 400
// rule would let it fall through to an opaque decode failure.
func TestEnsureFederationProjectByNameRejects3xx(t *testing.T) {
	const actor = "cli-operator"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			var body struct {
				Name  string `json:"name"`
				Actor string `json:"actor"`
			}
			if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
				assert.Equal(t, "spoke-project", body.Name)
				assert.Equal(t, actor, body.Actor)
			}
			w.Header().Set("Location", "/api/v1/projects/1")
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	api := cli.DaemonAPI{Ctx: t.Context(), BaseURL: srv.URL, Client: noRedirectClient(srv)}
	_, err := ensureFederationProjectByName(api, "spoke-project", actor)

	require.Error(t, err)
	var cerr *cli.Error
	require.ErrorAs(t, err, &cerr)
}

// noRedirectClient stops the client from following the redirect, so the 3xx
// reaches the status check rather than being resolved transparently.
func noRedirectClient(srv *httptest.Server) *http.Client {
	c := srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func TestFederationEnrollCLILoginModeHub(t *testing.T) {
	for _, kind := range []httpd.ListenerKind{httpd.ListenerBrowser, httpd.ListenerSharedTCP} {
		t.Run(string(kind), func(t *testing.T) {
			clitest.ResetFlags(t)
			env := testenv.New(t)
			hub := httptest.NewUnstartedServer(nil)
			origin := "http://" + hub.Listener.Addr().String()
			auth := config.AuthConfig{Token: "synthetic-admin-token"}
			manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{Origin: origin, InstanceID: env.DB.InstanceUID(), Auth: auth, DB: env.DB, Writable: true})
			require.NoError(t, err)
			server := daemon.NewServer(httpd.Config{DB: env.DB, Auth: auth, WebSessions: manager})
			handler, err := server.HandlerFor(httpd.ListenerPolicy{Kind: kind, Origin: origin, RequireBrowserSession: true, WebAuthentication: "login"})
			require.NoError(t, err)
			hub.Config.Handler = handler
			hub.Start()
			t.Cleanup(hub.Close)
			t.Setenv("KATA_AUTH_TOKEN", "spoke-local-token")
			t.Setenv("KATA_SERVER", origin)
			require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte(fmt.Sprintf("[[daemon]]\nname = \"hub-admin\"\nurl = %q\ntoken_env = \"TEST_ENROLL_ADMIN_TOKEN\"\n", origin)), 0600))
			t.Setenv("TEST_ENROLL_ADMIN_TOKEN", auth.Token)
			args := []string{"--daemon", "hub-admin", "--project", "hub-project", "federation", "enroll", "--spoke-instance", env.DB.InstanceUID(), "--hub-url", origin, "--actor", "external-agent", "--capabilities", "pull"}
			out := realdaemon.RequireCmdOutput(t, nil, args...)
			assert.Contains(t, out, "--project hub-project")
			assert.Contains(t, out, "--actor external-agent")
			grants, err := env.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			require.Len(t, grants, 1)
		})
	}
}

func TestFederationJoinHelpExplainsLocalProject(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "federation", "join", "--help"))
	assert.Contains(t, out, "--project")
	assert.Contains(t, out, "local project name to bind")
}

func TestFederationJoinMissingProjectExplainsBinding(t *testing.T) {
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetArgs([]string{"federation", "join"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--project <local project name>")
	assert.Contains(t, err.Error(), "bind")
}

func TestFederationEnrollCLIJSONIncludesRunnableJoinCommand(t *testing.T) {
	env := testenv.New(t)
	out := realdaemon.RequireCmdOutput(t, env, "--json", "--project", "hub-project", "federation", "enroll", "--spoke-instance", env.DB.InstanceUID(), "--hub-url", env.URL, "--actor", "external-agent", "--capabilities", "pull")
	var body struct {
		Enrollment map[string]any `json:"enrollment"`
		Join       map[string]any `json:"join"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	for _, field := range []string{"hub_url", "hub_project_id", "hub_project_uid", "project_name", "baseline_through_event_id", "replay_horizon_event_id", "join_command"} {
		assert.Contains(t, body.Join, field)
	}
	assert.NotContains(t, body.Enrollment, "join")
	command, ok := body.Join["join_command"].(string)
	require.True(t, ok, "JSON must carry the same executable join instructions as human output")
	for _, flag := range []string{"--project hub-project", "--hub-url " + env.URL, "--hub-project-id", "--token", "--actor external-agent"} {
		assert.Contains(t, command, flag)
	}
}

func TestFederationEnrollHTTPClientPinsCatalogCredentials(t *testing.T) {
	for _, scenario := range []string{"selected alias", "selected spoke shares hub origin", "foreign catalog", "local token"} {
		t.Run(scenario, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_AUTH_TOKEN", "spoke-local-token")
			var observed string
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observed = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(hub.Close)
			hubBaseURL := hub.URL
			settings := "[auth]\ntoken = \"local-daemon-token\"\n"
			want := ""
			switch scenario {
			case "selected alias":
				settings += fmt.Sprintf("[[daemon]]\nname=\"other-admin\"\nurl=%q\ntoken=\"other-token\"\n[[daemon]]\nname=\"hub-admin\"\nurl=%q\ntoken=\"hub-token\"\n", hub.URL, hub.URL)
				cli.Flags.Daemon = "hub-admin"
				want = "Bearer hub-token"
			case "selected spoke shares hub origin":
				hubBaseURL += "/hub"
				settings += fmt.Sprintf("[[daemon]]\nname=\"spoke\"\nurl=%q\ntoken=\"spoke-token\"\n[[daemon]]\nname=\"hub\"\nurl=%q\ntoken=\"hub-token\"\n", hub.URL+"/spoke", hubBaseURL)
				cli.Flags.Daemon = "spoke"
				want = "Bearer hub-token"
			case "foreign catalog":
				settings += "[[daemon]]\nname=\"foreign-admin\"\nurl=\"https://other.example\"\ntoken=\"foreign-token\"\n"
				cli.Flags.Daemon = "foreign-admin"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(settings), 0600))
			client, err := federationEnrollHTTPClient(t.Context(), hubBaseURL, false)
			require.NoError(t, err)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hubBaseURL+"/api/v1/projects", nil)
			require.NoError(t, err)
			response, err := client.Do(request)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			assert.Equal(t, want, observed)
		})
	}
}

func TestFederationEnrollCLIJoinCommandBindsSpoke(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	project, err := hub.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	issue, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "purged issue", Author: "tester"})
	require.NoError(t, err)
	out := realdaemon.RequireCmdOutput(t, hub, "--json", "--project", "hub-project", "federation", "enroll", "--spoke-instance", spoke.DB.InstanceUID(), "--hub-url", hub.URL, "--actor", "external-agent", "--capabilities", "pull")
	purge, err := hub.DB.PurgeIssue(t.Context(), issue.ID, "tester", nil)
	require.NoError(t, err)
	require.NotNil(t, purge.PurgeResetAfterEventID)

	var body struct {
		Join struct {
			Command string `json:"join_command"`
		} `json:"join"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	require.NotEmpty(t, body.Join.Command)
	// All fixture values are single shell words; shell metacharacters are covered
	// by the shared join command builder's quoting tests.
	args := strings.Fields(body.Join.Command)
	require.Greater(t, len(args), 1)
	realdaemon.RequireCmdOutput(t, spoke, args[1:]...)
	local, err := spoke.DB.ProjectByName(t.Context(), "hub-project")
	require.NoError(t, err)
	remote, err := hub.DB.ProjectByName(t.Context(), "hub-project")
	require.NoError(t, err)
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), local.ID)
	require.NoError(t, err)
	assert.Equal(t, remote.UID, local.UID)
	assert.Equal(t, remote.ID, binding.HubProjectID)
	assert.Equal(t, hub.URL, binding.HubURL)
	assert.Greater(t, binding.ReplayHorizonEventID, *purge.PurgeResetAfterEventID)
	assert.Equal(t, "external-agent", binding.Actor)
}

func TestFederationEnrollCLIPinnedHubCarriesIntoJoin(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	server := daemon.NewServer(httpd.Config{DB: hub.DB, Auth: config.AuthConfig{Token: "hub-admin"}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	var expected atomic.Value
	var metadataRead atomic.Bool
	handler := server.Handler()
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := expected.Load(); token != nil {
			assert.Equal(t, "Bearer "+token.(string), r.Header.Get("Authorization"))
			if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
				metadataRead.Store(true)
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: endpoint.Certificate().Raw})
	t.Setenv("KATA_HOME", hub.Home)
	data := fmt.Appendf(nil, "[[daemon]]\nname='team'\nurl=%q\ncertificate=%q\ntoken='hub-admin'\n", endpoint.URL, cert)
	require.NoError(t, os.WriteFile(filepath.Join(hub.Home, "config.toml"), data, 0o600))
	out := realdaemon.RequireCmdOutput(t, hub, "--json", "--project", "hub-project", "federation", "enroll",
		"--spoke-instance", spoke.DB.InstanceUID(), "--hub-url", endpoint.URL, "--actor", "example-user", "--capabilities", "pull")
	var body struct {
		Join struct {
			Command     string `json:"join_command"`
			Token       string `json:"token"`
			Certificate string `json:"certificate"`
		} `json:"join"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	require.NotContains(t, out, "hub-admin")
	require.NotEmpty(t, body.Join.Token)
	assert.Equal(t, string(cert), body.Join.Certificate)

	// The spoke need not have the hub administrator's catalog.
	t.Setenv("KATA_HOME", spoke.Home)
	expected.Store(body.Join.Token)
	args := strings.Fields(body.Join.Command)
	require.Greater(t, len(args), 1)
	realdaemon.RequireCmdOutput(t, spoke, args[1:]...)
	require.True(t, metadataRead.Load())
	project, err := spoke.DB.ProjectByName(t.Context(), "hub-project")
	require.NoError(t, err)
	credentials, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	grant := credentials.Projects[project.UID]
	assert.Equal(t, body.Join.Token, grant.Token)
	assert.Equal(t, string(cert), grant.Certificate)
}

func TestFederationEnrollCLICatalogPlaintextOptInCarriesIntoJoin(t *testing.T) {
	for _, hostname := range []bool{false, true} {
		t.Run(fmt.Sprintf("hostname=%t", hostname), func(t *testing.T) {
			hub := testenv.New(t)
			t.Setenv("KATA_AUTH_TOKEN", "")
			hubURL := hub.URL
			if hostname {
				hubURL = "http://hub.example"
				original := httpurl.RemoteTransport
				httpurl.RemoteTransport = clitest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
					clone := r.Clone(r.Context())
					target, err := http.NewRequestWithContext(t.Context(), r.Method, hub.URL+r.URL.RequestURI(), nil) //nolint:gosec // G704: hub.URL is a local httptest endpoint; the forwarded path cannot change its host.
					if err != nil {
						return nil, err
					}
					clone.URL = target.URL
					return original.RoundTrip(clone)
				})
				t.Cleanup(func() { httpurl.RemoteTransport = original })
			}
			require.NoError(t, os.WriteFile(filepath.Join(hub.Home, "config.toml"), []byte(fmt.Sprintf("[[daemon]]\nname=\"hub-admin\"\nurl=%q\ntoken=\"synthetic-admin-token\"\nallow_insecure=true\n", hubURL)), 0600))
			out := realdaemon.RequireCmdOutput(t, hub, "--daemon", "hub-admin", "--project", "hub-project", "federation", "enroll", "--spoke-instance", hub.DB.InstanceUID(), "--hub-url", hubURL, "--actor", "external-agent", "--capabilities", "pull")
			assert.Contains(t, out, "--allow-insecure")
			assert.Contains(t, out, "--hub-url "+hubURL)
		})
	}
}

func TestFederationCapabilityAliasesHaveCanonicalCLIOutput(t *testing.T) {
	for _, input := range []string{"pull,push,lease", "pull,push,claim", "pull,push,lease,claim"} {
		t.Run(input, func(t *testing.T) {
			apiCaps, displayCaps, err := normalizeFederationCapabilities(input)
			require.NoError(t, err)
			assert.Equal(t, "claim,pull,push", apiCaps)
			assert.Equal(t, "pull,push,lease", displayCaps)
		})
	}
}

// Older hubs reject unknown enrollment properties during rolling upgrades.
func TestFederationEnrollCLIAgainstOlderHub(t *testing.T) {
	env := testenv.New(t)
	handler := daemon.NewServer(httpd.Config{DB: env.DB}).Handler()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/federation/enrollments" {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var request struct {
				SpokeInstanceUID             string `json:"spoke_instance_uid"`
				ProjectID                    int64  `json:"project_id"`
				Capabilities                 string `json:"capabilities"`
				Token                        string `json:"token"`
				Actor                        string `json:"actor"`
				AllowAdoptionSnapshotAuthors bool   `json:"allow_adoption_snapshot_authors"`
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(hub.Close)
	out := realdaemon.RequireCmdOutput(t, env, "--project", "hub-project", "federation", "enroll", "--hub-url", hub.URL, "--spoke-instance", env.DB.InstanceUID(), "--actor", "external-agent", "--capabilities", "pull")
	assert.Contains(t, out, "--hub-url "+hub.URL)
	grants, err := env.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	require.Len(t, grants, 1)
}

func TestFederationEnrollCLIUnauthorizedExplainsHubCredentials(t *testing.T) {
	for _, path := range []string{"/api/v1/projects/resolve", "/federation/enable", "/api/v1/federation/enrollments"} {
		for _, structured := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/structured=%t", path, structured), func(t *testing.T) {
				env := testenv.New(t)
				_, err := env.DB.CreateProject(t.Context(), "hub-project")
				require.NoError(t, err)
				t.Setenv("KATA_AUTH_TOKEN", "local-token")
				handler := daemon.NewServer(httpd.Config{DB: env.DB}).Handler()
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Empty(t, r.Header.Get("Authorization"))
					if strings.HasSuffix(r.URL.Path, path) {
						if structured {
							api.WriteEnvelope(w, http.StatusUnauthorized, "auth_required", "authentication required")
						} else {
							http.Error(w, "login required", http.StatusUnauthorized)
						}
						return
					}
					handler.ServeHTTP(w, r)
				}))
				t.Cleanup(hub.Close)
				_, err = realdaemon.RunCmdOutput(t, env, "--project", "hub-project", "federation", "enroll", "--hub-url", hub.URL, "--spoke-instance", env.DB.InstanceUID(), "--capabilities", "pull")
				require.Error(t, err)
				cli := cli.ErrorFor(err, true)
				assert.Contains(t, cli.Message, "--hub-token-env")
				assert.Contains(t, cli.Message, "catalog")
				assert.Contains(t, cli.Message, "KATA_AUTH_TOKEN")
			})
		}
	}
}

func TestPrintFederationEnrollmentScopesCertificateToSelectedOrigin(t *testing.T) {
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cli.Flags.Mode = cli.OutputJSON
	hub := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(hub.Close)
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw}))
	for _, target := range []string{hub.URL, "https://kata.example.test"} {
		var out bytes.Buffer
		cmd.SetOut(&out)
		join := &api.FederationJoinInstructions{HubURL: target, JoinCommand: "kata federation join --hub-url " + target}
		err := printFederationEnrollment(cmd, "hub-project", "spoke", api.FederationEnrollmentOut{Join: join}, federationJoinBundle{HubURL: hub.URL, Certificate: cert})
		require.NoError(t, err)
		var body struct {
			Join federationJoinBundle `json:"join"`
		}
		require.NoError(t, json.Unmarshal(out.Bytes(), &body))
		if target == hub.URL {
			assert.Equal(t, cert, body.Join.Certificate)
			assert.Contains(t, body.Join.JoinCommand, "--hub-certificate-base64")
		} else {
			assert.Empty(t, body.Join.Certificate)
			assert.NotContains(t, body.Join.JoinCommand, "--hub-certificate-base64")
		}
	}
}

func TestPrintFederationEnrollmentExplainsMissingJoinCommand(t *testing.T) {
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := printFederationEnrollment(cmd, "hub-project", "spoke", api.FederationEnrollmentOut{ID: 7, Token: "issued-token"}, federationJoinBundle{Token: "issued-token"})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "join command unavailable")
	assert.Contains(t, out.String(), "issued-token")
}

func TestPrintFederationEnrollmentAgentKeepsRowsWhenJoinCommandMissing(t *testing.T) {
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cli.Flags.Mode = cli.OutputAgent
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := printFederationEnrollment(cmd, "hub-project", "spoke", api.FederationEnrollmentOut{ID: 7, Token: "issued-token"}, federationJoinBundle{Token: "issued-token"})
	require.NoError(t, err)
	require.Contains(t, out.String(), "- project=hub-project spoke_instance=spoke enrollment_id=7\n")
	require.Contains(t, out.String(), "- join_command=\"\"\n")
	require.Contains(t, out.String(), "- note=")
	require.Contains(t, out.String(), "join command unavailable")
	require.NotContains(t, out.String(), "issued-token")
	require.NotContains(t, out.String(), "{")
}

func TestFederationEnrollCLISignedJoinBindsSpoke(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("shell command requires a POSIX shell")
	}
	binary := realdaemon.Program(t, "kata")
	t.Setenv("KATA_AUTH_TOKEN", "admin-token")
	t.Setenv("TEST_HUB_TOKEN", "admin-token")
	var hubServer *httpd.Server
	external := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubServer.Handler().ServeHTTP(w, r)
	}))
	base := "https://" + external.Listener.Addr().String()
	const keyID = "spoke'$HOME"
	verifier, key := testenv.FederationSigning(t, base, keyID)
	hubDB := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "hub.db"))
	t.Cleanup(func() { require.NoError(t, hubDB.Close()) })
	hubServer = daemon.NewServer(httpd.Config{DB: hubDB, FederationSigningRequired: true, FederationSigning: verifier, Auth: config.AuthConfig{Token: "admin-token"}})
	t.Cleanup(func() { require.NoError(t, hubServer.Close()) })
	external.StartTLS()
	t.Cleanup(external.Close)
	admin := httptest.NewServer(hubServer.Handler())
	t.Cleanup(admin.Close)
	spoke := testenv.New(t, testenv.WithAuthToken("admin-token"))
	hub := &testenv.Env{URL: admin.URL, DB: hubDB}
	hubProject, err := hubDB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	savedArgs := os.Args
	os.Args = []string{binary}
	t.Cleanup(func() { os.Args = savedArgs })
	out := realdaemon.RequireCmdOutput(t, hub, "--json", "--project", "hub-project", "federation", "enroll", "--spoke-instance", spoke.DB.InstanceUID(), "--hub-url", admin.URL, "--hub-token-env", "TEST_HUB_TOKEN", "--actor", "tester", "--capabilities", "pull", "--allow-insecure")
	var body struct {
		Join federationJoinBundle `json:"join"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	assert.Equal(t, base, body.Join.HubURL)
	assert.False(t, body.Join.AllowInsecure)
	command := strings.ReplaceAll(body.Join.JoinCommand, "'<signing-key-id>'", cli.ShellQuote(keyID))
	command = strings.ReplaceAll(command, "'<absolute-path-to-spoke-key>'", cli.ShellQuote(key))
	certFile := filepath.Join(t.TempDir(), "hub-cert.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: external.Certificate().Raw}), 0600))
	t.Setenv("KATA_SERVER", spoke.URL)
	t.Setenv("SSL_CERT_FILE", certFile)
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput() //nolint:gosec // Command and binary come from this test's enrollment and fixture.
	require.NoError(t, err, "%s", output)
	project, err := spoke.DB.ProjectByName(t.Context(), "hub-project")
	require.NoError(t, err)
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, base, binding.HubURL)
	assert.Equal(t, hubProject.ID, binding.HubProjectID)
	assert.Equal(t, hubProject.UID, binding.HubProjectUID)
}

func TestFederationJoinCLIWaitsPastDefaultHTTPTimeout(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	const hubUID = "01J00000000000000000000001"
	var joined atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/federation/replicas" {
			http.NotFound(w, r)
			return
		}
		joined.Store(true)
		timer := time.NewTimer(300 * time.Millisecond) //nolint:kennlint // deadlinetest: absence window; the fake holds the response past the 100ms KATA_HTTP_TIMEOUT so only the long-running client waits for it
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"project":{"id":7,"uid":"`+hubUID+`","name":"spoke-project"},"binding":{"project_id":7,"role":"spoke","hub_url":"http://hub.example:7373","hub_project_id":42,"hub_project_uid":"`+hubUID+`","replay_horizon_event_id":1,"push_enabled":true,"enabled":true},"adopted":true,"adoption_snapshot_count":12}`)
	}))
	t.Cleanup(server.Close)

	env := &testenv.Env{URL: server.URL}
	out, _, err := realdaemon.RunCmdCapture(t, env,
		"federation", "join",
		"--project", "spoke-project",
		"--hub-url", "http://hub.example:7373",
		"--hub-project-id", "42",
		"--hub-project-uid", hubUID,
		"--replay-horizon", "1",
		"--token", "enroll-token",
		"--actor", "worker",
		"--allow-insecure",
		"--push",
		"--adopt-existing",
	)
	require.NoError(t, err)
	assert.True(t, joined.Load(), "join mutation must reach the daemon")
	assert.Contains(t, out, "spoke-project")
}

func TestFederationEnableCLIWaitsPastDefaultHTTPTimeout(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	const projectUID = "01J00000000000000000000002"
	var enabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/resolve":
			_, _ = io.WriteString(w, `{"project":{"id":7,"uid":"`+projectUID+`","name":"hub-project"}}`)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/7/federation/enable":
			enabled.Store(true)
			timer := time.NewTimer(300 * time.Millisecond) //nolint:kennlint // deadlinetest: absence window; the fake holds the response past the 100ms KATA_HTTP_TIMEOUT so only the long-running client waits for it
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `{"project_id":7,"project_uid":"`+projectUID+`","project_name":"hub-project","enabled":true,"replay_horizon_event_id":1,"baseline_through_event_id":1}`)
			return
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	env := &testenv.Env{URL: server.URL}
	out, _, err := realdaemon.RunCmdCapture(t, env, "federation", "enable", "--project", "hub-project")
	require.NoError(t, err)
	assert.True(t, enabled.Load(), "enable mutation must reach the daemon")
	assert.Contains(t, out, "hub-project")
}

func TestRootKeyRepinUsesProjectID(t *testing.T) {
	status := api.FederationProjectStatus{ProjectID: 42, ProjectName: "review notes", RootSigningKey: "unavailable"}
	require.Contains(t, formatRootSigningKeyStatus(status), `kata federation root-key repin --project id:42`)
}
