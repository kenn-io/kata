package dbtest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayResetCarriesCronDefinitions exercises a root checkpoint for a project
// that owns cron definitions and run history. The root must be able to sign the
// checkpoint, and a fresh downstream that installs it must end up with the same
// job, workflow and run that the root holds.
func RunRelayResetCarriesCronDefinitions(t *testing.T, root db.Storage, openDownstream func(*testing.T) db.Storage) {
	resetter, ok := root.(db.RelayResetStore)
	require.True(t, ok, "native root checkpoint generation is required")
	ctx := t.Context()
	project, err := root.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = root.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, root.PinRootAuthority(ctx, pin))
	signer := db.RootAttributionSigner{AuthorityUID: root.InstanceUID(), PrivateKey: private}
	jobDefinition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review open work"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := root.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Nightly review", Definition: jobDefinition, Actor: "worker"})
	require.NoError(t, err)

	// Restore history from before these keys were reserved, then repair both
	// scopes through the guarded API. The immutable old event must survive reset.
	legacyPayload := jsontext.Value(`{"diff":{"cron.pause":{"from":null,"to":false},"cron.request.legacy":{"from":null,"to":{"note":"legacy"}},"cron.passover":{"from":null,"to":false},"cron.passover.` + job.UID + `":{"from":null,"to":false}}}`)
	legacy := newRemoteEvent(t, project, nil, "project.metadata_updated", "worker", root.InstanceUID(), time.Now().Add(-time.Second).UnixMilli(), legacyPayload)
	inserted, err := root.InsertRemoteEvent(ctx, project.ID, legacy)
	require.NoError(t, err)
	require.True(t, inserted)
	seedPassover(t, root, project.ID, map[string]jsontext.Value{"cron.pause": jsontext.Value(`false`), "cron.request.legacy": jsontext.Value(`{"note":"legacy"}`), "cron.passover": jsontext.Value(`false`), "cron.passover." + job.UID: jsontext.Value(`false`)})
	revision, err := root.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	_, err = root.SetCronProjectPause(db.WithRootAttribution(ctx, signer, "worker"), db.SetCronProjectPauseIn{ProjectID: project.ID, Actor: "worker", ExpectedRevision: &revision.Revision, DiscardMissed: true})
	require.NoError(t, err)
	cleanup, cleanupErr := root.SweepCronRequests(db.WithRootAttribution(ctx, signer, "worker"), project.ID, time.Now().UTC())
	require.Error(t, cleanupErr, "legacy request is reported once")
	require.NotNil(t, cleanup, "legacy request deletion must be retained for signed reset")
	resumed, err := root.ResumeCronJob(db.WithRootAttribution(ctx, signer, "worker"), db.ResumeCronJobIn{ProjectID: project.ID, UID: job.UID, Actor: "worker", DiscardMissed: true, ExpectedEventUID: job.DefinitionEventUID})
	require.NoError(t, err)
	job = resumed.Job
	jobDefinition = job.Definition
	policy, err := root.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	retainedPassover := db.CronPassoverFromMetadata(policy.Metadata, job.UID)
	require.NotNil(t, retainedPassover)
	workflowDefinition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}
	workflow, _, err := root.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Release checks", Definition: workflowDefinition, Actor: "worker"})
	require.NoError(t, err)
	runUID, err := uid.New()
	require.NoError(t, err)
	occurrence := "manual:2026-10-06"
	sessions := []cron.Session{{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001"}}
	observed, err := root.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, OccurrenceKey: &occurrence, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1, Sessions: &sessions}})
	require.NoError(t, err)
	requestID, err := uid.New()
	require.NoError(t, err)
	request, err := root.RequestCron(ctx, db.RequestCronIn{ProjectID: project.ID, UID: requestID, Kind: "cancel", TargetUID: runUID, Actor: "worker", Now: time.Now().UTC()})
	require.NoError(t, err)
	require.NotNil(t, request.Event)
	rootProject, err := root.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	var rootMetadata map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(rootProject.Metadata), &rootMetadata))
	if rootMetadata == nil {
		t.Fatal("expected retained root metadata object")
	}
	rootMetadata["cron.pause"] = jsontext.Value("null")
	seedPassover(t, root, project.ID, rootMetadata)
	rootProject, err = root.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.Nil(t, db.CronProjectPauseFromMetadata(rootProject.Metadata))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := root.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "cron-reset-parent-test-token", Actor: "company-member", AdminActor: "admin"})
	require.NoError(t, err)

	downstream := openDownstream(t)
	grant, err := root.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: downstream.InstanceUID(), ProtocolVersion: db.RelayProtocolVersion, Token: "cron-reset-child-test-token"})
	require.NoError(t, err)
	bindingUID := grant.Enrollment.RelayBindingUID
	relayState := func() []db.ImportRecord {
		var records []db.ImportRecord
		for record, err := range root.ExportRelayState(ctx) {
			require.NoError(t, err)
			records = append(records, record)
		}
		return records
	}
	older := db.WithRelayPeerEventFeatures(ctx, db.CronEventFeature)
	capable := db.WithRelayPeerEventFeatures(ctx, db.SupportedEventFeatures)
	before := relayState()
	_, err = resetter.CreateRelayReset(older, bindingUID, signer)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Equal(t, before, relayState(), "refusal must not advance the relay epoch")
	checkpoint, err := resetter.CreateRelayReset(capable, bindingUID, signer)
	require.NoError(t, err, "a project with cron definitions must still produce a signed checkpoint")
	_, err = resetter.CreateRelayReset(older, bindingUID, signer)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	retry, err := resetter.CreateRelayReset(capable, bindingUID, signer)
	require.NoError(t, err)
	require.Equal(t, checkpoint, retry, "supported retry discloses the identical retained checkpoint")
	require.NoError(t, db.VerifyRootResetManifest(pin, checkpoint.Manifest, checkpoint.Snapshot))
	decoded, _, err := db.DecodeRootResetPayload(pin, checkpoint.Snapshot)
	require.NoError(t, err)

	foundLegacy := false
	for _, event := range decoded {
		if event.EventUID == legacy.EventUID {
			foundLegacy = true
			require.Equal(t, legacy.Payload, event.Payload)
			require.Equal(t, legacy.ContentHash, event.ContentHash)
		}
	}
	require.True(t, foundLegacy, "recovery retains immutable superseded legacy history")
	kinds := map[string]int{}
	for _, event := range decoded {
		kinds[event.Type]++
	}
	require.Equal(t, 1, kinds["cron.job.snapshot"])
	require.Equal(t, 1, kinds["cron.workflow.snapshot"])
	require.Equal(t, 1, kinds["cron.run.snapshot"])

	installer, ok := downstream.(db.RelayResetStore)
	require.True(t, ok, "native atomic signed reset installation is required")
	replica, err := downstream.CreateProjectWithUID(ctx, "spoke-project", project.UID)
	require.NoError(t, err)
	localWinner, localEvent, err := downstream.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: replica.ID, Name: "Local winner", Actor: "worker", Definition: workflowDefinition})
	require.NoError(t, err)
	require.NoError(t, downstream.PinRootAuthority(ctx, pin))
	// The existing local workflow was already pushed before relay enrollment.
	_, err = downstream.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "company-member", Enabled: true, PushEnabled: true, PushCursorEventID: localEvent.ID})
	require.NoError(t, err)
	_, err = downstream.SetRelayBindingConfig(ctx, replica.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, AuthorityUID: root.InstanceUID(), UpstreamInstanceUID: root.InstanceUID(), HubPath: []string{root.InstanceUID(), downstream.InstanceUID()}, LocalActor: "company-member", ServeDownstream: true, ResetEpoch: 1})
	require.NoError(t, err)
	// A correctly signed checkpoint still has to satisfy the request-value
	// contract before any project state is replaced.
	beforeInvalid, err := downstream.ProjectByID(ctx, replica.ID)
	require.NoError(t, err)
	for _, key := range []string{"cron.pause", "cron.request." + requestID} {
		for _, entitySection := range []bool{false, true} {
			badSnapshot := checkpoint.Snapshot
			bodies := badSnapshot.Events
			if entitySection {
				bodies = badSnapshot.Entities
			}
			var sources [][]byte
			require.NoError(t, json.Unmarshal(bodies, &sources))
			raw, e := json.Marshal(map[string]any{"project_uid": project.UID, "diff": map[string]any{key: map[string]any{"from": nil, "to": false}}})
			require.NoError(t, e)
			event := newRemoteEvent(t, project, nil, "project.metadata_updated", "operator", root.InstanceUID(), time.Now().UnixMilli(), raw)
			body, e := db.EncodeRelaySourceEvent(event)
			require.NoError(t, e)
			bodies, e = json.Marshal(append(sources, body))
			require.NoError(t, e)
			if entitySection {
				badSnapshot.Entities = bodies
			} else {
				badSnapshot.Events = bodies
			}
			manifest, e := db.SignRootResetManifest(checkpoint.Manifest, badSnapshot, private)
			require.NoError(t, e)
			translation := checkpoint.Translation
			translation.SnapshotDigest = manifest.SnapshotDigest
			require.NoError(t, db.VerifyRootResetManifest(pin, manifest, badSnapshot))
			require.ErrorIs(t, installer.InstallRelayReset(ctx, bindingUID, manifest, badSnapshot, translation), db.ErrFederationIngestValidation, key)
			after, e := downstream.ProjectByID(ctx, replica.ID)
			require.NoError(t, e)
			require.Equal(t, beforeInvalid, after, "invalid controls cannot partially replace replica")
			_, e = downstream.CronJob(ctx, replica.ID, job.UID)
			require.ErrorIs(t, e, db.ErrNotFound)
		}
	}
	// A correctly signed malformed cutoff must fail atomically in either
	// retained source history or synthesized entity state.
	for _, entitySection := range []bool{false, true} {
		broken := checkpoint.Snapshot
		bodies := broken.Events
		if entitySection {
			bodies = broken.Entities
		}
		var sources [][]byte
		require.NoError(t, json.Unmarshal(bodies, &sources))
		changed := false
		for i, body := range sources {
			event, err := db.DecodeRelaySourceEvent(body)
			require.NoError(t, err)
			if event.Type != "project.metadata_updated" {
				continue
			}
			var payload map[string]jsontext.Value
			require.NoError(t, json.Unmarshal(event.Payload, &payload))
			if payload == nil {
				t.Fatal("expected project metadata event payload object")
			}
			diff := make(map[string]map[string]jsontext.Value)
			require.NoError(t, json.Unmarshal(payload["diff"], &diff))
			key := "cron.passover." + job.UID
			if _, ok := diff[key]; !ok {
				continue
			}
			diff[key]["to"] = jsontext.Value(`false`)
			payload["diff"], err = json.Marshal(diff)
			require.NoError(t, err)
			event.Payload, err = json.Marshal(payload)
			require.NoError(t, err)
			resignNativeEvent(t, &event)
			sources[i], err = db.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			changed = true
		}
		require.True(t, changed, "checkpoint must contain passover in both sections")
		raw, err := json.Marshal(sources)
		require.NoError(t, err)
		if entitySection {
			broken.Entities = raw
		} else {
			broken.Events = raw
		}
		manifest, err := db.SignRootResetManifest(checkpoint.Manifest, broken, private)
		require.NoError(t, err)
		require.NoError(t, db.VerifyRootResetManifest(pin, manifest, broken))
		translation := checkpoint.Translation
		translation.SnapshotDigest = manifest.SnapshotDigest
		require.ErrorContains(t, installer.InstallRelayReset(ctx, bindingUID, manifest, broken, translation), "invalid cron passover")
		_, err = downstream.CronJob(ctx, replica.ID, job.UID)
		require.ErrorIs(t, err, db.ErrNotFound)
	}

	for _, section := range []string{"source", "entity"} {
		for _, tc := range []struct {
			definition string
			held       bool
		}{
			{`{"version":2,"steps":[{"key":"literal","kind":"command","command":"true"}]}`, false},
			{`{"version":1,"steps":[{"key":"literal","kind":"future-step"}]}`, false},
			{`{"version":1,"steps":null}`, true},
		} {
			definition := tc.definition
			bad := checkpointWithWorkflowDefinition(t, checkpoint, project, pin, private, section, definition)
			_, _, err := db.DecodeRootResetPayload(pin, bad.Snapshot)
			require.NoError(t, err, "owner backup integrity decoding preserves held content")
			err = installer.InstallRelayReset(ctx, bindingUID, bad.Manifest, bad.Snapshot, bad.Translation)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures, "unsupported signed workflow must not be installed")
			if tc.held {
				assert.ErrorIs(t, err, db.ErrHeldWorkflowEvidence, "held signed workflow must retain its recovery classification")
			} else {
				assert.NotErrorIs(t, err, db.ErrHeldWorkflowEvidence, "unsupported signed workflow must retain generic classification")
			}
			binding, err := downstream.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), binding.RelayConfig.ResetEpoch)
			require.Equal(t, localEvent.ID, binding.PushCursorEventID)
			_, err = downstream.CronWorkflow(ctx, replica.ID, localWinner.UID)
			require.NoError(t, err)
		}
	}

	// A compatible checkpoint must not erase older held or future workflow evidence.
	q := downstream.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	for _, definition := range []string{`{"version":1,"steps":[{"kind":"argv","argv":["true"]}]}`} {
		event := argvCompatRemoteWorkflow(t, replica, downstream.InstanceUID(), definition)
		payload := make(map[string]jsontext.Value)
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		payload["uid"], err = json.Marshal(localWinner.UID)
		require.NoError(t, err)
		payload["deleted_at"] = payload["updated_at"]
		event.Payload, err = json.Marshal(payload)
		require.NoError(t, err)
		event = newRemoteEvent(t, replica, nil, "cron.workflow.deleted", "worker", downstream.InstanceUID(), event.HLCPhysicalMS, event.Payload)
		_, err = q.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, event.EventUID, downstream.InstanceUID(), replica.ID, replica.Name, "cron.workflow.deleted", "worker", string(event.Payload), event.HLCPhysicalMS, event.HLCCounter, event.ContentHash, event.CreatedAt.UTC().Format(db.EventTimestampFormat))
		require.NoError(t, err)
		err = installer.InstallRelayReset(ctx, bindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		binding, err := downstream.FederationBindingByProject(ctx, replica.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), binding.RelayConfig.ResetEpoch)
		require.Equal(t, localEvent.ID, binding.PushCursorEventID)
		_, err = downstream.CronWorkflow(ctx, replica.ID, localWinner.UID)
		require.NoError(t, err)
		events, err := downstream.EventsByUIDs(ctx, replica.ID, []string{event.EventUID})
		require.NoError(t, err)
		require.Len(t, events, 1)
		_, err = q.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, event.EventUID)
		require.NoError(t, err)
	}
	require.NoError(t, installer.InstallRelayReset(ctx, bindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))

	installedProject, err := downstream.ProjectByID(ctx, replica.ID)
	require.NoError(t, err)
	require.Nil(t, db.CronProjectPauseFromMetadata(installedProject.Metadata))
	require.Equal(t, retainedPassover, db.CronPassoverFromMetadata(installedProject.Metadata, job.UID))
	installedJob, err := downstream.CronJob(ctx, replica.ID, job.UID)
	require.NoError(t, err)
	require.Equal(t, "Nightly review", installedJob.Name)
	require.Equal(t, job.DefinitionEventUID, installedJob.DefinitionEventUID)
	require.Equal(t, jobDefinition, installedJob.Definition)
	installedWorkflow, err := downstream.CronWorkflow(ctx, replica.ID, workflow.UID)
	require.NoError(t, err)
	require.Equal(t, "Release checks", installedWorkflow.Name)
	require.Equal(t, workflow.DefinitionEventUID, installedWorkflow.DefinitionEventUID)
	installedRun, err := downstream.CronRun(ctx, replica.ID, runUID)
	require.NoError(t, err)
	require.Equal(t, observed.Run.Status, installedRun.Status)
	require.Equal(t, observed.Run.Summary, installedRun.Summary)
	require.Equal(t, &job.UID, installedRun.JobUID)
	require.Equal(t, &occurrence, installedRun.OccurrenceKey)
	runs, err := downstream.ListCronRuns(ctx, db.CronRunList{ProjectID: replica.ID})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	installedProject, err = downstream.ProjectByID(ctx, replica.ID)
	require.NoError(t, err)
	var installedMetadata map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(installedProject.Metadata), &installedMetadata))
	require.JSONEq(t, string(rootMetadata["cron.request."+requestID]), string(installedMetadata["cron.request."+requestID]), "signed reset preserves the exact retained request")
	require.NoError(t, installer.InstallRelayReset(ctx, bindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation), "lost commit response retries the exact retained checkpoint")

	// An authentic retained checkpoint can come from an owner restore even when
	// this version cannot use its workflow evidence for a new downstream hop.
	childParent, _, err := downstream.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "cron-reset-forward-parent-test-token", Actor: "worker", AdminActor: "admin"}) // #nosec G101 -- synthetic fixture token.
	require.NoError(t, err)
	child, err := downstream.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: replica.ID, ParentTokenID: childParent.ID, SpokeInstanceUID: "00000000000000000000000008", ProtocolVersion: db.RelayProtocolVersion, Token: "cron-reset-forward-child-test-token"}) // #nosec G101 -- synthetic fixture token.
	require.NoError(t, err)
	drainRelayGrant(t, downstream, child.Enrollment.RelayBindingUID, child.Enrollment.RelayResetEpoch)
	installedKey := db.RelayResetMetadataPrefix + project.UID
	reader := downstream.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	var installedRaw string
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, installedKey).Scan(&installedRaw))
	var installed db.RelayResetCheckpoint
	require.NoError(t, json.Unmarshal([]byte(installedRaw), &installed))
	bad := checkpointWithWorkflowDefinition(t, installed, project, pin, private, "source", `null`)
	raw, err := json.Marshal(bad)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, string(raw), installedKey)
	require.NoError(t, err)
	_, _, err = db.DecodeRootResetPayload(pin, bad.Snapshot)
	require.NoError(t, err)
	_, err = installer.CreateRelayReset(ctx, child.Enrollment.RelayBindingUID, db.RootAttributionSigner{})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	assert.ErrorIs(t, err, db.ErrHeldWorkflowEvidence)
	var retained string
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, installedKey).Scan(&retained))
	require.Equal(t, string(raw), retained)
	var childCaches int
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE key=$1`, installedKey+"."+child.Enrollment.RelayBindingUID).Scan(&childCaches))
	require.Zero(t, childCaches, "refusal must not prepare a downstream checkpoint")

	// Restore an authentic installed checkpoint through the ordinary owner path.
	bad = checkpointWithWorkflowDefinition(t, installed, project, pin, private, "source", `{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`, true)
	require.NoError(t, db.VerifyRootResetManifest(pin, bad.Manifest, bad.Snapshot))
	require.NoError(t, db.ValidateRelayResetTranslation(bad.Translation.Authority, bad.Manifest, bad.Translation))
	_, _, err = db.DecodeRootResetPayload(pin, bad.Snapshot)
	require.NoError(t, err)
	raw, err = json.Marshal(bad)
	require.NoError(t, err)
	filter := db.ExportFilter{IncludeDeleted: true}
	records := replaceRelayOwnerMeta(t, relayOwnerRecords(t, downstream, filter), installedKey, string(raw))
	require.NoError(t, db.ValidateImportReplay(records, db.ImportOptions{}))
	require.NoError(t, downstream.ImportReplay(ctx, records, db.ImportOptions{}))
	live, err := downstream.CronWorkflow(ctx, replica.ID, workflow.UID)
	require.NoError(t, err)
	require.Equal(t, workflowDefinition, live.Definition)
	beforeOwner := relayOwnerRecords(t, downstream, filter)
	maximum, err := downstream.MaxEventID(ctx)
	require.NoError(t, err)
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, installedKey).Scan(&retained))
	require.Equal(t, string(raw), retained)
	_, err = installer.CreateRelayReset(ctx, child.Enrollment.RelayBindingUID, db.RootAttributionSigner{})
	assert.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	assert.NotErrorIs(t, err, db.ErrHeldWorkflowEvidence)
	afterMaximum, err := downstream.MaxEventID(ctx)
	require.NoError(t, err)
	assert.Equal(t, maximum, afterMaximum)
	assert.Equal(t, beforeOwner, relayOwnerRecords(t, downstream, filter), "forward refusal preserves the installed checkpoint and child state")
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE key=$1`, installedKey+"."+child.Enrollment.RelayBindingUID).Scan(&childCaches))
	assert.Zero(t, childCaches, "refusal must not prepare a downstream checkpoint")
}

// checkpointWithWorkflowDefinition signs a historical record without changing
// the existing records or their creation receipts.
func checkpointWithWorkflowDefinition(t *testing.T, checkpoint db.RelayResetCheckpoint, project db.Project, pin db.RootKeyPin, private ed25519.PrivateKey, section, definition string, unknownMember ...bool) db.RelayResetCheckpoint {
	t.Helper()
	var bodies [][]byte
	selected := &checkpoint.Snapshot.Events
	if section == "entity" {
		selected = &checkpoint.Snapshot.Entities
	}
	require.NoError(t, json.Unmarshal(*selected, &bodies))
	var original db.RemoteEvent
	for _, body := range bodies {
		event, err := db.DecodeRelaySourceEvent(body)
		require.NoError(t, err)
		if strings.HasPrefix(event.Type, "cron.workflow.") {
			original = event
			break
		}
	}
	require.NotEmpty(t, original.Type)
	payload := make(map[string]jsontext.Value)
	require.NoError(t, json.Unmarshal(original.Payload, &payload))
	if definition == "" {
		delete(payload, "definition")
	} else {
		payload["definition"] = jsontext.Value(definition)
	}
	if len(unknownMember) > 0 && unknownMember[0] {
		payload["future_event_field"] = jsontext.Value(`true`)
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	event := newRemoteEvent(t, project, nil, original.Type, original.Actor, pin.AuthorityUID, original.HLCPhysicalMS, jsontext.Value(raw))
	body, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	bodies = append(bodies, body)
	*selected, err = json.Marshal(bodies)
	require.NoError(t, err)
	checkpoint.Manifest, err = db.SignRootResetManifest(checkpoint.Manifest, checkpoint.Snapshot, private)
	require.NoError(t, err)
	checkpoint.Translation.SnapshotDigest = checkpoint.Manifest.SnapshotDigest
	return checkpoint
}
