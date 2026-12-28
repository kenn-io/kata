package daemontest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

// ClaimAuditDeliveryRemoteEvent builds a claim event that a spoke sends to the
// hub.
func ClaimAuditDeliveryRemoteEvent(
	t *testing.T,
	project db.Project,
	spokeUID string,
	issueUID string,
	eventUID string,
	eventType string,
	actor string,
	hlcPhysicalMS int64,
) db.RemoteEvent {
	t.Helper()
	payload := jsontext.Value(`{"issue_uid":"` + issueUID + `","title":"remote title"}`)
	if eventType == "issue.closed" {
		payload = jsontext.Value(`{"issue_uid":"` + issueUID + `","reason":"done","closed_at":"2026-05-23T12:00:00.000Z"}`)
	}
	ev := db.RemoteEvent{
		EventUID:          eventUID,
		OriginInstanceUID: spokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &issueUID,
		Type:              eventType,
		Actor:             actor,
		HLCPhysicalMS:     hlcPhysicalMS,
		HLCCounter:        0,
		Payload:           payload,
		CreatedAt:         time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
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

// SetupClaimGateIssue starts a server and creates a project with one issue, on
// a federation hub when federated is set.
func SetupClaimGateIssue(t *testing.T, federated bool) (*testenv.Env, db.Project, db.Issue) {
	t.Helper()
	env := testenv.New(t)
	project, issue, _ := SetupClaimGateProject(t, env, federated)
	return env, project, issue
}

// SetupClaimGateProject creates a project with a claim target and a second
// issue.
func SetupClaimGateProject(t *testing.T, env *testenv.Env, federated bool) (db.Project, db.Issue, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "claim-gate-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)
	peer, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
	}
	return project, issue, peer
}

// ClaimGatePrincipal returns a local claim holder named actor.
func ClaimGatePrincipal(env *testenv.Env, actor string) db.ClaimPrincipal {
	return db.ClaimPrincipal{
		HolderInstanceUID: env.DB.InstanceUID(),
		Holder:            actor,
		ClientKind:        "",
	}
}

// AcquireClaimGateIssue claims issue for actor in the store.
func AcquireClaimGateIssue(t *testing.T, env *testenv.Env, project db.Project, issue db.Issue, actor string) {
	t.Helper()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: ClaimGatePrincipal(env, actor),
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
}

// CreateClaimGateHelperIssue creates a project with one issue.
func CreateClaimGateHelperIssue(t *testing.T, store *sqlitestore.Store) (db.Project, db.Issue) {
	t.Helper()
	project, err := store.CreateProject(t.Context(), "claim-helper")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim helper",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

// EnableClaimGateHelperHub makes the project a federation hub.
func EnableClaimGateHelperHub(t *testing.T, store *sqlitestore.Store, projectID int64) {
	t.Helper()
	_, err := store.EnableProjectFederation(t.Context(), projectID, "tester")
	require.NoError(t, err)
}

// MoveLocalIssueForLeaseTests moves an issue between two projects, then makes
// both federation hubs. Add federation bindings after the move so lease routing is tested
// independently of support for moving already federated issues.
func MoveLocalIssueForLeaseTests(t *testing.T, env *testenv.Env) (db.Project, db.Project, db.Issue) {
	t.Helper()
	source, target, issue := SeedMovePair(t, env)
	_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	for _, project := range []db.Project{source, target} {
		_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "worker")
		require.NoError(t, err)
	}
	return source, target, issue
}

// ClaimTestOtherSpokeUID is the instance UID of a second spoke.
const ClaimTestOtherSpokeUID = "01HZNQ7VFPK1XGD8R5MABCD4EY"

// CreateClaimHubIssueInDB creates a hub project with one issue directly in
// store.
func CreateClaimHubIssueInDB(t *testing.T, store *sqlitestore.Store) (db.Project, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

// CreateClaimForwardingPair starts a hub and a spoke that share one issue. It
// returns both servers, their projects, the issue, and the spoke's hub token.
func CreateClaimForwardingPair(
	t *testing.T,
	capabilities string,
	hubOptions ...testenv.Option,
) (*testenv.Env, *testenv.Env, db.Project, db.Project, db.Issue, string) {
	t.Helper()
	ctx := t.Context()
	hub := testenv.New(t, hubOptions...)
	hubProject, issue := CreateClaimHubIssue(t, hub)
	spoke := testenv.New(t)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	// The spoke replica comes from pulling the hub's issue.created, as it does
	// in production. A separate spoke-side create would be concurrent with the
	// hub's later writes, and within one millisecond the HLC may fold it after
	// them.
	hubCreated, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: hubProject.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, hubCreated, 1)
	created := hubCreated[0]
	inserted, err := spoke.DB.InsertRemoteEvent(ctx, spokeProject.ID, db.RemoteEvent{
		EventUID: created.UID, OriginInstanceUID: created.OriginInstanceUID,
		ProjectUID: created.ProjectUID, ProjectName: created.ProjectName,
		IssueUID: created.IssueUID, RelatedIssueUID: created.RelatedIssueUID,
		Type: created.Type, Actor: created.Actor,
		HLCPhysicalMS: created.HLCPhysicalMS, HLCCounter: created.HLCCounter,
		ContentHash: created.ContentHash, Payload: jsontext.Value(created.Payload), CreatedAt: created.CreatedAt,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	if err := spoke.DB.MaterializeFederatedProject(ctx, spokeProject.ID); err != nil {
		require.NoError(t, err)
	}
	enrollment := CreateClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), capabilities)
	return hub, spoke, hubProject, spokeProject, issue, enrollment.Token
}

// ConfigureClaimRelayBinding turns a spoke binding into a relay binding under
// rootUID.
func ConfigureClaimRelayBinding(t *testing.T, store db.Storage, project db.Project, rootUID, upstreamActor, localActor string) {
	t.Helper()
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	binding.Actor = upstreamActor
	_, err = store.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(t.Context(), db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	bindingUID, err := katauid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(t.Context(), project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: localActor,
		ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
}

// SetClaimBindingHubURL points a spoke's binding at another hub URL.
func SetClaimBindingHubURL(t *testing.T, spoke *testenv.Env, projectID int64, hubURL string) {
	t.Helper()
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), projectID)
	require.NoError(t, err)
	binding.HubURL = hubURL
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
}

// ClaimPost sends a claim action for an issue.
func ClaimPost(
	t *testing.T,
	env *testenv.Env,
	projectID int64,
	ref string,
	action string,
	body any,
	headers map[string]string,
	out any,
) *http.Response {
	t.Helper()
	resp, raw := EnvDoRaw(t, env, http.MethodPost, ClaimActionPath(projectID, ref, action), body, headers)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return resp
}

// ClaimActionPath returns the route of a claim action.
func ClaimActionPath(projectID int64, ref, action string) string {
	if action == "claim" {
		action = "acquire"
	}
	return IssuePathRef(projectID, ref, "lease/actions/"+action)
}

// FastFailClaimHubURL returns the URL of a hub that drops every connection.
func FastFailClaimHubURL(t *testing.T) string {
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

// ClaimStatusPath returns the route of an issue's claim status.
func ClaimStatusPath(projectID int64, ref string) string {
	return IssuePathRef(projectID, ref, "lease")
}

// ShowIssueClaimBody is the claim part of an issue response.
type ShowIssueClaimBody struct {
	TimedClaimActor     string                  `json:"timed_claim_actor,omitempty"`
	Claim               *api.IssueClaimOut      `json:"claim,omitempty"`
	PendingClaims       []api.PendingClaimOut   `json:"pending_claims,omitempty"`
	ClaimHubNow         *time.Time              `json:"claim_hub_now,omitempty"`
	ClaimViolations     []api.ClaimViolationOut `json:"claim_violations,omitempty"`
	ClaimViolationCount *int64                  `json:"claim_violation_count,omitempty"`
}

// GetShowIssueClaimBody reads an issue and returns the claim part of the
// response.
func GetShowIssueClaimBody(t *testing.T, env *testenv.Env, projectID int64, ref string) ShowIssueClaimBody {
	t.Helper()
	resp, raw := EnvDoRaw(t, env, http.MethodGet, IssuePathRef(projectID, ref, ""), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body ShowIssueClaimBody
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}

// ShowIssueCachedClaim returns a claim on issue as a spoke caches it.
func ShowIssueCachedClaim(issue db.Issue, holder string, at time.Time) *db.IssueClaim {
	return &db.IssueClaim{
		ClaimUID:          "01HZNQ7VFPK1XGD8R5MABCD4CC",
		ProjectID:         issue.ProjectID,
		IssueID:           issue.ID,
		IssueUID:          issue.UID,
		Holder:            holder,
		HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4CD",
		ClientKind:        "cli",
		ClaimKind:         "hard",
		AcquiredAt:        at,
		Revision:          1,
		UpdatedAt:         at,
	}
}

// EnableClaimGateHelperSpoke binds the project to a hub as a spoke that
// pushes.
func EnableClaimGateHelperSpoke(t *testing.T, store *sqlitestore.Store, project db.Project, hubURL string, hubProjectID int64) {
	t.Helper()
	EnableClaimGateHelperSpokeWithPush(t, store, project, hubURL, hubProjectID, true)
}

// EnableClaimGateHelperSpokeWithPush binds the project to a hub as a spoke.
func EnableClaimGateHelperSpokeWithPush(t *testing.T, store *sqlitestore.Store, project db.Project, hubURL string, hubProjectID int64, pushEnabled bool) {
	t.Helper()
	_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID:     project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        hubURL,
		HubProjectID:  hubProjectID,
		HubProjectUID: project.UID,
		PushEnabled:   pushEnabled,
		Actor:         "agent",
		Enabled:       true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: hubProjectID,
		Token:        "claim-helper-token",
		Capabilities: "pull,push,claim",
		Actor:        "agent",
	}))
}

// AssertClaimGateHelperAPIError asserts that err is an API error with this
// status and code.
func AssertClaimGateHelperAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	require.Error(t, err)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.NotNil(t, apiErr)
	assert.Equal(t, status, apiErr.Status)
	assert.Equal(t, code, apiErr.Code)
}

// CreateShowClaimSpokeProject creates a spoke's project with one issue.
func CreateShowClaimSpokeProject(t *testing.T, env *testenv.Env) (db.Project, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "spoke issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

// WriteShowClaimSpokeBinding binds the project to a hub and saves the
// credential for it.
func WriteShowClaimSpokeBinding(
	t *testing.T,
	env *testenv.Env,
	project db.Project,
	hubURL string,
	token string,
	capabilities string,
) {
	t.Helper()
	_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID:     project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        hubURL,
		HubProjectID:  42,
		HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4AA",
		Enabled:       true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: 42,
		Token:        token,
		Capabilities: capabilities,
	}))
}

// ShowIssueClaimOut returns a claim on issue as the hub reports it.
func ShowIssueClaimOut(issue db.Issue, holder string, at time.Time) *api.IssueClaimOut {
	return &api.IssueClaimOut{
		ClaimUID:          "01HZNQ7VFPK1XGD8R5MABCD4CB",
		ProjectID:         42,
		IssueUID:          issue.UID,
		Holder:            holder,
		HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
		ClientKind:        "cli",
		ClaimKind:         "hard",
		AcquiredAt:        at,
		Revision:          1,
		UpdatedAt:         at,
	}
}
