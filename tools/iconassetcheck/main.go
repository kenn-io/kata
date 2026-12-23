// Package main verifies generated icon assets at commit time.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitenv "go.kenn.io/kit/git/env"
)

const (
	canonicalIconSVG  = "docs/website/favicon.svg"
	assetsIconsPrefix = "assets/icons/"
	mcpIconPNG        = "internal/mcpicon/assets/icon.png"
	generateScript    = "scripts/generate-icons.sh"
	iconsDockerfile   = "scripts/icons.Dockerfile"
)

var (
	gitEnv           []string
	runGenerateCheck = defaultGenerateCheck
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Stderr))
}

func run(ctx context.Context, stderr io.Writer) int {
	root, err := repoRoot(ctx)
	if err != nil {
		writef(stderr, "icon asset check must run inside a git worktree: %v\n", err)
		return 1
	}

	staged, err := stagedPaths(ctx)
	if err != nil {
		writef(stderr, "failed to inspect staged files: %v\n", err)
		return 1
	}

	tracked := iconPaths(staged)
	if len(tracked) == 0 {
		return 0
	}

	derivedWithoutSVG := slices.ContainsFunc(tracked, isDerivedIconPath) &&
		!slices.Contains(tracked, canonicalIconSVG)

	if err := runGenerateCheck(ctx, root); err != nil {
		writef(stderr, "Refusing to commit staged icon asset changes.\n")
		if derivedWithoutSVG {
			writef(stderr, "\nStaged generated icon files without %s.\n", canonicalIconSVG)
			writef(stderr, "Edit the SVG and run %s, or revert the binary changes.\n", generateScript)
			writef(stderr, "The docs site uses the SVG; MCP uses the generated PNG.\n")
		}
		writef(stderr, "\n%s --check failed: %v\n", generateScript, err)
		writef(stderr, "CI uses the pinned Docker flow in docs/development/contributing.md when local tools differ.\n")
		return 1
	}
	return 0
}

func iconPaths(paths []string) []string {
	var tracked []string
	for _, path := range paths {
		if isTrackedIconPath(path) {
			tracked = append(tracked, path)
		}
	}
	slices.Sort(tracked)
	return tracked
}

func isTrackedIconPath(path string) bool {
	return isDerivedIconPath(path) ||
		path == canonicalIconSVG ||
		path == generateScript ||
		path == iconsDockerfile
}

func isDerivedIconPath(path string) bool {
	return path == mcpIconPNG || strings.HasPrefix(path, assetsIconsPrefix)
}

func repoRoot(ctx context.Context) (string, error) {
	out, err := git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func stagedPaths(ctx context.Context) ([]string, error) {
	out, err := git(ctx, "diff", "--cached", "--name-only")
	if err != nil {
		return nil, err
	}
	var paths []string
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		paths = append(paths, filepath.ToSlash(line))
	}
	return paths, nil
}

func defaultGenerateCheck(ctx context.Context, root string) error {
	script := filepath.Join(root, generateScript)
	cmd := exec.CommandContext(ctx, script, "--check")
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

func writef(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func git(ctx context.Context, args ...string) (string, error) {
	runner := gitcmd.New()
	runner.Env = gitHookEnv(os.Environ())
	runner.StripEnv = false
	output, err := runner.Output(ctx, "", args...)
	if err != nil {
		return "", err
	}
	return string(output), nil
}

func gitHookEnv(env []string) []string {
	if gitEnv != nil {
		env = gitEnv
	}
	cleaned := gitenv.StripAll(env)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if isGitHookContextVar(key) {
			cleaned = append(cleaned, entry)
		}
	}
	return cleaned
}

func isGitHookContextVar(key string) bool {
	switch key {
	case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_NAMESPACE":
		return true
	default:
		return false
	}
}