package setupcmd

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
)

// NewAgentContractHookCmd emits Codex's SessionStart envelope without requiring
// a stdin payload. The canonical contract remains in agent_contract.go.
func NewAgentContractHookCmd() *cobra.Command {
	var source, ownershipMarker string
	cmd := &cobra.Command{
		Use:   "agent-contract-hook",
		Short: "Emit the agent contract as Codex SessionStart context",
		Long: "Emit the built-in agent contract as a Codex SessionStart response.\n" +
			"Outside a kata workspace (no .kata.toml) the context is empty.\n\n" +
			"--source selects a local UTF-8 prompt file that replaces the entire contract.\n" +
			"The reserved source kata-agent-contract-hook keeps the built-in contract; use ./kata-agent-contract-hook for a file with that name.\n" +
			"Relative paths stay within the current directory; parent traversal and symlink escapes fail.\n" +
			"Absolute paths use the specified file; a missing file uses the built-in contract.\n" +
			"An empty file supplies an intentionally empty prompt. Stdin is ignored.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("ownership-marker") && !isAgentHookOwnershipArg(contractHook, "--ownership-marker", ownershipMarker) {
				return agentHookUsage("invalid Kata hook ownership marker")
			}
			text, err := readAgentContractSource(source, cmd.Flags().Changed("source"))
			if err != nil {
				return err
			}
			response := struct {
				HookSpecificOutput struct {
					HookEventName     string `json:"hookEventName"`
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}{}
			response.HookSpecificOutput.HookEventName = "SessionStart"
			response.HookSpecificOutput.AdditionalContext = contractForDir(cli.Flags.Workspace, text)
			return json.MarshalWrite(cmd.OutOrStdout(), response)
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "local UTF-8 prompt file (missing file uses built-in contract)")
	cmd.Flags().StringVar(&ownershipMarker, "ownership-marker", "", "")
	_ = cmd.Flags().MarkHidden("ownership-marker")
	return cmd
}

// contractForDir returns text when dir is inside a kata workspace and ""
// otherwise. A workspace is a .kata.toml ancestor found by the discovery rules
// project resolution uses. User-scope hooks run in every session, so this keeps
// agents in unrelated directories from being told to track their work in kata.
func contractForDir(dir, text string) string {
	if dir == "" {
		dir = "."
	}
	disc, err := config.DiscoverPaths(dir)
	if err != nil || disc.WorkspaceRoot == "" {
		return ""
	}
	return text
}

// contractPayloadDir returns the session directory named by a native hook
// payload, or "" when the payload names none.
func contractPayloadDir(data []byte) string {
	var payload struct {
		CWD            string   `json:"cwd"`
		WorkspaceRoots []string `json:"workspace_roots"`
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	for _, dirs := range [][]string{{payload.CWD}, payload.WorkspaceRoots, payload.WorkspacePaths} {
		if len(dirs) > 0 && dirs[0] != "" {
			return dirs[0]
		}
	}
	return ""
}

func readAgentContractSource(path string, specified bool) (string, error) {
	// The literal marker belongs to released hook registrations. A prompt
	// file with that name remains selectable through ./kata-agent-contract-hook.
	if !specified || path == legacyAgentContractHookSource {
		return agentguide.Contract, nil
	}
	if path == "" {
		return "", agentHookUsage("--source requires a nonempty local file path")
	}
	var (
		file *os.File
		err  error
	)
	if filepath.IsAbs(path) {
		var info os.FileInfo
		info, err = os.Stat(path) //nolint:gosec // G304: absolute paths are explicit local files selected with --source.
		if err == nil && !info.Mode().IsRegular() {
			return "", &cli.Error{
				Message:  fmt.Sprintf("prompt source %q must be a regular UTF-8 text file", path),
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
		if err == nil {
			file, err = os.Open(path) //nolint:gosec // G304: absolute paths are explicit local files selected with --source.
		}
	} else {
		root, rootErr := os.OpenRoot(".")
		if rootErr != nil {
			return "", fmt.Errorf("open prompt source %q: %w", path, rootErr)
		}
		defer func() { _ = root.Close() }()
		var info os.FileInfo
		info, err = root.Stat(path)
		if err == nil && !info.Mode().IsRegular() {
			return "", &cli.Error{
				Message:  fmt.Sprintf("prompt source %q must be a regular UTF-8 text file", path),
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
		if err == nil {
			file, err = root.Open(path)
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return agentguide.Contract, nil
	}
	if err != nil {
		return "", fmt.Errorf("open prompt source %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect prompt source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", &cli.Error{
			Message:  fmt.Sprintf("prompt source %q must be a regular UTF-8 text file", path),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	content, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf("read prompt source %q: %w", path, err)
	}
	if !utf8.Valid(content) {
		return "", &cli.Error{
			Message:  fmt.Sprintf("prompt source %q is not valid UTF-8", path),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return string(content), nil
}
