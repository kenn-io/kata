package storetest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type bridgeTestSQL interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// An upgraded relay bridge with a stuck offline-moved task refuses sync before
// pulling or resetting, still drains unrelated local work, lets the user
// disconnect cleanly without 409 federation_lifecycle_blocked, and reconnects
// once the task is moved back.
func TestStuckBridgeOfflineMoveRefusesDrainsUnrelatedAndDisconnectsCleanly(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			project, err := root.Store.CreateProject(ctx, "bridge-offline-move")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleHub,
				HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
			})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(ctx, db.RootKeyPin{
				ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(),
				KeyID: db.RootPublicKeyID(public), PublicKey: public,
			}))
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "bridge-alias", false)
			// Create a root issue and sync before disconnecting so root can
			// purge it later without pending-push refusal.
			purged, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: project.ID, Title: "Root purge", Author: "root-member",
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			// Capture the relay binding and relay_config so we can simulate an
			// upgraded bridge that reconnected while carrying an offline-moved task.
			sqlStore := relay.Store.(bridgeTestSQL)
			bindingBefore, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			var savedRelayConfig sql.NullString
			require.NoError(t, sqlStore.QueryRowContext(ctx,
				`SELECT relay_config FROM federation_bindings WHERE project_id = $1`, relay.Project.ID).Scan(&savedRelayConfig))
			_, err = relay.Store.LeaveFederationReplica(ctx, relay.Project.ID)
			require.NoError(t, err)

			privateProj, err := relay.Store.CreateProject(ctx, "bridge-private")
			require.NoError(t, err)
			privTask, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: privateProj.ID, Title: "Private offline task", Author: "relay-member",
			})
			require.NoError(t, err)
			movedIn, err := relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: privTask.ID, FromProjectID: privateProj.ID, ToProjectID: relay.Project.ID,
				IfMatchRev: privTask.Revision, Actor: "relay-member",
			})
			require.NoError(t, err)
			require.Len(t, movedIn.Warnings, 1)

			// Re-insert the connected relay binding directly via SQL (simulating
			// a bridge bound before offline-move refusal existed), plus a
			// comment on the offline-moved task (which enters the relay outbox),
			// an unrelated task, and an unrelated root purge.
			reconnectBinding := db.FederationBinding{
				ProjectID:            relay.Project.ID,
				Role:                 bindingBefore.Role,
				HubURL:               bindingBefore.HubURL,
				HubProjectID:         bindingBefore.HubProjectID,
				HubProjectUID:        bindingBefore.HubProjectUID,
				ReplayHorizonEventID: bindingBefore.ReplayHorizonEventID,
				PullCursorEventID:    bindingBefore.PullCursorEventID,
				PushEnabled:          true,
				PushCursorEventID:    bindingBefore.PushCursorEventID,
				Actor:                bindingBefore.Actor,
				Enabled:              true,
			}
			_, err = relay.Store.UpsertFederationBinding(ctx, reconnectBinding)
			require.ErrorIs(t, err, db.ErrPrivateIssues)

			_, err = sqlStore.ExecContext(ctx, `INSERT INTO federation_bindings(
				project_id,role,hub_url,hub_project_id,hub_project_uid,replay_horizon_event_id,
				pull_cursor_event_id,push_enabled,push_cursor_event_id,bound_actor,allow_insecure,enabled,relay_config)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
				relay.Project.ID, string(bindingBefore.Role), bindingBefore.HubURL,
				bindingBefore.HubProjectID, bindingBefore.HubProjectUID,
				bindingBefore.ReplayHorizonEventID, bindingBefore.PullCursorEventID,
				1, bindingBefore.PushCursorEventID, bindingBefore.Actor, 0, 1, savedRelayConfig)
			require.NoError(t, err)

			// Write a comment on the offline-moved task (queues in relay outbox),
			// an unrelated local task, and a root purge that would trigger reset.
			_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: movedIn.Issue.ID, Author: "relay-member", Body: "must not reach root",
			})
			require.NoError(t, err)
			unrelated, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: relay.Project.ID, Title: "Unrelated relay work", Author: "relay-member",
			})
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), purged.ID, "root-member", nil)
			require.NoError(t, err)

			// Syncing the stuck bridge must refuse with PrivateIssuesError without
			// resetting or deleting the local task, while still draining the
			// unrelated same-epoch delivery.
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			cred, found, err := relay.Credentials.FederationCredential(ctx, relay.Project.UID)
			require.NoError(t, err)
			require.True(t, found)

			err = federation.SyncFederationOnce(ctx, relay.Store, binding, cred, relay.Credentials)
			refusal, ok := errors.AsType[*db.PrivateIssuesError](err)
			require.True(t, ok, "stuck relay sync must refuse, got %v", err)
			require.True(t, refusal.OfflineMove)
			require.True(t, refusal.Connected)

			// Private task stays local and never reaches root; unrelated task drained.
			_, err = root.Store.IssueByUID(ctx, privTask.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			gotUnrelated, err := root.Store.IssueByUID(ctx, unrelated.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Unrelated relay work", gotUnrelated.Title)
			preserved, err := relay.Store.IssueByUID(ctx, privTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, relay.Project.ID, preserved.ProjectID)

			// Disconnecting must succeed (no 409 federation_lifecycle_blocked).
			_, err = replica.PrepareFederationReplicaLeave(ctx, relay.Store, relay.Credentials, relay.Project.ID, "")
			require.NoError(t, err)
			_, err = replica.LeaveFederationReplica(ctx, relay.Store, relay.Credentials, nil, relay.Project.ID)
			require.NoError(t, err)

			// Move the private task back to its local home, then reconnect with a
			// fresh relay enrollment and sync.
			_, err = relay.Store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: preserved.ID, FromProjectID: relay.Project.ID, ToProjectID: privateProj.ID,
				IfMatchRev: preserved.Revision, Actor: "relay-member",
			})
			require.NoError(t, err)
			apiClient, err := client.NewWithBearer(ctx, root.HTTP.URL, root.UserToken)
			require.NoError(t, err)
			downstream := false
			resp, err := apiClient.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{
				Body: &generated.CreateFederationEnrollmentBody{
					ProjectID: root.Project.ID, SpokeInstanceUID: relay.Store.InstanceUID(),
					Capabilities: "claim,pull,push",
					Relay:        &generated.RelayEnrollmentOptions{ProtocolVersion: 1, ServeDownstream: &downstream},
				},
			})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
			var grant api.FederationEnrollmentOut
			require.NoError(t, json.Unmarshal(resp.Body, &grant))
			require.NotNil(t, grant.Relay)

			reconnectBinding.Actor = grant.Actor
			_, err = relay.Store.UpsertFederationBinding(ctx, reconnectBinding)
			require.NoError(t, err)
			relay.Credential = config.FederationCredential{
				HubURL: root.HTTP.URL, HubProjectID: root.Project.ID,
				Token: grant.Token, Actor: grant.Actor, Capabilities: grant.Capabilities,
			}
			require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relay.Credential))
			require.NoError(t, federation.PinRelayRootAuthority(ctx, relay.Store, *grant.Relay))
			_, err = relay.Store.SetRelayBindingConfig(ctx, relay.Project.ID, db.RelayBindingConfig{
				ProtocolVersion: grant.Relay.ProtocolVersion, BindingUID: grant.Relay.BindingUID,
				UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID, AuthorityUID: grant.Relay.Root.AuthorityUID,
				HubPath: grant.Relay.HubPath, LocalActor: relay.Account, ServeDownstream: false,
				ResetEpoch: grant.Relay.ResetEpoch,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			_, err = root.Store.IssueByUID(ctx, privTask.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}
