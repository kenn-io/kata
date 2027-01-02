package issueapi

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/pagination"
	"go.kenn.io/kata/internal/similarity"
	"go.kenn.io/kata/internal/uid"
)

// Register adds the routes for issues and everything recorded on them.
func Register(humaAPI huma.API, _ *http.ServeMux, cfg httpd.Config) {
	registerIssuesHandlers(humaAPI, cfg)
	registerImportsHandlers(humaAPI, cfg)
	registerCommentsHandlers(humaAPI, cfg)
	registerActionsHandlers(humaAPI, cfg)
	registerLinksHandlers(humaAPI, cfg)
	registerLabelsHandlers(humaAPI, cfg)
	registerOwnershipHandlers(humaAPI, cfg)
	registerPriorityHandlers(humaAPI, cfg)
	registerReadyHandlers(humaAPI, cfg)
	registerSearchHandlers(humaAPI, cfg)
	registerDestructiveHandlers(humaAPI, cfg)
	registerRecurrencesHandlers(humaAPI, cfg)
	registerMetadataHandlers(humaAPI, cfg)
	registerNotificationHandlers(humaAPI, cfg)
	registerFileEvidenceHandlers(humaAPI, cfg)
	registerMoveHandlers(humaAPI, cfg)
	registerDigestHandlers(humaAPI, cfg)
	registerAuditHandlers(humaAPI, cfg)
}

const minIssueUIDPrefixLen = 8

// validateCreateMetadata rejects invalid create-metadata before any write.
// Reserved keys go through their type validator; unknown keys pass opaquely.
// A JSON null value is rejected (nothing to clear at creation). Errors surface
// as 400 invalid_metadata_value, matching the patch endpoint.
func validateCreateMetadata(md map[string]jsontext.Value) error {
	for key, raw := range md {
		if err := metadata.ValidateCreateValue(metadata.IssueRegistry, key, raw); err != nil {
			return api.NewError(400, "invalid_metadata_value",
				fmt.Sprintf("metadata %q: %v", key, err), "", nil)
		}
	}
	return nil
}

// parseMetaFilters turns the repeatable meta query param into db.MetaFilter
// entries. Each raw string is "key" or "key=value", split on the FIRST "=".
// The key is a flat metadata key that MAY contain dots — it is never a JSON
// path. An empty key is a 400 validation error.
// compactRowMaxBytes bounds one compact row, so a page of at most 100 rows
// stays small however large an imported issue's fields are.
const compactRowMaxBytes = 64 << 10

// compactIssueOuts drops each row's body and every metadata key the filters
// do not name. Imports accept bodies, titles and metadata far larger than one
// list response should carry, so a reader that needs only the filtered keys
// asks for this. A row still larger than compactRowMaxBytes keeps only its
// identity and status and is marked oversized; the page cursor does not
// depend on rows, so pagination still moves past it.
func compactIssueOuts(outs []api.IssueOut, filters []db.MetaFilter) error {
	omitIssueBodies(outs)
	for i := range outs {
		if outs[i].Metadata == "" {
			continue
		}
		var values map[string]jsontext.Value
		if err := json.Unmarshal([]byte(outs[i].Metadata), &values); err != nil {
			return fmt.Errorf("compact issue metadata: %w", err)
		}
		kept := map[string]jsontext.Value{}
		for _, filter := range filters {
			if value, ok := values[filter.Key]; ok {
				kept[filter.Key] = value
			}
		}
		compacted, err := json.Marshal(kept, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("compact issue metadata: %w", err)
		}
		outs[i].Metadata = db.JSONBlob(compacted)
	}
	for i, out := range outs {
		encoded, err := json.Marshal(out)
		if err != nil {
			return fmt.Errorf("measure compact issue: %w", err)
		}
		if len(encoded) <= compactRowMaxBytes {
			continue
		}
		stub := api.IssueOut{QualifiedID: out.QualifiedID, Oversized: true}
		stub.ID, stub.UID, stub.ProjectID, stub.ProjectUID, stub.ShortID = out.ID, out.UID, out.ProjectID, out.ProjectUID, out.ShortID
		stub.Status, stub.Revision, stub.CreatedAt, stub.UpdatedAt = out.Status, out.Revision, out.CreatedAt, out.UpdatedAt
		outs[i] = stub
	}
	return nil
}

func omitIssueBodies(outs []api.IssueOut) {
	for i := range outs {
		outs[i].Body = ""
	}
}

func parseMetaFilters(raw []string) ([]db.MetaFilter, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]db.MetaFilter, 0, len(raw))
	for _, r := range raw {
		key, value, hasValue := strings.Cut(r, "=")
		if key == "" {
			return nil, api.NewError(400, "validation",
				"meta filter key must not be empty",
				"pass --meta key or --meta key=value", nil)
		}
		out = append(out, db.MetaFilter{Key: key, Value: value, HasValue: hasValue})
	}
	return out, nil
}

func validateOptionalOwner(owner *string) error {
	if owner == nil || *owner == "" {
		return nil
	}
	_, err := parseOwner(*owner)
	return err
}

func validateIssueTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return api.NewError(400, "validation",
			"title must contain at least one non-whitespace character", "", nil)
	}
	if strings.ContainsRune(title, '\x00') {
		return api.NewError(400, "validation", "title must not contain NUL bytes", "", nil)
	}
	return nil
}

// registerIssuesHandlers installs the four issue routes (create/list/show/edit)
// on humaAPI. CreateIssue writes both the issue row and the matching
// issue.created event in one tx (see db.CreateIssue) so the response always
// carries an event for the CLI to render.
func registerIssuesHandlers(humaAPI huma.API, cfg httpd.Config) {
	registerIssuePlanningDateHandlers(humaAPI, cfg)
	huma.Register(humaAPI, huma.Operation{
		OperationID: "createIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues",
	}, projectapi.WithResolvedProject(cfg, func(ctx context.Context, in *api.CreateIssueRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}

		links, linkTargets, err := httpd.ResolveInitialLinks(ctx, cfg.DB, in.ProjectID, in.Body.Links)
		if err != nil {
			return nil, err
		}
		if httpd.IssueScopeFromContext(ctx) != nil {
			parentCount := 0
			for index, link := range links {
				if link.Type == "parent" {
					parentCount++
				}
				if err := httpd.AuthorizeIssueScopedIssue(ctx, cfg.DB, linkTargets[index]); err != nil {
					return nil, err
				}
			}
			if parentCount != 1 {
				return nil, api.NewError(http.StatusForbidden, "scoped_parent_required",
					"issue-scoped creation requires exactly one accessible parent", "", nil)
			}
		}
		requiresAllProjects := false
		if metadata.HasNonNullAttachmentKey(in.Body.Metadata) {
			ctx, err = httpd.AuthorizeDocbankVaultReference(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			requiresAllProjects = true
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, issueProjectIDs(linkTargets), nil, requiresAllProjects && httpd.HostAccessGoverns(ctx))
		if err != nil {
			return nil, err
		}

		// Validate priority before the idempotency lookup so an out-of-range
		// value is rejected with a 400 instead of being silently absorbed by a
		// reuse path that ignores the bad input. Priority also rides the
		// fingerprint, so idempotency_mismatch keys with different priorities
		// surface the prior issue rather than reusing it.
		if err := httpd.ValidatePriorityRange(in.Body.Priority); err != nil {
			return nil, err
		}

		// Validate metadata before the idempotency lookup so a bad value is
		// rejected with a 400 rather than being silently absorbed by a reuse
		// path. Mirrors the patch endpoint's invalid_metadata_value shape.
		if err := validateCreateMetadata(in.Body.Metadata); err != nil {
			return nil, err
		}
		if err := validateIssueTitle(in.Body.Title); err != nil {
			return nil, err
		}
		if err := validateOptionalOwner(in.Body.Owner); err != nil {
			return nil, err
		}
		reportLookalikes := in.Body.Lookalikes == "report"
		if reportLookalikes && in.Body.ForceNew {
			return nil, api.NewError(400, "validation",
				"force_new and lookalikes=report are mutually exclusive",
				"drop force_new to create the issue and get its look-alikes", nil)
		}

		// Hold one backend-wide project/key lock across lookup and commit. A
		// daemon-local mutex is insufficient for PostgreSQL because several
		// daemon processes can serve the same schema.
		releaseIdempotency, err := cfg.DB.AcquireIdempotencyLock(ctx, in.ProjectID, in.IdempotencyKey)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		defer func() { _ = releaseIdempotency() }()

		// Idempotency runs before the federated claim gate AND before
		// look-alike: a retry of an already-successful create must return the
		// stored reuse envelope, not re-run the claim gate (whose target claim
		// state may have changed since the first request — a retry would then
		// fail claim_denied for an issue that already exists). It also wins
		// over force_new (§3.7).
		idempotencyFingerprint, reuse, err := tryIdempotencyMatch(ctx, cfg, in, links)
		if err != nil {
			return nil, err
		}
		if reuse != nil {
			return reuse, nil
		}
		// A successful create from before this rule must remain retryable.
		if err := rejectPriorityLabels(in.Body.Labels, "kata create --priority N or kata_create with priority"); err != nil {
			return nil, err
		}

		// Fresh create (no reuse): now run the state-dependent link-target
		// gates. A target in an archived project (link_target_archived) or a
		// federated peer claimed by another actor (claim_denied) blocks the
		// new link. These run after idempotency so a retry of an already-
		// successful create still reuses even if a target was archived or its
		// claim changed since the first request.
		if err := httpd.RequireInitialLinkTargetsAddable(ctx, cfg.DB, in.ProjectID, linkTargets); err != nil {
			return nil, err
		}
		if err := requireFederatedLinkClaims(ctx, cfg, actor, linkTargets...); err != nil {
			return nil, err
		}
		var lookalikes []api.LookalikeCandidate
		if !in.Body.ForceNew {
			matches, err := matchLookalikes(ctx, cfg, in)
			if err != nil {
				return nil, err
			}
			if reportLookalikes && len(matches) > 0 || slices.ContainsFunc(matches, lookalikeMatch.refuses) {
				lookalikes, err = lookalikeCandidates(ctx, cfg, in.ProjectID, project.Name, matches)
				if err != nil {
					return nil, err
				}
				if !reportLookalikes {
					return nil, api.NewError(409, "duplicate_candidates",
						formatDuplicateMessage(len(lookalikes)),
						"comment on an existing issue, or pass --force-new to create anyway",
						map[string]any{"candidates": lookalikes})
				}
			}
		}
		var archivedTarget *db.LinkTargetArchivedError
		issue, evt, err := cfg.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID:              in.ProjectID,
			Title:                  in.Body.Title,
			Body:                   in.Body.Body,
			Author:                 actor,
			Owner:                  in.Body.Owner,
			Priority:               in.Body.Priority,
			Labels:                 in.Body.Labels,
			Links:                  links,
			IdempotencyKey:         in.IdempotencyKey,
			IdempotencyFingerprint: idempotencyFingerprint,
			// Metadata is validated above (validateCreateMetadata); the store
			// re-validates defensively. On idempotent reuse this handler
			// returns before reaching here, so replayed metadata is ignored.
			Metadata: in.Body.Metadata,
		})
		switch {
		case errors.Is(err, metadata.ErrInvalidValue):
			return nil, api.NewError(400, "invalid_metadata_value", err.Error(), "", nil)
		case errors.Is(err, db.ErrInitialLinkInvalidType):
			return nil, api.NewError(400, "validation",
				"link.type must be parent|blocks|related", "", nil)
		case errors.Is(err, db.ErrInitialLinkTargetNotFound):
			return nil, api.NewError(404, "issue_not_found",
				"initial link target not found", "", nil)
		case errors.As(err, &archivedTarget):
			return nil, httpd.LinkTargetArchivedError(archivedTarget)
		case errors.Is(err, db.ErrSelfLink):
			return nil, api.NewError(400, "validation",
				"cannot link an issue to itself", "", nil)
		case errors.Is(err, db.ErrLabelInvalid):
			return nil, api.NewError(400, "validation",
				db.InvalidLabelMessage, "", nil)
		case errors.Is(err, db.ErrParentAlreadySet):
			return nil, api.NewError(409, "parent_already_set",
				"duplicate parent in initial links", "pass at most one parent link", nil)
		case errors.Is(err, db.ErrFederatedReadOnly):
			return nil, httpd.FederationReadOnlyError(err)
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		case err != nil:
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Event(evt.ProjectID, evt)
		httpd.CaptureCoreAction(ctx, cfg, "issue_created", in.Surface)
		projected, err := httpd.ScopedMutationEvent(ctx, cfg.DB, &evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = issue
		out.Body.Event = projected
		out.Body.Changed = true
		out.Body.Lookalikes = lookalikes
		return out, nil
	}))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listIssues",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/issues",
	}, func(ctx context.Context, in *api.ListIssuesRequest) (*api.ListIssuesResponse, error) {
		// Validate mutual exclusion of --unowned and --owner
		if in.Unowned && in.Owner != "" {
			return nil, api.NewError(400, "validation",
				"--unowned and --owner are mutually exclusive", "", nil)
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		priority, maxPriority, unset, err := httpd.ListPriorities(in.Priority, in.MaxPriority)
		if err != nil {
			return nil, err
		}

		metaFilters, err := parseMetaFilters(in.Meta)
		if err != nil {
			return nil, err
		}
		probeLimit, err := httpd.PageProbeLimit(in.Limit)
		if err != nil {
			return nil, err
		}
		if in.Cursor != "" && in.Sort == "" {
			return nil, api.NewError(400, "validation", "cursor requires sort=created or sort=oldest", "", nil)
		}
		params := db.ListAllIssuesParams{
			ProjectID:     in.ProjectID,
			Status:        in.Status,
			Priority:      priority,
			MaxPriority:   maxPriority,
			Limit:         probeLimit,
			PriorityUnset: unset,
			CreatedFirst:  in.Sort == "created",
			OldestFirst:   in.Sort == "oldest",
			Unowned:       in.Unowned,
			Owner:         in.Owner,
			Labels:        in.Labels,
			ExcludeLabels: in.ExcludeLabels,
			Meta:          metaFilters,
			IssueScope:    httpd.IssueScopeFromContext(ctx),
		}
		hash := httpd.ListPageHash(cfg, "project-list", params)
		params.After, err = pagination.Decode(in.Cursor, hash)
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		issues, err := cfg.DB.ListIssues(ctx, httpd.ScopedListParams(params))
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		issues, page := httpd.PageBoundary(issues, in.Limit, hash, in.Sort != "")
		if in.IncludeTotal {
			count, countErr := cfg.DB.CountIssues(ctx, httpd.ScopedListParams(params))
			if countErr != nil {
				return nil, httpd.InternalAPIError(countErr)
			}
			page.Total = &count
		}
		issueOuts, err := hydrateIssueOuts(ctx, cfg.DB, cfg.EffectiveTimezone(), in.ProjectID, issues)
		out := &api.ListIssuesResponse{}
		if err == nil && in.Compact {
			err = compactIssueOuts(issueOuts, metaFilters)
		} else if err == nil && in.OmitBody {
			omitIssueBodies(issueOuts)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		addIssueWebURLs(cfg, issueOuts)
		out.Body.PageMetadata = page
		out.Body.Issues = issueOuts
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listAllIssues",
		Method:      "GET",
		Path:        "/api/v1/issues",
	}, func(ctx context.Context, in *api.ListAllIssuesRequest) (*api.ListAllIssuesResponse, error) {
		if in.DeprecatedView != "" || in.DeprecatedArea != "" ||
			in.DeprecatedOffset != "" || in.DeprecatedClientTZ != "" {
			return nil, api.NewError(400, "removed_param",
				"view, area, offset query params and the X-Kata-Client-TZ header were removed",
				"assemble named views (today/upcoming/inbox/someday/anytime/logbook) client-side from /api/v1/issues and /api/v1/projects",
				nil)
		}
		if in.ProjectID < 0 {
			return nil, api.NewError(400, "validation",
				"project_id must be a positive integer", "", nil)
		}
		if in.Unowned && in.Owner != "" {
			return nil, api.NewError(400, "validation",
				"--unowned and --owner are mutually exclusive", "", nil)
		}
		if in.ProjectID > 0 && len(in.ProjectIDs) > 0 {
			return nil, api.NewError(400, "validation", "project_id and project_ids are mutually exclusive", "", nil)
		}
		projectIDs := normalizeProjectIDs(in.ProjectIDs)
		if in.ProjectID > 0 {
			projectIDs = []int64{in.ProjectID}
		}

		ctx, err := httpd.AuthorizeHostProjectScope(ctx, projectIDs, nil, len(projectIDs) == 0)
		if err != nil {
			return nil, err
		}
		if in.ProjectID > 0 {
			if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
		}
		priority, maxPriority, unset, err := httpd.ListPriorities(in.Priority, in.MaxPriority)
		if err != nil {
			return nil, err
		}

		metaFilters, err := parseMetaFilters(in.Meta)
		if err != nil {
			return nil, err
		}
		probeLimit, err := httpd.PageProbeLimit(in.Limit)
		if err != nil {
			return nil, err
		}
		params := db.ListAllIssuesParams{
			ProjectID:         in.ProjectID,
			Status:            in.Status,
			Priority:          priority,
			MaxPriority:       maxPriority,
			Limit:             probeLimit,
			PriorityUnset:     unset,
			CreatedFirst:      true,
			AllowedProjectIDs: projectIDs,
			OldestFirst:       in.Sort == "oldest",
			Unowned:           in.Unowned,
			Owner:             in.Owner,
			Labels:            in.Labels,
			ExcludeLabels:     in.ExcludeLabels,
			Meta:              metaFilters,
			IssueScope:        httpd.IssueScopeFromContext(ctx),
		}
		hash := httpd.ListPageHash(cfg, "global-list", params)
		params.After, err = pagination.Decode(in.Cursor, hash)
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		issues, err := cfg.DB.ListAllIssues(ctx, params)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}

		issues, page := httpd.PageBoundary(issues, in.Limit, hash, true)
		if in.IncludeTotal {
			count, countErr := cfg.DB.CountAllIssues(ctx, params)
			if countErr != nil {
				return nil, httpd.InternalAPIError(countErr)
			}
			page.Total = &count
		}

		issueOuts, err := hydrateIssueOutsCrossProject(ctx, cfg.DB, cfg.EffectiveTimezone(), issues)
		if err == nil && in.Compact {
			err = compactIssueOuts(issueOuts, metaFilters)
		} else if err == nil && in.OmitBody {
			omitIssueBodies(issueOuts)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.ListAllIssuesResponse{}
		out.Body.PageMetadata = page
		out.Body.Issues = make([]api.ListGlobalIssueOut, len(issueOuts))
		names := projectNames{store: cfg.DB, byID: map[int64]string{}}
		for i, issueOut := range issueOuts {
			projectName, err := names.name(ctx, issueOut.ProjectID)
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			issueOut.WebURL = httpd.IssueWebURL(cfg, issueOut.UID)
			out.Body.Issues[i] = api.ListGlobalIssueOut{
				IssueOut:    issueOut,
				ProjectName: projectName,
			}
		}
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "showIssue",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}",
	}, func(ctx context.Context, in *api.ShowIssueRequest) (*api.ShowIssueResponse, error) {
		include := db.IncludeDeletedNo
		if in.IncludeDeleted {
			include = db.IncludeDeletedYes
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, include)
		if err != nil {
			return nil, err
		}
		return buildShowIssueResponse(ctx, cfg, issue, in.IncludeDeleted, commentref.Options{Thread: in.Thread, Inbound: in.Inbound, Kind: in.Kind, Since: in.Since})
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "showIssueByUID",
		Method:      "GET",
		Path:        "/api/v1/issues/{uid}",
	}, func(ctx context.Context, in *api.ShowIssueByUIDRequest) (*api.ShowIssueResponse, error) {
		include := db.IncludeDeletedNo
		if in.IncludeDeleted {
			include = db.IncludeDeletedYes
		}
		issue, err := resolveIssueByUIDOrPrefix(ctx, cfg.DB, in.UID, include)
		if err != nil {
			return nil, err
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		// Hide issues whose parent project is archived, mirroring every
		// other project-scoped handler. The UID lookup itself returns the
		// row regardless of project archive state.
		if _, perr := httpd.ActiveProjectByID(ctx, cfg.DB, issue.ProjectID); perr != nil {
			return nil, perr
		}
		if err := httpd.AuthorizeIssueScopedIssue(ctx, cfg.DB, issue); err != nil {
			return nil, err
		}
		return buildShowIssueResponse(ctx, cfg, issue, in.IncludeDeleted, commentref.Options{Thread: in.Thread, Inbound: in.Inbound, Kind: in.Kind, Since: in.Since})
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "reachableIssueGraph",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/graph",
	}, func(ctx context.Context, in *api.ReachableGraphRequest) (*api.ReachableGraphResponse, error) {
		source, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		return buildReachableIssueGraph(ctx, cfg.DB, source, reachableGraphOptions{
			Depth:    in.Depth,
			HideDone: in.HideDone,
		})
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "editIssue",
		Method:      "PATCH",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}",
	}, projectapi.WithResolvedProject(cfg, editIssueHandler(cfg)))
}

// editIssueHandler dispatches a PATCH /issues/{ref} call. It applies any
// title/body/owner change, the priority change, and any LinksDelta mutations
// in a single daemon transaction. Reports applied link mutations in the
// response's `changes` block. Either every requested mutation lands or none
// do.
//
// Callers can pass only a links_delta (no title/body/owner) and the request
// is valid as long as the delta contains at least one mutation.
func editIssueHandler(cfg httpd.Config) func(context.Context, *api.EditIssueRequest) (*api.EditIssueResponse, error) {
	return func(ctx context.Context, in *api.EditIssueRequest) (*api.EditIssueResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		ifMatchRev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}

		hasFieldChange := in.Body.Title != nil || in.Body.Body != nil || in.Body.Owner != nil
		hasPriorityChange := in.Body.SetPriority != nil || in.Body.ClearPriority
		hasLinkChange := in.Body.LinksDelta != nil && linksDeltaNonEmpty(in.Body.LinksDelta)
		if !hasFieldChange && !hasPriorityChange && !hasLinkChange {
			return nil, api.NewError(400, "validation", "no fields to update",
				"pass at least one of title, body, owner, set_priority, clear_priority, or links_delta", nil)
		}
		if in.Body.SetPriority != nil && in.Body.ClearPriority {
			return nil, api.NewError(400, "validation",
				"cannot set_priority and clear_priority in the same call",
				"choose one", nil)
		}
		if err := httpd.ValidatePriorityRange(in.Body.SetPriority); err != nil {
			return nil, err
		}
		if err := validateOptionalOwner(in.Body.Owner); err != nil {
			return nil, err
		}
		if in.Body.Title != nil {
			if err := validateIssueTitle(*in.Body.Title); err != nil {
				return nil, err
			}
		}
		if hasLinkChange {
			if httpd.IssueScopeFromContext(ctx) != nil &&
				(in.Body.LinksDelta.SetParent != nil || in.Body.LinksDelta.RemoveParent != nil) {
				return nil, api.NewError(http.StatusForbidden, "scoped_operation_forbidden",
					"issue-scoped credentials cannot change an existing issue parent", "", nil)
			}
			if err := validateLinksDelta(in.Body.LinksDelta); err != nil {
				return nil, err
			}
			if linksDeltaRequiresAllProjectsBeforeResolution(in.Body.LinksDelta) {
				ctx, err = httpd.AuthorizeHostProjectScope(ctx, nil, nil, true)
				if err != nil {
					return nil, err
				}
			}
		}

		params := db.EditIssueAtomicParams{
			IssueID:       issue.ID,
			Actor:         actor,
			Title:         in.Body.Title,
			Body:          in.Body.Body,
			Owner:         in.Body.Owner,
			SetPriority:   in.Body.SetPriority,
			ClearPriority: in.Body.ClearPriority,

			IfMatchRev:              ifMatchRev,
			ExpectedContentRevision: in.Body.ExpectedContentRevision,
		}
		if hasLinkChange {
			if err := httpd.FillLinksDeltaParams(ctx, cfg.DB, in.ProjectID, in.Body.LinksDelta, &params); err != nil {
				return nil, err
			}
			// Re-check for add/remove conflicts on resolved issue IDs, not
			// just raw ref strings. Catches the case where add and remove
			// list different ref forms ("abc4" vs the issue's full ULID)
			// that name the same issue — validateLinksDelta's string-eq
			// can't see this.
			if err := validateResolvedLinksDelta(&params); err != nil {
				return nil, err
			}
			if err := requireFederatedLinksDeltaClaims(ctx, cfg, actor, issue, &params); err != nil {
				return nil, err
			}
		}

		result, err := cfg.DB.EditIssueAtomic(ctx, params)
		if err != nil {
			return nil, mapAtomicEditError(err, issue.ShortID, in.Body.LinksDelta)
		}
		// Broadcast all events post-commit. Order matches DB.EditIssueAtomic's
		// emission order: issue.updated → priority → links_changed.
		cfg.Publish().EventsByProject(result.Events)

		out := &api.EditIssueResponse{}
		out.Body.Issue = result.Issue
		out.Body.Changed = result.AnyChange
		// `events` carries every event in emission order so a client can
		// observe each transition (issue.updated, issue.priority_*,
		// issue.links_changed) — important for mixed PATCHes where the
		// priority transition would otherwise be hidden by an event
		// emitted later. `event` is retained as a compatibility alias
		// pointing at the LAST event for callers that only expected one.
		// Issue-scoped callers receive the typed projection of every event;
		// unscoped callers keep the raw stored batch.
		responseEvents, allowed, err := httpd.ScopedMutationEvents(ctx, cfg.DB, result.Events)
		if err != nil {
			return nil, err
		}
		if len(responseEvents) > 0 {
			out.Body.Events = make([]db.Event, len(responseEvents))
			copy(out.Body.Events, responseEvents)
			last := responseEvents[len(responseEvents)-1]
			out.Body.Event = &last
		}
		// `changes` is only present on relationship-bearing PATCHes — its
		// presence is the wire signal "this response describes link
		// mutations." Omit it entirely on field-only / priority-only
		// edits so older clients keying off its presence keep working.
		// The gate is "did the request actually ask for a link op", not
		// "is the links_delta field non-nil" — a `links_delta: {}`
		// envelope carries no operations and should be treated like the
		// field-only PATCH it functionally is.
		if linksDeltaRequestsAnyOp(in.Body.LinksDelta) {
			out.Body.Changes = httpd.BuildLinkChanges(result.Changes)
			out.Body.BlockingCycles = blockingCyclesForEdit(ctx, cfg.DB, result, allowed)
		}
		return out, nil
	}
}

// Only consider links actually inserted by this edit and still visible after
// commit. A failed lookup drops the advisory without failing the edit.
func blockingCyclesForEdit(ctx context.Context, store db.Storage, result db.EditIssueAtomicResult, allowed map[int64]struct{}) []api.BlockingCycle {
	subject, changes := result.Issue, result.Changes
	if subject.Status != "open" || ctx.Err() != nil {
		return nil
	}
	type edge struct{ from, to string }
	added := make(map[edge]bool)
	for _, peer := range changes.BlocksAdded {
		if peer.Status == "open" {
			added[edge{subject.UID, peer.UID}] = true
		}
	}
	for _, peer := range changes.BlockedByAdded {
		if peer.Status == "open" {
			added[edge{peer.UID, subject.UID}] = true
		}
	}
	if len(added) == 0 {
		return nil
	}
	// A discarded probe must not make response revalidation reject a
	// committed edit. Register only returned members once both walks succeed.
	requestCtx := ctx
	ctx, cancel := context.WithTimeout(db.WithoutIssueRegistries(httpd.IsolateHostAccess(ctx)), time.Second)
	defer cancel()
	w := newGraphWalk(store, subject, allowed)
	links, err := w.links(ctx, subject.ID)
	if err != nil {
		return nil
	}
	forward, reverse := make(map[int64]bool), make(map[int64]bool)
	for _, link := range links {
		if link.Type != "blocks" || !added[edge{link.FromIssueUID, link.ToIssueUID}] {
			continue
		}
		if link.ToIssueID == subject.ID {
			forward[link.FromIssueID] = true
		} else {
			reverse[link.ToIssueID] = true
		}
	}
	paths, err := searchBlockingPaths(ctx, w, forward, reverse)
	if err != nil {
		return nil
	}
	members := make(map[int64]struct{})
	cycles, err := w.blockingCycles(ctx, paths, members)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	for id := range members {
		db.RecordIssueScopeTarget(requestCtx, id)
		db.RecordExposedIssue(requestCtx, id)
	}
	return cycles
}

// Each direction finds at most one path per target. If both ends were
// added, the same loop can start at the blocker or at the edited issue.
func searchBlockingPaths(ctx context.Context, w *graphWalk, forward, reverse map[int64]bool) ([][]int64, error) {
	paths, err := w.blockingPaths(ctx, forward, false)
	if err != nil || len(reverse) == 0 {
		return paths, err
	}
	more, err := w.blockingPaths(ctx, reverse, true)
	if err != nil {
		return nil, err
	}
	byBlocker := make(map[int64][]int64, len(paths))
	for _, path := range paths {
		byBlocker[path[0]] = path[1:]
	}
	for _, path := range more {
		if !slices.Equal(byBlocker[path[len(path)-1]], path[:len(path)-1]) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// linksDeltaRequiresAllProjectsBeforeResolution identifies relationship
// changes whose target cannot be scoped safely after a lookup. Parent changes
// inspect ancestry beyond the named target. Tolerant removals must treat a
// missing target as a successful no-op, so mounted callers need complete
// project authority before resolution to keep missing and denied targets
// indistinguishable.
func linksDeltaRequiresAllProjectsBeforeResolution(d *api.LinksDelta) bool {
	if d == nil {
		return false
	}
	return d.SetParent != nil || d.RemoveParent != nil ||
		len(d.RemoveBlocks) > 0 || len(d.RemoveBlockedBy) > 0 || len(d.RemoveRelated) > 0
}

// linksDeltaRequestsAnyOp reports whether the delta carries at least one
// requested link operation. Used to decide whether the response should
// include the `changes` block: a non-nil but empty `links_delta` is
// treated like a field-only PATCH because no link op was actually asked
// for. Older clients key off the presence of `changes` to detect
// relationship mutations, so signal-fidelity matters.
func linksDeltaRequestsAnyOp(d *api.LinksDelta) bool {
	if d == nil {
		return false
	}
	return d.SetParent != nil || d.RemoveParent != nil ||
		len(d.AddBlocks) > 0 || len(d.AddBlockedBy) > 0 || len(d.AddRelated) > 0 ||
		len(d.RemoveBlocks) > 0 || len(d.RemoveBlockedBy) > 0 || len(d.RemoveRelated) > 0
}

// mapAtomicEditError translates DB-layer errors from EditIssueAtomic into
// the right API error envelope. Touches only error categories the atomic
// path can produce. issueShortID is the URL issue's short_id, used in
// human-readable error messages.
func mapAtomicEditError(err error, issueShortID string, delta *api.LinksDelta) error {
	var lt *db.LinkTargetNotFoundError
	var archivedTarget *db.LinkTargetArchivedError
	var revisionConflict *db.RevisionConflictError
	var contentConflict *db.ContentRevisionConflictError
	switch {
	case errors.As(err, &revisionConflict):
		return httpd.IssueRevisionConflictError(revisionConflict.CurrentRevision)
	case errors.As(err, &contentConflict):
		return api.NewError(412, "revision_conflict",
			fmt.Sprintf("issue content revision is %d", contentConflict.CurrentContentRevision),
			"reload the issue and reapply the edit", nil)
	case errors.As(err, &lt):
		return api.NewError(404, "issue_not_found",
			"link target not found", "", nil)
	case errors.As(err, &archivedTarget):
		return httpd.LinkTargetArchivedError(archivedTarget)
	case errors.Is(err, db.ErrNotFound):
		return api.NewError(404, "issue_not_found",
			"target issue not found", "", nil)
	case errors.Is(err, db.ErrParentMismatch):
		assertion := ""
		if delta != nil && delta.RemoveParent != nil {
			assertion = *delta.RemoveParent
		}
		return api.NewError(409, "parent_mismatch",
			fmt.Sprintf("issue #%s's current parent does not match asserted #%s", issueShortID, assertion),
			"read the current parent before asserting a removal", nil)
	case errors.Is(err, db.ErrSelfLink):
		return api.NewError(400, "validation", "cannot link an issue to itself", "", nil)
	case errors.Is(err, db.ErrParentCycle):
		return api.NewError(400, "validation",
			fmt.Sprintf("set_parent on #%s would create a parent cycle", issueShortID),
			"the requested parent is a descendant of this issue", nil)
	case errors.Is(err, db.ErrParentAlreadySet):
		// Should not surface from the atomic path (set_parent replaces),
		// but map cleanly if it ever does.
		return api.NewError(409, "parent_already_set", err.Error(), "", nil)
	case errors.Is(err, db.ErrExternalRootContentOwned):
		return externalRootContentOwnedAPIError()
	case errors.Is(err, db.ErrFederatedReadOnly):
		return httpd.FederationReadOnlyError(err)
	default:
		return httpd.InternalAPIError(err)
	}
}

func externalRootContentOwnedAPIError() error {
	return api.NewError(409, "external_root_content_owned",
		"the issue title and body are owned by an active external root binding",
		"edit the external root or run kata bridge unbind <issue-ref> before editing title or body", nil)
}

// validateLinksDelta rejects deltas that are internally contradictory before
// any mutation runs. Catches:
//   - set_parent + remove_parent in the same call
//   - the same (type, target) appearing in both an add list and the matching
//     remove list (e.g. add_blocks: [abc4] and remove_blocks: [abc4])
//
// Self-link detection lives in the per-link helpers (where we have the URL
// issue's ref to compare against).
func validateLinksDelta(d *api.LinksDelta) error {
	if d == nil {
		return nil
	}
	if d.SetParent != nil && d.RemoveParent != nil {
		return api.NewError(400, "validation",
			"links_delta cannot set_parent and remove_parent in the same call",
			"choose one", nil)
	}
	if conflict := firstConflict(d.AddBlocks, d.RemoveBlocks); conflict != "" {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: blocks #%s appears in both add_blocks and remove_blocks", conflict),
			"", nil)
	}
	if conflict := firstConflict(d.AddBlockedBy, d.RemoveBlockedBy); conflict != "" {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: blocked_by #%s appears in both add_blocked_by and remove_blocked_by", conflict),
			"", nil)
	}
	if conflict := firstConflict(d.AddRelated, d.RemoveRelated); conflict != "" {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: related #%s appears in both add_related and remove_related", conflict),
			"", nil)
	}
	return nil
}

// validateResolvedLinksDelta is the canonical-ID conflict check that runs
// after FillLinksDeltaParams. validateLinksDelta catches obvious string
// duplicates before any DB lookup; this pass catches the harder case
// where add and remove use different ref forms ("abc4" vs the full ULID)
// that resolve to the same issue.
func validateResolvedLinksDelta(p *db.EditIssueAtomicParams) error {
	if id, ok := firstIDConflict(p.AddBlocks, p.RemoveBlocks); ok {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: blocks issue id %d appears in both add_blocks and remove_blocks", id),
			"choose one", nil)
	}
	if id, ok := firstIDConflict(p.AddBlockedBy, p.RemoveBlockedBy); ok {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: blocked_by issue id %d appears in both add_blocked_by and remove_blocked_by", id),
			"choose one", nil)
	}
	if id, ok := firstIDConflict(p.AddRelated, p.RemoveRelated); ok {
		return api.NewError(400, "validation",
			fmt.Sprintf("links_delta conflict: related issue id %d appears in both add_related and remove_related", id),
			"choose one", nil)
	}
	return nil
}

func requireFederatedLinksDeltaClaims(
	ctx context.Context,
	cfg httpd.Config,
	actor string,
	source db.Issue,
	p *db.EditIssueAtomicParams,
) error {
	ids := make(map[int64]struct{})
	addID := func(id int64) {
		if id != source.ID {
			ids[id] = struct{}{}
		}
	}
	addIDs := func(in []int64) {
		for _, id := range in {
			addID(id)
		}
	}
	if p.SetParent != nil {
		addID(*p.SetParent)
		existing, err := cfg.DB.ParentOf(ctx, source.ID)
		switch {
		case err == nil:
			if existing.ToIssueID != *p.SetParent {
				addID(existing.ToIssueID)
			}
		case errors.Is(err, db.ErrNotFound):
		default:
			return httpd.InternalAPIError(err)
		}
	}
	if p.RemoveParent != nil {
		addID(*p.RemoveParent)
	}
	addIDs(p.AddBlocks)
	addIDs(p.AddBlockedBy)
	addIDs(p.AddRelated)
	addIDs(p.RemoveBlocks)
	addIDs(p.RemoveBlockedBy)
	addIDs(p.RemoveRelated)
	if len(ids) == 0 {
		return nil
	}

	issues := make([]db.Issue, 0, len(ids))
	for id := range ids {
		issue, err := cfg.DB.IssueByID(ctx, id)
		if err != nil {
			return httpd.InternalAPIError(err)
		}
		issues = append(issues, issue)
	}
	return requireFederatedLinkClaims(ctx, cfg, actor, issues...)
}

func issueProjectIDs(issues []db.Issue) []int64 {
	projectIDs := make([]int64, 0, len(issues))
	for _, issue := range issues {
		projectIDs = httpd.AppendUniqueInt64(projectIDs, issue.ProjectID)
	}
	return projectIDs
}

// firstIDConflict reports the first int64 present in both slices.
func firstIDConflict(adds, removes []int64) (int64, bool) {
	if len(adds) == 0 || len(removes) == 0 {
		return 0, false
	}
	seen := make(map[int64]struct{}, len(adds))
	for _, n := range adds {
		seen[n] = struct{}{}
	}
	for _, n := range removes {
		if _, ok := seen[n]; ok {
			return n, true
		}
	}
	return 0, false
}

// firstConflict returns the first ref present in both slices, or "" when
// there is no overlap. Used by validateLinksDelta.
func firstConflict(adds, removes []string) string {
	if len(adds) == 0 || len(removes) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(adds))
	for _, n := range adds {
		seen[n] = struct{}{}
	}
	for _, n := range removes {
		if _, ok := seen[n]; ok {
			return n
		}
	}
	return ""
}

// linksDeltaNonEmpty reports whether the delta contains at least one
// add or remove instruction. Callers use this to gate the empty-edit
// validation error.
func linksDeltaNonEmpty(d *api.LinksDelta) bool {
	if d == nil {
		return false
	}
	return d.SetParent != nil || d.RemoveParent != nil ||
		len(d.AddBlocks) > 0 || len(d.AddBlockedBy) > 0 || len(d.AddRelated) > 0 ||
		len(d.RemoveBlocks) > 0 || len(d.RemoveBlockedBy) > 0 || len(d.RemoveRelated) > 0
}

// uidMissError is the shared 404 envelope for an exact-UID miss. Scoped
// callers reuse it for hidden issues so unknown and inaccessible resources
// share one generic not-found response.
func uidMissError(normalizedUID string) error {
	return api.NewError(404, "issue_not_found",
		fmt.Sprintf("no issue matches uid %s", normalizedUID), "", nil)
}

func resolveIssueByUIDOrPrefix(ctx context.Context, store db.Storage, ref string, include db.IncludeDeleted) (db.Issue, error) {
	// ULIDs are spec-defined as case-insensitive. Uppercase the ref
	// before validation/lookup so a user typing the lowercase form
	// they got from a copy-paste pipeline isn't told their input is
	// invalid. The normalized form also feeds the error messages, so
	// "no match for ABC12345" reads the same regardless of case.
	normalized := strings.ToUpper(ref)
	if uid.Valid(normalized) {
		issue, err := store.IssueByUID(ctx, normalized, include)
		if errors.Is(err, db.ErrNotFound) {
			return db.Issue{}, uidMissError(normalized)
		}
		if err != nil {
			return db.Issue{}, httpd.InternalAPIError(err)
		}
		// A scoped caller must authorize before the issue surfaces, and a
		// hidden issue must be indistinguishable from a nonexistent one:
		// translate every scoped 404 denial into the exact-UID miss
		// envelope so a valid UID cannot probe hidden existence. Other
		// denial classes (the 401 authentication class, internal errors)
		// propagate unchanged.
		if httpd.IssueScopeFromContext(ctx) != nil {
			if err := httpd.AuthorizeIssueScopedIssue(ctx, store, issue); err != nil {
				var apiErr *api.APIError
				if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
					return db.Issue{}, uidMissError(normalized)
				}
				return db.Issue{}, err
			}
		}
		return issue, nil
	}
	if len(normalized) < minIssueUIDPrefixLen {
		return db.Issue{}, api.NewError(400, "prefix_too_short",
			fmt.Sprintf("uid prefix %q must be at least %d characters", ref, minIssueUIDPrefixLen),
			"", nil)
	}
	if !uid.ValidPrefix(normalized) {
		return db.Issue{}, api.NewError(400, "validation",
			fmt.Sprintf("%q is not a valid ULID prefix (Crockford base32: 0-9, A-Z excluding I/L/O/U; first char 0-7)", ref),
			"", nil)
	}
	matches, err := issueUIDPrefixMatchesForCaller(ctx, store, normalized, include)
	if err != nil {
		return db.Issue{}, httpd.InternalAPIError(err)
	}
	switch len(matches) {
	case 0:
		return db.Issue{}, api.NewError(404, "issue_not_found",
			fmt.Sprintf("no issue matches uid prefix %s", normalized), "", nil)
	case 1:
		return matches[0], nil
	default:
		candidates := make([]string, 0, len(matches))
		for _, issue := range matches {
			candidates = append(candidates,
				fmt.Sprintf("%s (#%s project %d)", issue.UID, issue.ShortID, issue.ProjectID))
		}
		return db.Issue{}, api.NewError(409, "prefix_ambiguous",
			"uid prefix is ambiguous: "+strings.Join(candidates, ", "), "",
			map[string]any{"candidates": candidates})
	}
}

func issueUIDPrefixMatchesForCaller(
	ctx context.Context, store db.Storage, prefix string, include db.IncludeDeleted,
) ([]db.Issue, error) {
	if httpd.IssueScopeFromContext(ctx) == nil {
		return store.IssueUIDPrefixMatch(ctx, prefix, 20, include)
	}
	allowed, _, err := httpd.IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	matches := make([]db.Issue, 0, 2)
	for issueID := range allowed {
		issue, err := store.IssueByID(ctx, issueID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if strings.HasPrefix(issue.UID, prefix) {
			matches = append(matches, issue)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].UID < matches[j].UID })
	return matches, nil
}

// buildShowIssueResponse assembles the show-issue payload and mirrors the
// canonical Lease* fields onto their deprecated Claim* aliases. Hydration has
// several early returns; funneling every success through here is what keeps
// the two spellings from ever disagreeing.
func buildShowIssueResponse(ctx context.Context, cfg httpd.Config, issue db.Issue, includeDeleted bool, selectors ...commentref.Options) (*api.ShowIssueResponse, error) {
	out, err := HydrateShowIssueResponse(ctx, cfg, issue, includeDeleted, selectors...)
	if err != nil {
		return nil, err
	}
	if issue.Status == "closed" && out.Body.CloseEvidence == nil {
		out.Body.CloseEvidence = []api.RetainedEvidence{}
	}
	out.Body.MirrorDeprecatedClaimFields()
	return out, nil
}

// HydrateShowIssueResponse builds the response for one issue, limited to what
// the caller may read.
func HydrateShowIssueResponse(ctx context.Context, cfg httpd.Config, issue db.Issue, includeDeleted bool, selectors ...commentref.Options) (*api.ShowIssueResponse, error) {
	if issue.DeletedAt != nil && !includeDeleted {
		return nil, api.NewError(404, "issue_not_found",
			"issue not found",
			"pass include_deleted=true to view soft-deleted issues",
			nil)
	}
	links, err := loadLinkOuts(ctx, cfg.DB, issue.ID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	labels, err := cfg.DB.LabelsByIssue(ctx, issue.ID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	parent, err := loadParentRef(ctx, cfg.DB, issue)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	children, err := cfg.DB.ChildrenOfIssue(ctx, issue.ID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	allowed, scoped, err := httpd.IssueScopedAllowedIDSet(ctx, cfg.DB)
	if err != nil {
		return nil, err
	}
	children = httpd.FilterIssueScopedIssues(children, allowed, scoped)
	// ChildrenOfIssue returns children from any project (links span projects,
	// storage v16), so hydrate each child against its OWN project rather than
	// the parent's — otherwise a cross-project child gets the parent's project
	// prefix in qualified_id and its labels resolved against the wrong project.
	childOuts, err := hydrateIssueOutsCrossProject(ctx, cfg.DB, cfg.EffectiveTimezone(), children)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	labelNames := make([]string, 0, len(labels))
	for _, label := range labels {
		labelNames = append(labelNames, label.Label)
	}
	out := &api.ShowIssueResponse{}
	scheduledOnDate, deadlineOnDate, err := newPlanningDateResolver(cfg.DB, cfg.EffectiveTimezone()).resolve(ctx, issue)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	out.Body.Issue = api.ShowIssueOut{
		Issue: issue, Labels: labelNames,
		ScheduledOnDate: scheduledOnDate, DeadlineOnDate: deadlineOnDate,
	}
	successor, err := closeSuccessor(ctx, cfg.DB, &projectNames{store: cfg.DB, byID: map[int64]string{}}, issue)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	out.Body.Issue.Successor = successor
	var includeDeletedSourceIssueID int64
	if includeDeleted && issue.DeletedAt != nil {
		includeDeletedSourceIssueID = issue.ID
	}
	opts := commentref.Options{}
	if len(selectors) > 0 {
		opts = selectors[0]
	}
	query := db.CommentGraphQuery{
		ProjectID:                   issue.ProjectID,
		IncludeDeletedSourceIssueID: includeDeletedSourceIssueID,
		VerdictClosure:              true,
	}
	if opts.Thread == "" && opts.Inbound == "" && opts.Since == "" {
		query.SelectedIssueID = issue.ID
	}
	records, err := httpd.ReadCommentRecords(ctx, cfg.DB, query)
	if err != nil {
		return nil, err
	}
	v := commentref.Evaluate(records, issue.UID)
	v.Required = db.VerificationRequired(issue)
	if issue.Status == "closed" {
		effective, err := effectiveCloseEventForShow(ctx, cfg.DB, issue)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if effective != nil {
			latest, err := httpd.ScopedMutationEvent(ctx, cfg.DB, effective)
			if err != nil {
				return nil, err
			}
			if latest != nil {
				handleByUID := make(map[string]string, len(records))
				for _, r := range records {
					if r.IssueUID == issue.UID {
						handleByUID[r.UID] = commentref.HandleForIssue(r.Handle, r.IssueUID, r.IssueShortID, issue.UID)
					}
				}
				for _, e := range closePayloadEvidence(latest.Payload) {
					if (e.Type == "confirmed" || e.Type == "refuted") && handleByUID[e.Comment] != "" {
						e.Comment = handleByUID[e.Comment]
					}
					out.Body.CloseEvidence = append(out.Body.CloseEvidence, api.RetainedEvidence(e))
					if e.Type == "confirmed" || e.Type == "refuted" {
						v.Evidence = append(v.Evidence, db.VerdictEvidence{Type: e.Type, Comment: e.Comment})
					}
				}
				out.Body.CloseEventUID = latest.UID
			}
		}
	}
	httpd.RecordVerificationResponseScope(ctx, records, issue.UID, &v)
	if v.Activity || v.Required || len(v.Evidence) > 0 {
		out.Body.Verification = &v
	}
	selected, err := commentref.Select(records, issue.UID, opts)
	if err != nil {
		return nil, httpd.CommentReferenceError(err)
	}
	httpd.RecordCommentResponseScope(ctx, records, selected.Comments)
	out.Body.Comments = selected.Comments
	out.Body.CommentsTruncated = selected.Truncated
	out.Body.Links = links
	out.Body.Labels = labels
	out.Body.Parent = parent
	out.Body.WebURL = httpd.IssueWebURL(cfg, issue.UID)
	addIssueWebURLs(cfg, childOuts)
	out.Body.Children = childOuts
	claimRelevant, err := claimapi.ShowIssueClaimRelevant(ctx, cfg.DB, issue.ProjectID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if !claimRelevant {
		return out, nil
	}
	if issue.DeletedAt != nil {
		return out, nil
	}
	if cfg.Auth.Token == "" && cfg.InsecureReadonly {
		return out, nil
	}
	refreshedHubNow, timedClaimActor, err := claimapi.RefreshShowClaimStatus(ctx, cfg, issue)
	if err != nil {
		return nil, err
	}
	out.Body.TimedClaimActor = timedClaimActor
	if err := hydrateClaimViolationsForIssue(ctx, cfg.DB, issue, out); err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if err := claimapi.HydrateClaimOutForIssue(ctx, cfg, issue, out); err != nil {
		return nil, err
	}
	if refreshedHubNow != nil && (out.Body.Lease != nil || len(out.Body.PendingLeases) > 0) {
		out.Body.LeaseHubNow = refreshedHubNow
	}
	return out, nil
}

func hydrateClaimViolationsForIssue(ctx context.Context, store db.Storage, issue db.Issue, out *api.ShowIssueResponse) error {
	violations, count, err := store.UnresolvedClaimViolationsForIssue(ctx, issue.ProjectID, issue.UID, 3)
	if err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	out.Body.LeaseViolations = claimViolationOuts(violations)
	out.Body.LeaseViolationCount = &count
	return nil
}

func claimViolationOuts(violations []db.ClaimViolationSummary) []api.ClaimViolationOut {
	out := make([]api.ClaimViolationOut, 0, len(violations))
	for _, v := range violations {
		out = append(out, api.ClaimViolationOut{
			EventID:                    v.EventID,
			EventUID:                   v.EventUID,
			IssueUID:                   v.IssueUID,
			ShortID:                    v.IssueShortID,
			OffendingEventUID:          v.OffendingEventUID,
			OffendingEventType:         v.OffendingEventType,
			OffendingOriginInstanceUID: v.OffendingOriginInstanceUID,
			Actor:                      v.Actor,
			Reason:                     v.Reason,
			At:                         v.At,
		})
	}
	return out
}

func issueRefFromDB(iss db.Issue, projectName string) api.IssueRef {
	return api.IssueRef{
		UID:         iss.UID,
		ShortID:     iss.ShortID,
		QualifiedID: httpd.QualifiedID(projectName, iss.ShortID),
		Title:       iss.Title,
		Status:      iss.Status,
	}
}

func loadParentRef(ctx context.Context, store db.Storage, issue db.Issue) (*api.IssueRef, error) {
	link, err := store.ParentOf(ctx, issue.ID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return loadParentByID(ctx, store, link.ToIssueID)
}

func loadParentByID(ctx context.Context, store db.Storage, id int64) (*api.IssueRef, error) {
	parent, err := store.IssueByID(ctx, id)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	allowed, scoped, err := httpd.IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	if scoped {
		if _, ok := allowed[parent.ID]; !ok {
			return nil, nil
		}
	}
	project, err := store.ProjectByID(ctx, parent.ProjectID)
	if err != nil {
		return nil, err
	}
	ref := issueRefFromDB(parent, project.Name)
	db.RecordIssueScopeTarget(ctx, parent.ID)
	return &ref, nil
}

// hydrateIssueOutsCrossProject hydrates labels/parent/child-counts for issues
// that may span multiple projects. Per-project hydration helpers
// (LabelsByIssues, RelationshipsByIssues) all scope by
// project_id, so we group by ProjectID and run them per group, then assemble
// the IssueOut slice in the input order. Realistic project counts are tiny
// (≤10) so the per-group cost is bounded.
func hydrateIssueOutsCrossProject(ctx context.Context, store db.Storage, defaultTimezone string, issues []db.Issue) ([]api.IssueOut, error) {
	if len(issues) == 0 {
		return []api.IssueOut{}, nil
	}
	byProject := map[int64][]db.Issue{}
	for _, iss := range issues {
		byProject[iss.ProjectID] = append(byProject[iss.ProjectID], iss)
	}
	rowsByID := make(map[int64]api.IssueOut, len(issues))
	for projectID, group := range byProject {
		hydrated, err := hydrateIssueOuts(ctx, store, defaultTimezone, projectID, group)
		if err != nil {
			return nil, err
		}
		for _, row := range hydrated {
			rowsByID[row.ID] = row
		}
	}
	out := make([]api.IssueOut, len(issues))
	for i, iss := range issues {
		out[i] = rowsByID[iss.ID]
	}
	return out, nil
}

// projectNames memoizes ProjectByID name lookups for one response
// assembly; peers may span several projects per issue.
type projectNames struct {
	store db.Storage
	byID  map[int64]string
	// active caches whether each project is unarchived. It is separate from
	// byID because other callers pre-fill names without checking archive state.
	active map[int64]bool
}

// live reports whether the project is not archived, loading it once per id.
func (c *projectNames) live(ctx context.Context, id int64) (bool, error) {
	if ok, cached := c.active[id]; cached {
		return ok, nil
	}
	p, err := c.store.ProjectByID(ctx, id)
	if err != nil {
		return false, err
	}
	if c.active == nil {
		c.active = map[int64]bool{}
	}
	c.active[id] = p.DeletedAt == nil
	return p.DeletedAt == nil, nil
}

func (c *projectNames) name(ctx context.Context, id int64) (string, error) {
	if n, ok := c.byID[id]; ok {
		return n, nil
	}
	ctx, err := httpd.AuthorizeHostProjectScope(ctx, []int64{id}, nil, false)
	if err != nil {
		return "", err
	}
	p, err := c.store.ProjectByID(ctx, id)
	if err != nil {
		return "", err
	}
	if c.byID == nil {
		c.byID = map[int64]string{}
	}
	c.byID[p.ID] = p.Name
	return p.Name, nil
}

// linkPeerFor resolves a db.Issue into a fully-populated api.LinkPeer using a
// per-request projectNames cache. Project and QualifiedID are always set.
func linkPeerFor(ctx context.Context, names *projectNames, iss db.Issue) (api.LinkPeer, error) {
	return linkPeerForLinked(ctx, names, db.LinkedIssue{
		ID: iss.ID, UID: iss.UID, ProjectID: iss.ProjectID, ShortID: iss.ShortID, Status: iss.Status,
	})
}

func linkPeerForLinked(ctx context.Context, names *projectNames, iss db.LinkedIssue) (api.LinkPeer, error) {
	db.RecordIssueScopeTarget(ctx, iss.ID)
	project, err := names.name(ctx, iss.ProjectID)
	if err != nil {
		return api.LinkPeer{}, err
	}
	return api.LinkPeer{
		UID:         iss.UID,
		ShortID:     iss.ShortID,
		Project:     project,
		QualifiedID: httpd.QualifiedID(project, iss.ShortID),
		Status:      iss.Status,
	}, nil
}

// collectLinkPeers resolves all peer issue IDs referenced by the relationship
// records into a single id→LinkPeer cache.
func collectLinkPeers(
	ctx context.Context,
	store db.Storage,
	names *projectNames,
	relationships map[int64]db.IssueRelationships,
) (map[int64]api.LinkPeer, error) {
	wanted := map[int64]struct{}{}
	for _, rel := range relationships {
		for _, id := range slices.Concat(rel.Blocks, rel.BlockedBy, rel.Related) {
			wanted[id] = struct{}{}
		}
		if rel.ParentIssueID != nil {
			wanted[*rel.ParentIssueID] = struct{}{}
		}
	}
	ids := slices.Sorted(maps.Keys(wanted))
	issues, err := store.LinkedIssuesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	cache := make(map[int64]api.LinkPeer, len(ids))
	for _, id := range ids {
		issue, ok := issues[id]
		if !ok {
			// The peer was purged, or moved out of the caller's projects, after
			// the relationships were read.
			return nil, db.ErrNotFound
		}
		cache[id], err = linkPeerForLinked(ctx, names, issue)
		if err != nil {
			return nil, err
		}
	}
	return cache, nil
}

func hydrateIssueOuts(ctx context.Context, store db.Storage, defaultTimezone string, projectID int64, issues []db.Issue) ([]api.IssueOut, error) {
	ctx, err := httpd.AuthorizeHostProjectScope(ctx, []int64{projectID}, nil, false)
	if err != nil {
		return nil, err
	}
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(issues))
	for i, iss := range issues {
		ids[i] = iss.ID
		db.RecordIssueScopeTarget(ctx, iss.ID)
	}
	labelsByID, err := store.LabelsByIssues(ctx, projectID, ids)
	if err != nil {
		return nil, err
	}
	relationships, err := store.RelationshipsByIssues(ctx, ids)
	if err != nil {
		return nil, err
	}
	allowed, scoped, err := httpd.IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	// A limited caller's counts come from the child rows, because the check
	// before release covers those rows and not the earlier counts. A caller
	// without limits keeps the counts.
	children := map[int64][]db.LinkedIssue{}
	if scoped || httpd.AccessControlled(ctx) {
		parentIDs := slices.DeleteFunc(slices.Clone(ids), func(id int64) bool {
			return relationships[id].Children.Total == 0
		})
		children, err = store.LinkedChildrenByIssues(ctx, parentIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range parentIDs {
			rel := relationships[id]
			rel.Children = db.ChildCounts{}
			for _, child := range children[id] {
				if _, ok := allowed[child.ID]; scoped && !ok {
					continue
				}
				db.RecordIssueScopeTarget(ctx, child.ID)
				rel.Children.Total++
				if child.Status == "open" {
					rel.Children.Open++
				}
			}
			relationships[id] = rel
		}
	}
	if scoped {
		for _, issue := range issues {
			rel := relationships[issue.ID]
			rel.Blocks = filterAllowedIssueIDs(rel.Blocks, allowed)
			rel.BlockedBy = filterAllowedIssueIDs(rel.BlockedBy, allowed)
			rel.Related = filterAllowedIssueIDs(rel.Related, allowed)
			if rel.ParentIssueID != nil {
				if _, ok := allowed[*rel.ParentIssueID]; !ok {
					rel.ParentIssueID = nil
				}
			}
			relationships[issue.ID] = rel
		}
	}
	if err := authorizeHostChildProjects(ctx, issues, relationships, children); err != nil {
		return nil, err
	}
	// Gather peer ids referenced by any relationship so we can resolve each
	// to a fully-populated LinkPeer in one pass.
	names := &projectNames{store: store, byID: map[int64]string{project.ID: project.Name}}
	peerCache, err := collectLinkPeers(ctx, store, names, relationships)
	if err != nil {
		return nil, err
	}
	dates := newPlanningDateResolver(store, defaultTimezone)
	out := make([]api.IssueOut, len(issues))
	for i, iss := range issues {
		rel := relationships[iss.ID]
		scheduledOnDate, deadlineOnDate, err := dates.resolve(ctx, iss)
		if err != nil {
			return nil, err
		}
		row := api.IssueOut{
			Issue:       iss,
			QualifiedID: httpd.QualifiedID(project.Name, iss.ShortID),
			Labels:      labelsByID[iss.ID],
			Blocks:      peerSlice(peerCache, rel.Blocks),
			BlockedBy:   peerSlice(peerCache, rel.BlockedBy),
			Related:     peerSlice(peerCache, rel.Related),
			// Blocked is server-computed display state (ready predicate),
			// kept separate from the full blocked_by hydration above.
			Blocked:         rel.ActivelyBlocked,
			ScheduledOnDate: scheduledOnDate,
			DeadlineOnDate:  deadlineOnDate,
		}
		if row.Successor, err = closeSuccessor(ctx, store, names, iss); err != nil {
			return nil, err
		}
		if rel.ParentIssueID != nil {
			if peer, ok := peerCache[*rel.ParentIssueID]; ok {
				p := peer
				row.Parent = &p
			}
		}
		if counts := rel.Children; counts.Total > 0 {
			row.ChildCounts = &counts
		}
		out[i] = row
	}
	return out, nil
}

// authorizeHostChildProjects expands the request scope to every project that
// contributes to the child-count projection. Child links can cross project
// boundaries even though the list itself is project-scoped.
func authorizeHostChildProjects(
	ctx context.Context,
	issues []db.Issue,
	relationships map[int64]db.IssueRelationships,
	children map[int64][]db.LinkedIssue,
) error {
	projectIDs := make([]int64, 0)
	for _, issue := range issues {
		if relationships[issue.ID].Children.Total == 0 {
			continue
		}
		for _, child := range children[issue.ID] {
			projectIDs = httpd.AppendUniqueInt64(projectIDs, child.ProjectID)
		}
	}
	_, err := httpd.AuthorizeHostProjectScope(ctx, projectIDs, nil, false)
	return err
}

// peerSlice projects a slice of peer issue ids onto LinkPeer entries using
// the cache, in the same order. Missing ids (the cache miss case) yield a
// zero-value LinkPeer rather than a panic so a transient lookup gap doesn't
// crash the list handler.
func peerSlice(cache map[int64]api.LinkPeer, ids []int64) []api.LinkPeer {
	if len(ids) == 0 {
		return nil
	}
	out := make([]api.LinkPeer, 0, len(ids))
	for _, id := range ids {
		out = append(out, cache[id])
	}
	return out
}

func filterAllowedIssueIDs(ids []int64, allowed map[int64]struct{}) []int64 {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := allowed[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// loadLinkOuts fetches every link involving issueID, resolving both endpoint
// peers in one batch so the wire response carries a fully-populated LinkPeer
// (UID + short_id + project + qualified_id) for each side.
func loadLinkOuts(ctx context.Context, store db.Storage, issueID int64) ([]api.LinkOut, error) {
	rows, err := store.LinksByIssue(ctx, issueID)
	if err != nil {
		return nil, err
	}
	allowed, scoped, err := httpd.IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	visible := make([]db.Link, 0, len(rows))
	wanted := make(map[int64]struct{}, len(rows)+1)
	for _, l := range rows {
		if scoped {
			if _, ok := allowed[l.FromIssueID]; !ok {
				continue
			}
			if _, ok := allowed[l.ToIssueID]; !ok {
				continue
			}
		}
		visible = append(visible, l)
		wanted[l.FromIssueID] = struct{}{}
		wanted[l.ToIssueID] = struct{}{}
	}
	if len(visible) == 0 {
		return []api.LinkOut{}, nil
	}
	ids := slices.Sorted(maps.Keys(wanted))
	issues, err := store.LinkedIssuesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	names := &projectNames{store: store}
	peers := make(map[int64]api.LinkPeer, len(ids))
	for _, id := range ids {
		issue, ok := issues[id]
		if !ok {
			return nil, db.ErrNotFound
		}
		peers[id], err = linkPeerForLinked(ctx, names, issue)
		if err != nil {
			return nil, err
		}
	}
	out := make([]api.LinkOut, 0, len(visible))
	for _, l := range visible {
		out = append(out, api.LinkOut{
			ID:        l.ID,
			From:      peers[l.FromIssueID],
			To:        peers[l.ToIssueID],
			Type:      l.Type,
			Author:    l.Author,
			CreatedAt: l.CreatedAt,
		})
	}
	return out, nil
}

// idempotencyWindow is the 7-day lookback per spec §3.6.
const idempotencyWindow = 7 * 24 * time.Hour

// tryIdempotencyMatch runs the §3.6 idempotency lookup. Returns the fingerprint
// (so the caller can fold it into the issue.created event payload) and, when a
// prior issue exists for the key, a complete reuse-envelope MutationResponse
// (the caller should return it directly). Returns the relevant 409 wire error
// for mismatch / soft-deleted cases. When IdempotencyKey is empty, returns
// ("", nil, nil) so the caller falls through to the look-alike check.
func tryIdempotencyMatch(ctx context.Context, cfg httpd.Config, in *api.CreateIssueRequest,
	links []db.InitialLink) (string, *api.MutationResponse, error) {
	if in.IdempotencyKey == "" {
		return "", nil, nil
	}
	// Compute both fingerprint forms: the new (deduped) form is what we
	// write for fresh creates and what most retries should match. The legacy
	// (non-deduped) form is what idempotency events produced before kata#1's
	// dedupe-in-Fingerprint change carry. Lookup accepts either so a retry
	// inside the existing idempotency window after upgrade doesn't trip
	// idempotency_mismatch on a logically-equivalent request.
	//
	// Known asymmetry: if a pre-kata#1 request stored a fingerprint over
	// duplicate-bearing links (e.g. `[A, A]`) and the post-upgrade retry
	// sends the same intent in deduped form (`[A]`), neither computed
	// fingerprint matches the stored hash because the stored hash captured
	// the duplicate cardinality and we cannot reconstruct it from the
	// retry alone. Surfaces as 409 idempotency_mismatch; the user resolves
	// it by sending a fresh key. The window self-heals after 7 days, so
	// this only affects retries crossing the upgrade boundary within the
	// window. Storing the count alongside the hash on new writes does not
	// help pre-upgrade entries, so we accept the gap rather than complicate
	// the storage shape.
	// Metadata is part of the identity: create now persists it, so a replay
	// with the same key but different metadata must surface as a mismatch
	// (409) rather than silently reusing the original issue. The metadata
	// section is omitted from the canonical bytes when empty, so metadata-free
	// requests still match fingerprints stored before this change.
	fp := db.Fingerprint(in.Body.Title, in.Body.Body, in.Body.Owner, in.Body.Labels, links, in.Body.Priority, in.Body.Metadata)
	fpLegacy := db.FingerprintLegacy(in.Body.Title, in.Body.Body, in.Body.Owner, in.Body.Labels, links, in.Body.Priority, in.Body.Metadata)
	since := time.Now().Add(-idempotencyWindow)
	match, err := cfg.DB.LookupIdempotency(ctx, in.ProjectID, in.IdempotencyKey, since)
	if err != nil {
		return "", nil, httpd.InternalAPIError(err)
	}
	if match == nil {
		return fp, nil, nil
	}
	matchedIssue, err := cfg.DB.IssueByID(ctx, match.IssueID)
	if err != nil {
		return "", nil, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedIssue(ctx, cfg.DB, matchedIssue); err != nil {
		return "", nil, err
	}
	if match.Fingerprint != fp && match.Fingerprint != fpLegacy {
		// Resolve the prior issue so the mismatch envelope carries UID +
		// short_id + qualified_id rather than the dropped numeric ref.
		prior := matchedIssue
		priorProject, err := cfg.DB.ProjectByID(ctx, prior.ProjectID)
		if err != nil {
			return "", nil, httpd.InternalAPIError(err)
		}
		return "", nil, api.NewError(409, "idempotency_mismatch",
			"idempotency key matched a prior issue with a different fingerprint",
			"use a fresh --idempotency-key, or repeat the original create exactly",
			map[string]any{
				"uid":          prior.UID,
				"short_id":     prior.ShortID,
				"qualified_id": httpd.QualifiedID(priorProject.Name, prior.ShortID),
			})
	}
	existing := matchedIssue
	if existing.DeletedAt != nil {
		existingProject, err := cfg.DB.ProjectByID(ctx, existing.ProjectID)
		if err != nil {
			return "", nil, httpd.InternalAPIError(err)
		}
		return "", nil, api.NewError(409, "idempotency_deleted",
			"idempotency key matched a soft-deleted issue",
			"run `kata restore "+existing.ShortID+"` or use a fresh key",
			map[string]any{
				"uid":          existing.UID,
				"short_id":     existing.ShortID,
				"qualified_id": httpd.QualifiedID(existingProject.Name, existing.ShortID),
			})
	}
	// Copy the Event off the *IdempotencyMatch struct so OriginalEvent has a
	// stable address that doesn't alias the lookup result.
	origCopy := match.Event
	original, err := httpd.ScopedMutationEvent(ctx, cfg.DB, &origCopy)
	if err != nil {
		return "", nil, err
	}
	out := &api.MutationResponse{}
	out.Body.Issue = existing
	out.Body.Event = nil
	out.Body.OriginalEvent = original
	out.Body.Changed = false
	out.Body.Reused = true
	return fp, out, nil
}

// lookalikeMatch is an existing issue the create look-alike check matched.
type lookalikeMatch struct {
	issue      db.Issue
	score      float64
	exactTitle bool
}

// refuses reports whether the match stops a create. Recurring work reuses the
// title of a closed issue, so a closed match needs similar text as well.
func (m lookalikeMatch) refuses() bool {
	return m.issue.Status != "closed" || m.score >= similarity.Threshold
}

// matchLookalikes scores exact full-title matches and SearchFTSAny results
// over the scorer's 500-code-point title and body prefixes. OR retrieval keeps
// near-duplicates that differ by a token. An issue matches when
// similarity.SameTitle holds for its title and the new one, or when its score
// is at or above 0.7; with lookalike_body=ignore the score is the title
// overlap alone. Matches come back highest score first, then most recently
// updated; nil when nothing matched. Spec §3.7.
func matchLookalikes(ctx context.Context, cfg httpd.Config, in *api.CreateIssueRequest) ([]lookalikeMatch, error) {
	// A duplicate refusal itself discloses an issue. Check only the project
	// being searched, keeping the create's scope and transaction fence intact.
	if host, ok := ctx.Value(httpd.HostAccessStateContextKey{}).(*httpd.HostAccessState); ok {
		policy, ok := httpd.LookupHostOperationPolicy("listIssues")
		if !ok {
			return nil, httpd.HostAccessError(ctx, nil, "access decision unavailable")
		}
		read := host.Request
		read.Operation = httpd.HostOperation{
			ID: "listIssues", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/issues",
			PathParams: map[string]string{"project_id": strconv.FormatInt(in.ProjectID, 10)},
			ProjectIDs: []int64{in.ProjectID}, Policy: policy,
		}
		if _, err := host.Controller.Authorize(ctx, read); errors.Is(err, httpd.ErrHostAccessDenied) {
			return nil, nil
		} else if err != nil {
			return nil, httpd.HostAccessError(ctx, err, "access decision unavailable")
		}
	}
	// lookalike_body=ignore: the caller's body is fixed text shared by its
	// other issues, so it takes no part in retrieval or scoring.
	ignoreBody := in.Body.LookalikeBody == "ignore"
	body := in.Body.Body
	if ignoreBody {
		body = ""
	}
	candidates, err := cfg.DB.SearchFTSAny(ctx, db.SearchFTSParams{
		ProjectID: in.ProjectID, Query: similarity.LookalikeQuery(in.Body.Title, body),
		TitleQuery: similarity.TitlePrefix(in.Body.Title), TitleBody: body, TitleOnly: ignoreBody,
		Limit: 20, ExcludeLabels: in.Body.LookalikeExcludeLabels, IssueScope: httpd.IssueScopeFromContext(ctx),
	})
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	var matched []lookalikeMatch
	addMatch := func(issue db.Issue) {
		var score float64
		if ignoreBody {
			score = similarity.TitleScore(in.Body.Title, issue.Title)
		} else {
			score = similarity.Score(in.Body.Title, in.Body.Body, issue.Title, issue.Body)
		}
		exactTitle := similarity.SameTitle(in.Body.Title, issue.Title)
		if exactTitle || score >= similarity.Threshold {
			matched = append(matched, lookalikeMatch{issue: issue, score: score, exactTitle: exactTitle})
		}
	}
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		seen[c.Issue.UID] = true
		addMatch(c.Issue)
	}
	titleHasWord := similarity.TitlePrefix(in.Body.Title) == in.Body.Title && titleHasPortableToken(in.Body.Title)
	// An underfull FTS page already includes every issue sharing a title token.
	if len(matched) < 20 && (len(candidates) == 20 || !titleHasWord) {
		exact, err := cfg.DB.ListIssues(ctx, db.ListIssuesParams{
			ProjectID: in.ProjectID, ExactTitle: in.Body.Title, Limit: 20,
			ShortestBodyFirst: true, ExcludeLabels: in.Body.LookalikeExcludeLabels, IssueScope: httpd.IssueScopeFromContext(ctx),
		})
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		for _, issue := range exact {
			if !seen[issue.UID] {
				addMatch(issue)
				if len(matched) == 20 {
					break
				}
			}
		}
	}
	slices.SortStableFunc(matched, func(a, b lookalikeMatch) int {
		return cmp.Or(cmp.Compare(b.score, a.score), b.issue.UpdatedAt.Compare(a.issue.UpdatedAt))
	})
	return matched, nil
}

// lookalikeCloseMessageRunes bounds the close prose a candidate carries.
const lookalikeCloseMessageRunes = 160

// lookalikeCandidates builds the candidate list a create returns for its
// look-alike matches. Labels, lease holders and close messages are read once
// for the whole list. For restricted callers, the shared notification filter
// can still check access to each distinct issue referenced by reply metadata.
func lookalikeCandidates(ctx context.Context, cfg httpd.Config, projectID int64, projectName string, matches []lookalikeMatch) ([]api.LookalikeCandidate, error) {
	candidates := make([]api.LookalikeCandidate, len(matches))
	ids := make([]int64, len(matches))
	var closedUIDs []string
	for i, m := range matches {
		candidates[i] = api.LookalikeCandidate{
			IssueRef: issueRefFromDB(m.issue, projectName), Score: m.score, ExactTitle: m.exactTitle,
			Metadata: db.JSONBlob("{}"), Labels: []string{},
		}
		ids[i] = m.issue.ID
		if m.issue.Status == "closed" {
			closedUIDs = append(closedUIDs, m.issue.UID)
		}
	}
	// Embedded hosts that allowed the lookup get only the scored reference.
	if httpd.HostAccessGoverns(ctx) {
		return candidates, nil
	}
	labels, err := cfg.DB.LabelsByIssues(ctx, projectID, ids)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	// Leases exist only in hub and spoke projects, as on show.
	var claims map[int64]db.IssueClaim
	leased, err := claimapi.ShowIssueClaimRelevant(ctx, cfg.DB, projectID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if leased {
		if claims, err = cfg.DB.LiveClaimsByIssues(ctx, projectID, ids); err != nil {
			return nil, httpd.InternalAPIError(err)
		}
	}
	// Close prose is history content. A caller with restricted reads may not
	// see every event of an issue, so it gets no close message.
	var closeMessages map[string]string
	if len(closedUIDs) > 0 && !httpd.NotificationReadRestricted(ctx) {
		if closeMessages, err = cfg.DB.EffectiveCloseMessages(ctx, projectID, closedUIDs); err != nil {
			return nil, httpd.InternalAPIError(err)
		}
	}
	now := time.Now().UTC()
	for i, m := range matches {
		candidate := &candidates[i]
		candidate.ClosedReason, candidate.Owner, candidate.Metadata = m.issue.ClosedReason, m.issue.Owner, m.issue.Metadata
		if issueLabels := labels[m.issue.ID]; issueLabels != nil {
			candidate.Labels = issueLabels
		}
		candidate.CloseMessage = textcut.PrefixRunes(closeMessages[m.issue.UID], lookalikeCloseMessageRunes)
		// The read does not expire timed leases; one past its expiry is not held.
		if claim, ok := claims[m.issue.ID]; ok && (claim.ClaimKind != "timed" || claim.ExpiresAt == nil || claim.ExpiresAt.After(now)) {
			candidate.Holder = claim.Holder
		}
	}
	return candidates, nil
}

// titleHasPortableToken accepts ASCII letters, digits, and spaces, with at
// least one letter or digit. SQLite unicode61 and PostgreSQL simple search
// both index these titles. Punctuation and Unicode keep the exact-title fallback.
func titleHasPortableToken(title string) bool {
	return !strings.ContainsFunc(title, func(r rune) bool {
		return r > unicode.MaxASCII || r != ' ' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) &&
		strings.ContainsFunc(title, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// formatDuplicateMessage produces a singular/plural-aware human message for
// the duplicate_candidates 409 response.
func formatDuplicateMessage(n int) string {
	if n == 1 {
		return "1 existing issue matches this title"
	}
	return strconv.Itoa(n) + " existing issues match this title"
}

func addIssueWebURLs(cfg httpd.Config, issues []api.IssueOut) {
	for i := range issues {
		issues[i].WebURL = httpd.IssueWebURL(cfg, issues[i].UID)
	}
}
