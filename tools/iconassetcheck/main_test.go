package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitenv "go.kenn.io/kit/git/env"
)

func TestSkipsWhenNoIconPathsStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, "README.md", "other\n")
	gitCommand(t, "add", "README.md")

	checks := 0
	restore := stubGenerateCheck(t, func(context.Context, string) error {
		checks++
		return nil
	})

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
	restore()
	assert.Zero(t, checks)
}

func TestRunsCheckWhenCanonicalSVGStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, canonicalIconSVG, "<svg xmlns=\"http://www.w3.org/2000/svg\"/>")
	gitCommand(t, "add", canonicalIconSVG)

	checks := 0
	restore := stubGenerateCheck(t, func(context.Context, string) error {
		checks++
		return nil
	})

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
	restore()
	assert.Equal(t, 1, checks)
}

func TestBlocksDerivedWithoutCanonicalSVGWhenCheckFails(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, mcpIconPNG, "bad\n")
	gitCommand(t, "add", mcpIconPNG)

	restore := stubGenerateCheck(t, func(context.Context, string) error {
		return assert.AnError
	})

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	restore()
	assert.Contains(t, stderr.String(), "Staged generated icon files without docs/website/favicon.svg")
	assert.Contains(t, stderr.String(), canonicalIconSVG)
}

func initIconRepo(t *testing.T) string {
	t.Helper()

	repo := t.TempDir()
	writeFile(t, repo, canonicalIconSVG, "<svg/>")
	writeFile(t, repo, mcpIconPNG, "png\n")
	writeFile(t, repo, filepath.Join(assetsIconsPrefix, "favicon.ico"), "ico\n")
	writeFile(t, repo, generateScript, "#!/bin/sh\nexit 0\n")
	require.NoError(t, os.Chmod(filepath.Join(repo, generateScript), 0o750))

	gitCommandIn(t, repo, "init", "-q", "-b", "main")
	gitCommandIn(t, repo, "config", "user.email", "kata-fixture@example.invalid")
	gitCommandIn(t, repo, "config", "user.name", "Test")
	gitCommandIn(t, repo, "add", ".")
	gitCommandIn(t, repo, "commit", "-qm", "init")
	return repo
}

func stubGenerateCheck(t *testing.T, fn func(context.Context, string) error) func() {
	t.Helper()
	original := runGenerateCheck
	runGenerateCheck = fn
	return func() {
		runGenerateCheck = original
	}
}

func writeFile(t *testing.T, repo, path, content string) {
	t.Helper()

	fullPath := filepath.Join(repo, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o750))
	require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o600))
}

func gitCommand(t *testing.T, args ...string) {
	t.Helper()
	gitCommandIn(t, "", args...)
}

func gitCommandIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	gitCommandInWithEnv(t, dir, cleanGitEnv(os.Environ()), args...)
}

func gitCommandInWithEnv(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()

	runner := gitcmd.New().WithConfig("core.hooksPath", os.DevNull)
	runner.Env = env
	runner.StripEnv = false
	output, _, err := runner.Run(t.Context(), dir, nil, args...)
	require.NoError(t, err, string(output))
}

func isolateGitEnvironment(t *testing.T) {
	t.Helper()

	originalGitEnv := gitEnv
	gitEnv = cleanGitEnv(os.Environ())
	t.Cleanup(func() {
		gitEnv = originalGitEnv
	})
}

func cleanGitEnv(env []string) []string {
	return gitenv.StripAll(env)
}