package federationtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	katauid "go.kenn.io/kata/internal/uid"
)

func checkFederationInboxStaysLocal(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()

	t.Run("hub inbox stays off federation stream and signed receipts", func(t *testing.T) {
		hub, err := store.CreateProject(ctx, "inbox-hub-project")
		require.NoError(t, err)
		_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID: hub.ID, Actor: "operator",
			Patch: map[string]jsontext.Value{"role": jsontext.Value(`"archive"`), "area": jsontext.Value(`"Work"`)},
		})
		require.NoError(t, err)

		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
			ProjectUID: hub.UID, AuthorityUID: store.InstanceUID(),
			KeyID: db.RootPublicKeyID(pub), PublicKey: pub,
		}))
		signedCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{
			AuthorityUID: store.InstanceUID(),
			PrivateKey:   priv,
		}, "operator")

		// Designate hub as local Inbox before enabling federation.
		des, err := store.DesignateInboxProject(signedCtx, db.DesignateInboxProjectIn{ProjectID: hub.ID, Actor: "operator"})
		require.NoError(t, err)
		require.True(t, des.Changed)
		require.Len(t, des.Events, 1)
		require.Equal(t, db.ProjectInboxUpdatedEventType, des.Events[0].Type)
		require.JSONEq(t, `{"area":"Work","role":"inbox"}`, string(des.Project.Metadata))

		_, err = store.EnableProjectFederation(signedCtx, hub.ID, "operator")
		require.NoError(t, err)

		// ReadFederation baseline must contain shared role:"archive" and never role:"inbox".
		fed, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: hub.ID, AfterID: 0, Limit: 50,
		})
		require.NoError(t, err)
		require.NotEmpty(t, fed.Events)
		var enableMeta map[string]string
		for _, ev := range fed.Events {
			require.NotEqual(t, db.ProjectInboxUpdatedEventType, ev.Type)
			if ev.Type == "project.federation_enabled" {
				var enablePayload struct {
					Metadata map[string]string `json:"metadata"`
				}
				require.NoError(t, json.Unmarshal([]byte(ev.Payload), &enablePayload))
				enableMeta = enablePayload.Metadata
			}
		}
		require.Equal(t, map[string]string{"area": "Work", "role": "archive"}, enableMeta)

		// Prove signing is active: an ordinary shared metadata edit emits a root attribution receipt.
		receiptsInitial, err := store.AttributionReceiptsAfter(ctx, hub.UID, 1, 0, 50)
		require.NoError(t, err)
		sharedEdit, err := store.PatchProjectMetadata(signedCtx, db.PatchProjectMetadataIn{
			ProjectID: hub.ID, Actor: "operator",
			Patch: map[string]jsontext.Value{"area": jsontext.Value(`"Work2"`)},
		})
		require.NoError(t, err)
		require.True(t, sharedEdit.Changed)
		receiptsBefore, err := store.AttributionReceiptsAfter(ctx, hub.UID, 1, 0, 50)
		require.NoError(t, err)
		require.Greater(t, len(receiptsBefore), len(receiptsInitial), "shared metadata edit must emit a signed receipt")
		fedAfterShared, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: hub.ID, AfterID: fed.NextAfterID, Limit: 50,
		})
		require.NoError(t, err)
		require.NotEmpty(t, fedAfterShared.Events)
		cursorBefore := fedAfterShared.NextAfterID

		// Local Inbox changes after federation enablement never emit receipts or federated events.
		cleared, err := store.PatchProjectMetadata(signedCtx, db.PatchProjectMetadataIn{
			ProjectID: hub.ID, Actor: "operator",
			Patch: map[string]jsontext.Value{"role": jsontext.Value("null")},
		})
		require.NoError(t, err)
		require.True(t, cleared.Changed)
		require.Equal(t, db.ProjectInboxUpdatedEventType, cleared.Event.Type)
		// Clearing local Inbox reveals the preserved shared role:"archive".
		require.JSONEq(t, `{"area":"Work2","role":"archive"}`, string(cleared.Project.Metadata))

		des2, err := store.DesignateInboxProject(signedCtx, db.DesignateInboxProjectIn{ProjectID: hub.ID, Actor: "operator"})
		require.NoError(t, err)
		require.True(t, des2.Changed)

		fedAfter, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: hub.ID, AfterID: cursorBefore, Limit: 50,
		})
		require.NoError(t, err)
		require.Empty(t, fedAfter.Events, "local Inbox mutations must not enter the federation stream")

		receiptsAfter, err := store.AttributionReceiptsAfter(ctx, hub.UID, 1, 0, 50)
		require.NoError(t, err)
		require.Len(t, receiptsAfter, len(receiptsBefore), "local Inbox events must not emit root attribution receipts")
		require.Equal(t, receiptsBefore[len(receiptsBefore)-1].Sequence, receiptsAfter[len(receiptsAfter)-1].Sequence)

		// Purge an issue to trigger a baseline refresh; shared role:"archive" must survive.
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.ID, Title: "purge-me", Author: "operator"})
		require.NoError(t, err)
		_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "operator", "")
		require.NoError(t, err)
		_, err = store.PurgeIssue(ctx, issue.ID, "operator", nil)
		require.NoError(t, err)

		// Metadata read triggers the lazy purge baseline refresh; event page reads it back.
		meta, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: hub.ID, Metadata: true,
		})
		require.NoError(t, err)
		refreshed, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: hub.ID, AfterID: meta.Binding.ReplayHorizonEventID - 1, Limit: 50,
		})
		require.NoError(t, err)
		var lastEnable map[string]string
		for _, ev := range refreshed.Events {
			if ev.Type == "project.federation_enabled" {
				var p struct {
					Metadata map[string]string `json:"metadata"`
				}
				require.NoError(t, json.Unmarshal([]byte(ev.Payload), &p))
				lastEnable = p.Metadata
			}
		}
		require.Equal(t, map[string]string{"area": "Work2", "role": "archive"}, lastEnable)
	})

	t.Run("read-only spoke can designate and clear local inbox and keeps audit on reset", func(t *testing.T) {
		spoke, err := store.CreateProject(ctx, "inbox-ro-spoke")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: spoke.ID, Role: db.FederationRoleSpoke,
			HubURL: "http://hub.example", HubProjectID: 7, HubProjectUID: spoke.UID,
			Enabled: true, PushEnabled: false,
		})
		require.NoError(t, err)

		des, err := store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: spoke.ID, Actor: "operator"})
		require.NoError(t, err)
		require.True(t, des.Changed)
		require.JSONEq(t, `{"role":"inbox"}`, string(des.Project.Metadata))

		// Direct reset retains project.inbox_updated audit events and local Inbox designation.
		require.NoError(t, store.ResetFederatedProject(ctx, spoke.ID, 0, 0))
		events, err := store.EventsAfter(ctx, db.EventsAfterParams{AfterID: 0, ProjectID: spoke.ID, Limit: 50})
		require.NoError(t, err)
		var sawInbox bool
		for _, ev := range events {
			if ev.Type == db.ProjectInboxUpdatedEventType {
				sawInbox = true
			}
		}
		require.True(t, sawInbox, "direct reset must retain local project.inbox_updated audit events")
		afterReset, err := store.ProjectByID(ctx, spoke.ID)
		require.NoError(t, err)
		require.JSONEq(t, `{"role":"inbox"}`, string(afterReset.Metadata))

		// Direct push spoke local Inbox events preserve the local caller actor.
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: spoke.ID, Role: db.FederationRoleSpoke,
			HubURL: "http://hub.example", HubProjectID: 7, HubProjectUID: spoke.UID,
			Enabled: true, PushEnabled: true, Actor: "bound-enrollment-actor",
		})
		require.NoError(t, err)
		clearedPush, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID: spoke.ID, Actor: "local-member",
			Patch: map[string]jsontext.Value{"role": jsontext.Value("null")},
		})
		require.NoError(t, err)
		require.Equal(t, "local-member", clearedPush.Event.Actor)
		desActor, err := store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: spoke.ID, Actor: "local-member"})
		require.NoError(t, err)
		require.Len(t, desActor.Events, 1)
		require.Equal(t, "local-member", desActor.Events[0].Actor)

		// Combined patch rejection is enforced inside the write transaction.
		_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID: spoke.ID, Actor: "local-member", RejectCombinedInbox: true,
			Patch: map[string]jsontext.Value{"role": jsontext.Value("null"), "area": jsontext.Value(`"Work"`)},
		})
		require.ErrorIs(t, err, db.ErrInvalidInboxDesignation)

		// Read-only spoke can also clear its local Inbox.
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: spoke.ID, Role: db.FederationRoleSpoke,
			HubURL: "http://hub.example", HubProjectID: 7, HubProjectUID: spoke.UID,
			Enabled: true, PushEnabled: false,
		})
		require.NoError(t, err)
		cleared, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID: spoke.ID, Actor: "operator",
			Patch: map[string]jsontext.Value{"role": jsontext.Value("null")},
		})
		require.NoError(t, err)
		require.True(t, cleared.Changed)
		require.JSONEq(t, `{}`, string(cleared.Project.Metadata))
	})

	t.Run("empty adoption and uid rewrite preserve local inbox", func(t *testing.T) {
		local, err := store.CreateProject(ctx, "inbox-empty-adopt")
		require.NoError(t, err)
		_, err = store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: local.ID, Actor: "operator"})
		require.NoError(t, err)

		hubUID, err := katauid.New()
		require.NoError(t, err)
		adoptParams := db.AdoptProjectIntoFederationParams{
			ProjectID: local.ID, HubURL: "http://hub.example", HubProjectID: 99,
			HubProjectUID: hubUID, ReplayHorizonEventID: 1, Actor: "operator", EmptyOnly: true,
		}
		adoptedRes, err := store.AdoptProjectIntoFederation(ctx, adoptParams)
		require.NoError(t, err, "EmptyOnly attachment must allow a project whose only state is local Inbox")
		require.JSONEq(t, `{"role":"inbox"}`, string(adoptedRes.Project.Metadata))

		// Idempotent retry also returns the overlaid local Inbox metadata.
		retryRes, err := store.AdoptProjectIntoFederation(ctx, adoptParams)
		require.NoError(t, err)
		require.JSONEq(t, `{"role":"inbox"}`, string(retryRes.Project.Metadata))

		adopted, err := store.ProjectByID(ctx, local.ID)
		require.NoError(t, err)
		require.Equal(t, hubUID, adopted.UID)
		require.JSONEq(t, `{"role":"inbox"}`, string(adopted.Metadata))
	})

	t.Run("merge transfers local inbox without leaking on federation enable", func(t *testing.T) {
		src, err := store.CreateProject(ctx, "inbox-merge-src")
		require.NoError(t, err)
		dst, err := store.CreateProject(ctx, "inbox-merge-dst")
		require.NoError(t, err)
		_, err = store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: src.ID, Actor: "operator"})
		require.NoError(t, err)

		merged, err := store.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: src.ID, TargetProjectID: dst.ID, Actor: "operator",
		})
		require.NoError(t, err)
		require.Nil(t, merged.MetadataEvent)
		require.NotNil(t, merged.InboxEvent)
		require.Equal(t, db.ProjectInboxUpdatedEventType, merged.InboxEvent.Type)
		require.JSONEq(t, `{"role":"inbox"}`, string(merged.Target.Metadata))

		_, err = store.EnableProjectFederation(ctx, dst.ID, "operator")
		require.NoError(t, err)
		fed, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: dst.ID, AfterID: 0, Limit: 20,
		})
		require.NoError(t, err)
		for _, ev := range fed.Events {
			require.NotContains(t, ev.Payload, `"inbox"`)
		}
	})

	t.Run("legacy remote inbox events and baselines do not clobber local inbox or shared roles", func(t *testing.T) {
		spoke, err := store.CreateProject(ctx, "inbox-legacy-remote")
		require.NoError(t, err)
		personal, err := store.CreateProject(ctx, "inbox-legacy-personal")
		require.NoError(t, err)
		_, err = store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: personal.ID, Actor: "operator"})
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: spoke.ID, Role: db.FederationRoleSpoke,
			HubURL: "http://hub.example", HubProjectID: 12, HubProjectUID: spoke.UID,
			Enabled: true, PushEnabled: false,
		})
		require.NoError(t, err)

		originUID, err := katauid.New()
		require.NoError(t, err)
		now := time.Now().UTC().Truncate(time.Millisecond)
		makeRemote := func(evType, payload string, hlcMS int64) db.RemoteEvent {
			evUID, err := katauid.New()
			require.NoError(t, err)
			hash, err := db.EventContentHash(db.EventHashInput{
				UID: evUID, OriginInstanceUID: originUID,
				ProjectUID: spoke.UID, ProjectName: spoke.Name,
				Type: evType, Actor: "hub",
				HLCPhysicalMS: hlcMS, HLCCounter: 1,
				CreatedAt: now.Format("2006-01-02T15:04:05.000Z"),
				Payload:   jsontext.Value(payload),
			})
			require.NoError(t, err)
			return db.RemoteEvent{
				EventUID: evUID, OriginInstanceUID: originUID,
				ProjectUID: spoke.UID, ProjectName: spoke.Name,
				Type: evType, Actor: "hub",
				Payload:       jsontext.Value(payload),
				HLCPhysicalMS: hlcMS, HLCCounter: 1,
				ContentHash: hash, CreatedAt: now,
			}
		}
		// 1) Remote sets role:"archive"
		// 2) Legacy hub baseline carries role:"inbox" -> must keep "archive"
		baselineEvents := []db.RemoteEvent{
			makeRemote("project.federation_enabled", `{"project_uid":"`+spoke.UID+`","project_name":"`+spoke.Name+`","metadata":{"role":"archive"}}`, 1000),
			makeRemote("project.federation_enabled", `{"project_uid":"`+spoke.UID+`","project_name":"`+spoke.Name+`","metadata":{"role":"inbox","area":"Ops"}}`, 2000),
		}
		_, err = store.InsertRemoteEvents(ctx, spoke.ID, baselineEvents)
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, spoke.ID))

		gotAfterBaseline, err := store.ProjectByID(ctx, spoke.ID)
		require.NoError(t, err)
		require.JSONEq(t, `{"area":"Ops","role":"archive"}`, string(gotAfterBaseline.Metadata))

		// 3) Legacy hub transition "inbox" -> "review" -> must apply "review"
		// 4) Legacy hub transition "review" -> "inbox" -> must be ignored (keep "review")
		transitionEvents := []db.RemoteEvent{
			makeRemote("project.metadata_updated", `{"diff":{"role":{"from":"inbox","to":"review"}},"revision_new":2}`, 3000),
			makeRemote("project.metadata_updated", `{"diff":{"role":{"from":"review","to":"inbox"}},"revision_new":3}`, 4000),
		}
		_, err = store.InsertRemoteEvents(ctx, spoke.ID, transitionEvents)
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, spoke.ID))

		gotSpoke, err := store.ProjectByID(ctx, spoke.ID)
		require.NoError(t, err)
		require.JSONEq(t, `{"area":"Ops","role":"review"}`, string(gotSpoke.Metadata))
		gotPersonal, err := store.ProjectByID(ctx, personal.ID)
		require.NoError(t, err)
		require.JSONEq(t, `{"role":"inbox"}`, string(gotPersonal.Metadata))
	})

	t.Run("purge clears local inbox and UI inbox view stays empty", func(t *testing.T) {
		p, err := store.CreateProject(ctx, "inbox-purge-me")
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "ephemeral", Author: "operator"})
		require.NoError(t, err)
		_, err = store.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: p.ID, Actor: "operator"})
		require.NoError(t, err)

		if ui, ok := store.(db.UIStore); ok {
			snap, err := ui.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
			require.NoError(t, err)
			require.Len(t, snap.Issues, 1)
		}

		_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Force: true, Actor: "operator"})
		require.NoError(t, err)
		_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: p.ID, Actor: "operator"})
		require.NoError(t, err)

		if ui, ok := store.(db.UIStore); ok {
			snap, err := ui.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
			require.NoError(t, err)
			require.Empty(t, snap.Issues)
		}
		_ = backend
	})

	return nil
}
