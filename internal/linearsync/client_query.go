package linearsync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"go.kenn.io/kata/internal/issuesync"
)

const scopeQuery = `query KataLinearScope($team: String!) { viewer { organization { id } } team(id: $team) { id name archivedAt organization { id } } }`
const projectQuery = `query KataLinearProject($project: String!, $team: ID!) { project(id: $project) { id name archivedAt trashed teams(first: 100, filter: { id: { eq: $team } }) { nodes { id } pageInfo { hasNextPage endCursor } } } }`
const statesQuery = `query KataLinearStates($after: String, $filter: WorkflowStateFilter!) { workflowStates(first: 100, after: $after, filter: $filter) { nodes { id type position archivedAt team { id } } pageInfo { hasNextPage endCursor } } }`
const issueFields = `id identifier title description url priority createdAt updatedAt archivedAt trashed completedAt canceledAt team { id } project { id } state { id } creator { id } assignee { id }`

// Linear's top-level issues filter on a team ID can return issues from other
// teams, so the read goes through the team's own issues connection.
const issuesQuery = `query KataLinearIssues($team: String!, $after: String, $filter: IssueFilter!) { team(id: $team) { issues(first: 100, after: $after, filter: $filter) { nodes { ` + issueFields + ` } pageInfo { hasNextPage endCursor } } } }`
const commentsQuery = `query KataLinearComments($after: String, $filter: CommentFilter!) { comments(first: 100, after: $after, filter: $filter) { nodes { id body createdAt user { id } issue { id } } pageInfo { hasNextPage endCursor } } }`

type identity struct {
	ID string `json:"id"`
}

func (s *clientSession) Scope(ctx context.Context, c Config) (Scope, error) {
	if err := s.validate(c); err != nil {
		return Scope{}, err
	}
	raw, err := s.query(ctx, scopeQuery, map[string]any{"team": c.TeamID})
	if err != nil {
		return Scope{}, err
	}
	var data struct {
		Viewer *struct {
			Organization identity `json:"organization"`
		} `json:"viewer"`
		Team *struct {
			ID           string     `json:"id"`
			Name         string     `json:"name"`
			ArchivedAt   *time.Time `json:"archivedAt"`
			Organization identity   `json:"organization"`
		} `json:"team"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return Scope{}, fmt.Errorf("invalid Linear scope response")
	}
	if data.Viewer == nil || data.Team == nil || data.Viewer.Organization.ID != c.WorkspaceID || data.Team.ID != c.TeamID || data.Team.Organization.ID != c.WorkspaceID || data.Team.ArchivedAt != nil {
		return Scope{}, fmt.Errorf("linear workspace or team is unavailable or does not match: %w", issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable))
	}
	scope := Scope{WorkspaceID: c.WorkspaceID, TeamID: c.TeamID, ProjectID: c.ProjectID, Name: data.Team.Name}
	if c.ProjectID != "" {
		raw, err = s.query(ctx, projectQuery, map[string]any{"project": c.ProjectID, "team": c.TeamID})
		if err != nil {
			return Scope{}, err
		}
		var data struct {
			Project *struct {
				ID         string     `json:"id"`
				Name       string     `json:"name"`
				ArchivedAt *time.Time `json:"archivedAt"`
				Trashed    *bool      `json:"trashed"`
				Teams      struct {
					Nodes []identity `json:"nodes"`
				} `json:"teams"`
			} `json:"project"`
		}
		if json.Unmarshal(raw, &data) != nil {
			return Scope{}, fmt.Errorf("invalid Linear project response")
		}
		if data.Project == nil || data.Project.ID != c.ProjectID || data.Project.ArchivedAt != nil || data.Project.Trashed != nil && *data.Project.Trashed {
			return Scope{}, fmt.Errorf("linear project is unavailable or does not match: %w", issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable))
		}
		found := false
		for _, team := range data.Project.Teams.Nodes {
			if team.ID == c.TeamID {
				found = true
			}
		}
		if !found {
			return Scope{}, fmt.Errorf("linear project does not belong to selected team: %w", issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable))
		}
		scope.Name = data.Project.Name
	}
	return scope, nil
}

// readCollection pages through the connection at path in the response, adding
// the cursor to vars on each request.
func readCollection(ctx context.Context, s *clientSession, query string, vars map[string]any, path ...string) ([]jsontext.Value, error) {
	var rows []jsontext.Value
	cursor := ""
	seen := map[string]bool{}
	size := 0
	for range maxPages {
		var after any
		if cursor != "" {
			after = cursor
		}
		variables := maps.Clone(vars)
		variables["after"] = after
		raw, err := s.query(ctx, query, variables)
		if err != nil {
			return nil, err
		}
		size += len(raw)
		if size > 128<<20 {
			return nil, fmt.Errorf("linear collection exceeds 128 MiB")
		}
		for _, key := range path {
			var data map[string]jsontext.Value
			if json.Unmarshal(raw, &data) != nil {
				return nil, fmt.Errorf("invalid Linear collection")
			}
			raw = data[key]
		}
		var conn struct {
			Nodes    *[]jsontext.Value `json:"nodes"`
			PageInfo *struct {
				HasNextPage *bool   `json:"hasNextPage"`
				EndCursor   *string `json:"endCursor"`
			} `json:"pageInfo"`
		}
		if json.Unmarshal(raw, &conn) != nil || conn.Nodes == nil || conn.PageInfo == nil || conn.PageInfo.HasNextPage == nil {
			return nil, fmt.Errorf("incomplete Linear pagination")
		}
		if len(rows)+len(*conn.Nodes) > maxItems {
			return nil, fmt.Errorf("linear collection exceeds 10000 records")
		}
		rows = append(rows, (*conn.Nodes)...)
		if !*conn.PageInfo.HasNextPage {
			return rows, nil
		}
		if conn.PageInfo.EndCursor == nil || *conn.PageInfo.EndCursor == "" || seen[*conn.PageInfo.EndCursor] {
			return nil, fmt.Errorf("missing or repeated Linear pagination cursor")
		}
		cursor = *conn.PageInfo.EndCursor
		seen[cursor] = true
	}
	return nil, fmt.Errorf("linear pagination exceeds 1000 pages")
}
func teamFilter(c Config) map[string]any {
	return map[string]any{"team": map[string]any{"id": map[string]any{"eq": c.TeamID}}}
}
func (s *clientSession) States(ctx context.Context, c Config) ([]State, error) {
	if err := s.validate(c); err != nil {
		return nil, err
	}
	rows, err := readCollection(ctx, s, statesQuery, map[string]any{"filter": teamFilter(c)}, "workflowStates")
	if err != nil {
		return nil, err
	}
	states := make([]State, 0, len(rows))
	for _, raw := range rows {
		var row struct {
			ID         string     `json:"id"`
			Type       string     `json:"type"`
			Position   *float64   `json:"position"`
			ArchivedAt *time.Time `json:"archivedAt"`
			Team       identity   `json:"team"`
		}
		if json.Unmarshal(raw, &row) != nil || row.Position == nil || row.Team.ID != c.TeamID {
			return nil, fmt.Errorf("invalid Linear workflow response")
		}
		id, err := CanonicalID(row.ID)
		if err != nil {
			return nil, err
		}
		if row.ArchivedAt != nil {
			continue
		}
		states = append(states, State{ID: id, Type: row.Type, Position: *row.Position})
	}
	if _, err := stateTypes(states); err != nil {
		return nil, fmt.Errorf("%v: %w", err, issuesync.NewPublicationValidationError(issuesync.PublicationSchemaInvalid))
	}
	return states, nil
}

type issueWire struct {
	ID          string     `json:"id"`
	Identifier  string     `json:"identifier"`
	URL         string     `json:"url"`
	Title       *string    `json:"title"`
	Description *string    `json:"description"`
	Priority    *float64   `json:"priority"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	ArchivedAt  *time.Time `json:"archivedAt"`
	Trashed     *bool      `json:"trashed"`
	CompletedAt *time.Time `json:"completedAt"`
	CanceledAt  *time.Time `json:"canceledAt"`
	Team        *identity  `json:"team"`
	State       *identity  `json:"state"`
	Project     *identity  `json:"project"`
	Creator     *identity  `json:"creator"`
	Assignee    *identity  `json:"assignee"`
}

func decodeIssue(raw jsontext.Value, c Config, content bool) (Issue, error) {
	var fields map[string]jsontext.Value
	var row issueWire
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &row) != nil || row.Team == nil || row.State == nil {
		return Issue{}, fmt.Errorf("invalid Linear issue response")
	}
	keys := []string{"id", "team", "project", "state", "updatedAt", "archivedAt", "trashed", "completedAt", "canceledAt"}
	if content {
		keys = append(keys, "identifier", "url", "title", "description", "priority", "createdAt", "creator", "assignee")
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return Issue{}, fmt.Errorf("incomplete Linear issue response")
		}
	}
	id, err := CanonicalID(row.ID)
	if err != nil {
		return Issue{}, err
	}
	state, err := CanonicalID(row.State.ID)
	if err != nil {
		return Issue{}, err
	}
	i := Issue{ID: id, StateID: state, TeamID: row.Team.ID, Identifier: row.Identifier, URL: row.URL, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, ArchivedAt: row.ArchivedAt, CompletedAt: row.CompletedAt, CanceledAt: row.CanceledAt}
	i.Trashed = row.Trashed != nil && *row.Trashed
	for _, pair := range []struct {
		in  *identity
		out *string
	}{{row.Project, &i.ProjectID}, {row.Creator, &i.CreatorID}, {row.Assignee, &i.AssigneeID}} {
		if pair.in != nil {
			*pair.out, err = CanonicalID(pair.in.ID)
			if err != nil {
				return Issue{}, err
			}
		}
	}
	if !issueScope(c, i) || !validTime(i.UpdatedAt) {
		return Issue{}, fmt.Errorf("linear issue is outside selected scope or has invalid version")
	}
	if content {
		if row.Title == nil || row.Priority == nil || math.Trunc(*row.Priority) != *row.Priority || *row.Priority < 0 || *row.Priority > 4 {
			return Issue{}, fmt.Errorf("incomplete Linear issue content")
		}
		i.Title = *row.Title
		i.Priority = int(*row.Priority)
		if row.Description != nil {
			i.Description = *row.Description
		}
	}
	return i, nil
}

// Comments reads every comment on the given issues. It filters by issue ID
// because Linear's comment filter on an issue's team can return other teams'
// comments.
func (s *clientSession) Comments(ctx context.Context, c Config, issueIDs []string) ([]Comment, error) {
	if err := s.validate(c); err != nil {
		return nil, err
	}
	requested := map[string]bool{}
	var rows []jsontext.Value
	for chunk := range slices.Chunk(issueIDs, 100) {
		for _, id := range chunk {
			requested[id] = true
		}
		page, err := readCollection(ctx, s, commentsQuery, map[string]any{"filter": map[string]any{"issue": map[string]any{"id": map[string]any{"in": chunk}}}}, "comments")
		if err != nil {
			return nil, err
		}
		if len(rows)+len(page) > maxItems {
			return nil, fmt.Errorf("linear collection exceeds 10000 comments")
		}
		rows = append(rows, page...)
	}
	comments := make([]Comment, 0, len(rows))
	for _, raw := range rows {
		var row struct {
			ID        string    `json:"id"`
			Body      *string   `json:"body"`
			CreatedAt time.Time `json:"createdAt"`
			User      *identity `json:"user"`
			Issue     *identity `json:"issue"`
		}
		if json.Unmarshal(raw, &row) != nil || row.Body == nil || row.Issue == nil || !validTime(row.CreatedAt) {
			return nil, fmt.Errorf("invalid Linear comment response")
		}
		comment := Comment{Body: *row.Body, CreatedAt: row.CreatedAt}
		var err error
		if comment.ID, err = CanonicalID(row.ID); err != nil {
			return nil, err
		}
		if comment.IssueID, err = CanonicalID(row.Issue.ID); err != nil {
			return nil, err
		}
		if !requested[comment.IssueID] {
			return nil, fmt.Errorf("linear comment is outside selected scope")
		}
		if row.User != nil {
			if comment.AuthorID, err = CanonicalID(row.User.ID); err != nil {
				return nil, err
			}
		}
		comments = append(comments, comment)
	}
	return comments, nil
}

func (s *clientSession) Issues(ctx context.Context, c Config) ([]Issue, error) {
	if err := s.validate(c); err != nil {
		return nil, err
	}
	filter := map[string]any{}
	if c.ProjectID != "" {
		filter["project"] = map[string]any{"id": map[string]any{"eq": c.ProjectID}}
	}
	if c.Since != "" {
		filter["updatedAt"] = map[string]any{"gt": c.Since}
	}
	rows, err := readCollection(ctx, s, issuesQuery, map[string]any{"team": c.TeamID, "filter": filter}, "team", "issues")
	if err != nil {
		return nil, err
	}
	items := make([]Issue, 0, len(rows))
	seen := map[string]bool{}
	for _, raw := range rows {
		i, err := decodeIssue(raw, c, true)
		if err != nil {
			return nil, err
		}
		if seen[i.ID] {
			return nil, fmt.Errorf("duplicate Linear issue identity")
		}
		seen[i.ID] = true
		if i.ArchivedAt == nil && !i.Trashed {
			items = append(items, i)
		}
	}
	return items, nil
}
