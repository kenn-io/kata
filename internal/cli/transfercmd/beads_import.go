package transfercmd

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/importlabels"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	beadsSource               = "beads"
	maxBeadsCommentsJSONBytes = 16 * 1024 * 1024
)

type beadsIssue struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`

	Design             string     `json:"design"`
	AcceptanceCriteria string     `json:"acceptance_criteria"`
	Notes              string     `json:"notes"`
	ExternalRef        string     `json:"external_ref"`
	DueAt              *time.Time `json:"due_at"`
	DeferUntil         *time.Time `json:"defer_until"`

	Status       string            `json:"status"`
	Priority     int               `json:"priority"`
	IssueType    string            `json:"issue_type"`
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

type beadsImportRequest struct {
	skippedExternalDependencies int
	Actor                       string                  `json:"actor"`
	Source                      string                  `json:"source"`
	Items                       []beadsImportIssueInput `json:"items"`
}

type beadsImportIssueInput struct {
	// Send empty dates explicitly so a reimport can clear them.
	ScheduledOn  string                    `json:"scheduled_on"`
	DeadlineOn   string                    `json:"deadline_on"`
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

type beadsImportSummary struct {
	Source    string `json:"source"`
	Created   int    `json:"created"`
	Updated   int    `json:"updated"`
	Unchanged int    `json:"unchanged"`
	Comments  int    `json:"comments"`
	Links     int    `json:"links"`

	Items []generated.ImportItemResult `json:"items"`
}

func runBeadsImport(cmd *cobra.Command) error {
	ctx := cmd.Context()
	workspace, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return err
	}
	ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
	if err != nil {
		return err
	}
	projectID, err := cli.ResolveProjectID(ctx, baseURL, workspace)
	if err != nil {
		projectID, err = resolveBeadsProjectOrInit(ctx, cmd, baseURL, workspace, err)
		if err != nil {
			return err
		}
	}

	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	req, err := collectBeadsImportRequest(ctx, workspace, actor)
	if err != nil {
		return err
	}

	client, err := cli.LongRunningClientFor(ctx, baseURL)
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
		return cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	return printBeadsImportResult(cmd, response.Body, projectID, req.skippedExternalDependencies)
}

func collectBeadsImportRequest(ctx context.Context, workspace, actor string) (beadsImportRequest, error) {
	bdPath, err := exec.LookPath("bd")
	if err != nil {
		return beadsImportRequest{}, &cli.Error{
			Message:  "beads import requires bd on PATH",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	exportData, readonly, err := runBeadsExport(ctx, workspace, bdPath)
	if err != nil {
		return beadsImportRequest{}, err
	}
	issues, err := parseBeadsExport(bytes.NewReader(exportData))
	if err != nil {
		return beadsImportRequest{}, err
	}
	comments := make(map[string][]beadsComment, len(issues))
	for _, issue := range issues {
		args := []string{"comments", issue.ID, "--json"}
		if readonly {
			args = append(args, "--readonly")
		}
		data, err := runBD(ctx, workspace, bdPath, args...)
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

// runBeadsExport exports the workspace without letting bd change it, dropping
// only the flags an older bd does not recognize. It reports whether bd accepted
// --readonly. Flags follow the subcommand because an older bd given an unknown
// flag first can report an unknown command instead.
func runBeadsExport(ctx context.Context, workspace, bdPath string) (data []byte, readonly bool, err error) {
	flags := []string{"--readonly", "--no-memories"}
	for {
		data, err = runBD(ctx, workspace, bdPath, append([]string{"export"}, flags...)...)
		rejected := slices.IndexFunc(flags, func(flag string) bool { return isUnknownBDFlag(err, flag) })
		if rejected < 0 {
			return data, slices.Contains(flags, "--readonly"), err
		}
		flags = slices.Delete(flags, rejected, rejected+1)
	}
}

func isUnknownBDFlag(err error, flag string) bool {
	var commandErr *bdCommandError
	return errors.As(err, &commandErr) && strings.Contains(commandErr.stderr, "unknown flag: "+flag)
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
	var ce *cli.Error
	if !errors.As(err, &ce) || ce.Code != "project_not_initialized" {
		return 0, err
	}
	if !cli.PersonAtTerminal(cmd) {
		return 0, beadsInitRequiredError()
	}
	client, clientErr := cli.HTTPClientFor(ctx, baseURL)
	if clientErr != nil {
		return 0, clientErr
	}
	ran, initErr := cli.AskToInit(cmd, cli.DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, start)
	if initErr != nil {
		return 0, initErr
	}
	if !ran {
		return 0, beadsInitRequiredError()
	}
	return cli.ResolveProjectID(ctx, baseURL, start)
}

func beadsInitRequiredError() error {
	return &cli.Error{Message: "run kata init first", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
}

func printBeadsImportResult(cmd *cobra.Command, bs []byte, projectID int64, skipped int) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		out, err := withSkippedExternalDependencies(bs, skipped)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(out)
		return err
	}
	if cli.Flags.Quiet {
		return nil
	}
	var summary beadsImportSummary
	if err := json.Unmarshal(bs, &summary); err != nil {
		return err
	}
	format, label := "imported beads: created %d, updated %d, unchanged %d, comments %d, links %d", ", skipped external dependencies "
	args := []any{summary.Created, summary.Updated, summary.Unchanged, summary.Comments, summary.Links}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		format = "OK import source_format=beads project=%d created=%d updated=%d unchanged=%d comments=%d links=%d"
		label, args = " skipped_external_dependencies=", append([]any{projectID}, args...)
	}
	if skipped > 0 {
		format += label + strconv.Itoa(skipped)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), format+"\n", args...); err != nil {
		return err
	}
	return cli.PrintSkippedImportParents(cmd.OutOrStdout(), summary.Items)
}

// withSkippedExternalDependencies adds a non-zero skip count to the import response.
func withSkippedExternalDependencies(bs []byte, skipped int) ([]byte, error) {
	if skipped <= 0 {
		return bs, nil
	}
	var result map[string]jsontext.Value
	if err := json.Unmarshal(bs, &result); err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]jsontext.Value{}
	}
	result["skipped_external_dependencies"] = jsontext.Value(strconv.Itoa(skipped))
	encoded, err := json.Marshal(result, json.Deterministic(true))
	return append(encoded, '\n'), err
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
		return nil, &cli.Error{
			Message:  fmt.Sprintf("beads comments JSON exceeds %d byte limit", maxBeadsCommentsJSONBytes),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	list := jsontext.Value(data)
	if list.Kind() == '{' {
		// bd wraps the list in "data" when BD_JSON_ENVELOPE=1.
		var wrapped struct {
			Data     jsontext.Value `json:"data"`
			Comments jsontext.Value `json:"comments"`
		}
		if err := json.Unmarshal(data, &wrapped); err != nil {
			return nil, fmt.Errorf("decode beads comments: %w", err)
		}
		list = wrapped.Data
		if list == nil {
			list = wrapped.Comments
		}
		if list == nil {
			return nil, errors.New(`decode beads comments: response has no "data" or "comments" list`)
		}
	}
	// Older bd versions print null for an issue without comments.
	var comments []beadsComment
	if err := json.Unmarshal(list, &comments); err != nil {
		return nil, fmt.Errorf("decode beads comments: %w", err)
	}
	return comments, nil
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
			ScheduledOn:  beadsDate(b.DeferUntil),
			DeadlineOn:   beadsDate(b.DueAt),
			Title:        b.Title,
			Body:         beadsBody(b, commentCount),
			Author:       author,
			Owner:        cli.OptionalString(strings.TrimSpace(b.Assignee)),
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

	for i, b := range issues {
		for _, dep := range b.Dependencies {
			if strings.TrimSpace(dep.DependsOnID) == "" {
				continue
			}
			if strings.HasPrefix(dep.DependsOnID, "external:") {
				req.Items[i].Body += "beads_external_dependency: " + dep.DependsOnID + "\n"
				req.skippedExternalDependencies++
				continue
			}
			idx, ok := indexByID[dep.DependsOnID]
			if !ok {
				return beadsImportRequest{}, fmt.Errorf("beads dependency target %q for %s not found in export", dep.DependsOnID, b.ID)
			}
			from, target := indexByID[b.ID], dep.DependsOnID
			var kind string
			switch strings.TrimSpace(dep.Type) {
			case "", "blocks", "conditional-blocks", "waits-for":
				from, target, kind = idx, b.ID, "blocks"
			case "parent-child":
				kind = "parent"
			default:
				kind = "related"
			}
			req.Items[from].Links = append(req.Items[from].Links, beadsImportLinkInput{Type: kind, TargetExternalID: target})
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

func beadsBody(b beadsIssue, commentCount int) string {
	var body strings.Builder
	description := strings.TrimRight(b.Description, "\n")
	body.WriteString(description)
	for _, section := range []struct{ heading, text string }{
		{"Design", b.Design},
		{"Acceptance criteria", b.AcceptanceCriteria},
		{"Notes", b.Notes},
	} {
		if strings.TrimSpace(section.text) == "" {
			continue
		}
		if body.Len() > 0 {
			body.WriteString("\n\n")
		}
		fmt.Fprintf(&body, "## %s\n\n%s", section.heading, strings.TrimRight(section.text, "\r\n"))
	}
	if body.Len() > len(description) {
		body.WriteString("\n")
	}
	body.WriteString(beadsFooter(b, commentCount))
	return body.String()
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
	footer := fmt.Sprintf("\n---\nImported from Beads\nbeads_id: %s\nbeads_type: %s\nbeads_original_labels: %s\nbeads_created_at: %s\nbeads_updated_at: %s\nbeads_closed_at: %s\nbeads_close_reason: %s\nbeads_comment_count: %d\n",
		b.ID,
		b.IssueType,
		string(labels),
		b.CreatedAt.Format(time.RFC3339Nano),
		b.UpdatedAt.Format(time.RFC3339Nano),
		closedAt,
		b.CloseReason,
		commentCount,
	)
	if ref := strings.TrimSpace(b.ExternalRef); ref != "" {
		footer += "beads_external_ref: " + ref + "\n"
	}
	return footer
}

func beadsDate(date *time.Time) string {
	if date == nil {
		return ""
	}
	return date.UTC().Format(time.RFC3339Nano)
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
