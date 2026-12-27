package issueapi

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

func wrapHubSearchError(err error) error {
	_, transport := errors.AsType[*url.Error](err)
	return &search.HubSearchError{Err: err, Unreachable: transport || errors.Is(err, claimapi.ErrClaimHubTransportUnavailable)}
}

// registerSearchHandlers installs GET /api/v1/projects/{id}/search. Returns the
// spec §4.10 envelope: query echo, effective mode, optional degraded fields,
// and ranked results with mode-scoped score + matched_in. The lexical and
// vector legs run concurrently; see Hybrid.
func registerSearchHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "searchIssues",
		Description: "Semantic search fails when search by meaning cannot run. Hybrid search returns keyword matches with degraded_reason unless local provider credentials fail, search by meaning is off, the hub is busy, the index is unavailable, credentials restrict issue access, or filters exhaust the candidate limit. A shared project's hub can return keyword matches with its provider's credential error as the reason.",
		Errors:      []int{400, 401, 403, 404, 503},
		Responses: map[string]*huma.Response{
			"default": {Description: "Error"},
		},
		Method: "GET",
		Path:   "/api/v1/projects/{project_id}/search",
	}, func(ctx context.Context, in *api.SearchRequest) (*api.SearchResponse, error) {
		if strings.TrimSpace(in.Query) == "" {
			return nil, api.NewError(400, "validation",
				"query parameter q must be non-empty", "", nil)
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		mode := in.Mode
		binding, bindingErr := cfg.DB.FederationBindingByProject(ctx, in.ProjectID)
		if bindingErr != nil && !errors.Is(bindingErr, db.ErrNotFound) {
			return nil, httpd.InternalAPIError(bindingErr)
		}
		state := cfg.Search()
		direct := bindingErr == nil && binding.IsDirectSpoke() && !state.EmbeddingsOff
		if httpd.InsecureReadonlyRequest(ctx) && (state.Embedder != nil || direct) {
			switch mode {
			case "hybrid", "semantic":
				return nil, api.NewError(401, "auth_required",
					"semantic search requires authentication; daemon is in --insecure-readonly mode", "", nil)
			case "", "auto":
				mode = "lexical"
			}
		}

		if !direct && cfg.EmbeddingUnavailableReason != "" && (mode == "semantic" || mode == "hybrid") {
			return nil, api.NewError(503, "unavailable", cfg.EmbeddingUnavailableReason, "", nil)
		}
		stable := in.Sort == "oldest"
		if (stable && in.Mode != "lexical") || (in.Cursor != "" && !stable) {
			return nil, api.NewError(400, "validation", "cursor pagination requires mode=lexical and sort=oldest", "", nil)
		}
		probeLimit, err := httpd.PageProbeLimit(limit)
		if err != nil {
			return nil, err
		}
		var res search.HybridResult
		hash := ""
		remoteURLs := map[string]string{}
		var hubMode, hubDegradedReason string
		if stable {
			params := db.SearchFTSParams{ProjectID: in.ProjectID, Query: in.Query, Status: in.Status, IncludeDeleted: in.IncludeDeleted, Labels: in.Labels, ExcludeLabels: in.ExcludeLabels, IssueScope: httpd.IssueScopeFromContext(ctx), StableOrder: true, CurrentProjectClosesOnly: httpd.HostAccessGoverns(ctx)}
			normalized := params
			normalized.Labels = httpd.NormalizePageStrings(in.Labels, true)
			normalized.ExcludeLabels = httpd.NormalizePageStrings(in.ExcludeLabels, true)
			hash = pagination.Fingerprint(struct {
				Instance string
				Filters  db.SearchFTSParams
			}{cfg.DB.InstanceUID(), normalized})
			params.After, err = pagination.Decode(in.Cursor, hash)
			if err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
			params.Limit = probeLimit
			res.Hits, err = cfg.DB.SearchFTS(ctx, params)
			res.Mode = search.ModeLexical
		} else {
			params := search.HybridParams{
				ProjectID: in.ProjectID, Query: in.Query, Limit: limit, ProbeLimit: probeLimit,
				IncludeDeleted: in.IncludeDeleted, Requested: mode, Downloading: state.Downloading,
				Labels: in.Labels, ExcludeLabels: in.ExcludeLabels, Status: in.Status,
				IssueScope:              httpd.IssueScopeFromContext(ctx),
				EmbeddingProjectAllowed: cfg.EmbeddingProjectAllowed,
			}
			if direct {
				params.HubMode = &hubMode
				params.Hub = func(ctx context.Context, p search.HybridParams, fetch int) ([]api.FederationSearchHit, bool, error) {
					// Stay under the 5 s local caller budget so the lexical fallback reaches the caller.
					ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
					defer cancel()
					client, cred, err := claimapi.ClaimForwardClient(ctx, cfg, binding)
					if err != nil {
						return nil, false, wrapHubSearchError(err)
					}
					body, err := client.SearchShared(ctx, cred.HubProjectID, p, fetch)
					if err != nil {
						return nil, false, wrapHubSearchError(err)
					}
					hubMode, hubDegradedReason = body.Mode, body.DegradedReason
					for _, hit := range body.Hits {
						remoteURLs[hit.Issue.UID] = hit.WebURL
					}
					return body.Hits, body.Bounded, nil
				}
			}
			res, err = search.Hybrid(ctx, cfg.DB, state.VectorIndex, state.Embedder, params)
		}
		if err != nil {
			if busy := httpd.ForwardedHubBusy(err); busy != nil {
				return nil, busy
			}
			if me, ok := errors.AsType[*search.ModeError](err); ok {
				kind := "validation"
				if me.Status() == 503 {
					kind = "unavailable"
				}
				if me.Code != "" {
					kind = me.Code
				}
				return nil, api.NewError(me.Status(), kind, me.Error(), "", nil)
			}
			return nil, httpd.InternalAPIError(err)
		}
		if !direct {
			search.MarkEmbeddingUnavailable(&res, cfg.EmbeddingUnavailableReason, mode)
		}
		if hubDegradedReason != "" {
			res.Degraded, res.DegradedReason = true, "hub search: "+hubDegradedReason
		}
		more := len(res.Hits) > limit
		incomplete := more || res.Degraded || res.CandidateCapReached
		if res.Mode != search.ModeLexical {
			incomplete = incomplete || in.IncludeDeleted
			if !incomplete && direct && binding.PushEnabled {
				pending, _, err := cfg.DB.PendingFederationPushStats(ctx, in.ProjectID, cfg.DB.InstanceUID(), binding.PushCursorEventID)
				if err != nil {
					return nil, httpd.InternalAPIError(err)
				}
				incomplete = pending > 0
			}
		}
		page := api.PageMetadata{Complete: !incomplete, Truncated: incomplete}
		if more {
			res.Hits = res.Hits[:limit]
			if stable {
				last := res.Hits[len(res.Hits)-1].Issue
				page.NextCursor = pagination.Encode(pagination.Position{CreatedAt: last.CreatedAt, ID: last.ID}, hash)
			}
		}
		// A missing or edited comment must not discard the search page.
		commentsErr := cfg.DB.SearchComments(ctx, db.SearchFTSParams{ProjectID: in.ProjectID, Query: in.Query, IssueScope: httpd.IssueScopeFromContext(ctx), IncludeDeleted: in.IncludeDeleted}, res.Hits)
		if commentsErr != nil {
			cfg.EffectiveLogger().WarnContext(ctx, "search results omitted matching comments", "err", commentsErr)
		}
		out := &api.SearchResponse{EmbeddingsConfigured: strconv.FormatBool(state.Embedder != nil || direct || state.Downloading)}
		out.Body.PageMetadata = page
		out.Body.Query = in.Query
		out.Body.Mode = string(res.Mode)
		out.Body.Degraded = res.Degraded
		out.Body.DegradedReason = res.DegradedReason
		out.Body.Results = make([]api.SearchHit, 0, len(res.Hits))
		names := &projectNames{store: cfg.DB, byID: map[int64]string{}}
		localIDs := make([]int64, 0, len(res.Hits))
		for _, c := range res.Hits {
			if c.Issue.ID != 0 && !c.Remote {
				localIDs = append(localIDs, c.Issue.ID)
			}
		}
		var relationships map[int64]db.IssueRelationships
		if len(localIDs) > 0 {
			relationships, err = cfg.DB.RelationshipsByIssues(ctx, localIDs)
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
		}
		for _, c := range res.Hits {
			webURL := remoteURLs[c.Issue.UID]
			var successor *api.IssueRef
			blocked := false
			if c.Issue.ID != 0 {
				webURL = httpd.IssueWebURL(cfg, c.Issue.UID)
				// A hit taken from the hub carries the hub's status under the
				// local ID, and local close evidence may predate it. A hit whose
				// local row survived the merge agrees with that evidence.
				if !c.Remote {
					var err error
					if successor, err = closeSuccessor(ctx, cfg.DB, names, c.Issue); err != nil {
						return nil, httpd.InternalAPIError(err)
					}
					blocked = relationships[c.Issue.ID].ActivelyBlocked
				}
			}
			hit := api.SearchHit{
				Issue:     c.Issue,
				Successor: successor,
				Blocked:   blocked,
				WebURL:    webURL,
				Score:     c.Score,
				MatchedIn: c.MatchedIn,
			}
			if m := c.MatchedComment; m != nil && commentsErr == nil && m.Excerpt != "" && !slices.Contains(c.MatchedIn, "title") && !slices.Contains(c.MatchedIn, "body") && !slices.Contains(c.MatchedIn, "close_message") {
				if suffix := commentref.Handles(m.SuffixPeerUIDs)[m.UID]; suffix != "" {
					hit.MatchedComment = &api.SearchComment{Handle: "c:" + suffix, Excerpt: m.Excerpt}
				}
			}
			out.Body.Results = append(out.Body.Results, hit)
		}
		return out, nil
	})
}
