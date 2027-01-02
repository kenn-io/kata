package mcpserver

import (
	"context"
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

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kit/textcut"
	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/searchhint"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	defaultResultLimit  = 20
	maximumResultLimit  = 100
	defaultCommentLimit = 20
)

type toolHandlers struct {
	options Options
}

func (h toolHandlers) withLongRunningClient() toolHandlers {
	if h.options.LongRunningClient != nil {
		h.options.Client = h.options.LongRunningClient
	}
	return h
}

func (h toolHandlers) searchHit(project ProjectIdentity, hit generated.SearchHit) SearchHit {
	summary := h.summaryFromIssue(project, hit.Issue)
	summary.WebURL = hit.WebURL
	summary.Blocked = hit.Blocked
	return SearchHit{
		Issue: IssueReadSummary{IssueSummary: summary, ClosedReason: hit.Issue.ClosedReason, Successor: successorSummary(h.options.Scope.Mode(), hit.Successor)},
		Score: hit.Score, MatchedIn: nonNilStrings(hit.MatchedIn), DeletedAt: formatOptionalTime(hit.Issue.DeletedAt),
		MatchedComment: hit.MatchedComment,
	}
}

func (h toolHandlers) validateSearchFilters(input SearchInput) error {
	if input.All {
		switch {
		case input.Mode != "lexical":
			return errors.New("all requires mode=lexical")
		case input.Project != "":
			return errors.New("all and project are mutually exclusive")
		case h.options.Scope.Mode() == ScopeBound:
			return errors.New("all requires all or allowlist project scope")
		}
	}
	for _, labels := range [][]string{input.Labels, input.ExcludeLabels} {
		for _, label := range labels {
			if strings.TrimSpace(label) == "" {
				return errors.New("label must not be empty")
			}
		}
	}
	return nil
}

func searchCursor(cursor string) *string {
	if cursor == "" {
		return nil
	}
	return &cursor
}

func (h toolHandlers) search(ctx context.Context, _ *sdkmcp.CallToolRequest, input SearchInput) (*sdkmcp.CallToolResult, SearchOutput, error) {
	query := strings.TrimSpace(input.Query)
	if query == "" {
		return nil, SearchOutput{}, errors.New("query must not be empty")
	}
	limit, err := boundedLimit(input.Limit)
	if err != nil {
		return nil, SearchOutput{}, err
	}
	if err := h.validateSearchFilters(input); err != nil {
		return nil, SearchOutput{}, err
	}
	var mode *generated.SearchIssuesQueryMode
	if input.Mode != "" {
		value := generated.SearchIssuesQueryMode(input.Mode)
		if err := value.Validate(); err != nil {
			return nil, SearchOutput{}, fmt.Errorf("mode: %w", err)
		}
		mode = &value
	}
	var status *generated.SearchIssuesQueryStatus
	if input.Status != nil {
		value := generated.SearchIssuesQueryStatus(*input.Status)
		if err := value.Validate(); err != nil {
			return nil, SearchOutput{}, fmt.Errorf("status: %w", err)
		}
		status = &value
	}
	projects, err := h.searchProjects(ctx, input)
	if err != nil {
		return nil, SearchOutput{}, err
	}
	if input.All {
		params := &generated.SearchAllIssuesQuery{
			Q: query, Mode: generated.SearchAllIssuesQueryModeLexical,
			Limit: new(int64(limit)), Cursor: searchCursor(input.Cursor), IncludeDeleted: new(input.IncludeDeleted),
			Label: compactStrings(input.Labels), ExcludeLabel: compactStrings(input.ExcludeLabels),
		}
		if status != nil {
			params.Status = new(generated.SearchAllIssuesQueryStatus(*status))
		}
		if h.options.Scope.Mode() == ScopeAllowlist {
			for _, project := range projects {
				params.ProjectIds = append(params.ProjectIds, project.ID)
			}
		}
		page, err := h.options.Client.SearchAllIssues(ctx, &generated.SearchAllIssuesRequestOptions{Query: params})
		if err != nil {
			return nil, SearchOutput{}, err
		}
		results := make([]SearchHit, 0, len(page.Results))
		for _, hit := range page.Results {
			result := h.searchHit(ProjectIdentity{Name: hit.ProjectName}, generated.SearchHit{Issue: hit.Issue, Blocked: hit.Blocked, WebURL: hit.WebURL, Successor: hit.Successor, Score: hit.Score, MatchedIn: hit.MatchedIn, MatchedComment: hit.MatchedComment})
			result.ProjectName, result.ProjectUID = hit.ProjectName, hit.Issue.ProjectUID
			results = append(results, result)
		}
		var project *ProjectIdentity
		var outputProjects []ProjectIdentity
		if h.options.Scope.Mode() == ScopeAllowlist {
			project, outputProjects = outputProjectScope(projects)
		}
		return successResult(), SearchOutput{
			Project: project, Projects: outputProjects, Query: query, Mode: page.Mode, Results: results,
			Complete: page.Complete, Truncated: !page.Complete, NextCursor: page.NextCursor,
			Hints: searchhint.EmptyLexical(query, page.Mode, len(results), input.Cursor == ""),
		}, nil
	}
	health, err := h.options.Client.Health(ctx)
	if err != nil {
		return nil, SearchOutput{}, err
	}
	reported := ""
	if health.APISchemaVersion != nil {
		reported = strings.TrimSpace(*health.APISchemaVersion)
	}
	validVersion := semver.IsValid("v" + reported)
	if status != nil && (!validVersion || semver.Compare("v"+reported, "v0.20.0") < 0) {
		return nil, SearchOutput{}, fmt.Errorf("status-filtered search requires daemon API 0.20.0 or newer; this daemon reports %q; upgrade the daemon", reported)
	}
	// Older supported daemons omit complete. Preserve their extra-row probe
	// contract instead of treating an absent bool as explicit incompleteness.
	pageMetadata := validVersion && semver.Compare("v"+reported, "v0.27.0") >= 0
	stable := len(projects) == 1 && input.Mode == "lexical"
	if input.Cursor != "" && !stable {
		return nil, SearchOutput{}, errors.New("cursor requires single-project explicit lexical search or all=true with mode=lexical")
	}
	if stable && !pageMetadata {
		return nil, SearchOutput{}, errors.New("paginated discovery requires daemon API 0.27.0 or newer")
	}

	type projectSearch struct {
		response *generated.SearchIssuesResponse
		err      error
	}
	searches := make([]projectSearch, len(projects))
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(toolCallConcurrency)
	for index := range projects {
		group.Go(func() error {
			limit64 := int64(limit + 1)
			if pageMetadata {
				limit64 = int64(limit)
			}
			var sortOrder *generated.SearchIssuesQuerySort
			if stable {
				sortOrder = new(generated.SearchIssuesQuerySort("oldest"))
			}
			response, searchErr := h.options.Client.SearchIssues(groupContext, &generated.SearchIssuesRequestOptions{
				PathParams: &generated.SearchIssuesPath{ProjectID: projects[index].ID},
				Query: &generated.SearchIssuesQuery{
					Q:      query,
					Cursor: searchCursor(input.Cursor), Sort: sortOrder,
					Status:         status,
					IncludeDeleted: new(input.IncludeDeleted),
					Limit:          &limit64,
					Mode:           mode,
					Label:          compactStrings(input.Labels),
					ExcludeLabel:   compactStrings(input.ExcludeLabels),
				},
			})
			searches[index] = projectSearch{response: response, err: searchErr}
			if searchErr != nil && !searchUnavailable(searchErr, input.Mode) {
				return fmt.Errorf("search project %q: %w", projects[index].Name, searchErr)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, SearchOutput{}, err
	}
	type rankedHit struct {
		hit  SearchHit
		rank int
	}
	ranked := make([]rankedHit, 0)
	truncated := false
	degraded := false
	failed := 0
	degradedReasons := make([]string, 0)
	effectiveMode := ""
	for index, search := range searches {
		if search.err != nil {
			failed++
			degraded = true
			envelope, _ := errors.AsType[generated.ErrorEnvelope](search.err)
			degradedReasons = append(degradedReasons, projects[index].Name+": "+envelope.ErrorData.Message)
			continue
		}
		response := search.response
		switch {
		case effectiveMode == "":
			effectiveMode = response.Mode
		case effectiveMode != response.Mode:
			// Auto mode can fall back per project; a single mode label
			// would misdescribe the merged results.
			effectiveMode = "mixed"
		}
		if len(response.Results) > limit || (pageMetadata && !response.Complete) {
			truncated = true
		}
		for rank, hit := range response.Results {
			ranked = append(ranked, rankedHit{rank: rank, hit: h.searchHit(projects[index], hit)})
		}
		if response.Degraded != nil && *response.Degraded {
			degraded = true
		}
		if response.DegradedReason != nil && *response.DegradedReason != "" {
			degradedReasons = append(degradedReasons, projects[index].Name+": "+*response.DegradedReason)
		}
	}
	if failed == len(searches) && failed > 0 {
		return nil, SearchOutput{}, fmt.Errorf("search project %q: %w", projects[0].Name, searches[0].err)
	}
	// Scores from independent per-project searches are request-local
	// (hybrid uses reciprocal-rank values and auto can fall back per
	// project), so fuse by each project's own ranking instead of
	// comparing raw scores across projects.
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].rank != ranked[j].rank {
			return ranked[i].rank < ranked[j].rank
		}
		if ranked[i].hit.Score != ranked[j].hit.Score {
			return ranked[i].hit.Score > ranked[j].hit.Score
		}
		return ranked[i].hit.Issue.QualifiedRef < ranked[j].hit.Issue.QualifiedRef
	})
	results := make([]SearchHit, 0, len(ranked))
	for _, entry := range ranked {
		results = append(results, entry.hit)
	}
	if len(results) > limit {
		results = results[:limit]
		truncated = true
	}
	var hints []searchhint.Hint
	if len(searches) > 0 {
		hints = searchhint.EmptyLexical(query, effectiveMode, len(results), input.Cursor == "")
	}
	project, outputProjects := outputProjectScope(projects)
	return successResult(), SearchOutput{
		Hints:          hints,
		Project:        project,
		Projects:       outputProjects,
		Query:          query,
		Mode:           effectiveMode,
		Degraded:       degraded,
		DegradedReason: strings.Join(degradedReasons, "; "),
		Results:        results,
		Truncated:      truncated,
		Complete:       !truncated && !degraded,
		NextCursor: func() *string {
			if stable && len(searches) == 1 {
				return searches[0].response.NextCursor
			}
			return nil
		}(),
	}, nil
}

func searchUnavailable(err error, mode string) bool {
	envelope, ok := errors.AsType[generated.ErrorEnvelope](err)
	if !ok {
		return false
	}
	if isHTTPStatus(err, http.StatusServiceUnavailable) && envelope.Status == http.StatusServiceUnavailable {
		switch envelope.ErrorData.Code {
		case "unavailable", "hub_search_failed", "hub_unreachable":
			return true
		}
	}
	return (mode == "semantic" || mode == "hybrid") && isHTTPStatus(err, http.StatusBadRequest) && envelope.Status == http.StatusBadRequest && envelope.ErrorData.Code == "validation" && envelope.ErrorData.Message == fmt.Sprintf("mode %q is unavailable: embeddings are not configured", mode)
}

func (h toolHandlers) ready(ctx context.Context, _ *sdkmcp.CallToolRequest, input ReadyInput) (*sdkmcp.CallToolResult, ReadyOutput, error) {
	limit, err := boundedLimit(input.Limit)
	if err != nil {
		return nil, ReadyOutput{}, err
	}
	if input.Unowned && strings.TrimSpace(input.Owner) != "" {
		return nil, ReadyOutput{}, errors.New("owner and unowned are mutually exclusive")
	}
	projects, err := h.readProjects(ctx, input.Project)
	if err != nil {
		return nil, ReadyOutput{}, err
	}
	limit64 := int64(limit + 1)
	issues := make([]IssueSummary, 0)
	truncated := false
	if h.options.Scope.Mode() == ScopeAllowlist && strings.TrimSpace(input.Project) == "" {
		for _, project := range projects {
			response, readyErr := h.options.Client.ReadyIssues(ctx, &generated.ReadyIssuesRequestOptions{
				PathParams: &generated.ReadyIssuesPath{ProjectID: project.ID},
				Query: &generated.ReadyIssuesQuery{
					Limit: &limit64, Unowned: optionalTrue(input.Unowned), Owner: optionalString(input.Owner),
					Label: compactStrings(input.Labels), ExcludeLabel: compactStrings(input.ExcludeLabels),
				},
			})
			if readyErr != nil {
				return nil, ReadyOutput{}, readyErr
			}
			if len(response.Issues) > limit {
				truncated = true
			}
			for _, issue := range response.Issues {
				issues = append(issues, h.summaryFromIssueOut(project, issue))
			}
		}
		sortIssueSummaries(issues)
		truncated = truncated || len(issues) > limit
	} else if len(projects) == 1 && (h.options.Scope.Mode() == ScopeBound || strings.TrimSpace(input.Project) != "") {
		response, readyErr := h.options.Client.ReadyIssues(ctx, &generated.ReadyIssuesRequestOptions{
			PathParams: &generated.ReadyIssuesPath{ProjectID: projects[0].ID},
			Query: &generated.ReadyIssuesQuery{
				Limit: &limit64, Unowned: optionalTrue(input.Unowned), Owner: optionalString(input.Owner),
				Label: compactStrings(input.Labels), ExcludeLabel: compactStrings(input.ExcludeLabels),
			},
		})
		if readyErr != nil {
			return nil, ReadyOutput{}, readyErr
		}
		truncated = len(response.Issues) > limit
		for _, issue := range response.Issues {
			issues = append(issues, h.summaryFromIssueOut(projects[0], issue))
		}
	} else {
		response, readyErr := h.options.Client.ReadyIssuesGlobal(ctx, &generated.ReadyIssuesGlobalRequestOptions{
			Query: &generated.ReadyIssuesGlobalQuery{
				Limit: &limit64, Unowned: optionalTrue(input.Unowned), Owner: optionalString(input.Owner),
				Label: compactStrings(input.Labels), ExcludeLabel: compactStrings(input.ExcludeLabels),
			},
		})
		if readyErr != nil {
			return nil, ReadyOutput{}, readyErr
		}
		allowed := projectIDSet(projects)
		for _, issue := range response.Issues {
			if _, ok := allowed[issue.ProjectID]; ok {
				issues = append(issues, summaryFromReadyGlobalIssue(h.options.Scope.Mode(), issue))
			}
		}
		truncated = len(response.Issues) > limit || len(issues) > limit
	}
	if len(issues) > limit {
		issues = issues[:limit]
	}
	project, outputProjects := outputProjectScope(projects)
	return successResult(), ReadyOutput{
		Project:   project,
		Projects:  outputProjects,
		Issues:    issues,
		Truncated: truncated,
		Complete:  !truncated,
	}, nil
}

func sortIssueSummaries(issues []IssueSummary) {
	sort.SliceStable(issues, func(i, j int) bool {
		if !issues[i].updatedAt.Equal(issues[j].updatedAt) {
			return issues[i].updatedAt.After(issues[j].updatedAt)
		}
		return issues[i].QualifiedRef < issues[j].QualifiedRef
	})
}

func (h toolHandlers) labels(ctx context.Context, _ *sdkmcp.CallToolRequest, input LabelsInput) (*sdkmcp.CallToolResult, LabelsOutput, error) {
	projects, err := h.readProjects(ctx, input.Project)
	if err != nil {
		return nil, LabelsOutput{}, err
	}
	counts := make(map[string]int64)
	for _, project := range projects {
		response, listErr := h.options.Client.ListLabels(ctx, &generated.ListLabelsRequestOptions{
			PathParams: &generated.ListLabelsPath{ProjectID: project.ID},
		})
		if listErr != nil {
			return nil, LabelsOutput{}, fmt.Errorf("list labels for project %q: %w", project.Name, listErr)
		}
		for _, label := range response.Labels {
			counts[label.Label] += label.Count
		}
	}
	labels := make([]LabelCount, 0, len(counts))
	for label, count := range counts {
		labels = append(labels, LabelCount{Label: label, Count: count})
	}
	sort.Slice(labels, func(i, j int) bool { return labels[i].Label < labels[j].Label })
	project, outputProjects := outputProjectScope(projects)
	return successResult(), LabelsOutput{Project: project, Projects: outputProjects, Labels: labels}, nil
}

func (h toolHandlers) brief(ctx context.Context, _ *sdkmcp.CallToolRequest, input BriefInput) (*sdkmcp.CallToolResult, BriefOutput, error) {
	if input.CommentOffset < 0 {
		return nil, BriefOutput{}, fmt.Errorf("comment_offset must be nonnegative")
	}
	if err := h.requireCommentLinksAPI(ctx); err != nil {
		return nil, BriefOutput{}, err
	}
	output := BriefOutput{Context: brief.Context{Guidance: agentguide.MCPCommentRules + "\n" + agentguide.MCPCloseRules}}
	result, shown, err := h.readIssue(ctx, ShowInput{Ref: input.Ref, CommentLimit: input.CommentLimit}, &output, input.CommentOffset)
	if err != nil {
		return nil, BriefOutput{}, err
	}
	if shown.CommentsTruncated {
		output.Context.Guidance += "\nComments are truncated; findings may be incomplete."
	}
	briefReadingList(&output.Context, shown.Issue.Metadata)
	output.ShowOutput = shown
	return result, output, nil
}

func briefReadingList(packet *brief.Context, metadata map[string]any) {
	paths := packet.LoadReadingList(func(key string) ([]string, error) {
		return briefStrings(key, metadata[key])
	})
	for _, path := range paths {
		packet.Paths = append(packet.Paths, brief.Path{Path: path})
	}
}

func briefStrings(key string, value any) ([]string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
	return brief.Strings(key, raw)
}

func (h toolHandlers) show(ctx context.Context, _ *sdkmcp.CallToolRequest, input ShowInput) (*sdkmcp.CallToolResult, ShowOutput, error) {
	return h.readIssue(ctx, input, nil, 0)
}

func (h toolHandlers) readIssue(ctx context.Context, input ShowInput, output *BriefOutput, offset int) (*sdkmcp.CallToolResult, ShowOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, false)
	if err != nil {
		return nil, ShowOutput{}, err
	}
	commentLimit := input.CommentLimit
	if commentLimit == 0 {
		commentLimit = defaultCommentLimit
	}
	if commentLimit < 0 || commentLimit > maximumResultLimit {
		return nil, ShowOutput{}, fmt.Errorf("comment_limit must be between 1 and %d when set", maximumResultLimit)
	}
	if input.Thread != "" || input.Inbound != "" || input.Kind != "" || input.Since != "" {
		if err := h.requireCommentLinksAPI(ctx); err != nil {
			return nil, ShowOutput{}, err
		}
	}
	response, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
		Query:      &generated.ShowIssueQuery{Thread: optionalString(input.Thread), Inbound: optionalString(input.Inbound), Kind: optionalCommentEnum[generated.ShowIssueQueryKind](input.Kind), Since: optionalString(input.Since)},
	})
	if err != nil {
		return nil, ShowOutput{}, err
	}
	project, err = h.currentIssueProject(ctx, project, issueFromShow(response.Issue))
	if err != nil {
		return nil, ShowOutput{}, err
	}
	allowedProjects := map[string]bool{}
	var allowedProjectIDs map[int64]struct{}
	if h.options.Scope.Mode() != ScopeAll {
		projects, err := h.options.Scope.Projects(ctx, h.options.Client, false)
		if err != nil {
			return nil, ShowOutput{}, err
		}
		allowedProjectIDs = projectIDSet(projects)
		for _, p := range projects {
			allowedProjects[p.UID] = true
		}
	}
	replies := make(map[string]bool)
	commentSummaries := make([]CommentSummary, 0, len(response.Comments))
	for _, comment := range response.Comments {
		summary := commentReadSummary(comment)
		if summary.Reply != nil || (comment.ReplyToUID != nil && *comment.ReplyToUID != "") {
			replies[summary.UID] = true
		}
		summary.Handle = commentref.HandleForIssue(summary.Handle, summary.IssueUID, summary.IssueShortID, response.Issue.UID)
		if h.options.Scope.Mode() != ScopeAll {
			if summary.Reply != nil && !allowedProjects[summary.Reply.ProjectUID] {
				if summary.Reply.ProjectUID == "" {
					// Preserve the source assertion's state, but an unknown target
					// lineage cannot establish authority to expose its identity.
					summary.Reply = &commentref.Link{Kind: summary.Reply.Kind, Status: summary.Reply.Status}
				} else {
					summary.Reply = nil
				}
			}
			backlinks := make([]commentref.Link, 0, len(summary.Backlinks))
			for _, link := range summary.Backlinks {
				if allowedProjects[link.ProjectUID] {
					backlinks = append(backlinks, link)
				}
			}
			summary.Backlinks = backlinks
		}
		commentSummaries = append(commentSummaries, summary)
	}
	truncated := len(commentSummaries) > commentLimit || offset > 0 || (response.CommentsTruncated != nil && *response.CommentsTruncated)
	if output != nil {
		end := len(commentSummaries)
		if offset >= end {
			end = 0
		} else {
			end -= offset
		}
		start := max(0, end-commentLimit)
		if start > 0 {
			next := len(commentSummaries) - start
			output.NextCommentOffset = &next
		}
		commentSummaries = commentSummaries[start:end]
	} else if len(commentSummaries) > commentLimit {
		kept := commentSummaries[len(commentSummaries)-commentLimit:]
		if input.Thread != "" {
			root, err := commentref.Parse(input.Thread)
			if err != nil {
				return nil, ShowOutput{}, err
			}
			for _, c := range commentSummaries[:len(commentSummaries)-commentLimit] {
				if (root.UID != "" && strings.EqualFold(root.UID, c.UID)) || (root.Suffix != "" && strings.HasSuffix(strings.ToLower(c.UID), root.Suffix) && ((root.IssueRef == "" && c.IssueUID == response.Issue.UID) || (root.IssueRef != "" && strings.EqualFold(root.IssueRef, c.IssueShortID)))) {
					kept[0] = c
					break
				}
			}
		}
		commentSummaries = kept
	}
	if output != nil {
		for _, comment := range commentSummaries {
			if !replies[comment.UID] {
				output.Context.AddComment(comment.UID, comment.Reply, comment.Backlinks)
			}
		}
	}
	labels := make([]string, 0, len(response.Labels))
	for _, label := range response.Labels {
		labels = append(labels, label.Label)
	}
	var graphNodes map[string]generated.ReachableGraphNode
	needGraph := len(response.Links) > 0 && h.options.Scope.Mode() != ScopeAll
	if !needGraph && output != nil {
		briefLinks := 0
		for _, link := range response.Links {
			_, kind := linkPeerAndType(response.Issue.UID, link)
			if !brief.IncludesLinkKind(strings.ReplaceAll(kind, "_", "-")) {
				continue
			}
			briefLinks++
			if briefLinks > 1 {
				needGraph = true
				break
			}
		}
	}
	if needGraph {
		depth := "1"
		graph, graphErr := h.options.Client.ReachableIssueGraph(ctx, &generated.ReachableIssueGraphRequestOptions{
			PathParams: &generated.ReachableIssueGraphPath{ProjectID: project.ID, Ref: response.Issue.UID},
			Query:      &generated.ReachableIssueGraphQuery{Depth: &depth},
		})
		if graphErr != nil {
			if ctx.Err() != nil {
				return nil, ShowOutput{}, ctx.Err()
			}
			if h.options.Scope.Mode() != ScopeAll {
				return nil, ShowOutput{}, errors.New("resolve scoped issue reference: daemon request failed")
			}
		} else {
			graphNodes = make(map[string]generated.ReachableGraphNode, len(graph.Nodes))
			for _, node := range graph.Nodes {
				graphNodes[node.UID] = node
			}
		}
	}
	links := make([]LinkSummary, 0, len(response.Links))
	for _, link := range response.Links {
		peer, _ := linkPeerAndType(response.Issue.UID, link)
		node, ok := graphNodes[peer.UID]
		if h.options.Scope.Mode() != ScopeAll {
			if !ok {
				continue
			}
			if _, allowed := allowedProjectIDs[node.ProjectID]; !allowed {
				continue
			}
		}
		summary := linkSummary(response.Issue.UID, link)
		links = append(links, summary)
		if output != nil {
			kind := strings.ReplaceAll(summary.Type, "_", "-")
			var briefNode *generated.ReachableGraphNode
			if ok {
				briefNode = &node
			} else if needGraph {
				briefNode = &generated.ReachableGraphNode{Status: "unavailable"}
			}
			if err := output.Context.AddLink(ctx, h.options.Client, kind, summary.QualifiedRef, peer.UID, briefNode); err != nil {
				return nil, ShowOutput{}, err
			}
		}
	}
	summary := h.summaryFromIssue(project, issueFromShow(response.Issue))
	summary.WebURL = response.WebURL
	metadata := response.Issue.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	files := []generated.RetainedEvidence{}
	for _, e := range response.CloseEvidence {
		if e.Type == "file" {
			files = append(files, e)
		}
	}
	return successResult(), ShowOutput{
		FileEvidence:  files,
		CloseEventUID: response.CloseEventUID,
		Verification:  response.Verification,
		Project:       project,
		Issue: IssueDetail{
			IssueReadSummary: IssueReadSummary{IssueSummary: summary, ClosedReason: response.Issue.ClosedReason, Successor: successorSummary(h.options.Scope.Mode(), response.Issue.Successor)},
			Labels:           labels,
			Body:             response.Issue.Body,
			Author:           authorname.Display(response.Issue.Author),
			Metadata:         metadata,
			Links:            links,
			Comments:         commentSummaries,
		},
		CommentsTruncated: truncated,
	}, nil
}

func (h toolHandlers) create(ctx context.Context, _ *sdkmcp.CallToolRequest, input CreateInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	handle, err := teammate.Resolve(input.Teammate, h.options.Teammate)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = kataclient.WithTeammate(ctx, handle)
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return nil, MutationOutput{}, errors.New("title must not be empty")
	}
	key := strings.TrimSpace(input.IdempotencyKey)
	if key == "" {
		return nil, MutationOutput{}, errors.New("idempotency_key must not be empty")
	}
	if err := validatePriority(input.Priority); err != nil {
		return nil, MutationOutput{}, err
	}
	if input.LookalikeBody != "" {
		if input.LookalikeBody != "ignore" {
			return nil, MutationOutput{}, errors.New("lookalike_body must be ignore")
		}
		if err := h.requireDaemonAPI(ctx, api.LookalikeOptionsAPIVersion, "lookalike_body"); err != nil {
			return nil, MutationOutput{}, err
		}
	}
	project, err := h.issueCreateTarget(ctx, input.Project)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	links, err := h.createLinks(ctx, project, input)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	issueMetadata, err := createMetadata(input)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	issueMetadata, err = teammate.Stamp(issueMetadata, handle)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	body := generated.CreateIssueBody{
		Actor:    &h.options.Actor,
		Title:    title,
		Labels:   compactStrings(input.Labels),
		Links:    links,
		Metadata: issueMetadata,
		Priority: input.Priority,
		ForceNew: optionalTrue(input.ForceNew),
	}
	if input.Body != "" {
		body.Body = &input.Body
	}
	if input.LookalikeBody != "" {
		body.LookalikeBody = new(generated.Ignore)
	}
	if strings.TrimSpace(input.Owner) != "" {
		body.Owner = &input.Owner
	}
	response, err := h.options.Client.CreateIssue(ctx, &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: strconv.FormatInt(project.ID, 10)},
		Body:       &body,
		Header:     &generated.CreateIssueHeaders{IdempotencyKey: &key},
	})
	if err != nil {
		return nil, MutationOutput{}, duplicateCandidatesError(err)
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, &response.Event)
}

const (
	duplicateCandidatesShown     = 5
	duplicateCandidateTitleRunes = 100
)

// duplicateCandidatesError names the existing issues in a look-alike refusal,
// best match first. Other errors pass through. Every candidate is in the
// create's own project, so the startup scope already covers it.
func duplicateCandidatesError(err error) error {
	envelope, ok := errors.AsType[generated.ErrorEnvelope](err)
	if !ok || envelope.ErrorData.Code != "duplicate_candidates" {
		return err
	}
	encoded, marshalErr := json.Marshal(envelope.ErrorData.Data["candidates"])
	if marshalErr != nil {
		return err
	}
	var candidates []struct {
		QualifiedID  string `json:"qualified_id"`
		Status       string `json:"status"`
		ClosedReason string `json:"closed_reason"`
		Title        string `json:"title"`
	}
	if json.Unmarshal(encoded, &candidates) != nil || len(candidates) == 0 {
		return err
	}
	shown := candidates[:min(len(candidates), duplicateCandidatesShown)]
	parts := make([]string, len(shown))
	for i, c := range shown {
		ref := c.QualifiedID
		switch {
		case c.ClosedReason != "":
			ref += " (" + c.Status + ": " + c.ClosedReason + ")"
		case c.Status != "": // daemons before API 0.152.0 send none
			ref += " (" + c.Status + ")"
		}
		title := textsafe.Block(c.Title)
		if short := textcut.PrefixRunes(title, duplicateCandidateTitleRunes); short != title {
			title = short + "…"
		}
		parts[i] = fmt.Sprintf("%s %q", textsafe.Line(ref), title)
	}
	if more := len(candidates) - len(shown); more > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", more))
	}
	return fmt.Errorf("%w: %s", err, strings.Join(parts, ", "))
}

func (h toolHandlers) edit(ctx context.Context, _ *sdkmcp.CallToolRequest, input EditInput) (*sdkmcp.CallToolResult, EditOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, EditOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	if input.ClearOwner && input.Owner != nil {
		return nil, EditOutput{}, errors.New("owner and clear_owner are mutually exclusive")
	}
	if input.ClearPriority && input.Priority != nil {
		return nil, EditOutput{}, errors.New("priority and clear_priority are mutually exclusive")
	}
	if input.Parent != nil && input.RemoveParent != nil {
		return nil, EditOutput{}, errors.New("parent and remove_parent are mutually exclusive")
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) == "" {
		return nil, EditOutput{}, errors.New("title must not be empty")
	}
	if err := validatePriority(input.Priority); err != nil {
		return nil, EditOutput{}, err
	}
	delta, linksRequested, err := h.linksDelta(ctx, project, input)
	if err != nil {
		return nil, EditOutput{}, err
	}
	metadataPatch, err := editMetadata(input)
	if err != nil {
		return nil, EditOutput{}, err
	}
	if input.ExpectedContentRevision != nil {
		if err := h.requireDaemonAPI(ctx, "0.53.0", "expected_content_revision"); err != nil {
			return nil, EditOutput{}, err
		}
	}
	body := generated.EditIssueBody{
		ExpectedContentRevision: input.ExpectedContentRevision,
		Actor:                   &h.options.Actor,
		Title:                   input.Title,
		Body:                    input.Body,
		Owner:                   input.Owner,
		SetPriority:             input.Priority,
		ClearPriority:           optionalTrue(input.ClearPriority),
		LinksDelta:              delta,
	}
	if input.ClearOwner {
		empty := ""
		body.Owner = &empty
	}
	hasIssueEdit := body.Title != nil || body.Body != nil || body.Owner != nil || body.SetPriority != nil || body.ClearPriority != nil || body.LinksDelta != nil
	if input.ExpectedContentRevision != nil && !hasIssueEdit {
		return nil, EditOutput{}, errors.New("expected_content_revision requires an issue field edit")
	}
	if !hasIssueEdit && !linksRequested && len(metadataPatch) == 0 {
		return nil, EditOutput{}, errors.New("edit requires at least one change")
	}
	if (hasIssueEdit || linksRequested) && len(metadataPatch) > 0 {
		return nil, EditOutput{}, errors.New("issue fields and metadata must be changed in separate calls")
	}
	var issue generated.Issue
	var changed bool
	var mainEvent *EventSummary
	var changes *LinkChangesSummary
	var cycles []BlockingCycleSummary
	events := make([]EventSummary, 0)
	if !hasIssueEdit && linksRequested {
		response, showErr := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
			PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
		})
		if showErr != nil {
			return nil, EditOutput{}, showErr
		}
		issue = issueFromShow(response.Issue)
	}
	if hasIssueEdit {
		response, editErr := h.options.Client.EditIssue(ctx, &generated.EditIssueRequestOptions{
			PathParams: &generated.EditIssuePath{ProjectID: strconv.FormatInt(project.ID, 10), Ref: ref},
			Body:       &body,
		})
		if editErr != nil {
			return nil, EditOutput{}, editErr
		}
		issue = response.Issue
		changed = response.Changed
		mainEvent = eventSummary(&response.Event)
		cycles = blockingCycleSummaries(h.options.Scope.Mode(), response)
		scopedChanges, changesErr := h.scopedLinkChanges(ctx, response.Changes)
		if changesErr == nil {
			changes = linkChangesSummary(h.options.Scope.Mode(), scopedChanges)
		}
		for index := range response.Events {
			if event := eventSummary(&response.Events[index]); event != nil {
				events = append(events, *event)
			}
		}
	}
	if len(metadataPatch) > 0 {
		response, patchErr := h.options.Client.PatchIssueMetadata(ctx, &generated.PatchIssueMetadataRequestOptions{
			PathParams: &generated.PatchIssueMetadataPath{ProjectID: project.ID, Ref: ref},
			Body:       &generated.PatchIssueMetadataBody{Actor: &h.options.Actor, Patch: metadataPatch},
		})
		if patchErr != nil {
			return nil, EditOutput{}, patchErr
		}
		issue = response.Issue
		changed = changed || response.Changed
		if event := eventSummary(response.Event); event != nil {
			mainEvent = event
			events = append(events, *event)
		}
	}
	project, err = h.currentIssueProject(ctx, project, issue)
	if err != nil {
		return nil, EditOutput{}, err
	}
	return successResult(), EditOutput{
		Project:        project,
		Issue:          h.summaryFromIssue(project, issue),
		Changed:        changed,
		Reused:         nil,
		Event:          mainEvent,
		Events:         events,
		Changes:        changes,
		BlockingCycles: cycles,
	}, nil
}

func (h toolHandlers) comment(ctx context.Context, _ *sdkmcp.CallToolRequest, input CommentInput) (*sdkmcp.CallToolResult, CommentOutput, error) {
	if input.ReplyTo != "" || input.Kind != "" || input.Force {
		if err := h.requireCommentLinksAPI(ctx); err != nil {
			return nil, CommentOutput{}, err
		}
	}
	handle, err := teammate.Resolve(input.Teammate, h.options.Teammate)
	if err != nil {
		return nil, CommentOutput{}, err
	}
	ctx = kataclient.WithTeammate(ctx, handle)
	if handle != "" {
		health, err := h.options.Client.Health(ctx)
		if err != nil {
			return nil, CommentOutput{}, err
		}
		reported := ""
		if health.APISchemaVersion != nil {
			reported = strings.TrimSpace(*health.APISchemaVersion)
		}
		if !semver.IsValid("v"+reported) || semver.Compare("v"+reported, "v0.18.0") < 0 {
			return nil, CommentOutput{}, fmt.Errorf("comment teammate attribution requires daemon API 0.18.0 or newer; this daemon reports %q; upgrade the daemon", reported)
		}
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, CommentOutput{}, err
	}
	if strings.TrimSpace(input.Body) == "" {
		return nil, CommentOutput{}, errors.New("body must not be empty")
	}
	key := strings.TrimSpace(input.IdempotencyKey)
	if key == "" {
		return nil, CommentOutput{}, errors.New("idempotency_key must not be empty")
	}
	body := &generated.CreateCommentBody{Actor: &h.options.Actor, Body: input.Body, Teammate: optionalString(handle), ReplyTo: optionalString(input.ReplyTo), Kind: optionalCommentEnum[generated.CommentRequestBodyKind](input.Kind)}
	if input.Force {
		body.Force = &input.Force
	}
	response, err := h.options.Client.CreateComment(ctx, &generated.CreateCommentRequestOptions{
		PathParams: &generated.CreateCommentPath{ProjectID: strconv.FormatInt(project.ID, 10), Ref: ref},
		Body:       body,
		Header:     &generated.CreateCommentHeaders{IdempotencyKey: &key},
	})
	if err != nil {
		return nil, CommentOutput{}, err
	}
	project, err = h.currentIssueProject(ctx, project, response.Issue)
	if err != nil {
		return nil, CommentOutput{}, err
	}
	return successResult(), CommentOutput{
		Project: project,
		Issue:   h.summaryFromIssue(project, response.Issue),
		Comment: commentSummary(response.Comment),
		Changed: response.Changed,
		Reused:  optionalTrue(!response.Changed),
		Event:   eventSummary(&response.Event),
	}, nil
}

func (h toolHandlers) claim(ctx context.Context, _ *sdkmcp.CallToolRequest, input ClaimInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	if input.Force && input.IfUnowned {
		return nil, MutationOutput{}, errors.New("force and if_unowned are mutually exclusive")
	}
	if input.TTLSeconds != nil && (*input.TTLSeconds < 60 || *input.TTLSeconds > 86400) {
		return nil, MutationOutput{}, errors.New("ttl_seconds must be between 60 and 86400")
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	response, err := h.options.Client.ClaimIssue(ctx, &generated.ClaimIssueRequestOptions{
		PathParams: &generated.ClaimIssuePath{ProjectID: project.ID, Ref: ref},
		Body: &generated.ClaimIssueBody{
			Actor: optionalString(h.options.Actor), Force: optionalTrue(input.Force), IfUnowned: optionalTrue(input.IfUnowned),
			TTLSeconds: input.TTLSeconds,
		},
	})
	if err != nil {
		return nil, MutationOutput{}, err
	}
	result, output, err := h.mutationResult(ctx, project, response.Issue, response.Changed, nil, response.Event)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	output.PreviousOwner = response.PreviousOwner
	return result, output, nil
}

func (h toolHandlers) claimNext(ctx context.Context, _ *sdkmcp.CallToolRequest, input ClaimNextInput) (*sdkmcp.CallToolResult, ClaimNextOutput, error) {
	if input.TTLSeconds < 60 || input.TTLSeconds > 86400 {
		return nil, ClaimNextOutput{}, errors.New("ttl_seconds must be between 60 and 86400")
	}
	if err := h.requireDaemonAPI(ctx, api.NextClaimAPIVersion, "claim next ready issue"); err != nil {
		return nil, ClaimNextOutput{}, err
	}
	project, err := h.createTarget(ctx, input.Project)
	if err != nil {
		return nil, ClaimNextOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	var headers *generated.ClaimNextReadyIssueHeaders
	if input.IdempotencyKey != "" {
		key := strings.TrimSpace(input.IdempotencyKey)
		if key == "" {
			return nil, ClaimNextOutput{}, errors.New("idempotency_key must not be blank")
		}
		headers = &generated.ClaimNextReadyIssueHeaders{IdempotencyKey: &key}
	}
	response, err := h.options.Client.ClaimNextReadyIssue(ctx, &generated.ClaimNextReadyIssueRequestOptions{
		PathParams: &generated.ClaimNextReadyIssuePath{ProjectID: project.ID},
		Header:     headers,
		Body: &generated.ClaimNextReadyIssueBody{
			Actor:         optionalString(h.options.Actor),
			TTLSeconds:    input.TTLSeconds,
			Labels:        compactStrings(input.Labels),
			ExcludeLabels: compactStrings(input.ExcludeLabels),
		},
	})
	if err != nil {
		return nil, ClaimNextOutput{}, err
	}
	output := ClaimNextOutput{
		Project: project,
		Changed: response.Changed,
		Held:    response.Held,
	}
	if response.Issue != nil {
		summary := h.summaryFromIssueOut(project, *response.Issue)
		output.Issue = &summary
	}
	return successResult(), output, nil
}

func (h toolHandlers) setLabel(ctx context.Context, _ *sdkmcp.CallToolRequest, input SetLabelInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	label := strings.TrimSpace(input.Label)
	if label == "" {
		return nil, MutationOutput{}, errors.New("label must not be empty")
	}
	if input.Present {
		response, err := h.options.Client.AddLabel(ctx, &generated.AddLabelRequestOptions{
			PathParams: &generated.AddLabelPath{ProjectID: strconv.FormatInt(project.ID, 10), Ref: ref},
			Body:       &generated.AddLabelBody{Actor: &h.options.Actor, Label: label},
		})
		if err != nil {
			return nil, MutationOutput{}, err
		}
		return h.mutationResult(ctx, project, response.Issue, response.Changed, nil, &response.Event)
	}
	response, err := h.options.Client.RemoveLabel(ctx, &generated.RemoveLabelRequestOptions{
		PathParams: &generated.RemoveLabelPath{ProjectID: project.ID, Ref: ref, Label: label},
		Query:      &generated.RemoveLabelQuery{Actor: &h.options.Actor},
	})
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, &response.Event)
}

func (h toolHandlers) setDeadline(ctx context.Context, _ *sdkmcp.CallToolRequest, input SetDeadlineInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	if input.Deadline != nil && input.ClearDeadline {
		return nil, MutationOutput{}, errors.New("deadline and clear_deadline are mutually exclusive")
	}
	if input.Deadline == nil && !input.ClearDeadline {
		return nil, MutationOutput{}, errors.New("set_deadline requires deadline or clear_deadline")
	}
	value := any(nil)
	if input.Deadline != nil {
		value = *input.Deadline
	}
	return h.patchMetadata(ctx, project, ref, map[string]any{"deadline_on": value}, input.Revision)
}

func (h toolHandlers) setSchedule(ctx context.Context, _ *sdkmcp.CallToolRequest, input SetScheduleInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	if input.Schedule != nil && input.ClearSchedule {
		return nil, MutationOutput{}, errors.New("schedule and clear_schedule are mutually exclusive")
	}
	if input.Schedule == nil && !input.ClearSchedule {
		return nil, MutationOutput{}, errors.New("set_schedule requires schedule or clear_schedule")
	}
	value := any(nil)
	if input.Schedule != nil {
		value = *input.Schedule
	}
	return h.patchMetadata(ctx, project, ref, map[string]any{"scheduled_on": value}, input.Revision)
}

func (h toolHandlers) setMetadata(ctx context.Context, _ *sdkmcp.CallToolRequest, input SetMetadataInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	if len(input.Patch) == 0 {
		return nil, MutationOutput{}, errors.New("patch must contain at least one metadata key")
	}
	for key := range input.Patch {
		if strings.TrimSpace(key) == "" {
			return nil, MutationOutput{}, errors.New("metadata keys must not be empty")
		}
	}
	return h.patchMetadata(ctx, project, ref, input.Patch, input.Revision)
}

func (h toolHandlers) patchMetadata(ctx context.Context, project ProjectIdentity, ref string, patch map[string]any, revision *int64) (*sdkmcp.CallToolResult, MutationOutput, error) {
	var etag string
	if revision != nil {
		if *revision < 0 {
			return nil, MutationOutput{}, errors.New("revision must not be negative")
		}
		etag = recurrenceclient.ETag(*revision)
	}
	opts := metadataclient.PatchOptions(project.ID, ref, patch, etag)
	opts.Body.Actor = &h.options.Actor
	response, err := h.options.Client.PatchIssueMetadata(ctx, opts)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, nil, response.Event)
}

func (h toolHandlers) close(ctx context.Context, _ *sdkmcp.CallToolRequest, input CloseInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	reason := generated.CloseActionRequestBodyReason(input.Reason)
	if err := reason.Validate(); err != nil || reason == generated.CloseActionRequestBodyReasonEmpty {
		return nil, MutationOutput{}, errors.New(db.InvalidClosedReasonMessage)
	}
	if strings.TrimSpace(input.Message) == "" {
		return nil, MutationOutput{}, errors.New("message must not be empty")
	}
	evidence := make([]generated.Evidence, 0, len(input.Evidence))
	for index, item := range input.Evidence {
		converted, err := h.convertEvidence(ctx, project, item)
		if err != nil {
			return nil, MutationOutput{}, fmt.Errorf("evidence %d: %w", index+1, err)
		}
		evidence = append(evidence, converted)
	}
	var headers *generated.CloseIssueHeaders
	var retryProtocol *generated.CloseActionRequestBodyRetryProtocol
	if input.IdempotencyKey != "" || input.Revision != nil {
		headers = &generated.CloseIssueHeaders{}
		protocol := generated.CloseV1
		retryProtocol = &protocol
		if input.IdempotencyKey != "" {
			headers.IdempotencyKey = &input.IdempotencyKey
		}
		if input.Revision != nil {
			if *input.Revision < 0 {
				return nil, MutationOutput{}, errors.New("revision must not be negative")
			}
			ifMatch := `"rev-` + strconv.FormatInt(*input.Revision, 10) + `"`
			headers.IfMatch = &ifMatch
		}
	}
	response, err := h.options.Client.CloseIssue(ctx, &generated.CloseIssueRequestOptions{
		PathParams: &generated.CloseIssuePath{ProjectID: project.ID, Ref: ref},
		Body: &generated.CloseIssueBody{
			Actor:         &h.options.Actor,
			Reason:        &reason,
			Message:       &input.Message,
			Evidence:      evidence,
			DryRun:        optionalTrue(input.DryRun),
			RetryProtocol: retryProtocol,
		},
		Header: headers,
	})
	if err != nil {
		return nil, MutationOutput{}, h.scopedCloseError(err)
	}
	event := &response.Event
	if response.OriginalEvent != nil {
		event = response.OriginalEvent
	}
	project, err = h.closeMutationProject(ctx, project, response.Issue)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, event)
}

// closeMutationProject keeps replayed close receipts inside the immutable MCP
// startup scope. A retry can return an issue that moved after the original
// close, so the request project is only valid while its UID still matches.
func (h toolHandlers) closeMutationProject(
	ctx context.Context, requestProject ProjectIdentity, issue generated.Issue,
) (ProjectIdentity, error) {
	projectUID := ""
	if issue.ProjectUID != nil {
		projectUID = *issue.ProjectUID
	}
	if projectUID == "" {
		return ProjectIdentity{}, errors.New("close response did not include the issue project UID")
	}
	if requestProject.UID == projectUID || requestProject.UID == "" && requestProject.ID == issue.ProjectID {
		return requestProject, nil
	}
	projects, err := h.options.Scope.Projects(ctx, h.options.Client, false)
	if err != nil {
		return ProjectIdentity{}, err
	}
	for _, project := range projects {
		if project.UID == projectUID {
			return project, nil
		}
	}
	return ProjectIdentity{}, errors.New("close response issue moved outside the MCP startup scope")
}

// Close-guard refusals render child, sibling-cohort, and prior-close
// identities that can live outside the startup scope (parent links span
// projects), so scoped servers replace those messages with scope-safe
// guidance instead of forwarding the daemon prose verbatim.
var crossScopeCloseGuardMessages = map[string]string{
	"parent_has_open_children": "issue still has open children; close, move, or detach them first (child identities outside the MCP startup scope are not listed)",
	"sibling_throttle":         "close refused by the sibling close-burst throttle; wait before closing more children of this parent (sibling identities outside the MCP startup scope are not listed)",
	"duplicate_message":        "close refused because the message matches your recent close of a sibling; write a message specific to this issue or close as duplicate-of/superseded-by",
}

func (h toolHandlers) scopedCloseError(err error) error {
	if h.options.Scope.Mode() == ScopeAll {
		return err
	}
	var envelope generated.ErrorEnvelope
	if !errors.As(err, &envelope) {
		return err
	}
	if message, guarded := crossScopeCloseGuardMessages[envelope.ErrorData.Code]; guarded {
		return fmt.Errorf("%s: %s", envelope.ErrorData.Code, message)
	}
	return err
}

func (h toolHandlers) reopen(ctx context.Context, _ *sdkmcp.CallToolRequest, input ReopenInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	response, err := h.options.Client.ReopenIssue(ctx, &generated.ReopenIssueRequestOptions{
		PathParams: &generated.ReopenIssuePath{ProjectID: project.ID, Ref: ref},
		Body:       &generated.ReopenIssueBody{Actor: &h.options.Actor},
	})
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, &response.Event)
}

func (h toolHandlers) createLinks(ctx context.Context, project ProjectIdentity, input CreateInput) ([]generated.CreateInitialLinkBody, error) {
	links := make([]generated.CreateInitialLinkBody, 0, 1+len(input.Blocks)+len(input.BlockedBy)+len(input.Related))
	add := func(ref string, linkType generated.CreateInitialLinkBodyType, incoming bool) error {
		target, err := h.relationshipRef(ctx, project, ref)
		if err != nil {
			return err
		}
		var incomingPointer *bool
		if incoming {
			incomingPointer = &incoming
		}
		links = append(links, generated.CreateInitialLinkBody{
			Type: linkType, ToRef: target.IssueUID, ToProjectUID: &target.ProjectUID, Incoming: incomingPointer,
		})
		return nil
	}
	if input.Parent != "" {
		if err := add(input.Parent, generated.Parent, false); err != nil {
			return nil, err
		}
	}
	for _, ref := range input.Blocks {
		if err := add(ref, generated.Blocks, false); err != nil {
			return nil, err
		}
	}
	for _, ref := range input.BlockedBy {
		if err := add(ref, generated.Blocks, true); err != nil {
			return nil, err
		}
	}
	for _, ref := range input.Related {
		if err := add(ref, generated.Related, false); err != nil {
			return nil, err
		}
	}
	return links, nil
}

func (h toolHandlers) linksDelta(ctx context.Context, project ProjectIdentity, input EditInput) (*generated.LinksDelta, bool, error) {
	delta := &generated.LinksDelta{}
	var changed bool
	var requested bool
	addExpectedProject := func(target relationshipTarget) {
		if delta.ExpectedProjectUids == nil {
			delta.ExpectedProjectUids = make(map[string]string)
		}
		delta.ExpectedProjectUids[target.IssueUID] = target.ProjectUID
	}
	setOne := func(target **string, raw string) error {
		requested = true
		resolved, err := h.relationshipRef(ctx, project, raw)
		if err != nil {
			return err
		}
		*target = &resolved.IssueUID
		addExpectedProject(resolved)
		changed = true
		return nil
	}
	setMany := func(target *[]string, raw []string, tolerateMissing bool) error {
		for _, item := range raw {
			requested = true
			resolved, err := h.relationshipRef(ctx, project, item)
			if err != nil {
				if tolerateMissing && isHTTPStatus(err, http.StatusNotFound) {
					continue
				}
				return err
			}
			*target = append(*target, resolved.IssueUID)
			addExpectedProject(resolved)
			changed = true
		}
		return nil
	}
	if input.Parent != nil {
		if err := setOne(&delta.SetParent, *input.Parent); err != nil {
			return nil, false, err
		}
	}
	if input.RemoveParent != nil {
		if err := setOne(&delta.RemoveParent, *input.RemoveParent); err != nil {
			return nil, false, err
		}
	}
	for target, refs := range map[*[]string][]string{
		&delta.AddBlocks:    input.AddBlocks,
		&delta.AddBlockedBy: input.AddBlockedBy,
		&delta.AddRelated:   input.AddRelated,
	} {
		if err := setMany(target, refs, false); err != nil {
			return nil, false, err
		}
	}
	for target, refs := range map[*[]string][]string{
		&delta.RemoveBlocks:    input.RemoveBlocks,
		&delta.RemoveBlockedBy: input.RemoveBlockedBy,
		&delta.RemoveRelated:   input.RemoveRelated,
	} {
		if err := setMany(target, refs, true); err != nil {
			return nil, false, err
		}
	}
	if !changed {
		return nil, requested, nil
	}
	return delta, requested, nil
}

func (h toolHandlers) boundRelationshipRef(raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errors.New("relationship reference must not be empty")
	}
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("relationship reference %q is invalid", ref)
	}
	if parsed.ULID != "" {
		return "", fmt.Errorf("relationship reference %q is an unscoped UID; use a bound-project short reference", ref)
	}
	if len(parsed.ShortID) == shortid.MaxLength {
		return "", fmt.Errorf("relationship reference %q uses an ambiguous full-length short ID; use the Kata CLI for this target", ref)
	}
	if parsed.Project != "" && parsed.Project != h.options.ProjectName {
		return "", fmt.Errorf("relationship reference %q is outside bound project %q", ref, h.options.ProjectName)
	}
	return parsed.ShortID, nil
}

func (h toolHandlers) readProjects(ctx context.Context, selector string) ([]ProjectIdentity, error) {
	if strings.TrimSpace(selector) != "" {
		project, err := h.options.Scope.Project(ctx, h.options.Client, selector, false)
		if err != nil {
			return nil, err
		}
		return []ProjectIdentity{project}, nil
	}
	return h.options.Scope.Projects(ctx, h.options.Client, false)
}

// searchProjects skips the catalog for unrestricted global search, which
// reports no project scope; allowlists and project searches still resolve it.
func (h toolHandlers) searchProjects(ctx context.Context, input SearchInput) ([]ProjectIdentity, error) {
	if input.All && h.options.Scope.Mode() == ScopeAll {
		return nil, nil
	}
	return h.readProjects(ctx, input.Project)
}

func (h toolHandlers) issueCreateTarget(ctx context.Context, selector string) (ProjectIdentity, error) {
	if strings.TrimSpace(selector) == "" && h.options.ResolveCreateProject != nil {
		id, err := h.options.ResolveCreateProject(ctx)
		if err != nil {
			return ProjectIdentity{}, fmt.Errorf("multi-project operations require project: %w", err)
		}
		projects, err := h.options.Scope.Projects(ctx, h.options.Client, false)
		if err != nil {
			return ProjectIdentity{}, err
		}
		if i := slices.IndexFunc(projects, func(p ProjectIdentity) bool { return p.ID == id }); i >= 0 {
			return projects[i], nil
		}
	}
	return h.createTarget(ctx, selector)
}

func (h toolHandlers) createTarget(ctx context.Context, selector string) (ProjectIdentity, error) {
	selector = strings.TrimSpace(selector)
	if h.options.Scope.Mode() != ScopeBound && selector == "" {
		return ProjectIdentity{}, errors.New("multi-project operations require project")
	}
	return h.options.Scope.Project(ctx, h.options.Client, selector, false)
}

func createMetadata(input CreateInput) (map[string]any, error) {
	patch := copyMetadata(input.Metadata)
	if input.ScheduledOn != "" {
		if _, exists := patch["scheduled_on"]; exists {
			return nil, errors.New("scheduled_on is present in both the dedicated field and metadata")
		}
		patch["scheduled_on"] = input.ScheduledOn
	}
	if input.Timezone != "" {
		if _, exists := patch["timezone"]; exists {
			return nil, errors.New("timezone is present in both the dedicated field and metadata")
		}
		patch["timezone"] = input.Timezone
	}
	for key, value := range patch {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("metadata %q: %w", key, err)
		}
		if err := metadata.ValidateCreateValue(metadata.IssueRegistry, key, raw); err != nil {
			return nil, fmt.Errorf("metadata %q: %w", key, err)
		}
	}
	if len(patch) == 0 {
		return nil, nil
	}
	return patch, nil
}

func editMetadata(input EditInput) (map[string]any, error) {
	patch := copyMetadata(input.Metadata)
	if input.ScheduledOn != nil && input.ClearScheduledOn {
		return nil, errors.New("scheduled_on and clear_scheduled_on are mutually exclusive")
	}
	if input.Timezone != nil && input.ClearTimezone {
		return nil, errors.New("timezone and clear_timezone are mutually exclusive")
	}
	if input.ScheduledOn != nil || input.ClearScheduledOn {
		if _, exists := patch["scheduled_on"]; exists {
			return nil, errors.New("scheduled_on is present in both the dedicated field and metadata")
		}
		if input.ClearScheduledOn {
			patch["scheduled_on"] = nil
		} else {
			patch["scheduled_on"] = *input.ScheduledOn
		}
	}
	if input.Timezone != nil || input.ClearTimezone {
		if _, exists := patch["timezone"]; exists {
			return nil, errors.New("timezone is present in both the dedicated field and metadata")
		}
		if input.ClearTimezone {
			patch["timezone"] = nil
		} else {
			patch["timezone"] = *input.Timezone
		}
	}
	for key, value := range patch {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("metadata %q: %w", key, err)
		}
		if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
			return nil, fmt.Errorf("metadata %q: %w", key, err)
		}
	}
	if len(patch) == 0 {
		return nil, nil
	}
	return patch, nil
}

func copyMetadata(source map[string]any) map[string]any {
	if len(source) == 0 {
		return make(map[string]any)
	}
	result := make(map[string]any, len(source)+2)
	maps.Copy(result, source)
	return result
}

type relationshipTarget struct {
	IssueUID   string
	ProjectUID string
}

func (h toolHandlers) relationshipRef(ctx context.Context, source ProjectIdentity, raw string) (relationshipTarget, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return relationshipTarget{}, errors.New("relationship reference must not be empty")
	}
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return relationshipTarget{}, fmt.Errorf("relationship reference %q is invalid", ref)
	}
	if parsed.ULID != "" {
		return relationshipTarget{}, fmt.Errorf("relationship reference %q is an unscoped UID; use a project-qualified short reference", ref)
	}
	if len(parsed.ShortID) == shortid.MaxLength {
		return relationshipTarget{}, fmt.Errorf("relationship reference %q uses an ambiguous full-length short ID; use a shorter project-qualified reference", ref)
	}
	targetProject := source
	if h.options.Scope.Mode() == ScopeBound {
		if parsed.Project != "" && parsed.Project != source.Name {
			return relationshipTarget{}, fmt.Errorf("relationship reference %q is outside bound project %q", ref, source.Name)
		}
	} else {
		if parsed.Project == "" {
			return relationshipTarget{}, errors.New("multi-project relationships require project#ref")
		}
		targetProject, err = h.options.Scope.Project(ctx, h.options.Client, parsed.Project, false)
		if err != nil {
			return relationshipTarget{}, err
		}
	}
	shown, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: targetProject.ID, Ref: parsed.ShortID},
	})
	if err != nil {
		return relationshipTarget{}, err
	}
	projectUID := ""
	if shown.Issue.ProjectUID != nil {
		projectUID = *shown.Issue.ProjectUID
	}
	if _, err := h.currentIssueProject(ctx, targetProject, issueFromShow(shown.Issue)); err != nil {
		return relationshipTarget{}, err
	}
	if shown.Issue.UID == "" || projectUID == "" {
		return relationshipTarget{}, fmt.Errorf("relationship reference %q did not resolve to immutable identity", ref)
	}
	return relationshipTarget{IssueUID: shown.Issue.UID, ProjectUID: projectUID}, nil
}

// outputProjectScope returns the singular project only when exactly one
// project was queried; multi-project responses carry the projects list and
// omit the singular field instead of populating an invalid zero identity.
func outputProjectScope(projects []ProjectIdentity) (*ProjectIdentity, []ProjectIdentity) {
	if len(projects) == 1 {
		return &projects[0], nil
	}
	return nil, projects
}

func projectIDSet(projects []ProjectIdentity) map[int64]struct{} {
	result := make(map[int64]struct{}, len(projects))
	for _, project := range projects {
		result[project.ID] = struct{}{}
	}
	return result
}

func outputRef(mode ScopeMode, shortID, qualified string) string {
	if mode == ScopeBound {
		return shortID
	}
	return qualified
}

func successorSummary(mode ScopeMode, issue *generated.IssueRef) *LinkPeerSummary {
	if issue == nil {
		return nil
	}
	return &LinkPeerSummary{UID: issue.UID, Ref: outputRef(mode, issue.ShortID, issue.QualifiedID), QualifiedRef: issue.QualifiedID, Status: issue.Status}
}

func (h toolHandlers) summaryFromIssue(project ProjectIdentity, issue generated.Issue) IssueSummary {
	return IssueSummary{
		Author:              authorname.Display(issue.Author),
		AccountableActor:    displayActor(issue.AccountableActor),
		SourceActor:         displayActor(issue.SourceActor),
		AuthorityUID:        issue.AuthorityUID,
		Teammate:            issue.Teammate,
		Verification:        (*string)(issue.Verification),
		UID:                 issue.UID,
		Ref:                 outputRef(h.options.Scope.Mode(), issue.ShortID, project.Name+"#"+issue.ShortID),
		QualifiedRef:        project.Name + "#" + issue.ShortID,
		Title:               issue.Title,
		Status:              issue.Status,
		Owner:               issue.Owner,
		AssignmentExpiresOn: formatOptionalTime(issue.AssignmentExpiresOn),
		Priority:            issue.Priority,
		Revision:            issue.Revision,
		ContentRevision:     &issue.ContentRevision,
		UpdatedAt:           formatTime(issue.UpdatedAt),
		ScheduledOn:         metadataString(issue.Metadata, "scheduled_on"),
		Timezone:            metadataString(issue.Metadata, "timezone"),
		updatedAt:           issue.UpdatedAt,
	}
}

func (h toolHandlers) summaryFromIssueOut(project ProjectIdentity, issue generated.IssueOut) IssueSummary {
	qualified := issue.QualifiedID
	if qualified == "" {
		qualified = project.Name + "#" + issue.ShortID
	}
	projectUID := project.UID
	if issue.ProjectUID != nil {
		projectUID = *issue.ProjectUID
	}
	return IssueSummary{
		oversized:           issue.Oversized != nil && *issue.Oversized,
		projectUID:          projectUID,
		Author:              authorname.Display(issue.Author),
		AccountableActor:    displayActor(issue.AccountableActor),
		SourceActor:         displayActor(issue.SourceActor),
		AuthorityUID:        issue.AuthorityUID,
		Teammate:            issue.Teammate,
		Verification:        (*string)(issue.Verification),
		WebURL:              issue.WebURL,
		UID:                 issue.UID,
		Ref:                 outputRef(h.options.Scope.Mode(), issue.ShortID, qualified),
		QualifiedRef:        qualified,
		Title:               issue.Title,
		Status:              issue.Status,
		Owner:               issue.Owner,
		AssignmentExpiresOn: formatOptionalTime(issue.AssignmentExpiresOn),
		Priority:            issue.Priority,
		Labels:              new(nonNilStrings(issue.Labels)),
		Blocked:             issue.Blocked,
		Revision:            issue.Revision,
		ContentRevision:     &issue.ContentRevision,
		UpdatedAt:           formatTime(issue.UpdatedAt),
		ScheduledOn:         metadataString(issue.Metadata, "scheduled_on"),
		Timezone:            metadataString(issue.Metadata, "timezone"),
		ScheduledOnDate:     issue.ScheduledOnDate,
		DeadlineOnDate:      issue.DeadlineOnDate,
		updatedAt:           issue.UpdatedAt,
		metadata:            issue.Metadata,
	}
}

func summaryFromGlobalIssue(mode ScopeMode, issue generated.ListGlobalIssueOut) IssueSummary {
	projectUID := ""
	if issue.ProjectUID != nil {
		projectUID = *issue.ProjectUID
	}
	return IssueSummary{
		oversized:        issue.Oversized != nil && *issue.Oversized,
		projectUID:       projectUID,
		Author:           authorname.Display(issue.Author),
		AccountableActor: displayActor(issue.AccountableActor),
		SourceActor:      displayActor(issue.SourceActor),
		AuthorityUID:     issue.AuthorityUID,
		Teammate:         issue.Teammate,
		Verification:     (*string)(issue.Verification),
		WebURL:           issue.WebURL,
		UID:              issue.UID, Ref: outputRef(mode, issue.ShortID, issue.QualifiedID), QualifiedRef: issue.QualifiedID,
		Title: issue.Title, Status: issue.Status, Owner: issue.Owner,
		AssignmentExpiresOn: formatOptionalTime(issue.AssignmentExpiresOn), Priority: issue.Priority,
		Labels: new(nonNilStrings(issue.Labels)), Blocked: issue.Blocked,
		Revision: issue.Revision, ContentRevision: &issue.ContentRevision, UpdatedAt: formatTime(issue.UpdatedAt),
		ScheduledOn: metadataString(issue.Metadata, "scheduled_on"), Timezone: metadataString(issue.Metadata, "timezone"),
		ScheduledOnDate: issue.ScheduledOnDate, DeadlineOnDate: issue.DeadlineOnDate,
		updatedAt: issue.UpdatedAt, metadata: issue.Metadata,
	}
}

func summaryFromReadyGlobalIssue(mode ScopeMode, issue generated.ReadyGlobalIssueOut) IssueSummary {
	return IssueSummary{
		Author:           authorname.Display(issue.Author),
		AccountableActor: displayActor(issue.AccountableActor),
		SourceActor:      displayActor(issue.SourceActor),
		AuthorityUID:     issue.AuthorityUID,
		Teammate:         issue.Teammate,
		Verification:     (*string)(issue.Verification),
		WebURL:           issue.WebURL,
		UID:              issue.UID, Ref: outputRef(mode, issue.ShortID, issue.QualifiedID), QualifiedRef: issue.QualifiedID,
		Title: issue.Title, Status: issue.Status, Owner: issue.Owner,
		AssignmentExpiresOn: formatOptionalTime(issue.AssignmentExpiresOn), Priority: issue.Priority,
		Labels: new(nonNilStrings(issue.Labels)), Blocked: issue.Blocked,
		Revision: issue.Revision, ContentRevision: &issue.ContentRevision, UpdatedAt: formatTime(issue.UpdatedAt),
		ScheduledOn: metadataString(issue.Metadata, "scheduled_on"), Timezone: metadataString(issue.Metadata, "timezone"),
		ScheduledOnDate: issue.ScheduledOnDate, DeadlineOnDate: issue.DeadlineOnDate,
		updatedAt: issue.UpdatedAt,
	}
}

func metadataString(values map[string]any, key string) *string {
	value, ok := values[key].(string)
	if !ok {
		return nil
	}
	return &value
}

func (h toolHandlers) mutation(project ProjectIdentity, issue generated.Issue, changed bool, reused *bool, event *generated.Event) MutationOutput {
	return MutationOutput{
		Project: project,
		Issue:   h.summaryFromIssue(project, issue),
		Changed: changed,
		Reused:  reused,
		Event:   eventSummary(event),
	}
}

func eventSummary(event *generated.Event) *EventSummary {
	if event == nil || event.UID == "" {
		return nil
	}
	return &EventSummary{UID: event.UID, Type: event.Type, Actor: authorname.Display(event.Actor)}
}

// displayActor formats an optional actor label without changing the record it
// came from.
func displayActor(actor *string) *string {
	if actor == nil {
		return nil
	}
	return new(authorname.Display(*actor))
}

func commentSummary(comment generated.Comment) CommentSummary {
	handle := ""
	if comment.Teammate != nil {
		handle = *comment.Teammate
	}
	return CommentSummary{
		AttributedTeammate: comment.AttributedTeammate,
		AccountableActor:   displayActor(comment.AccountableActor),
		SourceActor:        displayActor(comment.SourceActor),
		AuthorityUID:       comment.AuthorityUID,
		Verification:       (*string)(comment.Verification),
		Teammate:           handle,
		UID:                comment.UID,
		Author:             authorname.Display(comment.Author),
		AuthorFilter:       comment.Author,
		Body:               comment.Body,
		CreatedAt:          formatTime(comment.CreatedAt),
	}
}

func linkSummary(issueUID string, link generated.LinkOut) LinkSummary {
	peer, typeName := linkPeerAndType(issueUID, link)
	return LinkSummary{
		Type:         typeName,
		QualifiedRef: peer.QualifiedID,
		Status:       peer.Status,
	}
}

func linkPeerAndType(issueUID string, link generated.LinkOut) (generated.LinkPeer, string) {
	peer := link.To
	typeName := link.Type
	if link.To.UID == issueUID {
		peer = link.From
		switch link.Type {
		case "blocks":
			typeName = "blocked_by"
		case "parent":
			typeName = "child"
		}
	}
	return peer, typeName
}

// linkPeerScopeFilter returns a predicate reporting whether a relationship
// peer may be published. Daemon-wide scope allows every peer. Otherwise the
// peer's UID must resolve into an active project authorized by immutable
// project identity; the peer's display project name is never consulted
// because a concurrent rename can reuse an in-scope name. Lookups are cached
// per predicate, so callers should build one per response.
func (h toolHandlers) linkPeerScopeFilter(ctx context.Context) (func(generated.LinkPeer) (bool, error), error) {
	if h.options.Scope.Mode() == ScopeAll {
		return func(generated.LinkPeer) (bool, error) { return true, nil }, nil
	}
	projects, err := h.options.Scope.Projects(ctx, h.options.Client, false)
	if err != nil {
		return nil, err
	}
	activeProjectIDs := projectIDSet(projects)
	resolved := make(map[string]bool)
	return func(peer generated.LinkPeer) (bool, error) {
		if allowed, ok := resolved[peer.UID]; ok {
			return allowed, nil
		}
		allowed, err := h.issueUIDInScope(ctx, peer.UID, activeProjectIDs)
		if err != nil {
			return false, err
		}
		resolved[peer.UID] = allowed
		return allowed, nil
	}, nil
}

func blockingCycleSummaries(mode ScopeMode, response *generated.EditIssueResponse) []BlockingCycleSummary {
	var result []BlockingCycleSummary
	for _, cycle := range response.BlockingCycles {
		path := make([]LinkPeerSummary, 0, len(cycle.Path))
		for _, member := range cycle.Path {
			path = append(path, linkPeerSummaryValue(mode, generated.LinkPeer{
				UID: member.UID, ShortID: member.ShortID, QualifiedID: member.QualifiedID, Status: member.Status,
			}))
		}
		var undo BlockingCycleUndo
		if response.Issue.UID == path[0].UID {
			undo.Ref = path[0].QualifiedRef
			undo.RemoveBlocks = []string{path[1].QualifiedRef}
		} else {
			undo.Ref = path[1].QualifiedRef
			undo.RemoveBlockedBy = []string{path[0].QualifiedRef}
		}
		result = append(result, BlockingCycleSummary{Path: path, Undo: undo})
	}
	return result
}

// scopedLinkChanges removes relationship-change peers outside the active
// startup scope before the deltas reach the client. Live edit responses must
// not retain archived allowlist members, and peer UIDs must resolve into an
// active project authorized by immutable project identity.
func (h toolHandlers) scopedLinkChanges(ctx context.Context, changes *generated.LinkChanges) (*generated.LinkChanges, error) {
	if changes == nil || h.options.Scope.Mode() == ScopeAll {
		return changes, nil
	}
	allowed, err := h.linkPeerScopeFilter(ctx)
	if err != nil {
		return nil, err
	}
	keep := func(peers []generated.LinkPeer) ([]generated.LinkPeer, error) {
		kept := make([]generated.LinkPeer, 0, len(peers))
		for _, peer := range peers {
			ok, allowErr := allowed(peer)
			if allowErr != nil {
				return nil, allowErr
			}
			if ok {
				kept = append(kept, peer)
			}
		}
		if len(kept) == 0 {
			return nil, nil
		}
		return kept, nil
	}
	keepOne := func(peer *generated.LinkPeer) (*generated.LinkPeer, error) {
		if peer == nil {
			return nil, nil
		}
		ok, allowErr := allowed(*peer)
		if allowErr != nil || !ok {
			return nil, allowErr
		}
		return peer, nil
	}
	for _, peers := range []*[]generated.LinkPeer{
		&changes.BlockedByAdded, &changes.BlockedByRemoved,
		&changes.BlocksAdded, &changes.BlocksRemoved,
		&changes.RelatedAdded, &changes.RelatedRemoved,
	} {
		filtered, filterErr := keep(*peers)
		if filterErr != nil {
			return nil, filterErr
		}
		*peers = filtered
	}
	for _, peer := range []**generated.LinkPeer{&changes.ParentRemoved, &changes.ParentSet} {
		filtered, filterErr := keepOne(*peer)
		if filterErr != nil {
			return nil, filterErr
		}
		*peer = filtered
	}
	return changes, nil
}

func linkChangesSummary(mode ScopeMode, changes *generated.LinkChanges) *LinkChangesSummary {
	if changes == nil {
		return nil
	}
	return &LinkChangesSummary{
		BlockedByAdded:   linkPeerSummaries(mode, changes.BlockedByAdded),
		BlockedByRemoved: linkPeerSummaries(mode, changes.BlockedByRemoved),
		BlocksAdded:      linkPeerSummaries(mode, changes.BlocksAdded),
		BlocksRemoved:    linkPeerSummaries(mode, changes.BlocksRemoved),
		ParentRemoved:    linkPeerSummary(mode, changes.ParentRemoved),
		ParentSet:        linkPeerSummary(mode, changes.ParentSet),
		RelatedAdded:     linkPeerSummaries(mode, changes.RelatedAdded),
		RelatedRemoved:   linkPeerSummaries(mode, changes.RelatedRemoved),
	}
}

func linkPeerSummaries(mode ScopeMode, peers []generated.LinkPeer) []LinkPeerSummary {
	if len(peers) == 0 {
		return nil
	}
	result := make([]LinkPeerSummary, 0, len(peers))
	for index := range peers {
		result = append(result, linkPeerSummaryValue(mode, peers[index]))
	}
	return result
}

func linkPeerSummary(mode ScopeMode, peer *generated.LinkPeer) *LinkPeerSummary {
	if peer == nil {
		return nil
	}
	summary := linkPeerSummaryValue(mode, *peer)
	return &summary
}

func linkPeerSummaryValue(mode ScopeMode, peer generated.LinkPeer) LinkPeerSummary {
	return LinkPeerSummary{
		UID:          peer.UID,
		Ref:          outputRef(mode, peer.ShortID, peer.QualifiedID),
		QualifiedRef: peer.QualifiedID,
		Status:       peer.Status,
	}
}

func (h toolHandlers) convertEvidence(ctx context.Context, project ProjectIdentity, input Evidence) (generated.Evidence, error) {
	typeName := strings.TrimSpace(input.Type)
	allowed := map[string]bool{
		"file": true, "attachment": true, "commit": true, "pr": true, "test": true, "reviewed-paths": true,
		"external": true, "no-change-audit": true, "duplicate-of": true, "superseded-by": true, "confirmed": true, "refuted": true,
	}
	if !allowed[typeName] {
		return generated.Evidence{}, fmt.Errorf("unknown type %q", typeName)
	}
	if typeName != "file" && input.File != nil {
		return generated.Evidence{}, errors.New("file payload requires file type")
	}
	paths := compactStrings(input.Paths)
	result := generated.Evidence{Type: typeName, Paths: paths}
	if strings.TrimSpace(input.AttachmentID) != "" {
		result.AttachmentID = new(input.AttachmentID)
	}
	result.Comment = optionalString(input.Comment)
	result.Sha = optionalString(input.SHA)
	result.URL = optionalString(input.URL)
	result.Command = optionalString(input.Command)
	result.Account = optionalString(input.Account)
	result.Rationale = optionalString(input.Rationale)
	if input.IssueRef != "" {
		target, err := h.relationshipRef(ctx, project, input.IssueRef)
		if err != nil {
			return generated.Evidence{}, err
		}
		result.IssueRef = &target.IssueUID
	}
	switch typeName {
	case "file":
		if input.File == nil {
			return generated.Evidence{}, errors.New("file evidence requires file reference")
		}
		if err := input.File.ValidateRequest(); err != nil {
			return generated.Evidence{}, err
		}
		result.File = &generated.FileEvidenceRef{
			Source: input.File.Source,
			Path:   input.File.Path,
		}
	case "confirmed", "refuted":
		if result.Comment == nil {
			return generated.Evidence{}, fmt.Errorf("%s evidence requires comment", typeName)
		}
	case "attachment":
		if result.AttachmentID == nil {
			return generated.Evidence{}, errors.New("attachment evidence requires attachment_id")
		}

	case "commit":
		if result.Sha == nil {
			return generated.Evidence{}, errors.New("commit evidence requires sha")
		}
	case "pr":
		if result.URL == nil {
			return generated.Evidence{}, errors.New("pr evidence requires url")
		}
	case "test":
		if result.Command == nil {
			return generated.Evidence{}, errors.New("test evidence requires command")
		}
	case "reviewed-paths":
		if len(result.Paths) == 0 {
			return generated.Evidence{}, errors.New("reviewed-paths evidence requires paths")
		}
	case "external":
		if result.Account == nil {
			return generated.Evidence{}, errors.New("external evidence requires account")
		}
	case "no-change-audit":
		if result.Rationale == nil {
			return generated.Evidence{}, errors.New("no-change-audit evidence requires rationale")
		}
	case "duplicate-of", "superseded-by":
		if result.IssueRef == nil {
			return generated.Evidence{}, fmt.Errorf("%s evidence requires issue_ref", typeName)
		}
	}
	return result, nil
}

func successResult() *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{}
}

func boundedLimit(value int) (int, error) {
	if value == 0 {
		return defaultResultLimit, nil
	}
	if value < 1 || value > maximumResultLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", maximumResultLimit)
	}
	return value, nil
}

func validatePriority(priority *int64) error {
	if priority != nil && (*priority < 0 || *priority > 4) {
		return errors.New("priority must be between 0 and 4")
	}
	return nil
}

func priorityQuery(priority *int64) (*string, error) {
	if err := validatePriority(priority); err != nil {
		return nil, err
	}
	if priority == nil {
		return nil, nil
	}
	value := strconv.FormatInt(*priority, 10)
	return &value, nil
}

func optionalString(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func optionalTrue(value bool) *bool {
	if !value {
		return nil
	}
	return &value
}

func compactStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func formatOptionalTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := formatTime(*value)
	return &formatted
}

func (h toolHandlers) requireCommentLinksAPI(ctx context.Context) error {
	health, err := h.options.Client.Health(ctx)
	if err != nil {
		return err
	}
	reported := ""
	if health.APISchemaVersion != nil {
		reported = *health.APISchemaVersion
	}
	if !semver.IsValid("v"+reported) || semver.Compare("v"+reported, "v0.28.0") < 0 {
		return fmt.Errorf("typed comment links require daemon API 0.28.0 or newer; daemon reports %q; upgrade the daemon", reported)
	}
	return nil
}

func commentReadSummary(c generated.CommentOut) CommentSummary {
	out := CommentSummary{
		AttributedTeammate: c.AttributedTeammate,
		AccountableActor:   displayActor(c.AccountableActor),
		SourceActor:        displayActor(c.SourceActor),
		AuthorityUID:       c.AuthorityUID,
		Verification:       (*string)(c.Verification),
		BacklinksTruncated: commentValue(c.BacklinksTruncated),
		UID:                c.UID,
		Handle:             commentValue(c.Handle),
		Author:             authorname.Display(c.Author),
		AuthorFilter:       c.Author,
		Teammate:           commentValue(c.Teammate),
		Body:               c.Body,
		CreatedAt:          formatTime(c.CreatedAt),
		IssueUID:           commentValue(c.IssueUID),
		IssueShortID:       commentValue(c.IssueShortID),
		Backlinks:          []commentref.Link{},
	}
	if c.EditedAt != nil {
		out.EditedAt = formatTime(*c.EditedAt)
	}
	if c.Reply != nil {
		link := commentLinkSummary(*c.Reply)
		out.Reply = &link
	}
	for _, link := range c.Backlinks {
		out.Backlinks = append(out.Backlinks, commentLinkSummary(link))
	}
	return out
}
func commentLinkSummary(r generated.CommentLink) commentref.Link {
	return commentref.Link{AttributedTeammate: r.AttributedTeammate, Body: commentValue(r.Body), CreatedAt: commentValue(r.CreatedAt), EditedAt: r.EditedAt, UID: commentValue(r.UID), Handle: commentValue(r.Handle), Kind: r.Kind, Author: authorname.Display(commentValue(r.Author)), Teammate: commentValue(r.Teammate), IssueUID: commentValue(r.IssueUID), IssueShortID: commentValue(r.IssueShortID), ProjectUID: commentValue(r.ProjectUID), ProjectID: commentValue(r.ProjectID), Status: commentValue(r.Status), TargetEdited: commentValue(r.TargetEdited)}
}
func commentValue[T any](v *T) T {
	if v != nil {
		return *v
	}
	var zero T
	return zero
}

func optionalCommentEnum[T ~string](value string) *T {
	if value == "" {
		return nil
	}
	converted := T(value)
	return &converted
}

func (h toolHandlers) contributionContext(ctx context.Context, override *string) (context.Context, error) {
	handle, err := teammate.Resolve(override, h.options.Teammate)
	if err != nil {
		return ctx, err
	}
	return kataclient.WithTeammate(ctx, handle), nil
}
