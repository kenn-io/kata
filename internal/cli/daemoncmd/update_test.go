package daemoncmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/selfupdate"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

type fakeUpdateClient struct {
	checks       []selfupdate.CheckOptions
	checkResults []*selfupdate.Info
	checkErr     error
	installed    []*selfupdate.Info
	installErr   error
	install      func(selfupdate.InstallOptions) error
}

func (f *fakeUpdateClient) Check(_ context.Context, opts selfupdate.CheckOptions) (*selfupdate.Info, error) {
	f.checks = append(f.checks, opts)
	if f.checkErr != nil {
		return nil, f.checkErr
	}
	if len(f.checkResults) == 0 {
		return nil, nil
	}
	info := f.checkResults[0]
	f.checkResults = f.checkResults[1:]
	return info, nil
}

func (f *fakeUpdateClient) Install(_ context.Context, info *selfupdate.Info, opts selfupdate.InstallOptions) error {
	f.installed = append(f.installed, info)
	if f.install != nil {
		return f.install(opts)
	}
	return f.installErr
}

func stubUpdateClient(t *testing.T, client updateClient) {
	t.Helper()
	clitest.SetupKataEnv(t)
	orig := newSelfUpdateClient
	newSelfUpdateClient = func(string) (updateClient, error) {
		return client, nil
	}
	t.Cleanup(func() { newSelfUpdateClient = orig })
}

func TestUpdate_KeepsInstalledKataWhenNewOneCannotStart(t *testing.T) {
	name := "kata"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	broken := []byte("not a program")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(broken))}))
	_, err := tw.Write(broken)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive.Bytes())
	}))
	t.Cleanup(server.Close)

	client := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.1.0", LatestVersion: "v0.2.0",
		AssetName:   "kata.tar.gz",
		DownloadURL: server.URL + "/kata.tar.gz",
		Checksum:    fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())),
	}}}
	stubUpdateClient(t, client)
	installed := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(installed, []byte("working kata"), 0o700)) //nolint:gosec // G306: stands for an executable.
	stubDaemonExecutable(t, func() (string, error) { return installed, nil })
	client.install = func(opts selfupdate.InstallOptions) error {
		return selfupdate.Client{
			BinaryName:             "kata",
			HTTPClient:             server.Client(),
			AllowUnsignedChecksums: true,
		}.Install(t.Context(), client.installed[0], opts)
	}

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "update", "--yes")

	cliErr := clitest.RequireCLIError(t, err, cli.ExitInternal)
	assert.Contains(t, cliErr.Message, "install update: ")
	assert.Contains(t, cliErr.Message, "new binary")
	got, err := os.ReadFile(installed) //nolint:gosec // G304: path created by this test.
	require.NoError(t, err)
	assert.Equal(t, "working kata", string(got))
}

func TestUpdate_IsWiredOnRoot(t *testing.T) {
	clitest.ResetFlags(t)
	root := clitest.NewRootCmd()
	_, _, err := root.Find([]string{"update"})
	require.NoError(t, err)
}

func TestUpdateInstall_PackageManagedBuildFailsBeforeClientConstruction(t *testing.T) {
	tests := []struct {
		name         string
		distribution string
		want         string
	}{
		{name: "homebrew", distribution: "homebrew", want: "brew upgrade kata"},
		{name: "deb", distribution: "deb", want: ".deb package"},
		{name: "rpm", distribution: "rpm", want: ".rpm package"},
		{name: "third party", distribution: "nixpkgs", want: `"nixpkgs"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.StubDistribution(t, tt.distribution)
			constructed := false
			orig := newSelfUpdateClient
			newSelfUpdateClient = func(string) (updateClient, error) {
				constructed = true
				return nil, errors.New("client must not be constructed")
			}
			t.Cleanup(func() { newSelfUpdateClient = orig })

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--yes")

			ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
			assert.Equal(t, cli.KindUsage, ce.Kind)
			assert.Contains(t, ce.Message, tt.want)
			assert.False(t, constructed)
		})
	}
}

func TestUpdateInstall_PackageManagedFormsFailBeforeClientConstruction(t *testing.T) {
	forms := [][]string{
		{"update"},
		{"update", "--yes"},
		{"update", "--force"},
	}
	for _, args := range forms {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.StubDistribution(t, "homebrew")
			constructed := false
			orig := newSelfUpdateClient
			newSelfUpdateClient = func(string) (updateClient, error) {
				constructed = true
				return nil, errors.New("client must not be constructed")
			}
			t.Cleanup(func() { newSelfUpdateClient = orig })

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)

			ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
			assert.Equal(t, cli.KindUsage, ce.Kind)
			assert.False(t, constructed)
		})
	}
}

func TestUpdateCheck_PackageManagedFlagCombinationsRemainReadOnly(t *testing.T) {
	forms := [][]string{
		{"update", "--check", "--yes"},
		{"update", "--check", "--force"},
	}
	for _, args := range forms {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
			clitest.StubDistribution(t, "homebrew")
			fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
				CurrentVersion: "v0.4.0",
				LatestVersion:  "v0.5.0",
			}}}
			stubUpdateClient(t, fake)

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)

			require.NoError(t, err)
			assert.Len(t, fake.checks, 1)
			assert.Empty(t, fake.installed)
		})
	}
}

func TestUpdateCheck_HumanUpToDate(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.5.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "kata is up to date (v0.5.0)\n", stdout)
	assert.Len(t, fake.checks, 1)
	assert.False(t, fake.checks[0].Force)
	assert.Empty(t, fake.installed)
}

func TestUpdateCheck_HumanUpdateAvailable(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
		AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "update available: v0.4.0 -> v0.5.0\n", stdout)
	assert.Empty(t, fake.installed)
}

func TestUpdateCheck_HomebrewHumanUpdateAvailable(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	clitest.StubDistribution(t, "homebrew")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "update available: v0.4.0 -> v0.5.0\n\nHomebrew manages this installation. Try 'brew upgrade kata' when the update is packaged; the formula may trail GitHub releases.\n", stdout)
	assert.Empty(t, fake.installed)
}

func TestUpdateCheck_DevBuildForcesFreshCheckAndShowsOfficialRelease(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.5.0-9-gcf994f5", "cf994f5", "2026-06-24T15:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.5.0-9-gcf994f5",
		LatestVersion:  "v0.6.0",
		AssetName:      "kata_0.6.0_linux_amd64.tar.gz",
		IsDevBuild:     true,
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "dev build: v0.5.0-9-gcf994f5\nlatest official release: v0.6.0\nUse 'kata update --force' to install the latest official release.\n", stdout)
	require.Len(t, fake.checks, 1)
	assert.True(t, fake.checks[0].Force)
	assert.Empty(t, fake.installed)
}

func TestUpdateCheck_JSONOutput(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
		AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
		IsDevBuild:     true,
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--json", "update", "--check")

	require.NoError(t, err)
	var got struct {
		KataAPIVersion       int    `json:"kata_api_version"`
		CurrentVersion       string `json:"current_version"`
		LatestVersion        string `json:"latest_version"`
		UpdateAvailable      bool   `json:"update_available"`
		AssetName            string `json:"asset_name"`
		IsDevBuild           bool   `json:"is_dev_build"`
		Distribution         string `json:"distribution"`
		PackageReleaseMayLag bool   `json:"package_release_may_lag"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "v0.4.0", got.CurrentVersion)
	assert.Equal(t, "v0.5.0", got.LatestVersion)
	assert.True(t, got.UpdateAvailable)
	assert.Equal(t, "kata_0.5.0_linux_amd64.tar.gz", got.AssetName)
	assert.True(t, got.IsDevBuild)
	assert.Empty(t, got.Distribution)
	assert.False(t, got.PackageReleaseMayLag)
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &fields))
	assert.NotContains(t, fields, "upgrade_hint")
}

func TestUpdateCheck_HomebrewJSONOutput(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	clitest.StubDistribution(t, "homebrew")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--json", "update", "--check")

	require.NoError(t, err)
	var got struct {
		Distribution         string `json:"distribution"`
		UpgradeHint          string `json:"upgrade_hint"`
		PackageReleaseMayLag bool   `json:"package_release_may_lag"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, "homebrew", got.Distribution)
	assert.Equal(t, "brew upgrade kata", got.UpgradeHint)
	assert.True(t, got.PackageReleaseMayLag)
}

func TestUpdateCheck_AgentOutput(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "OK update update_available=true current=v0.4.0 latest=v0.5.0 distribution=\"\" package_release_may_lag=false\n", stdout)
}

func TestUpdateCheck_HomebrewAgentOutput(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	clitest.StubDistribution(t, "homebrew")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "update", "--check")

	require.NoError(t, err)
	assert.Equal(t, "OK update update_available=true current=v0.4.0 latest=v0.5.0 distribution=homebrew upgrade_hint=\"brew upgrade kata\" package_release_may_lag=true\n", stdout)
}

func TestUpdateInstall_HumanShowsDownloadDetailsBeforeConfirmation(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
		DownloadURL:    "https://example.test/kata_0.5.0_linux_amd64.tar.gz",
		AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
		Size:           2048,
		Checksum:       "abc123checksum",
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, "n\n", "update")

	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Equal(t, "\nCurrent version: v0.4.0\nLatest version:  v0.5.0\n\nUpdate available.\n\nDownload:\n  URL:    https://example.test/kata_0.5.0_linux_amd64.tar.gz\n  Size:   2.0 KB\n  SHA256: abc123checksum\n\n", stdout)
	assert.Contains(t, stderr, "Install kata update v0.4.0 -> v0.5.0?")
	assert.Empty(t, fake.installed)
}

func TestUpdateInstall_DevBuildRequiresForce(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.5.0-9-gcf994f5", "cf994f5", "2026-06-24T15:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.5.0-9-gcf994f5",
		LatestVersion:  "v0.6.0",
		DownloadURL:    "https://example.test/kata_0.6.0_linux_amd64.tar.gz",
		AssetName:      "kata_0.6.0_linux_amd64.tar.gz",
		Size:           4096,
		Checksum:       "def456checksum",
		IsDevBuild:     true,
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "update")

	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, "\nCurrent version: v0.5.0-9-gcf994f5\nLatest version:  v0.6.0\n\nYou're running a dev build. Latest official release available.\n\nDownload:\n  URL:    https://example.test/kata_0.6.0_linux_amd64.tar.gz\n  Size:   4.0 KB\n  SHA256: def456checksum\n\nUse 'kata update --force' to install the latest official release.\n", stdout)
	require.Len(t, fake.checks, 1)
	assert.True(t, fake.checks[0].Force)
	assert.Empty(t, fake.installed)
}

func TestUpdateInstall_DevBuildForceInstalls(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.5.0-9-gcf994f5", "cf994f5", "2026-06-24T15:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.5.0-9-gcf994f5",
		LatestVersion:  "v0.6.0",
		AssetName:      "kata_0.6.0_linux_amd64.tar.gz",
		IsDevBuild:     true,
	}}}
	stubUpdateClient(t, fake)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--force", "--yes")

	require.NoError(t, err)
	assert.Equal(t, "installed kata v0.6.0\n", stdout)
	assert.Len(t, fake.installed, 1)
}

func TestUpdateInstall_RefetchesCachedInfoBeforeInstall(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	first := &selfupdate.Info{CurrentVersion: "v0.4.0", LatestVersion: "v0.5.0", AssetName: "kata_0.5.0_linux_amd64.tar.gz"}
	second := &selfupdate.Info{CurrentVersion: "v0.4.0", LatestVersion: "v0.5.0", AssetName: "kata_0.5.0_linux_amd64.tar.gz", DownloadURL: "https://example.test/kata"}
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{first, second}}
	stubUpdateClient(t, fake)

	origNeedsRefetch := updateInfoNeedsRefetch
	updateInfoNeedsRefetch = func(info *selfupdate.Info) bool { return info == first }
	t.Cleanup(func() { updateInfoNeedsRefetch = origNeedsRefetch })

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--yes")

	require.NoError(t, err)
	assert.Equal(t, "installed kata v0.5.0\n", stdout)
	require.Len(t, fake.checks, 2)
	assert.False(t, fake.checks[0].Force)
	assert.True(t, fake.checks[1].Force)
	assert.Equal(t, []*selfupdate.Info{second}, fake.installed)
}

func TestUpdateInstall_JSONRequiresConfirmation(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
		AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, "n\n", "--json", "update")

	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Install kata update v0.4.0 -> v0.5.0?")
	assert.Empty(t, fake.installed)
}

func TestUpdateInstall_JSONOutputAfterConfirmation(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
		AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, "y\n", "--json", "update")

	require.NoError(t, err)
	assert.Contains(t, stderr, "Install kata update v0.4.0 -> v0.5.0?")
	var got struct {
		KataAPIVersion  int    `json:"kata_api_version"`
		CurrentVersion  string `json:"current_version"`
		LatestVersion   string `json:"latest_version"`
		UpdateAvailable bool   `json:"update_available"`
		Installed       bool   `json:"installed"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "v0.4.0", got.CurrentVersion)
	assert.Equal(t, "v0.5.0", got.LatestVersion)
	assert.True(t, got.UpdateAvailable)
	assert.True(t, got.Installed)
	assert.Len(t, fake.installed, 1)
}

func TestUpdateInstall_AgentOutputAfterYes(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "update", "--yes")

	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, "OK update installed=true current=v0.4.0 latest=v0.5.0\n", stdout)
}

func TestUpdateInstall_OfficialKennDistributionInstalls(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	clitest.StubDistribution(t, "kenn")
	fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
		CurrentVersion: "v0.4.0",
		LatestVersion:  "v0.5.0",
	}}}
	stubUpdateClient(t, fake)

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "update", "--yes")

	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, "OK update installed=true current=v0.4.0 latest=v0.5.0\n", stdout)
	assert.Len(t, fake.installed, 1)
}

func TestUpdateCheck_OfficialKennDistributionHasNoPackageGuidance(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "human", args: []string{"update", "--check"}, want: "update available: v0.4.0 -> v0.5.0\n"},
		{name: "agent", args: []string{"--agent", "update", "--check"}, want: "OK update update_available=true current=v0.4.0 latest=v0.5.0 distribution=\"\" package_release_may_lag=false\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
			clitest.StubDistribution(t, "kenn")
			fake := &fakeUpdateClient{checkResults: []*selfupdate.Info{{
				CurrentVersion: "v0.4.0",
				LatestVersion:  "v0.5.0",
			}}}
			stubUpdateClient(t, fake)

			stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), tt.args...)

			require.NoError(t, err)
			assert.Equal(t, tt.want, stdout)
		})
	}
}

func TestUpdateInstall_WrapsInstallError(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubVersionInfo(t, "v0.4.0", "abc1234", "2026-06-19T12:00:00Z")
	fake := &fakeUpdateClient{
		checkResults: []*selfupdate.Info{{
			CurrentVersion: "v0.4.0",
			LatestVersion:  "v0.5.0",
			AssetName:      "kata_0.5.0_linux_amd64.tar.gz",
		}},
		installErr: errors.New("permission denied"),
	}
	stubUpdateClient(t, fake)

	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "update", "--yes")

	ce := clitest.RequireCLIError(t, err, cli.ExitInternal)
	assert.Equal(t, cli.KindInternal, ce.Kind)
	assert.True(t, strings.HasPrefix(ce.Message, "install update: "))
	assert.Contains(t, ce.Message, "permission denied")
}

func TestUpdate_DefaultClientConfiguration(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)

	got := requireDefaultSelfUpdateClient(t, "v0.4.0")
	assert.Equal(t, "kenn-io", got.Owner)
	assert.Equal(t, "kata", got.Repo)
	assert.Equal(t, "kata", got.BinaryName)
	assert.Equal(t, "v0.4.0", got.CurrentVersion)
	assert.Equal(t, filepath.Join(home, "cache", "update"), got.CacheDir)
	assert.Empty(t, got.GitHubToken)
	assert.True(t, got.AllowUnsignedChecksums)
	assert.False(t, got.RequireSignature)
	assert.Empty(t, got.TrustedPublicKeys)
}

func TestUpdate_DefaultClientGitHubToken(t *testing.T) {
	tests := []struct {
		name        string
		ghToken     string
		githubToken string
		want        string
	}{
		{
			name:        "GH_TOKEN takes precedence",
			ghToken:     "gh-primary",
			githubToken: "github-fallback",
			want:        "gh-primary",
		},
		{
			name:        "GITHUB_TOKEN is fallback",
			githubToken: "github-fallback",
			want:        "github-fallback",
		},
		{
			name: "neither token is set",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			t.Setenv("KATA_HOME", t.TempDir())
			t.Setenv("GH_TOKEN", tt.ghToken)
			t.Setenv("GITHUB_TOKEN", tt.githubToken)

			got := requireDefaultSelfUpdateClient(t, "v0.4.0")

			assert.Equal(t, tt.want, got.GitHubToken)
		})
	}
}

func requireDefaultSelfUpdateClient(t *testing.T, current string) selfupdate.Client {
	t.Helper()
	client, err := newSelfUpdateClient(current)
	require.NoError(t, err)
	switch c := client.(type) {
	case selfupdate.Client:
		return c
	case *selfupdate.Client:
		return *c
	default:
		t.Fatalf("newSelfUpdateClient returned %T, want selfupdate.Client", client)
	}
	return selfupdate.Client{}
}
