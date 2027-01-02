package realdaemon

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

// SetupFederatedHubIssue creates an issue in a project that this daemon shares
// as a federation hub.
func SetupFederatedHubIssue(t *testing.T, title string) (*testenv.Env, string, int64, string) {
	t.Helper()
	env, dir, pid := SetupCLIWorkspace(t)
	EnableHubClaims(t, env, pid)
	ref := CreateIssue(t, env, pid, title)
	return env, dir, pid, ref
}

// EnableHubClaims makes this daemon the claim-granting hub for a project.
func EnableHubClaims(t *testing.T, env *testenv.Env, pid int64) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.ProjectByID(ctx, pid)
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     pid,
		Role:          db.FederationRoleHub,
		HubProjectUID: project.UID,
		Enabled:       true,
	})
	require.NoError(t, err)
}

// EnableSpokeClaims makes a project a spoke of a hub that always fails fast.
func EnableSpokeClaims(t *testing.T, env *testenv.Env, pid int64) {
	t.Helper()
	EnableSpokeClaimsTo(t, env, pid, FastFailCLIHubURL(t), 42)
}

// EnableSpokeClaimsTo makes a project a spoke of the given hub project, with
// claims enabled.
func EnableSpokeClaimsTo(t *testing.T, env *testenv.Env, pid int64, hubURL string, hubProjectID int64) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.ProjectByID(ctx, pid)
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     pid,
		Role:          db.FederationRoleSpoke,
		HubURL:        hubURL,
		HubProjectID:  hubProjectID,
		HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4AA",
		Enabled:       true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: hubProjectID,
		Token:        "claim-token",
		Capabilities: "claim",
	}))
}

// SeedLeaveSpoke creates a push-enabled spoke project on env's daemon bound to
// hubURL, with a stored transport credential. Mirrors the daemon leave-route
// test fixtures but points hub_url at a caller-controlled fake hub.
func SeedLeaveSpoke(t *testing.T, env *testenv.Env, name, hubURL string, hubProjectID int64) db.Project {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, name)
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hubURL,
		HubProjectID:         hubProjectID,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "wesm",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: hubProjectID,
		Token:        "spoke-token",
		Actor:        "wesm",
	}))
	return project
}

// IngestCLIClaimViolation stores a claim violation as if a spoke had sent it.
func IngestCLIClaimViolation(
	t *testing.T,
	env *testenv.Env,
	projectID int64,
	issue db.Issue,
	actor string,
	eventType string,
	sourceEventID int64,
) db.RemoteEvent {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.ProjectByID(ctx, projectID)
	require.NoError(t, err)
	eventUID, err := katauid.New()
	require.NoError(t, err)
	payload := jsontext.Value(`{"issue_uid":"` + issue.UID + `","title":"remote update"}`)
	createdAt := time.Date(2026, 5, 24, 12, int(sourceEventID), 0, 0, time.UTC)
	ev := db.RemoteEvent{
		EventUID:          eventUID,
		OriginInstanceUID: clitest.CLIViolationSpokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &issue.UID,
		Type:              eventType,
		Actor:             actor,
		HLCPhysicalMS:     createdAt.UnixMilli(),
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
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Payload:           ev.Payload,
	})
	require.NoError(t, err)
	ev.ContentHash = hash
	_, err = env.DB.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        projectID,
		SpokeInstanceUID: clitest.CLIViolationSpokeUID,
		Events: []db.FederationIngestEvent{{
			SourceEventID: sourceEventID,
			Event:         ev,
		}},
	})
	require.NoError(t, err)
	return ev
}

// AcquireLease takes a federation lease on an issue through the API. Without a
// ttl, the lease does not expire.
func AcquireLease(t *testing.T, env *testenv.Env, projectID int64, ref, holder string, ttl time.Duration) {
	t.Helper()
	body := &generated.AcquireIssueLeaseBody{Holder: &holder, ClientKind: new("cli"), ClaimKind: new("hard")}
	if ttl > 0 {
		body.ClaimKind, body.TTLSeconds = new("timed"), new(int64(ttl.Seconds()))
	}
	resp, err := clitest.APIClient(t, env.URL).AcquireIssueLeaseWithResponse(t.Context(), &generated.AcquireIssueLeaseRequestOptions{
		PathParams: &generated.AcquireIssueLeasePath{ProjectID: projectID, Ref: ref}, Body: body,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// FastFailCLIHubURL returns the address of a hub that refuses every request at
// once.
func FastFailCLIHubURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
