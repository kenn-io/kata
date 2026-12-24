package daemontest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

// AdoptionRun records a finished cron run in project as the actor worker.
func AdoptionRun(t *testing.T, store db.Storage, project db.Project, sessions bool) db.ObserveCronRun {
	t.Helper()
	return AdoptionRunAs(t, store, project, sessions, "worker")
}

// AdoptionRunAs records the run's local events as actor, so a test that pushes
// them to a hub can use the actor its enrollment is bound to.
func AdoptionRunAs(t *testing.T, store db.Storage, project db.Project, sessions bool, actor string) db.ObserveCronRun {
	t.Helper()
	definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Actor: actor, Definition: definition})
	require.NoError(t, err)
	runUID, err := uid.New()
	require.NoError(t, err)
	summary := cron.Summary{Version: 1}
	if sessions {
		marker := true
		summary.SessionsIncomplete = &marker
	}
	in := db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: actor, Status: "succeeded", Summary: summary}
	observed, err := store.ObserveCronRun(t.Context(), in)
	require.NoError(t, err)
	in.ExpectedRevision = observed.Run.Revision
	return in
}

// AdoptionParams returns replica parameters that adopt an existing project.
func AdoptionParams(project db.Project, hubURL string) replica.EnsureFederationReplicaParams {
	params := ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.HubURL = hubURL
	params.Credential.HubURL = hubURL
	return params
}

// BridgeErrorCode returns the error code in a JSON error response.
func BridgeErrorCode(t *testing.T, raw []byte) string {
	t.Helper()
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &failure), string(raw))
	return failure.Error.Code
}

// RebindCredential returns the credential for a replica that moves to hubURL.
// target marks the new hub's credential, and managed one that the config owns.
func RebindCredential(hubURL string, target bool, managed bool) config.FederationCredential {
	credential := config.FederationCredential{
		HubURL: hubURL, HubProjectID: 42, Token: "enrollment-secret",
		Capabilities: "pull,push", Actor: "sync-agent", AllowInsecure: !target,
	}
	if managed {
		credential.ManagedByConfig = true
		credential.HubCatalog = "primary-hub"
		credential.HubProjectName = "hub-project"
		credential.RequestedActor = "requested-user"
		credential.SpokeProjectName = "spoke-project"
	}
	return credential
}

// StorageWithTx is a store on which a test can open its own transaction.
type StorageWithTx interface {
	db.Storage
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

// RejoinParams returns replica parameters that rejoin a project the store already
// has.
func RejoinParams(project db.Project, endpoint string) replica.EnsureFederationReplicaParams {
	p := AdoptionParams(project, endpoint)
	p.AdoptExisting = false
	p.HubProjectUID = project.UID
	return p
}

// RelayReplicaParams returns replica parameters for a relay that serves
// downstream spokes.
func RelayReplicaParams(t *testing.T, store db.Storage) replica.EnsureFederationReplicaParams {
	t.Helper()
	p := ReplicaServiceParams()
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	root := db.RootKeyPin{ProjectUID: p.HubProjectUID, AuthorityUID: "00000000000000000000000002", PublicKey: public, KeyID: db.RootPublicKeyID(public)}
	p.Relay = &api.RelayHandshake{ProtocolVersion: 1, BindingUID: "00000000000000000000000008", UpstreamInstanceUID: root.AuthorityUID, ResetEpoch: 1, HubPath: []string{root.AuthorityUID, store.InstanceUID()}, Root: root}
	p.RelayLocalActor = "local-member"
	p.RelayServeDownstream = true
	return p
}

// RelayLinkCheckStore fails only the link check, as when the project is
// archived between the metadata read and the check.
type RelayLinkCheckStore struct {
	db.Storage
	Err error
}

// CheckRelayProjectLinks returns Err.
func (s RelayLinkCheckStore) CheckRelayProjectLinks(context.Context, int64) error { return s.Err }

// FederationTestSpokeUID is the instance UID of the spoke in federation tests.
const FederationTestSpokeUID = "01HZNQ7VFPK1XGD8R5MABCD4EA"

// CreateFederatedHubProject creates a project and enables federation for it.
func CreateFederatedHubProject(t *testing.T, env *testenv.Env, name string) db.Project {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, name)
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	return project
}

// FederationRemoteIssueCreatedEvent returns an issue.created event with a valid
// content hash from the given spoke.
func FederationRemoteIssueCreatedEvent(t *testing.T, project db.Project, spokeUID string) db.RemoteEvent {
	t.Helper()
	issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EC"
	createdAt := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	payload := jsontext.Value(`{"uid":"01HZNQ7VFPK1XGD8R5MABCD4EC","short_id":"cd4ec","title":"spoke work","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	ev := db.RemoteEvent{
		EventUID:          "01HZNQ7VFPK1XGD8R5MABCD4EB",
		OriginInstanceUID: spokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &issueUID,
		Type:              "issue.created",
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

// Bearer returns the Authorization header for token.
func Bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}
