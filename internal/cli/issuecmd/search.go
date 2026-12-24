package issuecmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/searchhint"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewSearchCmd returns the cobra.Command for `kata search`. It calls the
// daemon's GET /search endpoint and prints either the JSON envelope (under
// --json) or one line per hit with short_id, score, status, title, and match fields.
func NewSearchCmd() *cobra.Command {
	var issueStatus, cursor string
	var limit int
	var includeDeleted, all bool
	var lexical, hybrid, semantic bool
	var labels, noLabels []string
	cmd := &cobra.Command{
		Use:   "search <query>...",
		Short: "search issue titles, bodies, comments, and close messages",
		Long: `Find every query word across an issue's title, body, comments, and close
messages. Run this before kata create and reuse an open match. Start with
one or two distinctive words.
Searches the bound project (or --project), open and closed unless --status or
[search].default_status in <KATA_HOME>/config.toml narrows it.
Use --all --lexical to search all visible active projects on this daemon,
oldest first, with project#ref results.
Mode is auto by default: hybrid when embeddings are configured, else
lexical. --agent prints "OK search count=N" then one "- issue=<ref> ..." row
per match.`,
		Example: `  kata search "login race" --agent
  kata search "Retry-After" --lexical --all --agent
  kata search login safari --status open --label bug --agent
  kata search --project example-project "token refresh" --limit 5 --json`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Join unquoted args with spaces so `kata search login Safari`
			// behaves the same as `kata search "login Safari"` — the BM25
			// implicit-AND splits on whitespace anyway, and quoting every
			// multi-term query is needless friction.
			query := strings.Join(args, " ")
			if strings.TrimSpace(query) == "" {
				return &cli.Error{Message: "query must be non-empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			// defaulted is the status [search].default_status applied, when
			// --status was omitted.
			defaulted := ""
			if cmd.Flags().Changed("status") {
				if issueStatus != "open" && issueStatus != "closed" && issueStatus != "all" {
					return &cli.Error{Message: "--status must be open, closed or all", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			} else {
				configured, err := config.ReadSearchDefaultStatus()
				if err != nil {
					if _, ok := errors.AsType[*os.PathError](err); ok {
						return err
					}
					return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
				if configured != "" {
					defaulted = configured
					// Marking the flag changed lets continuation commands keep the
					// effective status.
					if err := cmd.Flags().Set("status", configured); err != nil {
						return err
					}
				}
			}
			statusFilter := issueStatus
			if statusFilter == "all" {
				statusFilter = ""
			}
			modeFlags := 0
			for _, b := range []bool{lexical, hybrid, semantic} {
				if b {
					modeFlags++
				}
			}
			if modeFlags > 1 {
				return &cli.Error{Message: "--lexical, --hybrid, and --semantic are mutually exclusive", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if all && (strings.TrimSpace(cli.Flags.Project) != "" || strings.TrimSpace(cli.Flags.Workspace) != "") {
				return &cli.Error{Message: "--all is mutually exclusive with --project and --workspace", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if all && !lexical {
				return &cli.Error{Message: "--all requires --lexical", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			mode := ""
			switch {
			case lexical:
				mode = "lexical"
			case hybrid:
				mode = "hybrid"
			case semantic:
				mode = "semantic"
			}
			if cursor != "" && !lexical {
				return &cli.Error{Message: "--cursor requires --lexical", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			// Mirror list / ready / events validation (hammer-test
			// finding #5): --limit 0/-1 used to be silently treated
			// as "no limit" because the request only set the param
			// when limit > 0. Reject with KindValidation so the user
			// sees what actually happened.
			if limit <= 0 {
				return &cli.Error{Message: "--limit must be a positive integer", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if err := normalizeLabelFilters(labels, noLabels); err != nil {
				return err
			}
			ctx := cmd.Context()
			daemon, err := cli.DialDaemon(ctx)
			if err != nil {
				return err
			}
			ctx, baseURL := daemon.Ctx, daemon.BaseURL
			var project *generated.SearchIssuesPath
			var projectName string
			if !all {
				start, err := cli.ResolveStartPath(cli.Flags.Workspace)
				if err != nil {
					return err
				}
				pid, name, err := cli.ResolveProjectIDAndName(ctx, baseURL, start)
				if err != nil {
					return err
				}
				project = &generated.SearchIssuesPath{ProjectID: pid}
				projectName = name
			}
			client := daemon.Client
			if all {
				if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionSearchAll, "all-projects search"); err != nil {
					return err
				}
			} else if lexical {
				if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionDiscoveryPagination, "lexical search pagination"); err != nil {
					return err
				}
			} else if statusFilter != "" {
				if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionSearchStatus, "status-filtered search"); err != nil {
					return err
				}
			} else if len(labels) > 0 || len(noLabels) > 0 {
				if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL,
					cli.APIVersionReadyAndSearchFilters, "filtered search"); err != nil {
					return err
				}
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			params := &generated.SearchIssuesQuery{Q: query, Limit: new(int64(limit)), Label: labels, ExcludeLabel: noLabels}
			if lexical {
				params.Sort = new(generated.SearchIssuesQuerySortOldest)
			}
			if cursor != "" {
				params.Cursor = &cursor
			}
			if statusFilter != "" {
				params.Status = new(generated.SearchIssuesQueryStatus(statusFilter))
			}
			if includeDeleted {
				params.IncludeDeleted = &includeDeleted
			}
			if mode != "" {
				params.Mode = new(generated.SearchIssuesQueryMode(mode))
			}
			page, err := fetchSearchPage(ctx, apiClient, project, params)
			if err != nil {
				return err
			}
			bs := page.body
			hints, err := defaultStatusHint(ctx, cmd, apiClient, project, *params, defaulted, page.count == 0 && cursor == "")
			if err != nil {
				return err
			}
			// A lexical hidden match proves some issue contains every word,
			// so the every-word advice would be wrong beside it. EmptyLexical
			// never fires for a semantic search, the one mode probed
			// semantically.
			if hints == nil {
				for _, hint := range searchhint.EmptyLexical(query, page.mode, page.count, cursor == "") {
					hints = append(hints, cli.Hint{Code: hint.Code, Message: hint.Message})
				}
			}
			if bs, err = cli.ReportHint(cmd, bs, hints...); err != nil {
				return err
			}
			if err := printSearchResults(cmd, bs, projectName); err != nil {
				return err
			}
			if page.embeddingsOff && !daemon.Resolved.ConfiguredRemote() && cursor == "" && page.mode == "lexical" && !cli.Flags.Quiet && cli.CurrentOutputMode() != cli.OutputAgent {
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), searchByMeaningOffHint(daemon.Resolved.LocalProfile)); err != nil {
					return err
				}
			}
			if cursor == "" && page.count == 0 {
				cli.ReportCLIEmptySearch(cmd, query)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "continue --lexical search with the same query and filters")
	cmd.Flags().StringVar(&issueStatus, "status", "", "issue status: open, closed or all (default [search].default_status, else all)")
	cmd.Flags().IntVar(&limit, "limit", 20, "max rows")
	cmd.Flags().BoolVar(&includeDeleted, "include-deleted", false, "include soft-deleted issues")
	cmd.Flags().BoolVar(&all, "all", false, "search all visible active projects on this daemon (requires --lexical)")
	cmd.Flags().BoolVar(&lexical, "lexical", false, "lexical (FTS) search in creation order; supports continuation")
	cmd.Flags().BoolVar(&hybrid, "hybrid", false, "hybrid lexical+semantic search")
	cmd.Flags().BoolVar(&semantic, "semantic", false, "semantic (vector) search only")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	return cmd
}

// Keep the original response for JSON output and the fields used by hints.
type searchPage struct {
	body          []byte
	mode          string
	count         int
	embeddingsOff bool
}

func fetchSearchPage(ctx context.Context, client *kataclient.Client, project *generated.SearchIssuesPath, params *generated.SearchIssuesQuery) (searchPage, error) {
	if project == nil {
		query := &generated.SearchAllIssuesQuery{
			Q: params.Q, Mode: generated.SearchAllIssuesQueryModeLexical, Limit: params.Limit, Cursor: params.Cursor,
			IncludeDeleted: params.IncludeDeleted, Label: params.Label, ExcludeLabel: params.ExcludeLabel,
		}
		if params.Status != nil {
			query.Status = new(generated.SearchAllIssuesQueryStatus(*params.Status))
		}
		resp, err := client.SearchAllIssuesWithResponse(ctx, &generated.SearchAllIssuesRequestOptions{Query: query})
		if resp == nil {
			return searchPage{}, cli.ExternalCLITransportError(resp, err)
		}
		if err := cli.ExternalCLIResponseError(resp.StatusCode, resp.Body, err); err != nil {
			return searchPage{}, err
		}
		if resp.JSON200 == nil {
			return searchPage{}, errors.New("all-projects search: empty response")
		}
		return searchPage{body: resp.Body, mode: resp.JSON200.Mode, count: len(resp.JSON200.Results)}, nil
	}
	resp, err := client.SearchIssuesWithResponse(ctx, &generated.SearchIssuesRequestOptions{
		PathParams: project, Query: params,
	})
	if resp == nil {
		return searchPage{}, cli.ExternalCLITransportError(resp, err)
	}
	if err := cli.ExternalCLIResponseError(resp.StatusCode, resp.Body, err); err != nil {
		return searchPage{}, err
	}
	if resp.JSON200 == nil {
		return searchPage{}, errors.New("search: empty response")
	}
	return searchPage{
		body: resp.Body, mode: resp.JSON200.Mode, count: len(resp.JSON200.Results),
		embeddingsOff: resp.Headers200 != nil && resp.Headers200.XKataEmbeddingsConfigured == "false",
	}, nil
}

// defaultStatusHint returns an excluded_<status> hint when an empty first page
// was narrowed by [search].default_status and the probe finds an issue with the
// other status. The probe is lexical because a semantic leg can return near
// neighbours that contain none of the words; a hybrid or auto retry still shows
// a closed match through its lexical leg. An explicit --semantic search probes
// semantically, since its retry shows only semantic hits. A failed probe
// returns no hint.
func defaultStatusHint(ctx context.Context, cmd *cobra.Command, apiClient *kataclient.Client, project *generated.SearchIssuesPath, params generated.SearchIssuesQuery, defaulted string, emptyFirstPage bool) ([]cli.Hint, error) {
	hidden := map[string]string{"open": "closed", "closed": "open"}[defaulted]
	if hidden == "" || !emptyFirstPage || (cli.Flags.Quiet && cli.CurrentOutputMode() != cli.OutputJSON) {
		return nil, nil
	}
	if params.Mode == nil || *params.Mode != generated.Semantic {
		params.Mode = new(generated.Lexical)
	}
	params.Status, params.Limit = new(generated.SearchIssuesQueryStatus(hidden)), new(int64(1))
	probe, err := fetchSearchPage(ctx, apiClient, project, &params)
	if err != nil || probe.count == 0 {
		return nil, nil
	}
	commands, err := cli.RetryCommand(cmd, "search", []string{"--status", "all"}, []string{"all", "limit", "include-deleted", "lexical", "hybrid", "semantic", "label", "no-label"})
	if err != nil {
		return nil, err
	}
	next := commands.POSIX
	if runtime.GOOS == "windows" {
		next = commands.PowerShell
	}
	message := fmt.Sprintf("no %s issues match; [search].default_status hides %s matches; see %s", defaulted, hidden, next)
	return []cli.Hint{{Code: "excluded_" + hidden, Message: message, Next: next}}, nil
}

// searchByMeaningOffHint names the searched profile's home, since Settings and
// the setup command both administer whichever KATA_HOME they run under.
func searchByMeaningOffHint(profile *client.LocalProfileIdentity) string {
	hint := "turn it on in Settings (kata ui) or run kata daemon local-embeddings."
	if profile != nil {
		return "Search by meaning is off. Set KATA_HOME to " + profile.Home + ", then " + hint
	}
	return "Search by meaning is off; " + hint
}

// printSearchResults renders a search response in the active output mode:
// JSON envelope, human-readable list, or "no matches" when empty. A successor
// in subjectProject, the searched project, prints bare; others are qualified.
func printSearchResults(cmd *cobra.Command, bs []byte, subjectProject string) error {
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var b struct {
		Complete       *bool  `json:"complete"`
		NextCursor     string `json:"next_cursor"`
		Query          string `json:"query"`
		Mode           string `json:"mode"`
		Degraded       bool   `json:"degraded"`
		DegradedReason string `json:"degraded_reason"`
		Results        []struct {
			QualifiedID string `json:"qualified_id"`
			Issue       struct {
				ShortID      string  `json:"short_id"`
				Title        string  `json:"title"`
				Body         string  `json:"body"`
				Status       string  `json:"status"`
				Owner        *string `json:"owner"`
				Priority     *int64  `json:"priority"`
				Revision     int64   `json:"revision"`
				ClosedReason *string `json:"closed_reason"`
			} `json:"issue"`
			Successor *cli.SuccessorForCLI `json:"successor"`
			Score     float64              `json:"score"`
			MatchedIn []string             `json:"matched_in"`
			WebURL    string               `json:"web_url"`
		} `json:"results"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	// A pre-0.3.0 daemon (reachable only in remote-client mode) omits "mode";
	// it only ever did lexical search, so render it as the lexical baseline
	// rather than emitting a bare "# mode=" / "mode=" line.
	if b.Mode == "" {
		b.Mode = "lexical"
	}
	if mode == cli.OutputAgent {
		out := cmd.OutOrStdout()
		header := fmt.Sprintf("OK search count=%d query=%s mode=%s", len(b.Results), cli.AgentValue(b.Query), b.Mode)
		if b.Complete != nil {
			header += fmt.Sprintf(" complete=%t", *b.Complete)
		}
		if b.NextCursor != "" {
			header += " next_cursor=" + cli.AgentValue(b.NextCursor)
		}
		if b.Degraded {
			header += " degraded=" + cli.AgentValue(b.DegradedReason)
		}
		if _, err := fmt.Fprintln(out, header); err != nil {
			return err
		}
		for _, r := range b.Results {
			excerpt := searchAgentExcerpt(b.Query, r.Issue.Body)
			successor := cli.SuccessorDisplay(r.Successor, subjectProject)
			fields := []cli.AgentField{
				cli.AgentRowField("issue", cmp.Or(r.QualifiedID, r.Issue.ShortID)),
				cli.AgentRowFloatField("score", r.Score),
				cli.AgentRowField("status", r.Issue.Status),
				cli.AgentOptionalRowField("reason", r.Issue.ClosedReason),
				cli.AgentOptionalRowField("successor", &successor),
				cli.AgentRowListField("matched", r.MatchedIn),
				cli.AgentRowField("title", r.Issue.Title),
				cli.AgentOptionalRowField("owner", r.Issue.Owner),
				cli.AgentRowIntField("priority", r.Issue.Priority),
				cli.AgentRowField("revision", fmt.Sprint(r.Issue.Revision)),
				cli.AgentOptionalRowField("excerpt", &excerpt),
				cli.AgentOptionalRowField("web_url", &r.WebURL),
			}
			if err := cli.WriteAgentKVRow(out, fields...); err != nil {
				return err
			}
		}
		return nil
	}
	if !cli.Flags.Quiet && b.Complete != nil && !*b.Complete {
		hint := "search results are incomplete"
		if b.NextCursor != "" {
			commands, err := cli.RetryCommand(cmd, "search", []string{"--lexical", "--cursor", b.NextCursor}, []string{"all", "status", "limit", "include-deleted", "label", "no-label"})
			if err != nil {
				return err
			}
			next := commands.POSIX
			if runtime.GOOS == "windows" {
				next = commands.PowerShell
			}
			hint += "; continue with " + next
		}
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), hint); err != nil {
			return err
		}
	}
	// Header rule keyed on whether this is the plain baseline, not the
	// effective mode alone: print a leading "# mode=<mode>" line whenever the
	// mode is hybrid/semantic OR the result is degraded. Baseline lexical
	// (mode=lexical, not degraded) stays byte-identical to today — no header,
	// %.2f scores — so degraded auto fallback is silent-but-labeled rather
	// than silent. See docs/design/semantic-search.md "API and CLI contract".
	if b.Mode != "lexical" || b.Degraded {
		header := "# mode=" + b.Mode
		if b.Degraded {
			header += " degraded: " + b.DegradedReason
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), header); err != nil {
			return err
		}
	}
	if len(b.Results) == 0 {
		if cli.Flags.Quiet {
			return nil
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "no matches")
		return err
	}
	// RRF and cosine scores cluster around 0.01-0.03, which %.2f would flatten;
	// hybrid/semantic use %.4f. Degraded-lexical results are ordinary BM25 and
	// keep %.2f.
	scoreFmt := "%.2f"
	if b.Mode == "hybrid" || b.Mode == "semantic" {
		scoreFmt = "%.4f"
	}
	statuses := make([]string, len(b.Results))
	refWidth, statusWidth := 8, 8
	for i, r := range b.Results {
		refWidth = max(refWidth, utf8.RuneCountInString(r.QualifiedID))
		statuses[i] = r.Issue.Status
		if r.Issue.Status == "closed" {
			statuses[i] = cli.ClosedStatusLabel(r.Issue.ClosedReason, cli.SuccessorDisplay(r.Successor, subjectProject))
		}
		statusWidth = max(statusWidth, utf8.RuneCountInString(statuses[i]))
	}
	for i, r := range b.Results {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%-*s  "+scoreFmt+"  %-*s  %s  (%s)\n",
			refWidth, cmp.Or(r.QualifiedID, r.Issue.ShortID), r.Score, statusWidth, statuses[i],
			textsafe.Line(r.Issue.Title),
			strings.Join(r.MatchedIn, ",")); err != nil {
			return err
		}
		if r.WebURL != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", textsafe.Line(r.WebURL)); err != nil {
				return err
			}
		}
	}
	return nil
}

const agentSearchExcerptLimit = 160

type searchExcerptToken struct {
	value      string
	runeOffset int
	runeLength int
}

func searchAgentExcerpt(query, body string) string {
	words := strings.Fields(body)
	if len(words) == 0 {
		return ""
	}
	queryTokens := tokenizeSearchExcerpt(query)
	hit := 0
	matchOffset := 0
	matchLength := 0
	found := false
	for i, word := range words {
		for _, candidate := range tokenizeSearchExcerpt(word) {
			for _, queryToken := range queryTokens {
				if candidate.value == queryToken.value {
					hit = i
					matchOffset = candidate.runeOffset
					matchLength = candidate.runeLength
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			break
		}
	}
	start := 0
	if found {
		start = max(0, hit-8)
	}
	end := min(len(words), start+24)
	excerptRunes := []rune(strings.Join(words[start:end], " "))
	focusStart := -1
	if found {
		focusStart = matchOffset
		for i := start; i < hit; i++ {
			focusStart += utf8.RuneCountInString(words[i]) + 1
		}
	}
	leftTrimmed := start > 0
	rightTrimmed := end < len(words)
	markerRunes := 0
	if leftTrimmed {
		markerRunes += 2
	}
	if rightTrimmed {
		markerRunes += 2
	}
	if len(excerptRunes)+markerRunes <= agentSearchExcerptLimit {
		return formatSearchExcerpt(excerptRunes, leftTrimmed, rightTrimmed)
	}

	// Reserve room for both ellipsis markers. Center the bounded window on
	// the matched query term so long context before it cannot hide the match.
	windowSize := agentSearchExcerptLimit - 4
	windowStart := 0
	if focusStart >= 0 {
		focusEnd := focusStart + matchLength
		windowStart = max(0, (focusStart+focusEnd-windowSize)/2)
		windowStart = min(windowStart, max(0, len(excerptRunes)-windowSize))
	}
	windowEnd := min(len(excerptRunes), windowStart+windowSize)
	return formatSearchExcerpt(
		excerptRunes[windowStart:windowEnd],
		leftTrimmed || windowStart > 0,
		rightTrimmed || windowEnd < len(excerptRunes),
	)
}

func tokenizeSearchExcerpt(value string) []searchExcerptToken {
	runes := []rune(value)
	tokens := make([]searchExcerptToken, 0, len(strings.Fields(value)))
	for i := 0; i < len(runes); {
		if !isSearchExcerptTokenRune(runes[i]) {
			i++
			continue
		}
		start := i
		for i < len(runes) && isSearchExcerptTokenRune(runes[i]) {
			i++
		}
		tokens = append(tokens, searchExcerptToken{
			value:      foldSearchExcerptToken(string(runes[start:i])),
			runeOffset: start,
			runeLength: i - start,
		})
	}
	return tokens
}

// foldSearchExcerptToken lowercases and strips combining marks so excerpt
// matching folds diacritics the way both lexical search backends do.
func foldSearchExcerptToken(value string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(value) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func isSearchExcerptTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func formatSearchExcerpt(runes []rune, leftTrimmed, rightTrimmed bool) string {
	excerpt := string(runes)
	if leftTrimmed {
		excerpt = "… " + excerpt
	}
	if rightTrimmed {
		excerpt += " …"
	}
	return excerpt
}
