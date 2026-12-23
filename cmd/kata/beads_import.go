package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/importlabels"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	beadsSource               = "beads"
	maxBeadsCommentsJSONBytes = 16 * 1024 * 1024
)

type beadsIssue struct {
	ID           string            `json:"id"`
	Title        string            `json:"title"`
	Description  string            `json:"description"`
	Status       string            `json:"status"`
	Priority     int               `json:"priority"`
	IssueType    string            `json:"issue_type"`
	Owner        string            `json:"owner"`
	Assignee     string            `json:"assignee"`
	CreatedAt    time.Time         `json:"created_at"`
	CreatedBy    string            `json:"created_by"`
	UpdatedAt    time.Time         `json:"updated_at"`
	ClosedAt     *time.Time        `json:"closed_at"`
	CloseReason  string            `json:"close_reason"`
	Labels       []string          `json:"labels"`
	Dependencies []beadsDependency `json:"dependencies"`
	CommentCount *int              `json:"comment_count"`
}

type beadsDependency struct {
	IssueID     string `json:"issue_id"`
	DependsOnID string `json:"depends_on_id"`
	Type        string `json:"type"`
	CreatedBy   string `json:"created_by"`
	Metadata    string `json:"metadata"`
	CreatedAt   string `json:"created_at"`
}

type beadsComment struct {
	ID        string    `json:"id"`
	IssueID   string    `json:"issue_id"`
	Author    string    `json:"author"`
	Text      string    `json:"text"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

func (c *beadsComment) UnmarshalJSON(data []byte) error {
	type commentAlias beadsComment
	var raw struct {
		commentAlias
		ID jsontext.Value `json:"id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = beadsComment(raw.commentAlias)
	if len(raw.ID) == 0 || bytes.Equal(bytes.TrimSpace(raw.ID), []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(raw.ID, &c.ID); err == nil {
		return nil
	}
	if raw.ID.Kind() == '0' {
		c.ID = string(raw.ID)
		return nil
	}
	return fmt.Errorf("beads comment id must be a string or number")
}

type beadsDependencyPair struct{ blocker, waiting int }

type beadsImportRequest struct {
	dependencies []beadsDependencyPair
	Actor        string                  `json:"actor"`
	Source       string                  `json:"source"`
	Items        []beadsImportIssueInput `json:"items"`
}

type beadsImportIssueInput struct {
	ExternalID   string                    `json:"external_id"`
	Title        string                    `json:"title"`
	Body         string                    `json:"body"`
	Author       string                    `json:"author"`
	Owner        *string                   `json:"owner,omitempty"`
	Priority     *int64                    `json:"priority,omitempty"`
	Status       string                    `json:"status"`
	ClosedReason *string                   `json:"closed_reason,omitempty"`
	CreatedAt    time.Time                 `json:"created_at"`
	UpdatedAt    time.Time                 `json:"updated_at"`
	ClosedAt     *time.Time                `json:"closed_at,omitempty"`
	Labels       []string                  `json:"labels,omitempty"`
	Comments     []beadsImportCommentInput `json:"comments,omitempty"`
	Links        []beadsImportLinkInput    `json:"links,omitempty"`
}

type beadsImportCommentInput struct {
	ExternalID string    `json:"external_id"`
	Author     string    `json:"author"`
	Body       string    `json:"body"`
	CreatedAt  time.Time `json:"created_at"`
}

type beadsImportLinkInput struct {
	Type             string `json:"type"`
	TargetExternalID string `json:"target_external_id"`
}

func runBeadsImport(cmd *cobra.Command) error {
	ctx := cmd.Context()
	workspace, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return err
	}
	ctx, baseURL, err := ensureDaemonContext(ctx)
	if err != nil {
		return err
	}
	projectID, err := resolveProjectID(ctx, baseURL, workspace)
	if err != nil {
		projectID, err = resolveBeadsProjectOrInit(ctx, cmd, baseURL, workspace, err)
		if err != nil {
			return err
		}
	}

	actor, _ := resolveActor(ctx, flags.As, nil)
	req, err := collectBeadsImportRequest(ctx, workspace, actor)
	if err != nil {
		return err
	}

	client, err := httpClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var body generated.ImportIssuesBody
	if err := json.Unmarshal(data, &body); err != nil {
		return err
	}
	response, callErr := apiClient.ImportIssuesWithResponse(ctx, &generated.ImportIssuesRequestOptions{PathParams: &generated.ImportIssuesPath{ProjectID: projectID}, Body: &body})
	if response == nil {
		return externalCLITransportError(response, callErr)
	}
	if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	if response.JSON200 == nil {
		return fmt.Errorf("missing Beads import result")
	}
	summary := response.JSON200
	summary.Links += req.addMissingDependencies(ctx, cmd, apiClient, projectID, summary.Items)
	return printBeadsImportResult(cmd, summary, projectID)
}

// ImportBatch handles links on new blockers, but skips unchanged blockers
// even when the issue waiting on them is new.
func (req beadsImportRequest) addMissingDependencies(ctx context.Context, cmd *cobra.Command, client *kataclient.Client, projectID int64, results []generated.ImportItemResult) int64 {
	if len(req.dependencies) == 0 {
		return 0
	}
	byID := make(map[string]generated.ImportItemResult, len(results))
	for _, result := range results {
		byID[result.ExternalID] = result
	}
	pairs := slices.DeleteFunc(req.dependencies, func(pair beadsDependencyPair) bool {
		return byID[req.Items[pair.blocker].ExternalID].Status == "created"
	})
	if len(pairs) == 0 {
		return 0
	}
	issues, err := listBeadsIssues(ctx, client, projectID)
	if err != nil {
		if !flags.Quiet {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: the import finished, but Kata could not check for missing Beads dependencies: %s. To check again, rerun the same import command.\n", textsafe.Line(err.Error()))
		}
		return 0
	}
	var added int64
	for _, pair := range pairs {
		blocker, waiting := req.Items[pair.blocker], req.Items[pair.waiting]
		from, to := byID[blocker.ExternalID], byID[waiting.ExternalID]
		source, ok := issues[from.IssueShortID]
		target, found := issues[to.IssueShortID]
		if !ok || !found || slices.ContainsFunc(source.Blocks, func(link generated.LinkPeer) bool { return link.UID == target.UID }) {
			continue
		}
		var linkErr error
		switch to.Status {
		case "created", "updated":
			changed, err := addBeadsLink(ctx, client, projectID, req.Actor, from.IssueShortID, to.IssueShortID)
			if err == nil {
				if changed {
					added++
				}
				continue
			}
			linkErr = err
		case "unchanged":
			if blocker.Status != "open" || waiting.Status != "open" {
				continue
			}
		default:
			continue
		}
		if !flags.Quiet {
			warnMissingBeadsLink(cmd, from, to, linkErr)
		}
	}
	return added
}

func listBeadsIssues(ctx context.Context, client *kataclient.Client, projectID int64) (map[string]*generated.IssueOut, error) {
	resp, err := client.ListIssuesWithResponse(ctx, &generated.ListIssuesRequestOptions{
		PathParams: &generated.ListIssuesPath{ProjectID: projectID},
		Query:      &generated.ListIssuesQuery{Compact: new(true)},
	})
	if resp == nil {
		return nil, externalCLITransportError(resp, err)
	}
	if err := externalCLIResponseError(resp.StatusCode, resp.Body, err); err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("missing issue list")
	}
	issues := make(map[string]*generated.IssueOut, len(resp.JSON200.Issues))
	for i := range resp.JSON200.Issues {
		issue := &resp.JSON200.Issues[i]
		issues[issue.ShortID] = issue
	}
	return issues, nil
}

func addBeadsLink(ctx context.Context, client *kataclient.Client, projectID int64, actor, blocker, waiting string) (bool, error) {
	resp, err := client.CreateLinkWithResponse(ctx, &generated.CreateLinkRequestOptions{
		PathParams: &generated.CreateLinkPath{ProjectID: projectID, Ref: blocker},
		Body:       &generated.CreateLinkBody{Actor: &actor, Type: "blocks", ToRef: waiting},
	})
	if resp == nil {
		return false, externalCLITransportError(resp, err)
	}
	if err := externalCLIResponseError(resp.StatusCode, resp.Body, err); err != nil {
		return false, err
	}
	if resp.JSON200 == nil {
		return false, errors.New("missing link result")
	}
	return resp.JSON200.Changed, nil
}

func warnMissingBeadsLink(cmd *cobra.Command, from, to generated.ImportItemResult, linkErr error) {
	commands, err := retryCommandArgs(cmd, "edit", []string{"--blocked-by", from.IssueShortID}, nil, []string{to.IssueShortID})
	command := commands.POSIX
	if runtime.GOOS == "windows" {
		command = commands.PowerShell
	}
	if err != nil {
		command = fmt.Sprintf("kata edit --blocked-by %s -- %s", from.IssueShortID, to.IssueShortID)
	}
	waiting := fmt.Sprintf("%s (%s)", textsafe.Line(to.ExternalID), to.IssueShortID)
	blocker := fmt.Sprintf("%s (%s)", textsafe.Line(from.ExternalID), from.IssueShortID)
	if linkErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: Beads issue %s depends on %s, but Kata could not add that dependency: %s. To try again, run: %s\n", waiting, blocker, textsafe.Line(linkErr.Error()), command)
		return
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: Beads issue %s depends on %s, but that dependency is missing in Kata. The import did not add it because you may have removed it on purpose. To add it, run: %s\n", waiting, blocker, command)
}

func collectBeadsImportRequest(ctx context.Context, workspace, actor string) (beadsImportRequest, error) {
	bdPath, err := exec.LookPath("bd")
	if err != nil {
		return beadsImportRequest{}, &cliError{
			Message:  "beads import requires bd on PATH",
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	exportData, err := runBeadsExport(ctx, workspace, bdPath)
	if err != nil {
		return beadsImportRequest{}, err
	}
	issues, err := parseBeadsExport(bytes.NewReader(exportData))
	if err != nil {
		return beadsImportRequest{}, err
	}
	comments := make(map[string][]beadsComment, len(issues))
	for _, issue := range issues {
		data, err := runBD(ctx, workspace, bdPath, "comments", issue.ID, "--json")
		if err != nil {
			return beadsImportRequest{}, err
		}
		parsed, err := parseBeadsCommentsJSON(bytes.NewReader(data))
		if err != nil {
			return beadsImportRequest{}, err
		}
		comments[issue.ID] = parsed
	}
	return buildBeadsImportRequest(bytes.NewReader(exportData), comments, actor)
}

func runBeadsExport(ctx context.Context, workspace, bdPath string) ([]byte, error) {
	out, err := runBD(ctx, workspace, bdPath, "export", "--no-memories")
	if err == nil {
		return out, nil
	}
	var commandErr *bdCommandError
	if !errors.As(err, &commandErr) || !strings.Contains(commandErr.stderr, "unknown flag: --no-memories") {
		return nil, err
	}
	return runBD(ctx, workspace, bdPath, "export")
}

type bdCommandError struct {
	args   []string
	stderr string
	err    error
}

func (e *bdCommandError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = e.err.Error()
	}
	return fmt.Sprintf("bd %s: %s", strings.Join(e.args, " "), msg)
}

func (e *bdCommandError) Unwrap() error {
	return e.err
}

func runBD(ctx context.Context, workspace, bdPath string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bdPath, args...) //nolint:gosec // bd path comes from PATH lookup and args are fixed by kata.
	cmd.Dir = workspace
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &bdCommandError{args: args, stderr: stderr.String(), err: err}
	}
	return out, nil
}

func resolveBeadsProjectOrInit(ctx context.Context, cmd *cobra.Command, baseURL, start string, err error) (int64, error) {
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "project_not_initialized" {
		return 0, err
	}
	if !personAtTerminal(cmd) {
		return 0, beadsInitRequiredError()
	}
	client, clientErr := httpClientFor(ctx, baseURL)
	if clientErr != nil {
		return 0, clientErr
	}
	ran, initErr := askToInit(cmd, daemonAPI{ctx: ctx, client: client, baseURL: baseURL}, start)
	if initErr != nil {
		return 0, initErr
	}
	if !ran {
		return 0, beadsInitRequiredError()
	}
	return resolveProjectID(ctx, baseURL, start)
}

func beadsInitRequiredError() error {
	return &cliError{Message: "run kata init first", Kind: kindValidation, ExitCode: ExitValidation}
}

func printBeadsImportResult(cmd *cobra.Command, summary *generated.ImportBatchResult, projectID int64) error {
	if currentOutputMode() == outputJSON {
		return json.MarshalWrite(cmd.OutOrStdout(), summary)
	}
	if flags.Quiet {
		return nil
	}
	if currentOutputMode() == outputAgent {
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"OK import source_format=beads project=%d created=%d updated=%d unchanged=%d comments=%d links=%d\n",
			projectID, summary.Created, summary.Updated, summary.Unchanged, summary.Comments, summary.Links)
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(),
		"imported beads: created %d, updated %d, unchanged %d, comments %d, links %d\n",
		summary.Created, summary.Updated, summary.Unchanged, summary.Comments, summary.Links)
	return err
}

func parseBeadsExport(r io.Reader) ([]beadsIssue, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var out []beadsIssue
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var issue beadsIssue
		if err := json.Unmarshal([]byte(line), &issue); err != nil {
			return nil, fmt.Errorf("decode beads export: %w", err)
		}
		out = append(out, issue)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan beads export: %w", err)
	}
	return out, nil
}

func parseBeadsCommentsJSON(r io.Reader) ([]beadsComment, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBeadsCommentsJSONBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read beads comments: %w", err)
	}
	if len(data) > maxBeadsCommentsJSONBytes {
		return nil, &cliError{
			Message:  fmt.Sprintf("beads comments JSON exceeds %d byte limit", maxBeadsCommentsJSONBytes),
			Kind:     kindValidation,
			ExitCode: ExitValidation,
		}
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] == '[' {
		var comments []beadsComment
		if err := json.Unmarshal(data, &comments); err != nil {
			return nil, fmt.Errorf("decode beads comments: %w", err)
		}
		return comments, nil
	}
	var wrapped struct {
		Comments []beadsComment `json:"comments"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("decode beads comments: %w", err)
	}
	return wrapped.Comments, nil
}

func buildBeadsImportRequest(r io.Reader, comments map[string][]beadsComment, actor string) (beadsImportRequest, error) {
	issues, err := parseBeadsExport(r)
	if err != nil {
		return beadsImportRequest{}, err
	}

	req := beadsImportRequest{Actor: actor, Source: beadsSource, Items: make([]beadsImportIssueInput, 0, len(issues))}
	indexByID := make(map[string]int, len(issues))
	for _, b := range issues {
		rawStatus := strings.TrimSpace(b.Status)
		status := mapBeadsStatus(rawStatus)

		labels := []string{"source:beads", beadsIDLabel(b.ID)}
		seenLabels := map[string]struct{}{}
		labels = importlabels.AppendNormalized(nil, seenLabels, labels...)
		// Preserve the original beads status as a label whenever the
		// raw value isn't trivially "open" or "closed" — keeps the
		// "blocked"/"in_progress"/etc. distinction visible after the
		// kata-side status collapse to open/closed.
		if rawStatus != "" && rawStatus != "open" && rawStatus != "closed" {
			labels = importlabels.AppendNormalized(labels, seenLabels, "beads-status:"+rawStatus)
		}
		for _, label := range b.Labels {
			labels = importlabels.AppendNormalized(labels, seenLabels, label)
		}

		var owner *string
		for _, candidate := range []string{b.Owner, b.Assignee} {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				owner = &trimmed
				break
			}
		}
		author := strings.TrimSpace(b.CreatedBy)
		if author == "" {
			author = actor
		}
		if strings.TrimSpace(b.Title) == "" {
			return beadsImportRequest{}, fmt.Errorf("beads issue %q missing title", b.ID)
		}

		closedAt := b.ClosedAt
		var closedReason *string
		if status == "closed" {
			mapped := mapBeadsCloseReason(b.CloseReason)
			closedReason = &mapped
			if closedAt == nil {
				updatedAt := b.UpdatedAt
				closedAt = &updatedAt
			}
		}

		issueComments := comments[b.ID]
		commentCount := len(issueComments)
		if b.CommentCount != nil {
			commentCount = *b.CommentCount
		}
		item := beadsImportIssueInput{
			ExternalID:   b.ID,
			Title:        b.Title,
			Body:         strings.TrimRight(b.Description, "\n") + beadsFooter(b, commentCount),
			Author:       author,
			Owner:        owner,
			Priority:     mapBeadsPriority(b.Priority),
			Status:       status,
			ClosedReason: closedReason,
			CreatedAt:    b.CreatedAt,
			UpdatedAt:    b.UpdatedAt,
			ClosedAt:     closedAt,
			Labels:       labels,
		}
		for _, c := range issueComments {
			commentAuthor := strings.TrimSpace(c.Author)
			if commentAuthor == "" {
				commentAuthor = actor
			}
			commentBody := c.Text
			if commentBody == "" {
				commentBody = c.Body
			}
			item.Comments = append(item.Comments, beadsImportCommentInput{
				ExternalID: c.ID,
				Author:     commentAuthor,
				Body:       commentBody,
				CreatedAt:  c.CreatedAt,
			})
		}
		req.Items = append(req.Items, item)
		indexByID[b.ID] = len(req.Items) - 1
	}

	seen := make(map[beadsDependencyPair]bool)
	for i, b := range issues {
		for _, dep := range b.Dependencies {
			if strings.TrimSpace(dep.DependsOnID) == "" {
				continue
			}
			idx, ok := indexByID[dep.DependsOnID]
			if !ok {
				return beadsImportRequest{}, fmt.Errorf("beads dependency target %q for %s not found in export", dep.DependsOnID, b.ID)
			}
			req.Items[idx].Links = append(req.Items[idx].Links, beadsImportLinkInput{Type: "blocks", TargetExternalID: b.ID})
			switch dep.Type {
			case "", "blocks", "conditional-blocks", "waits-for":
				pair := beadsDependencyPair{idx, i}
				if !seen[pair] {
					seen[pair] = true
					req.dependencies = append(req.dependencies, pair)
				}
			}
		}
	}

	return req, nil
}

func beadsIDLabel(id string) string {
	const prefix = "beads-id:"
	return prefix + importlabels.NormalizeMax(id, 64-len(prefix))
}

func mapBeadsCloseReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "done", "wontfix", "duplicate":
		return strings.TrimSpace(reason)
	default:
		return "done"
	}
}

// mapBeadsStatus collapses beads' richer status vocabulary
// (open / in_progress / blocked / closed / merged / etc.) into
// kata's binary open|closed. Empty string defaults to open.
// Anything that looks terminal — "closed", "done", "merged", "wontfix",
// "duplicate" — maps to closed; everything else (open, in_progress,
// blocked, ready, triage, future statuses we haven't seen yet) maps to
// open. The original raw status is preserved as a "beads-status:<x>"
// label by the caller when it isn't trivially open/closed.
func mapBeadsStatus(raw string) string {
	switch raw {
	case "", "open", "in_progress", "blocked", "ready", "triage", "todo", "doing":
		return "open"
	case "closed", "done", "merged", "wontfix", "duplicate", "resolved":
		return "closed"
	default:
		// Conservative default: unknown beads statuses ride into kata as
		// open so the import keeps making forward progress. The raw
		// value is captured in the beads-status:<raw> label.
		return "open"
	}
}

func beadsFooter(b beadsIssue, commentCount int) string {
	labels, err := json.Marshal(b.Labels)
	if err != nil {
		labels = []byte("[]")
	}
	closedAt := ""
	if b.ClosedAt != nil {
		closedAt = b.ClosedAt.Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("\n---\nImported from Beads\nbeads_id: %s\nbeads_type: %s\nbeads_original_labels: %s\nbeads_created_at: %s\nbeads_updated_at: %s\nbeads_closed_at: %s\nbeads_close_reason: %s\nbeads_comment_count: %d\n",
		b.ID,
		b.IssueType,
		string(labels),
		b.CreatedAt.Format(time.RFC3339Nano),
		b.UpdatedAt.Format(time.RFC3339Nano),
		closedAt,
		b.CloseReason,
		commentCount,
	)
}

// mapBeadsPriority maps the beads priority integer (0-N) to a kata
// priority pointer (0..4 or nil). Beads ships values 0..3 (critical /
// high / medium / low) by convention; kata ranges 0..4 (0 = highest).
// We pass a value through verbatim when it lands inside the kata range
// and drop priorities outside [0..4] to nil rather than rejecting the
// whole import — preserves migration progress when a Beads workspace
// has stray data.
func mapBeadsPriority(p int) *int64 {
	if p < 0 || p > 4 {
		return nil
	}
	v := int64(p)
	return &v
}
