package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ResolveProjectID resolves the project ID by calling
// POST /api/v1/projects/resolve on the daemon.
//
// A global --project value wins and is sent as the project name, allowing
// project-scoped commands to target any project from any directory. Otherwise,
// start_path lets the daemon resolve by alias first and repair stale .kata.toml
// bindings after project rename/merge. A readable local .kata.toml is still
// parsed before the daemon call so malformed config fails with a direct fix-it
// error instead of being hidden behind daemon-side path resolution.
func ResolveProjectID(ctx context.Context, baseURL, startPath string) (int64, error) {
	id, _, err := ResolveProjectIDAndName(ctx, baseURL, startPath)
	return id, err
}

// ResolveProjectIDAndName is ResolveProjectID plus the project's canonical
// name. Used by ref-consuming commands that need the project name to format
// qualified IDs ("<project>#<short_id>") for display or for the destructive
// confirmation header.
//
// Wire shape is chosen client-side so configured remote daemons never have
// to stat the client's filesystem (issues #35 and #521). Priority order:
//
//  1. --project X → {name: X}. Explicit target — alias-first repair
//     would risk redirecting to a different project.
//  2. .kata.toml readable → {name, alias?}. Daemon does alias-first
//     repair; on rename the client rewrites .kata.toml to the
//     canonical name returned in the response.
//  3. Git workspace, no .kata.toml → {alias}. Daemon does strict
//     alias lookup; unknown alias is 404 (init owns create-by-
//     convention from git remotes — resolve never creates).
//  4. Neither → project_not_initialized for configured remotes and hubs;
//     {start_path} remains the legacy local-daemon fallback.
func ResolveProjectIDAndName(ctx context.Context, baseURL, startPath string) (int64, string, error) {
	client, err := HTTPClientFor(ctx, baseURL)
	if err != nil {
		return 0, "", err
	}
	return ResolveProjectIDAndNameWithClient(
		DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, startPath)
}

// ResolveProjectIDAndNameWithClient resolves the project of startPath.
func ResolveProjectIDAndNameWithClient(
	a DaemonAPI,
	startPath string,
) (int64, string, error) {
	return ResolveProjectIDAndNameWithDaemonHeaders(a, startPath, nil)
}

// ResolveProjectIDAndNameWithClientHeaders is
// ResolveProjectIDAndNameWithClient with extra request headers.
func ResolveProjectIDAndNameWithClientHeaders(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	startPath string,
	headers map[string]string,
) (int64, string, error) {
	return ResolveProjectIDAndNameWithDaemonHeaders(
		DaemonAPI{Ctx: ctx, Client: client, BaseURL: baseURL}, startPath, headers)
}

// ResolveProjectIDAndNameWithDaemonHeaders is
// ResolveProjectIDAndNameWithClient with extra request headers.
func ResolveProjectIDAndNameWithDaemonHeaders(
	a DaemonAPI,
	startPath string,
	headers map[string]string,
) (int64, string, error) {
	body, repair, err := BuildResolveRequest(a.Ctx, startPath)
	if err != nil {
		return 0, "", err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return 0, "", err
	}
	var payload generated.ResolveProjectBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return 0, "", err
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return 0, "", err
	}
	response, callErr := apiClient.ResolveProjectWithResponse(a.Ctx, &generated.ResolveProjectRequestOptions{Body: &payload},
		func(_ context.Context, request *http.Request) error {
			for key, value := range headers {
				request.Header.Set(key, value)
			}
			return nil
		})
	if response == nil {
		return 0, "", ExternalCLITransportError(response, callErr)
	}
	if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return 0, "", err
	}
	bs := response.Body
	var b struct {
		Project struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"project"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return 0, "", err
	}
	if repair != nil {
		if err := repair(b.Project.Name); err != nil {
			return 0, "", err
		}
	}
	return b.Project.ID, b.Project.Name, nil
}

// BuildResolveRequest selects the wire shape for a resolve and returns
// an optional callback for client-side .kata.toml repair on rename.
func BuildResolveRequest(ctx context.Context, startPath string) (map[string]any, func(string) error, error) {
	body := map[string]any{}

	if project := strings.TrimSpace(Flags.Project); project != "" {
		body["name"] = project
		return body, nil, nil
	}

	disc, err := config.DiscoverPaths(startPath)
	if err != nil {
		// Local clients retain daemon-side validation for a missing
		// --workspace; remote clients report it here because the daemon
		// cannot see client paths. Other stat failures (permission,
		// etc.) propagate.
		if errors.Is(err, os.ErrNotExist) {
			if resolvesPathFree(ctx) {
				return nil, nil, &Error{
					Message:  fmt.Sprintf("workspace path %q does not exist", startPath),
					Kind:     KindValidation,
					ExitCode: ExitValidation,
				}
			}
			return map[string]any{"start_path": startPath}, nil, nil
		}
		return nil, nil, &Error{
			Message:  err.Error(),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}

	var tomlCfg *config.ProjectConfig
	if disc.WorkspaceRoot != "" {
		cfg, err := config.ReadProjectConfig(disc.WorkspaceRoot)
		switch {
		case err == nil:
			tomlCfg = cfg
		case errors.Is(err, config.ErrProjectConfigMissing):
			// no .kata.toml here
		default:
			return nil, nil, &Error{
				Message:  "read .kata.toml: " + err.Error(),
				Kind:     KindValidation,
				ExitCode: ExitValidation,
			}
		}
	}

	// Alias derivation is best-effort: a broken git config shouldn't
	// block resolve when .kata.toml supplies a name. Without a name to
	// fall back to, the derivation error must surface so the user can
	// fix it instead of seeing an opaque daemon stat error.
	var alias *config.AliasInfo
	if disc.GitRoot != "" || disc.WorkspaceRoot != "" {
		info, derr := config.ComputeAliasIdentity(ctx, disc)
		switch {
		case derr == nil:
			alias = &info
		case tomlCfg == nil:
			return nil, nil, &Error{
				Message:  derr.Error(),
				Kind:     KindValidation,
				ExitCode: ExitValidation,
			}
		}
	}

	if tomlCfg != nil && tomlCfg.Project.Name != "" {
		body["name"] = tomlCfg.Project.Name
		if alias != nil {
			body["alias"] = aliasInputBody(*alias)
		}
		workspaceRoot := disc.WorkspaceRoot
		current := tomlCfg.Project.Name
		repair := func(canonical string) error {
			if canonical == "" || canonical == current {
				return nil
			}
			if err := config.RepairProjectConfig(workspaceRoot, canonical); err != nil {
				return fmt.Errorf("rewrite .kata.toml: %w", err)
			}
			return nil
		}
		return body, repair, nil
	}

	if alias != nil {
		body["alias"] = aliasInputBody(*alias)
		return body, nil, nil
	}

	return buildPathResolveRequest(ctx, startPath)
}

// resolvesPathFree reports whether the target daemon cannot see this
// client's filesystem: a configured remote daemon or a federation hub.
func resolvesPathFree(ctx context.Context) bool {
	if pathFree, _ := ctx.Value(PathFreeProjectContextKey{}).(bool); pathFree {
		return true
	}
	resolved, ok := ctx.Value(ResolvedDaemonContextKey{}).(client.ResolvedDaemon)
	return ok && resolved.ConfiguredRemote()
}

func buildPathResolveRequest(ctx context.Context, startPath string) (map[string]any, func(string) error, error) {
	if resolvesPathFree(ctx) {
		return nil, nil, &Error{
			Message:  "no .kata.toml ancestor and no git ancestor",
			Hint:     `run "kata init --project <name>" in the workspace root, or pass --project <name>`,
			Kind:     KindNotFound,
			Code:     "project_not_initialized",
			ExitCode: ExitNotFound,
		}
	}
	return map[string]any{"start_path": startPath}, nil, nil
}

// aliasInputBody marshals an AliasInfo into the wire shape the daemon
// expects (mirrors api.AliasInput).
func aliasInputBody(info config.AliasInfo) map[string]any {
	return map[string]any{
		"identity": info.Identity,
		"kind":     info.Kind,
	}
}

const closeReminderText = "closing asserts this issue is complete; verify the message and evidence are specific to this issue."

func shouldPrintCloseReminder(verb string, changed bool) bool {
	return verb == "close" && changed
}

// PrintMutationWithApplied formats a mutation response with an optional
// synthetic changes block for the create path. applied is a fallback `changes`
// block used when the wire response carries none (create path); nil elsewhere.
// subjectProject is the resolved requested project. The issue and foreign peers
// render qualified when their current project differs from that context.
func PrintMutationWithApplied(cmd *cobra.Command, bs []byte, applied *MutationChanges, subjectProject string) error {
	mode := CurrentOutputMode()
	var b struct {
		AgentIssueMutation
		Events     []db.Event        `json:"events"`
		Changes    *MutationChanges  `json:"changes,omitempty"`
		Lookalikes []LookalikeForCLI `json:"lookalikes,omitempty"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	verb := CommandLeaf(cmd)
	if mode == OutputJSON {
		var buf bytes.Buffer
		if err := EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	displayRef, err := MutationIssueRefForOutput(cmd, bs, subjectProject)
	if err != nil {
		return err
	}
	b.Issue.ShortID = displayRef
	var names []string
	showOwner := verb == "reopen"
	if verb == "edit" && b.Changed {
		names, showOwner = editChangeNames(b.Events)
	}
	showOwner = showOwner && b.Issue.Owner != nil
	if mode == OutputAgent {
		includeChangedTrue := verb == "edit"
		return PrintAgentMutationDecoded(cmd.OutOrStdout(), verb, b.AgentIssueMutation, includeChangedTrue, func(w io.Writer, m AgentIssueMutation) error {
			if m.Issue.ClosedReason != nil {
				if err := WriteAgentField(w, "Reason", AgentValue(*m.Issue.ClosedReason)); err != nil {
					return err
				}
			}
			if verb == "close" {
				for _, evidence := range AgentEvidenceSummaries(m) {
					if err := WriteAgentField(w, "Evidence", AgentValue(evidence)); err != nil {
						return err
					}
				}
				if shouldPrintCloseReminder(verb, m.Changed) {
					if err := WriteAgentField(w, "Reminder", AgentValue(closeReminderText)); err != nil {
						return err
					}
				}
			}
			if len(names) > 0 {
				if err := WriteAgentField(w, "Changes", strings.Join(names, ", ")); err != nil {
					return err
				}
			}
			if showOwner {
				if err := WriteAgentField(w, "Owner", AgentValue(*b.Issue.Owner)); err != nil {
					return err
				}
				expiresOn := "never"
				if b.Issue.AssignmentExpiresOn != nil {
					expiresOn = *b.Issue.AssignmentExpiresOn
				}
				if err := WriteAgentField(w, "Assignment-Expires-On", AgentValue(expiresOn)); err != nil {
					return err
				}
			}
			for _, lookalike := range b.Lookalikes {
				if err := WriteAgentField(w, "Lookalike", lookalike.String()); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if Flags.Quiet {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), b.Issue.ShortID)
		return err
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s [%s]",
		b.Issue.ShortID, textsafe.Line(b.Issue.Title), b.Issue.Status); err != nil {
		return err
	}
	if showOwner {
		expiry := " (no expiry)"
		if b.Issue.AssignmentExpiresOn != nil {
			expiry = AssignmentExpirySuffix(b.Issue.AssignmentExpiresOn)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), " assigned to %s%s", textsafe.Line(*b.Issue.Owner), expiry); err != nil {
			return err
		}
	}
	changes := b.Changes
	changed := b.Changed
	if changes == nil && applied != nil && b.Changed {
		// Create-path fallback: the wire response lacks a changes block,
		// but the caller passed the resolved initial-link state. Only
		// fall back when the daemon also flagged the response as
		// changed=true — an idempotent-reuse response (changed=false,
		// returned when an Idempotency-Key matched a prior create)
		// must not synthesize a "links: ..." summary because nothing
		// was applied THIS call. The original create's links surfaced
		// in its OWN response.
		changes = applied
	}
	if summary := summarizeChanges(changes, changed, subjectProject); summary != "" {
		if _, err := fmt.Fprint(cmd.OutOrStdout(), " "+summary); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
		return err
	}
	if len(b.Lookalikes) > 0 {
		refs := make([]string, len(b.Lookalikes))
		for i, lookalike := range b.Lookalikes {
			refs[i] = lookalike.String()
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "look-alikes: %s\n", strings.Join(refs, ", ")); err != nil {
			return err
		}
	}
	if shouldPrintCloseReminder(verb, changed) {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Reminder: %s\n", closeReminderText)
		return err
	}
	return nil
}

// MutationChanges mirrors the wire `changes` block produced by `kata edit`
// for link mutations. Each entry is a LinkPeerForCLI (uid, short_id, project,
// qualified_id) so the human renderer can show the bare or qualified form
// depending on whether the peer belongs to the same project as the subject.
type MutationChanges struct {
	ParentSet        *LinkPeerForCLI  `json:"parent_set,omitempty"`
	ParentRemoved    *LinkPeerForCLI  `json:"parent_removed,omitempty"`
	BlocksAdded      []LinkPeerForCLI `json:"blocks_added,omitempty"`
	BlocksRemoved    []LinkPeerForCLI `json:"blocks_removed,omitempty"`
	BlockedByAdded   []LinkPeerForCLI `json:"blocked_by_added,omitempty"`
	BlockedByRemoved []LinkPeerForCLI `json:"blocked_by_removed,omitempty"`
	RelatedAdded     []LinkPeerForCLI `json:"related_added,omitempty"`
	RelatedRemoved   []LinkPeerForCLI `json:"related_removed,omitempty"`
}

// summarizeChanges renders a human-mode tail for the printMutation one-liner.
// subjectProject is the canonical name of the issue being mutated; foreign peers
// (project != subjectProject) are rendered qualified ("project#short_id") while
// same-project peers stay bare. Returns "" when this response has no link
// information to surface (e.g. plain title-edit, plain create, comment, close).
func summarizeChanges(c *MutationChanges, changed bool, subjectProject string) string {
	if c == nil {
		return ""
	}
	ref := func(p LinkPeerForCLI) string { return PeerRefForDisplay(p, subjectProject) }
	parts := make([]string, 0, 8)
	if c.ParentSet != nil && c.ParentRemoved != nil {
		parts = append(parts, fmt.Sprintf("parent %s→%s", ref(*c.ParentRemoved), ref(*c.ParentSet)))
	} else if c.ParentSet != nil {
		parts = append(parts, fmt.Sprintf("+parent %s", ref(*c.ParentSet)))
	} else if c.ParentRemoved != nil {
		parts = append(parts, fmt.Sprintf("-parent %s", ref(*c.ParentRemoved)))
	}
	for _, p := range c.BlocksAdded {
		parts = append(parts, fmt.Sprintf("+blocks %s", ref(p)))
	}
	for _, p := range c.BlocksRemoved {
		parts = append(parts, fmt.Sprintf("-blocks %s", ref(p)))
	}
	for _, p := range c.BlockedByAdded {
		parts = append(parts, fmt.Sprintf("+blocked_by %s", ref(p)))
	}
	for _, p := range c.BlockedByRemoved {
		parts = append(parts, fmt.Sprintf("-blocked_by %s", ref(p)))
	}
	for _, p := range c.RelatedAdded {
		parts = append(parts, fmt.Sprintf("+related %s", ref(p)))
	}
	for _, p := range c.RelatedRemoved {
		parts = append(parts, fmt.Sprintf("-related %s", ref(p)))
	}
	if len(parts) == 0 {
		// `changes` was present but every entry was an idempotent no-op.
		// Make the no-op explicit so callers don't confuse it with a
		// successful mutation.
		if !changed {
			return "(no changes applied)"
		}
		return ""
	}
	return "links: " + strings.Join(parts, ", ")
}

// Edit events arrive in field, priority, then link order. The singular
// event in the response only describes the last of these.
func editChangeNames(events []db.Event) ([]string, bool) {
	var names []string
	var ownerChanged bool
	for _, event := range events {
		switch event.Type {
		case "issue.updated":
			var fields map[string]jsontext.Value
			if json.Unmarshal([]byte(event.Payload), &fields) != nil {
				continue
			}
			for _, name := range []string{"title", "body", "owner"} {
				if _, ok := fields[name]; !ok {
					continue
				}
				if name == "owner" {
					ownerChanged = true
					// An equal owner is emitted only when the edit cleared a timed claim.
					if bytes.Equal(fields["owner"], fields["old_owner"]) {
						name = "expiry"
					}
				}
				names = append(names, name)
			}
		case "issue.priority_set", "issue.priority_cleared":
			names = append(names, "priority")
		case "issue.links_changed":
			names = append(names, "links")
		}
	}
	return names, ownerChanged
}

// AgentEvidenceSummaries describes the evidence of a close, one line for each
// item.
func AgentEvidenceSummaries(m AgentIssueMutation) []string {
	if m.Event == nil || m.Event.Payload == "" {
		return nil
	}
	var payload struct {
		Evidence []db.Evidence `json:"evidence,omitempty"`
	}
	if err := json.Unmarshal([]byte(m.Event.Payload), &payload); err != nil {
		return nil
	}
	out := make([]string, 0, len(payload.Evidence))
	for _, ev := range payload.Evidence {
		switch ev.Type {
		case "confirmed", "refuted":
			if ev.Comment != "" {
				out = append(out, ev.Type+":"+ev.Comment)
			}
		case "file":
			if ev.File != nil && ev.File.Source != "" && ev.File.Path != "" {
				out = append(out, "file:"+ev.File.Source+":"+ev.File.Path)
			}
		case "attachment":
			out = append(out, "attachment:"+ev.AttachmentID)
		case "commit":
			out = append(out, "commit:"+ev.SHA)
		case "pr":
			out = append(out, "pr:"+ev.URL)
		case "test":
			out = append(out, "test:"+ev.Command)
		case "reviewed-paths":
			out = append(out, "reviewed-paths:"+strings.Join(ev.Paths, ","))
		case "external":
			out = append(out, "external:"+ev.Account)
		case "no-change-audit":
			out = append(out, "no-change-audit:"+ev.Rationale)
		case "duplicate-of":
			out = append(out, "duplicate-of:"+ev.IssueRef)
		case "superseded-by":
			out = append(out, "superseded-by:"+ev.IssueRef)
		}
	}
	return out
}

// AssignmentExpirySuffix returns the end of an assignment for a line of human
// output, or an empty string when the assignment has no end.
func AssignmentExpirySuffix(expiresOn *string) string {
	if expiresOn == nil {
		return ""
	}
	return " until " + *expiresOn
}
