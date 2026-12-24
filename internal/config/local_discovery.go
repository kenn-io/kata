package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/pathresolve"
)

// FindLocalConfig walks upward from start looking for .kata.local.toml,
// but caps the walk at the closest workspace boundary (an ancestor
// directory containing .kata.toml or .git). The file is only honored
// when it sits at or below that boundary.
//
// Without the boundary check, an attacker on a multi-user system
// could plant a .kata.local.toml in a shared ancestor like /tmp; a
// victim running kata from a descendant would walk up to the shared
// dir and route their daemon traffic to the attacker's URL. Anchoring
// to a workspace boundary closes that hole and matches the documented
// contract — .kata.local.toml lives next to .kata.toml.
//
// When start is empty the walk begins at CWD. Commands targeting a
// specific workspace via --workspace pass that path so the walk
// honors the targeted workspace rather than wherever the user
// happens to be.
//
// A .kata.local.toml discovered at the boundary is additionally
// refused when it is git-tracked in its containing repo (see
// localConfigTracked): the file is meant to be per-developer and
// gitignored, so a committed one has unverifiable provenance and
// could redirect [server].url to route a victim's bearer token to an
// attacker-controlled host.
//
// A non-nil error means a .kata.local.toml was found but its tracked
// status could not be verified inside a git worktree. That case must
// abort resolution rather than fall through: the file may be a
// developer's legitimate override, and silently ignoring it on a
// transient git failure would reroute a state-changing command to an
// active or auto-started local daemon. (A determined-tracked file, by
// contrast, is definitively illegitimate, so treating it as absent
// restores exactly the pre-attack behavior.)
func FindLocalConfig(ctx context.Context, start string) (root, path string, ok bool, err error) {
	dir := start
	if dir == "" {
		dir, err = os.Getwd()
		if err != nil {
			return "", "", false, nil
		}
	}

	if root, _, err := discoveryRoot(dir); err == nil {
		dir = root
	}

	// Track the closest .kata.local.toml we see; only return it after
	// we confirm we hit a workspace boundary at or above its level.
	var localRoot, localPath string
	foundLocal := false

	for {
		if !foundLocal {
			candidate := filepath.Join(dir, LocalConfigFilename)
			if _, err := os.Stat(candidate); err == nil {
				localRoot, localPath, foundLocal = dir, candidate, true
			} else if !errors.Is(err, os.ErrNotExist) {
				// Permission denied, broken symlink, etc. — surface to
				// stderr so the user is not silently routed past their
				// config file.
				fmt.Fprintf(os.Stderr, "kata: warning: cannot stat %s: %v\n", candidate, err)
			}
		}
		if isWorkspaceBoundary(dir) {
			if foundLocal {
				tracked, determined := localConfigTrackState(ctx, localRoot)
				switch {
				case determined && tracked:
					// A .kata.local.toml that is committed into the repo has
					// attacker-controlled provenance: a hostile contributor
					// can `git add -f` it past the gitignore and point
					// [server].url at a host they control, so a victim who
					// runs kata in the checkout (with a global bearer token
					// configured) misroutes that token. The file is meant to
					// be per-developer and gitignored; a tracked one is never
					// honored as a server/URL override. Drop it and fall
					// through to active_daemon/local resolution.
					fmt.Fprintf(os.Stderr, "kata: warning: ignoring %s: it is tracked by git; a committed .kata.local.toml is not honored as a server override (keep it untracked/gitignored)\n", localPath)
					return "", "", false, nil
				case !determined && gitWorktreePresent(localRoot):
					// Tracked status could not be established (git missing,
					// broken, dubious-ownership, or the query timed out) but we
					// ARE inside a git worktree, where the file could be a
					// committed redirect. Fail closed with a hard error: an
					// attacker who can make the git query fail must not get an
					// unverifiable override honored, and a legitimate override
					// must not be silently dropped in favor of another daemon.
					return "", "", false, fmt.Errorf(
						"cannot verify the git-tracked status of %s inside a git repository; "+
							"refusing it as a server override — ensure git is available and the "+
							"checkout is trusted, or remove the file", localPath)
				default:
					// Either determined-untracked (legitimate gitignored
					// developer override) or unknown with no .git present at
					// all (a genuine non-repo workspace anchored only by
					// .kata.toml, where there is no notion of tracking). Honor.
					return localRoot, localPath, true, nil
				}
			}
			return "", "", false, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			// Walked to filesystem root without ever crossing a
			// workspace boundary. A .kata.local.toml found in a
			// shared ancestor without a workspace anchor is
			// unverifiable provenance — drop it.
			return "", "", false, nil
		}
		dir = parent
	}
}

// isWorkspaceBoundary reports whether dir holds a marker that anchors
// a kata workspace: either a committed .kata.toml binding, or a .git
// directory/file (covering both regular repos and worktrees). Either
// is enough — pre-init flows in a freshly cloned repo can drop a
// .kata.local.toml beside .git before .kata.toml exists.
func isWorkspaceBoundary(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, ProjectConfigFilename)); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return true
	}
	return false
}

// gitOutputRunner is the subset of gitcmd.Runner the provenance check needs.
// Declaring it as an interface lets tests inject a failing/slow runner to
// exercise the fail-closed path without a real git repo or a real timeout.
type gitOutputRunner interface {
	Output(ctx context.Context, dir string, args ...string) ([]byte, error)
}

// localConfigGitRunner runs git with a sanitized environment (no inherited
// GIT_* vars, no global/system config) so provenance checks cannot be steered
// by ambient config while still honoring the user's safe.directory trust.
var localConfigGitRunner gitOutputRunner = gitcmd.New()

// gitWorktreePresent reports whether dir sits inside a git worktree, decided
// purely by walking the filesystem upward for a `.git` directory or file
// (the file form covers submodules and linked worktrees). It intentionally
// does not shell out to git, so it still answers correctly when the git
// binary is missing, broken, or slow — exactly the conditions under which the
// provenance query itself cannot determine tracked status.
//
// Both the lexical path and its symlink-resolved physical path are walked: a
// workspace anchored through a symlink (e.g. --workspace /elsewhere/link →
// /repo/nested/ws) has lexical parents with no .git even though the physical
// location is inside a repo, and missing that would let a committed override
// through the "no repo → honor" branch when the git query fails. If the
// physical path cannot be resolved at all, repository membership cannot be
// ruled out, so the check fails closed and reports a worktree.
func gitWorktreePresent(dir string) bool {
	if dotGitInAncestors(dir) {
		return true
	}
	resolved, err := pathresolve.EvalSymlinks(dir)
	if err != nil {
		return true
	}
	return resolved != dir && dotGitInAncestors(resolved)
}

func dotGitInAncestors(dir string) bool {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// localConfigTrackState reports whether the .kata.local.toml in root is tracked
// by git, as a tri-state: (tracked, determined). A tracked file is one that was
// committed into the repo (including a force-add past the gitignore), which
// gives its contents attacker-controlled provenance; callers must refuse to
// honor its [server].url / allow_insecure overrides.
//
//   - determined && tracked   → committed; refuse.
//   - determined && !tracked  → untracked/gitignored; honor (the legitimate
//     per-developer remote workflow).
//   - !determined             → git failed or timed out; tracked status is
//     UNKNOWN and the caller must fail closed with an error inside a worktree
//     (see FindLocalConfig). Failing open here is attacker-influenceable: a hostile
//     repo can commit an evil override and then induce the git query to fail
//     (a huge index blowing the timeout, a dubious-ownership checkout git
//     refuses) to get the committed URL honored.
//
// The match is case-insensitive and must not depend on git's core.ignorecase:
// on a case-insensitive filesystem (macOS/APFS) FindLocalConfig opens a
// committed `.KATA.LOCAL.TOML` via its lowercase stat, so a plain lowercase
// pathspec could miss the uppercase tracked entry and honor the redirect. The
// `:(icase)` pathspec magic performs the case-insensitive match explicitly and
// is anchored to root (no wildcard, so it never matches a same-named file in a
// subdirectory). Scoping the query to the single filename also avoids
// enumerating every tracked file under root, which on a large repo could blow
// the 5s timeout and — because we now fail closed inside a worktree — wrongly
// lock a developer out of a legitimate override.
func localConfigTrackState(ctx context.Context, root string) (tracked, determined bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := localConfigGitRunner.Output(ctx, root,
		"ls-files", "-z", "--", ":(icase)"+LocalConfigFilename)
	if err != nil {
		return false, false
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		// The :(icase) pathspec matches only the root-level file (a nested
		// same-named file is never returned), but git may print it either
		// cwd-relative (".kata.local.toml") or repo-relative
		// ("workspaces/app/.kata.local.toml") depending on version/config.
		// Compare the basename (git always separates with "/") so a
		// committed override is recognized regardless of the printed form;
		// rejecting slashed entries would miss it and honor the redirect.
		_, name, ok := strings.CutLast(entry, "/")
		if !ok {
			name = entry
		}
		if strings.EqualFold(name, LocalConfigFilename) {
			return true, true
		}
	}
	return false, true
}
