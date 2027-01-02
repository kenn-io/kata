package storetest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// A bridged spoke keeps Beads import mappings across a hub purge and relay
// checkpoint reset, so the next Beads import reports unchanged instead of
// creating duplicate issues, comments, and links.
func TestRelayPurgeKeepsBeadsImportMappings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "beads-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)

			base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			batch := db.ImportBatchParams{
				ProjectID:         relay.Project.ID,
				Source:            "beads",
				Actor:             relay.Account,
				SourceOwnsContent: true,
				Items: []db.ImportItem{
					{
						ExternalID: "bd-1",
						Title:      "First Beads task",
						Body:       "Original description",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base,
						UpdatedAt:  base,
						Labels:     []string{"sync"},
						Comments: []db.ImportComment{
							{ExternalID: "bd-c-1", Author: relay.Account, Body: "Imported note", CreatedAt: base.Add(time.Minute)},
						},
						Links: []db.ImportLink{
							{Type: "blocks", TargetExternalID: "bd-2"},
						},
					},
					{
						ExternalID: "bd-2",
						Title:      "Second Beads task",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base.Add(2 * time.Minute),
						UpdatedAt:  base.Add(2 * time.Minute),
					},
					{
						ExternalID: "bd-purged",
						Title:      "Purged Beads task",
						Body:       "secret-body-must-not-linger",
						Author:     relay.Account,
						Status:     "open",
						CreatedAt:  base.Add(3 * time.Minute),
						UpdatedAt:  base.Add(3 * time.Minute),
					},
				},
			}

			first, _, err := relay.Store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 3, first.Created)
			require.Equal(t, 1, first.Comments)
			require.Equal(t, 1, first.Links)
			federationtest.SyncRelayMatrixNode(t, relay)

			purgedMapping, err := relay.Store.ImportMappingBySource(ctx, relay.Project.ID, "beads", "issue", "bd-purged")
			require.NoError(t, err)
			purgedLocal, err := relay.Store.IssueByID(ctx, *purgedMapping.IssueID)
			require.NoError(t, err)
			purgedOnRoot, err := root.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.NoError(t, err)

			beforeBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, purgedOnRoot.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			afterBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Greater(t, afterBinding.RelayConfig.ResetEpoch, beforeBinding.RelayConfig.ResetEpoch, "purge must advance the relay reset epoch")
			_, err = relay.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			// Purged issue's source_snapshot must NOT linger in federation_reset_import_mappings.
			sqlStore := relay.Store.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			var lingering int
			require.NoError(t, sqlStore.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`,
				relay.Project.ID).Scan(&lingering))
			require.Zero(t, lingering, "relay reset must discard unmatched saved import mappings")

			// Surviving link mapping must be restored before re-import.
			linkMap, err := relay.Store.ImportMappingBySource(ctx, relay.Project.ID, "beads", "link", db.ImportLinkExternalID("bd-1", db.ImportLink{Type: "blocks", TargetExternalID: "bd-2"}))
			require.NoError(t, err)
			require.NotNil(t, linkMap.LinkID)

			// Re-running the Beads import for the two surviving tasks must stay idempotent.
			surviving := batch
			surviving.Items = batch.Items[:2]
			repeat, _, err := relay.Store.ImportBatch(ctx, surviving)
			require.NoError(t, err)
			require.Equal(t, 0, repeat.Created)
			require.Equal(t, 2, repeat.Unchanged)
			require.Equal(t, 0, repeat.Comments)
			require.Equal(t, 0, repeat.Links)
		})
	}
}

// A direct spoke keeps Beads import mappings across a hub purge reset and
// discards purged issue bodies once baseline replay completes.
func TestDirectSpokePurgeKeepsBeadsImportMappings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			hubProject, err := hub.CreateProject(ctx, "beads-direct")
			require.NoError(t, err)
			hubBinding, err := hub.EnableProjectFederation(ctx, hubProject.ID, "admin")
			require.NoError(t, err)
			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID: &hubProject.ID, SpokeInstanceUID: spoke.InstanceUID(), Capabilities: "pull,push", Actor: "member",
			})
			require.NoError(t, err)
			spokeProject, err := spoke.CreateProjectWithUID(ctx, "beads-direct", hubProject.UID)
			require.NoError(t, err)
			binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: spokeProject.ID, Role: db.FederationRoleSpoke, HubURL: httpHub.URL,
				HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID,
				ReplayHorizonEventID: hubBinding.ReplayHorizonEventID, Actor: "member",
				Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
			cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: hubProject.ID, Token: grant.Token}

			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			batch := db.ImportBatchParams{
				ProjectID:         spokeProject.ID,
				Source:            "beads",
				Actor:             "member",
				SourceOwnsContent: true,
				Items: []db.ImportItem{
					{
						ExternalID: "bd-1",
						Title:      "Surviving task",
						Body:       "Surviving body",
						Author:     "member",
						Status:     "open",
						CreatedAt:  base,
						UpdatedAt:  base,
						Labels:     []string{"sync"},
						Comments: []db.ImportComment{
							{ExternalID: "bd-c-1", Author: "member", Body: "Imported note", CreatedAt: base.Add(time.Minute)},
						},
						Links: []db.ImportLink{
							{Type: "blocks", TargetExternalID: "bd-2"},
						},
					},
					{
						ExternalID: "bd-2",
						Title:      "Linked task",
						Author:     "member",
						Status:     "open",
						CreatedAt:  base.Add(2 * time.Minute),
						UpdatedAt:  base.Add(2 * time.Minute),
					},
					{
						ExternalID: "bd-purged",
						Title:      "Purged task",
						Body:       "secret-direct-body-must-not-linger",
						Author:     "member",
						Status:     "open",
						CreatedAt:  base.Add(3 * time.Minute),
						UpdatedAt:  base.Add(3 * time.Minute),
					},
				},
			}
			first, _, err := spoke.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 3, first.Created)

			syncOnce := func() {
				t.Helper()
				b, err := spoke.FederationBindingByProject(ctx, spokeProject.ID)
				require.NoError(t, err)
				binding = b
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))
			}
			syncOnce()

			purgedMap, err := spoke.ImportMappingBySource(ctx, spokeProject.ID, "beads", "issue", "bd-purged")
			require.NoError(t, err)
			purgedLocal, err := spoke.IssueByID(ctx, *purgedMap.IssueID)
			require.NoError(t, err)
			purgedHub, err := hub.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgedHub.ID, "admin", new("cleanup"))
			require.NoError(t, err)

			syncOnce()
			_, err = spoke.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			sqlStore := spoke.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			var lingering int
			require.NoError(t, sqlStore.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`,
				spokeProject.ID).Scan(&lingering))
			require.Zero(t, lingering, "direct spoke replay completion must discard purged import mappings")

			linkMap, err := spoke.ImportMappingBySource(ctx, spokeProject.ID, "beads", "link", db.ImportLinkExternalID("bd-1", db.ImportLink{Type: "blocks", TargetExternalID: "bd-2"}))
			require.NoError(t, err)
			require.NotNil(t, linkMap.LinkID)

			surviving := batch
			surviving.Items = batch.Items[:2]
			repeat, _, err := spoke.ImportBatch(ctx, surviving)
			require.NoError(t, err)
			require.Equal(t, 0, repeat.Created)
			require.Equal(t, 2, repeat.Unchanged)
			require.Equal(t, 0, repeat.Comments)
			require.Equal(t, 0, repeat.Links)
		})
	}
}
