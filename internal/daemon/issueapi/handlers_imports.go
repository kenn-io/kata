package issueapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// registerImportsHandlers installs the generic normalized import endpoint.
func registerImportsHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "importIssues",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/imports",
		// Imports batch many issues (plus comments and links) into a single
		// POST. Huma's default 1 MiB cap (huma.go:1378) rejects realistic
		// migrations from beads/JIRA/etc. — a few hundred issues with
		// comments easily exceeds 1 MiB. 64 MiB covers ~25k issues at
		// typical enrichment ratios while still bounding a runaway client.
		MaxBodyBytes: 64 << 20,
	}, func(ctx context.Context, in *api.ImportRequest) (*api.ImportResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}

		items := make([]db.ImportItem, 0, len(in.Body.Items))
		for _, src := range in.Body.Items {
			item := db.ImportItem{
				ExternalID:   src.ExternalID,
				Title:        src.Title,
				Body:         src.Body,
				SourceBody:   beadsSourceBody(in.Body.Source, src.Body),
				Author:       src.Author,
				Owner:        src.Owner,
				Priority:     src.Priority,
				Status:       src.Status,
				ClosedReason: src.ClosedReason,
				CreatedAt:    src.CreatedAt,
				UpdatedAt:    src.UpdatedAt,
				ClosedAt:     src.ClosedAt,
				Labels:       src.Labels,
			}
			for _, c := range src.Comments {
				item.Comments = append(item.Comments, db.ImportComment{
					ExternalID: c.ExternalID,
					Author:     c.Author,
					Body:       c.Body,
					CreatedAt:  c.CreatedAt,
				})
			}
			for _, l := range src.Links {
				item.Links = append(item.Links, db.ImportLink{
					Type:             l.Type,
					TargetExternalID: l.TargetExternalID,
				})
			}
			items = append(items, item)
		}
		if in.Body.Source == "beads" {
			db.SetBeadsBlockers(items)
		}
		params := db.ImportBatchParams{
			ProjectID: in.ProjectID, Source: in.Body.Source, Actor: actor, Items: items,
			SourceOwnsContent:            true,
			PreserveLocalParentConflicts: in.Body.Source == "beads",
		}
		if err := requireFederatedImportClaims(ctx, cfg, params); err != nil {
			return nil, err
		}

		result, events, err := cfg.DB.ImportBatch(ctx, params)
		switch {
		case errors.Is(err, db.ErrExternalRootContentOwned):
			return nil, externalRootContentOwnedAPIError()
		case errors.Is(err, db.ErrImportValidation):
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		case errors.Is(err, db.ErrParentCycle):
			// Same code as POST /links for a cycle; the batch wrote nothing.
			return nil, api.NewError(400, "validation",
				"an imported parent link would create a parent cycle",
				"a parent link in this import points at one of its issue's descendants", nil)
		case errors.Is(err, db.ErrParentAlreadySet):
			// Same code as POST /links without replace; imports cannot replace.
			return nil, api.NewError(409, "parent_already_set",
				"an imported parent link targets an issue that already has a parent",
				"remove the issue's current parent, or leave the link out of the import", nil)
		case errors.Is(err, db.ErrFederatedReadOnly):
			return nil, httpd.FederationReadOnlyError(err)
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "issue_not_found", err.Error(), "", nil)
		case err != nil:
			return nil, httpd.InternalAPIError(err)
		}

		cfg.Publish().Events(in.ProjectID, events)

		out := &api.ImportResponse{}
		out.Body = result
		return out, nil
	})
}

var beadsDependencyLines = regexp.MustCompile(`(?m)(^beads_external_dependency: .*\n?)+\z`)

// beadsSourceBody omits the trailing dependency lines the Beads importer adds:
// they can change while the Beads issue's updated_at does not.
func beadsSourceBody(source, body string) *string {
	if source != "beads" {
		return nil
	}
	body = beadsDependencyLines.ReplaceAllString(body, "")
	return &body
}

func requireFederatedImportClaims(
	ctx context.Context,
	cfg httpd.Config,
	params db.ImportBatchParams,
) error {
	projectID, source, actor, items := params.ProjectID, params.Source, params.Actor, params.Items
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if !binding.Enabled {
		return nil
	}
	mappings, err := cfg.DB.ImportMappingsByProjectSource(ctx, projectID, source)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	links := make(map[int64][]db.ImportMapping)
	for _, m := range mappings {
		if m.ObjectType == "link" && m.IssueID != nil && m.LinkID != nil {
			links[*m.IssueID] = append(links[*m.IssueID], m)
		}
	}
	states := make(map[string]importClaimItemState, len(items))
	for _, item := range items {
		state, err := importItemFederatedClaimState(ctx, cfg.DB, params, item)
		if err != nil {
			return err
		}
		states[item.ExternalID] = state
	}
	for _, item := range items {
		state := states[item.ExternalID]
		if state.needsClaim {
			if err := requireImportClaim(ctx, cfg, state.issue, actor); err != nil {
				return err
			}
		}
		if _, reconcile := db.ImportLinkReconcileFilter(params, item, !state.mapped, state.sourceNewer, state.sourceCurrent); !reconcile {
			continue
		}
		peers, err := importItemLinkClaimPeers(ctx, cfg.DB, projectID, source, item, state, states, links[state.issue.ID])
		if err != nil {
			return err
		}
		if err := requireFederatedLinkClaims(ctx, cfg, actor, peers...); err != nil {
			return err
		}
	}
	return nil
}

// requireImportClaim refuses an import that would edit an issue which someone
// else has leased. Hubs up to 0.28.0 do not find a deleted issue, so for those
// the cached lease decides.
func requireImportClaim(ctx context.Context, cfg httpd.Config, issue db.Issue, actor string) error {
	err := claimapi.RequireFederatedIssueClaimWithRefresh(ctx, cfg, issue, actor, true)
	if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status == http.StatusNotFound && issue.DeletedAt != nil {
		return claimapi.RequireFederatedIssueClaimWithRefresh(ctx, cfg, issue, actor, false)
	}
	return err
}

type importClaimItemState struct {
	item          db.ImportItem
	issue         db.Issue
	mapped        bool
	sourceNewer   bool
	sourceCurrent bool
	needsClaim    bool // the import would edit the issue itself
	// recordedBlockers comes from the previous import, nil if none were recorded.
	recordedBlockers []string
}

func importItemFederatedClaimState(
	ctx context.Context,
	store db.Storage,
	params db.ImportBatchParams,
	item db.ImportItem,
) (importClaimItemState, error) {
	mapping, err := store.ImportMappingBySource(ctx, params.ProjectID, params.Source, "issue", item.ExternalID)
	if errors.Is(err, db.ErrNotFound) {
		return importClaimItemState{}, nil
	}
	if err != nil {
		return importClaimItemState{}, httpd.InternalAPIError(err)
	}
	if mapping.IssueID == nil {
		return importClaimItemState{}, api.NewError(404, "issue_not_found", "import issue mapping is missing issue id", "", nil)
	}
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	if errors.Is(err, db.ErrNotFound) {
		return importClaimItemState{}, api.NewError(404, "issue_not_found", err.Error(), "", nil)
	}
	if err != nil {
		return importClaimItemState{}, httpd.InternalAPIError(err)
	}
	incoming := db.SnapshotImport(params, item)
	sourceNewer := db.ImportSourceNewer(mapping, issue, item, incoming)
	var recordedBlockers []string
	if mapping.SourceSnapshot != nil {
		recordedBlockers = mapping.SourceSnapshot.BlockedBy
	}
	return importClaimItemState{
		recordedBlockers: recordedBlockers,

		item:          item,
		sourceCurrent: db.ImportSourceCurrent(mapping.SourceUpdatedAt, item.UpdatedAt),
		issue:         issue,
		mapped:        true,
		sourceNewer:   sourceNewer,
		needsClaim: sourceNewer || item.CreatedAt.Before(issue.CreatedAt) ||
			db.ImportClosesPublished(mapping, issue, item) || db.ImportPresentationTitle(mapping, issue, item, incoming),
	}, nil
}

func importItemLinkClaimPeers(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	source string,
	item db.ImportItem,
	state importClaimItemState,
	states map[string]importClaimItemState,
	mappings []db.ImportMapping,
) ([]db.Issue, error) {
	desired := make(map[string]bool, len(item.Links))
	for _, link := range item.Links {
		desired[db.ImportLinkExternalID(item.ExternalID, link)] = true
	}
	peerItem := func(target string) (db.ImportItem, bool) {
		peer := states[target]
		return peer.item, peer.sourceCurrent || peer.sourceNewer
	}
	var out []db.Issue
	for _, mapping := range mappings {
		if desired[mapping.ExternalID] || !db.ImportLinkCanPrune(source, state.sourceNewer, item.ExternalID, mapping.ExternalID, peerItem) {
			continue
		}
		link, err := store.LinkByID(ctx, *mapping.LinkID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		peerID := link.ToIssueID
		if peerID == state.issue.ID {
			peerID = link.FromIssueID
		}
		if heir, _, kept := db.ImportRelatedLinkHeir(item.ExternalID, mapping.ExternalID, peerItem); kept && states[heir].issue.ID == peerID {
			continue // The import keeps the link, because the other issue still lists it.
		}
		peer, err := store.IssueByID(ctx, peerID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out = append(out, peer)
	}
	unchanged := state.mapped && !state.sourceNewer
	changesLinks := len(out) != 0
	for _, importLink := range item.Links {
		if source == "beads" && state.mapped && importLink.Type == "blocks" {
			waiting, ok := states[importLink.TargetExternalID]
			created := ok && !waiting.mapped
			if !created && !db.ImportAddsBlock(item.ExternalID, state.sourceNewer, waiting.recordedBlockers, waiting.sourceNewer || waiting.sourceCurrent) {
				continue
			}
		} else if unchanged {
			continue
		}
		target, mapped, err := importLinkClaimTarget(ctx, store, projectID, source, importLink.TargetExternalID, states)
		if err != nil {
			return nil, err
		}
		if mapped && state.mapped {
			fromID, toID := state.issue.ID, target.ID
			if importLink.Type == "related" && fromID > toID {
				fromID, toID = toID, fromID
			}
			if _, err := store.LinkByEndpoints(ctx, fromID, toID, importLink.Type); err == nil {
				continue
			} else if !errors.Is(err, db.ErrNotFound) {
				return nil, httpd.InternalAPIError(err)
			}
		}
		changesLinks = true
		if mapped {
			out = append(out, target)
		}
	}
	if unchanged && changesLinks {
		out = append(out, state.issue)
	}
	return out, nil
}

func importLinkClaimTarget(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	source string,
	externalID string,
	states map[string]importClaimItemState,
) (db.Issue, bool, error) {
	if state, ok := states[externalID]; ok {
		return state.issue, state.mapped, nil
	}
	mapping, err := store.ImportMappingBySource(ctx, projectID, source, "issue", externalID)
	if errors.Is(err, db.ErrNotFound) {
		return db.Issue{}, false, api.NewError(404, "issue_not_found", fmt.Sprintf("import link target %q not found", externalID), "", nil)
	}
	if err != nil {
		return db.Issue{}, false, httpd.InternalAPIError(err)
	}
	if mapping.IssueID == nil {
		return db.Issue{}, false, api.NewError(404, "issue_not_found", fmt.Sprintf("import link target %q is missing issue id", externalID), "", nil)
	}
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	if errors.Is(err, db.ErrNotFound) {
		return db.Issue{}, false, api.NewError(404, "issue_not_found", fmt.Sprintf("import link target %q not found", externalID), "", nil)
	}
	if err != nil {
		return db.Issue{}, false, httpd.InternalAPIError(err)
	}
	return issue, true, nil
}
