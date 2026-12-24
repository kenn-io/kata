package projectcmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/tokenfile"
	"go.kenn.io/kata/internal/tokenissuance"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type tokenScopeCLIOut struct {
	Kind         string `json:"kind"`
	ProjectUID   string `json:"project_uid"`
	RootIssueUID string `json:"root_issue_uid"`
}

// TokenCLIOut is a token as kata tokens prints it in JSON.
type TokenCLIOut struct {
	ID         int64             `json:"id"`
	Actor      string            `json:"actor"`
	Name       *string           `json:"name"`
	Scope      *tokenScopeCLIOut `json:"scope,omitempty"`
	ExpiresAt  *time.Time        `json:"expires_at,omitempty"`
	CreatedAt  time.Time         `json:"created_at"`
	LastUsedAt *time.Time        `json:"last_used_at"`
	RevokedAt  *time.Time        `json:"revoked_at"`
	Access     string            `json:"access,omitempty"`
}

type createTokenCLIResponse struct {
	Token     TokenCLIOut `json:"token"`
	Plaintext string      `json:"plaintext"`
}

type listTokensCLIResponse struct {
	Tokens []TokenCLIOut `json:"tokens"`
}

type revokeTokenCLIResponse struct {
	Token TokenCLIOut `json:"token"`
}

// NewTokensCmd builds the `kata tokens` command.
func NewTokensCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tokens",
		Short: "manage daemon identity tokens",
	}
	cmd.AddCommand(tokensCreateCmd(), tokensListCmd(), tokensRevokeCmd())
	return cmd
}

func tokensCreateCmd() *cobra.Command {
	var actor, name, issue, expiresIn, tokenFile string
	var readOnly bool
	var teamNames []string
	cmd := &cobra.Command{
		Use:   "create --actor <actor> [--name <name>] [--read-only] [--expires-in <duration>] [--issue <ref> --token-file <path>]",
		Short: "create an identity token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			actor = strings.TrimSpace(actor)
			if actor == "" {
				return &cli.Error{Message: "actor is required", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			scoped := strings.TrimSpace(issue) != "" || strings.TrimSpace(tokenFile) != ""
			if scoped {
				return createScopedToken(cmd, actor, name, issue, expiresIn, tokenFile, readOnly, teamNames)
			}

			var lifetimeSeconds *int64
			if expiresIn = strings.TrimSpace(expiresIn); expiresIn != "" {
				duration, err := time.ParseDuration(expiresIn)
				if err != nil || duration <= 0 || duration < time.Second || duration%time.Second != 0 {
					return &cli.Error{Message: "--expires-in must be a positive whole-second duration", Kind: cli.KindValidation, Code: "invalid_token_expiration", ExitCode: cli.ExitValidation}
				}
				seconds := int64(duration / time.Second)
				lifetimeSeconds = &seconds
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if err := requireReadOnlyTokenSupport(a, readOnly); err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			payload := &generated.CreateTokenBody{Actor: actor, ExpiresInSeconds: lifetimeSeconds, Access: readOnlyTokenAccess(readOnly)}
			payload.TeamUids, err = cli.ResolveInitialTeamUIDs(a.Ctx, apiClient, teamNames)
			if err != nil {
				return err
			}
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				payload.Name = &trimmed
			}
			response, callErr := apiClient.CreateTokenWithResponse(a.Ctx, &generated.CreateTokenRequestOptions{Body: payload})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var out createTokenCLIResponse
			if err := json.Unmarshal(bs, &out); err != nil {
				return err
			}
			return printTokenCreated(cmd, out)
		},
	}
	cmd.Flags().StringVar(&actor, "actor", "", "actor this token identifies")
	cmd.Flags().StringVar(&name, "name", "", "human label for the token")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "create a token that cannot change issues, projects, tokens or settings")
	cmd.Flags().StringVar(&issue, "issue", "", "limit the token to this issue subtree")
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "token lifetime; required with --issue")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "new owner-only file for scoped token plaintext")
	cmd.Flags().StringArrayVar(&teamNames, "team", nil, "enroll the canonical actor in this team atomically (repeatable name or UID)")
	return cmd
}

// readOnlyTokenAccess returns the read access level for --read-only and nil
// otherwise, so a default request is unchanged.
func readOnlyTokenAccess(readOnly bool) *generated.CreateTokenRequestBodyAccess {
	if !readOnly {
		return nil
	}
	return new(generated.CreateTokenRequestBodyAccessRead)
}

// requireReadOnlyTokenSupport asks the daemon to upgrade before --read-only
// sends an access level an older daemon would reject as an unknown field.
func requireReadOnlyTokenSupport(a cli.DaemonAPI, readOnly bool) error {
	if !readOnly {
		return nil
	}
	return cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionReadOnlyTokens, "read-only tokens")
}

func createScopedToken(cmd *cobra.Command, actor, name, issue, expiresIn, tokenPath string, readOnly bool, teamNames []string) (retErr error) {
	issue = strings.TrimSpace(issue)
	expiresIn = strings.TrimSpace(expiresIn)
	tokenPath = strings.TrimSpace(tokenPath)
	if issue == "" || expiresIn == "" || tokenPath == "" {
		return &cli.Error{
			Message:  "scoped token creation requires --issue, --expires-in, and --token-file together",
			Kind:     cli.KindUsage,
			Code:     "scoped_token_arguments_required",
			ExitCode: cli.ExitUsage,
		}
	}
	duration, err := time.ParseDuration(expiresIn)
	if err != nil || duration <= 0 || duration < time.Second || duration%time.Second != 0 {
		return &cli.Error{
			Message:  "--expires-in must be a positive whole-second duration",
			Kind:     cli.KindValidation,
			Code:     "invalid_token_expiration",
			ExitCode: cli.ExitValidation,
		}
	}
	a, err := cli.DialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	if err := requireReadOnlyTokenSupport(a, readOnly); err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}
	instance, callErr := apiClient.InstanceWithResponse(a.Ctx)
	if instance == nil {
		return cli.ExternalCLITransportError(instance, callErr)
	}
	if err := cli.ExternalCLIResponseError(instance.StatusCode, instance.Body, callErr); err != nil {
		return err
	}
	if instance.JSON200 == nil || !instance.JSON200.IssueSubtreeTokens {
		return &cli.Error{
			Message:  "the selected daemon does not support issue-scoped tokens",
			Kind:     cli.KindConflict,
			Code:     "issue_subtree_tokens_unsupported",
			ExitCode: cli.ExitConflict,
		}
	}
	scope, qualifiedIssue, err := resolveScopedTokenIssue(cmd, a, issue)
	if err != nil {
		return err
	}
	reservation, err := tokenfile.Reserve(tokenPath)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, reservation.Abort()) }()

	payload := &generated.CreateTokenBody{
		Actor:            actor,
		Scope:            &generated.TokenScopeIn{Kind: generated.IssueSubtree, ProjectUID: scope.ProjectUID, RootIssueUID: scope.RootIssueUID},
		ExpiresInSeconds: new(int64(duration / time.Second)),
		Access:           readOnlyTokenAccess(readOnly),
	}
	payload.TeamUids, err = cli.ResolveInitialTeamUIDs(a.Ctx, apiClient, teamNames)
	if err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		payload.Name = &trimmed
	}
	wire, callErr := apiClient.CreateTokenWithResponse(a.Ctx, &generated.CreateTokenRequestOptions{Body: payload})
	if wire == nil {
		return fmt.Errorf("scoped token creation response was lost; outcome is ambiguous: %w", cli.ExternalCLITransportError(wire, callErr))
	}
	if wire.StatusCode >= http.StatusBadRequest {
		return cli.ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr)
	}
	if callErr != nil {
		return fmt.Errorf("scoped token creation response could not be decoded; outcome is ambiguous: %w", callErr)
	}
	var response createTokenCLIResponse
	if err := json.Unmarshal(wire.Body, &response); err != nil {
		return fmt.Errorf("scoped token creation response could not be decoded; outcome is ambiguous: %w", err)
	}
	responseScope := (*tokenissuance.Scope)(nil)
	if response.Token.Scope != nil {
		responseScope = &tokenissuance.Scope{
			Kind: response.Token.Scope.Kind, ProjectUID: response.Token.Scope.ProjectUID,
			RootIssueUID: response.Token.Scope.RootIssueUID,
		}
	}
	if err := tokenissuance.Validate(tokenissuance.Response{
		ID: response.Token.ID, Actor: response.Token.Actor, Scope: responseScope,
		CreatedAt: response.Token.CreatedAt, ExpiresAt: response.Token.ExpiresAt,
		Plaintext: response.Plaintext,
	}, actor, tokenissuance.Scope{
		Kind: scope.Kind, ProjectUID: scope.ProjectUID, RootIssueUID: scope.RootIssueUID,
	}, duration); err != nil {
		return cleanupScopedTokenCreation(a, response.Token.ID, err)
	}
	if err := reservation.Commit(response.Plaintext); err != nil {
		return cleanupScopedTokenCreation(a, response.Token.ID, err)
	}
	return printScopedTokenCreated(cmd, response.Token, qualifiedIssue, reservation.Path())
}

func resolveScopedTokenIssue(cmd *cobra.Command, a cli.DaemonAPI, raw string) (tokenScopeCLIOut, string, error) {
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return tokenScopeCLIOut{}, "", err
	}
	lookup := func() (int64, cli.ResolvedIssueRef, error) {
		return lookupScopedTokenIssue(a, start, raw)
	}
	projectID, parsed, err := lookup()
	if cli.UnlinkedRef(err, raw) {
		if err = cli.CheckUnlinkedFolder(cmd, a, start, err); err == nil {
			projectID, parsed, err = lookup()
		}
	}
	if err != nil {
		return tokenScopeCLIOut{}, "", err
	}
	projectName := parsed.ProjectName
	var shown struct {
		Issue struct {
			UID        string `json:"uid"`
			ProjectUID string `json:"project_uid"`
			ProjectID  int64  `json:"project_id"`
			ShortID    string `json:"short_id"`
		} `json:"issue"`
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return tokenScopeCLIOut{}, "", err
	}
	wire, callErr := apiClient.ShowIssueWithResponse(a.Ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: projectID, Ref: parsed.RefForAPI},
	})
	if wire == nil {
		return tokenScopeCLIOut{}, "", cli.ExternalCLITransportError(wire, callErr)
	}
	if err := cli.ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
		return tokenScopeCLIOut{}, "", err
	}
	if err := json.Unmarshal(wire.Body, &shown); err != nil {
		return tokenScopeCLIOut{}, "", err
	}
	if shown.Issue.UID == "" || shown.Issue.ProjectUID == "" || shown.Issue.ShortID == "" {
		return tokenScopeCLIOut{}, "", errors.New("daemon returned incomplete issue identity for scoped token creation")
	}
	displayRef := projectName + "#" + shown.Issue.ShortID
	if shown.Issue.ProjectID != 0 && shown.Issue.ProjectID != projectID {
		displayRef, err = cli.IssueRefForOutput(a, projectID, projectName,
			cli.IssueIdentityForOutput{ProjectID: shown.Issue.ProjectID, UID: shown.Issue.UID, ShortID: shown.Issue.ShortID})
		if err != nil {
			return tokenScopeCLIOut{}, "", err
		}
	}
	return tokenScopeCLIOut{
		Kind: "issue_subtree", ProjectUID: shown.Issue.ProjectUID, RootIssueUID: shown.Issue.UID,
	}, displayRef, nil
}

func lookupScopedTokenIssue(a cli.DaemonAPI, start, raw string) (int64, cli.ResolvedIssueRef, error) {
	fallback := strings.TrimSpace(cli.Flags.Project)
	if fallback == "" {
		fallback = cli.WorkspaceProjectName(start)
	}
	parsed, err := cli.ResolveRef(raw, fallback)
	if err != nil {
		return 0, cli.ResolvedIssueRef{}, cli.RefError(err)
	}
	if explicit := strings.TrimSpace(cli.Flags.Project); explicit != "" && parsed.ProjectName != explicit {
		return 0, cli.ResolvedIssueRef{}, &cli.Error{
			Message:  fmt.Sprintf("--project %q conflicts with issue project %q", explicit, parsed.ProjectName),
			Kind:     cli.KindValidation,
			Code:     "conflicting_project_selector",
			ExitCode: cli.ExitValidation,
		}
	}
	projectID, projectName, err := cli.ResolveProjectIDAndNameForRef(a, start, parsed.ProjectName, false)
	if err != nil {
		return 0, cli.ResolvedIssueRef{}, err
	}
	return projectID, cli.ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: projectName}, nil
}

func cleanupScopedTokenCreation(a cli.DaemonAPI, tokenID int64, cause error) error {
	if tokenID <= 0 {
		return fmt.Errorf("scoped token delivery failed; creation outcome is ambiguous: %w", cause)
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(a.Ctx), 10*time.Second)
	defer cancel()
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return errors.Join(cause, err)
	}
	wire, callErr := apiClient.RevokeTokenWithResponse(cleanupCtx, &generated.RevokeTokenRequestOptions{
		PathParams: &generated.RevokeTokenPath{ID: tokenID},
	})
	if wire == nil {
		err = cli.ExternalCLITransportError(wire, callErr)
	} else {
		err = cli.ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr)
	}
	if err != nil {
		return fmt.Errorf("scoped token delivery failed and token %d could not be revoked: %v: %w", tokenID, err, cause)
	}
	return fmt.Errorf("scoped token delivery failed; token %d was revoked: %w", tokenID, cause)
}

func printScopedTokenCreated(cmd *cobra.Command, token TokenCLIOut, issue, path string) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), struct {
			Token     TokenCLIOut `json:"token"`
			Issue     string      `json:"issue"`
			TokenFile string      `json:"token_file"`
		}{Token: token, Issue: issue, TokenFile: path})
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		fields := []cli.AgentField{
			cli.AgentRowField("id", strconv.FormatInt(token.ID, 10)),
			cli.AgentRowField("actor", token.Actor),
		}
		if token.Access != "" {
			fields = append(fields, cli.AgentRowField("access", token.Access))
		}
		fields = append(fields,
			cli.AgentRowField("issue", issue),
			cli.AgentRowField("expires_at", token.ExpiresAt.UTC().Format(time.RFC3339)),
			cli.AgentRowField("token_file", path),
		)
		return cli.WriteAgentKVRow(cmd.OutOrStdout(), fields...)
	}
	line := fmt.Sprintf("created scoped token id=%d actor=%s", token.ID, textsafe.Line(token.Actor))
	if token.Access != "" {
		line += " access=" + textsafe.Line(token.Access)
	}
	line += fmt.Sprintf(" issue=%s expires_at=%s token_file=%s",
		textsafe.Line(issue), token.ExpiresAt.UTC().Format(time.RFC3339), textsafe.Line(path))
	_, err := fmt.Fprintln(cmd.OutOrStdout(), line)
	return err
}

func tokensListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list identity tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.ListTokensWithResponse(a.Ctx)
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var out listTokensCLIResponse
			if err := json.Unmarshal(bs, &out); err != nil {
				return err
			}
			return printTokensList(cmd, out)
		},
	}
}

func tokensRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <id>",
		Short: "revoke an identity token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseTokenID(args[0])
			if err != nil {
				return err
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.RevokeTokenWithResponse(a.Ctx, &generated.RevokeTokenRequestOptions{
				PathParams: &generated.RevokeTokenPath{ID: id},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := cli.EmitPassthrough(cmd, response.Body)
			if err != nil || emitted {
				return err
			}
			var out revokeTokenCLIResponse
			if err := json.Unmarshal(bs, &out); err != nil {
				return err
			}
			return printTokenRevoked(cmd, out)
		},
	}
}

func parseTokenID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, &cli.Error{Message: "token id must be a positive integer", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
	}
	return id, nil
}

func printTokenCreated(cmd *cobra.Command, out createTokenCLIResponse) error {
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if !cli.Flags.Quiet {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK token_created id=%d actor=%s",
				out.Token.ID, cli.AgentValue(out.Token.Actor)); err != nil {
				return err
			}
			if out.Token.Name != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), " name=%s", cli.AgentValue(*out.Token.Name)); err != nil {
					return err
				}
			}
			if out.Token.Access != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), " access=%s", cli.AgentValue(out.Token.Access)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
				return err
			}
		}
		return cli.WriteAgentField(cmd.OutOrStdout(), "Token", cli.AgentValue(out.Plaintext))
	}
	line := fmt.Sprintf("created token id=%d actor=%s", out.Token.ID, textsafe.Line(out.Token.Actor))
	if out.Token.Name != nil {
		line += " name=" + textsafe.Line(*out.Token.Name)
	}
	if out.Token.Access != "" {
		line += " access=" + textsafe.Line(out.Token.Access)
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), line); err != nil {
		return err
	}
	if !cli.Flags.Quiet {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Copy this token now. It will not be shown again."); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Store it in the user's client config.toml or environment."); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "token=%s\n", textsafe.Line(out.Plaintext))
	return err
}

func printTokensList(cmd *cobra.Command, out listTokensCLIResponse) error {
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if !cli.Flags.Quiet {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK tokens count=%d\n", len(out.Tokens)); err != nil {
				return err
			}
		}
		for _, tok := range out.Tokens {
			fields := []cli.AgentField{
				cli.AgentRowField("id", strconv.FormatInt(tok.ID, 10)),
				cli.AgentRowField("actor", tok.Actor),
				cli.AgentOptionalRowField("name", tok.Name),
			}
			if tok.Access != "" {
				fields = append(fields, cli.AgentRowField("access", tok.Access))
			}
			fields = append(fields,
				cli.AgentRowField("revoked", strconv.FormatBool(tok.RevokedAt != nil)),
			)
			if tok.Scope != nil {
				fields = append(fields,
					cli.AgentRowField("scope", tok.Scope.Kind),
					cli.AgentRowField("project_uid", tok.Scope.ProjectUID),
					cli.AgentRowField("root_issue_uid", tok.Scope.RootIssueUID),
				)
			}
			if tok.ExpiresAt != nil {
				fields = append(fields, cli.AgentRowField("expires_at", tok.ExpiresAt.UTC().Format(time.RFC3339)))
			}
			if err := cli.WriteAgentKVRow(cmd.OutOrStdout(), fields...); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), "id  actor  name  access  scope  project_uid  root_issue_uid  expires_at  revoked"); err != nil {
		return err
	}
	for _, tok := range out.Tokens {
		name := ""
		if tok.Name != nil {
			name = *tok.Name
		}
		revoked := ""
		if tok.RevokedAt != nil {
			revoked = tok.RevokedAt.Format(time.RFC3339)
		}
		scopeKind, projectUID, rootIssueUID, expiresAt := "", "", "", ""
		if tok.Scope != nil {
			scopeKind = tok.Scope.Kind
			projectUID = tok.Scope.ProjectUID
			rootIssueUID = tok.Scope.RootIssueUID
		}
		if tok.ExpiresAt != nil {
			expiresAt = tok.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d  %s  %s  %s  %s  %s  %s  %s  %s\n",
			tok.ID, textsafe.Line(tok.Actor), textsafe.Line(name), textsafe.Line(tok.Access), textsafe.Line(scopeKind),
			textsafe.Line(projectUID), textsafe.Line(rootIssueUID), textsafe.Line(expiresAt),
			textsafe.Line(revoked)); err != nil {
			return err
		}
	}
	return nil
}

func printTokenRevoked(cmd *cobra.Command, out revokeTokenCLIResponse) error {
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if !cli.Flags.Quiet {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK token_revoked id=%d actor=%s\n",
				out.Token.ID, cli.AgentValue(out.Token.Actor)); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "revoked token id=%d actor=%s\n",
		out.Token.ID, textsafe.Line(out.Token.Actor))
	return err
}
