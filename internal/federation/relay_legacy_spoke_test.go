package federation_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/jsonl"
)

// A newly accepted direct-spoke creation traverses a root and serving relay
// with its receipt, while the separate legacy ingest conformance case keeps
// pre-upgrade source labels unsigned.
func TestRelayLegacySpokeDelivery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, pinned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pinned=%t", backend, pinned), func(t *testing.T) {
				ctx := t.Context()
				root := newRelayMatrixNode(t, backend, "root-member")
				project, err := root.store.CreateProject(ctx, "shared-project")
				require.NoError(t, err)
				root.project = project
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
				require.NoError(t, err)
				if pinned {
					public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
					require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{
						ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(),
						KeyID: db.RootPublicKeyID(public), PublicKey: public,
					}))
					direct := newRelayMatrixNode(t, backend, "direct-member")
					enrollLegacyRelaySpoke(t, root, direct)
					syncRelayMatrixNode(t, direct)
					relay := newRelayMatrixNode(t, backend, "relay-member")
					leaf := newRelayMatrixNode(t, backend, "leaf-member")
					enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
					syncRelayMatrixNode(t, relay)
					enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
					syncRelayMatrixNode(t, leaf)

					issue, source, err := direct.store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: direct.project.ID, Title: "Direct spoke task", Author: "source-member",
					})
					require.NoError(t, err)
					syncRelayMatrixNode(t, direct)
					rootIssue, err := root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					_, err = root.store.PatchIssueMetadata(db.WithRootAttribution(ctx, root.signer, root.account), db.PatchIssueMetadataIn{
						IssueID: rootIssue.ID, Actor: "system", Patch: map[string]jsontext.Value{"notify.member": jsontext.Value(`"Scheduled date reached"`)},
					})
					require.NoError(t, err)
					syncRelayMatrixNode(t, relay)
					syncRelayMatrixNode(t, leaf)
					for _, node := range []*relayMatrixNode{relay, leaf} {
						mirrored, err := node.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
						require.NoError(t, err)
						require.Equal(t, issue.Title, mirrored.Title)
						require.Equal(t, issue.Author, mirrored.Author)
						require.JSONEq(t, `{"notify.member":"Scheduled date reached"}`, string(mirrored.Metadata))
						require.Equal(t, "verified", mirrored.Verification)
						require.Equal(t, root.account, mirrored.AccountableActor)
						receipt, err := node.store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
						require.NoError(t, err)
						require.Equal(t, direct.store.InstanceUID(), receipt.IngressInstanceUID)
						require.Equal(t, source.UID, receipt.EventUID)
						require.Equal(t, source.ContentHash, receipt.ContentHash)
						events, err := node.store.EventsByUIDs(ctx, node.project.ID, []string{source.UID})
						require.NoError(t, err)
						require.Len(t, events, 1)
						require.Equal(t, source.ContentHash, events[0].ContentHash)
						require.Equal(t, direct.store.InstanceUID(), events[0].OriginInstanceUID)
					}
				} else {
					direct := newRelayMatrixNode(t, backend, "direct-member")
					enrollLegacyRelaySpoke(t, root, direct)
					// The first ordinary pull negotiates the direct receipt stream before
					// this device creates local work.
					syncRelayMatrixNode(t, direct)

					issue, issueEvent, err := direct.store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: direct.project.ID, Title: "Pending direct task", Author: "device-author",
					})
					require.NoError(t, err)
					comment, commentEvent, err := direct.store.CreateComment(ctx, db.CreateCommentParams{
						IssueID: issue.ID, Author: "device-author", Body: "Pending direct comment",
					})
					require.NoError(t, err)
					pendingIssue, err := direct.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					require.Equal(t, "pending", pendingIssue.Verification)
					pendingComments, err := direct.store.CommentsByIssue(ctx, issue.ID)
					require.NoError(t, err)
					require.Len(t, pendingComments, 1)
					require.Equal(t, "pending", pendingComments[0].Verification)

					syncRelayMatrixNode(t, direct)
					verifiedIssue, err := direct.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					require.Equal(t, "verified", verifiedIssue.Verification)
					require.Equal(t, root.account, verifiedIssue.AccountableActor)
					verifiedComments, err := direct.store.CommentsByIssue(ctx, issue.ID)
					require.NoError(t, err)
					require.Len(t, verifiedComments, 1)
					require.Equal(t, comment.UID, verifiedComments[0].UID)
					require.Equal(t, "verified", verifiedComments[0].Verification)
					require.Equal(t, root.account, verifiedComments[0].AccountableActor)

					rootIssue, err := root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					require.Equal(t, "verified", rootIssue.Verification)
					rootComments, err := root.store.CommentsByIssue(ctx, rootIssue.ID)
					require.NoError(t, err)
					require.Len(t, rootComments, 1)
					require.Equal(t, "verified", rootComments[0].Verification)
					require.Equal(t, root.account, rootComments[0].AccountableActor)
					for _, item := range []struct{ kind, entity, event, hash string }{
						{"issue", issue.UID, issueEvent.UID, issueEvent.ContentHash},
						{"comment", comment.UID, commentEvent.UID, commentEvent.ContentHash},
					} {
						proof, err := direct.store.EntityAttribution(ctx, project.UID, item.kind, item.entity)
						require.NoError(t, err)
						require.Equal(t, item.event, proof.EventUID)
						require.Equal(t, item.hash, proof.ContentHash)
					}

				}
			})
		}
	}
}

func enrollLegacyRelaySpoke(t *testing.T, root, direct *relayMatrixNode) {
	t.Helper()
	status, raw := relayMatrixRequest(t, root, http.MethodPost, "/api/v1/federation/enrollments", "bootstrap-test-token", map[string]any{
		"project_id": root.project.ID, "spoke_instance_uid": direct.store.InstanceUID(), "capabilities": "claim,pull,push", "actor": root.account,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(raw, &grant))
	require.Nil(t, grant.Relay)
	adoptRelayMatrixReplica(t, root, direct, "direct-"+root.project.Name, grant)
}

func TestDirectReceiptPushOnlyRotation(t *testing.T) {
	ctx := t.Context()
	root := newRecoveryRoot(t, "sqlite")
	verified := createRootIssue(t, root, "Already signed")
	direct := newRelayMatrixNode(t, "sqlite", "direct-member")
	enrollLegacyRelaySpoke(t, root, direct)
	syncRelayMatrixNode(t, direct)
	before, err := direct.store.DirectReceiptState(ctx, direct.project.ID)
	require.NoError(t, err)
	require.True(t, before.SignsDirect)
	require.Positive(t, before.Sequence)

	grant, err := root.store.RotateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		ProjectID: &root.project.ID, SpokeInstanceUID: direct.store.InstanceUID(), Actor: root.account,
		Token: "push-only-token", Capabilities: "push",
	})
	require.NoError(t, err)
	direct.credential.Token, direct.credential.Capabilities = grant.Token, grant.Enrollment.Capabilities
	_, err = daemon.EnsureFederationReplica(ctx, direct.store, direct.credentials, nil, daemon.EnsureFederationReplicaParams{
		HubURL: root.http.URL, HubProjectID: root.project.ID, HubProjectUID: root.project.UID,
		ProjectName: direct.project.Name, ReplayHorizonEventID: 1, PushEnabled: true, Credential: direct.credential,
	})
	require.NoError(t, err)
	handler := *root.handler.Load()
	var guard http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events") {
			t.Error("push-only sync polled the hub")
		}
		handler.ServeHTTP(w, r)
	})
	root.handler.Store(&guard)

	create := func(title string) db.Issue {
		t.Helper()
		issue, _, err := direct.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: direct.project.ID, Title: title, Author: root.account})
		require.NoError(t, err)
		return issue
	}
	check := func(issue db.Issue, want string) {
		t.Helper()
		got, err := direct.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, want, got.Verification, issue.Title)
	}
	pending := create("Before push-only sync")
	check(pending, "pending")
	syncRelayMatrixNode(t, direct)
	_, err = root.store.IssueByUID(ctx, pending.UID, db.IncludeDeletedNo)
	require.NoError(t, err, "push-only sync should still publish the issue")
	check(pending, "legacy")
	check(create("After push-only sync"), "legacy")
	check(verified, "verified")
	after, err := direct.store.DirectReceiptState(ctx, direct.project.ID)
	require.NoError(t, err)
	before.SignsDirect = false
	require.Equal(t, before, after)
}

func TestDirectSignedCrossProjectLink(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRelayMatrixNode(t, backend, "root-member")
			writer := newRelayMatrixNode(t, backend, "writer")
			reader := newRelayMatrixNode(t, backend, "reader")
			join := func(name string) {
				t.Helper()
				project, err := root.store.CreateProject(ctx, name)
				require.NoError(t, err)
				root.project = project
				_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
				})
				require.NoError(t, err)
				for _, node := range []*relayMatrixNode{writer, reader} {
					enrollLegacyRelaySpoke(t, root, node)
					syncRelayMatrixNode(t, node)
				}
			}
			join("target")
			peer, _, err := writer.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: writer.project.ID, Title: "Peer", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, writer)
			syncRelayMatrixNode(t, reader)
			join("source")
			source, event, err := writer.store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: writer.project.ID, Title: "Linked issue", Author: root.account,
				Links: []db.InitialLink{{Type: "blocks", ToNumber: peer.ID}},
			})
			require.NoError(t, err)
			binding, err := writer.store.FederationBindingByProject(ctx, writer.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, writer.store, binding, writer.credential, writer.credentials))
			syncRelayMatrixNode(t, reader)

			var backup bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, root.store, &backup, jsonl.ExportOptions{IncludeDeleted: true}))
			restored := openRelayMatrixStore(t, backend, false)
			require.NoError(t, jsonl.Import(ctx, &backup, restored))
			for name, store := range map[string]db.Storage{"hub": root.store, "replica": reader.store, "restored": restored} {
				t.Run(name, func(t *testing.T) {
					project, err := store.ProjectByUID(ctx, root.project.UID)
					require.NoError(t, err)
					receipt, err := store.EntityAttribution(ctx, project.UID, "issue", source.UID)
					require.NoError(t, err)
					require.Equal(t, event.UID, receipt.EventUID)
					require.Equal(t, writer.store.InstanceUID(), receipt.IngressInstanceUID)
					require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
					mirrored, err := store.IssueByUID(ctx, source.UID, db.IncludeDeletedYes)
					require.NoError(t, err)
					links, err := store.LinksByIssue(ctx, mirrored.ID)
					require.NoError(t, err)
					require.Len(t, links, 1)
					require.Equal(t, peer.UID, links[0].ToIssueUID)
				})
			}
		})
	}
}

func TestDirectReceiptPushOnlyWhileAccessRestricted(t *testing.T) {
	ctx := t.Context()
	root := newRecoveryRoot(t, "sqlite")
	direct := newRelayMatrixNode(t, "sqlite", "direct-member")
	enrollLegacyRelaySpoke(t, root, direct)
	syncRelayMatrixNode(t, direct)
	issue, _, err := direct.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: direct.project.ID, Title: "Local task", Author: root.account})
	require.NoError(t, err)
	require.Equal(t, "pending", issue.Verification)
	direct.credential.Capabilities = "push"
	setVisibility := func(visibility string) {
		t.Helper()
		_, _, err := direct.store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: direct.project.UID, Visibility: visibility}, "admin")
		require.NoError(t, err)
	}
	setVisibility("teams")
	syncRelayMatrixNode(t, direct)
	_, err = root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	setVisibility("all")
	syncRelayMatrixNode(t, direct)
	got, err := direct.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "legacy", got.Verification)
}
