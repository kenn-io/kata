package storetest

import (
	"strings"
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

			// Purge the third imported task on the hub so the bridged spoke installs
			// a fresh checkpoint reset.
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

			// Purged issue's source_snapshot must NOT linger in saved mapping metadata.
			for row, err := range relay.Store.ExportMeta(ctx) {
				require.NoError(t, err)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMetadataPrefix+relay.Project.UID+"."), "unmatched saved mapping lingered after relay reset: %s", row.Key)
				require.NotEqual(t, db.FederationImportMappingPendingPrefix+relay.Project.UID, row.Key)
				require.NotContains(t, row.Value, "secret-body-must-not-linger")
			}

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

// A direct spoke keeps Beads import mappings for an issue moved to another
// project even when the former project suffers a hub purge and resets BEFORE
// the destination project syncs the move, while still discarding purged bodies
// once sibling projects finish syncing.
func TestDirectSpokeMoveBeforeFormerProjectPurgeKeepsImportMappings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			srcHub, err := hub.CreateProject(ctx, "beads-src-hub")
			require.NoError(t, err)
			srcHubBinding, err := hub.EnableProjectFederation(ctx, srcHub.ID, "admin")
			require.NoError(t, err)
			dstHub, err := hub.CreateProject(ctx, "beads-dst-hub")
			require.NoError(t, err)
			dstHubBinding, err := hub.EnableProjectFederation(ctx, dstHub.ID, "admin")
			require.NoError(t, err)

			join := func(hubProj db.Project, hubBinding db.FederationBinding, localName string) (db.Project, db.FederationBinding, config.FederationCredential) {
				t.Helper()
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &hubProj.ID,
					SpokeInstanceUID: spoke.InstanceUID(),
					Capabilities:     "pull,push",
					Actor:            "member",
				})
				require.NoError(t, err)
				local, err := spoke.CreateProjectWithUID(ctx, localName, hubProj.UID)
				require.NoError(t, err)
				binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID:            local.ID,
					Role:                 db.FederationRoleSpoke,
					HubURL:               httpHub.URL,
					HubProjectID:         hubProj.ID,
					HubProjectUID:        hubProj.UID,
					ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
					Enabled:              true,
					PushEnabled:          true,
					Actor:                "member",
				})
				require.NoError(t, err)
				return local, binding, config.FederationCredential{HubURL: httpHub.URL, HubProjectID: hubProj.ID, Token: grant.Token}
			}

			srcLocal, srcBinding, srcCred := join(srcHub, srcHubBinding, "beads-src-spoke")
			dstLocal, dstBinding, dstCred := join(dstHub, dstHubBinding, "beads-dst-spoke")

			base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
			movedItem := db.ImportItem{
				ExternalID: "mv-1",
				Title:      "Moved Beads task",
				Body:       "Moved body",
				Author:     "member",
				Status:     "open",
				CreatedAt:  base,
				UpdatedAt:  base,
				Labels:     []string{"moved-label"},
				Comments: []db.ImportComment{
					{ExternalID: "mv-c-1", Author: "member", Body: "Moved note", CreatedAt: base.Add(time.Minute)},
				},
			}
			purgedItem := db.ImportItem{
				ExternalID: "mv-purged",
				Title:      "Purged in source",
				Body:       "purged-secret-must-disappear",
				Author:     "member",
				Status:     "open",
				CreatedAt:  base.Add(2 * time.Minute),
				UpdatedAt:  base.Add(2 * time.Minute),
			}
			first, _, err := spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: srcLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{movedItem, purgedItem},
			})
			require.NoError(t, err)
			require.Equal(t, 2, first.Created)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred))

			movedMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "mv-1")
			require.NoError(t, err)
			movedLocal, err := spoke.IssueByID(ctx, *movedMap.IssueID)
			require.NoError(t, err)
			purgedMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "mv-purged")
			require.NoError(t, err)
			purgedLocal, err := spoke.IssueByID(ctx, *purgedMap.IssueID)
			require.NoError(t, err)

			// Hub moves mv-1 from srcHub -> dstHub, then purges mv-purged in srcHub.
			hubMoved, err := hub.IssueByUID(ctx, movedLocal.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubMoved.ID, FromProjectID: srcHub.ID, ToProjectID: dstHub.ID,
				IfMatchRev: hubMoved.Revision, Actor: "admin",
			})
			require.NoError(t, err)
			hubPurged, err := hub.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, hubPurged.ID, "admin", new("cleanup"))
			require.NoError(t, err)

			// Spoke resets srcLocal (simulating source mid-replay before srcLocal finishes).
			srcBinding, err = spoke.FederationBindingByProject(ctx, srcLocal.ID)
			require.NoError(t, err)
			require.NoError(t, spoke.ResetFederatedProject(ctx, srcLocal.ID, srcBinding.ReplayHorizonEventID+1, 0))

			// Destination imports must already be guarded while sibling source is mid-replay.
			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{movedItem},
			})
			require.ErrorIs(t, err, db.ErrImportValidation)

			// Start an earlier destination pull BEFORE source finishes replay and emits handoff.
			oldPullID := "dst-pull-before-handoff"
			require.NoError(t, spoke.RecordFederationSyncPullStarted(db.WithFederationPullToken(ctx, oldPullID), dstLocal.ID, time.Now().UTC()))

			// Now finish syncing the FORMER project FIRST (replaying srcLocal and handing off to dstLocal).
			srcBinding, err = spoke.FederationBindingByProject(ctx, srcLocal.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))

			// A newer destination pull starts (arming a newer pull ID), then the older
			// overlapping pull finishes with an empty response: it must NOT expire the handoff.
			newPullID := "dst-pull-after-handoff"
			require.NoError(t, spoke.RecordFederationSyncPullStarted(db.WithFederationPullToken(ctx, newPullID), dstLocal.ID, time.Now().UTC()))
			dstBinding, err = spoke.FederationBindingByProject(ctx, dstLocal.ID)
			require.NoError(t, err)
			require.NoError(t, spoke.AdvanceFederationPullCursor(db.WithFederationBaselineComplete(db.WithFederationPullToken(ctx, oldPullID)), dstLocal.ID, dstBinding.PullCursorEventID))
			require.NoError(t, spoke.AdvanceFederationPullCursor(db.WithFederationBaselineComplete(ctx), dstLocal.ID, dstBinding.PullCursorEventID))
			require.NoError(t, spoke.RecordFederationHeldPullSuccess(ctx, dstLocal.ID, time.Now().UTC()))

			// Overlapping import into destination while move handoff is pending must be refused.
			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{movedItem},
			})
			require.ErrorIs(t, err, db.ErrImportValidation)

			// A fresh sync of destination arms the handoff, pulls the move, restores
			// mappings, and expires the handoff.
			dstBinding, err = spoke.FederationBindingByProject(ctx, dstLocal.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred))

			// Purged issue body must be gone from metadata once all sibling spokes synced.
			for row, err := range spoke.ExportMeta(ctx) {
				require.NoError(t, err)
				require.NotContains(t, row.Value, "purged-secret-must-disappear")
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMovePrefix), "leftover move mapping %s", row.Key)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMovePendingPrefix), "leftover move pending %s", row.Key)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMoveAnyPrefix), "leftover move any %s", row.Key)
			}

			// Reimporting mv-1 into destination project must be idempotent (zero duplicate issue or comment).
			repeat, _, err := spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{movedItem},
			})
			require.NoError(t, err)
			require.Equal(t, 0, repeat.Created)
			require.Equal(t, 1, repeat.Unchanged)
			require.Equal(t, 0, repeat.Comments)
		})
	}
}

func TestRelayPurgeDoesNotHandOffImportMappingsToRelaySiblings(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-first", false)
			federationtest.SyncRelayMatrixNode(t, relay)

			secondHubProject, err := root.Store.CreateProject(ctx, "second-hub-project")
			require.NoError(t, err)
			_, err = root.Store.EnableProjectFederation(ctx, secondHubProject.ID, "admin")
			require.NoError(t, err)
			root2 := &federationtest.RelayMatrixNode{
				Store: root.Store, HTTP: root.HTTP, Signer: root.Signer,
				UserToken: root.UserToken, Account: root.Account,
				Project: secondHubProject, Credentials: root.Credentials,
			}
			relay2 := &federationtest.RelayMatrixNode{
				Store: relay.Store, HTTP: relay.HTTP, Signer: relay.Signer,
				UserToken: relay.UserToken, Account: relay.Account,
				Credentials: relay.Credentials,
			}
			federationtest.EnrollRelayMatrixReplica(t, root2, relay2, "relay-second", false)
			federationtest.SyncRelayMatrixNode(t, relay2)

			base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
			res, _, err := relay.Store.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: relay.Project.ID, Source: "beads", Actor: relay.Account, SourceOwnsContent: true,
				Items: []db.ImportItem{{
					ExternalID: "relay-purged-1",
					Title:      "Purged relay Beads task",
					Body:       "relay-purged-secret-body",
					Author:     relay.Account,
					Status:     "open",
					CreatedAt:  base,
					UpdatedAt:  base,
				}},
			})
			require.NoError(t, err)
			require.Equal(t, 1, res.Created)
			federationtest.SyncRelayMatrixNode(t, relay)

			m, err := relay.Store.ImportMappingBySource(ctx, relay.Project.ID, "beads", "issue", "relay-purged-1")
			require.NoError(t, err)
			localIssue, err := relay.Store.IssueByID(ctx, *m.IssueID)
			require.NoError(t, err)
			hubIssue, err := root.Store.IssueByUID(ctx, localIssue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			_, err = root.Store.PurgeIssue(rootCtx, hubIssue.ID, root.Account, new("cleanup"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, relay2)

			// Negotiated relays must never retain purged bodies in move-handoff metadata.
			for row, err := range relay.Store.ExportMeta(ctx) {
				require.NoError(t, err)
				require.NotContains(t, row.Value, "relay-purged-secret-body")
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMovePrefix), "unexpected relay move mapping %s", row.Key)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMovePendingPrefix), "unexpected relay move pending %s", row.Key)
				require.False(t, strings.HasPrefix(row.Key, db.FederationImportMappingMoveAnyPrefix), "unexpected relay move any %s", row.Key)
			}
		})
	}
}

func TestDirectSpokeMoveCollisionAndLeaveCleanup(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend+"/move_collision_rejects_atomically", func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			srcHub, err := hub.CreateProject(ctx, "collide-src")
			require.NoError(t, err)
			srcHubBinding, err := hub.EnableProjectFederation(ctx, srcHub.ID, "admin")
			require.NoError(t, err)
			dstHub, err := hub.CreateProject(ctx, "collide-dst")
			require.NoError(t, err)
			dstHubBinding, err := hub.EnableProjectFederation(ctx, dstHub.ID, "admin")
			require.NoError(t, err)

			join := func(hubProj db.Project, hubBinding db.FederationBinding, localName string) (db.Project, db.FederationBinding, config.FederationCredential) {
				t.Helper()
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &hubProj.ID,
					SpokeInstanceUID: spoke.InstanceUID(),
					Capabilities:     "pull,push",
					Actor:            "member",
				})
				require.NoError(t, err)
				local, err := spoke.CreateProjectWithUID(ctx, localName, hubProj.UID)
				require.NoError(t, err)
				b, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID:            local.ID,
					Role:                 db.FederationRoleSpoke,
					HubURL:               httpHub.URL,
					HubProjectID:         hubProj.ID,
					HubProjectUID:        hubProj.UID,
					ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
					Enabled:              true,
					PushEnabled:          true,
					Actor:                "member",
				})
				require.NoError(t, err)
				cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: hubProj.ID, Token: grant.Token}
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, b, cred))
				return local, b, cred
			}
			srcLocal, srcBinding, srcCred := join(srcHub, srcHubBinding, "collide-src")
			dstLocal, dstBinding, dstCred := join(dstHub, dstHubBinding, "collide-dst")

			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			// Destination already owns external ID "dup-1" on a distinct issue.
			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{{
					ExternalID: "dup-1", Title: "Existing destination task", Author: "member",
					Status: "open", CreatedAt: base, UpdatedAt: base,
				}},
			})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred))
			dstExistingMap, err := spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "issue", "dup-1")
			require.NoError(t, err)

			// Source imports another issue with the same external ID plus comment and label.
			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: srcLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{
					{
						ExternalID: "dup-1", Title: "Source colliding task", Author: "member",
						Status: "open", Labels: []string{"collide-lbl"}, CreatedAt: base, UpdatedAt: base,
						Comments: []db.ImportComment{{ExternalID: "dup-1-c1", Author: "member", Body: "Source comment", CreatedAt: base.Add(time.Minute)}},
					},
					{
						ExternalID: "src-purge", Title: "Purged in source", Author: "member",
						Status: "open", CreatedAt: base, UpdatedAt: base,
					},
				},
			})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))

			srcMovedMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "dup-1")
			require.NoError(t, err)
			srcMovedIssue, err := spoke.IssueByID(ctx, *srcMovedMap.IssueID)
			require.NoError(t, err)
			srcPurgeMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "src-purge")
			require.NoError(t, err)
			srcPurgeIssue, err := spoke.IssueByID(ctx, *srcPurgeMap.IssueID)
			require.NoError(t, err)

			// Hub moves dup-1 into dstHub (hub has no local import_mappings) and purges src-purge.
			hubMoved, err := hub.IssueByUID(ctx, srcMovedIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubMoved.ID, FromProjectID: srcHub.ID, ToProjectID: dstHub.ID,
				IfMatchRev: hubMoved.Revision, Actor: "admin",
			})
			require.NoError(t, err)
			hubPurged, err := hub.IssueByUID(ctx, srcPurgeIssue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, hubPurged.ID, "admin", new("cleanup"))
			require.NoError(t, err)

			// Source resets first and hands off dup-1's mappings to dstLocal.
			srcBinding, err = spoke.FederationBindingByProject(ctx, srcLocal.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))

			// Destination syncing the colliding move must reject atomically (never splitting
			// comment/label ownership onto the moved issue while existing issue keeps dup-1).
			dstBinding, err = spoke.FederationBindingByProject(ctx, dstLocal.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred)
			require.Error(t, err)
			var collisionErr *db.ProjectMergeImportMappingCollisionError
			require.ErrorAs(t, err, &collisionErr)
			_, err = spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "comment", "dup-1-c1")
			require.ErrorIs(t, err, db.ErrNotFound, "comment mapping must not split onto colliding moved issue")
			_, err = spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "label", "dup-1:label:collide-lbl")
			require.ErrorIs(t, err, db.ErrNotFound, "label mapping must not split onto colliding moved issue")
			gotDstMap, err := spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "issue", "dup-1")
			require.NoError(t, err)
			require.Equal(t, *dstExistingMap.IssueID, *gotDstMap.IssueID)

			// Leaving the source clears dstLocal's move_any sentinel immediately so
			// ordinary destination imports are no longer blocked by a stale guard.
			_, err = spoke.LeaveFederationReplica(ctx, srcLocal.ID)
			require.NoError(t, err)
			for row, err := range spoke.ExportMeta(ctx) {
				require.NoError(t, err)
				require.NotEqual(t, db.FederationImportMappingMoveAnyPrefix+dstLocal.UID, row.Key)
			}
			afterLeave, _, err := spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{{
					ExternalID: "after-leave-ok", Title: "Unblocked after source leave", Author: "member",
					Status: "open", CreatedAt: base, UpdatedAt: base,
				}},
			})
			require.NoError(t, err)
			require.Equal(t, 1, afterLeave.Created)
		})

		t.Run(backend+"/both_reset_move_collision_keeps_destination_owner", func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			srcHub, err := hub.CreateProject(ctx, "both-reset-src")
			require.NoError(t, err)
			srcHubBinding, err := hub.EnableProjectFederation(ctx, srcHub.ID, "admin")
			require.NoError(t, err)
			dstHub, err := hub.CreateProject(ctx, "both-reset-dst")
			require.NoError(t, err)
			dstHubBinding, err := hub.EnableProjectFederation(ctx, dstHub.ID, "admin")
			require.NoError(t, err)

			join := func(hubProj db.Project, hubBinding db.FederationBinding, localName string) (db.Project, db.FederationBinding, config.FederationCredential) {
				t.Helper()
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID: &hubProj.ID, SpokeInstanceUID: spoke.InstanceUID(), Capabilities: "pull,push", Actor: "member",
				})
				require.NoError(t, err)
				local, err := spoke.CreateProjectWithUID(ctx, localName, hubProj.UID)
				require.NoError(t, err)
				b, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: httpHub.URL,
					HubProjectID: hubProj.ID, HubProjectUID: hubProj.UID,
					ReplayHorizonEventID: hubBinding.ReplayHorizonEventID, Enabled: true, PushEnabled: true, Actor: "member",
				})
				require.NoError(t, err)
				cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: hubProj.ID, Token: grant.Token}
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, b, cred))
				return local, b, cred
			}
			srcLocal, srcBinding, srcCred := join(srcHub, srcHubBinding, "both-reset-src")
			dstLocal, dstBinding, dstCred := join(dstHub, dstHubBinding, "both-reset-dst")

			base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: dstLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{
					{ExternalID: "shared-ext", Title: "Destination original", Author: "member", Status: "open", CreatedAt: base, UpdatedAt: base},
				},
			})
			require.NoError(t, err)
			// Create an unmapped hub issue in destination to purge so destination's
			// only saved mapping is consumed during intermediate materialization.
			dstHubPurge, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: dstHub.ID, Title: "Hub-created unmapped issue to purge", Author: "admin",
			})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred))
			dstOrigMap, err := spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "issue", "shared-ext")
			require.NoError(t, err)
			dstOrigIssue, err := spoke.IssueByID(ctx, *dstOrigMap.IssueID)
			require.NoError(t, err)

			_, _, err = spoke.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: srcLocal.ID, Source: "beads", Actor: "member", SourceOwnsContent: true,
				Items: []db.ImportItem{
					{ExternalID: "shared-ext", Title: "Source moved task", Author: "member", Status: "open", CreatedAt: base, UpdatedAt: base},
					{ExternalID: "src-purge", Title: "Purged in src", Author: "member", Status: "open", CreatedAt: base, UpdatedAt: base},
				},
			})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))
			srcMovedMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "shared-ext")
			require.NoError(t, err)
			srcMovedIssue, err := spoke.IssueByID(ctx, *srcMovedMap.IssueID)
			require.NoError(t, err)
			srcPurgeMap, err := spoke.ImportMappingBySource(ctx, srcLocal.ID, "beads", "issue", "src-purge")
			require.NoError(t, err)
			srcPurgeIssue, err := spoke.IssueByID(ctx, *srcPurgeMap.IssueID)
			require.NoError(t, err)

			// Move source issue to destination, then purge one issue in EACH project so both reset.
			hubMoved, err := hub.IssueByUID(ctx, srcMovedIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubMoved.ID, FromProjectID: srcHub.ID, ToProjectID: dstHub.ID,
				IfMatchRev: hubMoved.Revision, Actor: "admin",
			})
			require.NoError(t, err)
			hubSrcPurge, err := hub.IssueByUID(ctx, srcPurgeIssue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, hubSrcPurge.ID, "admin", new("src purge"))
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, dstHubPurge.ID, "admin", new("dst purge"))
			require.NoError(t, err)

			// Source resets first and hands off shared-ext; destination then resets and replays.
			srcBinding, err = spoke.FederationBindingByProject(ctx, srcLocal.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, srcBinding, srcCred))

			dstBinding, err = spoke.FederationBindingByProject(ctx, dstLocal.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred)
			require.Error(t, err)
			var collisionErr *db.ProjectMergeImportMappingCollisionError
			require.ErrorAs(t, err, &collisionErr)

			// Retry must also preserve original destination issue and its mapping!
			dstBinding, err = spoke.FederationBindingByProject(ctx, dstLocal.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke, dstBinding, dstCred)
			require.ErrorAs(t, err, &collisionErr)

			// Original destination issue must STILL exist and own shared-ext, not the moved issue.
			gotOrig, err := spoke.IssueByUID(ctx, dstOrigIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			gotMap, err := spoke.ImportMappingBySource(ctx, dstLocal.ID, "beads", "issue", "shared-ext")
			require.NoError(t, err)
			require.Equal(t, gotOrig.ID, *gotMap.IssueID)
		})
	}
}
