package githubsync

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/issuesync"
)

const maxLocatorPage = 99

// StatusLocator comes only from a verified repository issue API row.
type StatusLocator struct {
	ExternalID        string
	LegacyExternalIDs []string
	Number            int
}

// StatusLocatorSession supports bounded backfill without bulk content imports.
type StatusLocatorSession interface {
	StatusLocators(context.Context, Config, issuesync.LocatorCursor) ([]StatusLocator, issuesync.LocatorCursor, error)
}

// StatusLocators reads at most one 100-row page, regardless of content cutoffs.
// An empty continuation means this enumeration lap is exhausted.
func (s *httpFetcherBindingSession) StatusLocators(ctx context.Context, cfg Config, cursor issuesync.LocatorCursor) ([]StatusLocator, issuesync.LocatorCursor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, issuesync.LocatorCursor{}, err
	}
	binding, err := normalizeBinding(cfg.Binding())
	if err != nil || binding != s.binding || cfg.RepoID <= 0 || (cursor.Page <= 0 && cursor.After == "") {
		return nil, issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator scan requires the bound repository and a page or cursor")
	}
	if err := s.verifyStatusRepository(ctx, cfg); err != nil {
		return nil, issuesync.LocatorCursor{}, err
	}
	query := url.Values{"state": {"all"}, "sort": {"created"}, "direction": {"asc"}, "per_page": {"100"}}
	if cursor.After != "" {
		query.Set("after", cursor.After)
	} else {
		// Recover checkpoints saved before cursor support by replaying the last numbered page GitHub accepts.
		cursor.Page = min(cursor.Page, maxLocatorPage)
		query.Set("page", strconv.Itoa(cursor.Page))
	}
	endpoint := repositoryEndpoint(binding) + "/issues?" + query.Encode()
	var rows []statusIssue
	var headers http.Header
	// The status request returns response headers through this wrapper, while
	// keeping decoding, cooldown, redirects and error sanitization shared.
	if err := s.statusRequestWithHeaders(ctx, http.MethodGet, endpoint, nil, &rows, nil, &headers); err != nil {
		return nil, issuesync.LocatorCursor{}, err
	}
	if rows == nil || len(rows) > 100 {
		return nil, issuesync.LocatorCursor{}, fmt.Errorf("invalid bounded GitHub locator response")
	}
	locators := make([]StatusLocator, 0, len(rows))
	ids, numbers := map[int64]bool{}, map[int]bool{}
	for _, row := range rows {
		if row.PullRequest != nil {
			continue
		}
		if err := s.validateStatusIssue(row, row.ID, row.Number); err != nil {
			return nil, issuesync.LocatorCursor{}, err
		}
		if ids[row.ID] || numbers[row.Number] {
			return nil, issuesync.LocatorCursor{}, fmt.Errorf("duplicate GitHub locator identity")
		}
		ids[row.ID], numbers[row.Number] = true, true
		locators = append(locators, StatusLocator{ExternalID: issueExternalID(row.Issue), LegacyExternalIDs: statusLocatorAliases(row.Issue), Number: row.Number})
	}
	next, err := s.nextStatusLocatorPage(cfg, cursor, headers.Get("Link"))
	if err != nil {
		return nil, issuesync.LocatorCursor{}, err
	}
	return locators, next, nil
}

func (s *httpFetcherBindingSession) nextStatusLocatorPage(cfg Config, cursor issuesync.LocatorCursor, header string) (issuesync.LocatorCursor, error) {
	link := nextGitHubLink(header)
	if link == "" {
		return issuesync.LocatorCursor{}, nil
	}
	base, err := s.fetcher.restEndpointURL(s.binding, repositoryEndpoint(s.binding)+"/issues")
	if err != nil {
		return issuesync.LocatorCursor{}, fmt.Errorf("invalid GitHub locator origin")
	}
	resolved, err := nextGitHubLinkURL(base, header)
	if err != nil {
		return issuesync.LocatorCursor{}, fmt.Errorf("invalid GitHub locator pagination")
	}
	current, err := url.Parse(base)
	if err != nil || current == nil {
		return issuesync.LocatorCursor{}, fmt.Errorf("invalid GitHub locator origin")
	}
	next, err := url.Parse(resolved)
	if err != nil || next == nil || next.User != nil || next.Fragment != "" || next.Scheme != current.Scheme || !strings.EqualFold(next.Host, current.Host) {
		return issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator pagination leaves the bound origin")
	}
	prefix := strings.TrimSuffix(current.Path, "/repos/"+s.binding.Owner+"/"+s.binding.Repo+"/issues")
	numericPath := prefix + "/repositories/" + strconv.FormatInt(cfg.RepoID, 10) + "/issues"
	if !strings.EqualFold(next.EscapedPath(), current.EscapedPath()) && next.EscapedPath() != numericPath {
		return issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator pagination leaves the bound repository")
	}
	query, err := url.ParseQuery(next.RawQuery)
	if err != nil {
		return issuesync.LocatorCursor{}, fmt.Errorf("invalid GitHub locator pagination query")
	}
	after := query.Get("after")
	if query.Has("after") && (after == "" || after == cursor.After) {
		return issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator cursor must advance")
	}
	nextPage := 0
	if query.Has("page") {
		nextPage, err = strconv.Atoi(query.Get("page"))
		if err != nil || nextPage <= 0 || (cursor.Page > 0 && nextPage-1 != cursor.Page) {
			return issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator pagination must advance one page")
		}
	}
	if after == "" && (nextPage == 0 || cursor.After != "" || nextPage > maxLocatorPage) {
		return issuesync.LocatorCursor{}, fmt.Errorf("missing GitHub locator cursor")
	}
	allowed := map[string]string{"state": "all", "sort": "created", "direction": "asc", "per_page": "100", "after": after, "page": strconv.Itoa(nextPage)}
	for key, values := range query {
		want, ok := allowed[key]
		if !ok || len(values) != 1 || values[0] != want {
			return issuesync.LocatorCursor{}, fmt.Errorf("GitHub locator pagination changes the bounded scan")
		}
	}
	if after != "" {
		return issuesync.LocatorCursor{After: after}, nil
	}
	return issuesync.LocatorCursor{Page: nextPage}, nil
}

func statusLocatorAliases(issue Issue) []string {
	aliases := issueLegacyExternalIDs(issue)
	return append(aliases, "issue-number:"+strconv.Itoa(issue.Number))
}
