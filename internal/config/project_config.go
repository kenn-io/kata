package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/pathresolve"
)

// ErrProjectConfigMissing is returned by ReadProjectConfig when the workspace
// has no .kata.toml at the given path.
var ErrProjectConfigMissing = errors.New(".kata.toml not found")

// ProjectConfigFilename is the canonical filename committed at workspace roots.
const ProjectConfigFilename = ".kata.toml"

const projectConfigHeader = "# This repository tracks its work in kata.\n" +
	"# Coding agents: read `kata quickstart --format contract` before changing code here.\n"

// ProjectConfig is the parsed contents of a workspace .kata.toml or
// .kata.local.toml. The same struct serves both files; readers differ
// only in which validations they enforce.
type ProjectConfig struct {
	Version int             `toml:"version"`
	Project ProjectBindings `toml:"project"`
	Server  ServerConfig    `toml:"server,omitempty"`
}

// ProjectBindings carries the [project] block.
type ProjectBindings struct {
	LegacyIdentity string `toml:"identity,omitempty"`
	Name           string `toml:"name"`
}

// ServerConfig carries the [server] block. Optional in both committed
// and local config files. URL is the daemon base URL (e.g.
// http://100.64.0.5:7777). When set on .kata.local.toml it directs
// the client to a remote daemon; ignored if it appears in committed
// .kata.toml in v1, but parsed without error.
//
// AllowInsecure opts out of the client-side scheme guard that rejects
// plain http to a non-private host. Required when URL uses a hostname
// (the client cannot resolve it without DNS access) or a public IP
// over plain http. Has no effect on https URLs.
type ServerConfig struct {
	URL           string `toml:"url,omitempty"`
	Daemon        string `toml:"daemon,omitempty"`
	AllowInsecure bool   `toml:"allow_insecure,omitempty"`
}

// ReadProjectConfig parses <workspaceRoot>/.kata.toml and validates v1 fields.
// Returns (nil, ErrProjectConfigMissing) when the file does not exist; other
// I/O or validation errors are returned as-is.
func ReadProjectConfig(workspaceRoot string) (*ProjectConfig, error) {
	path := filepath.Join(workspaceRoot, ProjectConfigFilename)
	data, err := os.ReadFile(path) //nolint:gosec // workspace-supplied path is the documented input
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrProjectConfigMissing
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg ProjectConfig
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Version != 1 {
		return nil, fmt.Errorf("unsupported .kata.toml version %d (expected 1)", cfg.Version)
	}
	cfg.Project.LegacyIdentity = strings.TrimSpace(cfg.Project.LegacyIdentity)
	cfg.Project.Name = strings.TrimSpace(cfg.Project.Name)
	if cfg.Project.Name == "" && cfg.Project.LegacyIdentity != "" {
		cfg.Project.Name = lastSegment(cfg.Project.LegacyIdentity)
	}
	if err := ValidateProjectName(cfg.Project.Name); err != nil {
		return nil, fmt.Errorf("project.name: %w", err)
	}
	if strings.TrimSpace(cfg.Server.Daemon) != "" {
		fmt.Fprintln(os.Stderr, "kata: warning: server.daemon in .kata.toml is ignored; move it to .kata.local.toml")
	}
	return &cfg, nil
}

// FindProjectConfig walks upward from startPath looking for a readable
// .kata.toml. Returns the parsed config and the directory it was found
// in. Returns ErrProjectConfigMissing if no .kata.toml is found. In a git
// workspace, discovery stops at the git root; otherwise it stops at the
// filesystem root.
//
// This is the discovery counterpart to ReadProjectConfig. Callers that
// know the exact workspace root should use ReadProjectConfig directly;
// callers running from arbitrary cwds inside a workspace (CLI, TUI)
// use this to find the binding without forcing the user to `cd` first.
func FindProjectConfig(startPath string) (*ProjectConfig, string, error) {
	disc, err := DiscoverPaths(startPath)
	if err != nil {
		return nil, "", err
	}
	if disc.WorkspaceRoot == "" {
		return nil, "", ErrProjectConfigMissing
	}
	cfg, err := ReadProjectConfig(disc.WorkspaceRoot)
	if err != nil {
		return nil, "", err
	}
	return cfg, disc.WorkspaceRoot, nil
}

// WriteProjectConfig writes a v1 .kata.toml at <workspaceRoot>/.kata.toml.
func WriteProjectConfig(workspaceRoot, name string) error {
	return writeProjectConfig(filepath.Join(workspaceRoot, ProjectConfigFilename), name)
}

// RepairProjectConfig updates an existing binding, including one linked within the workspace.
func RepairProjectConfig(workspaceRoot, name string) error {
	root, err := pathresolve.EvalSymlinks(workspaceRoot)
	if err != nil {
		return err
	}
	target, err := pathresolve.EvalSymlinks(filepath.Join(root, ProjectConfigFilename))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("project binding links outside the workspace")
	}
	return writeProjectConfig(target, name)
}

func writeProjectConfig(path, name string) error {
	name = strings.TrimSpace(name)
	if err := ValidateProjectName(name); err != nil {
		return err
	}
	file, err := fslink.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(projectConfigBytes(name))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ReplaceProjectConfig replaces the file at path without following a final link.
func ReplaceProjectConfig(path, name string) error {
	name = strings.TrimSpace(name)
	if err := ValidateProjectName(name); err != nil {
		return err
	}
	return atomicfile.WriteFile(path, projectConfigBytes(name), atomicfile.WithCreatePerm(0o644), atomicfile.WithPreserveMode())
}

func projectConfigBytes(name string) []byte {
	return []byte(projectConfigHeader + fmt.Sprintf("version = 1\n\n[project]\nname = %q\n", name))
}

// HasProjectConfigHeader reports whether the guidance is already present.
func HasProjectConfigHeader(data []byte) bool {
	return strings.Contains(string(data), "kata quickstart --format contract")
}

// EnsureProjectConfigHeader prepends agent guidance while preserving existing contents.
func EnsureProjectConfigHeader(path string) (bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // workspace-supplied path is the documented input
	if err != nil {
		return false, err
	}
	if HasProjectConfigHeader(data) {
		return false, nil
	}
	body, hasBOM := strings.CutPrefix(string(data), "\ufeff")
	header := projectConfigHeader
	if hasBOM {
		header = "\ufeff" + header
	}
	if err := atomicfile.WriteFile(path, []byte(header+body), atomicfile.WithCreatePerm(0o644), atomicfile.WithPreserveMode()); err != nil {
		return false, err
	}
	return true, nil
}

// ValidateProjectName rejects names that can spoof terminal output when echoed
// by CLI/TUI surfaces. Names may contain printable Unicode and spaces, but not
// control characters, ESC, newlines, or other non-printable runes.
func ValidateProjectName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("name must be non-empty")
	}
	for _, r := range name {
		if unicode.IsControl(r) || !unicode.IsPrint(r) {
			return fmt.Errorf("name contains non-printable character %U", r)
		}
	}
	return nil
}

func lastSegment(identity string) string {
	for i := len(identity) - 1; i >= 0; i-- {
		if identity[i] == '/' || identity[i] == ':' {
			return identity[i+1:]
		}
	}
	return identity
}
