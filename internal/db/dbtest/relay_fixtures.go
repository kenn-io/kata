package dbtest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/uid"
)

// RunEmbeddingArtifactStorage exercises embedding artifact storage on the supplied native store.
// R7: only complete validated durable portable bytes establish an exact hit.
// Index compatibility and another digest for the same input never replace it.
func RunEmbeddingArtifactStorage(t *testing.T, store db.Storage) {
	ctx := t.Context()
	artifacts, ok := store.(db.EmbeddingArtifactStorage)
	require.True(t, ok, "native portable artifact storage is required")
	project, err := store.CreateProject(ctx, "artifact-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Portable vectors", Body: strings.Repeat("界", 2100), Author: "assistant"})
	require.NoError(t, err)
	input := embedding.EmbedText(issue.Title, issue.Body)
	client, err := embedding.New(embedding.Config{BaseURL: "https://embedder.example", Model: "example-model", Dims: 2})
	require.NoError(t, err)
	identity, err := client.ArtifactIdentity(project.UID, issue.UID, store.InstanceUID())
	require.NoError(t, err)
	artifact, err := embedding.NewArtifact(identity, input, [][]float32{{1, 0}, {0, 1}})
	require.NoError(t, err)
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
	require.ErrorIs(t, err, db.ErrNotFound)
	durable, err := artifacts.RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	require.True(t, durable)
	retained, err := artifacts.StoredEmbeddingArtifact(ctx, project.UID, artifact.Digest)
	require.NoError(t, err)
	require.Equal(t, artifact, retained)
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, artifact)
	require.NoError(t, err)
	require.True(t, durable, "lost reply retries find the same committed bytes")
	manifests, err := artifacts.EmbeddingArtifactManifests(ctx, project.UID, 10)
	require.NoError(t, err)
	require.Equal(t, []embedding.ArtifactManifest{artifact.Manifest()}, manifests)
	anonymous := db.WithAuthorizedProjects(ctx, []string{project.UID})
	anonymous = db.WithAdditionalTransactionFence(anonymous, store.ProjectAccessTransactionFence("", []string{project.UID}))
	manifests, err = artifacts.EmbeddingArtifactManifests(anonymous, project.UID, 10)
	require.NoError(t, err)
	require.Equal(t, []embedding.ArtifactManifest{artifact.Manifest()}, manifests)
	raw, err := json.Marshal(manifests)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "vector_bytes\"")
	alternate, err := embedding.NewArtifact(identity, input, [][]float32{{0, 1}, {1, 0}})
	require.NoError(t, err)
	require.NotEqual(t, artifact.Digest, alternate.Digest)
	_, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, alternate.Digest)
	require.ErrorIs(t, err, db.ErrNotFound, "same compatible recipe/input with different exact bytes is a miss")
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, alternate)
	require.NoError(t, err)
	require.True(t, durable)
	candidateIdentity := identity
	candidateIdentity.InputHash = artifact.InputHash
	var candidates []embedding.ArtifactManifest
	for candidate, err := range artifacts.EmbeddingArtifactCandidates(ctx, candidateIdentity) {
		require.NoError(t, err)
		candidates = append(candidates, candidate)
	}
	require.ElementsMatch(t, []embedding.ArtifactManifest{artifact.Manifest(), alternate.Manifest()}, candidates)
	for candidate, err := range artifacts.EmbeddingArtifactCandidates(ctx, candidateIdentity) {
		require.NoError(t, err)
		require.NotEmpty(t, candidate.Digest)
		break
	}
	for _, change := range []func(*embedding.ArtifactIdentity){
		func(i *embedding.ArtifactIdentity) { i.ProjectUID = "00000000000000000000000001" },
		func(i *embedding.ArtifactIdentity) { i.IssueUID = "00000000000000000000000002" },
		func(i *embedding.ArtifactIdentity) { i.InputHash = strings.Repeat("0", 64) },
		func(i *embedding.ArtifactIdentity) { i.RecipeFingerprint = strings.Repeat("0", 64) },
	} {
		query := candidateIdentity
		change(&query)
		for _, err := range artifacts.EmbeddingArtifactCandidates(ctx, query) {
			require.NoError(t, err)
			t.Fatal("unexpected candidate")
		}
	}
	bad := artifact
	bad.Chunks = bad.Chunks[:1]
	_, err = artifacts.RetainEmbeddingArtifact(ctx, bad)
	require.Error(t, err)
	hidden := db.WithAuthorizedProjects(ctx, []string{})
	_, err = artifacts.StoredEmbeddingArtifact(hidden, project.UID, artifact.Digest)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = artifacts.EmbeddingArtifactManifests(hidden, project.UID, 10)
	require.ErrorIs(t, err, db.ErrNotFound)
	for _, err := range artifacts.EmbeddingArtifactCandidates(hidden, candidateIdentity) {
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	_, err = artifacts.RetainEmbeddingArtifact(hidden, artifact)
	require.ErrorIs(t, err, db.ErrNotFound)
	// Vectors above PostgreSQL's halfvec storage limit remain portable.
	wideClient, err := embedding.New(embedding.Config{BaseURL: "https://embedder.example", Model: "example-model", Dims: 16_001})
	require.NoError(t, err)
	identity, err = wideClient.ArtifactIdentity(project.UID, issue.UID, store.InstanceUID())
	require.NoError(t, err)
	vectors := [][]float32{make([]float32, identity.Dimensions), make([]float32, identity.Dimensions)}
	large, err := embedding.NewArtifact(identity, input, vectors)
	require.NoError(t, err)
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, large)
	require.NoError(t, err)
	require.True(t, durable)
	retained, err = artifacts.StoredEmbeddingArtifact(ctx, project.UID, large.Digest)
	require.NoError(t, err)
	require.Equal(t, large, retained)

	// Project merge rekeys retained bytes without regenerating stale vectors.
	source, err := store.CreateProject(ctx, "artifact-merge-source")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "artifact-merge-target")
	require.NoError(t, err)
	mergeIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Before merge", Author: "member"})
	require.NoError(t, err)
	mergeIdentity := embedding.ArtifactIdentity{ProjectUID: source.UID, IssueUID: mergeIssue.UID, ProducerInstanceUID: store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("b", 64)}
	stale, err := embedding.NewArtifact(mergeIdentity, embedding.EmbedText(mergeIssue.Title, mergeIssue.Body), [][]float32{{0.25, 0.75}})
	require.NoError(t, err)
	durable, err = artifacts.RetainEmbeddingArtifact(ctx, stale)
	require.NoError(t, err)
	require.True(t, durable)
	changedTitle := "After merge"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: mergeIssue.ID, Title: &changedTitle, Actor: "member"})
	require.NoError(t, err)
	rebound, err := embedding.RebindArtifactProject(stale, target.UID)
	require.NoError(t, err)
	require.NotEqual(t, stale.Digest, rebound.Digest, "project identity is part of the artifact digest")
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: source.ID, TargetProjectID: target.ID, Actor: "member"})
	require.NoError(t, err)
	retained, err = artifacts.StoredEmbeddingArtifact(ctx, target.UID, rebound.Digest)
	require.NoError(t, err, "merge must preserve even stale original portable vectors")
	require.Equal(t, rebound, retained)
	require.Equal(t, stale.Chunks[0].VectorBytes, retained.Chunks[0].VectorBytes, "rekeying keeps the original float32 bytes")
	manifests, err = artifacts.EmbeddingArtifactManifests(ctx, target.UID, 10)
	require.NoError(t, err)
	require.Equal(t, []embedding.ArtifactManifest{rebound.Manifest()}, manifests)
}

// RelayLinkBoundaryFixture has a root hub project, a sibling, a pinned root key,
// and a parent credential for relay grants.
type RelayLinkBoundaryFixture struct {
	Project, Sibling db.Project
	ParentTokenID    int64
	Signer           db.RootAttributionSigner
}

// NewRelayLinkBoundaryFixture creates a shared project and a sibling. The sibling
// is shared only when shared is true.
func NewRelayLinkBoundaryFixture(t *testing.T, store db.Storage, name string, shared ...bool) RelayLinkBoundaryFixture {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, name)
	require.NoError(t, err)
	sibling, err := store.CreateProject(ctx, name+"-sibling")
	require.NoError(t, err)
	for _, p := range []db.Project{project, sibling} {
		_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleHub, HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: p.ID == project.ID || len(shared) > 0 && shared[0]})
		require.NoError(t, err)
	}
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: name + "-parent-test-token", Actor: "relay-member", AdminActor: "admin"})
	require.NoError(t, err)
	return RelayLinkBoundaryFixture{Project: project, Sibling: sibling, ParentTokenID: parent.ID, Signer: db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}}
}

// DrainRelayGrant acknowledges every pending delivery on every stream for a
// grant in its current epoch, leaving it fully synchronized.
func DrainRelayGrant(t *testing.T, store db.Storage, bindingUID string, epoch int64) {
	t.Helper()
	ctx := t.Context()
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt, db.RelayStreamArtifact} {
		for {
			items, err := store.PendingRelayDeliveries(ctx, bindingUID, stream, 100)
			require.NoError(t, err)
			if len(items) == 0 {
				break
			}
			last := items[len(items)-1]
			require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, epoch, stream, last.Sequence, last.Digest))
		}
	}
}

// RelayStateForBinding returns every exported outbox, inbox and cursor record
// that belongs to one relay binding.
func RelayStateForBinding(t *testing.T, store db.Storage, bindingUID string) []db.ImportRecord {
	t.Helper()
	records := []db.ImportRecord{}
	for record, err := range store.ExportRelayState(t.Context()) {
		require.NoError(t, err)
		switch value := record.(type) {
		case *db.RelayOutboxExport:
			if value.BindingUID == bindingUID {
				records = append(records, record)
			}
		case *db.RelayInboxExport:
			if value.BindingUID == bindingUID {
				records = append(records, record)
			}
		case *db.RelayCursorExport:
			if value.BindingUID == bindingUID {
				records = append(records, record)
			}
		}
	}
	return records
}

// RelaySharedAccessFixture is one native root and its common-audience pair.
type RelaySharedAccessFixture struct {
	Projects [2]db.Project
	Issues   [2]db.Issue
	Grant    db.CreatedFederationEnrollment
	Team     db.Team
	Signer   db.RootAttributionSigner
}

// NewRelaySharedAccessFixture enrolls the same native pair for storage and
// relay tests, keeping the initial regression at native admission.
func NewRelaySharedAccessFixture(t *testing.T, store db.Storage) RelaySharedAccessFixture {
	t.Helper()

	ctx := t.Context()
	team, _, err := store.CreateTeam(ctx, "shared-audience", "admin")
	require.NoError(t, err)
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		Actor: "member", AdminActor: "admin", TeamUIDs: []string{team.UID},
		PlaintextToken: "shared-audience-parent-test-token",
	})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	var projects [2]db.Project
	var issues [2]db.Issue
	for i, name := range []string{"first-shared-project", "second-shared-project"} {
		projects[i], err = store.CreateProject(ctx, name)
		require.NoError(t, err)
		project := projects[i]
		policy, err := store.ProjectAccessPolicy(ctx, project.UID)
		require.NoError(t, err)
		policy.Visibility, policy.TeamUIDs = "teams", []string{team.UID}
		_, _, err = store.SetProjectAccessPolicy(ctx, policy, "admin")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID,
			Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID,
			AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		issues[i], _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID,
			Author: "member", Title: "Shared endpoint"})
		require.NoError(t, err)
	}
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: issues[0].ID,
		ToIssueID: issues[1].ID, Type: "blocks", Author: "member"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: issues[0].ID, Actor: "member",
			FromUID: issues[0].UID, ToUID: issues[1].UID, FromShortID: issues[0].ShortID, ToShortID: issues[1].ShortID})
	require.NoError(t, err)
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: projects[0].ID,
		ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006",
		ProtocolVersion: db.RelayProtocolVersion, Token: "first-shared-relay-test-token"})
	require.NoError(t, err)

	return RelaySharedAccessFixture{Projects: projects, Issues: issues, Grant: grant, Team: team, Signer: db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}}
}

// RelayedIssueCreation is a relay delivery of one labeled issue creation and
// one comment on it, accepted by a root hub in a single batch.
type RelayedIssueCreation struct {
	Project  db.Project
	IssueUID string
	Accepted db.RelayAcceptance
}

// AcceptRelayedIssueCreation enrolls a relay peer on a fresh root hub project
// and accepts a batch that creates a labeled issue and comments on it.
func AcceptRelayedIssueCreation(t *testing.T, store db.Storage) RelayedIssueCreation {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "relay-hook-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "relay-hook-parent-test-token", Actor: "relay-member", AdminActor: "admin"})
	require.NoError(t, err)
	peer, err := uid.New()
	require.NoError(t, err)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "relay-hook-relay-test-token"})
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	commentUID, err := uid.New()
	require.NoError(t, err)
	created := NewRemoteEvent(t, project, &issueUID, "issue.created", "relay-member", peer, 500, IssueDocument(t, issueUID, jsontext.Value(`{"uid":"`+issueUID+`","title":"Relayed hook issue","body":"","author":"relay-member","status":"open","metadata":{},"labels":["relayed"],"created_at":"2026-05-23T12:00:00.000Z"}`)))
	commented := NewRemoteEvent(t, project, &issueUID, "issue.commented", "relay-member", peer, 501, jsontext.Value(`{"comment_uid":"`+commentUID+`","author":"relay-member","body":"Relayed comment","created_at":"2026-05-23T12:01:00.000Z"}`))
	envelopes := []db.RelayEnvelope{}
	for sequence, event := range []db.RemoteEvent{created, commented} {
		body, err := feddb.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch, Sequence: int64(sequence + 1), Stream: db.RelayStreamEvent, Path: []string{peer}, SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body})
		require.NoError(t, err)
		envelopes = append(envelopes, envelope)
	}
	writeCtx := feddb.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "relay-member")
	accepted, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: envelopes})
	require.NoError(t, err)
	return RelayedIssueCreation{Project: project, IssueUID: issueUID, Accepted: accepted}
}
