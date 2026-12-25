package relaytest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayIngestValidatesCronReplay exercises cron history arriving over a
// relay push. Legacy ingest refuses a cron definition whose version names an
// unrelated event; a relay push of the same document must be refused with the
// same error class and leave no definition behind, while a well-formed
// definition from the same sender is still accepted. Legacy admission also
// rejects identity changes against pending run observations.
func RunRelayIngestValidatesCronReplay(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "company-member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	root := "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000005", UpstreamInstanceUID: root, AuthorityUID: root, HubPath: []string{root, store.InstanceUID()}, LocalActor: "personal-member", ServeDownstream: true, ResetEpoch: 1})
	require.NoError(t, err)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{Actor: "personal-member", AdminActor: "admin", PlaintextToken: "cron-replay-parent-test-token"})
	require.NoError(t, err)
	downstream := "00000000000000000000000006"
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	child, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: downstream, ProtocolVersion: db.RelayProtocolVersion, Token: "cron-replay-relay-test-token"})
	require.NoError(t, err)
	binding := child.Enrollment.RelayBindingUID
	seal := func(event db.RemoteEvent, sequence int64) db.RelayEnvelope {
		body, err := feddb.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: binding, ProjectUID: project.UID, AuthorityUID: root, SenderInstanceUID: downstream, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: sequence, Stream: db.RelayStreamEvent, Path: []string{downstream}, SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body})
		require.NoError(t, err)
		return envelope
	}
	definition, err := json.Marshal(cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review open work"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	cronEventWithDefinition := func(target db.Project, kind, jobUID string, versionEventUID string, definition []byte) db.RemoteEvent {
		document := db.CronDefinitionEvent{UID: jobUID, ProjectUID: target.UID, Name: "Nightly review", Definition: definition, Author: "source-assistant", CreatedAt: now, UpdatedAt: now}
		if versionEventUID != "" {
			document.DefinitionEventUID = versionEventUID
			document.DefinitionHLC = &db.CronDefinitionHLC{Version: 1, PhysicalMS: 300, Counter: 0, OriginInstanceUID: downstream}
		}
		payload, err := json.Marshal(document)
		require.NoError(t, err)
		return dbtest.NewRemoteEvent(t, target, nil, kind, "source-assistant", downstream, 310, jsontext.Value(payload))
	}

	cronEvent := func(target db.Project, kind, jobUID string, versionEventUID string) db.RemoteEvent {
		return cronEventWithDefinition(target, kind, jobUID, versionEventUID, definition)
	}

	issueUID, err := uid.New()
	require.NoError(t, err)
	issue := dbtest.NewRemoteEvent(t, project, &issueUID, "issue.created", "source-assistant", downstream, 300, dbtest.IssueDocument(t, issueUID, jsontext.Value(`{"uid":"`+issueUID+`","title":"Relayed task","author":"source-assistant","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)))
	accepted, err := store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{seal(issue, 1)}})
	require.NoError(t, err)
	require.Equal(t, int64(1), accepted.Through)

	// Legacy ingest is the reference: a snapshot whose definition version names
	// an unrelated event in the project is refused as a validation failure.
	legacy, err := store.CreateProject(ctx, "legacy-project")
	require.NoError(t, err)
	_, legacyIssueEvent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: legacy.ID, Title: "Unrelated", Author: "personal-member"})
	require.NoError(t, err)
	forgedJobUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, legacy.ID, cronEvent(legacy, "cron.job.snapshot", forgedJobUID, legacyIssueEvent.UID))
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)

	forged := cronEvent(project, "cron.job.snapshot", forgedJobUID, issue.EventUID)
	_, err = store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{seal(forged, 2)}})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "relay accept applies the same cron replay validation as legacy ingest")
	_, err = store.CronJob(ctx, project.ID, forgedJobUID)
	require.ErrorIs(t, err, db.ErrNotFound, "a refused push materializes nothing")
	stored, err := store.EventsByUIDs(ctx, project.ID, []string{forged.EventUID})
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Empty(t, stored)

	jobUID, err := uid.New()
	require.NoError(t, err)
	created := cronEvent(project, "cron.job.created", jobUID, "")
	accepted, err = store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{seal(created, 2)}})
	require.NoError(t, err, "a refused push does not advance the accepted prefix")
	require.Equal(t, int64(2), accepted.Through)
	job, err := store.CronJob(ctx, project.ID, jobUID)
	require.NoError(t, err)
	require.Equal(t, "Nightly review", job.Name)
	require.Equal(t, created.EventUID, job.DefinitionEventUID)

	// An older peer may have used options.inputs for a different shape.
	legacyDefinition, err := json.Marshal(cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip", Options: jsontext.Value(`{"inputs":42}`)})
	require.NoError(t, err)
	legacyUID, err := uid.New()
	require.NoError(t, err)
	legacyReplica, err := store.CreateProject(ctx, "legacy-replica")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: legacyReplica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: legacyReplica.ID, HubProjectUID: legacyReplica.UID, Enabled: true})
	require.NoError(t, err)
	legacyInput := cronEventWithDefinition(legacyReplica, "cron.job.created", legacyUID, "", legacyDefinition)
	inserted, err := store.InsertRemoteEvent(ctx, legacyReplica.ID, legacyInput)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, store.MaterializeFederatedProject(ctx, legacyReplica.ID))
	legacyStored, err := store.CronJob(ctx, legacyReplica.ID, legacyUID)
	require.NoError(t, err)
	require.JSONEq(t, `{"inputs":42}`, string(legacyStored.Definition.Options))

	relayUID, err := uid.New()
	require.NoError(t, err)
	relayInput := cronEventWithDefinition(project, "cron.job.created", relayUID, "", legacyDefinition)
	_, err = store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{seal(relayInput, 3)}})
	require.NoError(t, err)
	relayed, err := store.CronJob(ctx, project.ID, relayUID)
	require.NoError(t, err)
	require.JSONEq(t, `{"inputs":42}`, string(relayed.Definition.Options))

	// Admission must compare pending run history before a projection exists.
	jobUID, err = uid.New()
	require.NoError(t, err)
	legacyJob := cronEvent(legacy, "cron.job.created", jobUID, "")
	_, err = store.InsertRemoteEvent(ctx, legacy.ID, legacyJob)
	require.NoError(t, err)
	runUID, err := uid.New()
	require.NoError(t, err)
	run := db.CronRun{UID: runUID, JobUID: &jobUID, DefinitionEventUID: &legacyJob.EventUID, Actor: "source-assistant", Status: "running", Summary: cron.Summary{Version: 1}, Revision: 1, CreatedAt: now, UpdatedAt: now}
	body, err := json.Marshal(db.NewCronRunObservation(run, legacy.UID))
	require.NoError(t, err)
	observation := dbtest.NewRemoteEvent(t, legacy, nil, "cron.run.observed", "source-assistant", downstream, 320, body)
	_, err = store.InsertRemoteEvent(ctx, legacy.ID, observation)
	require.NoError(t, err)
	_, err = store.CronRun(ctx, legacy.ID, runUID)
	require.ErrorIs(t, err, db.ErrNotFound)
	run.Actor = "other-assistant"
	body, err = json.Marshal(db.NewCronRunObservation(run, legacy.UID))
	require.NoError(t, err)
	changed := dbtest.NewRemoteEvent(t, legacy, nil, "cron.run.observed", "source-assistant", downstream, 321, body)
	_, err = store.InsertRemoteEvent(ctx, legacy.ID, changed)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	_, err = store.EventsByUIDs(ctx, legacy.ID, []string{changed.EventUID})
	require.ErrorIs(t, err, db.ErrNotFound)
	// Ordinary relay observations use the original observation clock, without
	// a relay-specific marker or evidence guard. Both peers can write revision 2.
	runUID, err = uid.New()
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "claude", SessionID: "00000000-0000-4000-8000-000000000001"}}
	run = db.CronRun{UID: runUID, JobUID: &job.UID, DefinitionEventUID: &created.EventUID, Actor: "source-assistant", Status: "running", Summary: cron.Summary{Version: 1}, Revision: 1, CreatedAt: now, UpdatedAt: now}
	sequence := int64(4)
	deliver := func(event db.RemoteEvent) db.RelayEnvelope {
		envelope := seal(event, sequence)
		result, err := store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
		require.NoError(t, err)
		require.Equal(t, sequence, result.Through)
		sequence++
		return envelope
	}
	observe := func(clock int64) db.RemoteEvent {
		payload, err := json.Marshal(db.NewCronRunObservation(run, project.UID))
		require.NoError(t, err)
		return dbtest.NewRemoteEvent(t, project, nil, "cron.run.observed", "source-assistant", downstream, clock, payload)
	}
	assertSummary := func(want cron.Summary) {
		got, err := store.CronRun(ctx, project.ID, runUID)
		require.NoError(t, err)
		require.Equal(t, want, got.Summary)
	}
	base := observe(400)
	deliver(base)
	run.Revision = 2
	run.Summary = cron.Summary{Version: 1, Sessions: &sessions}
	deliver(observe(500))
	sessionSummary := run.Summary
	run.Summary = cron.Summary{Version: 1, Message: "older update"}
	older := observe(450)
	oldEnvelope := deliver(older)
	assertSummary(sessionSummary)
	_, err = store.AcceptRelayDeliveries(ctx, binding, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{oldEnvelope}})
	require.NoError(t, err, "retry of an accepted older observation is idempotent")
	assertSummary(sessionSummary)

	// A snapshot's envelope clock must not replace its original older clock.
	snapshot := db.NewCronRunObservation(run, project.UID)
	snapshot.ObservationEventUID = older.EventUID
	snapshot.ObservationHLC = &db.CronDefinitionHLC{Version: 1, PhysicalMS: 450, OriginInstanceUID: downstream}
	payload, err := json.Marshal(snapshot)
	require.NoError(t, err)
	deliver(dbtest.NewRemoteEvent(t, project, nil, "cron.run.snapshot", "source-assistant", downstream, 700, payload))
	assertSummary(sessionSummary)

	run.Summary = cron.Summary{Version: 1, Message: "later update"}
	deliver(observe(550))
	assertSummary(run.Summary)

	// A capable peer that observed the session-bearing revision can clear it
	// with an ordinary session-free observation from that base.
	run.Revision = 3
	run.Summary = sessionSummary
	deliver(observe(600))
	assertSummary(sessionSummary)
	run.Revision = 4
	run.Summary = cron.Summary{Version: 1, Message: "deliberate clear"}
	deliver(observe(650))
	assertSummary(run.Summary)

}
