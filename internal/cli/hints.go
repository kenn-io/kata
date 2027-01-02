package cli

import (
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/textsafe"
)

// Hint suggests the next command to a person or an agent.
type Hint struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next,omitempty"`
}

// ReportHint adds hints to a JSON response body as one "hints" array, or prints
// each to stderr unless --quiet, and returns the body to render. Call it once
// per body: a second call would add a duplicate "hints" member.
func ReportHint(cmd *cobra.Command, body []byte, hints ...Hint) ([]byte, error) {
	if len(hints) == 0 {
		return body, nil
	}
	if CurrentOutputMode() != OutputJSON {
		if Flags.Quiet {
			return body, nil
		}
		for _, hint := range hints {
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Hint: "+textsafe.Prose(hint.Message)); err != nil {
				return body, err
			}
		}
		return body, nil
	}
	encoded, err := json.Marshal(hints)
	body = bytes.TrimSpace(body)
	return slices.Concat(body[:len(body)-1], []byte(`,"hints":`), encoded, []byte("}")), err
}

// RetryCommand returns a shell command that runs kata command with set, then
// each daemon, scope, output, and keep flag the caller changed, then cmd's
// positional arguments.
// Actor flags are included only when listed in keep.
func RetryCommand(cmd *cobra.Command, command string, set, keep []string) (agenthook.Commands, error) {
	return RetryCommandArgs(cmd, command, set, keep, cmd.Flags().Args())
}

// RetryCommandArgs is RetryCommand with the positional arguments given, for a
// command that names its target differently from the one that printed it.
func RetryCommandArgs(cmd *cobra.Command, command string, set, keep, args []string) (agenthook.Commands, error) {
	return RetryCommandWithScope(cmd, command, set, keep, nil, args)
}

// daemonScope returns the --daemon and --workspace values that make a suggested
// command reach the daemon this command used, whatever folder it runs from. A
// daemon chosen by configuration is named by its catalog entry. A URL in
// .kata.local.toml has no name, and may hold a credential, so its folder is
// given instead. The default local daemon and KATA_SERVER add nothing. A typed
// --workspace becomes absolute.
func daemonScope() map[string]string {
	scope := map[string]string{"daemon": Flags.Daemon, "workspace": Flags.Workspace}
	urlOnly := false
	if target := UseTarget.Load(); target != nil && Flags.Daemon == "" {
		scope["daemon"] = target.Name
		urlOnly = target.Name == "" && target.Source == client.DaemonSourceLocalConfig
	}
	if Flags.Workspace != "" || urlOnly {
		if start, err := ResolveStartPath(Flags.Workspace); err == nil {
			scope["workspace"] = start
		}
	}
	return scope
}

// DaemonScopeFlags returns daemonScope as shell text to append to a suggested
// command, or "" when the default selection is enough.
func DaemonScopeFlags() string {
	scope, flags := daemonScope(), ""
	for _, name := range []string{"daemon", "workspace"} {
		if value := scope[name]; value != "" {
			flags += formatScopeFlag(name, value)
		}
	}
	return flags
}

func formatScopeFlag(name, value string) string {
	quoted := ShellQuote(value)
	if quoted != value && runtime.GOOS == "windows" {
		// agenthook quotes an executable for PowerShell as it does an argument.
		if command, err := agenthook.BuildCommand(value); err == nil {
			quoted = strings.TrimPrefix(command.PowerShell, "& ")
		}
	}
	return " --" + name + " " + quoted
}

// daemonTargetFlags returns the --daemon or --workspace flag needed to reach
// the daemon this command targeted, or "" when the default selection reaches it.
func daemonTargetFlags() string {
	if Flags.Daemon != "" {
		return formatScopeFlag("daemon", Flags.Daemon)
	}
	target := UseTarget.Load()
	if target == nil {
		return ""
	}
	if target.Name != "" {
		return formatScopeFlag("daemon", target.Name)
	}
	if target.Source == client.DaemonSourceLocalConfig {
		if start, err := ResolveStartPath(Flags.Workspace); err == nil && start != "" {
			return formatScopeFlag("workspace", start)
		}
	}
	return ""
}

// scopeDaemonHint adds the active daemon selection flag to runnable `kata ...`
// commands in a daemon-supplied error hint so copy-pasting the hint targets the
// same daemon instead of falling back to the default local daemon.
func scopeDaemonHint(hint string) string {
	return scopeDaemonHintWithRoot(activeRootCmd.Load(), hint, daemonTargetFlags())
}

func scopeDaemonHintWithRoot(root *cobra.Command, hint, flags string) string {
	if hint == "" || flags == "" || root == nil {
		return hint
	}
	var out strings.Builder
	changed := false
	pos := 0
	for {
		rel := strings.Index(hint[pos:], "kata ")
		if rel < 0 {
			if !changed {
				return hint
			}
			out.WriteString(hint[pos:])
			return out.String()
		}
		start := pos + rel
		if start > 0 && isHintWordByte(hint[start-1]) {
			out.WriteString(hint[pos : start+len("kata ")])
			pos = start + len("kata ")
			continue
		}
		cur := root
		scan := start + len("kata ")
		insertAt := scan
		var matched []string
		for scan < len(hint) {
			tokEnd := scan
			for tokEnd < len(hint) && isHintSubcommandByte(hint[tokEnd]) {
				tokEnd++
			}
			if tokEnd == scan {
				break
			}
			if tokEnd < len(hint) && isHintWordByte(hint[tokEnd]) {
				break
			}
			child := ChildCommandByName(cur, hint[scan:tokEnd])
			if child == nil {
				break
			}
			matched = append(matched, child.Name())
			cur = child
			insertAt = tokEnd
			if tokEnd < len(hint) && hint[tokEnd] == ' ' {
				scan = tokEnd + 1
			} else {
				break
			}
		}
		cmdPath := strings.Join(matched, " ")
		if len(matched) == 0 || !cur.Runnable() || daemonHintExcludedCommand(cmdPath) {
			out.WriteString(hint[pos : start+len("kata ")])
			pos = start + len("kata ")
			continue
		}
		var quote byte
		if start > 0 && (hint[start-1] == '`' || hint[start-1] == '"' || hint[start-1] == '\'') {
			quote = hint[start-1]
		}
		if hintSpanHasDaemonFlag(hint[insertAt:], quote) {
			out.WriteString(hint[pos:insertAt])
			pos = insertAt
			continue
		}
		out.WriteString(hint[pos:insertAt])
		out.WriteString(flags)
		changed = true
		pos = insertAt
	}
}

func daemonHintExcludedCommand(path string) bool {
	if path == "daemon" || strings.HasPrefix(path, "daemon ") {
		return true
	}
	switch path {
	case "doctor", "docbank setup", "federation enable", "federation join":
		return true
	default:
		return false
	}
}

func isHintSubcommandByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-'
}

func isHintWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == ':'
}

func hintSpanHasDaemonFlag(rest string, quote byte) bool {
	span := rest
	if quote != 0 {
		if idx := strings.IndexByte(rest, quote); idx >= 0 {
			span = rest[:idx]
		}
	} else {
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case '\n', '\r', ',', ';', ')', '`', '"', '\'':
				span = rest[:i]
				i = len(rest)
			case '.':
				if i+1 == len(rest) || rest[i+1] == ' ' || rest[i+1] == '\n' || rest[i+1] == '\r' {
					span = rest[:i]
					i = len(rest)
				}
			}
		}
		if idx := strings.Index(span, " kata "); idx >= 0 {
			span = span[:idx]
		}
	}
	return hasFlagToken(span, "--daemon") || hasFlagToken(span, "--workspace")
}

func hasFlagToken(span, flag string) bool {
	for pos := 0; pos < len(span); {
		rel := strings.Index(span[pos:], flag)
		if rel < 0 {
			return false
		}
		start := pos + rel
		end := start + len(flag)
		beforeOK := start == 0 || span[start-1] == ' ' || span[start-1] == '\t'
		afterOK := end == len(span) || span[end] == ' ' || span[end] == '\t' || span[end] == '='
		if beforeOK && afterOK {
			return true
		}
		pos = end
	}
	return false
}

// RetryCommandWithScope pins resolved flags for commands run from another workspace.
// The daemon is pinned too; see daemonScope. The exception is a command that
// keeps --all, which Kata refuses together with --workspace: when only a folder
// could pin the daemon, that command must run from the folder.
func RetryCommandWithScope(cmd *cobra.Command, command string, set, keep []string, overrides map[string]string, args []string) (agenthook.Commands, error) {
	scope := daemonScope()
	if all, _ := cmd.Flags().GetBool("all"); all && slices.Contains(keep, "all") {
		delete(scope, "workspace")
	}
	maps.Copy(scope, overrides)
	parts := append([]string{command}, set...)
	for _, name := range slices.Concat([]string{"daemon", "project", "workspace", "format", "json", "agent", "quiet"}, keep) {
		if value := scope[name]; value != "" {
			parts = append(parts, "--"+name, value)
			continue
		}
		f := cmd.Flags().Lookup(name)
		if f == nil || !f.Changed {
			continue
		}
		values := []string{f.Value.String()}
		if slice, ok := f.Value.(pflag.SliceValue); ok {
			values = slice.GetSlice()
		}
		for _, value := range values {
			if f.Value.Type() == "stringSlice" {
				if value == "" {
					parts = append(parts, "--"+name, `""`)
					continue
				}
				var field strings.Builder
				w := csv.NewWriter(&field)
				_ = w.Write([]string{value}) // strings.Builder writes cannot fail.
				w.Flush()
				value = strings.TrimSuffix(field.String(), "\n")
			}
			if f.Value.Type() != "bool" {
				parts = append(parts, "--"+name, value)
			} else if value == "true" {
				parts = append(parts, "--"+name)
			}
		}
	}
	if len(args) > 0 {
		parts = append(parts, "--")
		parts = append(parts, args...)
	}
	return agenthook.BuildCommand("kata", parts...)
}
