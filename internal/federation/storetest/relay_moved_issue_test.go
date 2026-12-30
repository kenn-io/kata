package storetest

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// A relay that keeps a shared task in a private project still serves the hub's
// copy to its own peers, even when they may not see the private project. They
// get nothing the relay wrote about the task while it was disconnected.
func TestRelayServesHubCopyOfLocallyMovedIssue(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, reset := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/reset=%t", backend, reset), func(t *testing.T) {
				checkRelayServesHubCopyOfLocallyMovedIssue(t, backend, reset)
			})
		}
	}
}

func checkRelayServesHubCopyOfLocallyMovedIssue(t *testing.T, backend string, reset bool) {
	t.Helper()
	ctx := t.Context()
	root := federationtest.NewRecoveryRoot(t, backend)
	rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
	issue, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Shared task", Body: "shared text", Author: root.Account})
	require.NoError(t, err)
	// A closed child still names its former parent after the link is gone.
	child, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Closed child", Author: root.Account})
	require.NoError(t, err)
	link, _, err := root.Store.CreateLinkAndEvent(rootCtx,
		db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: issue.ID, Type: "parent", Author: root.Account},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: child.ID, FromShortID: child.ShortID, FromUID: child.UID, ToShortID: issue.ShortID, ToUID: issue.UID, Actor: root.Account})
	require.NoError(t, err)
	_, _, _, err = root.Store.CloseIssue(rootCtx, child.ID, "done", root.Account, "Done", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	for _, ref := range []string{issue.UID, issue.ShortID} {
		duplicate, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Duplicate by " + ref, Author: root.Account})
		require.NoError(t, err)
		_, _, _, err = root.Store.CloseIssue(rootCtx, duplicate.ID, "done", root.Account, "Same task", []db.Evidence{{Type: "duplicate-of", IssueRef: ref}})
		require.NoError(t, err)
	}
	_, err = root.Store.DeleteLinkAndEvent(rootCtx, link,
		db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: child.ID, FromShortID: child.ShortID, FromUID: child.UID, ToShortID: issue.ShortID, ToUID: issue.UID, Actor: root.Account})
	require.NoError(t, err)
	relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
	federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	federationtest.SyncRelayMatrixNode(t, relay)

	if reset {
		// Work from this relay makes the hub answer the next enrollment with a reset.
		_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Relay task", Author: relay.Account})
		require.NoError(t, err)
		federationtest.SyncRelayMatrixNode(t, relay)
	}

	_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
	require.NoError(t, err)
	local, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: local.ID, Author: relay.Account, Body: "written before the move"})
	require.NoError(t, err)
	private, err := relay.Store.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	_, err = relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: local.ID, FromProjectID: relay.Project.ID, ToProjectID: private.ID, IfMatchRev: local.Revision, Actor: relay.Account})
	require.NoError(t, err)
	_, _, err = relay.Store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: private.UID, Visibility: "teams", Revision: 1}, "admin")
	require.NoError(t, err)

	reconnectRelay(t, root, relay)
	_, _, err = root.Store.CreateComment(rootCtx, db.CreateCommentParams{IssueID: issue.ID, Author: root.Account, Body: "written on the hub"})
	require.NoError(t, err)
	// A teammate links a shared task to the hub's copy of the private one.
	_, _, err = root.Store.CreateLinkAndEvent(rootCtx,
		db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: issue.ID, Type: "blocks", Author: root.Account},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: child.ID, FromShortID: child.ShortID, FromUID: child.UID, ToShortID: issue.ShortID, ToUID: issue.UID, Actor: root.Account})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)
	unlinked, err := relay.Store.LinksByIssue(ctx, local.ID)
	require.NoError(t, err)
	require.Empty(t, unlinked, "the private task gets no link from the hub")
	leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
	// The relay knows the leaf's account, but the private project's team does not include it.
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	_, _, err = relay.Store.CreateAPIToken(ctx, db.CreateAPITokenParams{Actor: "leaf-member", AdminActor: "admin", PlaintextToken: "leaf-on-relay-test-token"})
	require.NoError(t, err)
	relay.UserToken = "leaf-on-relay-test-token"
	federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
	federationtest.SyncRelayMatrixNode(t, leaf)

	copied, err := leaf.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "shared text", copied.Body)
	links, err := leaf.Store.LinksByIssue(ctx, copied.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	comments, err := leaf.Store.CommentsByIssue(ctx, copied.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "written on the hub", comments[0].Body)
	held, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, private.ID, held.ProjectID)

	// The hub's vector for the held task must not block later vectors.
	other, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Another task", Author: root.Account})
	require.NoError(t, err)
	var digests []string
	for _, embedded := range []db.Issue{issue, other} {
		artifact, err := embedding.NewArtifact(embedding.ArtifactIdentity{ProjectUID: root.Project.UID, IssueUID: embedded.UID, ProducerInstanceUID: root.Store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}, embedding.EmbedText(embedded.Title, embedded.Body), [][]float32{{1, 0}})
		require.NoError(t, err)
		durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, err)
		require.True(t, durable)
		digests = append(digests, artifact.Digest)
	}
	federationtest.SyncRelayMatrixNode(t, relay)
	_, err = relay.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, digests[1])
	require.NoError(t, err)
	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	pending, err := root.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Empty(t, pending)
}

// A task that leaves a disconnected bridge project and returns unedited is
// still there after the reconnect replaces the project's history.
func TestRelayResetKeepsIssueThatLeftAndReturned(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issue, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Shared task", Author: root.Account})
			require.NoError(t, err)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			// Work from this relay makes the hub answer the next enrollment with a reset.
			_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Relay task", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
			require.NoError(t, err)
			private, err := relay.Store.CreateProject(ctx, "private-project")
			require.NoError(t, err)
			for _, move := range [][2]int64{{relay.Project.ID, private.ID}, {private.ID, relay.Project.ID}} {
				current, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: move[0], ToProjectID: move[1], IfMatchRev: current.Revision, Actor: relay.Account})
				require.NoError(t, err)
			}
			reconnectRelay(t, root, relay)
			federationtest.SyncRelayMatrixNode(t, relay)
			kept, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, relay.Project.ID, kept.ProjectID)
		})
	}
}

// reconnectRelay enrolls a relay again and binds its existing local project.
func reconnectRelay(t *testing.T, upstream, relay *federationtest.RelayMatrixNode) {
	t.Helper()
	ctx := t.Context()
	apiClient, err := client.NewWithBearer(ctx, upstream.HTTP.URL, upstream.UserToken)
	require.NoError(t, err)
	downstream := true
	response, err := apiClient.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{
		ProjectID: upstream.Project.ID, SpokeInstanceUID: relay.Store.InstanceUID(), Capabilities: "claim,pull,push",
		Relay: &generated.RelayEnrollmentOptions{ProtocolVersion: 1, ServeDownstream: &downstream},
	}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(response.Body, &grant))
	_, err = relay.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: relay.Project.ID, Role: db.FederationRoleSpoke, HubURL: upstream.HTTP.URL, HubProjectID: upstream.Project.ID, HubProjectUID: upstream.Project.UID, Actor: grant.Actor, Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	relay.Credential.Token = grant.Token
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relay.Credential))
	require.NoError(t, federation.PinRelayRootAuthority(ctx, relay.Store, *grant.Relay))
	_, err = relay.Store.SetRelayBindingConfig(ctx, relay.Project.ID, db.RelayBindingConfig{ProtocolVersion: grant.Relay.ProtocolVersion, BindingUID: grant.Relay.BindingUID, UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID, AuthorityUID: grant.Relay.Root.AuthorityUID, HubPath: grant.Relay.HubPath, LocalActor: relay.Account, ServeDownstream: true, ResetEpoch: grant.Relay.ResetEpoch})
	require.NoError(t, err)
}
