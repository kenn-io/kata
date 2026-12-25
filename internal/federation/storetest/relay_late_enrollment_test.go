package storetest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R1/R4: enrolling an explicitly shared populated project must include its
// existing content and root creation proof, including a leaf joining later.
func TestRelayLateEnrollmentPopulatedProject(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { runRelayLateEnrollment(t, backend, false, false) })
	}
}

// R4/R5: late enrollment must bootstrap signed current state even after source
// history compaction; receipt-only transport cannot restore an absent entity.
func TestRelayLateEnrollmentCompactedProject(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { runRelayLateEnrollment(t, backend, true, false) })
	}
}

// R3/R5: a newly enrolled replica must verify retained creation receipts issued
// before a signed root-key rotation, through both the root and relay hops.
func TestRelayLateEnrollmentAfterKeyRotation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { runRelayLateEnrollment(t, backend, false, true) })
	}
}

// A fresh relay must install a signed baseline before pulling mutations for
// entities that only exist in that baseline after the root has purged history.
func TestRelayLateEnrollmentAfterPurgeBeforeInitialSync(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			replica := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), pin))
			writeContext := feddb.WithRootAttribution(t.Context(), root.Signer, root.Account)
			purged, _, err := root.Store.CreateIssue(writeContext, db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Purged history"})
			require.NoError(t, err)
			retained, _, err := root.Store.CreateIssue(writeContext, db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Current shared issue"})
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(t.Context(), purged.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, replica, "replica-project", false)
			title := "Updated before initial sync"
			_, _, _, err = root.Store.EditIssue(writeContext, db.EditIssueParams{IssueID: retained.ID, Actor: "source-agent", Title: &title})
			require.NoError(t, err)
			binding, err := replica.Store.FederationBindingByProject(t.Context(), replica.Project.ID)
			require.NoError(t, err)
			bootstrap := root.Store.(feddb.RelayResetBootstrapStore)
			required, err := bootstrap.RelayEnrollmentNeedsReset(t.Context(), binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, required, "the purged history requires a signed baseline")
			require.NoError(t, federation.SyncFederationOnce(t.Context(), replica.Store, binding, replica.Credential))
			got, err := replica.Store.IssueByUID(t.Context(), retained.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, title, got.Title)
			require.Equal(t, "company-member", got.AccountableActor)
			quarantines, err := replica.Store.ActiveFederationQuarantinesByProject(t.Context(), replica.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines, "a baseline-first bootstrap must not quarantine the pending root mutation")
		})
	}
}

// An issue is created with a link to an unshared project, then the link is removed.
// The root withholds the creation because its payload names the unshared project,
// retains the later assignment, and adds a snapshot after it. The relay must forward
// the signed checkpoint rather than replay the assignment before the leaf knows the issue.
func TestRelayLeafRecoversLateSnapshot(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(ctx, "shared-project")
			require.NoError(t, err)
			root.Project = project
			privateProject, err := root.Store.CreateProject(ctx, "unshared-project")
			require.NoError(t, err)
			privateIssue, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: privateProject.ID, Author: "source-agent", Title: "Private peer"})
			require.NoError(t, err)
			issue, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Shared issue", Links: []db.InitialLink{{ToNumber: privateIssue.ID, Type: "related"}}})
			require.NoError(t, err)
			links, err := root.Store.LinksByIssue(ctx, issue.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)
			_, err = root.Store.DeleteLinkAndEvent(ctx, links[0], db.LinkEventParams{
				EventType: "issue.unlinked", EventIssueID: issue.ID, Actor: "source-agent",
				FromUID: issue.UID, ToUID: privateIssue.UID, FromShortID: issue.ShortID, ToShortID: privateIssue.ShortID,
			})
			require.NoError(t, err)
			owner := "source-agent"
			assigned, err := root.Store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: owner})
			require.NoError(t, err)
			assignment := assigned.Event
			require.Equal(t, "issue.assigned", assignment.Type)
			_, err = root.Store.EnableProjectFederation(ctx, project.ID, root.Account)
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.Store.PinRootAuthority(ctx, pin))
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-alias", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			history, err := relay.Store.EventsByUIDs(ctx, relay.Project.ID, []string{assignment.UID})
			require.NoError(t, err)
			require.NotEmpty(t, history, "the relay retains the assignment")
			boundaries, err := relay.Store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: relay.Project.ID, IssueUID: issue.UID, ThroughID: history[0].ID, Types: []string{"issue.created", "issue.snapshot"}, Limit: 1})
			require.NoError(t, err)
			require.Empty(t, boundaries, "no creation or snapshot precedes the retained assignment")
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-alias", false)
			binding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			required, err := relay.Store.(feddb.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, required, "a retained late snapshot must select signed reset")

			federationtest.SyncRelayMatrixNode(t, leaf)
			got, err := leaf.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, issue.Title, got.Title)
			require.NotNil(t, got.Owner)
			require.Equal(t, owner, *got.Owner)
		})
	}
}

func runRelayLateEnrollment(t *testing.T, backend string, compact, rotate bool) {
	t.Helper()
	root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
	personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
	leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
	project, err := root.Store.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), pin))
	issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Content before enrollment"})
	require.NoError(t, err)
	var comment db.Comment
	var legacy db.Issue
	if compact {
		signed := feddb.WithRootAttribution(t.Context(), root.Signer, root.Account)
		comment, _, err = root.Store.CreateComment(signed, db.CreateCommentParams{IssueID: issue.ID, Author: "source-agent", Teammate: "writer", Body: "Original reply"})
		require.NoError(t, err)
		title := "Current state after history compaction"
		_, _, _, err = root.Store.EditIssue(signed, db.EditIssueParams{IssueID: issue.ID, Actor: "maintenance-agent", Title: &title})
		require.NoError(t, err)
		_, _, _, err = root.Store.EditComment(signed, db.EditCommentParams{IssueID: issue.ID, CommentUID: comment.UID, Actor: "maintenance-agent", Body: "Current reply"})
		require.NoError(t, err)
		legacy, _, err = root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Author: "historical-agent", Title: "Legacy source without receipt"})
		require.NoError(t, err)
		executor := root.Store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		query := "DELETE FROM events WHERE project_id=?"
		if backend == "postgres" {
			query = "DELETE FROM events WHERE project_id=$1"
		}
		_, err := executor.ExecContext(t.Context(), query, project.ID)
		require.NoError(t, err)
	}
	if rotate {
		nextPublic, nextPrivate, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		next := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: pin.AuthorityUID, KeyID: db.RootPublicKeyID(nextPublic), PublicKey: nextPublic}
		transition, err := feddb.SignRootKeyTransition(pin, next, root.Signer.PrivateKey)
		require.NoError(t, err)
		require.NoError(t, root.Store.RotateRootAuthority(t.Context(), transition))
		root.UseRootKey(t, nextPrivate)
	}
	federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
	federationtest.SyncRelayMatrixNode(t, personal)
	personalProject, err := personal.Store.ProjectByID(t.Context(), personal.Project.ID)
	require.NoError(t, err)
	require.Equal(t, "personal-alias", personalProject.Name)
	_, err = personal.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err, "enrollment must bootstrap existing shared content")
	federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
	var preBootstrap db.Issue
	if compact {
		leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
		require.NoError(t, err)
		bootstrap := personal.Store.(feddb.RelayResetBootstrapStore)
		resetRequired, err := bootstrap.RelayEnrollmentNeedsReset(t.Context(), leafBinding.RelayConfig.BindingUID)
		require.NoError(t, err)
		require.True(t, resetRequired, "the intermediate relay advertises its forwarded compacted checkpoint")
		preBootstrap, _, err = leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: "leaf-agent", Title: "Created before first checkpoint"})
		require.NoError(t, err)
	}
	if compact {
		leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
		require.NoError(t, err)
		err = federation.SyncFederationOnce(t.Context(), leaf.Store, leafBinding, leaf.Credential)
		require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush, "the intermediate must wait for root acceptance before forwarding the checkpoint")
		federationtest.SyncRelayMatrixNode(t, personal)
		err = federation.SyncFederationOnce(t.Context(), leaf.Store, leafBinding, leaf.Credential)
		require.NoError(t, err)
	} else {
		federationtest.SyncRelayMatrixNode(t, leaf)
	}
	if compact {
		retained, err := leaf.Store.IssueByUID(t.Context(), preBootstrap.UID, db.IncludeDeletedYes)
		require.NoError(t, err, "installing the older forwarded checkpoint must preserve the child's accepted local event")
		require.Equal(t, preBootstrap.Title, retained.Title)
		require.Equal(t, "leaf-agent", retained.Author)
		require.Equal(t, "company-member", retained.AccountableActor)
		proof, err := leaf.Store.EntityAttribution(t.Context(), project.UID, "issue", preBootstrap.UID)
		require.NoError(t, err)
		require.NoError(t, db.VerifyRootReceipt(pin, proof))
	}
	leafProject, err := leaf.Store.ProjectByID(t.Context(), leaf.Project.ID)
	require.NoError(t, err)
	require.Equal(t, "leaf-alias", leafProject.Name)
	_, err = leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err, "late leaf must receive existing relayed content")
	proof, err := leaf.Store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
	require.NoError(t, err)
	require.NoError(t, db.VerifyRootReceipt(pin, proof))
	if compact {
		for _, node := range []*federationtest.RelayMatrixNode{personal, leaf} {
			current, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, "Current state after history compaction", current.Title)
			require.Equal(t, "source-agent", current.Author)
			require.Equal(t, "company-member", current.AccountableActor)
			replies, err := node.Store.CommentsByIssue(t.Context(), current.ID)
			require.NoError(t, err)
			require.Len(t, replies, 1)
			require.Equal(t, "Current reply", replies[0].Body)
			require.Equal(t, comment.UID, replies[0].UID)
			require.Equal(t, "source-agent", replies[0].Author)
			require.Equal(t, "writer", replies[0].Teammate)
			require.Equal(t, "company-member", replies[0].AccountableActor)
			historical, err := node.Store.IssueByUID(t.Context(), legacy.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, "legacy", historical.Verification)
			require.Empty(t, historical.AccountableActor)
		}
	}
}
