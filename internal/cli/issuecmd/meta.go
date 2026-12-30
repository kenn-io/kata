package issuecmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewMetaCmd builds the `kata meta` command.
func NewMetaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "meta",
		Short: "read and write issue metadata (work.attention, someday, ...)",
		Long: `Per-issue key/value metadata. Kata stores it; these keys carry meaning:
  work.attention      ok | needs-human | stuck  (agent's live signal)
  work.attention_msg  one-line reason shown with work.attention
  work.branch         git branch doing the work
  work.pr_url         the issue's PR URL, still valid after close
  work.pr_state       open | merged | closed  (last reported PR state)
  verify.required     true (with --json-value) requires a --confirmed claim on close --done
  someday             true (with --json-value) parks the issue without a date
Kata accepts only the listed work.attention and work.pr_state values.
It never fetches PR state or closes issues based on it. By convention,
agents write only their own work.* keys on open issues. On closed issues,
ignore work.* except work.pr_url and work.pr_state. A designated tool
with forge access can still refresh work.pr_state after close.
Planning dates use kata schedule and kata deadline.`,
	}
	cmd.AddCommand(newMetaSetCmd(), newMetaUnsetCmd(), newMetaGetCmd())
	return cmd
}

func newMetaSetCmd() *cobra.Command {
	var jsonValue bool
	var ifMatch string
	var ifValue string
	var ifAbsent bool
	var sets, unsets []string
	cmd := &cobra.Command{
		Use:   "set <ref> (<key> <value> | [--meta key=value]... [--unset key]...)",
		Short: "set or clear issue metadata keys together",
		Long: `Set <key> to <value>. Values are strings unless --json-value. --if-absent,
--if-value, and --if-match make the write conditional.

To change several keys together, pass <ref> and one or more --meta key=value
or --unset key flags. Give each key only once. --json-value applies to every
--meta value. Use --if-match to require a revision for the whole patch.

See kata meta --help for the keys agents use.`,
		Example: `  kata meta set abc4 work.attention stuck --agent
  kata meta set abc4 work.attention_msg "waiting on schema review" --agent
  kata meta set abc4 someday true --json-value --agent
  kata meta set abc4 --meta work.pr_url=https://example.com/pull/2 --unset work.pr_state --agent`,
		Args: func(cmd *cobra.Command, args []string) error {
			several := len(sets)+len(unsets) > 0
			switch {
			case several && len(args) != 1:
				return &cli.Error{
					Message: "pass only the issue ref with --meta or --unset",
					Kind:    cli.KindUsage, ExitCode: cli.ExitUsage,
				}
			case !several && len(args) == 1:
				return &cli.Error{
					Message: "pass <key> <value> after the issue ref, or --meta or --unset",
					Kind:    cli.KindUsage, ExitCode: cli.ExitUsage,
				}
			case !several:
				return cobra.ExactArgs(3)(cmd, args)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return runMetaSetSeveral(cmd, args[0], sets, unsets, jsonValue, ifMatch)
			}
			value, err := parseMetaSetValue(args[1], args[2], jsonValue, "`kata meta unset`")
			if err != nil {
				return err
			}
			if err := cli.ValidateMetaIfMatchFlag(cmd, ifMatch); err != nil {
				return err
			}
			guard, err := metaSetGuardFromFlags(cmd, args[1], ifValue, ifAbsent, jsonValue)
			if err != nil {
				return err
			}
			return runMetaPatchGuarded(cmd, args[0], []metaChange{{args[1], value}}, ifMatch, "set", guard)
		},
	}
	cmd.Flags().StringArrayVar(&sets, "meta", nil, "metadata key=value to set (repeatable)")
	cmd.Flags().StringArrayVar(&unsets, "unset", nil, "metadata key to clear (repeatable)")
	cmd.Flags().BoolVar(&jsonValue, "json-value", false, "treat value, --meta values, and --if-value as raw JSON")
	cmd.Flags().StringVar(&ifMatch, "if-match", "", "expected issue revision (N or rev-N)")
	cmd.Flags().StringVar(&ifValue, "if-value", "", "apply only when the key has this value")
	cmd.Flags().BoolVar(&ifAbsent, "if-absent", false, "apply only when the key does not exist")
	return cmd
}

func newMetaUnsetCmd() *cobra.Command {
	var ifMatch string
	var ifValue string
	var jsonValue bool
	cmd := &cobra.Command{
		Use:     "unset <ref> <key>",
		Short:   "clear issue metadata",
		Long:    `Remove one metadata key. Removing someday returns an issue to the ready queue when no other hold applies.`,
		Example: `  kata meta unset abc4 someday --agent`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.ValidateMetaIfMatchFlag(cmd, ifMatch); err != nil {
				return err
			}
			guard, err := metaUnsetGuardFromFlags(cmd, args[1], ifValue, jsonValue)
			if err != nil {
				return err
			}
			return runMetaPatchGuarded(cmd, args[0], []metaChange{{args[1], jsontext.Value("null")}}, ifMatch, "unset", guard)
		},
	}
	cmd.Flags().StringVar(&ifMatch, "if-match", "", "expected issue revision (N or rev-N)")
	cmd.Flags().StringVar(&ifValue, "if-value", "", "clear only when the key has this value")
	cmd.Flags().BoolVar(&jsonValue, "json-value", false, "treat --if-value as raw JSON")
	return cmd
}

func newMetaGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "get <ref> [key]",
		Short:   "get issue metadata",
		Long:    `Read one metadata key, or omit the key to read all metadata. An unset key succeeds with an empty answer; a missing issue still fails as not found. See kata meta --help for the keys agents use.`,
		Example: `  kata meta get abc4 work.attention --agent`,
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForCommand(cmd, args[0])
			if err != nil {
				return err
			}
			client, err := cli.HTTPClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			issue, err := fetchIssueMetadata(ctx, client, baseURL, pid, ref.RefForAPI)
			if err != nil {
				return err
			}
			key := ""
			if len(args) == 2 {
				key = args[1]
			}
			issue.ShortID = textsafe.Line(strings.TrimSpace(args[0]))
			if cli.Flags.Project != "" || cli.Flags.Workspace != "" {
				if parsed, err := shortid.Parse(issue.ShortID); err == nil && parsed.Project == "" && parsed.ShortID != "" {
					issue.ShortID = cli.CurrentIssueOutputRef(ref.ProjectName, parsed.ShortID)
				}
			}
			return printMetaGet(cmd, issue, key)
		},
	}
}

type metaPatchResponse struct {
	Issue   metadataclient.MetaIssueWire `json:"issue"`
	Changed bool                         `json:"changed"`
}

// metaGetWholeJSON is the CLI-composed --json envelope for `kata meta get
// <ref>` (no key given). It mirrors the daemon's kata_api_version envelope
// convention (see helpers.go: EmitJSON) even though this payload is
// assembled client-side rather than re-emitted from a daemon response body.
type metaGetWholeJSON struct {
	Ref      string                    `json:"ref"`
	Revision int64                     `json:"revision"`
	Metadata map[string]jsontext.Value `json:"metadata"`
}

// metaGetKeyJSON is the CLI-composed --json envelope for `kata meta get
// <ref> <key>`.
type metaGetKeyJSON struct {
	Ref      string         `json:"ref"`
	Revision int64          `json:"revision"`
	Key      string         `json:"key"`
	Value    jsontext.Value `json:"value"`
}

func parseMetaSetValue(key, raw string, asJSON bool, clearWith string) (jsontext.Value, error) {
	message := "null is not allowed with --json-value; use " + clearWith + " to clear a key"
	switch metadata.IssueRegistry[key].Type {
	case metadata.TypeAttention:
		message = metadata.AttentionValuesMessage + "; " + message
	case metadata.TypePRState:
		message = metadata.PRStateValuesMessage + "; " + message
	}
	return cli.ParseMetaValue(raw, asJSON, message)
}

type metaPatchGuard struct {
	Key      string  `json:"key"`
	IfValue  *string `json:"if_value,omitempty"`
	IfAbsent bool    `json:"if_absent,omitempty,omitzero"`
}

func metaSetGuardFromFlags(
	cmd *cobra.Command,
	key, ifValue string,
	ifAbsent, asJSON bool,
) (*metaPatchGuard, error) {
	hasValue := cmd.Flags().Changed("if-value")
	hasAbsent := cmd.Flags().Changed("if-absent")
	if hasAbsent && !ifAbsent {
		return nil, &cli.Error{
			Message: "--if-absent=false is not allowed; omit --if-absent for an unconditional write",
			Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
		}
	}
	if hasValue && ifAbsent {
		return nil, &cli.Error{
			Message: "--if-value and --if-absent are mutually exclusive",
			Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
		}
	}
	if ifAbsent {
		return &metaPatchGuard{Key: key, IfAbsent: true}, nil
	}
	if !hasValue {
		return nil, nil
	}
	expected, err := cli.ParseMetaValue(ifValue, asJSON,
		"null is not allowed for --if-value; use --if-absent to match a missing key")
	if err != nil {
		return nil, err
	}
	expectedJSON := string(expected)
	return &metaPatchGuard{Key: key, IfValue: &expectedJSON}, nil
}

func metaUnsetGuardFromFlags(
	cmd *cobra.Command,
	key, ifValue string,
	asJSON bool,
) (*metaPatchGuard, error) {
	if !cmd.Flags().Changed("if-value") {
		if asJSON {
			return nil, &cli.Error{
				Message: "--json-value on meta unset requires --if-value",
				Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
			}
		}
		return nil, nil
	}
	expected, err := cli.ParseMetaValue(ifValue, asJSON,
		"null is not allowed for --if-value; skip the removal if the key was absent, otherwise pass the non-null value you observed")
	if err != nil {
		return nil, err
	}
	expectedJSON := string(expected)
	return &metaPatchGuard{Key: key, IfValue: &expectedJSON}, nil
}

// metaChange is one key of a metadata patch. A null value clears the key.
type metaChange struct {
	key   string
	value jsontext.Value
}

func (c metaChange) action() string {
	if c.value.Kind() == 'n' {
		return "unset"
	}
	return "set"
}

// runMetaSetSeveral writes all --meta and --unset keys in one request, so the
// issue gets at most one new revision and one event.
func runMetaSetSeveral(cmd *cobra.Command, rawRef string, sets, unsets []string, asJSON bool, ifMatch string) error {
	if cmd.Flags().Changed("if-value") || cmd.Flags().Changed("if-absent") {
		return &cli.Error{
			Message: "--if-value and --if-absent check a single key; use --if-match with --meta or --unset",
			Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
		}
	}
	if asJSON && len(sets) == 0 {
		return &cli.Error{
			Message: "--json-value requires --meta; --unset takes no value",
			Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
		}
	}
	if err := cli.ValidateMetaIfMatchFlag(cmd, ifMatch); err != nil {
		return err
	}
	changes := make([]metaChange, 0, len(sets)+len(unsets))
	for _, entry := range sets {
		key, raw, err := splitMetaFlag(entry)
		if err != nil {
			return err
		}
		value, err := parseMetaSetValue(key, raw, asJSON, "--unset")
		if err != nil {
			return &cli.Error{
				Message: fmt.Sprintf("--meta %q: %v", key, err),
				Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
			}
		}
		changes = append(changes, metaChange{key, value})
	}
	for _, key := range unsets {
		changes = append(changes, metaChange{key, jsontext.Value("null")})
	}
	return runMetaPatchGuarded(cmd, rawRef, changes, ifMatch, "set", nil)
}

func runMetaPatch(cmd *cobra.Command, rawRef, key string, value jsontext.Value, ifMatch, verb string) error {
	return runMetaPatchGuarded(cmd, rawRef, []metaChange{{key, value}}, ifMatch, verb, nil)
}

func runMetaPatchGuarded(
	cmd *cobra.Command,
	rawRef string,
	changes []metaChange,
	ifMatch, verb string,
	guard *metaPatchGuard,
) error {
	patch := make(map[string]any, len(changes))
	for _, change := range changes {
		if strings.TrimSpace(change.key) == "" {
			return &cli.Error{Message: "metadata key must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		if _, exists := patch[change.key]; exists {
			return &cli.Error{
				Message: fmt.Sprintf("metadata key %q is given more than once", change.key),
				Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
			}
		}
		patch[change.key] = change.value
	}
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, rawRef, false)
	if err != nil {
		return err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	// Without --if-match the patch is deliberately unconditional:
	// last-write-wins is the intended default for convention keys like
	// work.attention, so no revision is fetched and no If-Match is sent.
	var etag string
	if strings.TrimSpace(ifMatch) != "" {
		etag, err = cli.NormalizeMetaIfMatch(ifMatch)
		if err != nil {
			return err
		}
	}
	options := metadataclient.PatchOptions(pid, ref.RefForAPI, patch, etag)

	if guard != nil {
		encoded, err := json.Marshal(guard)
		if err != nil {
			return err
		}
		options.Body.Guard = new(generated.MetadataPatchGuard)
		if err := json.Unmarshal(encoded, options.Body.Guard); err != nil {
			return err
		}
	}
	bs, err := sendMetaPatch(ctx, client, baseURL, options)
	if err != nil {
		var apiErr *cli.Error
		if errors.As(err, &apiErr) && apiErr.Code == "invalid_metadata_value" {
			if hint := metaBooleanHint(cmd, changes); hint != "" {
				apiErr.Hint = hint
			}
		}
		return err
	}
	return printMetaPatch(cmd, bs, verb, changes, ref.ProjectName)
}

// metaBooleanHint explains a refused boolean key that was sent as a string.
func metaBooleanHint(cmd *cobra.Command, changes []metaChange) string {
	for _, change := range changes {
		if metadata.IssueRegistry[change.key].Type != metadata.TypeBool || change.value.Kind() != '"' {
			continue
		}
		if cmd.Flags().Changed("meta") {
			if asJSON, err := cmd.Flags().GetBool("json-value"); err == nil && asJSON {
				return fmt.Sprintf("use --meta %[1]s=true or --meta %[1]s=false, without quotes around the value", change.key)
			}
			return change.key + " takes true or false as JSON; pass --json-value, which reads every --meta value as JSON"
		}
		return "use true --json-value or false --json-value"
	}
	return ""
}

func sendMetaPatch(ctx context.Context, client *http.Client, baseURL string, options *generated.PatchIssueMetadataRequestOptions) ([]byte, error) {
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	options.Body.Actor = &actor
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return nil, err
	}
	response, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, options)
	if response == nil {
		return nil, callErr
	}
	if response.StatusCode >= 400 {
		return nil, metaAPIError(response.StatusCode, response.Body)
	}
	return response.Body, callErr
}

func fetchIssueMetadata(ctx context.Context, client *http.Client, baseURL string, pid int64, ref string) (metadataclient.MetaIssueWire, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return metadataclient.MetaIssueWire{}, err
	}
	issue, response, callErr := metadataclient.Fetch(ctx, apiClient, pid, ref)
	if response == nil {
		return metadataclient.MetaIssueWire{}, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return metadataclient.MetaIssueWire{}, err
	}
	if issue.Metadata == nil {
		issue.Metadata = map[string]jsontext.Value{}
	}
	return issue, nil
}

func fetchMetaIssue(ctx context.Context, client *http.Client, baseURL string, pid int64, ref string, selectors ...commentref.Options) (metadataclient.MetaIssueWire, []byte, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return metadataclient.MetaIssueWire{}, nil, err
	}
	opts := commentref.Options{}
	if len(selectors) > 0 {
		opts = selectors[0]
	}
	response, callErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{
		Query:      &generated.ShowIssueQuery{Thread: nonemptyStringPointer(opts.Thread), Inbound: nonemptyStringPointer(opts.Inbound), Kind: (*generated.ShowIssueQueryKind)(nonemptyStringPointer(opts.Kind)), Since: nonemptyStringPointer(opts.Since)},
		PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: ref},
	})
	if response == nil {
		return metadataclient.MetaIssueWire{}, nil, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return metadataclient.MetaIssueWire{}, nil, err
	}
	bs := response.Body
	var out cli.MetaShowResponse
	if err := json.Unmarshal(bs, &out); err != nil {
		return metadataclient.MetaIssueWire{}, nil, err
	}
	if out.Issue.Metadata == nil {
		out.Issue.Metadata = map[string]jsontext.Value{}
	}
	return out.Issue, bs, nil
}

func metaAPIError(status int, bs []byte) *cli.Error {
	err := cli.APIErrFromBody(status, bs)
	if status == http.StatusPreconditionFailed {
		err.Message = "revision conflict: " + err.Message
	}
	if err.Code != "" && !strings.Contains(err.Message, err.Code) {
		err.Message = err.Code + ": " + err.Message
	}
	return err
}

func scheduleSomedayHint(cmd *cobra.Command, body []byte, issue metadataclient.MetaIssueWire) ([]byte, error) {
	if issue.Status == "closed" || issue.Metadata[api.MetadataKeySomeday].Kind() != 't' {
		return body, nil
	}
	commands, err := cli.RetryCommandArgs(cmd, "meta", []string{"unset"}, nil, []string{cmd.Flags().Arg(0), api.MetadataKeySomeday})
	if err != nil {
		return body, err
	}
	next := commands.POSIX
	if runtime.GOOS == "windows" {
		next = commands.PowerShell
	}
	return cli.ReportHint(cmd, body, cli.Hint{
		Code:    api.MetadataKeySomeday,
		Next:    next,
		Message: "Someday keeps this issue out of ready even after the scheduled date. To remove the hold, run " + next,
	})
}

func printMetaPatch(cmd *cobra.Command, bs []byte, verb string, changes []metaChange, requestedProject string) error {
	mode := cli.CurrentOutputMode()
	if cmd.Name() == "schedule" && verb == "set" {
		var out metaPatchResponse
		if err := json.Unmarshal(bs, &out); err != nil {
			return err
		}
		var err error
		if bs, err = scheduleSomedayHint(cmd, bs, out.Issue); err != nil {
			return err
		}
	}
	if mode == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(bs))
	}
	display, rev, changed, err := metaPatchForOutput(cmd, bs, requestedProject)
	if err != nil || cli.Flags.Quiet {
		return err
	}
	if mode == cli.OutputAgent && !cmd.Flags().Changed("meta") && !cmd.Flags().Changed("unset") {
		key := changes[0].key
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK meta %s %s key=%s revision=%s changed=%t\n",
			textsafe.Line(verb), cli.AgentValue(display), cli.AgentValue(key), rev, changed); err != nil {
			return err
		}
		return cli.WriteAgentKVRow(cmd.OutOrStdout(),
			cli.AgentRowField("ref", display),
			cli.AgentRowField("key", key),
			cli.AgentRowField("revision", rev),
			cli.AgentRowField("changed", strconv.FormatBool(changed)),
		)
	}
	if mode == cli.OutputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK meta set %s count=%d revision=%s changed=%t\n",
			cli.AgentValue(display), len(changes), rev, changed); err != nil {
			return err
		}
	}
	for _, change := range changes {
		if mode == cli.OutputAgent {
			err = cli.WriteAgentKVRow(cmd.OutOrStdout(),
				cli.AgentRowField("key", change.key),
				cli.AgentRowField("action", change.action()))
		} else {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "meta %s %s %s %s\n",
				change.action(), textsafe.Line(display), textsafe.Line(change.key), rev)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func printMetaGet(cmd *cobra.Command, issue metadataclient.MetaIssueWire, key string) error {
	mode := cli.CurrentOutputMode()
	if key != "" {
		value, ok := issue.Metadata[key]
		if !ok {
			switch mode {
			case cli.OutputJSON:
				return printMetaValue(cmd, key, jsontext.Value("null"), issue, mode)
			case cli.OutputAgent:
				return printMetaAgentSummary(cmd, issue, 0)
			}
			return nil
		}
		return printMetaValue(cmd, key, value, issue, mode)
	}
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, metaGetWholeJSON{
			Ref:      issue.ShortID,
			Revision: issue.Revision,
			Metadata: issue.Metadata,
		}); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		if err := printMetaAgentSummary(cmd, issue, len(issue.Metadata)); err != nil {
			return err
		}
		for _, k := range sortedMetaKeys(issue.Metadata) {
			if err := writeMetaAgentRow(cmd, k, cli.CompactRaw(issue.Metadata[k])); err != nil {
				return err
			}
		}
		return nil
	}
	if len(issue.Metadata) == 0 {
		if !cli.Flags.Quiet {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "no metadata")
			return err
		}
		return nil
	}
	for _, k := range sortedMetaKeys(issue.Metadata) {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s = %s\n",
			textsafe.Line(k), textsafe.Line(string(cli.CompactRaw(issue.Metadata[k])))); err != nil {
			return err
		}
	}
	return nil
}

func printMetaValue(cmd *cobra.Command, key string, value jsontext.Value, issue metadataclient.MetaIssueWire, mode cli.OutputMode) error {
	compact := cli.CompactRaw(value)
	if mode == cli.OutputJSON {
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, metaGetKeyJSON{
			Ref:      issue.ShortID,
			Revision: issue.Revision,
			Key:      key,
			Value:    compact,
		}); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		if err := printMetaAgentSummary(cmd, issue, 1); err != nil {
			return err
		}
		return writeMetaAgentRow(cmd, key, compact)
	}
	return cli.PrintMetaTextValue(cmd, compact)
}

func printMetaAgentSummary(cmd *cobra.Command, issue metadataclient.MetaIssueWire, count int) error {
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "OK meta get %s count=%d revision=rev-%d\n", cli.AgentValue(issue.ShortID), count, issue.Revision)
	return err
}

func writeMetaAgentRow(cmd *cobra.Command, key string, value jsontext.Value) error {
	// Route both fields through agent quoting so a JSON value containing
	// spaces, quotes, or backslashes stays a single unambiguous token that a
	// whitespace-splitting agent parser cannot break apart.
	return cli.WriteAgentKVRow(cmd.OutOrStdout(),
		cli.AgentRowField("key", key),
		cli.AgentRowField("value", string(value)))
}

func sortedMetaKeys(values map[string]jsontext.Value) []string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonemptyStringPointer(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func metaPatchForOutput(cmd *cobra.Command, bs []byte, project string) (string, string, bool, error) {
	var out metaPatchResponse
	if err := json.Unmarshal(bs, &out); err != nil {
		return "", "", false, err
	}
	display, err := cli.MutationIssueRefForOutput(cmd, bs, project)
	return display, fmt.Sprintf("rev-%d", out.Issue.Revision), out.Changed, err
}
