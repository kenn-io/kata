package federationapi

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

const federationArtifactStatusLimit = 32

func addFederationEmbeddingStatus(ctx context.Context, cfg httpd.Config, body *api.FederationStatusBody) error {
	state := cfg.Search()
	for i := range body.Statuses {
		project, err := cfg.DB.ProjectByUID(ctx, body.Statuses[i].ProjectUID)
		if err != nil {
			return httpd.InternalAPIError(err)
		}
		status, err := federationEmbeddingStatus(ctx, cfg, state, project)
		if err != nil {
			return httpd.InternalAPIError(err)
		}
		body.Statuses[i].Embedding = status
	}
	return nil
}

func federationEmbeddingStatus(ctx context.Context, cfg httpd.Config, state httpd.SearchState, project db.Project) (*api.FederationEmbeddingStatus, error) {
	if !db.ProjectAttributionVisible(ctx, project.UID) {
		return nil, db.ErrNotFound
	}
	status := &api.FederationEmbeddingStatus{State: "unconfigured", ArtifactLimit: federationArtifactStatusLimit, Artifacts: []api.FederationEmbeddingArtifactStatus{}}
	producer, err := db.ProjectEmbeddingProducerFromMetadata(project.Metadata)
	if err != nil {
		status.State = "rejected"
		// A selection made before this daemon's recipe version changed no
		// longer validates; this daemon still needs a new root selection.
		if db.ProjectEmbeddingProducerInstance(project.Metadata) == cfg.DB.InstanceUID() {
			status.Reason = "producer_recipe_changed"
		}
		return status, nil
	}
	status.Producer = producer
	if producer != nil {
		status.State = "waiting"
	}
	if project.DeletedAt != nil {
		status.State = "inactive"
		return status, nil
	}
	artifacts, ok := cfg.DB.(db.EmbeddingArtifactStorage)
	if !ok {
		return status, nil
	}
	manifests, err := artifacts.EmbeddingArtifactManifests(ctx, project.UID, federationArtifactStatusLimit)
	if err != nil {
		return nil, err
	}
	status.Limited = len(manifests) == federationArtifactStatusLimit
	var localRecipe *embedding.ArtifactIdentity
	if state.Embedder != nil {
		recipe, err := state.Embedder.ArtifactIdentity("", "", "")
		if err != nil {
			return nil, err
		}
		localRecipe = &recipe
	}
	if producer != nil && localRecipe != nil && producer.ProducerInstanceUID == cfg.DB.InstanceUID() {
		configured := *localRecipe
		configured.ProjectUID, configured.IssueUID, configured.InputHash, configured.ProducerInstanceUID = "", "", "", ""
		if producer.Recipe != configured {
			status.Reason = "producer_recipe_changed"
		}
	}
	// A failure belongs to the selection it was observed under. Another
	// producer, or a newer selection, makes it obsolete.
	if status.Reason == "" && producer != nil && producer.ProducerInstanceUID == cfg.DB.InstanceUID() && state.ReconcilerHealth != nil {
		if failure, ok := state.ReconcilerHealth().ProducerErrors[project.UID]; ok && failure.Message != "" && failure.Producer == *producer {
			status.Reason, status.LastError = "producer_unavailable", failure.Message
		}
	}
	inputHashes := make(map[string]string)
	healthy := make(map[string]bool)
	firstHealthy := ""
	for _, manifest := range manifests {
		issue, err := cfg.DB.IssueByUID(ctx, manifest.IssueUID, db.IncludeDeletedNo)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != project.ID {
			continue
		}
		inputHash := embedding.ArtifactInputHash(embedding.EmbedText(issue.Title, issue.Body))
		inputHashes[manifest.IssueUID] = inputHash
		artifact := classifyEmbeddingArtifact(cfg.DB.InstanceUID(), state, localRecipe, inputHash, manifest)
		status.Artifacts = append(status.Artifacts, artifact)
		if artifact.State == "generated" || artifact.State == "reused" {
			healthy[artifact.IssueUID] = true
			if firstHealthy == "" {
				firstHealthy = artifact.State
			}
		}
	}
	for _, artifact := range status.Artifacts {
		if !healthy[artifact.IssueUID] && status.Limited && localRecipe != nil && state.VectorIndex != nil {
			identity := *localRecipe
			identity.ProjectUID, identity.IssueUID, identity.InputHash = project.UID, artifact.IssueUID, inputHashes[artifact.IssueUID]
			for candidate, err := range artifacts.EmbeddingArtifactCandidates(ctx, identity) {
				if err != nil {
					return nil, err
				}
				state := classifyEmbeddingArtifact(cfg.DB.InstanceUID(), state, localRecipe, identity.InputHash, candidate).State
				if state == "generated" || state == "reused" {
					healthy[artifact.IssueUID] = true
					if firstHealthy == "" {
						firstHealthy = state
					}
					break
				}
			}
		}
		if !healthy[artifact.IssueUID] {
			status.State = artifact.State
			return status, nil
		}
	}
	if firstHealthy != "" {
		status.State = firstHealthy
		if status.Limited {
			status.State = "limited"
		}
	}
	return status, nil
}

func classifyEmbeddingArtifact(instanceUID string, state httpd.SearchState, localRecipe *embedding.ArtifactIdentity, inputHash string, manifest embedding.ArtifactManifest) api.FederationEmbeddingArtifactStatus {
	artifact := api.FederationEmbeddingArtifactStatus{IssueUID: manifest.IssueUID, Digest: manifest.Digest, State: "reused"}
	if manifest.ProducerInstanceUID == instanceUID {
		artifact.State = "generated"
	}
	matchesRecipe := false
	if localRecipe != nil {
		received, expected := manifest.ArtifactIdentity, *localRecipe
		received.ProjectUID, received.IssueUID, received.InputHash, received.ProducerInstanceUID = "", "", "", ""
		expected.ProjectUID, expected.IssueUID, expected.InputHash, expected.ProducerInstanceUID = "", "", "", ""
		matchesRecipe = received == expected
	}
	switch {
	case manifest.InputHash != inputHash:
		artifact.State, artifact.Reason = "incompatible", "input_changed"
	case state.VectorIndex == nil || state.Embedder == nil || !state.VectorIndex.ArtifactDimensionsSupported(manifest.Dimensions):
		artifact.State, artifact.Reason = "stored_unindexed", "index_unavailable"
	case !matchesRecipe:
		artifact.State, artifact.Reason = "incompatible", "recipe_mismatch"
	case state.VectorIndex.ArtifactRejected(manifest.Digest):
		artifact.State, artifact.Reason = "incompatible", "invalid_artifact"
	}
	return artifact
}
