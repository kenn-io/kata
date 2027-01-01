package cli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/textsafe"
)

// OutputMode is the format of a command's output.
type OutputMode string

// The output formats.
const (
	OutputHuman    OutputMode = "human"
	OutputJSON     OutputMode = "json"
	OutputAgent    OutputMode = "agent"
	OutputContract OutputMode = "contract"

	AgentFormatVersion = 1
)

// AgentIssueMutation is the part of a write response that agent output prints.
type AgentIssueMutation struct {
	Issue struct {
		ShortID             string  `json:"short_id"`
		QualifiedID         string  `json:"qualified_id"`
		Title               string  `json:"title"`
		Status              string  `json:"status"`
		ClosedReason        *string `json:"closed_reason"`
		Owner               *string `json:"owner"`
		AssignmentExpiresOn *string `json:"assignment_expires_on"`
		DeletedAt           *string `json:"deleted_at"`
	} `json:"issue"`
	Event *struct {
		Payload string `json:"payload"`
	} `json:"event"`
	Label struct {
		Label string `json:"label"`
	} `json:"label"`
	Changed       bool    `json:"changed"`
	Reused        bool    `json:"reused,omitzero"`
	PreviousOwner *string `json:"previous_owner,omitempty"`
}

// outputFormatFlag records every --format occurrence in order. pflag calls Set
// once per occurrence; the last value is what String() reports for help text.
type outputFormatFlag struct {
	values *[]string
}

func (f outputFormatFlag) Set(s string) error {
	*f.values = append(*f.values, s)
	return nil
}

func (f outputFormatFlag) String() string {
	if f.values == nil || len(*f.values) == 0 {
		return ""
	}
	return (*f.values)[len(*f.values)-1]
}

func (f outputFormatFlag) Type() string { return "string" }

// PrintAgentMutation prints the result of a write in agent mode.
func PrintAgentMutation(cmd *cobra.Command, verb string, bs []byte, requestedProject string, extra func(io.Writer, AgentIssueMutation) error) error {
	var m AgentIssueMutation
	if err := json.Unmarshal(bs, &m); err != nil {
		return err
	}
	displayRef, err := MutationIssueRefForOutput(cmd, bs, requestedProject)
	if err != nil {
		return err
	}
	m.Issue.ShortID = displayRef
	return PrintAgentMutationDecoded(cmd.OutOrStdout(), verb, m, false, extra)
}

// PrintAgentMutationDecoded is PrintAgentMutation for a response that is
// already decoded.
func PrintAgentMutationDecoded(
	w io.Writer,
	verb string,
	m AgentIssueMutation,
	includeChangedTrue bool,
	extra func(io.Writer, AgentIssueMutation) error,
) error {
	if !Flags.Quiet {
		if _, err := fmt.Fprintf(w, "OK %s %s", verb, AgentValue(m.Issue.ShortID)); err != nil {
			return err
		}
		if m.Reused {
			if _, err := fmt.Fprint(w, " reused=true"); err != nil {
				return err
			}
		}
		if !m.Changed || includeChangedTrue {
			if _, err := fmt.Fprintf(w, " changed=%t", m.Changed); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	if m.Issue.ShortID != "" && m.Issue.Title != "" {
		if _, err := fmt.Fprintf(w, "Issue: %s %s\n", AgentValue(m.Issue.ShortID), AgentText(m.Issue.Title)); err != nil {
			return err
		}
	}
	if m.Issue.Status != "" {
		if err := WriteAgentField(w, "Status", AgentValue(m.Issue.Status)); err != nil {
			return err
		}
	}
	if extra != nil {
		return extra(w, m)
	}
	return nil
}

// OutputSelection is the output-mode flags exactly as the user typed them. It
// is written only by flag parsing (and by PreParse on the error path) and
// never by resolution, so it can never be contradicted by its own result.
type OutputSelection struct {
	Formats []string // every --format occurrence, in order
	JSON    bool     // --json as typed
	Agent   bool     // --agent as typed
}

// Resolve reduces the selection to one output mode. On failure it returns the
// error together with a best-effort fallback mode to render that error in:
// the agreed-upon human, JSON, or agent mode, else human. Contract participates
// in validation but is not an error-rendering mode.
//
// importLegacy marks `kata import`, whose --format also carries the legacy
// kata|beads source-format overload; those values select no output mode and
// are skipped rather than rejected. contractAllowed marks commands such as
// quickstart whose output contract is a supported format.
func (s OutputSelection) Resolve(importLegacy, contractAllowed bool) (OutputMode, error) {
	wanted := "human, json, or agent"
	if contractAllowed {
		wanted = "human, json, agent, or contract"
	}
	selected := make([]OutputMode, 0, len(s.Formats)+2)
	fallbackSelected := make([]OutputMode, 0, len(s.Formats)+2)
	badFormat := ""
	for _, format := range s.Formats {
		format = outputFormatValue(format, importLegacy)
		if format == "" {
			continue
		}
		switch mode := OutputMode(format); mode {
		case OutputHuman, OutputJSON, OutputAgent:
			selected = append(selected, mode)
			fallbackSelected = append(fallbackSelected, mode)
		case OutputContract:
			if contractAllowed {
				selected = append(selected, OutputContract)
				continue
			}
			fallthrough
		default:
			if badFormat == "" {
				badFormat = format
			}
		}
	}
	if s.JSON {
		selected = append(selected, OutputJSON)
		fallbackSelected = append(fallbackSelected, OutputJSON)
	}
	if s.Agent {
		selected = append(selected, OutputAgent)
		fallbackSelected = append(fallbackSelected, OutputAgent)
	}

	agreed := OutputHuman
	consistent := true
	if len(selected) > 0 {
		agreed = selected[0]
		for _, mode := range selected[1:] {
			if mode != agreed {
				consistent = false
				break
			}
		}
	}
	fallback := OutputHuman
	if len(fallbackSelected) > 0 {
		fallback = fallbackSelected[0]
		for _, mode := range fallbackSelected[1:] {
			if mode != fallback {
				fallback = OutputHuman
				break
			}
		}
	}

	// An unsupported format outranks a conflict, matching the order the
	// selection is read in: a value that names no mode at all is reported
	// before modes that merely disagree.
	if badFormat != "" {
		return fallback, &Error{
			Message:  "unsupported output format " + strconv.Quote(badFormat) + " (want " + wanted + ")",
			Kind:     KindUsage,
			ExitCode: ExitUsage,
		}
	}
	if !consistent {
		return fallback, &Error{Message: "conflicting output modes", Kind: KindUsage, ExitCode: ExitUsage}
	}
	return agreed, nil
}

// CurrentOutputMode returns the resolved output mode. PersistentPreRunE
// resolves it exactly once before any RunE runs; an empty Mode means
// resolution has not happened (the error path, where cobra failed first), and
// human is the safe answer there.
func CurrentOutputMode() OutputMode {
	if Flags.Mode != "" {
		return Flags.Mode
	}
	return OutputHuman
}

func resolveOutputModeForCommand(cmd *cobra.Command) (OutputMode, error) {
	return Flags.Sel.Resolve(IsImportCommand(cmd), SupportsContractOutput(cmd))
}

// PreParse walks argv once, returning the command those args select and the
// output flags they carry. It is used only on the error path, where cobra
// failed before PersistentPreRunE could resolve a mode, so it is total: it
// never returns an error and never panics, and an argv it cannot interpret
// simply yields the root command and an empty selection.
//
// A `-`-prefixed token is always a flag, never a command name — that is the
// point where the two walkers this replaces used to disagree, one of them
// abandoning command resolution at a shorthand like -q. An unrecognized
// *positional* stops command resolution (the command path cannot continue past
// it) but flag scanning continues to the end of argv. Everything after `--` is
// positional by definition and is not scanned.
//
// --format, --json, and --agent are root-persistent, so they are valid on every
// command and are recorded wherever they appear.
func PreParse(root *cobra.Command, args []string) (*cobra.Command, OutputSelection) {
	var sel OutputSelection
	if root == nil {
		return nil, sel
	}
	cmd := root
	commandPathStopped := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			if !commandPathStopped {
				if next := ChildCommandByName(cmd, arg); next != nil {
					cmd = next
					continue
				}
				commandPathStopped = true
			}
			continue
		}
		name, value, hasValue, ok := splitLongFlag(arg)
		if !ok {
			// A shorthand cluster (-q, -1). None of the output flags has a
			// shorthand, so there is nothing to record; a shorthand's value
			// token, if any, is handled by the positional branch above.
			continue
		}
		switch name {
		case "json":
			if hasValue {
				if parsed, err := strconv.ParseBool(value); err == nil {
					sel.JSON = parsed
				}
			} else {
				sel.JSON = true
			}
		case "agent":
			if hasValue {
				if parsed, err := strconv.ParseBool(value); err == nil {
					sel.Agent = parsed
				}
			} else {
				sel.Agent = true
			}
		case "format":
			if hasValue {
				sel.Formats = append(sel.Formats, value)
			} else if i+1 < len(args) {
				sel.Formats = append(sel.Formats, args[i+1])
				i++
			}
		default:
			if flagConsumesValue(cmd, name) && !hasValue && i+1 < len(args) {
				i++
			}
		}
	}
	return cmd, sel
}

// flagConsumesValue reports whether cmd's long flag `name` takes a following
// argument, so PreParse can skip that argument instead of mistaking it for a
// command name (`--workspace /path list`).
func flagConsumesValue(cmd *cobra.Command, name string) bool {
	if cmd == nil || name == "" {
		return false
	}
	flag := cmd.Flags().Lookup(name)
	if flag == nil {
		flag = cmd.PersistentFlags().Lookup(name)
	}
	if flag == nil {
		flag = cmd.InheritedFlags().Lookup(name)
	}
	return flag != nil && flag.Value.Type() != "bool"
}

func splitLongFlag(arg string) (name, value string, hasValue bool, ok bool) {
	if !strings.HasPrefix(arg, "--") || arg == "--" {
		return "", "", false, false
	}
	trimmed := strings.TrimPrefix(arg, "--")
	if trimmed == "" {
		return "", "", false, false
	}
	if before, after, found := strings.Cut(trimmed, "="); found {
		return before, after, true, true
	}
	return trimmed, "", false, true
}

func outputFormatValue(format string, importLegacy bool) string {
	if importLegacy && IsImportLegacySourceFormat(format) {
		return ""
	}
	return format
}

// IsImportCommand reports whether cmd is kata import, whose --format flag
// names a source format.
func IsImportCommand(cmd *cobra.Command) bool {
	return cmd != nil && cmd.Name() == "import"
}

// SupportsContractOutput reports whether cmd accepts the contract output mode.
func SupportsContractOutput(cmd *cobra.Command) bool {
	return cmd != nil && cmd.Name() == "quickstart"
}

// IsImportLegacySourceFormat reports whether format names an import source.
func IsImportLegacySourceFormat(format string) bool {
	switch strings.TrimSpace(format) {
	case "kata", "beads":
		return true
	default:
		return false
	}
}

// EmitAgentError writes err as an agent error line.
func EmitAgentError(w io.Writer, command string, err error) {
	var cli *Error
	if !errors.As(err, &cli) {
		cli = &Error{
			Message:  err.Error(),
			Kind:     KindInternal,
			ExitCode: ExitInternal,
		}
	}
	if command == "" {
		command = "kata"
	}
	message := textsafe.ProseLine(FirstLine(cli.Message))
	switch cli.Code {
	case "idempotency_mismatch", "idempotency_deleted", "duplicate_candidates":
		message = appendCreateConflictRefs(message, cli)
	}
	_, _ = fmt.Fprintf(w, "ERR %s %s: %s\n", command, cli.Kind, message) //nolint:gosec // G705: CLI stderr error text, not HTML.
	if cli.Hint != "" {
		_, _ = fmt.Fprintln(w, "Hint:", textsafe.ProseLine(FirstLine(cli.Hint)))
	}
}

// LookalikeForCLI is the part of a look-alike candidate the CLI prints.
type LookalikeForCLI struct {
	QualifiedID  string `json:"qualified_id"`
	Status       string `json:"status"`
	ClosedReason string `json:"closed_reason"`
}

// String renders the candidate as "ref (status)", or "ref (closed: reason)"
// for a closed issue. A daemon that sends no status gets the bare ref.
func (c LookalikeForCLI) String() string {
	ref := AgentValue(c.QualifiedID)
	status := textsafe.Line(c.Status)
	if status == "" {
		return ref
	}
	if reason := textsafe.Line(c.ClosedReason); status == "closed" && reason != "" {
		status += ": " + reason
	}
	return ref + " (" + status + ")"
}

func appendCreateConflictRefs(message string, cli *Error) string {
	var data struct {
		QualifiedID string            `json:"qualified_id"`
		Candidates  []LookalikeForCLI `json:"candidates"`
	}
	if json.Unmarshal(cli.Data, &data) == nil {
		var refs []string
		if data.QualifiedID != "" {
			refs = append(refs, AgentValue(data.QualifiedID))
		}
		for _, candidate := range data.Candidates {
			if candidate.QualifiedID != "" {
				refs = append(refs, candidate.String())
			}
		}
		if len(refs) > 0 {
			message += " (" + strings.Join(refs, ", ") + ")"
		}
	}
	return message
}

// AgentValue returns s as one field value, quoted when it needs quotes.
func AgentValue(s string) string {
	return agentQuote(textsafe.Block(s))
}

// AgentText is AgentValue for titles, messages and other prose, where joiners
// that change how the text reads stay as written.
func AgentText(s string) string {
	return joinerUnescaper.Replace(agentQuote(textsafe.Prose(s)))
}

// joinerUnescaper undoes strconv.Quote's escapes for the two joiners. It takes
// each escaped backslash first, so text that spells out an escape stays as is.
var joinerUnescaper = strings.NewReplacer(`\\`, `\\`, `\u200c`, "\u200c", `\u200d`, "\u200d")

func agentQuote(clean string) string {
	if clean == "" {
		return `""`
	}
	if strings.IndexFunc(clean, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\\' || unicode.IsControl(r)
	}) >= 0 {
		return strconv.Quote(clean)
	}
	return clean
}

// WriteAgentField writes one detail line of agent output.
func WriteAgentField(w io.Writer, name, value string) error {
	_, err := fmt.Fprintf(w, "%s: %s\n", name, value)
	return err
}

// AgentFencedText fences sanitized text for agent output, wrapped to width
// bytes per line (0 leaves lines whole). Wrapped text is preceded by a
// "Body-Wrapped: true" line.
func AgentFencedText(s string, width int) string {
	clean, wrapped := wrapAgentText(textsafe.Prose(s), width)
	fence := "```"
	for strings.Contains(clean, fence) {
		fence += "`"
	}
	block := fence + "text\n" + clean + "\n" + fence + "\n"
	if wrapped {
		return "Body-Wrapped: true\n" + block
	}
	return block
}

// FirstLine returns s up to its first line break.
func FirstLine(s string) string {
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return s[:idx]
	}
	return s
}
