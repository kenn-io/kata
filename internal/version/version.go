// Package version exposes the kata build's version string, derived from
// runtime/debug.BuildInfo so a stripped binary still reports a stable
// identifier.
//
//nolint:revive // var-naming flags `version` as stdlib-conflicting but no such stdlib package exists.
package version

import (
	"regexp"
	"runtime/debug"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const (
	defaultVersion   = "dev"
	unknown          = "unknown"
	shortHashLen     = 7
	settingRevision  = "vcs.revision"
	settingModified  = "vcs.modified"
	settingBuildTime = "vcs.time"
	dirtySuffix      = "-dirty"
)

var readBuildInfo = debug.ReadBuildInfo

// Version is the build identifier shared by the CLI, daemon, and TUI.
// Release builds can override it with ldflags; development builds use
// Go's embedded module version or VCS metadata.
var Version = defaultVersion

// Commit is the short VCS revision the binary was built from. Release
// builds can override it with ldflags; otherwise it is derived from
// debug.BuildInfo's vcs.revision setting.
var Commit = unknown

// BuildDate is the commit timestamp the binary was built from, formatted
// as RFC3339. Release builds can override it with ldflags; otherwise it
// comes from debug.BuildInfo's vcs.time setting.
var BuildDate = unknown

// Distribution identifies a package manager that owns this binary. An empty
// value denotes an ordinary Kata archive or source build.
var Distribution string

func init() {
	initFromBuildInfo()
}

func initFromBuildInfo() {
	if Version != defaultVersion && Commit != unknown && BuildDate != unknown {
		return
	}
	info, ok := readBuildInfo()
	if !ok {
		return
	}
	if Version == defaultVersion {
		Version = versionFromBuildInfo(info)
	}
	if Commit == unknown {
		Commit = commitFromBuildInfo(info)
	}
	if BuildDate == unknown {
		BuildDate = buildDateFromBuildInfo(info)
	}
}

func versionFromVCS() string {
	info, ok := readBuildInfo()
	if !ok {
		return defaultVersion
	}
	return versionFromBuildInfo(info)
}

func versionFromBuildInfo(info *debug.BuildInfo) string {
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case settingRevision:
			rev = s.Value
		case settingModified:
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		if semver.IsValid(info.Main.Version) && !module.IsPseudoVersion(info.Main.Version) {
			if dirty {
				return info.Main.Version + dirtySuffix
			}
			return info.Main.Version
		}
		return defaultVersion
	}
	if len(rev) > shortHashLen {
		rev = rev[:shortHashLen]
	}
	rev = "g" + rev
	if dirty {
		rev += dirtySuffix
	}
	return rev
}

func commitFromVCS() string {
	info, ok := readBuildInfo()
	if !ok {
		return unknown
	}
	return commitFromBuildInfo(info)
}

func commitFromBuildInfo(info *debug.BuildInfo) string {
	for _, s := range info.Settings {
		if s.Key == settingRevision && s.Value != "" {
			if len(s.Value) > shortHashLen {
				return s.Value[:shortHashLen]
			}
			return s.Value
		}
	}
	return unknown
}

func buildDateFromVCS() string {
	info, ok := readBuildInfo()
	if !ok {
		return unknown
	}
	return buildDateFromBuildInfo(info)
}

func buildDateFromBuildInfo(info *debug.BuildInfo) string {
	for _, s := range info.Settings {
		if s.Key == settingBuildTime && s.Value != "" {
			return s.Value
		}
	}
	return unknown
}

var (
	describeVersion = regexp.MustCompile(`-[0-9]+-g[0-9a-f]+$`)
	fullVersion     = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+]|$)`)
)

// IsDevelopment reports builds without a clean release version, including
// bare VCS revisions and git-describe builds ahead of a release tag.
func IsDevelopment() bool {
	return IsDevelopmentVersion(Version)
}

// IsDevelopmentVersion reports whether v identifies a development build rather
// than a clean release version.
func IsDevelopmentVersion(v string) bool {
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return !fullVersion.MatchString(v) || !semver.IsValid(v) || module.IsPseudoVersion(v) ||
		strings.Contains(v, "dirty") || strings.Contains(strings.ToLower(v), "snapshot") || describeVersion.MatchString(v)
}
