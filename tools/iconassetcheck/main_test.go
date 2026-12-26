package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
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
	stageFiles(t, "README.md")

	assertStagedPaths(t, "README.md")

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
	assert.Empty(t, stderr.String())
}

func TestPassesWhenCanonicalSVGStagedAlone(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, canonicalIconSVG, "<svg xmlns=\"http://www.w3.org/2000/svg\">updated</svg>")
	stageFiles(t, canonicalIconSVG)

	assertStagedPaths(t, canonicalIconSVG)

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestPassesWhenFixingSymlinkToExactWithGenerated(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t, "../../../missing.svg")
	t.Chdir(repo)

	stageGitSymlink(t, repo, docsIconSymlink, expectedDocsIconLinkTarget)
	gitCommand(t, "checkout", "--", docsIconSymlink)
	writeFile(t, repo, mcpIconPNG, "fix symlink target png\n")
	stageFiles(t, docsIconSymlink, mcpIconPNG)

	assertStagedPaths(t, docsIconSymlink, mcpIconPNG)

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestRejectsNonExactSymlinkTargetWhenStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	stageGitSymlink(t, repo, docsIconSymlink, "../../../../docs/website/favicon.svg")
	gitCommand(t, "checkout", "--", docsIconSymlink)
	stageFiles(t, docsIconSymlink)

	assertStagedPaths(t, docsIconSymlink)

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	assert.Contains(t, stderr.String(), docsIconSymlink)
}

func TestPassesWhenAssetsIconsReadmeStagedAlone(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, filepath.Join("assets/icons", "README.md"), "updated docs\n")
	stageFiles(t, "assets/icons/README.md")

	assertStagedPaths(t, "assets/icons/README.md")

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestRejectsGeneratedWithoutCanonicalOrGenerator(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, mcpIconPNG, "updated png bytes\n")
	stageFiles(t, mcpIconPNG)

	assertStagedPaths(t, mcpIconPNG)

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	assert.Contains(t, stderr.String(), canonicalIconSVG)
	assert.Contains(t, stderr.String(), generateScript)
}

func TestPassesWhenCanonicalSVGAndGeneratedStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, canonicalIconSVG, "<svg>paired canonical</svg>")
	writeFile(t, repo, mcpIconPNG, "paired png bytes\n")
	stageFiles(t, canonicalIconSVG, mcpIconPNG)

	assertStagedPaths(t, canonicalIconSVG, mcpIconPNG)

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestPassesWhenGeneratorAndGeneratedStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, mcpIconPNG, "generator paired png\n")
	writeFile(t, repo, generateScript, "#!/bin/sh\necho updated generator\n")
	require.NoError(t, os.Chmod(filepath.Join(repo, generateScript), 0o750))
	stageFiles(t, mcpIconPNG, generateScript)

	assertStagedPaths(t, mcpIconPNG, generateScript)

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestPassesWhenDockerfileAndGeneratedStaged(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	writeFile(t, repo, mcpIconPNG, "docker paired png\n")
	writeFile(t, repo, iconsDockerfile, "FROM scratch\n")
	stageFiles(t, mcpIconPNG, iconsDockerfile)

	assertStagedPaths(t, mcpIconPNG, iconsDockerfile)

	var stderr bytes.Buffer
	assert.Zero(t, run(t.Context(), &stderr))
}

func TestRejectsSymlinkReplacement(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	stageGitIndexFile(t, repo, docsIconSymlink, "100644", "<svg/>")

	assertStagedPaths(t, docsIconSymlink)

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	assert.Contains(t, stderr.String(), docsIconSymlink)
	assert.Contains(t, stderr.String(), "symlink")
}

func TestRejectsRetargetedSymlinkWithGenerated(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	stageGitSymlink(t, repo, docsIconSymlink, "../../../missing.svg")
	gitCommand(t, "checkout", "--", docsIconSymlink)
	writeFile(t, repo, mcpIconPNG, "retarget png\n")
	stageFiles(t, docsIconSymlink, mcpIconPNG)

	assertStagedPaths(t, docsIconSymlink, mcpIconPNG)

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	assert.Contains(t, stderr.String(), docsIconSymlink)
}

func TestRejectsRenamedGeneratedIconWithoutCanonical(t *testing.T) {
	isolateGitEnvironment(t)
	repo := initIconRepo(t)
	t.Chdir(repo)

	gitCommand(t, "mv", "assets/icons/favicon.ico", "assets/icons/renamed.ico")

	assertStagedPaths(t, "assets/icons/favicon.ico", "assets/icons/renamed.ico")

	var stderr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), &stderr))
	assert.Contains(t, stderr.String(), canonicalIconSVG)
}

func TestCanonicalSymlinkTargetValid(t *testing.T) {
	assert.True(t, canonicalSymlinkTargetValid(expectedDocsIconLinkTarget))
	assert.False(t, canonicalSymlinkTargetValid(expectedDocsIconLinkTarget+" "))
	assert.False(t, canonicalSymlinkTargetValid(expectedDocsIconLinkTarget+"\n"))
	assert.False(t, canonicalSymlinkTargetValid(expectedDocsIconLinkTarget+"/"))
	assert.False(t, canonicalSymlinkTargetValid("../../../../docs/website/favicon.svg"))
	assert.False(t, canonicalSymlinkTargetValid("../../../missing.svg"))
	assert.False(t, canonicalSymlinkTargetValid(""))
}

func initIconRepo(t *testing.T, symlinkTargets ...string) string {
	t.Helper()

	symlinkTarget := expectedDocsIconLinkTarget
	if len(symlinkTargets) > 0 {
		symlinkTarget = symlinkTargets[0]
	}

	repo := t.TempDir()
	writeFile(t, repo, canonicalIconSVG, "<svg/>")
	writeFile(t, repo, mcpIconPNG, "png\n")
	writeFile(t, repo, "assets/icons/favicon.ico", "ico\n")
	writeFile(t, repo, "assets/icons/apple-touch-icon.png", "png\n")
	writeFile(t, repo, generateScript, "#!/bin/sh\nexit 0\n")
	require.NoError(t, os.Chmod(filepath.Join(repo, generateScript), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, filepath.Dir(docsIconSymlink)), 0o750))

	gitCommandIn(t, repo, "init", "-q", "-b", "main")
	gitCommandIn(t, repo, "config", "user.email", "kata-fixture@example.invalid")
	gitCommandIn(t, repo, "config", "user.name", "Test")
	gitCommandIn(t, repo, "add", ".")
	stageGitSymlink(t, repo, docsIconSymlink, symlinkTarget)
	gitCommandIn(t, repo, "checkout", "--", docsIconSymlink)
	gitCommandIn(t, repo, "commit", "-qm", "init")
	return repo
}

func stageFiles(t *testing.T, paths ...string) {
	t.Helper()
	gitCommand(t, append([]string{"add"}, paths...)...)
}

func assertStagedPaths(t *testing.T, want ...string) {
	t.Helper()

	out, err := gitBytes(t.Context(), "diff", "--cached", "--name-only", "-z", "--no-renames")
	require.NoError(t, err)
	var staged []string
	for part := range bytesSplitSeq(bytesTrimSuffixByte(out, 0), 0) {
		if len(part) == 0 {
			continue
		}
		staged = append(staged, string(part))
	}
	assert.ElementsMatch(t, want, staged)
}

func stageGitSymlink(t *testing.T, repo, path, target string) {
	t.Helper()
	stageGitIndexFile(t, repo, path, "120000", target)
}

func stageGitIndexFile(t *testing.T, repo, path, mode, content string) {
	t.Helper()

	hash := gitHashObject(t, repo, content)
	gitCommandIn(t, repo, "update-index", "--add", "--cacheinfo", mode+","+hash+","+path)
}

func gitHashObject(t *testing.T, repo, content string) string {
	t.Helper()

	runner := gitcmd.New().WithConfig("core.hooksPath", os.DevNull)
	runner.Env = cleanGitEnv(os.Environ())
	runner.StripEnv = false
	output, _, err := runner.Run(t.Context(), repo, strings.NewReader(content), "hash-object", "-w", "--stdin")
	require.NoError(t, err, string(output))
	return strings.TrimSpace(string(output))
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
