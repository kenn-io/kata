package tui

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/testenv"
)

func TestCaptureDocsScreenshotsAgainstLiveDaemons(t *testing.T) {
	ctx := t.Context()
	const hubAuthValue = "demo-hub-auth-value"

	hubEnv := testenv.New(t, testenv.WithAuthToken(hubAuthValue))
	hubHTTP, err := clientpkg.NewHTTPClientForResolved(ctx, clientpkg.ResolvedDaemon{
		Source:        clientpkg.DaemonSourceInjected,
		BaseURL:       hubEnv.URL,
		AllowInsecure: true,
		Token:         hubAuthValue,
	}, clientpkg.Opts{})
	require.NoError(t, err)
	hubClient := NewClient(hubEnv.URL, hubHTTP)
	_, err = hubClient.EnsureProject(ctx, "demo-hub-project", "demo-operator")
	require.NoError(t, err)

	spokeEnv := testenv.New(t)
	spokeClient := NewClient(spokeEnv.URL, spokeEnv.HTTP)
	spokeProject, err := spokeClient.EnsureProject(ctx, "demo-spoke-project", "demo-operator")
	require.NoError(t, err)

	ownerOp := "demo-operator"
	ownerRev := "demo-reviewer"
	parentResp, err := spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
		Title:  "ship federation TUI enrollment",
		Actor:  "demo-operator",
		Owner:  &ownerOp,
		Labels: []string{"federation"},
	})
	require.NoError(t, err)
	parent := parentResp.Issue
	require.NotNil(t, parent)

	_, err = spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
		Title:  "show selected spoke project everywhere",
		Actor:  "demo-operator",
		Owner:  &ownerOp,
		Labels: []string{"tui"},
		Links:  []CreateInitialLinkBody{{Type: "parent", ToRef: parent.UID}},
	})
	require.NoError(t, err)
	_, err = spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
		Title:  "review remote daemon catalog config",
		Actor:  "demo-operator",
		Owner:  &ownerRev,
		Labels: []string{"operations"},
	})
	require.NoError(t, err)
	p0 := int64(0)
	_, err = spokeClient.SetPriority(ctx, spokeProject.ID, parent.UID, &p0, "demo-operator")
	require.NoError(t, err)

	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(workspace, ".kata.toml"),
		[]byte("project = \"demo-spoke-project\"\n"),
		0o600,
	))

	configTOML := fmt.Sprintf(`active_daemon = "demo-spoke"

[[daemon]]
name = "demo-spoke"
url = %q
allow_insecure = true

[[daemon]]
name = "demo-hub"
url = %q
token_env = "KATA_DEMO_HUB_AUTH"
allow_insecure = true
`, spokeEnv.URL, hubEnv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(spokeEnv.Home, "config.toml"), []byte(configTOML), 0o600))

	t.Setenv("KATA_HOME", spokeEnv.Home)
	t.Setenv("KATA_DB", filepath.Join(spokeEnv.Home, "kata.db"))
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_DAEMON", "")
	t.Setenv("KATA_PROJECT", "")
	t.Setenv("KATA_WORKSPACE", "")
	t.Setenv("KATA_AUTHOR", "demo-operator")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DEMO_HUB_AUTH", hubAuthValue)
	t.Setenv("NO_COLOR", "")
	t.Setenv("KATA_COLOR_MODE", "dark")

	parsedHubURL, err := url.Parse(hubEnv.URL)
	require.NoError(t, err)

	frames, err := CaptureDocsScreenshots(ctx, DocsCaptureOptions{
		Workspace:       workspace,
		ProjectName:     "demo-spoke-project",
		InitialIssueRef: parent.ShortID,
		HubDaemonName:   "demo-hub",
		HubAuthority:    parsedHubURL.Host,
		Width:           120,
		Height:          30,
	})
	require.NoError(t, err)

	expectedOrder := []string{
		"tui/hero",
		"federation-tui/list",
		"federation-tui/select-hub",
		"federation-tui/select-hub-project",
		"federation-tui/preview",
		"federation-tui/result",
	}
	gotNames := make([]string, 0, len(frames))
	byName := make(map[string]string, len(frames))
	for _, f := range frames {
		gotNames = append(gotNames, f.Name)
		byName[f.Name] = f.ANSI

		lines := strings.Split(strings.TrimSuffix(f.ANSI, "\n"), "\n")
		assert.Len(t, lines, 30, "frame %s must match 30-row viewport height", f.Name)
		for i, line := range lines {
			assert.LessOrEqual(t, ansi.StringWidth(line), 120, "frame %s line %d exceeds 120 columns", f.Name, i+1)
		}
		assert.NotContains(t, f.ANSI, parsedHubURL.Host, "frame %s leaked ephemeral hub authority", f.Name)
		assert.False(t, docsCaptureULIDPattern.MatchString(f.ANSI), "frame %s leaked a raw ULID", f.Name)
	}
	assert.Equal(t, expectedOrder, gotNames)

	heroPlain := stripANSI(byName["tui/hero"])
	assert.Contains(t, heroPlain, "ship federation TUI enrollment")
	assert.Contains(t, heroPlain, "show selected spoke project everywhere")
	assert.Contains(t, heroPlain, "review remote daemon catalog config")
	assert.Contains(t, heroPlain, "demo-spoke-project")

	listPlain := stripANSI(byName["federation-tui/list"])
	assert.Contains(t, listPlain, "demo-spoke-project")
	assert.Contains(t, listPlain, normalizedDocsULID)

	selectHubPlain := stripANSI(byName["federation-tui/select-hub"])
	assert.Contains(t, selectHubPlain, normalizedDocsHubAuthority)
	assert.Contains(t, selectHubPlain, "demo-hub")

	selectHubProjectPlain := stripANSI(byName["federation-tui/select-hub-project"])
	assert.Contains(t, selectHubProjectPlain, "demo-hub-project")
	assert.Contains(t, selectHubProjectPlain, normalizedDocsHubAuthority)

	previewPlain := stripANSI(byName["federation-tui/preview"])
	assert.Contains(t, previewPlain, "demo-spoke-project")
	assert.Contains(t, previewPlain, normalizedDocsHubAuthority)

	resultPlain := stripANSI(byName["federation-tui/result"])
	assert.Contains(t, resultPlain, "adopted")
	assert.Contains(t, resultPlain, "demo-operator")
	assert.Contains(t, resultPlain, normalizedDocsHubAuthority)
	assert.Contains(t, resultPlain, normalizedDocsULID)

	// Verify the enrollment actually persisted on the spoke daemon.
	status, err := spokeClient.FederationStatus(ctx)
	require.NoError(t, err)
	require.Len(t, status.Statuses, 1)
	assert.Equal(t, "demo-spoke-project", status.Statuses[0].ProjectName)
	assert.Equal(t, "spoke", status.Statuses[0].Role)
}

func TestCaptureDocsScreenshotsIsDeterministicAcrossRuns(t *testing.T) {
	ctx := t.Context()

	captureOnce := func(t *testing.T, buildVersion string) []DocsCaptureFrame {
		t.Helper()
		const hubAuthValue = "demo-hub-auth-value"

		savedVersion := kataVersion
		kataVersion = buildVersion
		t.Cleanup(func() { kataVersion = savedVersion })

		hubEnv := testenv.New(t, testenv.WithAuthToken(hubAuthValue))
		hubHTTP, err := clientpkg.NewHTTPClientForResolved(ctx, clientpkg.ResolvedDaemon{
			Source:        clientpkg.DaemonSourceInjected,
			BaseURL:       hubEnv.URL,
			AllowInsecure: true,
			Token:         hubAuthValue,
		}, clientpkg.Opts{})
		require.NoError(t, err)
		hubClient := NewClient(hubEnv.URL, hubHTTP)
		_, err = hubClient.EnsureProject(ctx, "demo-hub-project", "demo-operator")
		require.NoError(t, err)

		spokeEnv := testenv.New(t)
		spokeClient := NewClient(spokeEnv.URL, spokeEnv.HTTP)
		spokeProject, err := spokeClient.EnsureProject(ctx, "demo-spoke-project", "demo-operator")
		require.NoError(t, err)

		ownerOp := "demo-operator"
		ownerRev := "demo-reviewer"
		parentResp, err := spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
			Title:  "ship federation TUI enrollment",
			Actor:  "demo-operator",
			Owner:  &ownerOp,
			Labels: []string{"federation"},
		})
		require.NoError(t, err)
		parent := parentResp.Issue
		require.NotNil(t, parent)

		_, err = spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
			Title:  "show selected spoke project everywhere",
			Actor:  "demo-operator",
			Owner:  &ownerOp,
			Labels: []string{"tui"},
			Links:  []CreateInitialLinkBody{{Type: "parent", ToRef: parent.UID}},
		})
		require.NoError(t, err)
		_, err = spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
			Title:  "review remote daemon catalog config",
			Actor:  "demo-operator",
			Owner:  &ownerRev,
			Labels: []string{"operations"},
		})
		require.NoError(t, err)
		p0 := int64(0)
		_, err = spokeClient.SetPriority(ctx, spokeProject.ID, parent.UID, &p0, "demo-operator")
		require.NoError(t, err)

		workspace := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(workspace, ".kata.toml"),
			[]byte("project = \"demo-spoke-project\"\n"),
			0o600,
		))
		configTOML := fmt.Sprintf(`active_daemon = "demo-spoke"

[[daemon]]
name = "demo-spoke"
url = %q
allow_insecure = true

[[daemon]]
name = "demo-hub"
url = %q
token_env = "KATA_DEMO_HUB_AUTH"
allow_insecure = true
`, spokeEnv.URL, hubEnv.URL)
		require.NoError(t, os.WriteFile(filepath.Join(spokeEnv.Home, "config.toml"), []byte(configTOML), 0o600))

		t.Setenv("KATA_HOME", spokeEnv.Home)
		t.Setenv("KATA_DB", filepath.Join(spokeEnv.Home, "kata.db"))
		t.Setenv("KATA_DSN", "")
		t.Setenv("KATA_DAEMON", "")
		t.Setenv("KATA_PROJECT", "")
		t.Setenv("KATA_WORKSPACE", "")
		t.Setenv("KATA_AUTHOR", "demo-operator")
		t.Setenv("KATA_AUTH_TOKEN", "")
		t.Setenv("KATA_AUTH_TOKEN_FILE", "")
		t.Setenv("KATA_SERVER", "")
		t.Setenv("KATA_DEMO_HUB_AUTH", hubAuthValue)
		t.Setenv("NO_COLOR", "")
		t.Setenv("KATA_COLOR_MODE", "dark")

		parsedHubURL, err := url.Parse(hubEnv.URL)
		require.NoError(t, err)
		parsedSpokeURL, err := url.Parse(spokeEnv.URL)
		require.NoError(t, err)

		frames, err := CaptureDocsScreenshots(ctx, DocsCaptureOptions{
			Workspace:       workspace,
			ProjectName:     "demo-spoke-project",
			InitialIssueRef: parent.ShortID,
			HubDaemonName:   "demo-hub",
			HubAuthority:    parsedHubURL.Host,
			SpokeAuthority:  parsedSpokeURL.Host,
			Width:           120,
			Height:          30,
		})
		require.NoError(t, err)
		return frames
	}

	first := captureOnce(t, "v0.99.0-rc1")
	second := captureOnce(t, "v0.99.1-dirty")
	require.Equal(t, first, second)

	heroPlain := stripANSI(first[0].ANSI)
	assert.Contains(t, heroPlain, "#k001")
	assert.Contains(t, heroPlain, "#k002")
	assert.Contains(t, heroPlain, "#k003")
	assert.Contains(t, heroPlain, "0s ago")
	assert.NotContains(t, heroPlain, "v0.99.0-rc1")
}

func TestCaptureDocsScreenshotsFailsClearlyWhenHubMissing(t *testing.T) {
	ctx := t.Context()
	spokeEnv := testenv.New(t)
	spokeClient := NewClient(spokeEnv.URL, spokeEnv.HTTP)
	spokeProject, err := spokeClient.EnsureProject(ctx, "demo-spoke-project", "demo-operator")
	require.NoError(t, err)
	parentResp, err := spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
		Title: "parent issue",
		Actor: "demo-operator",
	})
	require.NoError(t, err)
	parent := parentResp.Issue
	require.NotNil(t, parent)
	_, err = spokeClient.CreateIssue(ctx, spokeProject.ID, CreateIssueBody{
		Title: "child issue",
		Actor: "demo-operator",
		Links: []CreateInitialLinkBody{{Type: "parent", ToRef: parent.UID}},
	})
	require.NoError(t, err)

	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(workspace, ".kata.toml"),
		[]byte("project = \"demo-spoke-project\"\n"),
		0o600,
	))
	configTOML := fmt.Sprintf(`active_daemon = "demo-spoke"

[[daemon]]
name = "demo-spoke"
url = %q
allow_insecure = true
`, spokeEnv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(spokeEnv.Home, "config.toml"), []byte(configTOML), 0o600))

	t.Setenv("KATA_HOME", spokeEnv.Home)
	t.Setenv("KATA_DB", filepath.Join(spokeEnv.Home, "kata.db"))
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_DAEMON", "")
	t.Setenv("KATA_PROJECT", "")
	t.Setenv("KATA_WORKSPACE", "")
	t.Setenv("KATA_AUTHOR", "demo-operator")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	t.Setenv("KATA_SERVER", "")

	_, err = CaptureDocsScreenshots(ctx, DocsCaptureOptions{
		Workspace:       workspace,
		ProjectName:     "demo-spoke-project",
		InitialIssueRef: parent.ShortID,
		HubDaemonName:   "missing-hub",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `hub daemon "missing-hub" not found`)
}
