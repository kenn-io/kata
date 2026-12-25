package relaytest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RunRelayReceiptReplacement exercises root receipts that reuse positions after a restore.
func RunRelayReceiptReplacement(t *testing.T, store db.Storage) {
	t.Run("comment edit displaces issue creator", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "receipt replacement reset")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		root := "00000000000000000000000002"
		pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}
		require.NoError(t, store.PinRootAuthority(ctx, pin))
		config := db.RelayBindingConfig{ProtocolVersion: 1, BindingUID: project.UID, AuthorityUID: root, UpstreamInstanceUID: root, HubPath: []string{root, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1}
		_, err = store.SetRelayBindingConfig(ctx, project.ID, config)
		require.NoError(t, err)
		issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "member", Title: "Edit"})
		require.NoError(t, err)
		comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "member", Body: "Before"})
		require.NoError(t, err)
		_, edited, changed, err := store.EditComment(ctx, db.EditCommentParams{IssueID: issue.ID, CommentUID: comment.UID, Actor: "member", Body: "After"})
		require.NoError(t, err)
		require.True(t, changed)
		require.NotNil(t, edited)
		proof := db.AttributionReceipt{Version: 1, ProjectUID: project.UID, EventUID: created.UID, ContentHash: created.ContentHash, AuthorityUID: root, KeyID: pin.KeyID, AccountableActor: "member", SourceActor: created.Actor, IngressInstanceUID: store.InstanceUID(), AcceptedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ResetEpoch: 1, Sequence: 1}
		proof, err = feddb.SignRootReceipt(proof, private)
		require.NoError(t, err)
		require.NoError(t, store.ApplyUpstreamAttribution(ctx, pin, proof))
		got, err := store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
		require.NoError(t, err)
		require.Equal(t, proof, got)
		proof.EventUID, proof.ContentHash, proof.SourceActor = edited.UID, edited.ContentHash, edited.Actor
		proof, err = feddb.SignRootReceipt(proof, private)
		require.NoError(t, err)
		body, err := json.Marshal(proof)
		require.NoError(t, err)
		envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: 1, BindingUID: config.BindingUID, ProjectUID: project.UID, AuthorityUID: root, SenderInstanceUID: root, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 1, Stream: db.RelayStreamReceipt, Path: []string{root}, SourceUID: proof.EventUID, SourceHash: proof.ContentHash, Body: body})
		require.NoError(t, err)
		bad := envelope
		bad.SourceUID = proof.EventUID + ":" + strings.Repeat("0", 64)
		bad, err = feddb.SealRelayEnvelope(bad)
		require.NoError(t, err)
		_, err = store.AcceptRelayDeliveries(ctx, config.BindingUID, db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{bad}})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		before, err := store.(db.UIStore).UIEventCursor(ctx)
		require.NoError(t, err)
		_, err = store.AcceptRelayDeliveries(ctx, config.BindingUID, db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{envelope}})
		require.NoError(t, err)
		_, err = store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
		require.ErrorIs(t, err, db.ErrNotFound)
		after, err := store.(db.UIStore).UIEventCursor(ctx)
		require.NoError(t, err)
		require.Greater(t, after, before)
		reset, err := store.PurgeResetCheck(ctx, before, project.ID)
		require.NoError(t, err)
		require.Greater(t, reset, before)
	})
	for _, tc := range []struct {
		name                string
		sequence            int64
		when                time.Duration
		otherWhen           time.Duration
		wantError           bool
		rewind              bool
		reopened            bool
		unacked             bool
		eventGone           bool
		sourceGone          bool
		displacedSourceGone bool
	}{
		{"same event", 3, time.Second, 0, false, false, false, false, false, false, false},
		{"same event source absent", 3, time.Second, 0, false, false, false, false, false, true, false},
		{"same event different hash", 3, time.Second, 0, false, false, false, false, false, true, false},
		{"both conflicts", 2, time.Second, 0, false, false, false, false, false, false, false},
		{"displaced source absent", 2, time.Second, 0, false, false, false, false, false, false, true},
		{"equal time", 2, 0, 0, false, false, false, false, false, false, false},
		{"older time", 2, -time.Second, 0, false, false, false, false, false, false, false},
		{"one newer conflict", 2, time.Second, 2 * time.Second, false, false, false, false, false, false, false},
		{"clock rollback after restore", 3, -time.Second, 0, false, true, true, false, false, false, false},
		{"retained receipt after rewind", 3, -time.Second, 0, false, true, false, false, false, false, false},
		{"lost push response after restore", 4, -time.Second, 0, false, true, true, true, false, false, false},
		{"displaced event absent", 2, -time.Second, 0, false, false, false, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, tc.name)
			require.NoError(t, err)
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			root := "00000000000000000000000002"
			pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, store.PinRootAuthority(ctx, pin))
			config := db.RelayBindingConfig{ProtocolVersion: 1, BindingUID: project.UID, AuthorityUID: root, UpstreamInstanceUID: root, HubPath: []string{root, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1}
			_, err = store.SetRelayBindingConfig(ctx, project.ID, config)
			require.NoError(t, err)
			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			var issues []db.Issue
			var proofs []db.AttributionReceipt
			issueCount := 2
			if tc.unacked {
				issueCount = 3
			}
			for i := range issueCount {
				issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "member", Title: "Edit"})
				require.NoError(t, err)
				acceptedAt := base
				if i == 1 {
					acceptedAt = acceptedAt.Add(tc.otherWhen)
				}
				proof, err := feddb.SignRootReceipt(db.AttributionReceipt{Version: 1, ProjectUID: project.UID, EventUID: event.UID, ContentHash: event.ContentHash, AuthorityUID: root, KeyID: pin.KeyID, AccountableActor: "member", SourceActor: event.Actor, IngressInstanceUID: store.InstanceUID(), AcceptedAt: acceptedAt, ResetEpoch: 1, Sequence: int64(i + 1)}, private)
				require.NoError(t, err)
				if !tc.unacked || i != 2 {
					require.NoError(t, store.ApplyUpstreamAttribution(ctx, pin, proof))
				}
				issues, proofs = append(issues, issue), append(proofs, proof)
			}
			if tc.rewind {
				pending, err := store.PendingRelayDeliveries(ctx, config.BindingUID, db.RelayStreamEvent, 10)
				require.NoError(t, err)
				require.Len(t, pending, issueCount)
				require.NoError(t, store.AckRelayDeliveries(ctx, config.BindingUID, 1, db.RelayStreamEvent, pending[1].Sequence, pending[1].Digest))
				if tc.unacked {
					// The root accepted this emitted delivery, but its push response was lost.
					require.NoError(t, store.ApplyUpstreamAttribution(ctx, pin, proofs[2]))
				}
				count, err := store.RewindRelayDeliveries(ctx, config.BindingUID, 1, pending[0].Sequence)
				require.NoError(t, err)
				require.Equal(t, 1, count)
			}
			if tc.eventGone {
				execer := store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err := execer.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, proofs[1].EventUID)
				require.NoError(t, err)
				_, err = execer.ExecContext(ctx, `DELETE FROM issues WHERE uid=$1`, issues[1].UID)
				require.NoError(t, err)
			}
			index := 0
			if tc.reopened {
				index = 1
			}
			if tc.unacked {
				index = 2
			}
			removeSource := func(eventUID string) {
				execer := store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err := execer.ExecContext(ctx, `DELETE FROM federation_relay_outbox WHERE stream=$1 AND source_uid=$2`, db.RelayStreamEvent, eventUID)
				require.NoError(t, err)
				_, err = execer.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, eventUID)
				require.NoError(t, err)
			}
			if tc.sourceGone {
				removeSource(proofs[index].EventUID)
			}
			incoming := proofs[index]
			incoming.Sequence, incoming.AcceptedAt = tc.sequence, base.Add(tc.when)
			if tc.name == "same event different hash" {
				incoming.ContentHash = strings.Repeat("a", 64)
			}
			incoming, err = feddb.SignRootReceipt(incoming, private)
			require.NoError(t, err)
			if !tc.reopened {
				require.ErrorContains(t, store.ApplyUpstreamAttribution(ctx, pin, incoming), "conflicting immutable root receipt")
			}
			body, err := json.Marshal(incoming)
			require.NoError(t, err)
			envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: 1, BindingUID: config.BindingUID, ProjectUID: project.UID, AuthorityUID: root, SenderInstanceUID: root, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 1, Stream: db.RelayStreamReceipt, Path: []string{root}, SourceUID: incoming.EventUID, SourceHash: incoming.ContentHash, Body: body})
			require.NoError(t, err)
			_, err = store.AcceptRelayDeliveries(ctx, config.BindingUID, db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{envelope}})
			if tc.wantError {
				require.ErrorContains(t, err, "conflicting immutable root receipt")
				for i, issue := range issues {
					if tc.rewind && i == 1 {
						continue
					}
					got, err := store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
					require.NoError(t, err)
					require.Equal(t, proofs[i], got)
				}
				return
			}
			require.NoError(t, err)
			got, err := store.EntityAttribution(ctx, project.UID, "issue", issues[index].UID)
			if tc.name == "same event different hash" {
				require.ErrorIs(t, err, db.ErrNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, incoming, got)
			if tc.reopened {
				retained, err := store.EntityAttribution(ctx, project.UID, "issue", issues[0].UID)
				require.NoError(t, err)
				require.Equal(t, proofs[0], retained)
			}
			if tc.sequence == 2 {
				_, err = store.EntityAttribution(ctx, project.UID, "issue", issues[1].UID)
				require.Error(t, err)
				key := feddb.DisplacedRelayReceiptKey(project.UID, proofs[1].EventUID)
				var witness string
				for meta, err := range store.ExportMeta(ctx) {
					require.NoError(t, err)
					if meta.Key == key {
						witness = meta.Value
					}
				}
				if tc.eventGone {
					require.Empty(t, witness)
					return
				}
				require.NotEmpty(t, witness)
				var displaced feddb.DisplacedRelayReceipt
				require.NoError(t, json.Unmarshal([]byte(witness), &displaced))
				require.Equal(t, proofs[1], displaced.Receipt)
				require.Equal(t, issues[1].UID, displaced.EntityUID)
				if tc.displacedSourceGone {
					removeSource(proofs[1].EventUID)
				}
				reissued := proofs[1]
				reissued.Sequence = 9
				reissued, err = feddb.SignRootReceipt(reissued, private)
				require.NoError(t, err)
				body, err := json.Marshal(reissued)
				require.NoError(t, err)
				envelope, err = feddb.SealRelayEnvelope(db.RelayEnvelope{Version: 1, BindingUID: config.BindingUID, ProjectUID: project.UID, AuthorityUID: root, SenderInstanceUID: root, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 2, Stream: db.RelayStreamReceipt, Path: []string{root}, SourceUID: reissued.EventUID, SourceHash: reissued.ContentHash, Body: body})
				require.NoError(t, err)
				_, err = store.AcceptRelayDeliveries(ctx, config.BindingUID, db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{envelope}})
				require.NoError(t, err)
				got, err := store.EntityAttribution(ctx, project.UID, "issue", issues[1].UID)
				require.NoError(t, err)
				require.Equal(t, reissued, got)
				for meta, err := range store.ExportMeta(ctx) {
					require.NoError(t, err)
					require.NotEqual(t, key, meta.Key)
				}
			}
		})
	}
}
