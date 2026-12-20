package config

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	maxGitPointerFileBytes = 4096
	maxGitConfigFileBytes  = 1 << 20
)

// readGitRemote returns the URL of "origin" (or the first remote listed by
// `git remote` when no origin exists). Returns ("", nil) if no remotes.
//
// Because gitRunner isolates git from system and global config, ordinary
// repositories only depend on their local .git/config (or worktree common
// config). Parsing that file directly avoids spawning git subprocesses on
// every workspace-scoped CLI call, while any include, insteadOf, worktree
// config, or unusual syntax falls back to gitRunner.
func readGitRemote(ctx context.Context, gitRoot string) (string, error) {
	return readGitRemoteWithPolicy(ctx, gitRoot, false)
}

func readGitRemoteWithPolicy(ctx context.Context, gitRoot string, requireAlias bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if remote, ok, err := readGitRemoteFromConfig(gitRoot, requireAlias); ok || err != nil {
		return remote, err
	}
	return readGitRemoteViaGit(ctx, gitRoot, requireAlias)
}

func readGitRemoteViaGit(ctx context.Context, gitRoot string, requireAlias bool) (string, error) {
	rawRemotes, err := gitRunner.Output(ctx, gitRoot, "remote")
	if err != nil {
		return "", fmt.Errorf("git remote: %w", err)
	}
	var remotes []string
	for line := range strings.SplitSeq(string(rawRemotes), "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			remotes = append(remotes, name)
		}
	}
	if len(remotes) == 0 {
		return "", nil
	}
	target := "origin"
	if !slices.Contains(remotes, "origin") {
		if err := validateRemoteSelection(requireAlias, len(remotes)); err != nil {
			return "", err
		}
		target = remotes[0]
	}
	out, err := gitRunner.Output(ctx, gitRoot, "remote", "get-url", target)
	if err != nil {
		return "", fmt.Errorf("git remote get-url %s: %w", target, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func validateRemoteSelection(requireAlias bool, count int) error {
	if requireAlias && count > 1 {
		return fmt.Errorf("multiple git remotes without origin; cannot select a workspace alias")
	}
	return nil
}

func readGitRemoteFromConfig(gitRoot string, requireAlias bool) (string, bool, error) {
	gitDir, commonDir, ok := resolveGitConfigDirs(gitRoot)
	if !ok {
		return "", false, nil
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		return "", false, nil
	}
	if _, err := os.Stat(filepath.Join(gitDir, "config.worktree")); !errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	for _, legacy := range []string{"remotes", "branches"} {
		entries, err := os.ReadDir(filepath.Join(commonDir, legacy))
		if err == nil && len(entries) > 0 {
			return "", false, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
	}
	configPath := filepath.Join(commonDir, "config")
	info, err := os.Stat(configPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitConfigFileBytes {
		return "", false, nil
	}
	data, err := os.ReadFile(configPath) //nolint:gosec // G304: workspace-discovered .git/config inside gitRoot.
	if err != nil {
		return "", false, nil
	}
	return parseGitConfigRemote(data, requireAlias)
}

func resolveGitConfigDirs(gitRoot string) (gitDir, commonDir string, ok bool) {
	dotGit := filepath.Join(gitRoot, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", "", false
	}
	if info.IsDir() {
		return dotGit, dotGit, true
	}
	if !info.Mode().IsRegular() || info.Size() > maxGitPointerFileBytes {
		return "", "", false
	}
	raw, err := os.ReadFile(dotGit) //nolint:gosec // G304: workspace-discovered .git pointer file.
	if err != nil {
		return "", "", false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	target, hasPrefix := strings.CutPrefix(line, "gitdir:")
	if !hasPrefix {
		return "", "", false
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitRoot, target)
	}
	gitDir = filepath.Clean(target)
	commonPath := filepath.Join(gitDir, "commondir")
	commonInfo, err := os.Stat(commonPath) //nolint:gosec // G703: worktree commondir pointer inside discovered gitDir.
	if errors.Is(err, os.ErrNotExist) {
		return gitDir, gitDir, true
	}
	if err != nil || !commonInfo.Mode().IsRegular() || commonInfo.Size() > maxGitPointerFileBytes {
		return "", "", false
	}
	commonRaw, err := os.ReadFile(commonPath) //nolint:gosec // G304: worktree commondir pointer inside gitDir.
	if err != nil {
		return "", "", false
	}
	commonTarget := strings.TrimSpace(string(commonRaw))
	if commonTarget == "" {
		return "", "", false
	}
	if !filepath.IsAbs(commonTarget) {
		commonTarget = filepath.Join(gitDir, commonTarget)
	}
	return gitDir, filepath.Clean(commonTarget), true
}

func parseGitConfigRemote(data []byte, requireAlias bool) (string, bool, error) {
	// Git strips a leading UTF-8 BOM from config files before parsing.
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 16*1024), maxGitConfigFileBytes)

	var (
		inRemote     bool
		inExtensions bool
		remoteName   string
		remoteOrder  []string
		remoteSeen   = make(map[string]bool)
		remoteURLs   = make(map[string]string)
	)

	for scanner.Scan() {
		rawLine := strings.TrimSuffix(scanner.Text(), "\r")
		if strings.HasSuffix(rawLine, `\`) {
			return "", false, nil
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			section, subsection, hasSub, ok := parseGitSectionHeader(line)
			if !ok {
				return "", false, nil
			}
			switch section {
			case "include", "includeif", "url":
				return "", false, nil
			}
			inExtensions = section == "extensions" && !hasSub
			inRemote = section == "remote" && hasSub && subsection != ""
			remoteName = subsection
			if inRemote && !remoteSeen[remoteName] {
				remoteSeen[remoteName] = true
				remoteOrder = append(remoteOrder, remoteName)
			}
			continue
		}
		key, val, hasEq := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if inExtensions && key == "worktreeconfig" {
			return "", false, nil
		}
		if !inRemote || key != "url" {
			continue
		}
		if !hasEq {
			return "", false, nil
		}
		val = strings.TrimSpace(val)
		if val == "" || strings.ContainsAny(val, "\"\\#;") {
			return "", false, nil
		}
		if _, duplicate := remoteURLs[remoteName]; duplicate {
			return "", false, nil
		}
		remoteURLs[remoteName] = val
	}
	if err := scanner.Err(); err != nil {
		return "", false, nil
	}
	if len(remoteOrder) == 0 {
		return "", true, nil
	}
	target := "origin"
	if !remoteSeen["origin"] {
		if err := validateRemoteSelection(requireAlias, len(remoteOrder)); err != nil {
			return "", true, err
		}
		slices.Sort(remoteOrder)
		target = remoteOrder[0]
	}
	url, ok := remoteURLs[target]
	if !ok {
		return "", false, nil
	}
	return url, true, nil
}

func parseGitSectionHeader(line string) (section, subsection string, hasSub, ok bool) {
	closeIdx := strings.IndexByte(line, ']')
	if closeIdx <= 1 {
		return "", "", false, false
	}
	rest := strings.TrimSpace(line[closeIdx+1:])
	if rest != "" && rest[0] != '#' && rest[0] != ';' {
		return "", "", false, false
	}
	inner := strings.TrimSpace(line[1:closeIdx])
	if inner == "" || strings.ContainsRune(inner, '\\') {
		return "", "", false, false
	}
	if quoteIdx := strings.IndexByte(inner, '"'); quoteIdx >= 0 {
		sec := strings.TrimSpace(inner[:quoteIdx])
		subPart := inner[quoteIdx:]
		if len(subPart) < 2 || subPart[len(subPart)-1] != '"' {
			return "", "", false, false
		}
		sub := subPart[1 : len(subPart)-1]
		if sec == "" || strings.ContainsAny(sec, ". \t\"") || strings.ContainsRune(sub, '"') {
			return "", "", false, false
		}
		return strings.ToLower(sec), sub, true, true
	}
	if strings.ContainsAny(inner, ". \t") {
		return "", "", false, false
	}
	return strings.ToLower(inner), "", false, true
}
