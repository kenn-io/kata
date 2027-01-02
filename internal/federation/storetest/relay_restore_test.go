package storetest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayRootRestoreResendsAcknowledgedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, source, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "First edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			second, secondSource, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Second edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
			require.ErrorContains(t, err, "root hub lost")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, relay)
			proof, err := relay.Store.EntityAttribution(ctx, relay.Project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, source.UID, proof.EventUID)
			for _, issue := range []db.Issue{first, second} {
				got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.UID, got.UID)
			}
			counts := map[string]int{source.UID: 0, secondSource.UID: 0}
			for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.Project.ID}) {
				require.NoError(t, err)
				if _, ok := counts[event.UID]; ok {
					counts[event.UID]++
				}
			}
			require.Equal(t, 1, counts[source.UID])
			require.Equal(t, 1, counts[secondSource.UID])
		})
	}
}

func TestRelayRootRestorePreservesAcknowledgedIssueEdit(t *testing.T) {
	ctx := t.Context()
	root := federationtest.NewRecoveryRoot(t, "sqlite")
	relay := federationtest.NewRelayMatrixNode(t, "sqlite", "relay-member")
	federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	federationtest.SyncRelayMatrixNode(t, relay)
	issue, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Original", Author: relay.Account})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)
	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	records := collectPreparedRelayBackupRecords(t, root.Store)
	_, err = root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, relay)
	current, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	title := "Updated"
	_, _, changed, err := relay.Store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.Account})
	require.NoError(t, err)
	require.True(t, changed)
	federationtest.SyncRelayMatrixNode(t, relay)
	got, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, title, got.Title)
	restored := newRelayBackupRestoreStore(t, "sqlite")
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	root.Store = restored
	root.Serve(t)
	binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
	for range 3 {
		federationtest.SyncRelayMatrixNode(t, relay)
	}
	got, err = restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, title, got.Title)
}

func TestRelayRootRestoreResendsForwardedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.Project.ID, Title: "Forwarded edit", Author: leaf.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			second, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Later edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, relay)
			for _, issue := range []db.Issue{first, second} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRootRestoreWithOtherRelayHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			other := federationtest.NewRelayMatrixNode(t, backend, "other-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, other, "other-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, other)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			_, _, err := other.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.Project.ID, Title: "Other edit", Author: other.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, other)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			first, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.Project.ID, Title: "Leaf edit", Author: leaf.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Later edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootProof, err := restored.EntityAttribution(ctx, root.Project.UID, "issue", first.UID)
			require.NoError(t, err)
			relayProof, err := relay.Store.EntityAttribution(ctx, relay.Project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, rootProof, relayProof)
		})
	}
}

func TestRelayRootRestorePreparedCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			federationtest.SyncRelayMatrixNode(t, relay)
			first, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "First edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			second, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Second edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, relay)
			for _, issue := range []db.Issue{first, second} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRootRestorePreparedPriorEpoch(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, dependent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dependent=%t", backend, dependent), func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
				federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				federationtest.SyncRelayMatrixNode(t, relay)
				binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				checkpoint, err := root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
				require.NoError(t, err)
				records := collectPreparedRelayBackupRecords(t, root.Store)
				first, source, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Earlier edit", Author: relay.Account})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, relay)
				binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Equal(t, checkpoint.Translation.Authority.Epoch, binding.RelayConfig.ResetEpoch)
				installed := relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID)
				require.NotEmpty(t, installed)
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
				root.Store = restored
				root.Serve(t)
				var later db.Issue
				if dependent {
					current, lookupErr := relay.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
					require.NoError(t, lookupErr)
					_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: current.ID, Author: relay.Account, Body: "Dependent comment"})
				} else {
					later, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Later edit", Author: relay.Account})
				}
				require.NoError(t, err)
				for range 3 {
					federationtest.SyncRelayMatrixNode(t, relay)
				}
				got, err := restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				proof, err := restored.EntityAttribution(ctx, root.Project.UID, "issue", first.UID)
				require.NoError(t, err)
				require.Equal(t, source.UID, proof.EventUID)
				require.Equal(t, relay.Account, proof.SourceActor)
				count := 0
				for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.Project.ID}) {
					require.NoError(t, err)
					if event.UID == source.UID {
						count++
					}
				}
				require.Equal(t, 1, count)
				require.Equal(t, installed, relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID))
				grant, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
				require.NoError(t, err)
				require.Equal(t, checkpoint.Translation.Authority.Epoch, grant.RelayResetEpoch)
				if dependent {
					comments, err := restored.CommentsByIssue(ctx, got.ID)
					require.NoError(t, err)
					require.Len(t, comments, 1)
				} else {
					_, err = restored.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
				}
				quarantines, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Empty(t, quarantines)
			})
		}
	}
}

func TestRelayRootRestoreBeforeResetWasRequired(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			purged, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Issue to purge", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			rootIssue, err := root.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			first, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Acknowledged edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			grant, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, grant.RelayResetEpoch+1, binding.RelayConfig.ResetEpoch)
			required, err := restored.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.False(t, required)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRootRestoreBeforePurgedCreation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			purged, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Purged issue", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			rootIssue, err := root.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			kept, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Surviving issue", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = restored.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = relay.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = restored.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRootRestoreBeforePurgedLinkTarget(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			kept, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Surviving issue", Author: relay.Account})
			require.NoError(t, err)
			purged, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Purged target", Author: relay.Account})
			require.NoError(t, err)
			_, linkEvent, err := relay.Store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: kept.ID, ToIssueID: purged.ID, Type: "blocks", Author: relay.Account}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: kept.ID, Actor: relay.Account, FromUID: kept.UID, ToUID: purged.UID, FromShortID: kept.ShortID, ToShortID: purged.ShortID})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			rootIssue, err := root.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			later, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Later edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			_, err = relay.Store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch-1, 0)
			require.NoError(t, err)
			found := false
			for record, err := range relay.Store.ExportRelayState(ctx) {
				require.NoError(t, err)
				if row, ok := record.(*db.RelayOutboxExport); ok && row.SourceUID == linkEvent.UID {
					found = true
					require.True(t, row.Acknowledged, "a link to a purged target must stay settled")
				}
			}
			require.True(t, found)
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			for _, issue := range []db.Issue{kept, later} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			_, err = restored.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			quarantines, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}

func TestRelayRewindKeepsUnlinkWithMissingForeignTarget(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "first-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			otherProject, err := root.Store.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: otherProject.ID, Role: db.FederationRoleHub, HubProjectID: otherProject.ID, HubProjectUID: otherProject.UID, Enabled: true})
			require.NoError(t, err)
			otherRoot := &federationtest.RelayMatrixNode{HTTP: root.HTTP, UserToken: root.UserToken, Project: otherProject}
			otherRelay := &federationtest.RelayMatrixNode{Store: relay.Store, Account: relay.Account, Credentials: relay.Credentials}
			federationtest.EnrollRelayMatrixReplica(t, otherRoot, otherRelay, "other-replica", true)
			federationtest.SyncRelayMatrixNode(t, otherRelay)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			first, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "First issue", Author: root.Account})
			require.NoError(t, err)
			other, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: otherProject.ID, Title: "Other issue", Author: root.Account})
			require.NoError(t, err)
			_, _, err = root.Store.CreateLinkAndEvent(rootCtx, db.CreateLinkParams{FromIssueID: first.ID, ToIssueID: other.ID, Type: "blocks", Author: root.Account}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: first.ID, Actor: root.Account, FromUID: first.UID, ToUID: other.UID, FromShortID: first.ShortID, ToShortID: other.ShortID})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, otherRelay)
			federationtest.SyncRelayMatrixNode(t, relay)
			localFirst, err := relay.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			localOther, err := relay.Store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			links, err := relay.Store.LinksByIssue(ctx, localFirst.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)
			unlink, err := relay.Store.DeleteLinkAndEvent(ctx, links[0], db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: localFirst.ID, Actor: relay.Account, FromUID: first.UID, ToUID: other.UID, FromShortID: first.ShortID, ToShortID: other.ShortID})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			executor := root.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			_, err = executor.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, unlink.UID)
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.(db.RelayResetStore).CreateRelayReset(db.WithRelayPeerEventFeatures(ctx, db.SupportedEventFeatures), binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.LeaveFederationReplica(ctx, otherRelay.Project.ID)
			require.NoError(t, err)
			_, err = relay.Store.PurgeIssue(ctx, localOther.ID, "admin", nil)
			require.NoError(t, err)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = relay.Store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch-1, 0)
			require.NoError(t, err)
			found := false
			for record, err := range relay.Store.ExportRelayState(ctx) {
				require.NoError(t, err)
				if row, ok := record.(*db.RelayOutboxExport); ok && row.SourceUID == unlink.UID {
					found = true
					require.False(t, row.Acknowledged, "a foreign unlink must remain owed")
				}
			}
			require.True(t, found)
		})
	}
}

func TestRelayRootRestoreBeforePurgeCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			purged, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Purged edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			rootIssue, err := root.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			federationtest.SyncRelayMatrixNode(t, relay)
			installedCheckpoint := relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID)
			first, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Acknowledged edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			rootOnly, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Root edit after restore", Author: root.Account})
			require.NoError(t, err)
			later, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Queued edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			for _, issue := range []db.Issue{first, later} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			_, err = relay.Store.IssueByUID(ctx, rootOnly.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, installedCheckpoint, relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID))
			_, err = relay.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			quarantines, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
			for _, issue := range []db.Issue{first, later, rootOnly} {
				count := 0
				for event, err := range relay.Store.ExportEvents(ctx, db.ExportFilter{ProjectID: &relay.Project.ID}) {
					require.NoError(t, err)
					if event.Type == "issue.created" && event.IssueUID != nil && *event.IssueUID == issue.UID {
						count++
					}
				}
				require.Equal(t, 1, count)
			}
			_, err = restored.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayRootRestoreActivatedPriorCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			purge := func(title string) {
				issue, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: title, Author: relay.Account})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, relay)
				current, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				_, err = root.Store.PurgeIssue(ctx, current.ID, "admin", nil)
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			purge("First purge")
			records := collectPreparedRelayBackupRecords(t, root.Store)
			purge("Second purge")
			first, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Acknowledged edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			rootEdit, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Root edit", Author: root.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = relay.Store.IssueByUID(ctx, rootEdit.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRootRestoreKeepsQuarantine(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			var reject atomic.Bool
			upstream := root.HTTP
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/relay:accept") && reject.CompareAndSwap(true, false) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"rejected"}}`))
					return
				}
				upstream.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.HTTP = proxy
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			_, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "First edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			held, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Held edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			reject.Store(true)
			require.Error(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential))
			active, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Len(t, active, 1)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			reject.Store(false)
			require.ErrorIs(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), db.ErrFederationPushQuarantined)
			_, err = restored.IssueByUID(ctx, held.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayRestoreProbeErrorRetries(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			var failures atomic.Int32
			upstream := root.HTTP.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/relay:accept") {
					switch failures.Load() {
					case 2:
						failures.Add(-1)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"rejected"}}`))
						return
					case 1:
						failures.Add(-1)
						http.Error(w, "probe unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				upstream.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.HTTP = proxy
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "First edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			held, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Held edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			failures.Store(2)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "probe unavailable")
			active, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Empty(t, active)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, held.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRewindPreservesOtherStreams(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			upstream, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Upstream edit", Author: root.Account})
			require.NoError(t, err)
			artifact := relayBackupArtifact(t, root, upstream)
			_, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			proof, err := relay.Store.EntityAttribution(ctx, relay.Project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			for _, title := range []string{"First edit", "Second edit"} {
				_, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: title, Author: relay.Account})
				require.NoError(t, err)
			}
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			offered, err := relay.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
			require.NoError(t, err)
			require.Len(t, offered, 2)
			require.NoError(t, relay.Store.AckRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
			// Seed a nonzero outbound receipt cursor to verify rewind leaves it alone.
			executor := relay.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=? AND reset_epoch=1 AND stream=?`
			if backend == "postgres" {
				query = `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=$1 AND reset_epoch=1 AND stream=$2`
			}
			_, err = executor.ExecContext(ctx, query, binding.RelayConfig.BindingUID, db.RelayStreamReceipt)
			require.NoError(t, err)
			before := relayDeliveryState(t, relay.Store, binding.RelayConfig.BindingUID)
			beforeAttribution := relayAttributionState(t, relay.Store, relay.Project.ID)
			require.NotEmpty(t, before.inbox[db.RelayStreamEvent])
			require.NotEmpty(t, before.inbox[db.RelayStreamReceipt])
			require.NotEmpty(t, before.inbox[db.RelayStreamArtifact])
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Positive(t, before.cursors[stream].OfferedThrough)
				require.Positive(t, before.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, int64(17), before.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, int64(13), before.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			count, err := relay.Store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, offered[0].Sequence)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			after := relayDeliveryState(t, relay.Store, binding.RelayConfig.BindingUID)
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Equal(t, before.inbox[stream], after.inbox[stream])
				require.Equal(t, before.cursors[stream].OfferedThrough, after.cursors[stream].OfferedThrough)
				require.Equal(t, before.cursors[stream].AcceptedThrough, after.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, before.inbox[db.RelayStreamArtifact], after.inbox[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamArtifact], after.cursors[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamReceipt].EmittedThrough, after.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, before.cursors[db.RelayStreamReceipt].AcknowledgedThrough, after.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			retained, err := relay.Store.EntityAttribution(ctx, relay.Project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			require.Equal(t, proof, retained)
			require.ElementsMatch(t, beforeAttribution, relayAttributionState(t, relay.Store, relay.Project.ID))
			reopened, err := relay.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
			require.NoError(t, err)
			require.Equal(t, offered[1:], reopened)
		})
	}
}

type relayState struct {
	inbox   map[string][]db.RelayInboxExport
	cursors map[string]db.RelayCursorExport
}

func relayDeliveryState(t *testing.T, store db.Storage, binding string) relayState {
	t.Helper()
	state := relayState{inbox: make(map[string][]db.RelayInboxExport), cursors: make(map[string]db.RelayCursorExport)}
	for record, err := range store.ExportRelayState(t.Context()) {
		require.NoError(t, err)
		switch value := record.(type) {
		case *db.RelayInboxExport:
			if value.BindingUID == binding {
				state.inbox[value.Stream] = append(state.inbox[value.Stream], *value)
			}
		case *db.RelayCursorExport:
			if value.BindingUID == binding {
				state.cursors[value.Stream] = *value
			}
		}
	}
	return state
}

func relayAttributionState(t *testing.T, store db.Storage, projectID int64) []db.ImportRecord {
	t.Helper()
	var records []db.ImportRecord
	for record, err := range store.ExportAttribution(t.Context(), db.ExportFilter{ProjectID: &projectID}) {
		require.NoError(t, err)
		if record.ImportKind() == "federation_event_provenance" || record.ImportKind() == "federation_entity_provenance" {
			records = append(records, record)
		}
	}
	require.NotEmpty(t, records)
	return records
}

func TestRelayRootRestoreSiblingKeepsPulling(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, event, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "First edit", Author: author.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			second, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Second edit", Author: author.Account})
			require.NoError(t, err)
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			count := 0
			for got, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.Project.ID}) {
				require.NoError(t, err)
				if got.UID == event.UID {
					count++
				}
			}
			require.Equal(t, 1, count)
		})
	}
}

func TestRelayPurgeRemainsDeletedAfterLaterPush(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			issue, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Purge this edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			rootIssue, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			later, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Later edit", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = root.Store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRestoreCheckpointWaitsForCompactedCreation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, source, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Retained edit", Author: author.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			executor := sibling.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=? AND uid=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1 AND uid=$2"
			}
			_, err = executor.ExecContext(ctx, query, sibling.Project.ID, source.UID)
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "New root edit", Author: root.Account})
			require.NoError(t, err)
			binding, err := sibling.Store.FederationBindingByProject(ctx, sibling.Project.ID)
			require.NoError(t, err)
			checkpoint, err := restored.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			err = sibling.Store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			_, err = sibling.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRestoreCheckpointWaitsForOmittedReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Retained edit", Author: author.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			other, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "New root edit", Author: root.Account})
			require.NoError(t, err)
			binding, err := sibling.Store.FederationBindingByProject(ctx, sibling.Project.ID)
			require.NoError(t, err)
			checkpoint, err := restored.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			installer := sibling.Store.(db.RelayResetStore)
			err = installer.InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			require.ErrorContains(t, err, "checkpoint omitted retained receipt history")
			_, err = sibling.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = sibling.Store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Trigger recovery", Author: author.Account})
			require.NoError(t, err)
			authorBinding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, authorBinding, author.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, author)
			refreshed, err := restored.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			require.Greater(t, refreshed.Manifest.HistoryEventID, checkpoint.Manifest.HistoryEventID)
			require.NoError(t, installer.InstallRelayReset(ctx, binding.RelayConfig.BindingUID, refreshed.Manifest, refreshed.Snapshot, refreshed.Translation))
			for _, issue := range []db.Issue{first, other} {
				_, err := sibling.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRestoreSiblingCheckpointAfterReceiptCollision(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, event, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Retained edit", Author: author.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			binding, err := sibling.Store.FederationBindingByProject(ctx, sibling.Project.ID)
			require.NoError(t, err)
			older, err := restored.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			// Keep the older signed checkpoint while restoring the live root to
			// its backup, so the sibling can pull a reused position first.
			restored = newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			creator := restored
			second, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "New root edit", Author: root.Account})
			require.NoError(t, err)
			_, err = sibling.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			}).ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, event.UID)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, sibling)
			witnessKey := db.DisplacedRelayReceiptKey(root.Project.UID, event.UID)
			require.NotEmpty(t, relayRestoreMeta(t, sibling.Store, witnessKey))
			checkpoint, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			install := func(store db.Storage, cp db.RelayResetCheckpoint) error {
				return store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, cp.Manifest, cp.Snapshot, cp.Translation)
			}
			require.ErrorIs(t, install(sibling.Store, older), db.ErrFederationResetBlockedByPendingPush)
			err = install(sibling.Store, checkpoint)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			require.ErrorContains(t, err, "waits until the author relay syncs its next new edit")
			require.ErrorContains(t, err, "retry with a fresh root checkpoint")
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			backup := collectPreparedRelayBackupRecords(t, sibling.Store)
			backupStore := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, backupStore.ImportReplay(ctx, backup, db.ImportOptions{}))
			require.NotEmpty(t, relayRestoreMeta(t, backupStore, witnessKey))
			require.ErrorIs(t, install(backupStore, checkpoint), db.ErrFederationResetBlockedByPendingPush)
			removed := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, removed.ImportReplay(ctx, backup, db.ImportOptions{}))
			_, err = removed.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			}).ExecContext(ctx, `DELETE FROM issues WHERE uid=$1`, first.UID)
			require.NoError(t, err)
			require.NoError(t, install(removed, checkpoint))
			detached := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, detached.ImportReplay(ctx, backup, db.ImportOptions{}))
			_, err = detached.(db.RelayLocalDetacher).DetachRelayReplicaLocally(ctx, sibling.Project.ID)
			require.NoError(t, err)
			require.Empty(t, relayRestoreMeta(t, detached, witnessKey))
			_, err = detached.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Trigger recovery", Author: author.Account})
			require.NoError(t, err)
			authorBinding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, authorBinding, author.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			require.Empty(t, relayRestoreMeta(t, sibling.Store, witnessKey))
			proof, err := sibling.Store.EntityAttribution(ctx, root.Project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, event.Actor, proof.SourceActor)
			refreshed, err := restored.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			require.NoError(t, install(sibling.Store, refreshed))
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			federationtest.SyncRelayMatrixNode(t, sibling)
			federationtest.SyncRelayMatrixNode(t, author)
			rootIssue, err := restored.IssueByUID(ctx, first.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = restored.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			purged, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			require.NotEmpty(t, relayRestoreMeta(t, backupStore, witnessKey))
			require.NoError(t, install(backupStore, purged))
			require.Empty(t, relayRestoreMeta(t, backupStore, witnessKey))
			_, err = backupStore.IssueByUID(ctx, first.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayRestoreForwardsReissuedReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			child := federationtest.NewRelayMatrixNode(t, backend, "child-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, child, "child-project", true)
			federationtest.SyncRelayMatrixNode(t, child)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			first, event, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Retained edit", Author: author.Account})
			require.NoError(t, err)
			for _, node := range []*federationtest.RelayMatrixNode{author, relay, child} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			childBinding, err := child.Store.FederationBindingByProject(ctx, child.Project.ID)
			require.NoError(t, err)
			queryer := relay.Store.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			var original string
			require.NoError(t, queryer.QueryRowContext(ctx, `SELECT envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND source_uid=$3`, childBinding.RelayConfig.BindingUID, db.RelayStreamReceipt, event.UID).Scan(&original))
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "New root edit", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, child)
			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Trigger recovery", Author: author.Account})
			require.NoError(t, err)
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential), "root hub lost")
			for _, node := range []*federationtest.RelayMatrixNode{author, relay, child} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			proof, err := child.Store.EntityAttribution(ctx, root.Project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, event.Actor, proof.SourceActor)
			pin, err := child.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.NoError(t, db.VerifyRootReceipt(pin, proof))
			require.NoError(t, relay.Store.ApplyUpstreamAttribution(ctx, pin, proof))
			var retained string
			var count int
			require.NoError(t, queryer.QueryRowContext(ctx, `SELECT envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND source_uid=$3`, childBinding.RelayConfig.BindingUID, db.RelayStreamReceipt, event.UID).Scan(&retained))
			require.Equal(t, original, retained)
			require.NoError(t, queryer.QueryRowContext(ctx, `SELECT count(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND (source_uid=$3 OR source_uid LIKE $4)`, childBinding.RelayConfig.BindingUID, db.RelayStreamReceipt, event.UID, event.UID+":%").Scan(&count))
			require.Equal(t, 2, count)
		})
	}
}

func relayRestoreMeta(t *testing.T, store db.Storage, key string) string {
	t.Helper()
	for record, err := range store.ExportMeta(t.Context()) {
		require.NoError(t, err)
		if record.Key == key {
			return record.Value
		}
	}
	return ""
}

func TestRelayRestoreReplaysExistingEventToLateChild(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			otherAuthor := federationtest.NewRelayMatrixNode(t, backend, "other-author-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			_, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Compacted history", Author: root.Account})
			require.NoError(t, err)
			executor := root.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(ctx, query, root.Project.ID)
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, otherAuthor, "other-author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, otherAuthor)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			var lost []db.Issue
			for range 4 {
				issue, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Lost root edit", Author: author.Account})
				require.NoError(t, err)
				lost = append(lost, issue)
			}
			federationtest.SyncRelayMatrixNode(t, author)
			otherIssue, _, err := otherAuthor.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherAuthor.Project.ID, Title: "Other retained edit", Author: otherAuthor.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, otherAuthor)
			lost = append(lost, otherIssue)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			_, _, err = root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Replacement edit", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Trigger recovery", Author: author.Account})
			require.NoError(t, err)
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			binding, err = leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			needed, err := relay.Store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, needed)
			federationtest.SyncRelayMatrixNode(t, leaf)
			for _, issue := range lost {
				got, err := leaf.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.Title, got.Title)
			}
			_, _, err = otherAuthor.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherAuthor.Project.ID, Title: "Trigger other recovery", Author: otherAuthor.Account})
			require.NoError(t, err)
			binding, err = otherAuthor.Store.FederationBindingByProject(ctx, otherAuthor.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, otherAuthor.Store, binding, otherAuthor.Credential), "root hub lost")
			for _, node := range []*federationtest.RelayMatrixNode{otherAuthor, relay, leaf} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			proof, err := leaf.Store.EntityAttribution(ctx, root.Project.UID, "issue", otherIssue.UID)
			require.NoError(t, err)
			require.Equal(t, otherAuthor.Account, proof.SourceActor)
		})
	}
}

func TestRelayRestoreRetainsAcceptedInboxPrefix(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, prefixEvent, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Retained prefix", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			_, _, err = root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Replaced suffix", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			before := relayDeliveryState(t, relay.Store, binding.RelayConfig.BindingUID)
			require.GreaterOrEqual(t, len(before.inbox[db.RelayStreamEvent]), 2)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Reused position", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			after := relayDeliveryState(t, relay.Store, binding.RelayConfig.BindingUID)
			var found bool
			for _, row := range after.inbox[db.RelayStreamEvent] {
				if row.SourceUID == prefixEvent.UID {
					found = true
				}
			}
			require.True(t, found, "the unchanged upstream prefix remains available for a later child")
		})
	}
}

func TestRelayRestoreLateChildKeepsReissuedReceiptOrder(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			first := federationtest.NewRelayMatrixNode(t, backend, "first-member")
			second := federationtest.NewRelayMatrixNode(t, backend, "second-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			_, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Compacted history", Author: root.Account})
			require.NoError(t, err)
			executor := root.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(ctx, query, root.Project.ID)
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, first, "first-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, first)
			federationtest.EnrollRelayMatrixReplica(t, first, second, "second-project", true)
			federationtest.SyncRelayMatrixNode(t, second)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			lost, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Lost edit", Author: author.Account})
			require.NoError(t, err)
			for _, node := range []*federationtest.RelayMatrixNode{author, first, second} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			replacement, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Replacement edit", Author: root.Account})
			require.NoError(t, err)
			for _, node := range []*federationtest.RelayMatrixNode{first, second} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Trigger recovery", Author: author.Account})
			require.NoError(t, err)
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential), "root hub lost")
			for _, node := range []*federationtest.RelayMatrixNode{author, first, second} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			federationtest.EnrollRelayMatrixReplica(t, second, leaf, "leaf-project", false)
			binding, err = leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			needed, err := second.Store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, needed)
			federationtest.SyncRelayMatrixNode(t, leaf)
			for _, issue := range []struct{ uid, actor string }{{lost.UID, author.Account}, {replacement.UID, root.Account}} {
				proof, err := leaf.Store.EntityAttribution(ctx, root.Project.UID, "issue", issue.uid)
				require.NoError(t, err)
				require.Equal(t, issue.actor, proof.SourceActor)
			}
		})
	}
}

// A restored root may record new activity before the relay resends edits the
// backup lost. The replacement checkpoint must not date the restored issue
// text or project details after those resent edits.
func TestRelayRootRestoreResendsEditsAfterLaterRootActivity(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			issue, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Original", Author: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			_, err = root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			current, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			title := "Updated"
			_, _, _, err = relay.Store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.Account})
			require.NoError(t, err)
			_, err = relay.Store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: relay.Project.ID, Actor: relay.Account, Patch: map[string]jsontext.Value{"area": jsontext.Value(`"relay-area"`)}})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			require.Equal(t, "relay-area", relayRestoreProjectArea(t, root.Store, root.Project.UID))
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			rootIssue, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = restored.CreateComment(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateCommentParams{IssueID: rootIssue.ID, Author: root.Account, Body: "Root follow-up"})
			require.NoError(t, err)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Updated", got.Title)
			require.Equal(t, "relay-area", relayRestoreProjectArea(t, restored, root.Project.UID))
			comments, err := restored.CommentsByIssue(ctx, got.ID)
			require.NoError(t, err)
			require.Len(t, comments, 1)
			require.Equal(t, "Root follow-up", comments[0].Body)
		})
	}
}

// A backup can hold an issue without the events that produced it. Recovery
// must still apply a relay edit made after that backup.
func TestRelayRootRestoreResendsEditToIssueWithoutHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			issue, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Original", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			records := slices.DeleteFunc(collectPreparedRelayBackupRecords(t, root.Store), func(record db.ImportRecord) bool {
				event, ok := record.(*db.EventExport)
				return ok && event.IssueUID != nil && *event.IssueUID == issue.UID
			})
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			current, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			title := "Updated"
			_, _, _, err = relay.Store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Updated", got.Title)
		})
	}
}

func relayRestoreProjectArea(t *testing.T, store db.Storage, projectUID string) string {
	t.Helper()
	project, err := store.ProjectByUID(t.Context(), projectUID)
	require.NoError(t, err)
	var metadata struct {
		Area string `json:"area"`
	}
	require.NoError(t, json.Unmarshal([]byte(project.Metadata), &metadata))
	return metadata.Area
}

// A checkpoint leaves out history that points into another project, such as
// a close as a duplicate of another project's issue. The issue snapshot must
// not let earlier retained history replay over the state that close left.
func TestRelayCheckpointKeepsCloseOmittedFromHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			other, err := root.Store.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			target, _, err := root.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "Original report", Author: root.Account})
			require.NoError(t, err)
			issue, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Repeated report", Author: root.Account})
			require.NoError(t, err)
			_, _, _, err = root.Store.CloseIssueGuarded(rootCtx, db.CloseIssueParams{IssueID: issue.ID, Reason: "done", Actor: root.Account})
			require.NoError(t, err)
			_, _, _, err = root.Store.ReopenIssue(rootCtx, issue.ID, root.Account)
			require.NoError(t, err)
			_, _, _, err = root.Store.CloseIssueGuarded(rootCtx, db.CloseIssueParams{IssueID: issue.ID, Reason: "duplicate", Actor: root.Account, Message: "Same report.", Evidence: []db.Evidence{{Type: "duplicate-of", IssueRef: target.UID}}})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			_, err = root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			grant, err := root.Store.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, grant.RelayResetEpoch, binding.RelayConfig.ResetEpoch)
			got, err := relay.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
		})
	}
}

func TestRelayRootRestoreMultipleEpochs(t *testing.T) {
	for _, scenario := range []struct {
		backend   string
		interrupt bool
	}{{"sqlite", false}, {"sqlite", true}, {"postgres", false}, {"postgres", true}} {
		t.Run(fmt.Sprintf("%s/interrupt-%t", scenario.backend, scenario.interrupt), func(t *testing.T) {
			backend := scenario.backend
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			initialBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			initialEpoch := initialBinding.RelayConfig.ResetEpoch
			records := collectPreparedRelayBackupRecords(t, root.Store)
			var issues []db.Issue
			var events []string
			for i := range 3 {
				issue, event, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: fmt.Sprintf("Edit %d", i), Author: relay.Account})
				require.NoError(t, err)
				issues = append(issues, issue)
				events = append(events, event.UID)
				federationtest.SyncRelayMatrixNode(t, relay)
				if i < 2 {
					binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
					require.NoError(t, err)
					checkpoint, err := root.Store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.Signer)
					require.NoError(t, err)
					require.NoError(t, relay.Store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
					federationtest.SyncRelayMatrixNode(t, relay)
					binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
					require.NoError(t, err)
					require.Equal(t, initialEpoch+int64(i)+1, binding.RelayConfig.ResetEpoch)
				}
			}
			installed := relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			if !scenario.interrupt {
				queued, event, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Queued edit", Author: relay.Account})
				require.NoError(t, err)
				issues = append(issues, queued)
				events = append(events, event.UID)
				first, err := relay.Store.IssueByUID(ctx, issues[0].UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, _, err = relay.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: first.ID, Author: relay.Account, Body: "Dependent comment"})
				require.NoError(t, err)
			}
			interrupted := &failRelayRewind{Storage: relay.Store, RelayArtifactStorage: relay.Store.(db.RelayArtifactStorage), epoch: initialEpoch + 2, enabled: scenario.interrupt}
			for range 8 {
				binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				if err := federation.SyncFederationOnce(ctx, interrupted, binding, relay.Credential); err != nil {
					if errors.Is(err, errInterruptedRewind) {
						grant, grantErr := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
						require.NoError(t, grantErr)
						require.Equal(t, initialEpoch+1, grant.RelayResetEpoch)
					} else {
						require.ErrorContains(t, err, "root hub lost")
					}
				}
			}
			require.Equal(t, scenario.interrupt, interrupted.failed)
			for i, issue := range issues {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				proof, err := restored.EntityAttribution(ctx, root.Project.UID, "issue", issue.UID)
				require.NoError(t, err)
				require.Equal(t, relay.Account, proof.SourceActor)
				require.Equal(t, events[i], proof.EventUID)
			}
			counts := make(map[string]int)
			for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.Project.ID}) {
				require.NoError(t, err)
				counts[event.UID]++
			}
			for _, uid := range events {
				require.Equal(t, 1, counts[uid])
			}
			if !scenario.interrupt {
				first, err := restored.IssueByUID(ctx, issues[0].UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				comments, err := restored.CommentsByIssue(ctx, first.ID)
				require.NoError(t, err)
				require.Len(t, comments, 1)
			}
			require.Equal(t, installed, relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID))
			grant, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, initialEpoch+2, grant.RelayResetEpoch)
			quarantines, err := relay.Store.ActiveFederationQuarantinesByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}

func TestRelayRestoreRejectsUnrelatedStepCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, field := range []string{"authority", "binding"} {
			t.Run(backend+"/"+field, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
				var corrupt, corrupted atomic.Bool
				upstream := root.HTTP.Config.Handler
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !corrupt.Load() || !strings.HasSuffix(r.URL.Path, "/federation/relay/reset") {
						upstream.ServeHTTP(w, r)
						return
					}
					recorder := httptest.NewRecorder()
					r.Header.Set("Accept-Encoding", "identity")
					upstream.ServeHTTP(recorder, r)
					if recorder.Code != http.StatusOK {
						w.WriteHeader(recorder.Code)
						_, _ = w.Write(recorder.Body.Bytes())
						return
					}
					var checkpoint db.RelayResetCheckpoint
					if err := json.Unmarshal(recorder.Body.Bytes(), &checkpoint); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					if field == "authority" {
						checkpoint.Manifest.AuthorityUID = "00000000000000000000000001"
					} else {
						checkpoint.Translation.Authority.BindingUID = "00000000000000000000000001"
					}
					body, err := json.Marshal(checkpoint)
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					corrupted.Store(true)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(body)
				}))
				t.Cleanup(proxy.Close)
				root.HTTP = proxy
				federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				federationtest.SyncRelayMatrixNode(t, relay)
				records := collectPreparedRelayBackupRecords(t, root.Store)
				binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				checkpoint, err := root.Store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.Signer)
				require.NoError(t, err)
				require.NoError(t, relay.Store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
				federationtest.SyncRelayMatrixNode(t, relay)
				_, _, err = relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Acknowledged edit", Author: relay.Account})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, relay)
				binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				checkpoint, err = root.Store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.Signer)
				require.NoError(t, err)
				require.NoError(t, relay.Store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
				federationtest.SyncRelayMatrixNode(t, relay)
				binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				intermediateEpoch := binding.RelayConfig.ResetEpoch - 1
				nextEpochState := func() []db.ImportRecord {
					var state []db.ImportRecord
					for record, err := range relay.Store.ExportRelayState(ctx) {
						require.NoError(t, err)
						switch row := record.(type) {
						case *db.RelayCursorExport:
							if row.BindingUID == binding.RelayConfig.BindingUID && row.ResetEpoch == intermediateEpoch {
								state = append(state, row)
							}
						case *db.RelayOutboxExport:
							if row.BindingUID == binding.RelayConfig.BindingUID && row.ResetEpoch == intermediateEpoch {
								state = append(state, row)
							}
						}
					}
					return state
				}
				before := nextEpochState()
				require.NotEmpty(t, before)
				installedBefore := relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID)
				require.NotEmpty(t, installedBefore)
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
				root.Store = restored
				root.Serve(t)
				grantBefore, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
				require.NoError(t, err)
				corrupt.Store(true)
				counted := &failRelayRewind{Storage: relay.Store, RelayArtifactStorage: relay.Store.(db.RelayArtifactStorage)}
				syncErr := federation.SyncFederationOnce(ctx, counted, binding, relay.Credential)
				if field == "authority" {
					require.ErrorContains(t, syncErr, "root reset does not match pinned authority")
				} else {
					require.ErrorContains(t, syncErr, "relay reset translation does not match authenticated hop and root checkpoint")
				}
				require.ErrorContains(t, syncErr, "root hub lost 1 acknowledged relay edit; resending")
				require.True(t, corrupted.Load(), "sync error: %v", syncErr)
				require.Equal(t, 1, counted.calls, "recovery rewinds deliveries before attempting activation")
				grantAfter, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
				require.NoError(t, err)
				require.Equal(t, grantBefore.RelayResetEpoch, grantAfter.RelayResetEpoch, "a rejected checkpoint must not activate the upstream reset generation")
				bindingAfter, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Equal(t, binding.RelayConfig.ResetEpoch, bindingAfter.RelayConfig.ResetEpoch, "a rejected checkpoint must not replace the installed snapshot")
				require.Equal(t, installedBefore, relayRestoreMeta(t, relay.Store, db.RelayResetMetadataPrefix+root.Project.UID), "a rejected checkpoint must not replace the installed snapshot")
				expected := make([]db.ImportRecord, 0, len(before))
				for _, record := range before {
					switch row := record.(type) {
					case *db.RelayCursorExport:
						copied := *row
						if copied.Stream == db.RelayStreamEvent {
							copied.EmittedThrough = 0
							copied.AcknowledgedThrough = 0
						}
						expected = append(expected, &copied)
					case *db.RelayOutboxExport:
						copied := *row
						if copied.Stream == db.RelayStreamEvent {
							copied.Emitted = false
							copied.Acknowledged = false
						}
						expected = append(expected, &copied)
					}
				}
				after := nextEpochState()
				require.Equal(t, expected, after)
			})
		}
	}
}

var errInterruptedRewind = errors.New("interrupted rewind")

// The wrapper also exposes the reset interface implemented by both stores.
type failRelayRewind struct {
	db.Storage
	db.RelayArtifactStorage
	epoch   int64
	enabled bool
	failed  bool
	calls   int
}

func (s *failRelayRewind) RewindRelayDeliveries(ctx context.Context, binding string, epoch, through int64) (int, error) {
	s.calls++
	if s.enabled && !s.failed && epoch == s.epoch && through == 0 {
		s.failed = true
		return 0, errInterruptedRewind
	}
	return s.Storage.RewindRelayDeliveries(ctx, binding, epoch, through)
}

func TestRelayCheckpointRestoresParentLinks(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures)
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-parent-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			parentProject := root.Project
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)

			childProject, err := root.Store.CreateProject(ctx, "child-project")
			require.NoError(t, err)
			_, err = root.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: childProject.ID, Role: db.FederationRoleHub, HubProjectID: childProject.ID, HubProjectUID: childProject.UID, Enabled: true})
			require.NoError(t, err)
			childRoot := &federationtest.RelayMatrixNode{HTTP: root.HTTP, UserToken: root.UserToken, Project: childProject}
			childRelay := &federationtest.RelayMatrixNode{Store: relay.Store, Account: relay.Account, Credentials: relay.Credentials}
			federationtest.EnrollRelayMatrixReplica(t, childRoot, childRelay, "relay-child-project", true)

			parent, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Parent", Author: root.Account})
			require.NoError(t, err)
			child, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: childProject.ID, Title: "Child in another project", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, childRelay)

			_, err = root.Store.EditIssueAtomic(rootCtx, db.EditIssueAtomicParams{IssueID: child.ID, Actor: root.Account, SetParent: &parent.ID})
			require.NoError(t, err)
			sameProjectChild, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Child in the same project", Author: root.Account, Links: []db.InitialLink{{Type: "parent", ToNumber: parent.ID}}})
			require.NoError(t, err)

			// Install only the parent's checkpoint. The other project hasn't
			// received the event that set its child's parent.
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			checkpoint, err := root.Store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			require.NoError(t, relay.Store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))

			for _, uid := range []string{child.UID, sameProjectChild.UID} {
				localChild, err := relay.Store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
				require.NoError(t, err)
				link, err := relay.Store.ParentOf(ctx, localChild.ID)
				require.NoError(t, err, "checkpoint must restore the link for child %s", uid)
				require.Equal(t, parent.UID, link.ToIssueUID)
			}
		})
	}
}

func TestRelayRootRollbackActive(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			projectUID := root.Project.UID
			exec := root.Store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			upsertMeta := func(key, value string) {
				t.Helper()
				query := `INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`
				if backend == "postgres" {
					query = `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`
				}
				_, err := exec.ExecContext(ctx, query, key, value)
				require.NoError(t, err)
			}

			// Empty meta -> false.
			active, err := root.Store.RelayRootRollbackActive(ctx, projectUID)
			require.NoError(t, err)
			require.False(t, active)

			// Checkpoint present, no rollback marker -> false (does not decode checkpoint).
			upsertMeta(db.RelayResetMetadataPrefix+projectUID, `{"manifest":{"reset_epoch":4}}`)
			active, err = root.Store.RelayRootRollbackActive(ctx, projectUID)
			require.NoError(t, err)
			require.False(t, active)

			// Rollback marker for an earlier epoch -> false.
			upsertMeta(db.RelayRootRollbackKey(projectUID), "3")
			active, err = root.Store.RelayRootRollbackActive(ctx, projectUID)
			require.NoError(t, err)
			require.False(t, active)

			// Rollback marker matching installed checkpoint epoch -> true.
			upsertMeta(db.RelayRootRollbackKey(projectUID), "4")
			active, err = root.Store.RelayRootRollbackActive(ctx, projectUID)
			require.NoError(t, err)
			require.True(t, active)
		})
	}
}
