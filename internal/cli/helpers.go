package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/spf13/cobra"
	gitcmd "go.kenn.io/kit/git/cmd"

	"go.kenn.io/kata/internal/textsafe"
)

// Exit codes per spec §4.7.
const (
	ExitOK            = 0
	ExitInternal      = 1
	ExitUsage         = 2
	ExitValidation    = 3
	ExitNotFound      = 4
	ExitConflict      = 5
	ExitConfirm       = 6
	ExitDaemonUnavail = 7
	// Exit code 8 is ExitWaitTimeout in internal/cli/issuecmd/wait.go.
	ExitAuth = 9
)

// BodySources is the parsed --body / --body-file / --body-stdin trio. The
// *Set fields capture explicit flag presence (via cmd.Flags().Changed) so
// `--body ""` is treated as a deliberate empty body rather than absent. Stdin
// is its own bool, so presence is implicit.
type BodySources struct {
	Body    string
	BodySet bool
	File    string
	FileSet bool
	Stdin   bool
}

// RegisterDryRunFlags adds --dry-run and its hidden alias --dry.
// Check every occurrence while parsing so a later false cannot undo a preview.
func RegisterDryRunFlags(cmd *cobra.Command, dryRun *bool, description string) {
	var seen bool
	set := func(raw string) error {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return err
		}
		if seen && *dryRun != value {
			return errors.New("flag conflict: all occurrences of --dry-run and --dry must agree")
		}
		*dryRun, seen = value, true
		return nil
	}
	registerDryRunFlag(cmd, "dry-run", description, set)
	registerDryRunFlag(cmd, "dry", "alias for --dry-run", set)
	_ = cmd.Flags().MarkHidden("dry")
}

type dryRunValue func(string) error

func (v dryRunValue) Set(s string) error { return v(s) }
func (dryRunValue) String() string       { return "" }
func (dryRunValue) Type() string         { return "bool" }
func (dryRunValue) IsBoolFlag() bool     { return true }

func registerDryRunFlag(cmd *cobra.Command, name, description string, set func(string) error) {
	flag := cmd.Flags().VarPF(dryRunValue(set), name, "", description)
	flag.NoOptDefVal = "true"
}

// gitUserFn is a function signature for ResolveActor's git fallback so tests
// can inject a stub instead of touching the real `git config user.name`.
type gitUserFn func(context.Context) (string, error)

// maxBodyFileBytes matches the daemon's 1 MiB request body limit so oversized
// --body-file / --body-stdin inputs fail fast with a validation error naming
// the input source rather than hitting a generic transport/internal error.
const maxBodyFileBytes = 1 << 20

// ResolveBody returns text from at most one source. It returns an empty string
// for an empty source or no source, and an error if reading a source fails.
func ResolveBody(b BodySources, stdin io.Reader) (string, error) {
	count := 0
	if b.BodySet {
		count++
	}
	if b.FileSet {
		count++
	}
	if b.Stdin {
		count++
	}
	if count > 1 {
		return "", &Error{Message: "must pass exactly one of --body, --body-file, --body-stdin", Kind: KindUsage, ExitCode: ExitUsage}
	}
	switch {
	case b.BodySet:
		if !utf8.ValidString(b.Body) {
			return "", invalidUTF8Error("--body")
		}
		return b.Body, nil
	case b.FileSet:
		//nolint:gosec // user-supplied path is the whole point of --body-file
		f, err := os.Open(b.File)
		if err != nil {
			return "", &Error{Message: fmt.Sprintf("read %s: %v", b.File, err), Kind: KindValidation, ExitCode: ExitValidation}
		}
		defer func() { _ = f.Close() }()
		bs, err := io.ReadAll(io.LimitReader(f, maxBodyFileBytes+1))
		if err != nil {
			return "", &Error{Message: fmt.Sprintf("read %s: %v", b.File, err), Kind: KindValidation, ExitCode: ExitValidation}
		}
		if len(bs) > maxBodyFileBytes {
			return "", &Error{
				Message:  fmt.Sprintf("body file %q exceeds %d bytes", b.File, maxBodyFileBytes),
				Kind:     KindValidation,
				ExitCode: ExitValidation,
			}
		}
		return decodeBody(b.File, bs)
	case b.Stdin:
		if stdin == nil {
			stdin = os.Stdin
		}
		bs, err := io.ReadAll(io.LimitReader(stdin, maxBodyFileBytes+1))
		if err != nil {
			return "", &Error{Message: fmt.Sprintf("read stdin: %v", err), Kind: KindValidation, ExitCode: ExitValidation}
		}
		if len(bs) > maxBodyFileBytes {
			return "", &Error{
				Message:  fmt.Sprintf("stdin body exceeds %d bytes", maxBodyFileBytes),
				Kind:     KindValidation,
				ExitCode: ExitValidation,
			}
		}
		return decodeBody("stdin", bs)
	default:
		return "", nil
	}
}

func invalidUTF8Error(source string) *Error {
	return &Error{
		Message:  fmt.Sprintf("%s is not valid UTF-8; convert it to UTF-8 and try again", source),
		Kind:     KindValidation,
		ExitCode: ExitValidation,
	}
}

func decodeBody(source string, data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", invalidUTF8Error(source)
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	return strings.TrimRight(text, "\n"), nil
}

// ResolveActor implements precedence
// flag > KATA_AUTHOR > $USER > git user.name > "anonymous".
// Returns (actor, source) where source is one of
// "flag"|"env"|"user"|"git"|"fallback".
//
// $USER takes precedence over `git config user.name` because login names
// (e.g. "wesm") read more cleanly as event actors and owner tokens than
// display names with spaces (e.g. "Wes McKinney"). Git user.name remains
// in the chain as a final fallback for environments where $USER is unset
// (some sandboxes / cron jobs) but git is configured.
func ResolveActor(ctx context.Context, flag string, gitUser gitUserFn) (string, string) {
	if flag != "" {
		return flag, "flag"
	}
	if v := os.Getenv("KATA_AUTHOR"); v != "" {
		return v, "env"
	}
	if v := os.Getenv("USER"); v != "" {
		return v, "user"
	}
	if gitUser == nil {
		gitUser = readGitUserName
	}
	if name, _ := gitUser(ctx); name != "" {
		return name, "git"
	}
	return "anonymous", "fallback"
}

func readGitUserName(ctx context.Context) (string, error) {
	runner := gitcmd.New()
	runner.NullGlobalConfig = false
	runner.NoSystemConfig = false
	out, err := runner.Output(ctx, "", "config", "user.name")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// EmitJSON marshals v as a JSON object, splices in "kata_api_version":1 as
// the first key, and writes the result followed by a trailing newline.
//
// The top-level value MUST marshal to a JSON object; non-object payloads
// (scalars, arrays, nil) are rejected. The caller must also not include a
// "kata_api_version" key in v: this helper owns that slot, and silently
// merging a caller-supplied version would let a future struct field strip the
// version stamp on the wire (spec §5.1).
func EmitJSON(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	if len(payload) < 2 || payload[0] != '{' || payload[len(payload)-1] != '}' {
		return fmt.Errorf("emitJSON: top-level value must be a JSON object, got %T", v)
	}
	// Decode keys structurally — the JSON decoder unescapes \uXXXX sequences,
	// so "kata_api_version" is caught the same as a literal
	// "kata_api_version". A raw bytes.Contains check would miss the escaped
	// form and let the splice produce a duplicate key downstream.
	var keys map[string]jsontext.Value
	if err := json.Unmarshal(payload, &keys); err != nil {
		return fmt.Errorf("emitJSON: payload must be a JSON object: %w", err)
	}
	if _, taken := keys["kata_api_version"]; taken {
		return errors.New(`emitJSON: payload must not include "kata_api_version" key`)
	}

	var buf bytes.Buffer
	buf.WriteString(`{"kata_api_version":1`)
	if len(payload) > 2 { // anything other than "{}"
		buf.WriteByte(',')
		buf.Write(payload[1 : len(payload)-1])
	}
	buf.WriteString("}\n")
	_, err = io.WriteString(w, JSONForDisplay(w, CurrentOutputMode(), buf.String()))
	return err
}

// JSONForDisplay returns the JSON text to write to w. JSON escapes ESC but not
// the C1 controls or invisible characters, so when a command prints JSON to a
// terminal without --json, those are written as \u escapes. They occur only
// inside JSON strings, so every parser still reads the exact text. Output for
// --json, a pipe or a file is unchanged.
func JSONForDisplay(w io.Writer, mode OutputMode, text string) string {
	if _, terminal := OutputTerminal(w); !terminal || mode == OutputJSON {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if !textsafe.IsUnsafeTerminalRune(r) {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.AppendRune(nil, r) {
			fmt.Fprintf(&b, `\u%04x`, unit)
		}
	}
	return b.String()
}
