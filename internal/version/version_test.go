//nolint:revive // var-naming flags `version` as stdlib-conflicting but no such stdlib package exists; matches the production package name.
package version

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func mockBuildInfo(t *testing.T, moduleVersion, revision, buildTime string, modified bool) {
	t.Helper()
	orig := readBuildInfo
	t.Cleanup(func() { readBuildInfo = orig })

	settings := []debug.BuildSetting{
		{Key: settingRevision, Value: revision},
	}
	if buildTime != "" {
		settings = append(settings, debug.BuildSetting{Key: settingBuildTime, Value: buildTime})
	}
	if modified {
		settings = append(settings, debug.BuildSetting{Key: settingModified, Value: "true"})
	}
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Version: moduleVersion}, Settings: settings}, true
	}
}

func TestVersionFromVCSPrefixesShortRevisionWithG(t *testing.T) {
	mockBuildInfo(t, "(devel)", "1697674abcdef", "", false)
	assert.Equal(t, "g1697674", versionFromVCS())
}

func TestVersionFromVCSPrefixesDirtyRevisionWithG(t *testing.T) {
	mockBuildInfo(t, "(devel)", "1697674abcdef", "", true)
	assert.Equal(t, "g1697674-dirty", versionFromVCS())
}

func TestVersionFromModuleBuildInfo(t *testing.T) {
	for _, tc := range []struct {
		name, moduleVersion, revision, want string
	}{
		{name: "release", moduleVersion: "v1.2.3", want: "v1.2.3"},
		{name: "prerelease", moduleVersion: "v1.2.3-rc.1", want: "v1.2.3-rc.1"},
		{name: "release with revision", moduleVersion: "v1.2.3", revision: "1697674abcdef", want: "g1697674"},
		{name: "pseudo-version", moduleVersion: "v1.2.4-0.20260101000000-1697674abcde", want: "dev"},
		{name: "development without revision", moduleVersion: "(devel)", want: "dev"},
		{name: "empty version", want: "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockBuildInfo(t, tc.moduleVersion, tc.revision, "", false)
			assert.Equal(t, tc.want, versionFromVCS())
		})
	}
}

func TestCommitReturnsShortRevisionFromBuildInfo(t *testing.T) {
	mockBuildInfo(t, "(devel)", "1697674abcdef0123456789", "", false)
	assert.Equal(t, "1697674", commitFromVCS())
}

func TestCommitReturnsUnknownWhenBuildInfoMissingRevision(t *testing.T) {
	mockBuildInfo(t, "v1.2.3", "", "", false)
	assert.Equal(t, "unknown", commitFromVCS())
}

func TestBuildDateReturnsVCSTime(t *testing.T) {
	mockBuildInfo(t, "(devel)", "1697674abcdef", "2026-02-10T01:00:19Z", false)
	assert.Equal(t, "2026-02-10T01:00:19Z", buildDateFromVCS())
}

func TestBuildDateReturnsUnknownWhenBuildInfoMissingTime(t *testing.T) {
	mockBuildInfo(t, "v1.2.3", "", "", false)
	assert.Equal(t, "unknown", buildDateFromVCS())
}

func TestInitFromBuildInfoReadsAtMostOnce(t *testing.T) {
	origRead := readBuildInfo
	origVersion, origCommit, origBuildDate := Version, Commit, BuildDate
	t.Cleanup(func() {
		readBuildInfo = origRead
		Version, Commit, BuildDate = origVersion, origCommit, origBuildDate
	})

	calls := 0
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		calls++
		return &debug.BuildInfo{
			Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{
				{Key: settingRevision, Value: "1697674abcdef"},
				{Key: settingBuildTime, Value: "2026-02-10T01:00:19Z"},
			},
		}, true
	}

	Version, Commit, BuildDate = defaultVersion, unknown, unknown
	initFromBuildInfo()
	assert.Equal(t, 1, calls)
	assert.Equal(t, "g1697674", Version)
	assert.Equal(t, "1697674", Commit)
	assert.Equal(t, "2026-02-10T01:00:19Z", BuildDate)

	// When all fields are already set (e.g. ldflags release builds), skip ReadBuildInfo completely.
	calls = 0
	Version, Commit, BuildDate = "v1.2.3", "1697674", "2026-02-10T01:00:19Z"
	initFromBuildInfo()
	assert.Equal(t, 0, calls)
}

func TestModuleBuildMigrationClassification(t *testing.T) {
	for _, tc := range []struct {
		moduleVersion string
		development   bool
	}{
		{"v0.18.0", false}, {"v0.19.0-rc.1", false},
		{"(devel)", true}, {"", true},
		{"v0.18.1-0.20261001000000-123456789abc", true},
	} {
		t.Run(tc.moduleVersion, func(t *testing.T) {
			originalReader, originalVersion := readBuildInfo, Version
			t.Cleanup(func() { readBuildInfo, Version = originalReader, originalVersion })
			readBuildInfo = func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{Main: debug.Module{Path: "go.kenn.io/kata", Version: tc.moduleVersion}}, true
			}
			Version = versionFromVCS()
			assert.Equal(t, tc.development, IsDevelopment())
		})
	}
}

func TestDevelopmentVersionStrings(t *testing.T) {
	original := Version
	t.Cleanup(func() { Version = original })
	for _, tc := range []struct {
		version     string
		development bool
	}{
		{"dev", true}, {"(devel)", true}, {"g1234567", true},
		{"v0.18.0-dirty", true}, {"v0.18.0-3-g1234567", true},
		{"1234567", true}, {"v1234567", true}, {"v1.2", true},
		{"v0.18.0-SNAPSHOT-abcdef0", true},
		{"v0.18.0", false}, {"0.18.0", false}, {"v0.19.0-rc.1", false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			Version = tc.version
			assert.Equal(t, tc.development, IsDevelopment())
		})
	}
}
