package relaytest

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/uid"
)

// RunArtifactRelayOutbox exercises artifact relay outbox on the supplied native store.
// R7: durable artifact retention atomically queues metadata-only deliveries,
// independently of issue events, and exact retries keep the same identities.
func RunArtifactRelayOutbox(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	artifacts := store.(db.EmbeddingArtifactStorage)
	durable, err := artifacts.RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	require.True(t, durable)
	pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Len(t, pending, 1, "artifact delivery is queued with the retained bytes")
	first := pending[0]
	require.True(t, db.ValidRelayArtifactSourceUID(first.SourceUID, artifact.Digest), "the offer is keyed by its digest and content generation")
	require.Equal(t, artifact.Digest, first.SourceHash)
	var manifest embedding.ArtifactManifest
	require.NoError(t, json.Unmarshal(first.Body, &manifest, json.RejectUnknownMembers(true)))
	require.Equal(t, artifact.Manifest(), manifest)
	require.NotContains(t, string(first.Body), "vector_bytes\"")
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	require.True(t, durable)
	retry, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Equal(t, pending, retry)
	require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, first.Epoch, db.RelayStreamArtifact, first.Sequence, first.Digest))
	require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, first.Epoch, db.RelayStreamArtifact, first.Sequence, first.Digest))
	_, _, err = store.RevokeAPIToken(ctx, parent.ID, "admin")
	require.NoError(t, err)
	_, err = store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.Error(t, err, "revoked grants cannot inventory even an acknowledged artifact")
}

// RunArtifactManifestAcknowledgedPrefix exercises artifact manifest acknowledged prefix on the supplied native store.
// R7/A6: exact durable hits advance only a contiguous emitted offer prefix;
// missing metadata is retained for an identical retry without vector bytes.
func RunArtifactManifestAcknowledgedPrefix(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)

	artifacts := store.(db.EmbeddingArtifactStorage)
	sets := []embedding.EmbeddingArtifact{artifact}
	for _, vector := range [][]float32{{0, 1}, {-1, 0}} {
		next, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{vector})
		require.NoError(t, err)
		sets = append(sets, next)
	}
	for _, i := range []int{0, 2} {
		durable, err := artifacts.RetainEmbeddingArtifact(ctx, sets[i])
		require.NoError(t, err)
		require.True(t, durable)
	}
	batch := db.RelayBatch{Stream: db.RelayStreamArtifact}
	for i, sequence := range []int64{7, 13, 21} {
		body, err := json.Marshal(sets[i].Manifest())
		require.NoError(t, err)
		envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: grant.Enrollment.SpokeInstanceUID, ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch, Sequence: sequence, Stream: db.RelayStreamArtifact, Path: []string{grant.Enrollment.SpokeInstanceUID}, SourceUID: sets[i].Digest, SourceHash: sets[i].Digest, Body: body})
		require.NoError(t, err)
		batch.Envelopes = append(batch.Envelopes, envelope)
	}
	accepted, err := store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, int64(7), accepted.Through, "later durable hit cannot skip unresolved middle")
	require.Equal(t, batch.Envelopes[0].Digest, accepted.Digest)
	require.Equal(t, []string{sets[1].Digest}, accepted.MissingDigests)
	retry, err := store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, accepted, retry, "lost manifest reply preserves exact hop mappings")
	bad := sets[1]
	bad.Chunks = append([]embedding.ChunkArtifact(nil), bad.Chunks...)
	bad.Chunks[0].VectorBytes = append([]byte(nil), bad.Chunks[0].VectorBytes...)
	bad.Chunks[0].VectorBytes[0] ^= 1
	batch.Artifacts = []embedding.EmbeddingArtifact{bad}
	_, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.Error(t, err)
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, sets[1].Digest)
	require.ErrorIs(t, err, db.ErrNotFound, "bad bytes do not establish durable presence")
	batch.Artifacts = []embedding.EmbeddingArtifact{sets[1]}
	original := batch.Envelopes[2]
	broken := original
	broken.Body = []byte(`{"invalid":"manifest"}`)
	broken, err = feddb.SealRelayEnvelope(broken)
	require.NoError(t, err)
	batch.Envelopes[2] = broken
	_, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.Error(t, err, "failure after retaining a valid miss rolls back the entire transaction")
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, sets[1].Digest)
	require.ErrorIs(t, err, db.ErrNotFound)
	batch.Envelopes[2] = original
	batch.Artifacts = nil
	retry, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, accepted, retry, "rolled back bytes and mappings leave the same missing prefix")
	batch.Artifacts = []embedding.EmbeddingArtifact{sets[1]}
	accepted, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, int64(21), accepted.Through)
	require.Equal(t, batch.Envelopes[2].Digest, accepted.Digest)
	require.Empty(t, accepted.MissingDigests)
	duplicateSource := batch.Envelopes[0]
	duplicateSource.Sequence = 30
	duplicateSource, err = feddb.SealRelayEnvelope(duplicateSource)
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
		Stream: db.RelayStreamArtifact, After: 21, Envelopes: []db.RelayEnvelope{duplicateSource},
	})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "an artifact source UID cannot be offered at a second sequence in the same epoch")
	retained, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, sets[1].Digest)
	require.NoError(t, err)
	require.Equal(t, sets[1], retained)
	retry, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, accepted, retry, "lost bytes reply preserves committed acceptance")
	_, _, err = store.RevokeAPIToken(ctx, parent.ID, "admin")
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.Error(t, err, "retained offers do not preserve authority after revocation")

}

// RunArtifactManifestStaging exercises artifact manifest staging on the supplied native store.
// R7/A6: pre-content bytes and manifests never acknowledge an artifact, while
// ordinary issue delivery remains free to establish its durable retention.
func RunArtifactManifestStaging(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	identity.IssueUID = "00000000000000000000000005"
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	body, err := json.Marshal(artifact.Manifest())
	require.NoError(t, err)
	envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: grant.Enrollment.SpokeInstanceUID, ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch, Sequence: 7, Stream: db.RelayStreamArtifact, Path: []string{grant.Enrollment.SpokeInstanceUID}, SourceUID: artifact.Digest, SourceHash: artifact.Digest, Body: body})
	require.NoError(t, err)
	batch := db.RelayBatch{Stream: db.RelayStreamArtifact, Envelopes: []db.RelayEnvelope{envelope}}
	for _, bytes := range []bool{false, true, false} {
		batch.Artifacts = nil
		if bytes {
			batch.Artifacts = []embedding.EmbeddingArtifact{artifact}
		}
		accepted, err := store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
		require.NoError(t, err)
		require.Zero(t, accepted.Through)
		require.Empty(t, accepted.Digest)
		require.Equal(t, []string{artifact.Digest}, accepted.MissingDigests)
	}
	_, err = store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, UID: identity.IssueUID, Title: issue.Title, Body: issue.Body, Author: "assistant"})
	require.NoError(t, err, "independent issue creation is not blocked by artifact staging")
	batch.Artifacts = nil // Previously staged bytes must satisfy the retry after content arrives.
	accepted, err := store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, envelope.Sequence, accepted.Through)
	require.Empty(t, accepted.MissingDigests)
	retained, err := store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
	require.NoError(t, err)
	require.Equal(t, artifact, retained, "manifest retry promotes exact staged bytes without a vector payload")
	replayed, err := store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, batch)
	require.NoError(t, err)
	require.Equal(t, accepted, replayed, "lost promotion reply retries the same durable prefix")
	_, err = store.AcceptRelayDeliveries(db.WithAuthorizedProjects(ctx, []string{}), grant.Enrollment.RelayBindingUID, batch)
	require.ErrorIs(t, err, db.ErrNotFound)
}

type relayArtifactDownloader interface {
	RelayArtifactPayloads(context.Context, string, int64, []string) ([]embedding.EmbeddingArtifact, error)
}

// RunArtifactManifestDownload exercises artifact manifest download on the supplied native store.
// R7/A2: only exact previously emitted offers in the live authorized epoch
// can disclose complete bytes; a manifest does not grant access after revoke.
func RunArtifactManifestDownload(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)

	downloader, ok := store.(relayArtifactDownloader)
	require.True(t, ok, "native exact-digest download is required")
	durable, err := store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	require.True(t, durable)
	payloads, err := downloader.RelayArtifactPayloads(ctx, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch, []string{artifact.Digest})
	require.ErrorIs(t, err, db.ErrNotFound, "bytes cannot be requested before the corresponding offer was emitted")
	require.Empty(t, payloads)
	pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	for range 2 {
		payloads, err = downloader.RelayArtifactPayloads(ctx, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch, []string{artifact.Digest})
		require.NoError(t, err)
		require.Equal(t, []embedding.EmbeddingArtifact{artifact}, payloads, "lost download reply retries exact retained original float32 bytes")
	}
	privateProject, err := store.CreateProject(ctx, "unselected-artifact-project")
	require.NoError(t, err)
	privateIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: privateProject.ID, Title: "Private vector canary", Author: "assistant"})
	require.NoError(t, err)
	privateIdentity := identity
	privateIdentity.ProjectUID, privateIdentity.IssueUID = privateProject.UID, privateIssue.UID
	privateArtifact, err := embedding.NewArtifact(privateIdentity, embedding.EmbedText(privateIssue.Title, privateIssue.Body), [][]float32{{-1, -1}})
	require.NoError(t, err)
	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, privateArtifact)
	require.NoError(t, err)
	payloads, err = downloader.RelayArtifactPayloads(ctx, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch, []string{artifact.Digest, privateArtifact.Digest})
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Empty(t, payloads, "an unselected digest returns no partial bytes or existence information")
	payloads, err = downloader.RelayArtifactPayloads(ctx, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch+1, []string{artifact.Digest})
	require.Error(t, err)
	require.Empty(t, payloads)
	payloads, err = downloader.RelayArtifactPayloads(db.WithAuthorizedProjects(ctx, []string{}), grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch, []string{artifact.Digest})
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Empty(t, payloads)
	_, _, err = store.RevokeAPIToken(ctx, parent.ID, "admin")
	require.NoError(t, err)
	payloads, err = downloader.RelayArtifactPayloads(ctx, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayResetEpoch, []string{artifact.Digest})
	require.Error(t, err, "revocation between offer and download denies bytes")
	require.Empty(t, payloads)
}

// RunArtifactManifestOfferBounds exercises artifact manifest offer bounds on the supplied native store.
// R7: sender batches must fit the receiver's manifest admission bounds even
// when an existing API client asks for its ordinary 100-offer page.
func RunArtifactManifestOfferBounds(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	for i := range 33 {
		artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{float32(i + 1), 0}})
		require.NoError(t, err)
		_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, err)
	}
	pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 100)
	require.NoError(t, err)
	require.Len(t, pending, 32, "artifact pages honor the receiver's 32-offer bound")
	last := pending[len(pending)-1]
	require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, last.Epoch, db.RelayStreamArtifact, last.Sequence, last.Digest))
	pending, err = store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1, "remaining offer retains its independent delivery identity")
}

// RunArtifactManifestBootstrap exercises artifact manifest bootstrap on the supplied native store.
// R7: newly selected peers receive preexisting durable artifacts without a new
// source issue event or embedding call; expiring staging is never advertised.
func RunArtifactManifestBootstrap(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)

	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	staleIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Edited after embedding", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	staleIdentity := identity
	staleIdentity.IssueUID = staleIssue.UID
	staleArtifact, err := embedding.NewArtifact(staleIdentity, embedding.EmbedText(staleIssue.Title, staleIssue.Body), [][]float32{{0, 1}})
	require.NoError(t, err)
	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, staleArtifact)
	require.NoError(t, err)
	editedBody := "Edited content"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: staleIssue.ID, Body: &editedBody, Actor: "assistant"})
	require.NoError(t, err)
	stageIdentity := identity
	stageIdentity.IssueUID = "00000000000000000000000005"
	staged, err := embedding.NewArtifact(stageIdentity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{0, 1}})
	require.NoError(t, err)
	durable, err := store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, staged)
	require.NoError(t, err)
	require.False(t, durable)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Len(t, pending, 1, "only the preexisting current-input artifact is seeded into the newly selected binding")
	require.True(t, db.ValidRelayArtifactSourceUID(pending[0].SourceUID, artifact.Digest))
	var manifest embedding.ArtifactManifest
	require.NoError(t, json.Unmarshal(pending[0].Body, &manifest))
	require.Equal(t, artifact.Manifest(), manifest)
	require.NotContains(t, string(pending[0].Body), `"vector_bytes"`)
}

// RunArtifactManifestOutgoingBootstrap exercises artifact manifest outgoing bootstrap on the supplied native store.
// R7: installing the selected outgoing relay binding also advertises durable
// artifacts already computed locally, without requiring new issue edits.
func RunArtifactManifestOutgoingBootstrap(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "outgoing-artifact-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "upstream-member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Preexisting local vectors", Author: "source-assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	config := db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000006", UpstreamInstanceUID: rootUID, AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "local-member", ServeDownstream: true, ResetEpoch: 1}
	_, err = store.SetRelayBindingConfig(ctx, project.ID, config)
	require.NoError(t, err)
	pending, err := store.PendingRelayDeliveries(ctx, config.BindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Len(t, pending, 1, "initial outgoing configuration queues preexisting complete artifacts")
	require.True(t, db.ValidRelayArtifactSourceUID(pending[0].SourceUID, artifact.Digest))
	_, err = store.SetRelayBindingConfig(ctx, project.ID, config)
	require.NoError(t, err)
	retry, err := store.PendingRelayDeliveries(ctx, config.BindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Equal(t, pending, retry)
}

// RunArtifactSignedResetManifests exercises artifact signed reset manifests on the supplied native store.
// R7/A6: root-signed resets commit full chunk manifests, omit vector bytes,
// and emit complete artifacts independently in the new authenticated hop epoch.
func RunArtifactSignedResetManifests(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "artifact-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "artifact-peer-test-token"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared vectors", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)

	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	staleIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Edited after embedding", Body: "Original content", Author: "assistant"})
	require.NoError(t, err)
	staleIdentity := identity
	staleIdentity.IssueUID = staleIssue.UID
	staleArtifact, err := embedding.NewArtifact(staleIdentity, embedding.EmbedText(staleIssue.Title, staleIssue.Body), [][]float32{{0, 1}})
	require.NoError(t, err)
	_, err = store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, staleArtifact)
	require.NoError(t, err)
	editedBody := "Edited content"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: staleIssue.ID, Body: &editedBody, Actor: "assistant"})
	require.NoError(t, err)
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact} {
		pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, stream, 32)
		require.NoError(t, err)
		if len(pending) > 0 {
			last := pending[len(pending)-1]
			require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, last.Epoch, stream, last.Sequence, last.Digest))
		}
	}
	require.NoError(t, compactHistory(ctx, store, project.ID))
	checkpoint, err := store.(feddb.RelayResetStore).CreateRelayReset(ctx, grant.Enrollment.RelayBindingUID, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private})
	require.NoError(t, err)
	var manifests []embedding.ArtifactManifest
	require.NoError(t, json.Unmarshal(checkpoint.Snapshot.Artifacts, &manifests, json.RejectUnknownMembers(true)))
	require.Equal(t, []embedding.ArtifactManifest{artifact.Manifest()}, manifests, "the snapshot commits only current-input artifacts")
	require.NotContains(t, string(checkpoint.Snapshot.Artifacts), `"vector_bytes"`)
	require.NoError(t, db.VerifyRootResetManifest(db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}, checkpoint.Manifest, checkpoint.Snapshot))
	require.Zero(t, checkpoint.Translation.HopBaselines.Artifacts, "metadata cannot acknowledge missing vectors")
	for _, mode := range []string{"duplicate", "foreign_project", "missing_issue", "bad_chunk"} {
		t.Run(mode, func(t *testing.T) {
			candidate := artifact.Manifest()
			set := []embedding.ArtifactManifest{candidate}
			switch mode {
			case "duplicate":
				set = append(set, candidate)
			case "foreign_project":
				set[0].ProjectUID = "00000000000000000000000007"
			case "missing_issue":
				set[0].IssueUID = "00000000000000000000000007"
			case "bad_chunk":
				set[0].Chunks[0].Index = 1
			}
			badSnapshot := checkpoint.Snapshot
			badSnapshot.Artifacts, err = json.Marshal(set)
			require.NoError(t, err)
			_, _, err = db.DecodeRootResetPayload(db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}, badSnapshot)
			require.Error(t, err, "signed metadata still requires complete valid project-scoped manifests")
		})
	}

	_, err = store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch+1), grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "an arbitrary epoch cannot activate a prepared reset")
	_, err = store.PendingRelayDeliveries(db.WithAuthorizedProjects(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), []string{}), grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.Error(t, err, "a prepared checkpoint does not confer project access")
	pending, err := store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.True(t, db.ValidRelayArtifactSourceUID(pending[0].SourceUID, artifact.Digest))
	require.Equal(t, checkpoint.Translation.Authority.Epoch, pending[0].Epoch)
	_, err = store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, grant.Enrollment.RelayResetEpoch), grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation, "the activated namespace rejects retired epoch requests")
}

// RunArtifactResetInstallation exercises artifact reset installation on the supplied native store.
// R7/A6: a reset retains only its authoritative artifact set, promotes validated
// pre-content bytes after rebuilding the issue, and never invents bytes for a manifest.
func RunArtifactResetInstallation(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-reset-replica")
	require.NoError(t, err)
	obsolete, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Removed by reset", Author: "source-assistant"})
	require.NoError(t, err)
	makeArtifact := func(issueUID, title string) embedding.EmbeddingArtifact {
		identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issueUID, ProducerInstanceUID: "00000000000000000000000002", Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
		artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(title, ""), [][]float32{{1, 0}})
		require.NoError(t, err)
		return artifact
	}
	artifacts := store.(db.EmbeddingArtifactStorage)
	removedArtifact := makeArtifact(obsolete.UID, obsolete.Title)
	durable, err := artifacts.RetainEmbeddingArtifact(ctx, removedArtifact)
	require.NoError(t, err)
	require.True(t, durable)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	pushCursor, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true, PushCursorEventID: pushCursor})
	require.NoError(t, err)
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, AuthorityUID: rootUID, UpstreamInstanceUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1})
	require.NoError(t, err)
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact} {
		pending, err := store.PendingRelayDeliveries(ctx, bindingUID, stream, 32)
		require.NoError(t, err)
		if len(pending) > 0 {
			last := pending[len(pending)-1]
			require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, last.Epoch, stream, last.Sequence, last.Digest))
		}
	}
	targetUID, err := uid.New()
	require.NoError(t, err)
	target := makeArtifact(targetUID, "Reset target")
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, target)
	require.NoError(t, err)
	require.False(t, durable)
	missingUID, err := uid.New()
	require.NoError(t, err)
	missing := makeArtifact(missingUID, "Manifest only")
	entities := [][]byte{}
	for _, item := range []struct{ uid, title string }{{targetUID, "Reset target"}, {missingUID, "Manifest only"}} {
		source := dbtest.NewRemoteEvent(t, project, &item.uid, "issue.snapshot", "source-assistant", rootUID, 400, dbtest.IssueDocument(t, item.uid, jsontext.Value(`{"uid":"`+item.uid+`","title":"`+item.title+`","author":"source-assistant","metadata":{},"comments":[],"labels":[],"links":[]}`)))
		raw, err := feddb.EncodeRelaySourceEvent(source)
		require.NoError(t, err)
		entities = append(entities, raw)
	}
	entityBytes, err := json.Marshal(entities)
	require.NoError(t, err)
	provenance, err := json.Marshal(db.RootResetProvenance{Keys: []db.RootKeyPin{pin}, Receipts: []db.AttributionReceipt{}, Entities: []db.EntityProvenance{}})
	require.NoError(t, err)
	manifests, err := json.Marshal([]embedding.ArtifactManifest{target.Manifest(), missing.Manifest()})
	require.NoError(t, err)
	snapshot := db.RootResetSnapshot{Events: []byte(`[]`), Entities: entityBytes, Provenance: provenance, Artifacts: manifests}
	snapshotUID, err := uid.New()
	require.NoError(t, err)
	manifest, err := feddb.SignRootResetManifest(db.RootResetManifest{Version: 1, ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: pin.KeyID, ResetEpoch: 2, SnapshotUID: snapshotUID}, snapshot, private)
	require.NoError(t, err)
	translation := db.RelayResetTranslation{Authority: db.RelayHopAuthority{BindingUID: bindingUID, ProjectUID: project.UID, AuthorityUID: rootUID, SenderInstanceUID: rootUID, ReceiverInstanceUID: store.InstanceUID(), Epoch: 2}, SnapshotUID: snapshotUID, SnapshotDigest: manifest.SnapshotDigest}
	installer := store.(feddb.RelayResetStore)
	require.ErrorIs(t, installer.InstallRelayReset(db.WithAuthorizedProjects(ctx, []string{}), bindingUID, manifest, snapshot, translation), db.ErrNotFound)
	unchanged, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, removedArtifact.Digest)
	require.NoError(t, err)
	require.Equal(t, removedArtifact, unchanged, "denied installation preserves the existing projection and bytes")
	require.NoError(t, installer.InstallRelayReset(ctx, bindingUID, manifest, snapshot, translation))
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, removedArtifact.Digest)
	require.ErrorIs(t, err, db.ErrNotFound, "reset must remove portable bytes for removed entities")
	retained, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, target.Digest)
	require.NoError(t, err, "validated staging must reconcile after snapshot issue installation")
	require.Equal(t, target, retained)
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, missing.Digest)
	require.ErrorIs(t, err, db.ErrNotFound, "a signed manifest does not supply durable vector bytes")
	require.NoError(t, installer.InstallRelayReset(ctx, bindingUID, manifest, snapshot, translation), "lost reply retries the same snapshot and artifact retention")
}

// RunArtifactPopulatedAdoption exercises artifact populated adoption on the supplied native store.
// R4/R7: adopting a populated local project preserves current and stale complete
// vectors under its selected hub UID, while failed adoption preserves old bytes.
func RunArtifactPopulatedAdoption(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-adoption-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Original input", Body: strings.Repeat("界", 2100), Author: "source-assistant"})
	require.NoError(t, err)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	input := embedding.EmbedText(issue.Title, issue.Body)
	stale, err := embedding.NewArtifact(identity, input, [][]float32{{1, 0}, {0, 1}})
	require.NoError(t, err)
	artifacts := store.(db.EmbeddingArtifactStorage)
	title := "Current input"
	currentIssue, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "member"})
	require.NoError(t, err)
	currentInput := embedding.EmbedText(currentIssue.Title, currentIssue.Body)
	current, err := embedding.NewArtifact(identity, currentInput, [][]float32{{0.6, 0.8}, {0.8, 0.6}})
	require.NoError(t, err)
	_, err = artifacts.RetainEmbeddingArtifact(ctx, current)
	require.NoError(t, err)
	// An artifact for an older input that arrives after the current one is
	// retained without pruning; a current retention would remove it.
	_, err = artifacts.RetainEmbeddingArtifact(ctx, stale)
	require.NoError(t, err)
	occupied, err := store.CreateProject(ctx, "occupied-hub-identity")
	require.NoError(t, err)
	params := db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: occupied.UID, Actor: "member", RelayProtocolVersion: db.RelayProtocolVersion}
	_, err = store.AdoptProjectIntoFederation(ctx, params)
	require.Error(t, err)
	for _, original := range []embedding.EmbeddingArtifact{stale, current} {
		retained, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, original.Digest)
		require.NoError(t, err)
		require.Equal(t, original, retained, "failed adoption retains source identity and complete bytes")
	}
	newUID, err := uid.New()
	require.NoError(t, err)
	params.HubProjectUID = newUID
	adopted, err := store.AdoptProjectIntoFederation(ctx, params)
	require.NoError(t, err, "portable artifact FK must not block populated adoption")
	require.Equal(t, newUID, adopted.Project.UID)
	for i, original := range []embedding.EmbeddingArtifact{stale, current} {
		originalInput := input
		values := [][]float32{{1, 0}, {0, 1}}
		if i == 1 {
			originalInput = currentInput
			values = [][]float32{{0.6, 0.8}, {0.8, 0.6}}
		}
		reboundIdentity := identity
		reboundIdentity.ProjectUID = newUID
		expected, err := embedding.NewArtifact(reboundIdentity, originalInput, values)
		require.NoError(t, err)
		retained, err := artifacts.StoredEmbeddingArtifact(ctx, newUID, expected.Digest)
		require.NoError(t, err)
		require.Equal(t, expected, retained)
		require.NotEqual(t, original.Digest, retained.Digest, "project UID participates in exact artifact identity")
		require.Equal(t, original.Chunks, retained.Chunks, "adoption changes metadata and digest, never original vectors")
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, original.Digest)
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	retry, err := store.AdoptProjectIntoFederation(ctx, params)
	require.NoError(t, err)
	require.Equal(t, newUID, retry.Project.UID)
	manifests, err := artifacts.EmbeddingArtifactManifests(ctx, newUID, 10)
	require.NoError(t, err)
	require.Len(t, manifests, 2)
}

// RunArtifactIssuePurge exercises artifact issue purge on the supplied native store.
// R7/A13: permanent issue deletion removes all original portable bytes for
// that issue, including old inputs, without touching a sibling artifact.
func RunArtifactIssuePurge(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "artifact-purge-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Original portable input", Author: "member"})
	require.NoError(t, err)
	sibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Retained sibling", Author: "member"})
	require.NoError(t, err)
	artifacts := store.(db.EmbeddingArtifactStorage)
	identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	original, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	title := "New portable input"
	issue, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "member"})
	require.NoError(t, err)
	current, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{0, 1}})
	require.NoError(t, err)
	durable, err := artifacts.RetainEmbeddingArtifact(ctx, current)
	require.NoError(t, err)
	require.True(t, durable)
	// A late artifact for the older input is retained without pruning.
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, original)
	require.NoError(t, err)
	require.True(t, durable)
	identity.IssueUID = sibling.UID
	retained, err := embedding.NewArtifact(identity, embedding.EmbedText(sibling.Title, sibling.Body), [][]float32{{1, 0}})
	require.NoError(t, err)
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, retained)
	require.NoError(t, err)
	require.True(t, durable)
	// A root must not delete bytes while a live peer is owed their manifest.
	// Drain the exact emitted prefixes before allowing permanent deletion.
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "purge-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "purge-peer-test-token"})
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, issue.ID, "member", nil)
	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
	_, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, original.Digest)
	require.NoError(t, err, "refused purge preserves downloadable vectors")
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact} {
		for {
			pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, stream, 32)
			require.NoError(t, err)
			if len(pending) == 0 {
				break
			}
			last := pending[len(pending)-1]
			require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, last.Epoch, stream, last.Sequence, last.Digest))
		}
	}

	checkpoint, err := store.(feddb.RelayResetStore).CreateRelayReset(ctx, grant.Enrollment.RelayBindingUID, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private})
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, issue.ID, "member", nil)
	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush, "a prepared checkpoint is owed even before new-epoch vectors are emitted")
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact} {
		for {
			pending, err := store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), grant.Enrollment.RelayBindingUID, stream, 32)
			require.NoError(t, err)
			if len(pending) == 0 {
				break
			}
			last := pending[len(pending)-1]
			require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, last.Epoch, stream, last.Sequence, last.Digest))
		}
	}
	_, err = store.PurgeIssue(ctx, issue.ID, "member", nil)
	require.NoError(t, err)
	for _, artifact := range []embedding.EmbeddingArtifact{original, current} {
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
		require.ErrorIs(t, err, db.ErrNotFound, "purged original bytes must not remain readable")
	}
	got, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, retained.Digest)
	require.NoError(t, err)
	require.Equal(t, retained, got)
	manifests, err := artifacts.EmbeddingArtifactManifests(ctx, project.UID, 10)
	require.NoError(t, err)
	require.Len(t, manifests, 1)
	require.Equal(t, retained.Manifest(), manifests[0])
}

// RunEmbeddingProducerRootOwnership exercises embedding producer root ownership on the supplied native store.
// Revised R7: a writable replica may edit ordinary metadata but cannot select
// the shared project's producer. Producer attribution labels grant no authority.
func RunEmbeddingProducerRootOwnership(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "producer-authority-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "upstream-member"})
	require.NoError(t, err)
	producer := db.ProjectEmbeddingProducer{ProducerInstanceUID: store.InstanceUID(), Recipe: embedding.ArtifactIdentity{Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "l2", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, Encoding: "float32-le", RecipeFingerprint: strings.Repeat("a", 64)}}
	raw, err := json.Marshal(producer)
	require.NoError(t, err)
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "upstream-member", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: raw}})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported, "a writable replica cannot assign its own producer authority")
	unchanged, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	configured, err := db.ProjectEmbeddingProducerFromMetadata(unchanged.Metadata)
	require.NoError(t, err)
	require.Nil(t, configured)
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "upstream-member", Patch: map[string]jsontext.Value{"area": jsontext.Value(`"example-area"`)}})
	require.NoError(t, err, "ordinary replica metadata keeps its established write contract")
}

// RunEmbeddingProducerIngressOwnership exercises embedding producer ingress ownership on the supplied native store.
// R7: a writable enrolled replica cannot replace the root's stable producer
// through either the legacy event ingress or an authenticated relay envelope.
func RunEmbeddingProducerIngressOwnership(t *testing.T, store db.Storage) {
	for _, transport := range []string{"legacy", "relay"} {
		t.Run(transport, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "producer-ingress-"+transport)
			require.NoError(t, err)
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "producer-parent-" + transport, Actor: "member", AdminActor: "owner"})
			require.NoError(t, err)
			peer := "00000000000000000000000006"
			grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "producer-enrollment-" + transport})
			require.NoError(t, err)
			producer := projectProducerTestConfig(store.InstanceUID())
			raw, err := json.Marshal(producer)
			require.NoError(t, err)
			_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: raw}})
			require.NoError(t, err)
			producer.ProducerInstanceUID = peer
			replacement, err := json.Marshal(producer)
			require.NoError(t, err)
			payload := jsontext.Value(`{"project_uid":"` + project.UID + `","diff":{"federation_embedding":{"from":` + string(raw) + `,"to":` + string(replacement) + `}}}`)
			source := dbtest.NewRemoteEvent(t, project, nil, "project.metadata_updated", "member", peer, 300, payload)
			if transport == "legacy" {
				_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: peer, BoundActor: "member", Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: source}}})
			} else {
				body, encodeErr := feddb.EncodeRelaySourceEvent(source)
				require.NoError(t, encodeErr)
				envelope, sealErr := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent, Path: []string{peer}, SourceUID: source.EventUID, SourceHash: source.ContentHash, Body: body})
				require.NoError(t, sealErr)
				_, err = store.AcceptRelayDeliveries(feddb.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "member"), grant.Enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			}
			require.ErrorIs(t, err, db.ErrFederationIngestValidation)
			current, err := store.ProjectByID(ctx, project.ID)
			require.NoError(t, err)
			configured, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
			require.NoError(t, err)
			require.Equal(t, store.InstanceUID(), configured.ProducerInstanceUID, "failed policy change must roll back")
		})
	}
}

// RunDownstreamCannotForgeRootEmbeddingProducer verifies that an enrolled
// relay cannot submit a root-origin claim to replace the shared producer
// configuration. Relay envelope paths and hashes are hop commitments, not
// proof that the root authored the source event.
func RunDownstreamCannotForgeRootEmbeddingProducer(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "producer-downstream-forgery")
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42,
		HubProjectUID: project.UID, Actor: "local-member",
		PushEnabled: true, Enabled: true,
	})
	require.NoError(t, err)
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath:    []string{rootUID, store.InstanceUID()},
		LocalActor: "local-member", ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "local-member", AdminActor: "admin", PlaintextToken: "producer-forgery-parent-token",
	})
	require.NoError(t, err)
	peer := "00000000000000000000000006"
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer,
		ProtocolVersion: db.RelayProtocolVersion, Token: "producer-forgery-child-token",
		ServeDownstream: true,
	})
	require.NoError(t, err)

	producer, err := json.Marshal(projectProducerTestConfig(peer))
	require.NoError(t, err)
	source := dbtest.NewRemoteEvent(t, project, nil, "project.metadata_updated", "root-admin", rootUID, 500,
		jsontext.Value(`{"project_uid":"`+project.UID+`","diff":{"federation_embedding":{"from":null,"to":`+string(producer)+`}}}`))
	body, err := feddb.EncodeRelaySourceEvent(source)
	require.NoError(t, err)
	envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
		Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
		ProjectUID: project.UID, AuthorityUID: rootUID,
		SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(),
		Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent,
		Path: []string{rootUID, peer}, SourceUID: source.EventUID,
		SourceHash: source.ContentHash, Body: body,
	})
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID,
		db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	configured, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
	require.NoError(t, err)
	require.Nil(t, configured, "a downstream grant cannot choose the root-owned producer")
}

func projectProducerTestConfig(producerUID string) db.ProjectEmbeddingProducer {
	return db.ProjectEmbeddingProducer{ProducerInstanceUID: producerUID, Recipe: embedding.ArtifactIdentity{Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64), Encoding: embedding.ArtifactFloat32Encoding}}
}

// RunEmbeddingProducerRootPropagation exercises embedding producer root propagation on the supplied native store.
// Root-origin producer metadata continues downstream through authenticated hops.
func RunEmbeddingProducerRootPropagation(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "producer-propagation-project")
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "root-member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, UpstreamInstanceUID: rootUID, AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "local-member", ServeDownstream: true, ResetEpoch: 1})
	require.NoError(t, err)
	producer := projectProducerTestConfig(rootUID)
	raw, err := json.Marshal(producer)
	require.NoError(t, err)
	source := dbtest.NewRemoteEvent(t, project, nil, "project.metadata_updated", "root-member", rootUID, 300, jsontext.Value(`{"project_uid":"`+project.UID+`","diff":{"federation_embedding":{"from":null,"to":`+string(raw)+`}}}`))
	body, err := feddb.EncodeRelaySourceEvent(source)
	require.NoError(t, err)
	envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: bindingUID, ProjectUID: project.UID, AuthorityUID: rootUID, SenderInstanceUID: rootUID, ReceiverInstanceUID: store.InstanceUID(), Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent, Path: []string{rootUID}, SourceUID: source.EventUID, SourceHash: source.ContentHash, Body: body})
	require.NoError(t, err)
	_, err = store.AcceptRelayDeliveries(ctx, bindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
	require.NoError(t, err)
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	configured, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
	require.NoError(t, err)
	if configured == nil {
		t.Fatal("root producer configuration was not retained")
		return
	}
	require.Equal(t, producer, *configured)
}

// RunEmbeddingProducerConfigurationValidation exercises embedding producer configuration validation on the supplied native store.
// Review16726/R7: invalid reserved producer configuration must be rejected
// before it can poison every project's shared embedding fill loop.
func RunEmbeddingProducerConfigurationValidation(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "producer-validation-project")
	require.NoError(t, err)
	producer := projectProducerTestConfig(store.InstanceUID())
	valid, err := json.Marshal(producer)
	require.NoError(t, err)
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: valid}})
	require.NoError(t, err)
	before, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	producer.Recipe.Dimensions = 0
	zeroDims, err := json.Marshal(producer)
	require.NoError(t, err)
	for _, bad := range []jsontext.Value{zeroDims, jsontext.Value(`"not-a-producer"`), jsontext.Value(`{"unexpected":true}`)} {
		_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: bad}})
		require.ErrorIs(t, err, metadata.ErrInvalidValue)
		current, err := store.ProjectByID(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, before.Revision, current.Revision)
		require.JSONEq(t, string(before.Metadata), string(current.Metadata))
	}
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: project.ID, Actor: "owner", Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: jsontext.Value(`null`)}})
	require.NoError(t, err)
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	retained, err := db.ProjectEmbeddingProducerFromMetadata(current.Metadata)
	require.NoError(t, err)
	require.Nil(t, retained, "clearing the reserved key remains supported")
}

// RunEmbeddingArtifactPruning exercises superseded artifact pruning on the
// supplied native store. Retaining an artifact for an issue's current input
// removes the issue's artifacts for older inputs, except artifacts a peer may
// still download through an unacknowledged offer.
func RunEmbeddingArtifactPruning(t *testing.T, store db.Storage) {
	ctx := t.Context()
	artifacts := store.(db.EmbeddingArtifactStorage)
	identity := embedding.ArtifactIdentity{ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
	editAndRetain := func(project db.Project, issue db.Issue, body string) embedding.EmbeddingArtifact {
		t.Helper()
		edited, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "assistant"})
		require.NoError(t, err)
		current := identity
		current.ProjectUID, current.IssueUID = project.UID, issue.UID
		artifact, err := embedding.NewArtifact(current, embedding.EmbedText(edited.Title, edited.Body), [][]float32{{1, 0}})
		require.NoError(t, err)
		durable, err := artifacts.RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, err)
		require.True(t, durable)
		return artifact
	}

	t.Run("private", func(t *testing.T) {
		project, err := store.CreateProject(ctx, "pruned-artifact-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Edited vectors", Author: "assistant"})
		require.NoError(t, err)
		sibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Sibling vectors", Author: "assistant"})
		require.NoError(t, err)
		siblingArtifact := editAndRetain(project, sibling, "Sibling body")
		var latest embedding.EmbeddingArtifact
		for i := range 5 {
			latest = editAndRetain(project, issue, "Revision "+string(rune('A'+i)))
		}
		manifests, err := artifacts.EmbeddingArtifactManifests(ctx, project.UID, 32)
		require.NoError(t, err)
		digests := []string{}
		for _, manifest := range manifests {
			digests = append(digests, manifest.Digest)
		}
		require.ElementsMatch(t, []string{latest.Digest, siblingArtifact.Digest}, digests, "five edits keep one artifact per issue")
	})

	t.Run("unacknowledged_offer", func(t *testing.T) {
		project, err := store.CreateProject(ctx, "offered-artifact-project")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
		require.NoError(t, err)
		public, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "pruning-parent-test-token", Actor: "member", AdminActor: "admin"})
		require.NoError(t, err)
		//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
		grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: "pruning-peer-test-token"})
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Offered vectors", Author: "assistant"})
		require.NoError(t, err)
		offered := editAndRetain(project, issue, "First body")
		second := editAndRetain(project, issue, "Second body")
		retained, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, offered.Digest)
		require.NoError(t, err, "a peer can still download an offered artifact")
		require.Equal(t, offered.Digest, retained.Digest)
		pending, err := store.PendingRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, pending, 2)
		last := pending[len(pending)-1]
		require.NoError(t, store.AckRelayDeliveries(ctx, grant.Enrollment.RelayBindingUID, last.Epoch, db.RelayStreamArtifact, last.Sequence, last.Digest))
		third := editAndRetain(project, issue, "Third body")
		for _, superseded := range []string{offered.Digest, second.Digest} {
			_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, superseded)
			require.ErrorIs(t, err, db.ErrNotFound, "acknowledged superseded artifacts are pruned")
		}
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, third.Digest)
		require.NoError(t, err)
		require.NoError(t, store.RevokeFederationEnrollment(ctx, grant.Enrollment.ID))
		fourth := editAndRetain(project, issue, "Fourth body")
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, third.Digest)
		require.ErrorIs(t, err, db.ErrNotFound, "a revoked peer's unacknowledged offer does not keep superseded artifacts")
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, fourth.Digest)
		require.NoError(t, err)
	})

	enrolledProject := func(t *testing.T, name string) (db.Project, db.FederationEnrollment, ed25519.PrivateKey) {
		t.Helper()
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
		require.NoError(t, err)
		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: name + "-parent-test-token", Actor: "member", AdminActor: "admin"})
		require.NoError(t, err)
		//nolint:gosec // This token is a deterministic fixture credential, never an operational secret.
		grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion, Token: name + "-peer-test-token"})
		require.NoError(t, err)
		return project, grant.Enrollment, private
	}
	ackAll := func(t *testing.T, ctx context.Context, enrollment db.FederationEnrollment, streams ...string) {
		t.Helper()
		for _, stream := range streams {
			pending, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, stream, 32)
			require.NoError(t, err)
			if len(pending) > 0 {
				last := pending[len(pending)-1]
				require.NoError(t, store.AckRelayDeliveries(ctx, enrollment.RelayBindingUID, last.Epoch, stream, last.Sequence, last.Digest))
			}
		}
	}

	t.Run("prepared_reset", func(t *testing.T) {
		project, enrollment, private := enrolledProject(t, "reset-artifact-project")
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Checkpoint vectors", Author: "assistant"})
		require.NoError(t, err)
		checkpointed := editAndRetain(project, issue, "Checkpoint body")
		ackAll(t, ctx, enrollment, db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact)
		checkpoint, err := store.(feddb.RelayResetStore).CreateRelayReset(ctx, enrollment.RelayBindingUID, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private})
		require.NoError(t, err)
		editAndRetain(project, issue, "Edited before activation")
		_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, checkpointed.Digest)
		require.NoError(t, err, "the prepared checkpoint still offers this artifact")
		pending, err := store.PendingRelayDeliveries(feddb.WithRelayRequestedEpoch(ctx, checkpoint.Translation.Authority.Epoch), enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.NotEmpty(t, pending)
		require.Equal(t, checkpointed.Digest, pending[0].SourceHash)
	})

	t.Run("acknowledged_revert", func(t *testing.T) {
		project, enrollment, _ := enrolledProject(t, "revert-artifact-project")
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Reverted vectors", Author: "assistant"})
		require.NoError(t, err)
		first := editAndRetain(project, issue, "Content A")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		editAndRetain(project, issue, "Content B")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		reverted := editAndRetain(project, issue, "Content A")
		require.Equal(t, first.Digest, reverted.Digest, "the same content and vectors give the same artifact")
		pending, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, pending, 1, "a peer that pruned the artifact is offered it again")
		require.Equal(t, first.Digest, pending[0].SourceHash)
		require.NotEqual(t, first.Digest, pending[0].SourceUID, "the new offer has its own delivery identity")
		require.True(t, db.ValidRelayArtifactSourceUID(pending[0].SourceUID, first.Digest))
		durable, err := artifacts.RetainEmbeddingArtifact(ctx, reverted)
		require.NoError(t, err)
		require.True(t, durable)
		retry, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Equal(t, pending, retry, "retrying the same retention keeps the offer identity")
	})

	t.Run("peer_authored_revert", func(t *testing.T) {
		// The revert arrives from the peer itself, so no content event is
		// offered back to it; the returned content still needs its own offer.
		project, enrollment, private := enrolledProject(t, "peer-revert-artifact-project")
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Peer reverted vectors", Author: "member"})
		require.NoError(t, err)
		first := editAndRetain(project, issue, "Content A")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		editAndRetain(project, issue, "Content B")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		revert := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.updated", "member", enrollment.SpokeInstanceUID, time.Now().UnixMilli()+1000,
			jsontext.Value(`{"issue_uid":"`+issue.UID+`","body":"Content A"}`))
		body, err := feddb.EncodeRelaySourceEvent(revert)
		require.NoError(t, err)
		envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
			SenderInstanceUID: enrollment.SpokeInstanceUID, ReceiverInstanceUID: store.InstanceUID(),
			Epoch: enrollment.RelayResetEpoch, Sequence: 1, Stream: db.RelayStreamEvent,
			Path: []string{enrollment.SpokeInstanceUID}, SourceUID: revert.EventUID,
			SourceHash: revert.ContentHash, Body: body,
		})
		require.NoError(t, err)
		writeCtx := feddb.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "member")
		accepted, err := store.AcceptRelayDeliveries(writeCtx, enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
		require.NoError(t, err)
		require.Len(t, accepted.InsertedEvents, 1, "the peer's revert is accepted as content")
		current, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		require.Equal(t, "Content A", current.Body)
		reverted := identity
		reverted.ProjectUID, reverted.IssueUID = project.UID, issue.UID
		artifact, err := embedding.NewArtifact(reverted, embedding.EmbedText(current.Title, current.Body), [][]float32{{1, 0}})
		require.NoError(t, err)
		require.Equal(t, first.Digest, artifact.Digest)
		durable, err := artifacts.RetainEmbeddingArtifact(ctx, artifact)
		require.NoError(t, err)
		require.True(t, durable)
		pending, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, pending, 1, "a peer that pruned the artifact is offered it again after its own revert")
		require.Equal(t, first.Digest, pending[0].SourceHash)
		require.NotEqual(t, first.Digest, pending[0].SourceUID)
	})

	t.Run("whole_copy_revert", func(t *testing.T) {
		// A winning repeated import replaces an issue's content in one event.
		// Two copies in a row take the content to B and back to A with no
		// ordinary edit between them. The returned content still needs its own
		// offer, because the peer pruned A when it retained B.
		project, enrollment, private := enrolledProject(t, "copy-revert-artifact-project")
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Copy reverted vectors", Author: "member"})
		require.NoError(t, err)
		first := editAndRetain(project, issue, "Content A")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		writeCtx := feddb.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "member")
		restateAndRetain := func(sequence int64, body string) embedding.EmbeddingArtifact {
			t.Helper()
			updatedAt := time.Now().Add(time.Duration(sequence) * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
			restated := dbtest.NewRemoteEvent(t, project, &issue.UID, db.RepeatedImportEventType, "member", enrollment.SpokeInstanceUID, time.Now().UnixMilli()+sequence*1000,
				jsontext.Value(`{"title":"Copy reverted vectors","body":"`+body+`","status":"open","updated_at":"`+updatedAt+`"}`))
			// A hub writes this event when it accepts the copy, so it carries
			// that moment and not an earlier one.
			restated.CreatedAt = time.Now().UTC()
			restated.ContentHash = dbtest.RemoteEventHash(t, restated)
			encoded, err := feddb.EncodeRelaySourceEvent(restated)
			require.NoError(t, err)
			envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
				Version: db.RelayProtocolVersion, BindingUID: enrollment.RelayBindingUID,
				ProjectUID: project.UID, AuthorityUID: store.InstanceUID(),
				SenderInstanceUID: enrollment.SpokeInstanceUID, ReceiverInstanceUID: store.InstanceUID(),
				Epoch: enrollment.RelayResetEpoch, Sequence: sequence, Stream: db.RelayStreamEvent,
				Path: []string{enrollment.SpokeInstanceUID}, SourceUID: restated.EventUID,
				SourceHash: restated.ContentHash, Body: encoded,
			})
			require.NoError(t, err)
			accepted, err := store.AcceptRelayDeliveries(writeCtx, enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
			require.NoError(t, err)
			require.Len(t, accepted.InsertedEvents, 1, "the whole copy is accepted as content")
			current, err := store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			require.Equal(t, body, current.Body)
			restatedIdentity := identity
			restatedIdentity.ProjectUID, restatedIdentity.IssueUID = project.UID, issue.UID
			artifact, err := embedding.NewArtifact(restatedIdentity, embedding.EmbedText(current.Title, current.Body), [][]float32{{1, 0}})
			require.NoError(t, err)
			durable, err := artifacts.RetainEmbeddingArtifact(ctx, artifact)
			require.NoError(t, err)
			require.True(t, durable)
			return artifact
		}
		restateAndRetain(1, "Content B")
		ackAll(t, ctx, enrollment, db.RelayStreamArtifact)
		reverted := restateAndRetain(2, "Content A")
		require.Equal(t, first.Digest, reverted.Digest)
		pending, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, pending, 1, "a peer that pruned the artifact is offered it again after a whole copy")
		require.Equal(t, first.Digest, pending[0].SourceHash)
		require.NotEqual(t, first.Digest, pending[0].SourceUID)
	})

	t.Run("inflight_revert", func(t *testing.T) {
		// The peer received A and B in one batch, pruned A while retaining B,
		// and has not acknowledged yet when the content reverts to A. The
		// revert must become its own offer, or the batch acknowledgement
		// clears it together with the original.
		project, enrollment, _ := enrolledProject(t, "inflight-artifact-project")
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "In-flight vectors", Author: "assistant"})
		require.NoError(t, err)
		first := editAndRetain(project, issue, "Content A")
		editAndRetain(project, issue, "Content B")
		batch, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, batch, 2)
		reverted := editAndRetain(project, issue, "Content A")
		require.Equal(t, first.Digest, reverted.Digest)
		last := batch[len(batch)-1]
		require.NoError(t, store.AckRelayDeliveries(ctx, enrollment.RelayBindingUID, last.Epoch, db.RelayStreamArtifact, last.Sequence, last.Digest))
		pending, err := store.PendingRelayDeliveries(ctx, enrollment.RelayBindingUID, db.RelayStreamArtifact, 32)
		require.NoError(t, err)
		require.Len(t, pending, 1, "the revert survives the acknowledgement of the batch that carried the original")
		require.Equal(t, first.Digest, pending[0].SourceHash)
		require.NotEqual(t, first.Digest, pending[0].SourceUID, "the revert has its own delivery identity")
		require.True(t, db.ValidRelayArtifactSourceUID(pending[0].SourceUID, first.Digest))
	})
}
