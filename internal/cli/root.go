package cli

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/transcript"
	"go.kenn.io/kit/cliargs"
)

// GlobalFlags carries the universal flags applied on every command. Sel is the
// output selection as typed; Mode is the single resolved answer, written once
// by PersistentPreRunE and read everywhere through CurrentOutputMode().
type GlobalFlags struct {
	Sel       OutputSelection
	Mode      OutputMode
	Quiet     bool
	As        string
	Workspace string
	Project   string
	Daemon    string
	Version   bool
}

// Flags holds the global flags of the running command.
var Flags GlobalFlags

// RunEEntered is set by PersistentPreRunE before any subcommand's RunE fires.
// It stays false when cobra fails during argument/flag parsing, allowing main()
// to distinguish a parse error (ExitUsage) from an operational failure (ExitInternal).
var RunEEntered bool

// ErrorCommandName names the running command in agent error output.
var ErrorCommandName string

// DaemonProcessEntered is set when this process runs the daemon itself.
// Foreground daemons retain the runtime's panic handling, including its stack.
var DaemonProcessEntered bool

// DaemonLogStderr tells the root error printer to use kit's startup log format.
var DaemonLogStderr bool

// NewRootCmd builds the kata command around the subcommands that build returns. It
// calls build after it clears the global flags.
func NewRootCmd(build func() []*cobra.Command) *cobra.Command {
	Flags = GlobalFlags{}
	RunEEntered = false
	ErrorCommandName = ""
	DaemonProcessEntered = false
	DaemonLogStderr = false
	UseTarget.Store(nil)
	cmd := &cobra.Command{
		Use:           "kata",
		SilenceUsage:  true,
		SilenceErrors: true,
		// The root is runnable only to serve the conventional `--version`
		// flag; with no flag it falls back to printing help. Registering
		// the flag ourselves (rather than setting cobra's Version field)
		// keeps --json/--agent working, because cobra's built-in version
		// flag short-circuits before PersistentPreRunE resolves the output
		// mode.
		//
		// A runnable root also means PersistentPreRunE now runs for a bare
		// `kata`, where cobra previously short-circuited to help before it.
		// Plain `kata` still prints help and exits zero, but invalid or
		// conflicting global output flags are now a usage error on the root
		// instead of being silently ignored, matching every subcommand.
		// TestRoot_NoArgsValidatesGlobalOutputFlags pins that contract.
		RunE: func(cmd *cobra.Command, _ []string) error {
			if Flags.Version {
				return writeVersion(cmd.OutOrStdout(), CurrentOutputMode())
			}
			return cmd.Help()
		},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			ctx := selection.WithTranscriptPolicy(cmd.Context(), nil)
			path := cmd.CommandPath()
			if path != "kata tui" && path != "kata daemon" && !strings.HasPrefix(path, "kata daemon ") && path != "kata mcp" && !strings.HasPrefix(path, "kata mcp ") {
				ctx = selection.WithTranscriptPolicy(ctx, lazyEventTranscriptPolicy(config.ReadCloseTranscriptConfig))
			}
			cmd.SetContext(ctx)
			RunEEntered = true
			ErrorCommandName = CommandLeaf(cmd)
			mode, err := resolveOutputModeForCommand(cmd)
			if err != nil {
				return err
			}
			Flags.Mode = mode
			if err := validateArgsUTF8(cmd, args); err != nil {
				return err
			}
			// Freeze defaults and errors for identity consumers, but reject an
			// invalid explicitly supplied flag as CLI validation before transport.
			if _, err := ResolveTeammate(cmd); err != nil && cmd.Flags().Changed("teammate") {
				return err
			}
			if cmd.Flags().Changed("as") && Flags.As == "" {
				return &Error{Message: "--as must be non-empty", Kind: KindValidation, ExitCode: ExitValidation}
			}
			// An unset shell variable must not fall back to the workspace project.
			if cmd.Flags().Changed("project") && strings.TrimSpace(Flags.Project) == "" {
				return &Error{Message: "--project must not be empty (omit the flag to use the default selection)", Kind: KindValidation, ExitCode: ExitValidation}
			}
			// An unset shell variable must not select another daemon.
			if cmd.Flags().Changed("daemon") && strings.TrimSpace(Flags.Daemon) == "" {
				return &Error{Message: "--daemon must not be empty (omit the flag to use the default selection)", Kind: KindValidation, ExitCode: ExitValidation}
			}
			return nil
		},
		// Cobra runs this only after the command's RunE succeeded.
		PersistentPostRunE: func(cmd *cobra.Command, _ []string) error {
			ReportCLIUse(cmd)
			return nil
		},
	}
	cmd.PersistentFlags().Var(outputFormatFlag{values: &Flags.Sel.Formats},
		"format", "output mode: human (default), json, or agent; quickstart also accepts contract")
	cmd.PersistentFlags().BoolVar(&Flags.Sel.JSON, "json", false, "full JSON envelope for scripts")
	cmd.PersistentFlags().BoolVar(&Flags.Sel.Agent, "agent", false, "agent output: an OK or ERR status line, then command-specific details (use in agent sessions)")
	cmd.PersistentFlags().BoolVarP(&Flags.Quiet, "quiet", "q", false, "suppress non-essential output")
	cmd.PersistentFlags().String("teammate", "", "override $KATA_TEAMMATE or inferred Claude Code or Codex attribution (empty disables both)")
	cmd.PersistentFlags().StringVar(&Flags.As, "as", "", "override actor (default: $KATA_AUTHOR > $USER > git > anonymous)")
	cmd.PersistentFlags().StringVar(&Flags.Workspace, "workspace", "", "path used for project resolution (default: cwd)")
	cmd.PersistentFlags().StringVar(&Flags.Project, "project", "", "project name (show and comment also accept project ID for bare UID refs; default: from .kata.toml at or above --workspace)")
	cmd.PersistentFlags().StringVar(&Flags.Daemon, "daemon", "", "named daemon catalog entry (default: KATA_SERVER, workspace, active_daemon, local)")
	// Root-local, not persistent: `kata --version` is the conventional
	// spelling, while `kata list --version` should stay an unknown flag.
	// No `-v` shorthand: that spelling conventionally means verbose, and
	// reclaiming it after release would break callers.
	cmd.Flags().BoolVar(&Flags.Version, "version", false, "print version information")
	// Catch the cobra/pflag pitfall where a positional that looks like
	// a negative integer (kata show -1, kata delete -1) is parsed as
	// a flag and produces "unknown shorthand flag: '1' in -1" — useless
	// to humans and to agents. Translate the cryptic pflag message into
	// a KindUsage Error that points at the `--` separator workaround
	// (hammer-test finding #9). Applies to every subcommand because
	// FlagErrorFunc is inherited from the root.
	cmd.SetFlagErrorFunc(translateFlagError)

	cmd.AddCommand(build()...)
	cmd.AddCommand(newCLICmd(cmd))
	applyRootHelp(cmd)
	cliargs.RefuseExtra(cmd)
	// With Args unset, cobra reports an unknown command before it parses flags,
	// so `kata lst --limit 3` names lst rather than --limit.
	cmd.Args = nil
	return cmd
}

// ExecuteRootCmd runs cmd with args and returns the process exit code. It
// writes a failure to stderr.
func ExecuteRootCmd(ctx context.Context, cmd *cobra.Command, args []string, stderr io.Writer) int {
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		EmitRootError(stderr, cmd, args, err, RunEEntered)
		return ExitCodeForErr(err, RunEEntered)
	}
	return 0
}

func validateArgsUTF8(cmd *cobra.Command, args []string) error {
	var badFlag string
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if badFlag != "" {
			return
		}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			for _, item := range sv.GetSlice() {
				if !utf8.ValidString(item) {
					badFlag = "--" + f.Name
					return
				}
			}
			return
		}
		if !utf8.ValidString(f.Value.String()) {
			badFlag = "--" + f.Name
		}
	})
	if badFlag != "" {
		return invalidUTF8Error(badFlag)
	}
	for _, arg := range args {
		if !utf8.ValidString(arg) {
			return invalidUTF8Error("argument")
		}
	}
	return nil
}

// EmitErrorForMode writes err in the given output mode.
func EmitErrorForMode(w io.Writer, err error, mode OutputMode, runEReached bool) {
	switch mode {
	case OutputJSON:
		EmitJSONError(w, err, runEReached)
	case OutputAgent:
		EmitAgentError(w, CommandNameForError(nil, nil, runEReached), ErrorFor(err, runEReached))
	default:
		EmitHumanError(w, err, runEReached)
	}
}

// EmitRootError writes the error that ended cmd, in the output mode that args
// selected.
func EmitRootError(w io.Writer, cmd *cobra.Command, args []string, err error, runEReached bool) {
	mode, modeErr := ResolvedOutputModeForError(cmd, args)
	if modeErr != nil {
		err = modeErr
	}
	switch mode {
	case OutputAgent:
		EmitAgentError(w, CommandNameForError(cmd, args, runEReached), ErrorFor(err, runEReached))
	default:
		EmitErrorForMode(w, err, mode, runEReached)
	}
	if mode == OutputHuman && runEReached && modeErr == nil {
		action, _ := PreParse(cmd, args)
		kind := map[string]string{"kata create": "issue_created", "kata close": "issue_closed"}[action.CommandPath()]
		if kind != "" {
			ReportCLIOutcome(action, "error_shown", kind)
		}
	}
}

// ResolvedOutputModeForError returns the output mode for an error, even when
// flag parsing failed.
func ResolvedOutputModeForError(root *cobra.Command, args []string) (OutputMode, error) {
	if Flags.Mode != "" {
		return Flags.Mode, nil
	}
	cmd, sel := PreParse(root, args)
	return sel.Resolve(IsImportCommand(cmd), SupportsContractOutput(cmd))
}

// CommandNameForError returns the command name for agent error output, even
// when flag parsing failed.
func CommandNameForError(root *cobra.Command, args []string, runEReached bool) string {
	if ErrorCommandName != "" {
		return ErrorCommandName
	}
	if !runEReached {
		if cmd, _ := PreParse(root, args); cmd != nil && cmd != root {
			return CommandLeaf(cmd)
		}
	}
	return "kata"
}

// ChildCommandByName finds a direct subcommand by name or alias.
func ChildCommandByName(cmd *cobra.Command, name string) *cobra.Command {
	if cmd == nil {
		return nil
	}
	for _, child := range cmd.Commands() {
		if child.Name() == name {
			return child
		}
		if slices.Contains(child.Aliases, name) {
			return child
		}
	}
	return nil
}

// CommandLeaf returns the last word of cmd's path.
func CommandLeaf(cmd *cobra.Command) string {
	if cmd == nil {
		return "kata"
	}
	parts := strings.Fields(cmd.CommandPath())
	if len(parts) == 0 {
		return "kata"
	}
	return parts[len(parts)-1]
}

// EmitJSONError writes a JSON envelope shaped after the daemon's
// ErrorEnvelope plus a `kind` and `exit_code` for client-side classification.
// The JSON envelope is always emitted to stderr in main so stdout stays
// reserved for successful command output.
func EmitJSONError(w io.Writer, err error, runEReached bool) {
	cli := ErrorFor(err, runEReached)
	env := struct {
		Error struct {
			Kind     ErrKind        `json:"kind"`
			Code     string         `json:"code,omitempty"`
			Hint     string         `json:"hint,omitempty"`
			Message  string         `json:"message"`
			ExitCode int            `json:"exit_code"`
			Data     jsontext.Value `json:"data,omitempty"`
		} `json:"error"`
	}{}
	env.Error.Kind = cli.Kind
	env.Error.Code = cli.Code
	env.Error.Hint = cli.Hint
	env.Error.Message = cli.Message
	env.Error.ExitCode = cli.ExitCode
	env.Error.Data = cli.Data
	bs, mErr := json.Marshal(env)
	if mErr == nil {
		_, _ = fmt.Fprintln(w, string(bs))
		return
	}
	EmitHumanError(w, err, runEReached)
}

// EmitHumanError writes err as text for a person.
func EmitHumanError(w io.Writer, err error, runEReached bool) {
	cli := ErrorFor(err, runEReached)
	if cli.Message != "" {
		message := cli.Message
		if cli.Code == "duplicate_candidates" {
			message = appendCreateConflictRefs(message, cli)
		}
		prefix := "kata:"
		if DaemonLogStderr && w == os.Stderr {
			prefix = "Error:"
		}
		_, _ = fmt.Fprintln(w, prefix, textsafe.Prose(message)) //nolint:gosec // G705: CLI stderr error text, not HTML.
	}
	// The parent-close message already lists the children with their titles.
	if cli.Code != "parent_has_open_children" && cli.Hint != "" {
		_, _ = fmt.Fprintln(w, "hint:", textsafe.Prose(cli.Hint))
	}
}

// ErrorFor returns err as a command error, and classifies it when it is not
// one yet.
func ErrorFor(err error, runEReached bool) *Error {
	var cli *Error
	if !errors.As(err, &cli) {
		if transportErr, ok := errors.AsType[*DaemonTransportError](err); ok {
			message := transportErr.Error()
			if transportErr.MutationOutcomeUnknown() {
				message += "; mutation result may be unknown"
			}
			return &Error{
				Message:  message,
				Kind:     KindDaemonUnavail,
				Code:     "daemon_unavailable",
				ExitCode: ExitDaemonUnavail,
			}
		}
		// Non-Error: synthesize one so the JSON path has uniform
		// shape. Kind/code are inferred from exit-code conventions.
		exit := ExitCodeForErr(err, runEReached)
		cli = &Error{
			Message:  err.Error(),
			Kind:     KindForExit(exit),
			ExitCode: exit,
		}
	}
	return cli
}

// ExitCodeForErr returns the exit code an error should produce. When
// err is a *Error, its ExitCode wins; otherwise ExitCodeFor's
// runE-reached heuristic decides.
func ExitCodeForErr(err error, runEReached bool) int {
	if cli, ok := errors.AsType[*Error](err); ok {
		return cli.ExitCode
	}
	// Only the selected daemon's transport marks unavailable errors. Hub and
	// other external dial failures retain their command's error classification.
	// Command-specific outcome-unknown errors above still take priority.
	if _, ok := errors.AsType[*DaemonTransportError](err); ok {
		return ExitDaemonUnavail
	}
	return ExitCodeFor(err, runEReached)
}

// translateFlagError adds command-specific help to unknown flags and keeps
// the separator advice for negative numbers parsed as shorthand flags.
func translateFlagError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	const prefix = "unknown shorthand flag: '"
	_, after, ok := strings.Cut(msg, prefix)
	if ok && after != "" && isDigit(after[0]) {
		return &Error{
			Message: "negative numbers in positional args need the `--` " +
				"separator (e.g. `kata show -- -1`)",
			Kind:     KindUsage,
			ExitCode: ExitUsage,
		}
	}
	if strings.HasPrefix(msg, "unknown flag:") || strings.HasPrefix(msg, prefix) {
		path := "kata"
		if cmd != nil {
			path = cmd.CommandPath()
		}
		return &Error{
			Message:  msg,
			Hint:     fmt.Sprintf("run %q for flags", path+" --help"),
			Kind:     KindUsage,
			ExitCode: ExitUsage,
		}
	}
	return err
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// ExitCodeFor maps a non-Error ExecuteContext error to a CLI exit code
// based on whether RunE was reached. PersistentPreRunE flips RunEEntered to
// true before any subcommand's RunE runs, so a false value means cobra
// rejected the invocation during arg/flag parsing.
func ExitCodeFor(_ error, runEReached bool) int {
	if !runEReached {
		// Cobra failed before PersistentPreRunE — unknown command, missing
		// positional arg (cobra.ExactArgs / NoArgs), or bad flag value.
		return ExitUsage
	}
	// RunE entered and returned a plain error — operational failure (daemon
	// startup, HTTP transport, filesystem).
	return ExitInternal
}

// lazyEventTranscriptPolicy reads client configuration only on an issue mutation.
func lazyEventTranscriptPolicy(load func() (config.CloseTranscriptConfig, error)) func(string) string {
	var once sync.Once
	var policy func(string) string
	return func(project string) string {
		once.Do(func() {
			if cfg, err := load(); err == nil {
				ref, _, _ := transcript.Discover(os.Getenv, cfg.SessionIDEnv)
				policy = func(project string) string { return transcript.Encode(cfg.EventStamp(ref, project)) }
			}
		})
		if policy == nil {
			return ""
		}
		return policy(project)
	}
}
