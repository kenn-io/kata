package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

// listGlobalCandidates applies the same cursor and page boundary for issue and
// inbox reads. Rendering happens after this step, so filtered rows do not
// change cursor progress.
func listGlobalCandidates(ctx context.Context, cfg ServerConfig, params *db.ListAllIssuesParams, cursor string, limit int) ([]db.Issue, api.PageMetadata, error) {
	probe, err := pageProbeLimit(limit)
	if err != nil {
		return nil, api.PageMetadata{}, err
	}
	params.Limit = probe
	hash := listPageHash(cfg, "global-list", *params)
	params.After, err = pagination.Decode(cursor, hash)
	if err != nil {
		return nil, api.PageMetadata{}, api.NewError(400, "validation", err.Error(), "", nil)
	}
	issues, err := cfg.DB.ListAllIssues(ctx, *params)
	if err != nil {
		return nil, api.PageMetadata{}, internalAPIError(err)
	}
	issues, page := pageBoundary(issues, limit, hash, true)
	return issues, page, nil
}

func normalizePageStrings(values []string, lower bool) []string {
	out := slices.Clone(values)
	for i := range out {
		if lower {
			out[i] = strings.ToLower(out[i])
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func listPageHash(cfg ServerConfig, route string, p db.ListAllIssuesParams) string {
	p.Limit = 0
	p.After = nil
	p.Labels = normalizePageStrings(p.Labels, true)
	p.ExcludeLabels = normalizePageStrings(p.ExcludeLabels, true)
	p.AllowedProjectIDs = slices.Clone(p.AllowedProjectIDs)
	slices.Sort(p.AllowedProjectIDs)
	p.AllowedProjectIDs = slices.Compact(p.AllowedProjectIDs)
	p.Meta = slices.Clone(p.Meta)
	slices.SortFunc(p.Meta, func(a, b db.MetaFilter) int {
		return strings.Compare(fmt.Sprintf("%s\x00%t\x00%s", a.Key, a.HasValue, a.Value), fmt.Sprintf("%s\x00%t\x00%s", b.Key, b.HasValue, b.Value))
	})
	return pagination.Fingerprint(struct {
		Instance, Route string
		Filters         db.ListAllIssuesParams
	}{cfg.DB.InstanceUID(), route, p})
}

func listPriorities(priority, maximum string) (*int64, *int64, bool, error) {
	unset := priority == "none"
	if unset && maximum != "" {
		return nil, nil, false, api.NewError(400, "validation", "priority=none and max_priority are mutually exclusive", "", nil)
	}
	var p *int64
	var err error
	if !unset {
		p, err = parsePriorityQuery(priority, "priority")
		if err != nil {
			return nil, nil, false, err
		}
	}
	m, err := parsePriorityQuery(maximum, "max_priority")
	return p, m, unset, err
}

func pageProbeLimit(limit int) (int, error) {
	if limit < 0 || limit == math.MaxInt {
		return 0, api.NewError(400, "validation", "limit must be non-negative and allow a one-row probe", "", nil)
	}
	if limit > 0 {
		return limit + 1, nil
	}
	return 0, nil
}

func pageBoundary(issues []db.Issue, limit int, hash string, stable bool) ([]db.Issue, api.PageMetadata) {
	more := limit > 0 && len(issues) > limit
	page := api.PageMetadata{Complete: !more, Truncated: more}
	if more {
		issues = issues[:limit]
		if stable {
			last := issues[len(issues)-1]
			page.NextCursor = pagination.Encode(pagination.Position{CreatedAt: last.CreatedAt, ID: last.ID}, hash)
		}
	}
	return issues, page
}

func scopedListParams(p db.ListAllIssuesParams) db.ListIssuesParams {
	return db.ListIssuesParams{ProjectID: p.ProjectID, Status: p.Status, Priority: p.Priority, MaxPriority: p.MaxPriority, PriorityUnset: p.PriorityUnset, Limit: p.Limit, OldestFirst: p.OldestFirst, CreatedFirst: p.CreatedFirst, After: p.After, Unowned: p.Unowned, Owner: p.Owner, Labels: p.Labels, ExcludeLabels: p.ExcludeLabels, Meta: p.Meta, IssueScope: p.IssueScope}
}
