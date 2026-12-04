package dbtest

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// RunRelayReceiptReplacement exercises root receipts that reuse positions after a restore.
func RunRelayReceiptReplacement(t *testing.T, store db.Storage) {
	for _, tc := range []struct {
		name      string
		sequence  int64
		when      time.Duration
		otherWhen time.Duration
		wantError bool
	}{
		{"same event", 3, time.Second, 0, false},
		{"both conflicts", 2, time.Second, 0, false},
		{"equal time", 2, 0, 0, true},
		{"older time", 2, -time.Second, 0, true},
		{"one newer conflict", 2, time.Second, 2 * time.Second, true},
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
			for i := range 2 {
				issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "member", Title: "Edit"})
				require.NoError(t, err)
				acceptedAt := base
				if i == 1 {
					acceptedAt = acceptedAt.Add(tc.otherWhen)
				}
				proof, err := db.SignRootReceipt(db.AttributionReceipt{Version: 1, ProjectUID: project.UID, EventUID: event.UID, ContentHash: event.ContentHash, AuthorityUID: root, KeyID: pin.KeyID, AccountableActor: "member", SourceActor: event.Actor, IngressInstanceUID: store.InstanceUID(), AcceptedAt: acceptedAt, ResetEpoch: 1, Sequence: int64(i + 1)}, private)
				require.NoError(t, err)
				require.NoError(t, store.ApplyUpstreamAttribution(ctx, pin, proof))
				issues, proofs = append(issues, issue), append(proofs, proof)
			}
			incoming := proofs[0]
			incoming.Sequence, incoming.AcceptedAt = tc.sequence, base.Add(tc.when)
			incoming, err = db.SignRootReceipt(incoming, private)
			require.NoError(t, err)
			require.ErrorContains(t, store.ApplyUpstreamAttribution(ctx, pin, incoming), "conflicting immutable root receipt")
			body, err := json.Marshal(incoming)
			require.NoError(t, err)
			envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{Version: 1, BindingUID: config.BindingUID, ProjectUID: project.UID, AuthorityUID: root, SenderInstanceUID: root, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 1, Stream: db.RelayStreamReceipt, Path: []string{root}, SourceUID: incoming.EventUID, SourceHash: incoming.ContentHash, Body: body})
			require.NoError(t, err)
			_, err = store.AcceptRelayDeliveries(ctx, config.BindingUID, db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{envelope}})
			if tc.wantError {
				require.ErrorContains(t, err, "conflicting immutable root receipt")
				for i, issue := range issues {
					got, err := store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
					require.NoError(t, err)
					require.Equal(t, proofs[i], got)
				}
				return
			}
			require.NoError(t, err)
			got, err := store.EntityAttribution(ctx, project.UID, "issue", issues[0].UID)
			require.NoError(t, err)
			require.Equal(t, incoming, got)
			if tc.sequence == 2 {
				_, err = store.EntityAttribution(ctx, project.UID, "issue", issues[1].UID)
				require.Error(t, err)
			}
		})
	}
}
