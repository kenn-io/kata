package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/uid"
	kitvec "go.kenn.io/kit/vector"
)

const (
	uiSnapshotLimitDefault   = 0
	uiSnapshotLimitMax       = 1000
	uiReferencesLimitDefault = 100
	uiReferencesLimitMax     = 200
	// uiMeaningMatchLimit is `kata search`'s default --limit.
	uiMeaningMatchLimit = 20
)

type normalizedUISnapshotIntent struct {
	View               string   `json:"view"`
	ProjectUID         string   `json:"project_uid,omitempty"`
	Statuses           []string `json:"statuses,omitempty"`
	Owners             []string `json:"owners,omitempty"`
	Labels             []string `json:"labels,omitempty"`
	Relationships      []string `json:"relationships,omitempty"`
	Text               string   `json:"text,omitempty"`
	SelectedIssueUID   string   `json:"selected_issue_uid,omitempty"`
	IncludeGraph       bool     `json:"include_graph"`
	IncludeHistory     bool     `json:"include_history"`
	IncludeDescendants bool     `json:"include_descendants,omitzero"`
	LocalDate          string   `json:"local_date,omitempty"`
	TimeZone           string   `json:"time_zone,omitempty"`
	ReadyAt            string   `json:"ready_at,omitempty"`
	DefaultTimezone    string   `json:"default_timezone,omitempty"`
	Limit              int      `json:"limit"`
	ClosedLimit        int      `json:"closed_limit,omitempty"`
	ProjectAccessActor string   `json:"project_access_actor,omitempty"`
	ProjectAccessEpoch int64    `json:"project_access_epoch,omitempty"`
	ProjectAccessUIDs  []string `json:"project_access_uids,omitempty"`
	ScopeProjectUID    string   `json:"scope_project_uid,omitempty"`
	ScopeRootIssueUID  string   `json:"scope_root_issue_uid,omitempty"`
	// SearchByMeaning keeps results that hold meaning matches away from
	// principals who only get word matches.
	SearchByMeaning bool `json:"search_by_meaning,omitempty"`
}

func (in normalizedUISnapshotIntent) storeQuery() db.UISnapshotQuery {
	query := db.UISnapshotQuery{
		View: in.View, ProjectUID: in.ProjectUID,
		Statuses:      append([]string(nil), in.Statuses...),
		Owners:        append([]string(nil), in.Owners...),
		Labels:        append([]string(nil), in.Labels...),
		Relationships: append([]string(nil), in.Relationships...),
		Text:          in.Text, SelectedIssueUID: in.SelectedIssueUID,
		IncludeGraph: in.IncludeGraph, IncludeHistory: in.IncludeHistory,
		IncludeDescendants: in.IncludeDescendants,
		LocalDate:          in.LocalDate, TimeZone: in.TimeZone, ReadyAt: in.ReadyAt,
		DefaultTimezone: in.DefaultTimezone, Limit: in.Limit, ClosedLimit: in.ClosedLimit,
	}
	if len(in.Statuses) == 1 {
		query.Status = in.Statuses[0]
	}
	if len(in.Owners) == 1 {
		query.Owner = in.Owners[0]
	}
	if len(in.Labels) == 1 {
		query.Label = in.Labels[0]
	}
	return query
}

type normalizedUIReferencesIntent struct {
	Query      string   `json:"query,omitempty"`
	ProjectUID string   `json:"project_uid,omitempty"`
	IssueUIDs  []string `json:"issue_uids,omitempty"`
	Limit      int      `json:"limit"`
}

type uiPolicy struct {
	AnyEnabledSpoke    bool               `json:"any_enabled_spoke"`
	Capabilities       api.UICapabilities `json:"capabilities"`
	Origin             string             `json:"origin"`
	OriginStable       bool               `json:"origin_stable"`
	ProjectAccessActor string             `json:"project_access_actor,omitempty"`
	ProjectAccessEpoch int64              `json:"project_access_epoch,omitempty"`
	HistoryTargets     []string           `json:"history_targets,omitempty"`
	historyService     *agentsview.Service
}

type uiETagBasis struct {
	ContractVersion string   `json:"contract_version"`
	Intent          any      `json:"intent"`
	Cursor          int64    `json:"cursor"`
	Policy          uiPolicy `json:"policy"`
}

func registerUIHandlers(humaAPI huma.API, cfg ServerConfig) {
	registerUIFoldersHandler(humaAPI)
	authorityCache := newUISnapshotAuthorityCache()
	enrichmentCache := newUISnapshotEnrichmentCache()
	huma.Register(humaAPI, huma.Operation{
		OperationID: "resolveUIIssueReference",
		Method:      http.MethodGet,
		Path:        "/api/v1/ui/issue-reference",
		Summary:     "Resolve an active issue to its browser route identity",
	}, func(ctx context.Context, in *api.UIIssueReferenceRequest) (*api.UIIssueReferenceResponse, error) {
		projectID, scopeID, referenceProjectID := in.ProjectID, int64(0), int64(0)
		ref := in.Ref
		if projectID == 0 {
			var err error
			scopeID, err = uiReferenceProjects(ctx, cfg.DB, in.Project)
			if err != nil {
				return nil, hideMissingProject(ctx, err)
			}
			issue, err := resolveLinkTargetRef(ctx, cfg.DB, scopeID, ref, db.IncludeDeletedNo)
			if err != nil {
				return nil, hideMissingProject(ctx, err)
			}
			parsed, _ := shortid.Parse(ref)
			if parsed.Project != "" {
				project, err := cfg.DB.ProjectByNameIncludingArchived(ctx, parsed.Project)
				if err != nil {
					if errors.Is(err, db.ErrNotFound) {
						return nil, hideMissingProject(ctx, api.NewError(http.StatusNotFound, "issue_not_found", "issue not found", "", nil))
					}
					return nil, internalAPIError(err)
				}
				referenceProjectID = project.ID
			}
			projectID, ref = issue.ProjectID, issue.UID
		}
		ctx, err := authorizeHostProjectScope(ctx, []int64{scopeID, referenceProjectID, projectID}, nil, false)
		if err != nil {
			return nil, err
		}
		out := &api.UIIssueReferenceResponse{}
		if scopeID != 0 {
			scope, err := activeProjectByID(ctx, cfg.DB, scopeID)
			if err != nil {
				return nil, hideMissingProject(ctx, err)
			}
			out.Body.ScopeProjectUID = scope.UID
		}
		issue, err := activeIssueByRef(ctx, cfg.DB, projectID, ref, db.IncludeDeletedNo)
		if err != nil {
			if in.ProjectID == 0 {
				err = hideMissingProject(ctx, err)
			}
			return nil, err
		}
		out.Body.Issue.UID = issue.UID
		out.Body.Issue.ProjectUID = issue.ProjectUID
		return out, nil
	})

	snapshotOperation := huma.Operation{
		OperationID: "readUISnapshot",
		Method:      http.MethodGet,
		Path:        "/api/v1/ui/snapshot",
		Summary:     "Read a coherent browser snapshot",
		Description: "Returns 304 without projection reads when If-None-Match matches the current durable cursor, normalized intent, and effective capabilities.",
		Responses: map[string]*huma.Response{
			"304": {Description: "Snapshot unchanged"},
		},
	}
	huma.Register(humaAPI, snapshotOperation,
		func(ctx context.Context, in *api.UISnapshotRequest) (*api.UISnapshotResponse, error) {
			if cfg.UIStore == nil {
				return nil, api.NewError(http.StatusServiceUnavailable, "ui_unavailable", "UI read store is unavailable", "", nil)
			}
			intent, err := normalizeUISnapshotIntent(in)
			if err != nil {
				return nil, err
			}
			if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
				intent.ProjectAccessActor = decision.Actor
				intent.ProjectAccessEpoch = decision.PolicyRevision
				intent.ProjectAccessUIDs = slices.Clone(decision.ProjectUIDs)
			}
			intent.ReadyAt = effectiveUIReadyAt(intent.Statuses, cfg.UIClock)
			intent.DefaultTimezone = cfg.defaultTimezone()
			if err := normalizeIssueScopeForUISnapshot(ctx, &intent); err != nil {
				return nil, err
			}
			policy, err := loadUIPolicy(ctx, cfg)
			if err != nil {
				return nil, internalAPIError(err)
			}
			if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
				policy.ProjectAccessActor = decision.Actor
				policy.ProjectAccessEpoch = decision.PolicyRevision
			}
			if intent.IncludeHistory && intent.SelectedIssueUID != "" {
				policy.HistoryTargets = cfg.AgentsView.HistoryTargets()
				policy.historyService = cfg.AgentsView
			}
			intent.SearchByMeaning = intent.Text != "" && policy.Capabilities.SearchByMeaning
			var observedCursor *int64
			// Indexing changes which tasks match by meaning without moving the
			// cursor, so those searches are never revalidated or cached.
			if in.IfNoneMatch != "" && !intent.SearchByMeaning {
				started := time.Now()
				cursor, err := cfg.UIStore.UIEventCursor(ctx)
				recordSnapshotPhase(ctx, "cursor", started)
				if err != nil {
					return nil, internalAPIError(err)
				}
				validator, err := makeUIETag(intent, cursor, policy)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if matchesStrongETag(in.IfNoneMatch, validator) {
					return &api.UISnapshotResponse{Status: http.StatusNotModified, ETag: validator}, nil
				}
				observedCursor = &cursor
			}
			_, scopedIssueIDs, err := applyIssueScopeToUISnapshot(ctx, cfg.DB, &intent)
			if err != nil {
				return nil, err
			}

			authorityKey, err := uiSnapshotAuthorityKey(intent)
			if err != nil {
				return nil, internalAPIError(err)
			}
			cachedAuthority := db.UISnapshotData{}
			var authorityDependencies, enrichmentDependencies []int64
			authorityCached := false
			// Scoped snapshots intentionally bypass shared response caches. The
			// query candidate set is the authority boundary; keeping its result
			// request-local prevents a future cache-key cleanup from widening or
			// narrowing one subtree with another principal's materialized data.
			if scopedIssueIDs == nil {
				cachedAuthority, _, authorityDependencies, authorityCached = authorityCache.get(authorityKey)
			}
			// A limited global build holds the newest rows across every project,
			// so only an unlimited one can stand in for a project's collection.
			// Its descendants hang below every project's rows, so a build with
			// descendants cannot either.
			if scopedIssueIDs == nil && !authorityCached && intent.ProjectUID != "" &&
				intent.Limit == 0 && intent.ClosedLimit == 0 && !intent.IncludeDescendants {
				globalIntent := intent
				globalIntent.ProjectUID = ""
				globalKey, keyErr := uiSnapshotAuthorityKey(globalIntent)
				if keyErr != nil {
					return nil, internalAPIError(keyErr)
				}
				// The project view keeps the global build's dependencies: a
				// superset only withholds more, never less.
				if globalAuthority, _, dependencies, ok := authorityCache.get(globalKey); ok {
					cachedAuthority = projectUISnapshotAuthority(globalAuthority, intent.ProjectUID)
					authorityDependencies = dependencies
					authorityCached = true
					authorityCache.put(authorityKey, cachedAuthority, nil, authorityDependencies)
				}
			}
			enrichmentKey, err := uiSnapshotKey(intent)
			if err != nil {
				return nil, internalAPIError(err)
			}
			cachedEnrichment := db.UISnapshotData{}
			var cachedCloseEvent *db.Event
			enrichmentCached := false
			if scopedIssueIDs == nil {
				cachedEnrichment, cachedCloseEvent, enrichmentDependencies, enrichmentCached = enrichmentCache.get(enrichmentKey)
			}
			cachedResponse := db.UISnapshotData{}
			var cachedDependencies []int64
			responseCached := false
			if authorityCached && !uiSnapshotHasEnrichment(intent) {
				cachedResponse = cachedAuthority
				cachedDependencies = authorityDependencies
				responseCached = true
			} else if authorityCached && enrichmentCached &&
				cachedAuthority.Cursor == cachedEnrichment.Cursor {
				cachedResponse = cachedEnrichment
				mergeUISnapshotAuthority(&cachedResponse, cachedAuthority)
				cachedDependencies = slices.Concat(authorityDependencies, enrichmentDependencies)
				responseCached = true
			}
			if responseCached {
				if observedCursor == nil {
					started := time.Now()
					cursor, err := cfg.UIStore.UIEventCursor(ctx)
					recordSnapshotPhase(ctx, "cursor", started)
					if err != nil {
						return nil, internalAPIError(err)
					}
					observedCursor = &cursor
				}
				if *observedCursor == cachedAuthority.Cursor {
					validator, err := makeUIETag(intent, cachedResponse.Cursor, policy)
					if err != nil {
						return nil, internalAPIError(err)
					}
					recordUISnapshotDependencies(ctx, cachedDependencies)
					out, err := snapshotResponse(ctx, cachedResponse, intent, policy, validator)
					if err == nil && out.Body.Selected != nil {
						out.Body.Selected.EffectiveCloseEvent = cachedCloseEvent
					}
					return out, err
				}
			}
			query := intent.storeQuery()
			query.AllowedIssueIDs = scopedIssueIDs
			query.IssueScope = issueScopeFromContext(ctx)
			if authorityCached {
				cursor := cachedAuthority.Cursor
				query.ReuseAuthorityCursor = &cursor
			}
			if intent.SearchByMeaning {
				// A failed meaning search leaves this response with word
				// matches only.
				ids, err := uiMeaningMatches(ctx, cfg, query)
				if err != nil {
					cfg.logger().WarnContext(ctx, "meaning search failed; showing word matches", "err", err)
				} else {
					query.TextMatchIDs = ids
				}
			}
			// The build records into its own registry so the cache can keep the
			// exact dependency set beside the parts it stores.
			buildCtx := db.WithExposedIssues(ctx)
			started := time.Now()
			data, err := cfg.UIStore.ReadUISnapshot(buildCtx, query)
			recordSnapshotPhase(ctx, "store", started)
			if err != nil {
				return nil, internalAPIError(err)
			}
			authorityReused := data.AuthorityReused
			if authorityReused {
				mergeUISnapshotAuthority(&data, cachedAuthority)
			}
			if scopedIssueIDs != nil {
				if err := filterScopedUISnapshot(ctx, cfg.DB, &data, scopedIssueIDs, intent.ScopeProjectUID); err != nil {
					return nil, internalAPIError(err)
				}
			}
			validator, err := makeUIETag(intent, data.Cursor, policy)
			if err != nil {
				return nil, internalAPIError(err)
			}
			out, err := snapshotResponseWithClose(buildCtx, cfg.DB, cfg.UIStore, data, intent, policy, validator)
			if err != nil {
				return nil, err
			}
			dependencies := db.ExposedIssues(buildCtx)
			if authorityReused {
				dependencies = slices.Concat(dependencies, authorityDependencies)
			}
			cacheable := scopedIssueIDs == nil && !intent.SearchByMeaning
			if cacheable && !data.AuthorityReused {
				authorityCache.put(authorityKey, data, nil, dependencies)
			}
			if cacheable && uiSnapshotHasEnrichment(intent) && (out.Body.Selected == nil || data.SelectedIssue == nil || !intent.IncludeHistory || data.SelectedIssue.Status != "closed" || out.Body.Selected.EffectiveCloseEvent != nil) {
				var closeEvent *db.Event
				if out.Body.Selected != nil {
					closeEvent = out.Body.Selected.EffectiveCloseEvent
				}
				enrichmentCache.put(enrichmentKey, data, closeEvent, dependencies)
			}
			recordUISnapshotDependencies(ctx, dependencies)
			return out, nil
		})

	referencesOperation := huma.Operation{
		OperationID: "readUIReferences",
		Method:      http.MethodGet,
		Path:        "/api/v1/ui/references",
		Summary:     "Read bounded browser reference choices",
		Responses: map[string]*huma.Response{
			"304": {Description: "References unchanged"},
		},
	}
	huma.Register(humaAPI, referencesOperation,
		func(ctx context.Context, in *api.UIReferencesRequest) (*api.UIReferencesResponse, error) {
			if cfg.UIStore == nil {
				return nil, api.NewError(http.StatusServiceUnavailable, "ui_unavailable", "UI read store is unavailable", "", nil)
			}
			intent, err := normalizeUIReferencesIntent(in)
			if err != nil {
				return nil, err
			}
			query := db.UIReferencesQuery{
				Query: intent.Query, ProjectUID: intent.ProjectUID,
				IssueUIDs: append([]string(nil), intent.IssueUIDs...), Limit: intent.Limit,
			}
			_, scopedIssueIDs, err := applyIssueScopeToUIReferences(ctx, cfg.DB, &intent, &query)
			if err != nil {
				return nil, err
			}
			query.AllowedIssueIDs = scopedIssueIDs
			query.IssueScope = issueScopeFromContext(ctx)
			if len(intent.IssueUIDs) > 0 {
				capture, err := cfg.UIStore.ReadUIReferenceHydration(ctx, query)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if !slices.Equal(capture.ResolvedUIDs, intent.IssueUIDs) {
					return nil, api.NewError(
						http.StatusNotFound, "not_found", "resource not found", "", nil,
					)
				}
				if scopedIssueIDs != nil {
					filterScopedUIReferences(&capture.References, intent.ProjectUID)
				}
				ctx, err = authorizeHostProjectScope(ctx, capture.ProjectIDs, nil, false)
				if err != nil {
					return nil, err
				}
				policy, err := loadUIPolicy(ctx, cfg)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
					policy.ProjectAccessActor = decision.Actor
					policy.ProjectAccessEpoch = decision.PolicyRevision
				}
				validator, err := makeUIETag(intent, capture.References.Cursor, policy)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if matchesStrongETag(in.IfNoneMatch, validator) {
					return &api.UIReferencesResponse{Status: http.StatusNotModified, ETag: validator}, nil
				}
				sortUIReferences(&capture.References)
				return referencesResponse(capture.References, policy, validator), nil
			}
			ctx, err = authorizeHostProjectScope(ctx, nil, nil, true)
			if err != nil {
				return nil, err
			}
			policy, err := loadUIPolicy(ctx, cfg)
			if err != nil {
				return nil, internalAPIError(err)
			}
			if decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision); decision != nil {
				policy.ProjectAccessActor = decision.Actor
				policy.ProjectAccessEpoch = decision.PolicyRevision
			}
			if in.IfNoneMatch != "" {
				cursor, err := cfg.UIStore.UIEventCursor(ctx)
				if err != nil {
					return nil, internalAPIError(err)
				}
				validator, err := makeUIETag(intent, cursor, policy)
				if err != nil {
					return nil, internalAPIError(err)
				}
				if matchesStrongETag(in.IfNoneMatch, validator) {
					return &api.UIReferencesResponse{Status: http.StatusNotModified, ETag: validator}, nil
				}
			}
			data, err := cfg.UIStore.ReadUIReferences(ctx, query)
			if err != nil {
				return nil, internalAPIError(err)
			}
			if scopedIssueIDs != nil {
				filterScopedUIReferences(&data, intent.ProjectUID)
			}
			sortUIReferences(&data)
			validator, err := makeUIETag(intent, data.Cursor, policy)
			if err != nil {
				return nil, internalAPIError(err)
			}
			return referencesResponse(data, policy, validator), nil
		})
}

// uiMeaningMatches returns issues matching the query's text by meaning when its
// words match nothing in the view, limited per project. Projects that may not be
// embedded, and projects shared directly from a hub, keep word matches only.
func uiMeaningMatches(ctx context.Context, cfg ServerConfig, query db.UISnapshotQuery) ([]int64, error) {
	text := query.Text
	// Filter before limiting, so tasks outside the view take no places.
	query.Limit, query.ClosedLimit = 0, 0
	query.SelectedIssueUID, query.IncludeGraph, query.IncludeHistory = "", false, false
	// These rows only choose candidates, so the response does not expose them.
	readCtx := db.WithoutIssueRegistries(ctx)
	view, err := cfg.UIStore.ReadUISnapshot(readCtx, query)
	if err != nil || len(view.Issues) > 0 {
		return nil, err
	}
	query.Text = ""
	if view, err = cfg.UIStore.ReadUISnapshot(readCtx, query); err != nil {
		return nil, err
	}
	candidates := make(map[int64][]int64)
	for _, issue := range view.Issues {
		candidates[issue.ProjectID] = append(candidates[issue.ProjectID], issue.ID)
	}
	projects, err := cfg.DB.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := cfg.DB.ListFederationBindings(ctx)
	if err != nil {
		return nil, err
	}
	spokes := make(map[int64]bool, len(bindings))
	for _, binding := range bindings {
		if binding.IsDirectSpoke() {
			spokes[binding.ProjectID] = true
		}
	}
	var ids []int64
	var key string
	var embedded kitvec.Vector
	for _, project := range projects {
		if spokes[project.ID] || len(candidates[project.ID]) == 0 {
			continue
		}
		if cfg.EmbeddingProjectAllowed != nil {
			allowed, err := cfg.EmbeddingProjectAllowed(ctx, project.UID)
			if err != nil {
				return nil, err
			}
			if !allowed {
				continue
			}
		}
		if embedded == nil {
			if key, embedded, err = embedSearchQuery(ctx, cfg.VectorIndex, cfg.Embedder, text); err != nil {
				return nil, err
			}
		}
		hits, _, err := searchVectorIndex(db.WithAuthorizedProjects(ctx, []string{project.UID}),
			cfg.DB, cfg.VectorIndex, key, embedded,
			hybridParams{ProjectID: project.ID, Limit: uiMeaningMatchLimit, AllowedIssueIDs: candidates[project.ID]},
			uiMeaningMatchLimit)
		if err != nil {
			return nil, err
		}
		for _, hit := range hits {
			ids = append(ids, hit.Issue.ID)
		}
	}
	return ids, nil
}

// uiReferenceProjects selects the view scope by exact name or UID, rejecting a
// value that matches two projects.
func uiReferenceProjects(ctx context.Context, store db.Storage, selector string) (int64, error) {
	notFound := api.NewError(http.StatusNotFound, "issue_not_found", "issue not found", "", nil)
	var scopeID int64
	if selector != "" {
		byName, nameErr := store.ProjectByName(ctx, selector)
		byUID, uidErr := store.ProjectByUID(ctx, selector)
		switch {
		case nameErr != nil && !errors.Is(nameErr, db.ErrNotFound):
			return 0, internalAPIError(nameErr)
		case uidErr != nil && !errors.Is(uidErr, db.ErrNotFound):
			return 0, internalAPIError(uidErr)
		case nameErr == nil && (uidErr != nil || byUID.ID == byName.ID):
			scopeID = byName.ID
		case nameErr != nil && uidErr == nil:
			scopeID = byUID.ID
		default:
			return 0, notFound
		}
	}
	return scopeID, nil
}

func applyIssueScopeToUISnapshot(
	ctx context.Context, store db.Storage, intent *normalizedUISnapshotIntent,
) (db.Project, []int64, error) {
	if err := normalizeIssueScopeForUISnapshot(ctx, intent); err != nil {
		return db.Project{}, nil, err
	}
	scope := issueScopeFromContext(ctx)
	if scope == nil {
		return db.Project{}, nil, nil
	}
	project, issueIDs, err := issueScopedMembership(ctx, store)
	if err != nil {
		return db.Project{}, nil, err
	}
	if intent.SelectedIssueUID != "" {
		issue, err := store.IssueByUID(ctx, intent.SelectedIssueUID, db.IncludeDeletedNo)
		if err != nil {
			return db.Project{}, nil, api.NewError(http.StatusNotFound, "issue_not_found", "issue not found", "", nil)
		}
		if err := authorizeIssueScopedIssue(ctx, store, issue); err != nil {
			return db.Project{}, nil, err
		}
	}
	return project, issueIDs, nil
}

// normalizeIssueScopeForUISnapshot adds the immutable grant identity to the
// request intent without reading projections. This lets conditional scoped
// requests derive their exact validator and return 304 after middleware
// revalidation plus the durable cursor read, before traversing subtree
// membership or resolving a selected issue.
func normalizeIssueScopeForUISnapshot(ctx context.Context, intent *normalizedUISnapshotIntent) error {
	scope := issueScopeFromContext(ctx)
	if scope == nil {
		return nil
	}
	if intent.ProjectUID != "" && intent.ProjectUID != scope.ProjectUID {
		return api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
	}
	intent.ProjectUID = scope.ProjectUID
	intent.ScopeProjectUID = scope.ProjectUID
	intent.ScopeRootIssueUID = scope.RootIssueUID
	return nil
}

func applyIssueScopeToUIReferences(
	ctx context.Context,
	store db.Storage,
	intent *normalizedUIReferencesIntent,
	query *db.UIReferencesQuery,
) (db.Project, []int64, error) {
	scope := issueScopeFromContext(ctx)
	if scope == nil {
		return db.Project{}, nil, nil
	}
	if intent.ProjectUID != "" && intent.ProjectUID != scope.ProjectUID {
		return db.Project{}, nil, api.NewError(http.StatusNotFound, "project_not_found", "project not found", "", nil)
	}
	project, issueIDs, err := issueScopedMembership(ctx, store)
	if err != nil {
		return db.Project{}, nil, err
	}
	intent.ProjectUID = scope.ProjectUID
	query.ProjectUID = scope.ProjectUID
	for _, issueUID := range intent.IssueUIDs {
		issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
		if err != nil {
			return db.Project{}, nil, api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
		}
		if err := authorizeIssueScopedIssue(ctx, store, issue); err != nil {
			return db.Project{}, nil, api.NewError(http.StatusNotFound, "not_found", "resource not found", "", nil)
		}
	}
	return project, issueIDs, nil
}

func filterScopedUISnapshot(
	ctx context.Context,
	store db.Storage,
	data *db.UISnapshotData,
	allowedIDs []int64,
	projectUID string,
) error {
	allowed := make(map[int64]struct{}, len(allowedIDs))
	for _, issueID := range allowedIDs {
		allowed[issueID] = struct{}{}
	}
	allowedUIDs := make(map[string]struct{}, len(allowedIDs))
	filterIssues := func(issues []db.UIIssue) []db.UIIssue {
		out := make([]db.UIIssue, 0, len(issues))
		for _, issue := range issues {
			if _, ok := allowed[issue.ID]; ok {
				out = append(out, issue)
				allowedUIDs[issue.UID] = struct{}{}
			}
		}
		return out
	}
	data.Issues = filterIssues(data.Issues)
	data.GraphIssues = filterIssues(data.GraphIssues)
	if data.SelectedIssue != nil {
		allowedUIDs[data.SelectedIssue.UID] = struct{}{}
	}
	filterLinks := func(links []db.UILink) []db.UILink {
		out := make([]db.UILink, 0, len(links))
		for _, link := range links {
			_, fromOK := allowed[link.FromIssueID]
			_, toOK := allowed[link.ToIssueID]
			if fromOK && toOK {
				out = append(out, link)
			}
		}
		return out
	}
	data.CollectionLinks = filterLinks(data.CollectionLinks)
	data.DescendantIssues = filterIssues(data.DescendantIssues)
	data.DescendantLinks = filterLinks(data.DescendantLinks)
	data.SelectedLinks = filterLinks(data.SelectedLinks)
	data.GraphLinks = filterLinks(data.GraphLinks)
	edges := make([]db.UIGraphEdge, 0, len(data.GraphEdges))
	for _, edge := range data.GraphEdges {
		_, fromOK := allowedUIDs[edge.FromUID]
		_, toOK := allowedUIDs[edge.ToUID]
		if fromOK && toOK {
			edges = append(edges, edge)
		}
	}
	data.GraphEdges = edges
	data.GraphUnresolvedRefs = []db.UIGraphUnresolvedRef{}
	data.Recurrences = []db.Recurrence{}
	projectedEvents, visibleEvents, err := projectIssueScopedEvents(ctx, store, data.History, allowed, projectUID)
	if err != nil {
		return err
	}
	history := make([]db.Event, 0, len(data.History))
	for index := range data.History {
		if visibleEvents[index] {
			history = append(history, projectedEvents[index])
		}
	}
	data.History = history
	projects := make([]db.UIProject, 0, 1)
	for _, entry := range data.Projects {
		if entry.Project.UID == projectUID {
			entry.Project.Metadata = db.JSONBlob("")
			entry.Project.CreatedAt = time.Time{}
			entry.Project.DeletedAt = nil
			entry.Stats = db.ProjectStats{}
			projects = append(projects, entry)
			break
		}
	}
	data.Projects = projects
	return nil
}

func filterScopedUIReferences(data *db.UIReferencesData, projectUID string) {
	projects := make([]db.Project, 0, 1)
	for _, project := range data.Projects {
		if project.UID == projectUID {
			project.Metadata = db.JSONBlob("")
			project.CreatedAt = time.Time{}
			project.DeletedAt = nil
			projects = append(projects, project)
			break
		}
	}
	data.Projects = projects
}

func normalizeUISnapshotIntent(in *api.UISnapshotRequest) (normalizedUISnapshotIntent, error) {
	view := strings.ToLower(strings.TrimSpace(in.View))
	if view == "" {
		view = "inbox"
	}
	projectUID, err := normalizeUIUID(in.ProjectUID, "project_uid", false)
	if err != nil {
		return normalizedUISnapshotIntent{}, err
	}
	selectedUID, err := normalizeUIUID(in.SelectedIssueUID, "selected_issue_uid", true)
	if err != nil {
		return normalizedUISnapshotIntent{}, err
	}
	limit, err := normalizeUILimit(in.Limit, uiSnapshotLimitDefault, uiSnapshotLimitMax)
	if err != nil {
		return normalizedUISnapshotIntent{}, err
	}
	closedLimit := 0
	if in.ClosedLimit.IsSet {
		closedLimit = in.ClosedLimit.Value
		if closedLimit < 1 || closedLimit > uiSnapshotLimitMax {
			return normalizedUISnapshotIntent{}, uiValidationError("closed_limit", "closed_limit must be between 1 and 1000", nil)
		}
		// These views drop rows after the query, so a closed page and its
		// count could disagree with the rows the view shows.
		if dateSensitiveUIView(view) || view == "delegated" {
			return normalizedUISnapshotIntent{}, uiValidationError("closed_limit", "closed_limit is not supported for this view", nil)
		}
	}
	localDate := strings.TrimSpace(in.LocalDate)
	timeZone := strings.TrimSpace(in.TimeZone)
	if localDate != "" {
		if parsed, err := time.Parse("2006-01-02", localDate); err != nil || parsed.Format("2006-01-02") != localDate {
			return normalizedUISnapshotIntent{}, uiValidationError("local_date", "local_date must use YYYY-MM-DD", nil)
		}
	}
	if timeZone != "" {
		if _, err := time.LoadLocation(timeZone); err != nil {
			return normalizedUISnapshotIntent{}, uiValidationError("time_zone", "time_zone must be a valid IANA timezone", nil)
		}
	}
	if dateSensitiveUIView(view) {
		if localDate == "" {
			return normalizedUISnapshotIntent{}, uiValidationError("local_date", "local_date is required for this view", nil)
		}
		if timeZone == "" {
			return normalizedUISnapshotIntent{}, uiValidationError("time_zone", "time_zone is required for this view", nil)
		}
	} else {
		localDate = ""
	}
	return normalizedUISnapshotIntent{
		View: view, ProjectUID: projectUID,
		Statuses:      normalizedUIValues(in.Status, true),
		Owners:        normalizedUIValues(in.Owner, false),
		Labels:        normalizedUIValues(in.Label, false),
		Relationships: normalizedUIValues(in.Relationship, true),
		Text:          strings.TrimSpace(in.Text), SelectedIssueUID: selectedUID,
		IncludeGraph: in.IncludeGraph, IncludeHistory: in.IncludeHistory,
		IncludeDescendants: in.IncludeDescendants,
		LocalDate:          localDate, TimeZone: timeZone, Limit: limit, ClosedLimit: closedLimit,
	}, nil
}

func normalizeUIReferencesIntent(in *api.UIReferencesRequest) (normalizedUIReferencesIntent, error) {
	projectUID, err := normalizeUIUID(in.ProjectUID, "project_uid", false)
	if err != nil {
		return normalizedUIReferencesIntent{}, err
	}
	issueUIDs := make([]string, 0, len(in.IssueUID))
	seenIssueUIDs := make(map[string]struct{}, len(in.IssueUID))
	for _, raw := range in.IssueUID {
		issueUID, err := normalizeUIUID(raw, "issue_uid", false)
		if err != nil {
			return normalizedUIReferencesIntent{}, err
		}
		if issueUID == "" {
			continue
		}
		if _, seen := seenIssueUIDs[issueUID]; seen {
			continue
		}
		seenIssueUIDs[issueUID] = struct{}{}
		issueUIDs = append(issueUIDs, issueUID)
	}
	if len(issueUIDs) > uiReferencesLimitMax {
		return normalizedUIReferencesIntent{}, uiValidationError(
			"issue_uid",
			"issue_uid accepts at most 200 distinct values",
			map[string]any{"limit": uiReferencesLimitMax},
		)
	}
	limit, err := normalizeUILimit(
		in.Limit,
		max(uiReferencesLimitDefault, len(issueUIDs)),
		uiReferencesLimitMax,
	)
	if err != nil {
		return normalizedUIReferencesIntent{}, err
	}
	sort.Strings(issueUIDs)
	return normalizedUIReferencesIntent{
		Query: strings.TrimSpace(in.Query), ProjectUID: projectUID, IssueUIDs: issueUIDs, Limit: limit,
	}, nil
}

func normalizeUIUID(raw, field string, routeReference bool) (string, error) {
	value := strings.ToUpper(strings.TrimSpace(raw))
	if value == "" {
		return "", nil
	}
	if uid.Valid(value) {
		return value, nil
	}
	data := map[string]any{"field": field}
	if routeReference {
		data["search_ref"] = raw
	}
	return "", uiValidationError(field, field+" must be a full 26-character UID", data)
}

func normalizeUILimit(raw api.OptionalInt, defaultValue, maxValue int) (int, error) {
	if !raw.IsSet {
		return defaultValue, nil
	}
	if raw.Value <= 0 {
		return 0, uiValidationError("limit", "limit must be a positive integer", nil)
	}
	return min(raw.Value, maxValue), nil
}

func normalizedUIValues(values []string, lowercase bool) []string {
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if lowercase {
			value = strings.ToLower(value)
		}
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	sort.Strings(normalized)
	return normalized
}

func dateSensitiveUIView(view string) bool {
	switch view {
	case "today", "upcoming", "deadlines":
		return true
	default:
		return false
	}
}

func effectiveUIReadyAt(statuses []string, clock func() time.Time) string {
	ready := false
	for _, status := range statuses {
		switch status {
		case "all":
			return ""
		case "ready":
			ready = true
		}
	}
	if !ready {
		return ""
	}
	if clock == nil {
		clock = time.Now
	}
	return clock().UTC().Format(time.RFC3339Nano)
}

func uiValidationError(field, message string, data map[string]any) error {
	if data == nil {
		data = map[string]any{"field": field}
	}
	return api.NewError(http.StatusBadRequest, "validation", message, "", data)
}

func loadUIPolicy(ctx context.Context, cfg ServerConfig) (uiPolicy, error) {
	anyEnabledSpoke := false
	if cfg.DB != nil {
		bindings, err := cfg.DB.ListFederationBindings(ctx)
		if err != nil {
			return uiPolicy{}, err
		}
		for _, binding := range bindings {
			if binding.Role == db.FederationRoleSpoke && binding.Enabled {
				anyEnabledSpoke = true
				break
			}
		}
	}
	return effectiveUIPolicy(ctx, cfg, anyEnabledSpoke), nil
}

func effectiveUIPolicy(ctx context.Context, cfg ServerConfig, anyEnabledSpoke bool) uiPolicy {
	policy := uiPolicy{AnyEnabledSpoke: anyEnabledSpoke, Capabilities: api.UICapabilities{
		Writable: !cfg.InsecureReadonly, Updates: "sse", ActorPolicy: "request",
	}}
	policy.Capabilities.Attachments = cfg.Docbank != nil || anyEnabledSpoke
	if cfg.WebSessions != nil {
		principal, _ := PrincipalFromContext(ctx)
		policy.Capabilities.Writable = cfg.WebSessions.CanWrite(principal)
		policy.Capabilities.Updates = cfg.WebSessions.Updates()
		policy.Origin = cfg.WebSessions.Origin()
		policy.OriginStable = cfg.WebSessions.OriginStable()
	}
	if insecureReadonlyRequest(ctx) {
		policy.Capabilities.Writable = false
		policy.Capabilities.Updates = "poll"
	}
	if principal, ok := PrincipalFromContext(ctx); ok && principal.readOnly() {
		policy.Capabilities.Writable = false
	}
	if principal, ok := PrincipalFromContext(ctx); ok && principal.Actor != "" {
		policy.Capabilities.ActorPolicy = "identity"
	}
	policy.Capabilities.AuthKind = requestAuthKind(ctx)
	policy.Capabilities.CloseRequiresEvidence = closeRequiresEvidence(ctx)
	policy.Capabilities.TokenAuditRead = tokenAuditReadAllowed(ctx)
	policy.Capabilities.AccessAdmin = !cfg.InsecureReadonly && tokenAuditReadAllowed(ctx)
	policy.Capabilities.DaemonSettings = cfg.DaemonSettings != nil && localEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions)
	if cfg.WebSessions != nil {
		principal, _ := PrincipalFromContext(ctx)
		policy.Capabilities.AccessAdmin = policy.Capabilities.AccessAdmin && cfg.WebSessions.CanAdministerAccess(principal)
	}
	if principal, ok := PrincipalFromContext(ctx); ok {
		policy.Capabilities.Account = principal.Actor
		policy.Capabilities.ExpiresAt = principal.ExpiresAt
		if principal.Scope != nil {
			policy.Capabilities.Scope = tokenScopeOut(principal.Scope)
			policy.Capabilities.AllowedActions = issueScopedAllowedActions(policy.Capabilities.Writable)
		}
		// Only this computer's own browser searches by meaning across projects.
		policy.Capabilities.SearchByMeaning = principal.Kind == PrincipalWebLocal &&
			policy.Capabilities.Writable && cfg.Embedder != nil && cfg.VectorIndex != nil &&
			cfg.EmbeddingUnavailableReason == ""
	}
	return policy
}

func makeUIETag(intent any, cursor int64, policy uiPolicy) (string, error) {
	encoded, err := json.Marshal(uiETagBasis{
		ContractVersion: api.UISnapshotContractVersion,
		Intent:          intent,
		Cursor:          cursor,
		Policy:          policy,
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return `"` + hex.EncodeToString(digest[:]) + `"`, nil
}

func matchesStrongETag(header, current string) bool {
	for value := range strings.SplitSeq(header, ",") {
		candidate := strings.TrimSpace(value)
		if candidate == "*" || (!strings.HasPrefix(candidate, "W/") && candidate == current) {
			return true
		}
	}
	return false
}

func snapshotResponseWithClose(ctx context.Context, store db.Storage, uiStore db.UIStore, data db.UISnapshotData,
	intent normalizedUISnapshotIntent, policy uiPolicy, validator string,
) (*api.UISnapshotResponse, error) {
	out, err := snapshotResponse(ctx, data, intent, policy, validator)
	if err != nil || out.Body.Selected == nil || data.SelectedIssue == nil || !intent.IncludeHistory || data.SelectedIssue.Status != "closed" {
		return out, err
	}
	event, err := effectiveIssueCloseEvent(ctx, store, data.SelectedIssue.Issue)
	if err != nil {
		return nil, internalAPIError(err)
	}
	cursor, err := uiStore.UIEventCursor(ctx)
	if err != nil {
		return nil, internalAPIError(err)
	}
	// The fold reads after the snapshot transaction. A newer cursor means it
	// may describe a close that the captured snapshot does not contain.
	if cursor == data.Cursor && event != nil {
		out.Body.Selected.EffectiveCloseEvent = event
	}
	return out, nil
}

func snapshotResponse(ctx context.Context, data db.UISnapshotData, intent normalizedUISnapshotIntent,
	policy uiPolicy, validator string,
) (*api.UISnapshotResponse, error) {
	out := &api.UISnapshotResponse{Status: http.StatusOK, ETag: validator}
	out.Body.ContractVersion = api.UISnapshotContractVersion
	out.Body.Cursor = data.Cursor
	out.Body.Capabilities = policy.Capabilities
	out.Body.Origin = policy.Origin
	out.Body.OriginStable = policy.OriginStable
	out.Body.Catalog = make([]api.UIProject, 0, len(data.Projects))
	for _, entry := range data.Projects {
		project := dbProjectToOut(entry.Project)
		var stats *db.ProjectStats
		if issueScopeFromPolicy(policy) == nil {
			value := entry.Stats
			stats = &value
		} else {
			project = scopedProjectOut(entry.Project)
		}
		out.Body.Catalog = append(out.Body.Catalog, api.UIProject{Project: project, Stats: stats})
	}
	out.Body.Collection = nonNil(data.Issues)
	out.Body.ClosedTotal = data.ClosedTotal
	out.Body.CollectionLinks = nonNil(data.CollectionLinks)
	if intent.SelectedIssueUID != "" {
		state := data.SelectedState
		if state == "" {
			state = "missing"
		}
		out.Body.Selected = &api.UISelectedAuthority{
			State: state, Issue: data.SelectedIssue,
			Comments: []api.CommentOut{}, Labels: nonNil(data.SelectedLabels),
			Links: nonNil(data.SelectedLinks), Recurrences: nonNil(data.Recurrences),
			History: uiHistoryEvents(data.History, policy.historyService),
		}
	}
	if out.Body.Selected != nil && data.SelectedIssue != nil {
		records, err := projectCommentGraph(ctx, data.CommentGraph)
		if err != nil {
			return nil, err
		}
		selected, err := commentref.Select(records, data.SelectedIssue.UID, commentref.Options{})
		if err != nil {
			return nil, commentReferenceError(err)
		}
		recordCommentResponseScope(ctx, records, selected.Comments)
		out.Body.Selected.Comments = selected.Comments
	}
	if intent.IncludeDescendants {
		out.Body.Descendants = &api.UIDescendants{
			Issues: nonNil(data.DescendantIssues), Links: nonNil(data.DescendantLinks),
		}
	}
	if intent.IncludeGraph {
		out.Body.Graph = &api.UIGraph{
			Issues: nonNil(data.GraphIssues), Links: nonNil(data.GraphLinks),
			Edges: nonNil(data.GraphEdges), UnresolvedRefs: nonNil(data.GraphUnresolvedRefs),
		}
	}
	return out, nil
}

func referencesResponse(data db.UIReferencesData, policy uiPolicy, validator string) *api.UIReferencesResponse {
	out := &api.UIReferencesResponse{Status: http.StatusOK, ETag: validator}
	out.Body.ContractVersion = api.UISnapshotContractVersion
	out.Body.Cursor = data.Cursor
	out.Body.Capabilities = policy.Capabilities
	out.Body.Origin = policy.Origin
	out.Body.OriginStable = policy.OriginStable
	out.Body.Projects = make([]api.ProjectOut, 0, len(data.Projects))
	for _, project := range data.Projects {
		if issueScopeFromPolicy(policy) != nil {
			out.Body.Projects = append(out.Body.Projects, scopedProjectOut(project))
		} else {
			out.Body.Projects = append(out.Body.Projects, dbProjectToOut(project))
		}
	}
	out.Body.Issues = nonNil(data.Issues)
	out.Body.Owners = nonNil(data.Owners)
	out.Body.Labels = nonNil(data.Labels)
	return out
}

func issueScopeFromPolicy(policy uiPolicy) *api.TokenScopeOut {
	return policy.Capabilities.Scope
}

func sortUIReferences(data *db.UIReferencesData) {
	sort.Slice(data.Projects, func(i, j int) bool {
		return data.Projects[i].Name < data.Projects[j].Name ||
			(data.Projects[i].Name == data.Projects[j].Name && data.Projects[i].UID < data.Projects[j].UID)
	})
	sort.Slice(data.Issues, func(i, j int) bool {
		return data.Issues[i].QualifiedID < data.Issues[j].QualifiedID ||
			(data.Issues[i].QualifiedID == data.Issues[j].QualifiedID && data.Issues[i].UID < data.Issues[j].UID)
	})
	sort.Strings(data.Owners)
	sort.Strings(data.Labels)
}

func nonNil[S ~[]E, E any](value S) S {
	if value == nil {
		return S{}
	}
	return value
}

func uiHistoryEvents(events []db.Event, service *agentsview.Service) []api.UIHistoryEvent {
	out := make([]api.UIHistoryEvent, 0, len(events))
	for _, event := range events {
		history := api.UIHistoryEvent{Event: event, AttributedTeammate: db.DisplayContribution(event.Type, []byte(event.Payload))}
		history.TranscriptURL = service.HistoryURL(event.Payload)
		out = append(out, history)
	}
	return out
}
