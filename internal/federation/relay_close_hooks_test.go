package federation_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayLateEnrollmentCloseHooks(t *testing.T) {
	ctx := t.Context()
	root := newRecoveryRoot(t, "sqlite")
	source := openRelayMatrixStore(t, "sqlite", false)
	project, err := source.CreateProject(ctx, "local")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Imported", Author: "tester"})
	require.NoError(t, err)
	_, historical, _, err := source.CloseIssue(ctx, issue.ID, "done", "tester", "Verified", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	grant, err := root.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: source.InstanceUID(), ProjectID: &root.Project.ID, Capabilities: "pull,push", Actor: "tester", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	adopted, err := source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, HubProjectUID: root.Project.UID, HubEventFeatures: feddb.SupportedEventFeatures, ReplayHorizonEventID: 1, Actor: "tester"})
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(ctx, source, adopted.Binding, config.FederationCredential{HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, Token: grant.Token}))

	write := feddb.WithRootAttribution(ctx, root.Signer, root.Account)
	current, _, err := root.Store.CreateIssue(write, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Current", Author: "tester"})
	require.NoError(t, err)
	_, ordinary, _, err := root.Store.CloseIssue(write, current.ID, "done", "tester", "Verified", []db.Evidence{{Type: "commit", SHA: "def1234"}})
	require.NoError(t, err)
	relay := newRelayMatrixNode(t, "sqlite", "relay-member")
	enrollRelayMatrixReplica(t, root, relay, "relay", true)
	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	sink := &daemontest.CaptureHookSink{}
	publisher := httpd.NewEventPublisher(nil, sink)
	require.NoError(t, federation.SyncFederationOnceWithPulledEvents(ctx, relay.Store, binding, relay.Credential, client.Opts{}, publisher.Events, relay.Credentials))
	rows, err := relay.Store.EventsByUIDs(ctx, relay.Project.ID, []string{historical.UID, ordinary.UID})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	var closes []string
	for _, event := range sink.Events {
		if event.Type == "issue.closed" {
			closes = append(closes, event.UID)
		}
	}
	require.Equal(t, []string{ordinary.UID}, closes)
}
