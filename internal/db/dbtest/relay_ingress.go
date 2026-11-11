package dbtest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayIngressAtomicity exercises relay ingress atomicity on the supplied native store.
// R3/R4/R5: narrowed transport admission, immutable third-party source identity,
// root accountability, projections and onward delivery commit atomically.
func RunRelayIngressAtomicity(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "root-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{Actor: "company-member", AdminActor: "admin", PlaintextToken: "ingress-parent-test-token"})
	require.NoError(t, err)
	peer := "00000000000000000000000006"
	leaf := "00000000000000000000000007"
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "ingress-relay-test-token", ServeDownstream: true})
	require.NoError(t, err)
	sibling, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000009", ProtocolVersion: db.RelayProtocolVersion, Token: "ingress-sibling-test-token"})
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	commentUID, err := uid.New()
	require.NoError(t, err)
	created := newRemoteEvent(t, project, &issueUID, "issue.created", "source-assistant", leaf, 300, IssueDocument(t, issueUID, jsontext.Value(`{"uid":"`+issueUID+`","title":"Relayed source task","body":"source body","author":"source-assistant","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)))
	commented := newRemoteEvent(t, project, &issueUID, "issue.commented", "comment-assistant", leaf, 301, jsontext.Value(`{"comment_uid":"`+commentUID+`","author":"comment-assistant","teammate":"reviewer","body":"Original comment","created_at":"2026-05-23T12:01:00.000Z"}`))
	seal := func(event db.RemoteEvent, sequence int64) db.RelayEnvelope {
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: sequence, Stream: db.RelayStreamEvent, Path: []string{leaf, peer}, SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body})
		require.NoError(t, err)
		return envelope
	}
	batch := db.RelayBatch{Stream: db.RelayStreamEvent, After: 0, Envelopes: []db.RelayEnvelope{seal(created, 31), seal(commented, 40)}}
	signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
	writeCtx := db.WithRootAttribution(ctx, signer, "body-label-does-not-grant-authority")
	accepted, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, int64(40), accepted.Through)
	require.Equal(t, batch.Envelopes[1].Digest, accepted.Digest)
	require.Len(t, accepted.InsertedEventUIDs, 2)
	require.Len(t, accepted.InsertedEvents, 2)
	require.Equal(t, []string{created.EventUID, commented.EventUID}, []string{accepted.InsertedEvents[0].UID, accepted.InsertedEvents[1].UID})
	require.Equal(t, project.ID, accepted.InsertedEvents[0].ProjectID)
	require.Equal(t, "issue.created", accepted.InsertedEvents[0].Type)
	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "source-assistant", issue.Author)
	require.Equal(t, "company-member", issue.AccountableActor)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "comment-assistant", comments[0].Author)
	require.Equal(t, "reviewer", comments[0].Teammate)
	require.Equal(t, "company-member", comments[0].AccountableActor)
	proof, err := store.EntityAttribution(ctx, project.UID, "issue", issueUID)
	require.NoError(t, err)
	require.NoError(t, db.VerifyRootReceipt(pin, proof))
	require.Equal(t, "company-member", proof.AccountableActor)
	require.Equal(t, peer, proof.IngressInstanceUID)
	forwarded, err := store.PendingRelayDeliveries(ctx, sibling.Enrollment.RelayBindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, forwarded, 2)
	require.Equal(t, created.EventUID, forwarded[0].SourceUID)
	require.Equal(t, created.ContentHash, forwarded[0].SourceHash)
	require.Equal(t, []string{leaf, peer, store.InstanceUID()}, forwarded[0].Path)
	original, err := db.DecodeRelaySourceEvent(forwarded[0].Body)
	require.NoError(t, err)
	require.Equal(t, created, original)
	echoed, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Empty(t, echoed)
	proofs, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamReceipt, 10)
	require.NoError(t, err)
	require.Len(t, proofs, 2)
	require.Equal(t, []string{store.InstanceUID()}, proofs[0].Path)
	retry, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, accepted.Through, retry.Through)
	require.Equal(t, accepted.Digest, retry.Digest)
	require.Empty(t, retry.InsertedEventUIDs)
	require.Empty(t, retry.InsertedEvents, "replayed acceptance must not republish previously committed events")
	// Held workflow bytes must refuse before acceptance, even when the sender
	// claims the reserved feature. An ordinary headerless retry still succeeds.
	for _, definition := range []string{`null`, `{"steps":[{"kind":"argv"}]}`} {
		held := argvCompatRemoteWorkflow(t, project, leaf, definition)
		heldBatch := db.RelayBatch{Stream: db.RelayStreamEvent, After: 40, Envelopes: []db.RelayEnvelope{seal(held, 41)}}
		claimed := db.WithRelayPeerFeatures(writeCtx, grant.Enrollment.RelayBindingUID, db.CronWorkflowArgvEventFeature)
		_, err = store.AcceptRelayDeliveries(claimed, grant.Enrollment.RelayBindingUID, heldBatch)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		retry, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, batch)
		require.NoError(t, err)
		require.Equal(t, int64(40), retry.Through)
		require.Empty(t, retry.InsertedEvents)
	}
	duplicateSource := seal(created, 45)
	_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
		Stream: db.RelayStreamEvent, After: 40, Envelopes: []db.RelayEnvelope{duplicateSource},
	})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "a source UID cannot be offered at a second sequence in the same epoch")
	wrong := batch
	wrong.After = 100
	_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, wrong)
	require.Error(t, err, "cannot skip a receiver's accepted prefix")
	tampered := created
	tampered.Actor = "impostor"
	tampered.ContentHash = remoteEventHash(t, tampered)
	_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, After: 40, Envelopes: []db.RelayEnvelope{seal(tampered, 50)}})
	require.Error(t, err)
	_, wrongPrivate, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	failedUID, err := uid.New()
	require.NoError(t, err)
	failed := newRemoteEvent(t, project, &failedUID, "issue.created", "assistant", leaf, 302, IssueDocument(t, failedUID, jsontext.Value(`{"uid":"`+failedUID+`","title":"Must roll back","author":"assistant","metadata":{}}`)))
	failedBatch := db.RelayBatch{Stream: db.RelayStreamEvent, After: 40, Envelopes: []db.RelayEnvelope{seal(failed, 51)}}
	_, err = store.AcceptRelayDeliveries(db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: wrongPrivate}, "company-member"), grant.Enrollment.RelayBindingUID, failedBatch)
	require.Error(t, err)
	_, err = store.IssueByUID(ctx, failedUID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	successful, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, failedBatch)
	require.NoError(t, err)
	require.Equal(t, int64(51), successful.Through)
	require.Len(t, successful.InsertedEvents, 1)
	require.Equal(t, failed.EventUID, successful.InsertedEvents[0].UID)
	_, _, err = store.RevokeAPIToken(ctx, parent.ID, "admin")
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, batch)
	require.Error(t, err, "replay rechecks the current human credential")
	RunRelayIngressRejectsCrossProjectLinks(t, store)
}

// RunRelayIngressRejectsCrossProjectLinks ensures negotiated relay events
// cannot materialize relationships to issues in a different local project.
func RunRelayIngressRejectsCrossProjectLinks(t *testing.T, store db.Storage) {
	for _, eventType := range []string{"issue.created", "issue.linked"} {
		t.Run(eventType, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "relay-link-"+strings.TrimPrefix(eventType, "issue."))
			require.NoError(t, err)
			privateProject, err := store.CreateProject(ctx, "relay-link-private-"+strings.TrimPrefix(eventType, "issue."))
			require.NoError(t, err)
			for _, p := range []db.Project{project, privateProject} {
				_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: p.ID, Role: db.FederationRoleHub,
					HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true,
				})
				require.NoError(t, err)
			}
			peerUID, err := uid.New()
			require.NoError(t, err)
			if eventType == "issue.linked" {
				_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: privateProject.ID, UID: peerUID, Title: "private peer", Author: "private-member",
				})
				require.NoError(t, err)
			}

			parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
				Actor: "relay-member", AdminActor: "admin",
				PlaintextToken: "relay-cross-project-parent-" + strings.TrimPrefix(eventType, "issue.") + "-test-token", // #nosec G101 -- synthetic parent token used only by this test.
			})
			require.NoError(t, err)
			publicKey, privateKey, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
				ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
				KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
			}))
			peerInstanceUID, err := uid.New()
			require.NoError(t, err)
			leafInstanceUID, err := uid.New()
			require.NoError(t, err)
			grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
				ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peerInstanceUID,
				ProtocolVersion: db.RelayProtocolVersion,
				Token:           "relay-cross-project-enrollment-" + strings.TrimPrefix(eventType, "issue.") + "-test-token", // #nosec G101 -- synthetic relay token used only by this test.
				ServeDownstream: true,
			})
			require.NoError(t, err)

			var sourceUID string
			var payload jsontext.Value
			var relatedUID *string
			if eventType == "issue.created" {
				sourceUID, err = uid.New()
				require.NoError(t, err)
				payload = IssueDocument(t, sourceUID, jsontext.Value(`{"uid":"`+sourceUID+`","title":"relayed issue","body":"","author":"relay-member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"blocks","to_issue_uid":"`+peerUID+`","author":"relay-member"},{"type":"parent","to_issue_uid":"`+peerUID+`","author":"relay-member"},{"type":"related","to_issue_uid":"`+peerUID+`","author":"relay-member"}]}`))
			} else {
				source, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: "relayed issue", Author: "relay-member",
				})
				require.NoError(t, createErr)
				sourceUID = source.UID
				relatedUID = &peerUID
				payload = jsontext.Value(`{"issue_uid":"` + source.UID + `","from_uid":"` + source.UID + `","to_uid":"` + peerUID + `","type":"blocks"}`)
			}
			event := newRemoteEvent(t, project, &sourceUID, eventType, "relay-member", leafInstanceUID, 500, payload)
			event.RelatedIssueUID = relatedUID
			event.ContentHash = remoteEventHash(t, event)
			body, err := db.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{
				Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
				ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
				SenderInstanceUID: peerInstanceUID, ReceiverInstanceUID: store.InstanceUID(),
				Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 1, Stream: db.RelayStreamEvent,
				Path: []string{leafInstanceUID, peerInstanceUID}, SourceUID: event.EventUID,
				SourceHash: event.ContentHash, Body: body,
			})
			require.NoError(t, err)
			writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{
				AuthorityUID: store.InstanceUID(), PrivateKey: privateKey,
			}, "relay-member")
			_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID,
				db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			if eventType == "issue.created" {
				require.NoError(t, err, "unresolved same-project peers remain deferred at relay ingress")
				_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: privateProject.ID, UID: peerUID, Title: "private peer", Author: "private-member",
				})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
			} else {
				assert.ErrorIs(t, err, db.ErrFederationIngestValidation,
					"a resolved relay link endpoint in another project must be rejected")
			}
			issue, lookupErr := store.IssueByUID(ctx, sourceUID, db.IncludeDeletedYes)
			if lookupErr == nil {
				links, linksErr := store.LinksByIssue(ctx, issue.ID)
				require.NoError(t, linksErr)
				assert.Empty(t, links, "relay links must stay within the enrolled project")
			} else {
				assert.ErrorIs(t, lookupErr, db.ErrNotFound)
			}
		})
	}
}

// RunRelayIngressClaimLifecycle checks that root acceptance applies the same
// claim release and violation audit as direct federation ingest.
func RunRelayIngressClaimLifecycle(t *testing.T, store db.Storage) {
	t.Run("duplicate close replay preserves a later lease", func(t *testing.T) {
		runRelayIngressDuplicateClosePreservesLease(t, store)
	})
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "shared-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "root-member", AdminActor: "admin", PlaintextToken: "relay-claim-parent-test-token",
	})
	require.NoError(t, err)
	peerUID, err := uid.New()
	require.NoError(t, err)
	leafUID, err := uid.New()
	require.NoError(t, err)
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peerUID,
		ProtocolVersion: db.RelayProtocolVersion, Token: "relay-claim-ingress-test-token", // #nosec G101 -- synthetic relay token used only in this test.
		ServeDownstream: true,
	})
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	created := newRemoteEvent(t, project, &issueUID, "issue.created", "leaf-member", leafUID, 300,
		jsontext.Value(`{"uid":"`+issueUID+`","short_id":"`+strings.ToLower(issueUID[len(issueUID)-4:])+`","title":"Relayed task","body":"","author":"leaf-member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`))
	seal := func(enrollment db.FederationEnrollment, senderUID string, event db.RemoteEvent, sequence int64) db.RelayEnvelope {
		t.Helper()
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
			SenderInstanceUID: senderUID, ReceiverInstanceUID: store.InstanceUID(),
			Epoch: 1, Sequence: sequence, Stream: db.RelayStreamEvent,
			Path: []string{leafUID, senderUID}, SourceUID: event.EventUID,
			SourceHash: event.ContentHash, Body: body,
		})
		require.NoError(t, err)
		return envelope
	}
	signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
	writeCtx := db.WithRootAttribution(ctx, signer, "root-member")
	accept := func(enrollment db.FederationEnrollment, senderUID string, event db.RemoteEvent, sequence, after int64) db.RelayAcceptance {
		t.Helper()
		accepted, err := store.AcceptRelayDeliveries(writeCtx, enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: after, Envelopes: []db.RelayEnvelope{seal(enrollment, senderUID, event, sequence)},
		})
		require.NoError(t, err)
		return accepted
	}
	createdAcceptance := accept(grant.Enrollment, peerUID, created, 1, 0)
	require.Len(t, createdAcceptance.InsertedEvents, 1)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issueUID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "root-holder", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	closed := newRemoteEvent(t, project, &issueUID, "issue.closed", "leaf-member", leafUID, 301,
		jsontext.Value(`{"issue_uid":"`+issueUID+`","reason":"done","closed_at":"2026-05-23T12:01:00.000Z"}`))
	closedAcceptance := accept(grant.Enrollment, peerUID, closed, 2, 1)
	closedTypes := map[string]bool{}
	closedUIDs := map[string]bool{}
	var violationFound bool
	for _, event := range closedAcceptance.InsertedEvents {
		closedTypes[event.Type] = true
		closedUIDs[event.UID] = true
		if event.Type == "claim.violated" {
			violationFound = true
			var payload struct {
				OffendingOriginInstanceUID string `json:"offending_origin_instance_uid"`
			}
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			require.Equal(t, "leaf-member", event.Actor)
			require.Equal(t, leafUID, payload.OffendingOriginInstanceUID)
		}
	}
	require.True(t, closedTypes["claim.violated"], "non-holder close must create a claim violation audit")
	require.True(t, violationFound)
	require.True(t, closedTypes["claim.released"], "accepted close must release the live root claim")
	for _, eventUID := range closedAcceptance.InsertedEventUIDs {
		require.True(t, closedUIDs[eventUID], "every accepted or generated event must be returned for publication")
	}
	status, err := store.ClaimStatus(ctx, project.ID, issueUID, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, status.Held)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issueUID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "root-holder", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)

	updated := newRemoteEvent(t, project, &issueUID, "issue.updated", "leaf-member", leafUID, 302,
		jsontext.Value(`{"issue_uid":"`+issueUID+`","title":"Offline update"}`))
	updatedAcceptance := accept(grant.Enrollment, peerUID, updated, 3, 2)
	updatedTypes := map[string]bool{}
	updatedUIDs := map[string]bool{}
	for _, event := range updatedAcceptance.InsertedEvents {
		updatedTypes[event.Type] = true
		updatedUIDs[event.UID] = true
	}
	require.True(t, updatedTypes["claim.violated"], "uncovered offline work must create a claim violation audit")
	for _, eventUID := range updatedAcceptance.InsertedEventUIDs {
		require.True(t, updatedUIDs[eventUID], "the relay acceptance must return generated audits for publication")
	}
	status, err = store.ClaimStatus(ctx, project.ID, issueUID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held, "an uncovered update must not release the live claim")
	_, err = store.ReleaseClaim(ctx, db.ReleaseClaimParams{
		ProjectID: project.ID, IssueRef: issueUID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "root-holder", ClientKind: "cli"},
		Reason:    "replace test lease", Now: time.Now().UTC(),
	})
	require.NoError(t, err)

	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issueUID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: grant.Enrollment.SpokeInstanceUID,
			Holder:            grant.Enrollment.Actor,
			ClientKind:        "relay:v1:root-facing-holder",
		},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	validRelayUpdate := newRemoteEvent(t, project, &issueUID, "issue.updated", "leaf-member", leafUID, 303,
		jsontext.Value(`{"issue_uid":"`+issueUID+`","title":"Valid relayed update"}`))
	validRelayAcceptance := accept(grant.Enrollment, peerUID, validRelayUpdate, 4, 3)
	for _, event := range validRelayAcceptance.InsertedEvents {
		require.NotEqual(t, "claim.violated", event.Type,
			"valid descendant work must be checked as the authenticated root-facing relay holder")
	}
	status, err = store.ClaimStatusReadOnly(ctx, project.ID, issueUID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held, "valid relay-owned work must preserve the live lease")
}

func runRelayIngressDuplicateClosePreservesLease(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "duplicate-claim-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "root-member", AdminActor: "admin", PlaintextToken: "relay-claim-duplicate-parent-test-token", // #nosec G101 -- synthetic in-memory parent token used only by this test.
	})
	require.NoError(t, err)
	firstPeerUID, err := uid.New()
	require.NoError(t, err)
	secondPeerUID, err := uid.New()
	require.NoError(t, err)
	leafUID, err := uid.New()
	require.NoError(t, err)
	first, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: firstPeerUID,
		ProtocolVersion: db.RelayProtocolVersion, Token: "relay-claim-duplicate-first-test-token", // #nosec G101 -- synthetic relay token used only by this test.
		ServeDownstream: true,
	})
	require.NoError(t, err)
	second, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: secondPeerUID,
		ProtocolVersion: db.RelayProtocolVersion, Token: "relay-claim-duplicate-second-test-token", // #nosec G101 -- synthetic relay token used only by this test.
		ServeDownstream: true,
	})
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	created := newRemoteEvent(t, project, &issueUID, "issue.created", "leaf-member", leafUID, 410,
		jsontext.Value(`{"uid":"`+issueUID+`","short_id":"`+strings.ToLower(issueUID[len(issueUID)-4:])+`","title":"Duplicate close task","body":"","author":"leaf-member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`))
	closed := newRemoteEvent(t, project, &issueUID, "issue.closed", "leaf-member", leafUID, 411,
		jsontext.Value(`{"issue_uid":"`+issueUID+`","reason":"done","closed_at":"2026-05-23T12:01:00.000Z"}`))
	seal := func(enrollment db.FederationEnrollment, senderUID string, event db.RemoteEvent, sequence int64) db.RelayEnvelope {
		t.Helper()
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
			SenderInstanceUID: senderUID, ReceiverInstanceUID: store.InstanceUID(),
			Epoch: 1, Sequence: sequence, Stream: db.RelayStreamEvent,
			Path: []string{leafUID, senderUID}, SourceUID: event.EventUID,
			SourceHash: event.ContentHash, Body: body,
		})
		require.NoError(t, err)
		return envelope
	}
	writeCtx := db.WithRootAttribution(ctx,
		db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "root-member")
	accept := func(enrollment db.FederationEnrollment, senderUID string, event db.RemoteEvent, sequence, after int64) db.RelayAcceptance {
		t.Helper()
		accepted, err := store.AcceptRelayDeliveries(writeCtx, enrollment.RelayBindingUID, db.RelayBatch{
			Stream: db.RelayStreamEvent, After: after,
			Envelopes: []db.RelayEnvelope{seal(enrollment, senderUID, event, sequence)},
		})
		require.NoError(t, err)
		return accepted
	}
	require.Len(t, accept(first.Enrollment, firstPeerUID, created, 1, 0).InsertedEvents, 1)
	accept(first.Enrollment, firstPeerUID, closed, 2, 1)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issueUID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "root-holder", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	replayed := accept(second.Enrollment, secondPeerUID, closed, 1, 0)
	for _, event := range replayed.InsertedEvents {
		require.NotContains(t, []string{"claim.released", "claim.violated"}, event.Type,
			"replaying an already accepted source event must not repeat claim bookkeeping")
	}
	status, err := store.ClaimStatusReadOnly(ctx, project.ID, issueUID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held, "duplicate close through a new relay binding must not release a later live claim")
	require.NotNil(t, status.Claim)
	require.Nil(t, status.Claim.ReleasedAt)
}
