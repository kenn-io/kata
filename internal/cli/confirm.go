package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// ResolveConfirm returns the X-Kata-Confirm value the daemon expects:
//   - if --confirm was passed, use it as-is (the daemon validates exact match);
//   - otherwise, if stdin is a TTY, prompt with `prompt` and require the exact
//     expected confirmation string;
//   - otherwise, exit 6 confirm_required.
func ResolveConfirm(cmd *cobra.Command, flagVal, expected, prompt string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if !IsTTY(os.Stdin) {
		return "", &Error{
			Message: "no TTY: pass --confirm \"" + expected + "\" to proceed noninteractively",
			Code:    "confirm_required",
			Kind:    KindConfirm, ExitCode: ExitConfirm,
		}
	}
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), prompt); err != nil {
		return "", err
	}
	r := bufio.NewReader(cmd.InOrStdin())
	//nolint:errcheck // ReadString returns the data read up to EOF; an EOF here
	// just means the user closed stdin, which we treat as an empty mismatch.
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(line)
	if line != expected {
		return "", &Error{
			Message: "confirmation input did not match",
			Code:    "confirm_mismatch",
			Kind:    KindConfirm, ExitCode: ExitConfirm,
		}
	}
	return expected, nil
}

// ResponseBodyReadError marks a response that was cut off after its headers
// arrived, when a mutating request may already have committed.
type ResponseBodyReadError struct{ err error }

func (e *ResponseBodyReadError) Error() string {
	return "read response body: " + e.err.Error()
}

func (e *ResponseBodyReadError) Unwrap() error { return e.err }

// ResolveYesNo prompts for a yes/no confirmation on a TTY and accepts y/yes
// (case-insensitive). Without a TTY it returns confirm_required, mirroring
// ResolveConfirm so noninteractive callers must pass --yes.
func ResolveYesNo(cmd *cobra.Command, prompt string) error {
	if !IsTTY(os.Stdin) {
		return &Error{
			Message:  "no TTY: pass --yes to proceed noninteractively",
			Code:     "confirm_required",
			Kind:     KindConfirm,
			ExitCode: ExitConfirm,
		}
	}
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), prompt); err != nil {
		return err
	}
	r := bufio.NewReader(cmd.InOrStdin())
	//nolint:errcheck // EOF here means stdin closed; treat as a "no".
	line, _ := r.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	default:
		return &Error{
			Message:  "leave cancelled",
			Code:     "confirm_mismatch",
			Kind:     KindConfirm,
			ExitCode: ExitConfirm,
		}
	}
}

// ShellQuote quotes s for a POSIX shell when it needs quotes.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("-_./:=,", r) {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
