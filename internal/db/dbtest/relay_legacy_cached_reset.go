package dbtest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// RunRelayLegacyCachedResetPrivacy checks that a root rebuilds a retained reset
// checkpoint written before history boundaries existed. Such a checkpoint has
// no history_event_id and can carry a historical event whose endpoint is in an
// unselected project. The checkpoint here is already activated, so no newer
// event forces a rebuild; only the missing boundary can. writeMeta replaces one
// daemon-local metadata value in the backend under test.
func RunRelayLegacyCachedResetPrivacy(t *testing.T, store db.Storage, writeMeta func(context.Context, string, string) error) {
	ctx := db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures)
	selected, err := store.CreateProject(ctx, "selected-project")
	require.NoError(t, err)
	unselected, err := store.CreateProject(ctx, "unselected-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: selected.ID, Role: db.FederationRoleHub, HubProjectID: selected.ID, HubProjectUID: selected.UID, Enabled: true})
	require.NoError(t, err)
	from, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: selected.ID, Author: "member", Title: "Selected link source"})
	require.NoError(t, err)
	private, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: unselected.ID, Author: "member", Title: "Private link endpoint"})
	require.NoError(t, err)
	link, err := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: private.ID, Type: "blocks", Author: "member"})
	require.NoError(t, err)
	unlinkEvent, err := store.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: from.ID, Actor: "member", FromUID: from.UID, ToUID: private.UID, FromShortID: from.ShortID, ToShortID: private.ShortID})
	require.NoError(t, err)

	public, signingKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: selected.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "member", AdminActor: "admin",
		PlaintextToken: "legacy-reset-parent-test-token", // #nosec G101 -- synthetic API token used only in this test.
	})
	require.NoError(t, err)
	admitted, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: selected.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006",
		ProtocolVersion: db.RelayProtocolVersion, Token: "legacy-reset-test-token", // #nosec G101 -- synthetic relay token used only in this test.
	})
	require.NoError(t, err)
	binding := admitted.Enrollment.RelayBindingUID
	resets, ok := store.(db.RelayResetStore)
	require.True(t, ok)
	signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: signingKey}
	metadataKey := db.RelayResetMetadataPrefix + selected.UID + "." + binding
	// Capture the prepared bytes and delivery state without offering any envelopes.
	state := func() (string, int64, []db.ImportRecord) {
		t.Helper()
		var metadata string
		found := false
		for record, err := range store.ExportMeta(ctx) {
			require.NoError(t, err)
			if record.Key == metadataKey {
				metadata, found = record.Value, true
			}
		}
		require.True(t, found, "prepared checkpoint must remain present")
		var epoch int64
		found = false
		for record, err := range store.ExportFederationEnrollments(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			if record.RelayBindingUID != nil && *record.RelayBindingUID == binding {
				epoch, found = record.RelayResetEpoch, true
			}
		}
		require.True(t, found, "relay grant must remain present")
		var deliveries []db.ImportRecord
		for record, err := range store.ExportRelayState(ctx) {
			require.NoError(t, err)
			if db.RelayDeliveryRecordBindingUID(record) == binding {
				deliveries = append(deliveries, record)
			}
		}
		return metadata, epoch, deliveries
	}
	workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: selected.ID, Name: "Checks", Actor: "member", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "check", Kind: "command", Command: "true"}}}})
	require.NoError(t, err)
	checkpoint, err := resets.CreateRelayReset(ctx, binding, signer)
	require.NoError(t, err)
	metaReader := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	key := db.RelayResetMetadataPrefix + selected.UID + "." + binding
	for _, section := range []string{"source", "entity"} {
		for _, tc := range []struct {
			definition string
			held       bool
		}{
			{`null`, true},
			{`{"version":1,"steps":null}`, true},
			{`{"version":1,"steps":[{"key":"run","kind":"argv"}]}`, true},
			{`{"version":2,"steps":[]}`, false},
			{`{"version":1,"steps":[{"key":"run","kind":"future"}]}`, false},
			{`"malformed"`, false},
			{``, false}, // Missing definition, distinct from explicit null.
		} {
			bad := checkpointWithWorkflowDefinition(t, checkpoint, selected, pin, signingKey, section, tc.definition)
			raw, err := json.Marshal(bad)
			require.NoError(t, err)
			require.NoError(t, writeMeta(ctx, metadataKey, string(raw)))
			_, _, err = db.DecodeRootResetPayload(pin, bad.Snapshot)
			require.NoError(t, err)
			_, err = resets.CreateRelayReset(ctx, binding, signer)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures, "cached content must be checked even when current rows are supported")
			if tc.held {
				assert.ErrorIs(t, err, db.ErrHeldWorkflowEvidence, "definition %q in %s", tc.definition, section)
			} else {
				require.NotErrorIs(t, err, db.ErrHeldWorkflowEvidence)
			}
			beforeMeta, beforeEpoch, beforeDeliveries := state()
			require.Equal(t, string(raw), beforeMeta)
			emitted, err := store.PendingRelayDeliveries(db.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), binding, db.RelayStreamEvent, 1024)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures, "held checkpoint cannot activate the next epoch")
			require.Empty(t, emitted)
			afterMeta, afterEpoch, afterDeliveries := state()
			require.Equal(t, beforeMeta, afterMeta)
			require.Equal(t, beforeEpoch, afterEpoch)
			require.ElementsMatch(t, beforeDeliveries, afterDeliveries)
			if tc.held {
				assert.ErrorIs(t, err, db.ErrHeldWorkflowEvidence, "definition %q in %s", tc.definition, section)
			} else {
				require.NotErrorIs(t, err, db.ErrHeldWorkflowEvidence)
			}
			var retained string
			require.NoError(t, metaReader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&retained))
			require.Equal(t, string(raw), retained, "refusal preserves exact signed checkpoint")
		}
	}
	// Restore the exact same owner backup before each operation: activation on
	// the unfixed gate changes the epoch and must not mask the download check.
	filter := db.ExportFilter{IncludeDeleted: true}
	records := relayOwnerRecords(t, store, filter)
	require.NotZero(t, checkpoint.Manifest.HistoryEventID)
	for _, section := range []string{"source", "entity"} {
		bad := checkpointWithWorkflowDefinition(t, checkpoint, selected, pin, signingKey, section, `{"version":1,"steps":[{"key":"check","kind":"command","command":"true"}]}`, true)
		require.NoError(t, db.VerifyRootResetManifest(pin, bad.Manifest, bad.Snapshot))
		require.NoError(t, db.ValidateRelayResetTranslation(bad.Translation.Authority, bad.Manifest, bad.Translation))
		_, _, err = db.DecodeRootResetPayload(pin, bad.Snapshot)
		require.NoError(t, err)
		raw, err := json.Marshal(bad)
		require.NoError(t, err)
		restored := replaceRelayOwnerMeta(t, records, key, string(raw))
		for _, operation := range []string{"download", "activation"} {
			t.Run(section+"/"+operation, func(t *testing.T) {
				require.NoError(t, db.ValidateImportReplay(restored, db.ImportOptions{}))
				require.NoError(t, store.ImportReplay(ctx, restored, db.ImportOptions{}))
				live, err := store.CronWorkflow(ctx, selected.ID, workflow.UID)
				require.NoError(t, err)
				require.Equal(t, workflow.Definition, live.Definition)
				before := relayOwnerRecords(t, store, filter)
				maximum, err := store.MaxEventID(ctx)
				require.NoError(t, err)
				var retained string
				require.NoError(t, metaReader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&retained))
				require.Equal(t, string(raw), retained)
				if operation == "download" {
					_, err = resets.CreateRelayReset(ctx, binding, signer)
				} else {
					var envelopes []db.RelayEnvelope
					envelopes, err = store.PendingRelayDeliveries(db.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), binding, db.RelayStreamEvent, 1024)
					assert.Empty(t, envelopes)
				}
				assert.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				assert.NotErrorIs(t, err, db.ErrHeldWorkflowEvidence)
				afterMaximum, err := store.MaxEventID(ctx)
				require.NoError(t, err)
				assert.Equal(t, maximum, afterMaximum)
				assert.Equal(t, before, relayOwnerRecords(t, store, filter), "refusal preserves metadata, grants, cursors, deliveries and events")
			})
		}
	}
	// Historical, strictly decodable workflows remain readable even when they
	// would not satisfy today's authoring validation.
	historical := `{"version":1,"steps":[]}`
	_, err = cron.ParseWorkflow([]byte(historical))
	require.Error(t, err)
	positive := checkpointWithWorkflowDefinition(t, checkpoint, selected, pin, signingKey, "source", historical)
	positiveRaw, err := json.Marshal(positive)
	require.NoError(t, err)
	positiveRecords := replaceRelayOwnerMeta(t, records, key, string(positiveRaw))
	require.NoError(t, db.ValidateImportReplay(positiveRecords, db.ImportOptions{}))
	require.NoError(t, store.ImportReplay(ctx, positiveRecords, db.ImportOptions{}))
	_, err = resets.CreateRelayReset(ctx, binding, signer)
	require.NoError(t, err)
	require.NoError(t, db.ValidateImportReplay(records, db.ImportOptions{}))
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	// The stored checkpoint, not current project rows, determines recipient support.
	for _, section := range []string{"source", "entity"} {
		argv := checkpointWithWorkflowDefinition(t, checkpoint, selected, pin, signingKey, section, `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf",""]}]}`)
		raw, err := json.Marshal(argv)
		require.NoError(t, err)
		require.NoError(t, writeMeta(ctx, metadataKey, string(raw)))
		oldPeer := db.WithRelayPeerFeatures(ctx, binding, "")
		_, err = resets.CreateRelayReset(oldPeer, binding, signer)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		beforeMeta, beforeEpoch, beforeDeliveries := state()
		require.Equal(t, string(raw), beforeMeta)
		emitted, err := store.PendingRelayDeliveries(db.WithRelayRequestedEpoch(oldPeer, checkpoint.Translation.Authority.Epoch), binding, db.RelayStreamEvent, 1024)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.Empty(t, emitted)
		afterMeta, afterEpoch, afterDeliveries := state()
		require.Equal(t, beforeMeta, afterMeta)
		require.Equal(t, beforeEpoch, afterEpoch)
		require.ElementsMatch(t, beforeDeliveries, afterDeliveries)
		wrongPeer := db.WithRelayPeerFeatures(ctx, "different-binding", db.CronWorkflowArgvEventFeature)
		_, err = resets.CreateRelayReset(wrongPeer, binding, signer)
		require.ErrorIs(t, err, db.ErrNotFound)
		peer := db.WithRelayPeerFeatures(ctx, binding, db.CronWorkflowArgvEventFeature)
		served, err := resets.CreateRelayReset(peer, binding, signer)
		require.NoError(t, err)
		require.Equal(t, argv.Snapshot, served.Snapshot)
		retained, _, _ := state()
		require.Equal(t, beforeMeta, retained)
	}
	// Retry the unchanged final argv checkpoint after the recipient advertises support.
	prepared, oldEpoch, _ := state()
	peer := db.WithRelayPeerFeatures(ctx, binding, db.CronWorkflowArgvEventFeature)
	_, err = store.PendingRelayDeliveries(db.WithRelayRequestedEpoch(peer, checkpoint.Translation.Authority.Epoch), binding, db.RelayStreamEvent, 1024)
	require.NoError(t, err, "the spoke activates the same prepared argv checkpoint")
	retained, newEpoch, _ := state()
	require.Equal(t, prepared, retained)
	require.Equal(t, oldEpoch+1, newEpoch)
	require.Equal(t, checkpoint.Translation.Authority.Epoch, newEpoch)

	legacy := legacyCheckpointWithEvent(t, checkpoint, pin, signingKey, remoteEventFromStored(unlinkEvent))
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, writeMeta(ctx, metadataKey, string(raw)))
	served, err := resets.CreateRelayReset(ctx, binding, signer)
	require.NoError(t, err)
	requireResetOmitsIssue(t, served, private)
}

// legacyCheckpointWithEvent models an authentic checkpoint from an earlier
// builder: its signed source bytes include event and it has no history boundary.
func legacyCheckpointWithEvent(t *testing.T, checkpoint db.RelayResetCheckpoint, pin db.RootKeyPin, signingKey ed25519.PrivateKey, event db.RemoteEvent) db.RelayResetCheckpoint {
	t.Helper()
	var sources [][]byte
	require.NoError(t, json.Unmarshal(checkpoint.Snapshot.Events, &sources))
	historical, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	sources = append(sources, historical)
	checkpoint.Snapshot.Events, err = json.Marshal(sources)
	require.NoError(t, err)
	checkpoint.Translation.SnapshotDigest, err = db.RootResetSnapshotDigest(checkpoint.Snapshot)
	require.NoError(t, err)
	checkpoint.Manifest.HistoryEventID = 0
	checkpoint.Manifest, err = db.SignRootResetManifest(checkpoint.Manifest, checkpoint.Snapshot, signingKey)
	require.NoError(t, err)
	require.NoError(t, db.VerifyRootResetManifest(pin, checkpoint.Manifest, checkpoint.Snapshot))
	return checkpoint
}

func requireResetOmitsIssue(t *testing.T, checkpoint db.RelayResetCheckpoint, issue db.Issue) {
	t.Helper()
	require.NotEmpty(t, issue.ShortID)
	for _, section := range [][]byte{checkpoint.Snapshot.Events, checkpoint.Snapshot.Entities} {
		var bodies [][]byte
		require.NoError(t, json.Unmarshal(section, &bodies))
		for _, body := range bodies {
			source, err := db.DecodeRelaySourceEvent(body)
			require.NoError(t, err)
			if source.IssueUID != nil {
				require.NotEqual(t, issue.UID, *source.IssueUID, "signed reset cannot disclose an excluded historical issue")
			}
			if source.RelatedIssueUID != nil {
				require.NotEqual(t, issue.UID, *source.RelatedIssueUID, "signed reset cannot disclose an excluded historical endpoint")
			}
			require.NotContains(t, string(source.Payload), issue.UID, "signed reset cannot disclose an excluded historical endpoint")
			field, disclosed, err := payloadDisclosesIssueShortID(source.Type, source.Payload, issue)
			require.NoError(t, err)
			require.Falsef(t, disclosed, "signed reset cannot disclose an excluded historical short ID in %s", field)
		}
	}
}

func payloadDisclosesIssueShortID(eventType string, raw []byte, issue db.Issue) (string, bool, error) {
	if issue.ShortID == "" {
		return "", false, nil
	}
	if eventType == "close.throttled" {
		var payload db.CloseThrottledPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return "", false, err
		}
		if matchesIssueShortIDRef(payload.Parent, issue.ShortID) {
			return "parent", true, nil
		}
		if payload.Prior != nil && matchesIssueShortIDRef(*payload.Prior, issue.ShortID) {
			return "prior", true, nil
		}
		for _, ref := range payload.Cohort {
			if matchesIssueShortIDRef(ref, issue.ShortID) {
				return "cohort", true, nil
			}
		}
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", false, err
	}
	field, disclosed := walkPayloadForShortID(eventType, doc, issue, true)
	return field, disclosed, nil
}

func walkPayloadForShortID(eventType string, value any, issue db.Issue, topLevel bool) (string, bool) {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			if str, ok := item.(string); ok {
				switch {
				case key == "short_id" || strings.HasSuffix(key, "_short_id"):
					if !shortIDBelongsToOtherIssue(eventType, typed, key, issue.UID, topLevel) && matchesIssueShortIDRef(str, issue.ShortID) {
						return key, true
					}
				case key == "issue_ref":
					if matchesIssueShortIDRef(str, issue.ShortID) {
						return key, true
					}
				}
				continue
			}
			if field, disclosed := walkPayloadForShortID(eventType, item, issue, false); disclosed {
				return field, true
			}
		}
	case []any:
		for _, item := range typed {
			if field, disclosed := walkPayloadForShortID(eventType, item, issue, false); disclosed {
				return field, true
			}
		}
	}
	return "", false
}

func shortIDBelongsToOtherIssue(eventType string, obj map[string]any, key, excludedUID string, topLevel bool) bool {
	var uidKeys []string
	switch key {
	case "short_id":
		uidKeys = []string{"uid"}
	case "from_short_id":
		uidKeys = []string{"from_uid", "from_issue_uid", "link_from_uid"}
		if topLevel && eventType == "issue.moved" {
			uidKeys = append(uidKeys, "issue_uid")
		}
	case "to_short_id":
		uidKeys = []string{"to_uid", "to_issue_uid", "link_to_uid"}
		if topLevel && eventType == "issue.moved" {
			uidKeys = append(uidKeys, "issue_uid")
		}
	case "parent_short_id":
		uidKeys = []string{"parent_uid"}
	case "issue_short_id":
		uidKeys = []string{"issue_uid"}
	case "related_issue_short_id":
		uidKeys = []string{"related_issue_uid"}
	default:
		return false
	}
	other := false
	for _, uidKey := range uidKeys {
		uid, ok := obj[uidKey].(string)
		if !ok || uid == "" {
			continue
		}
		if strings.EqualFold(uid, excludedUID) {
			return false
		}
		other = true
	}
	return other
}

func matchesIssueShortIDRef(ref, shortID string) bool {
	if _, after, ok := strings.Cut(ref, "#"); ok {
		ref = after
	}
	return strings.EqualFold(ref, shortID)
}

// relayOwnerRecords collects the complete ordinary owner replay, including
// attribution and relay state which are exported separately from project data.
func relayOwnerRecords(t *testing.T, store db.Storage, filter db.ExportFilter) []db.ImportRecord {
	t.Helper()
	ctx := t.Context()
	records, err := CollectImportRecords(ctx, store, filter)
	require.NoError(t, err)
	for record, err := range store.ExportAttribution(ctx, filter) {
		require.NoError(t, err)
		records = append(records, record)
	}
	for record, err := range store.ExportRelayState(ctx) {
		require.NoError(t, err)
		records = append(records, record)
	}
	return records
}

func replaceRelayOwnerMeta(t *testing.T, records []db.ImportRecord, key, value string) []db.ImportRecord {
	t.Helper()
	result := append([]db.ImportRecord(nil), records...)
	found := false
	for i, record := range result {
		if meta, ok := record.(*db.MetaKV); ok && meta.Key == key {
			require.False(t, found)
			result[i] = &db.MetaKV{Key: key, Value: value}
			found = true
		}
	}
	require.True(t, found)
	return result
}
