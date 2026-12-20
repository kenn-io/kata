package federation_test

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
)

func TestRelayRootRestoreResendsAcknowledgedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, source, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, secondSource, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Second edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
			require.ErrorContains(t, err, "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
			proof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, source.UID, proof.EventUID)
			for _, issue := range []db.Issue{first, second} {
				got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.UID, got.UID)
			}
			counts := map[string]int{source.UID: 0, secondSource.UID: 0}
			for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.project.ID}) {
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
	root := newRecoveryRoot(t, "sqlite")
	relay := newRelayMatrixNode(t, "sqlite", "relay-member")
	enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	syncRelayMatrixNode(t, relay)
	issue, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Original", Author: relay.account})
	require.NoError(t, err)
	syncRelayMatrixNode(t, relay)
	binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
	require.NoError(t, err)
	records := collectPreparedRelayBackupRecords(t, root.store)
	_, err = root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
	require.NoError(t, err)
	syncRelayMatrixNode(t, relay)
	current, err := relay.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	title := "Updated"
	_, _, changed, err := relay.store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.account})
	require.NoError(t, err)
	require.True(t, changed)
	syncRelayMatrixNode(t, relay)
	got, err := root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, title, got.Title)
	restored := newRelayBackupRestoreStore(t, "sqlite")
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	root.store = restored
	root.serve(t)
	binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
	require.NoError(t, err)
	require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
	for range 3 {
		syncRelayMatrixNode(t, relay)
	}
	got, err = restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, title, got.Title)
}

func TestRelayRootRestoreResendsForwardedEvents(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, _, err := leaf.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Forwarded edit", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			other := newRelayMatrixNode(t, backend, "other-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			enrollRelayMatrixReplica(t, root, other, "other-project", true)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, other)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			syncRelayMatrixNode(t, leaf)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := other.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.project.ID, Title: "Other edit", Author: other.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, other)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			first, _, err := leaf.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: leaf.project.ID, Title: "Leaf edit", Author: leaf.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			_, _, err = relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootProof, err := restored.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
			require.NoError(t, err)
			relayProof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, rootProof, relayProof)
		})
	}
}

func TestRelayRootRestorePreparedCheckpoint(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			creator := root.store.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			_, err = creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.store)
			syncRelayMatrixNode(t, relay)
			first, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Second edit", Author: relay.account})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, relay)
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
				root := newRecoveryRoot(t, backend)
				relay := newRelayMatrixNode(t, backend, "relay-member")
				enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				syncRelayMatrixNode(t, relay)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
				require.NoError(t, err)
				records := collectPreparedRelayBackupRecords(t, root.store)
				first, source, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Earlier edit", Author: relay.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.Equal(t, checkpoint.Translation.Authority.Epoch, binding.RelayConfig.ResetEpoch)
				installed := relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID)
				require.NotEmpty(t, installed)
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
				root.store = restored
				root.serve(t)
				var later db.Issue
				if dependent {
					current, lookupErr := relay.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
					require.NoError(t, lookupErr)
					_, _, err = relay.store.CreateComment(ctx, db.CreateCommentParams{IssueID: current.ID, Author: relay.account, Body: "Dependent comment"})
				} else {
					later, _, err = relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
				}
				require.NoError(t, err)
				for range 3 {
					syncRelayMatrixNode(t, relay)
				}
				got, err := restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				proof, err := restored.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
				require.NoError(t, err)
				require.Equal(t, source.UID, proof.EventUID)
				require.Equal(t, relay.account, proof.SourceActor)
				count := 0
				for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.project.ID}) {
					require.NoError(t, err)
					if event.UID == source.UID {
						count++
					}
				}
				require.Equal(t, 1, count)
				require.Equal(t, installed, relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID))
				grant, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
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
				quarantines, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			purged, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Issue to purge", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			rootIssue, err := root.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			first, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Acknowledged edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			grant, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, grant.RelayResetEpoch+1, binding.RelayConfig.ResetEpoch)
			required, err := restored.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.False(t, required)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			purged, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Purged issue", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			rootIssue, err := root.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			kept, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Surviving issue", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			_, err = restored.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = relay.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			kept, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Surviving issue", Author: relay.account})
			require.NoError(t, err)
			purged, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Purged target", Author: relay.account})
			require.NoError(t, err)
			_, linkEvent, err := relay.store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: kept.ID, ToIssueID: purged.ID, Type: "blocks", Author: relay.account}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: kept.ID, Actor: relay.account, FromUID: kept.UID, ToUID: purged.UID, FromShortID: kept.ShortID, ToShortID: purged.ShortID})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			rootIssue, err := root.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			later, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			_, err = relay.store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch-1, 0)
			require.NoError(t, err)
			found := false
			for record, err := range relay.store.ExportRelayState(ctx) {
				require.NoError(t, err)
				if row, ok := record.(*db.RelayOutboxExport); ok && row.SourceUID == linkEvent.UID {
					found = true
					require.True(t, row.Acknowledged, "a link to a purged target must stay settled")
				}
			}
			require.True(t, found)
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			for _, issue := range []db.Issue{kept, later} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			_, err = restored.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			quarantines, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}

func TestRelayRewindKeepsUnlinkWithMissingForeignTarget(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "first-project", true)
			syncRelayMatrixNode(t, relay)
			otherProject, err := root.store.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: otherProject.ID, Role: db.FederationRoleHub, HubProjectID: otherProject.ID, HubProjectUID: otherProject.UID, Enabled: true})
			require.NoError(t, err)
			otherRoot := &relayMatrixNode{http: root.http, userToken: root.userToken, project: otherProject}
			otherRelay := &relayMatrixNode{store: relay.store, account: relay.account, credentials: relay.credentials}
			enrollRelayMatrixReplica(t, otherRoot, otherRelay, "other-replica", true)
			syncRelayMatrixNode(t, otherRelay)
			rootCtx := db.WithRootAttribution(ctx, root.signer, root.account)
			first, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "First issue", Author: root.account})
			require.NoError(t, err)
			other, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: otherProject.ID, Title: "Other issue", Author: root.account})
			require.NoError(t, err)
			_, _, err = root.store.CreateLinkAndEvent(rootCtx, db.CreateLinkParams{FromIssueID: first.ID, ToIssueID: other.ID, Type: "blocks", Author: root.account}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: first.ID, Actor: root.account, FromUID: first.UID, ToUID: other.UID, FromShortID: first.ShortID, ToShortID: other.ShortID})
			require.NoError(t, err)
			syncRelayMatrixNode(t, otherRelay)
			syncRelayMatrixNode(t, relay)
			localFirst, err := relay.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			localOther, err := relay.store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			links, err := relay.store.LinksByIssue(ctx, localFirst.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)
			unlink, err := relay.store.DeleteLinkAndEvent(ctx, links[0], db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: localFirst.ID, Actor: relay.account, FromUID: first.UID, ToUID: other.UID, FromShortID: first.ShortID, ToShortID: other.ShortID})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			executor := root.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			_, err = executor.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, unlink.UID)
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			_, err = root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayPeerEventFeatures(ctx, db.SupportedEventFeatures), binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = relay.store.LeaveFederationReplica(ctx, otherRelay.project.ID)
			require.NoError(t, err)
			_, err = relay.store.PurgeIssue(ctx, localOther.ID, "admin", nil)
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			_, err = relay.store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, binding.RelayConfig.ResetEpoch-1, 0)
			require.NoError(t, err)
			found := false
			for record, err := range relay.store.ExportRelayState(ctx) {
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			purged, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Purged edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			rootIssue, err := root.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.store)
			syncRelayMatrixNode(t, relay)
			installedCheckpoint := relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID)
			first, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Acknowledged edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			rootOnly, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Root edit after restore", Author: root.account})
			require.NoError(t, err)
			later, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Queued edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			for _, issue := range []db.Issue{first, later} {
				_, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			_, err = relay.store.IssueByUID(ctx, rootOnly.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, installedCheckpoint, relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID))
			_, err = relay.store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			quarantines, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
			for _, issue := range []db.Issue{first, later, rootOnly} {
				count := 0
				for event, err := range relay.store.ExportEvents(ctx, db.ExportFilter{ProjectID: &relay.project.ID}) {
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			purge := func(title string) {
				issue, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: title, Author: relay.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				current, err := root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				_, err = root.store.PurgeIssue(ctx, current.ID, "admin", nil)
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
			}
			purge("First purge")
			records := collectPreparedRelayBackupRecords(t, root.store)
			purge("Second purge")
			first, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Acknowledged edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			rootEdit, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Root edit", Author: root.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			_, err = restored.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = relay.store.IssueByUID(ctx, rootEdit.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRootRestoreKeepsQuarantine(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			var reject atomic.Bool
			upstream := root.http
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
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			held, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Held edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			reject.Store(true)
			require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			active, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Len(t, active, 1)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			reject.Store(false)
			require.ErrorIs(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), db.ErrFederationPushQuarantined)
			_, err = restored.IssueByUID(ctx, held.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayRestoreProbeErrorRetries(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			var failures atomic.Int32
			upstream := root.http.Config.Handler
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
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "First edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			held, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Held edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			failures.Store(2)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "probe unavailable")
			active, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Empty(t, active)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(ctx, held.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRewindPreservesOtherStreams(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			upstream, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Upstream edit", Author: root.account})
			require.NoError(t, err)
			artifact := relayBackupArtifact(t, root, upstream)
			_, err = root.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			proof, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			for _, title := range []string{"First edit", "Second edit"} {
				_, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: title, Author: relay.account})
				require.NoError(t, err)
			}
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			offered, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
			require.NoError(t, err)
			require.Len(t, offered, 2)
			require.NoError(t, relay.store.AckRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, db.RelayStreamEvent, offered[1].Sequence, offered[1].Digest))
			// Seed a nonzero outbound receipt cursor to verify rewind leaves it alone.
			executor := relay.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=? AND reset_epoch=1 AND stream=?`
			if backend == "postgres" {
				query = `UPDATE federation_relay_cursors SET emitted_through=17,acknowledged_through=13 WHERE binding_uid=$1 AND reset_epoch=1 AND stream=$2`
			}
			_, err = executor.ExecContext(ctx, query, binding.RelayConfig.BindingUID, db.RelayStreamReceipt)
			require.NoError(t, err)
			before := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
			beforeAttribution := relayAttributionState(t, relay.store, relay.project.ID)
			require.NotEmpty(t, before.inbox[db.RelayStreamEvent])
			require.NotEmpty(t, before.inbox[db.RelayStreamReceipt])
			require.NotEmpty(t, before.inbox[db.RelayStreamArtifact])
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Positive(t, before.cursors[stream].OfferedThrough)
				require.Positive(t, before.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, int64(17), before.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, int64(13), before.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			count, err := relay.store.RewindRelayDeliveries(ctx, binding.RelayConfig.BindingUID, 1, offered[0].Sequence)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			after := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
			for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
				require.Equal(t, before.inbox[stream], after.inbox[stream])
				require.Equal(t, before.cursors[stream].OfferedThrough, after.cursors[stream].OfferedThrough)
				require.Equal(t, before.cursors[stream].AcceptedThrough, after.cursors[stream].AcceptedThrough)
			}
			require.Equal(t, before.inbox[db.RelayStreamArtifact], after.inbox[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamArtifact], after.cursors[db.RelayStreamArtifact])
			require.Equal(t, before.cursors[db.RelayStreamReceipt].EmittedThrough, after.cursors[db.RelayStreamReceipt].EmittedThrough)
			require.Equal(t, before.cursors[db.RelayStreamReceipt].AcknowledgedThrough, after.cursors[db.RelayStreamReceipt].AcknowledgedThrough)
			retained, err := relay.store.EntityAttribution(ctx, relay.project.UID, "issue", upstream.UID)
			require.NoError(t, err)
			require.Equal(t, proof, retained)
			require.ElementsMatch(t, beforeAttribution, relayAttributionState(t, relay.store, relay.project.ID))
			reopened, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 10)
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
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			sibling := newRelayMatrixNode(t, backend, "sibling-member")
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, event, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "First edit", Author: author.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			second, _, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Second edit", Author: author.account})
			require.NoError(t, err)
			binding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, binding, author.credential), "root hub lost")
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			count := 0
			for got, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.project.ID}) {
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			issue, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Purge this edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			rootIssue, err := root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.store.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = relay.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			later, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Later edit", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = root.store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRestoreCheckpointWaitsForCompactedCreation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			sibling := newRelayMatrixNode(t, backend, "sibling-member")
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, source, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Retained edit", Author: author.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			executor := sibling.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=? AND uid=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1 AND uid=$2"
			}
			_, err = executor.ExecContext(ctx, query, sibling.project.ID, source.UID)
			require.NoError(t, err)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "New root edit", Author: root.account})
			require.NoError(t, err)
			binding, err := sibling.store.FederationBindingByProject(ctx, sibling.project.ID)
			require.NoError(t, err)
			checkpoint, err := restored.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			err = sibling.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			_, err = sibling.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayRestoreCheckpointWaitsForOmittedReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			sibling := newRelayMatrixNode(t, backend, "sibling-member")
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, _, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Retained edit", Author: author.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			other, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "New root edit", Author: root.account})
			require.NoError(t, err)
			binding, err := sibling.store.FederationBindingByProject(ctx, sibling.project.ID)
			require.NoError(t, err)
			creator := restored.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			checkpoint, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			installer := sibling.store.(db.RelayResetStore)
			err = installer.InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			require.ErrorContains(t, err, "checkpoint omitted retained receipt history")
			_, err = sibling.store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = sibling.store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, _, err = author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Trigger recovery", Author: author.account})
			require.NoError(t, err)
			authorBinding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, authorBinding, author.credential), "root hub lost")
			syncRelayMatrixNode(t, author)
			refreshed, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			require.Greater(t, refreshed.Manifest.HistoryEventID, checkpoint.Manifest.HistoryEventID)
			require.NoError(t, installer.InstallRelayReset(ctx, binding.RelayConfig.BindingUID, refreshed.Manifest, refreshed.Snapshot, refreshed.Translation))
			for _, issue := range []db.Issue{first, other} {
				_, err := sibling.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
		})
	}
}

func TestRelayRestoreSiblingCheckpointAfterReceiptCollision(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			sibling := newRelayMatrixNode(t, backend, "sibling-member")
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, sibling, "sibling-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, event, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Retained edit", Author: author.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err := sibling.store.FederationBindingByProject(ctx, sibling.project.ID)
			require.NoError(t, err)
			creator := restored.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			older, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			// Keep the older signed checkpoint while restoring the live root to
			// its backup, so the sibling can pull a reused position first.
			restored = newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			creator = restored.(interface {
				CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
			})
			second, _, err := restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "New root edit", Author: root.account})
			require.NoError(t, err)
			_, err = sibling.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			}).ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, event.UID)
			require.NoError(t, err)
			syncRelayMatrixNode(t, sibling)
			witnessKey := db.DisplacedRelayReceiptKey(root.project.UID, event.UID)
			require.NotEmpty(t, relayRestoreMeta(t, sibling.store, witnessKey))
			checkpoint, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			install := func(store db.Storage, cp db.RelayResetCheckpoint) error {
				return store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, cp.Manifest, cp.Snapshot, cp.Translation)
			}
			require.ErrorIs(t, install(sibling.store, older), db.ErrFederationResetBlockedByPendingPush)
			err = install(sibling.store, checkpoint)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			require.ErrorContains(t, err, "waits until the author relay syncs its next new edit")
			require.ErrorContains(t, err, "retry with a fresh root checkpoint")
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			backup := collectPreparedRelayBackupRecords(t, sibling.store)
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
			_, err = detached.(db.RelayLocalDetacher).DetachRelayReplicaLocally(ctx, sibling.project.ID)
			require.NoError(t, err)
			require.Empty(t, relayRestoreMeta(t, detached, witnessKey))
			_, err = detached.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Trigger recovery", Author: author.account})
			require.NoError(t, err)
			authorBinding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, authorBinding, author.credential), "root hub lost")
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, sibling)
			require.Empty(t, relayRestoreMeta(t, sibling.store, witnessKey))
			proof, err := sibling.store.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, event.Actor, proof.SourceActor)
			refreshed, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			require.NoError(t, install(sibling.store, refreshed))
			for _, issue := range []db.Issue{first, second} {
				_, err := sibling.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			syncRelayMatrixNode(t, sibling)
			syncRelayMatrixNode(t, author)
			rootIssue, err := restored.IssueByUID(ctx, first.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = restored.PurgeIssue(ctx, rootIssue.ID, "admin", nil)
			require.NoError(t, err)
			purged, err := creator.CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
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
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			relay := newRelayMatrixNode(t, backend, "relay-member")
			child := newRelayMatrixNode(t, backend, "child-member")
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, child, "child-project", true)
			syncRelayMatrixNode(t, child)
			records := collectPreparedRelayBackupRecords(t, root.store)
			first, event, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Retained edit", Author: author.account})
			require.NoError(t, err)
			for _, node := range []*relayMatrixNode{author, relay, child} {
				syncRelayMatrixNode(t, node)
			}
			childBinding, err := child.store.FederationBindingByProject(ctx, child.project.ID)
			require.NoError(t, err)
			queryer := relay.store.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			var original string
			require.NoError(t, queryer.QueryRowContext(ctx, `SELECT envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND source_uid=$3`, childBinding.RelayConfig.BindingUID, db.RelayStreamReceipt, event.UID).Scan(&original))
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "New root edit", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, child)
			_, _, err = author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Trigger recovery", Author: author.account})
			require.NoError(t, err)
			binding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, binding, author.credential), "root hub lost")
			for _, node := range []*relayMatrixNode{author, relay, child} {
				syncRelayMatrixNode(t, node)
			}
			proof, err := child.store.EntityAttribution(ctx, root.project.UID, "issue", first.UID)
			require.NoError(t, err)
			require.Equal(t, event.Actor, proof.SourceActor)
			pin, err := child.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			require.NoError(t, db.VerifyRootReceipt(pin, proof))
			require.NoError(t, relay.store.ApplyUpstreamAttribution(ctx, pin, proof))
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
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			otherAuthor := newRelayMatrixNode(t, backend, "other-author-member")
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Compacted history", Author: root.account})
			require.NoError(t, err)
			executor := root.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(ctx, query, root.project.ID)
			require.NoError(t, err)
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, otherAuthor, "other-author-project", true)
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, otherAuthor)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			var lost []db.Issue
			for range 4 {
				issue, _, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Lost root edit", Author: author.account})
				require.NoError(t, err)
				lost = append(lost, issue)
			}
			syncRelayMatrixNode(t, author)
			otherIssue, _, err := otherAuthor.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherAuthor.project.ID, Title: "Other retained edit", Author: otherAuthor.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, otherAuthor)
			lost = append(lost, otherIssue)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			_, _, err = root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Replacement edit", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, _, err = author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Trigger recovery", Author: author.account})
			require.NoError(t, err)
			binding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, binding, author.credential), "root hub lost")
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, relay)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			binding, err = leaf.store.FederationBindingByProject(ctx, leaf.project.ID)
			require.NoError(t, err)
			needed, err := relay.store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, needed)
			syncRelayMatrixNode(t, leaf)
			for _, issue := range lost {
				got, err := leaf.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, issue.Title, got.Title)
			}
			_, _, err = otherAuthor.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherAuthor.project.ID, Title: "Trigger other recovery", Author: otherAuthor.account})
			require.NoError(t, err)
			binding, err = otherAuthor.store.FederationBindingByProject(ctx, otherAuthor.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, otherAuthor.store, binding, otherAuthor.credential), "root hub lost")
			for _, node := range []*relayMatrixNode{otherAuthor, relay, leaf} {
				syncRelayMatrixNode(t, node)
			}
			proof, err := leaf.store.EntityAttribution(ctx, root.project.UID, "issue", otherIssue.UID)
			require.NoError(t, err)
			require.Equal(t, otherAuthor.account, proof.SourceActor)
		})
	}
}

func TestRelayRestoreRetainsAcceptedInboxPrefix(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			_, prefixEvent, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Retained prefix", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, _, err = root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Replaced suffix", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			before := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
			require.GreaterOrEqual(t, len(before.inbox[db.RelayStreamEvent]), 2)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Reused position", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			after := relayDeliveryState(t, relay.store, binding.RelayConfig.BindingUID)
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
			root := newRecoveryRoot(t, backend)
			author := newRelayMatrixNode(t, backend, "author-member")
			first := newRelayMatrixNode(t, backend, "first-member")
			second := newRelayMatrixNode(t, backend, "second-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Compacted history", Author: root.account})
			require.NoError(t, err)
			executor := root.store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			query := "DELETE FROM events WHERE project_id=?"
			if backend == "postgres" {
				query = "DELETE FROM events WHERE project_id=$1"
			}
			_, err = executor.ExecContext(ctx, query, root.project.ID)
			require.NoError(t, err)
			enrollRelayMatrixReplica(t, root, author, "author-project", true)
			enrollRelayMatrixReplica(t, root, first, "first-project", true)
			syncRelayMatrixNode(t, author)
			syncRelayMatrixNode(t, first)
			enrollRelayMatrixReplica(t, first, second, "second-project", true)
			syncRelayMatrixNode(t, second)
			records := collectPreparedRelayBackupRecords(t, root.store)
			lost, _, err := author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Lost edit", Author: author.account})
			require.NoError(t, err)
			for _, node := range []*relayMatrixNode{author, first, second} {
				syncRelayMatrixNode(t, node)
			}
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			replacement, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Replacement edit", Author: root.account})
			require.NoError(t, err)
			for _, node := range []*relayMatrixNode{first, second} {
				syncRelayMatrixNode(t, node)
			}
			_, _, err = author.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.project.ID, Title: "Trigger recovery", Author: author.account})
			require.NoError(t, err)
			binding, err := author.store.FederationBindingByProject(ctx, author.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.store, binding, author.credential), "root hub lost")
			for _, node := range []*relayMatrixNode{author, first, second} {
				syncRelayMatrixNode(t, node)
			}
			enrollRelayMatrixReplica(t, second, leaf, "leaf-project", false)
			binding, err = leaf.store.FederationBindingByProject(ctx, leaf.project.ID)
			require.NoError(t, err)
			needed, err := second.store.(db.RelayResetBootstrapStore).RelayEnrollmentNeedsReset(ctx, binding.RelayConfig.BindingUID)
			require.NoError(t, err)
			require.True(t, needed)
			syncRelayMatrixNode(t, leaf)
			for _, issue := range []struct{ uid, actor string }{{lost.UID, author.account}, {replacement.UID, root.account}} {
				proof, err := leaf.store.EntityAttribution(ctx, root.project.UID, "issue", issue.uid)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			issue, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Original", Author: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.store)
			_, err = root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			current, err := relay.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			title := "Updated"
			_, _, _, err = relay.store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.account})
			require.NoError(t, err)
			_, err = relay.store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: relay.project.ID, Actor: relay.account, Patch: map[string]jsontext.Value{"area": jsontext.Value(`"relay-area"`)}})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			require.Equal(t, "relay-area", relayRestoreProjectArea(t, root.store, root.project.UID))
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			rootIssue, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = restored.CreateComment(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateCommentParams{IssueID: rootIssue.ID, Author: root.account, Body: "Root follow-up"})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			got, err := restored.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Updated", got.Title)
			require.Equal(t, "relay-area", relayRestoreProjectArea(t, restored, root.project.UID))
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			issue, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "Original", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			records := slices.DeleteFunc(collectPreparedRelayBackupRecords(t, root.store), func(record db.ImportRecord) bool {
				event, ok := record.(*db.EventExport)
				return ok && event.IssueUID != nil && *event.IssueUID == issue.UID
			})
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			_, err = root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			current, err := relay.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			title := "Updated"
			_, _, _, err = relay.store.EditIssue(ctx, db.EditIssueParams{IssueID: current.ID, Title: &title, Actor: relay.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential), "root hub lost")
			for range 3 {
				syncRelayMatrixNode(t, relay)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			rootCtx := db.WithRootAttribution(ctx, root.signer, root.account)
			other, err := root.store.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			target, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "Original report", Author: root.account})
			require.NoError(t, err)
			issue, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "Repeated report", Author: root.account})
			require.NoError(t, err)
			_, _, _, err = root.store.CloseIssueGuarded(rootCtx, db.CloseIssueParams{IssueID: issue.ID, Reason: "done", Actor: root.account})
			require.NoError(t, err)
			_, _, _, err = root.store.ReopenIssue(rootCtx, issue.ID, root.account)
			require.NoError(t, err)
			_, _, _, err = root.store.CloseIssueGuarded(rootCtx, db.CloseIssueParams{IssueID: issue.ID, Reason: "duplicate", Actor: root.account, Message: "Same report.", Evidence: []db.Evidence{{Type: "duplicate-of", IssueRef: target.UID}}})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			_, err = root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			for range 3 {
				syncRelayMatrixNode(t, relay)
			}
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			grant, err := root.store.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, grant.RelayResetEpoch, binding.RelayConfig.ResetEpoch)
			got, err := relay.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			initialBinding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			initialEpoch := initialBinding.RelayConfig.ResetEpoch
			records := collectPreparedRelayBackupRecords(t, root.store)
			var issues []db.Issue
			var events []string
			for i := range 3 {
				issue, event, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: fmt.Sprintf("Edit %d", i), Author: relay.account})
				require.NoError(t, err)
				issues = append(issues, issue)
				events = append(events, event.UID)
				syncRelayMatrixNode(t, relay)
				if i < 2 {
					binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.signer)
					require.NoError(t, err)
					require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
					syncRelayMatrixNode(t, relay)
					binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					require.Equal(t, initialEpoch+int64(i)+1, binding.RelayConfig.ResetEpoch)
				}
			}
			installed := relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			if !scenario.interrupt {
				queued, event, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Queued edit", Author: relay.account})
				require.NoError(t, err)
				issues = append(issues, queued)
				events = append(events, event.UID)
				first, err := relay.store.IssueByUID(ctx, issues[0].UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, _, err = relay.store.CreateComment(ctx, db.CreateCommentParams{IssueID: first.ID, Author: relay.account, Body: "Dependent comment"})
				require.NoError(t, err)
			}
			interrupted := &failRelayRewind{Storage: relay.store, RelayArtifactStorage: relay.store.(db.RelayArtifactStorage), RelayResetStore: relay.store.(db.RelayResetStore), epoch: initialEpoch + 2, enabled: scenario.interrupt}
			for range 8 {
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				if err := federation.SyncFederationOnce(ctx, interrupted, binding, relay.credential); err != nil {
					if errors.Is(err, errInterruptedRewind) {
						grant, grantErr := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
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
				proof, err := restored.EntityAttribution(ctx, root.project.UID, "issue", issue.UID)
				require.NoError(t, err)
				require.Equal(t, relay.account, proof.SourceActor)
				require.Equal(t, events[i], proof.EventUID)
			}
			counts := make(map[string]int)
			for event, err := range restored.ExportEvents(ctx, db.ExportFilter{ProjectID: &root.project.ID}) {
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
			require.Equal(t, installed, relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID))
			grant, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, initialEpoch+2, grant.RelayResetEpoch)
			quarantines, err := relay.store.ActiveFederationQuarantinesByProject(ctx, relay.project.ID)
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
				root := newRecoveryRoot(t, backend)
				relay := newRelayMatrixNode(t, backend, "relay-member")
				var corrupt, corrupted atomic.Bool
				upstream := root.http.Config.Handler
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
				root.http = proxy
				enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
				syncRelayMatrixNode(t, relay)
				records := collectPreparedRelayBackupRecords(t, root.store)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.signer)
				require.NoError(t, err)
				require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
				syncRelayMatrixNode(t, relay)
				_, _, err = relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Acknowledged edit", Author: relay.account})
				require.NoError(t, err)
				syncRelayMatrixNode(t, relay)
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				checkpoint, err = root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.signer)
				require.NoError(t, err)
				require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
				syncRelayMatrixNode(t, relay)
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				intermediateEpoch := binding.RelayConfig.ResetEpoch - 1
				nextEpochState := func() []db.ImportRecord {
					var state []db.ImportRecord
					for record, err := range relay.store.ExportRelayState(ctx) {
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
				installedBefore := relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID)
				require.NotEmpty(t, installedBefore)
				restored := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
				root.store = restored
				root.serve(t)
				grantBefore, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
				require.NoError(t, err)
				corrupt.Store(true)
				counted := &failRelayRewind{Storage: relay.store, RelayArtifactStorage: relay.store.(db.RelayArtifactStorage), RelayResetStore: relay.store.(db.RelayResetStore)}
				syncErr := federation.SyncFederationOnce(ctx, counted, binding, relay.credential)
				if field == "authority" {
					require.ErrorContains(t, syncErr, "root reset does not match pinned authority")
				} else {
					require.ErrorContains(t, syncErr, "relay reset translation does not match authenticated hop and root checkpoint")
				}
				require.ErrorContains(t, syncErr, "root hub lost 1 acknowledged relay edit; resending")
				require.True(t, corrupted.Load(), "sync error: %v", syncErr)
				require.Equal(t, 1, counted.calls, "recovery rewinds deliveries before attempting activation")
				grantAfter, err := restored.AuthorizeFederationToken(ctx, relay.credential.Token, root.project.ID, "pull")
				require.NoError(t, err)
				require.Equal(t, grantBefore.RelayResetEpoch, grantAfter.RelayResetEpoch, "a rejected checkpoint must not activate the upstream reset generation")
				bindingAfter, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.Equal(t, binding.RelayConfig.ResetEpoch, bindingAfter.RelayConfig.ResetEpoch, "a rejected checkpoint must not replace the installed snapshot")
				require.Equal(t, installedBefore, relayRestoreMeta(t, relay.store, db.RelayResetMetadataPrefix+root.project.UID), "a rejected checkpoint must not replace the installed snapshot")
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
	db.RelayResetStore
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
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-parent-project", true)
			syncRelayMatrixNode(t, relay)
			parentProject := root.project
			rootCtx := db.WithRootAttribution(ctx, root.signer, root.account)

			childProject, err := root.store.CreateProject(ctx, "child-project")
			require.NoError(t, err)
			_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: childProject.ID, Role: db.FederationRoleHub, HubProjectID: childProject.ID, HubProjectUID: childProject.UID, Enabled: true})
			require.NoError(t, err)
			childRoot := &relayMatrixNode{http: root.http, userToken: root.userToken, project: childProject}
			childRelay := &relayMatrixNode{store: relay.store, account: relay.account, credentials: relay.credentials}
			enrollRelayMatrixReplica(t, childRoot, childRelay, "relay-child-project", true)

			parent, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Parent", Author: root.account})
			require.NoError(t, err)
			child, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: childProject.ID, Title: "Child in another project", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, childRelay)

			_, err = root.store.EditIssueAtomic(rootCtx, db.EditIssueAtomicParams{IssueID: child.ID, Actor: root.account, SetParent: &parent.ID})
			require.NoError(t, err)
			sameProjectChild, _, err := root.store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Child in the same project", Author: root.account, Links: []db.InitialLink{{Type: "parent", ToNumber: parent.ID}}})
			require.NoError(t, err)

			// Install only the parent's checkpoint. The other project hasn't
			// received the event that set its child's parent.
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))

			for _, uid := range []string{child.UID, sameProjectChild.UID} {
				localChild, err := relay.store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
				require.NoError(t, err)
				link, err := relay.store.ParentOf(ctx, localChild.ID)
				require.NoError(t, err, "checkpoint must restore the link for child %s", uid)
				require.Equal(t, parent.UID, link.ToIssueUID)
			}
		})
	}
}
