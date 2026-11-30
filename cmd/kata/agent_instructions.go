package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"
)

const (
	hooklessBeginComment = "<!-- BEGIN KATA HOOKLESS MUSE -->"
	hooklessBeginYAML    = "# BEGIN KATA HOOKLESS MUSE"
	hooklessEndMarker    = "<!-- END KATA HOOKLESS MUSE -->"
	hooklessEndYAML      = "# END KATA HOOKLESS MUSE"
	hooklessAddedNewline = "<!-- KATA HOOKLESS MUSE ADDED PREFIX NEWLINE -->"

	// The reported Muse deployment discovers custom skills here (kenn-io/kata#1315).
	museSkillsDir = "workspace/custom-skills"
	// Kata 0.19.0 through 0.24.0 installed the skill here by default.
	legacyMuseSkillsDir = "workspace/skills"

	// Consumer Muse reads the shared skill description from skill.yaml.
	museSkillDescription = "Use at conversation start and before claiming completion for Kata issue work."
)

type instructionArtifact struct {
	Path        string
	Content     string
	Changed     bool
	State       string
	beginMarker string
	// endMarker defaults to hooklessEndMarker.
	endMarker string
	// fence is the line install writes before beginMarker, if any.
	fence string
	// retainEmpty keeps the file when uninstall leaves it empty.
	retainEmpty bool
	// legacy marks a pre-custom-skills copy that install migrates away.
	legacy  bool
	cleanup bool
	warning error
	// keepUnmanaged leaves an existing unmarked file alone instead of
	// refusing the install.
	keepUnmanaged bool
	// bare blocks start at their begin marker and own no separator line.
	bare   bool
	before string
	exists bool
	mode   os.FileMode
}

func newAgentInstructionsCmd() *cobra.Command {
	group := &cobra.Command{
		Use: "instructions", Short: "Manage instruction bundles for hookless harnesses",
		Long: "Manage consumer Muse's standing instructions, skill and scheduled poll specification.\nThese rely on instruction-following, not enforcement; there is no native attention support.\nNo authentication option or scheduled task is installed.",
	}
	for _, verb := range []string{"install", "uninstall", "status"} {
		group.AddCommand(newAgentInstructionsActionCmd(verb))
	}
	return group
}

func newAgentInstructionsActionCmd(verb string) *cobra.Command {
	var home, skillsDir, actor string
	var dryRun bool
	cmd := &cobra.Command{
		Use: verb + " muse", Short: verb + " a hookless instruction bundle (e.g. Muse)",
		Args: cobra.ExactArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 && strings.HasPrefix("muse", prefix) {
				return []string{"muse"}, cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "muse" {
				return agentHookUsage("hookless instructions support consumer muse only")
			}
			if strings.TrimSpace(home) == "" {
				return agentHookUsage("--home is required")
			}
			if verb == "install" {
				var err error
				actor, err = normalizeNotificationRecipient(actor)
				if err != nil {
					return agentHookUsage("--actor requires an exact actor or actor/teammate inbox address")
				}
			}
			root, err := filepath.Abs(home)
			if err != nil {
				return err
			}
			if skillsDir != "" {
				skillsDir = filepath.Clean(skillsDir)
				if !filepath.IsLocal(skillsDir) {
					return agentHookUsage("--skills-dir must name a relative directory inside --home")
				}
			}
			artifacts, err := planInstructionArtifacts(root, skillsDir, actor, verb)
			if err != nil {
				return err
			}
			if verb != "status" && !dryRun {
				if err := applyInstructionArtifacts(artifacts); err != nil {
					return err
				}
			}
			if verb == "install" {
				if err := reportInstructionNotes(cmd, artifacts, dryRun); err != nil {
					return err
				}
			}
			return printInstructionArtifacts(cmd, verb, dryRun, artifacts)
		},
	}
	cmd.Flags().StringVar(&home, "home", "", "required harness home containing AGENTS.md and the skills directory")
	cmd.Flags().StringVar(&skillsDir, "skills-dir", "", "skills directory relative to --home (default workspace/custom-skills)")
	if verb == "install" {
		cmd.Flags().StringVar(&actor, "actor", "", "required exact actor or actor/teammate inbox address")
	}
	if verb != "status" {
		cmd.Flags().BoolVar(&dryRun, "dry", false, "print proposed contents without writing files or creating directories")
	}
	return cmd
}

func reportInstructionNotes(cmd *cobra.Command, artifacts []instructionArtifact, dryRun bool) error {
	moved := false
	for _, a := range artifacts {
		if a.warning != nil {
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove old instructions %s: %v\n", a.Path, a.warning); err != nil {
				return err
			}
		} else if a.cleanup && a.Changed && !dryRun {
			moved = true
		} else if a.State == "unmanaged" && !flags.Quiet {
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "note: %s has no Kata markers, so install leaves it untouched\n", a.Path); err != nil {
				return err
			}
		}
	}
	if moved && !flags.Quiet {
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), "note: moved legacy Muse instructions to the selected directory")
		return err
	}
	return nil
}

// All artifacts consume the same contract as native prompt injection. Only
// hookless setup and delivery instructions differ between them.
func museInstructionArtifacts(home, skillsDir, actor string) []instructionArtifact {
	start := "\n" + hooklessBeginComment + "\n"
	skillStart := "---\n" + hooklessBeginYAML + "\n"
	end := hooklessEndMarker + "\n"
	briefing := fmt.Sprintf(`At every conversation start and before claiming completion, read this Kata contract.
Run from the bound project workspace with the explicitly selected daemon and actor.
At conversation start, run:

    kata inbox --for %s --json
    kata ready --agent
    kata list --meta work.attention=needs-human --limit 0 --agent
    kata list --meta work.attention=stuck --limit 0 --agent

Handle only the exact inbox recipient. Record proof (commit and test evidence)
before reporting done. Keep work.attention and work.attention_msg current yourself.
Never print tokens or put them in instructions, task prompts, or saved poll state.
These prompts rely on instruction-following, not enforcement. They provide no
native attention support, automatic idle wakeup, or guaranteed session-end hook.

`, "'"+strings.ReplaceAll(actor, "'", "'\"'\"'")+"'")
	return []instructionArtifact{
		{Path: filepath.Join(home, "AGENTS.md"), beginMarker: hooklessBeginComment, retainEmpty: true,
			Content: start + briefing + agentContractText + end},
		{Path: filepath.Join(home, skillsDir, "kata", "SKILL.md"), beginMarker: hooklessBeginYAML, fence: "---",
			Content: skillStart + "name: kata\ndescription: " + museSkillDescription + "\n---\n\n" + briefing + agentContractText + end},
		{Path: filepath.Join(home, skillsDir, "kata", "POLL.md"), beginMarker: hooklessBeginComment,
			Content: start + musePollSpec(actor) + briefing + agentContractText + end},
		// The reported Muse deployment reads the skill description from skill.yaml.
		{Path: filepath.Join(home, skillsDir, "kata", "skill.yaml"), beginMarker: hooklessBeginYAML, endMarker: hooklessEndYAML, keepUnmanaged: true, bare: true,
			Content: hooklessBeginYAML + "\n" + museSkillYAML + hooklessEndYAML + "\n"},
	}
}

var museSkillYAML = fmt.Sprintf(`# Managed by Kata: refreshed on every `+"`kata agent-hook instructions install muse`"+`.
# Add your own keys outside this block (don't repeat these); Kata leaves them alone.
# To change these values, delete both marker lines; Kata then leaves this file alone.
name: kata
title: "Kata"
description: %q
category: "Work and knowledge"
include_in_prompt: true
`, museSkillDescription)

func musePollSpec(actor string) string {
	return fmt.Sprintf(`# Recurring task specification for consumer Muse

Ask Muse to create this task through its own scheduled-task UI or agent interface.
Proposed interval: every five minutes. The human confirms interval, bound workspace,
selected daemon, exact recipient %q, and notification destination before enabling it.
Kata does not install cron or create the task. Cancel it in Muse before uninstalling.

Choose authentication with the human before running any poll. Neither option is selected:
- Provision a token file with owner-only mode 0600 in a 0700 directory. The CLI can
  read it through [auth].token_file or KATA_AUTH_TOKEN_FILE; a private launcher may
  instead read it into KATA_AUTH_TOKEN. Never echo it, enable shell tracing, pass
  the token on argv, or store it in poll state. This exposes the secret to the local
  process and filesystem.
- Configure a custom connector to an HTTPS endpoint hosting kata mcp serve --http.
  Supply the separate inbound MCP bearer through the connector's secret settings;
  the bridge keeps its daemon credential server-side. Follow Kata's MCP HTTP transport
  rules. Map the CLI reads below to equivalent connector tools and validate cursor
  and notification behavior before enabling a connector task; this spec is not a connector.

Persist state under a private task-owned directory, separately for each daemon identity,
project identity and exact recipient. Serialize runs (no overlapping polls). State includes
the event cursor and the last successfully delivered request identities: issue ref,
recipient, and the complete notify value (from, teammate and message).
Start with cursor 0 and an empty delivered set. Reading the inbox does not clear it.

On each run, in the confirmed bound workspace:
1. Read kata inbox --for '%s' --json. Keep the complete request identities as a
   candidate snapshot, but do not notify the human yet. Reading the inbox does not
   clear requests.
2. Read kata events --after <cursor> --limit 100 --json. Drain pages while
   next_after_id advances, even when fewer than 100 visible events are returned;
   scoped polling can advance across filtered events. Use each advanced cursor for
   the next read. Stop only when the cursor no longer advances. Events invalidate
   cached views; they are not themselves requests to notify the human.
3. If reset_required is true, discard cached projections. Refetch the inbox, ready
   and both attention views listed below. After successful refresh, resume from
   reset_after_id and drain again. Retain delivered identities for deduplication.
4. Only after the inbox and event reads, including any required reset refresh, all
   succeed, compare the latest inbox snapshot with the delivered set. Notify the
   human only on new or changed requests, never unchanged items or ordinary events.
   Drop identities absent from a successfully read inbox so a cleared request may
   later appear again. Do not clear requests merely on read; handle them, clear with
   kata notify <ref> --to <recipient> --clear, then read back.
5. After all reads and notifications succeed, atomically persist next_after_id
   (or the successfully refreshed reset_after_id) and delivered identities.
   On read, refresh, or delivery failure retain the previous state and retry next run.
   Delivery and state persistence cannot be atomic across Muse and a local file:
   prefer a task delivery idempotency key when available; otherwise a crash may
   redeliver a request. Do not claim exactly-once delivery.

The task follows the same contract as the standing instructions and skill:

`, actor, strings.ReplaceAll(actor, "'", "'\"'\"'"))
}

// resolveInstructionHome resolves OS aliases such as macOS /var that live above
// the managed home, using the nearest existing parent when the home is new.
// The home itself is not resolved, so a symlinked home is still refused.
func resolveInstructionHome(home string) (string, error) {
	parent, suffix := filepath.Dir(home), filepath.Base(home)
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(parent) == parent {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(parent), suffix)
		parent = filepath.Dir(parent)
	}
}

// sameSkillsDir reports whether two skills directories under home are one,
// including different spellings on a case-insensitive file system.
func sameSkillsDir(home, a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	infoA, errA := os.Stat(filepath.Join(home, a))
	infoB, errB := os.Stat(filepath.Join(home, b))
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// planInstructionArtifacts plans the bundle under skillsDir, relative to home;
// empty selects the default. Unless skillsDir is the legacy directory, it also
// plans removal of a managed legacy copy, so install moves it and status and
// uninstall find it.
func planInstructionArtifacts(home, skillsDir, actor, verb string) ([]instructionArtifact, error) {
	home, err := resolveInstructionHome(home)
	if err != nil {
		return nil, err
	}
	if skillsDir == "" {
		skillsDir = museSkillsDir
	}
	migrate := !sameSkillsDir(home, skillsDir, legacyMuseSkillsDir) || (verb != "install" && errors.Is(checkInstructionPath(filepath.Join(home, skillsDir, "kata", "SKILL.md"), home), errUnsafeInstructionPath))
	artifacts := museInstructionArtifacts(home, skillsDir, actor)
	if migrate {
		legacy := make([]instructionArtifact, 0, 2)
		for _, a := range artifacts[1:3] {
			a.Path = filepath.Join(home, legacyMuseSkillsDir, "kata", filepath.Base(a.Path))
			a.legacy = true
			a.cleanup = verb == "install"
			legacy = append(legacy, a)
		}
		artifacts = append(append(artifacts[:1:1], legacy...), artifacts[1:]...)
	}
	moved := make(map[string]instructionArtifact)
	planned := artifacts[:0]
	var legacyPlanned []instructionArtifact
	for i := range artifacts {
		a := &artifacts[i]
		if err := checkInstructionPath(a.Path, home); err != nil {
			if (a.legacy || (i > 0 && verb != "install")) && errors.Is(err, errUnsafeInstructionPath) {
				continue // Kata never wrote through a link, so nothing is managed there.
			}
			return nil, err
		}
		var err error
		a.before, a.exists, err = readIfExists(a.Path)
		if err != nil {
			return nil, err
		}
		a.mode = 0o600
		if a.exists {
			info, err := os.Stat(a.Path)
			if err != nil {
				return nil, err
			}
			a.mode = info.Mode().Perm()
		}
		if a.endMarker == "" {
			a.endMarker = hooklessEndMarker
		}
		begin, end, err := instructionBlockSpan(a.before, a.beginMarker, a.endMarker, a.fence, a.bare)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.Path, err)
		}
		if a.legacy && begin < 0 {
			continue // Only a managed legacy copy is reported or migrated.
		}
		if a.legacy && verb == "install" {
			destination := filepath.Join(home, skillsDir, "kata", filepath.Base(a.Path))
			if err := checkInstructionPath(destination, home); err != nil {
				return nil, err
			}
			_, exists, err := readIfExists(destination)
			if err != nil {
				return nil, err
			}
			if exists && a.before[:begin]+a.before[end:] != "" {
				return nil, fmt.Errorf("reconcile custom instructions in %s and %s before installing", a.Path, destination)
			}
			if !exists {
				moved[filepath.Base(a.Path)] = *a
			}
		}
		input := a.before
		if source, ok := moved[filepath.Base(a.Path)]; ok && !a.legacy {
			if a.exists {
				return nil, fmt.Errorf("instruction file changed during planning: %s", a.Path)
			}
			input = source.before
			a.mode = source.mode
			begin, end, err = instructionBlockSpan(input, a.beginMarker, a.endMarker, a.fence, a.bare)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", source.Path, err)
			}
		}
		a.State = "absent"
		if begin >= 0 {
			a.State = "installed"
		}
		action := verb
		if a.legacy && verb == "install" {
			action = "uninstall"
		}
		switch action {
		case "status":
			a.Content = "" // Status reports ownership on disk, never runtime loading.
		case "uninstall":
			a.Content = a.before
			if begin >= 0 {
				a.Content = a.before[:begin] + a.before[end:]
				if _, ok := moved[filepath.Base(a.Path)]; ok && a.legacy {
					a.Content = ""
				}
				a.State = "removed"
			}
		case "install":
			prefix := input
			if begin >= 0 {
				prefix = prefix[:begin]
			}
			if i == 0 && prefix != "" && !strings.HasSuffix(prefix, "\n") {
				// Remember that the separator terminates an existing line, so
				// uninstall can restore it without guessing who owns the newline.
				a.Content = strings.Replace(a.Content, a.beginMarker+"\n", a.beginMarker+"\n"+hooklessAddedNewline+"\n", 1)
			}
			if begin >= 0 {
				a.Content = input[:begin] + a.Content + input[end:]
			} else if i == 0 {
				a.Content = a.before + a.Content
			} else if a.exists && a.before != "" && !a.keepUnmanaged {
				return nil, fmt.Errorf("refusing to replace unowned %s", a.Path)
			}
			a.State = "installed"
		}
		if a.keepUnmanaged && begin < 0 && a.exists {
			a.Content, a.State = a.before, "unmanaged"
		}
		a.Changed = verb != "status" && a.Content != a.before
		if a.legacy {
			legacyPlanned = append(legacyPlanned, *a)
			continue
		}
		planned = append(planned, *a)
	}
	// Publish destinations before removing old copies, even if the process stops mid-batch.
	return append(planned, legacyPlanned...), nil
}

// instructionBlockSpan locates the managed block by complete marker lines. It
// accepts LF and CRLF line endings and a final line without a newline, so
// marker phrases inside other text, such as an actor name, are not markers.
// It returns -1, -1 when the content has no markers.
func instructionBlockSpan(content, beginMarker, endMarker, fence string, bare bool) (int, int, error) {
	begins := markerLines(content, beginMarker)
	ends := markerLines(content, endMarker)
	if len(begins) == 0 && len(ends) == 0 {
		return -1, -1, nil
	}
	if len(begins) != 1 || len(ends) != 1 {
		return 0, 0, errors.New("malformed or duplicate hookless markers")
	}
	if ends[0].start < begins[0].end {
		return 0, 0, errors.New("misplaced hookless end marker")
	}
	if bare {
		return begins[0].start, ends[0].end, nil
	}
	addedNewline := len(markerLines(content[begins[0].end:ends[0].start], hooklessAddedNewline)) > 0
	begin, err := managedBlockStart(content, begins[0].start, fence, addedNewline)
	if err != nil {
		return 0, 0, err
	}
	return begin, ends[0].end, nil
}

type lineSpan struct{ start, end int }

// markerLines returns the spans of lines equal to marker, each including its
// line ending.
func markerLines(content, marker string) []lineSpan {
	var spans []lineSpan
	start := 0
	for line := range strings.Lines(content) {
		end := start + len(line)
		if strings.TrimRight(line, "\r\n") == marker {
			spans = append(spans, lineSpan{start, end})
		}
		start = end
	}
	return spans
}

// managedBlockStart extends the block before its begin marker to include what
// install wrote there: the fence line, a blank separator, or a recorded newline.
func managedBlockStart(content string, marker int, fence string, addedNewline bool) (int, error) {
	preceding := strings.TrimSuffix(strings.TrimSuffix(content[:marker], "\n"), "\r")
	if fence == "" {
		if preceding != "" && !strings.HasSuffix(preceding, "\n") && !addedNewline {
			return marker, nil
		}
		return len(preceding), nil
	}
	lineStart := strings.LastIndexByte(preceding, '\n') + 1
	if preceding[lineStart:] != fence {
		return 0, fmt.Errorf("missing %q line before hookless begin marker", fence)
	}
	return lineStart, nil
}

var errUnsafeInstructionPath = errors.New("instruction path must use regular files and real directories")

// checkInstructionPath walks from home to path, so a symlink or file where a
// directory belongs is reported as unsafe before anything below it is read.
func checkInstructionPath(path, home string) error {
	var chain []string
	for p := path; ; p = filepath.Dir(p) {
		chain = append(chain, p)
		if p == home || filepath.Dir(p) == p {
			break
		}
	}
	for _, p := range slices.Backward(chain) {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (p == path && !info.Mode().IsRegular()) || (p != path && !info.IsDir()) {
			return fmt.Errorf("%w: %s", errUnsafeInstructionPath, p)
		}
	}
	return nil
}

func applyInstructionArtifacts(artifacts []instructionArtifact) error {
	return applyInstructionArtifactsWithWriter(artifacts, newInstructionWriter(atomicReplaceInstruction))
}

func applyInstructionArtifactsWithWriter(artifacts []instructionArtifact, write func(string, string, bool, os.FileMode) error) error {
	if err := checkInstructionPreimages(artifacts); err != nil {
		return err
	}
	for i, a := range artifacts {
		if !a.Changed {
			continue
		}
		if err := write(a.Path, a.Content, a.retainEmpty, a.mode); err != nil {
			if a.cleanup && !errors.Is(err, atomicfile.ErrPublished) && !errors.Is(err, errWrittenInPlace) {
				artifacts[i].warning, artifacts[i].State, artifacts[i].Changed = err, "retained", false
				continue
			}
			rollbackEnd := i
			if errors.Is(err, atomicfile.ErrPublished) || errors.Is(err, errWrittenInPlace) {
				rollbackEnd++
			}
			for j := rollbackEnd - 1; j >= 0; j-- {
				if previous := artifacts[j]; previous.Changed {
					err = errors.Join(err, write(previous.Path, previous.before, previous.exists, previous.mode))
				}
			}
			return err
		}
	}
	return nil
}

func checkInstructionPreimages(artifacts []instructionArtifact) error {
	home := filepath.Dir(artifacts[0].Path)
	for _, a := range artifacts {
		if err := checkInstructionPath(a.Path, home); err != nil {
			return err
		}
		content, exists, err := readIfExists(a.Path)
		if err != nil {
			return err
		}
		if exists != a.exists || content != a.before {
			return fmt.Errorf("instruction file changed during planning: %s", a.Path)
		}
	}
	return nil
}

// errWrittenInPlace marks an in-place write that failed after truncating the
// file. Like atomicfile.ErrPublished, it means the file needs restoring.
var errWrittenInPlace = errors.New("instruction file partially written in place")

func writeInstructionArtifact(path, content string, keepEmpty bool, mode os.FileMode) error {
	return newInstructionWriter(atomicReplaceInstruction)(path, content, keepEmpty, mode)
}

func atomicReplaceInstruction(path string, data []byte, mode os.FileMode) error {
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(mode))
}

// newInstructionWriter returns a writer for one batch. It replaces files
// through replace, falling back to an in-place write where rename-over is
// refused, and keeps writing those files in place, so rollback restores them
// without staging another copy. keepEmpty writes an empty file instead of
// removing it. Rollback uses it to restore an existing empty preimage;
// uninstall uses it to retain AGENTS.md.
func newInstructionWriter(replace func(string, []byte, os.FileMode) error) func(string, string, bool, os.FileMode) error {
	inPlace := map[string]bool{}
	return func(path, content string, keepEmpty bool, mode os.FileMode) error {
		if content == "" && !keepEmpty {
			err := os.Remove(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if inPlace[path] {
			return writeInstructionInPlace(path, []byte(content))
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		err := replace(path, []byte(content), mode)
		if !renameOverRefused(path, err) {
			return err
		}
		inPlace[path] = true
		if inPlaceErr := writeInstructionInPlace(path, []byte(content)); inPlaceErr != nil {
			return errors.Join(err, inPlaceErr)
		}
		return nil
	}
}

// renameOverRefused reports a permission error from renaming over an existing
// regular file. Runtime-managed files such as consumer Muse's AGENTS.md can be
// written but not replaced (kenn-io/kata#1315); atomicfile leaves the target
// untouched. Only Unix reports this as a rename error, and only Unix reports
// link counts, so the fallback is Unix-only.
func renameOverRefused(path string, err error) bool {
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) || linkErr.Op != "rename" || !errors.Is(err, fs.ErrPermission) {
		return false
	}
	info, statErr := os.Lstat(path)
	if statErr != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// writeInstructionInPlace overwrites an existing file without replacing it, so
// its inode, owner and mode stay. Like atomicfile, it never writes through a
// hard link, whose other names may belong to a backup or another harness, or
// follows a symlink; it checks the opened file before truncating it, so
// rollback rechecks too. It is
// not atomic: a failure after truncation wraps errWrittenInPlace so the caller
// restores the preimage.
func writeInstructionInPlace(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|openNoFollow, 0) //nolint:gosec // G304: path passed checkInstructionPath and renameOverRefused.
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || !singleLinkFile(info)) {
		err = fmt.Errorf("refusing to write %s in place: not a regular file without other hard links", path)
	}
	if err != nil {
		return errors.Join(err, file.Close())
	}
	return overwriteInstructionFile(file, data)
}

// overwriteInstructionFile replaces the contents of an open file and closes
// it. Any failure wraps errWrittenInPlace, since the file may be truncated.
func overwriteInstructionFile(file *os.File, data []byte) error {
	err := file.Truncate(0)
	if err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errWrittenInPlace, err)
	}
	return nil
}

func printInstructionArtifacts(cmd *cobra.Command, verb string, dryRun bool, artifacts []instructionArtifact) error {
	if currentOutputMode() == outputJSON {
		type response struct {
			Harness         string `json:"harness"`
			Action          string `json:"action"`
			DryRun          bool   `json:"dry_run"`
			NativeAttention bool   `json:"native_attention"`
			Artifacts       any    `json:"artifacts"`
		}
		result := response{Harness: "muse", Action: verb, DryRun: dryRun}
		if dryRun {
			type previewArtifact struct {
				Path    string `json:"path"`
				Content string `json:"content"`
				Changed bool   `json:"changed"`
				State   string `json:"state"`
			}
			outputs := make([]previewArtifact, len(artifacts))
			for i, artifact := range artifacts {
				outputs[i] = previewArtifact{Path: artifact.Path, Content: artifact.Content, Changed: artifact.Changed, State: artifact.State}
			}
			result.Artifacts = outputs
		} else {
			type metadataArtifact struct {
				Path    string `json:"path"`
				Changed bool   `json:"changed"`
				State   string `json:"state"`
			}
			outputs := make([]metadataArtifact, len(artifacts))
			for i, artifact := range artifacts {
				outputs[i] = metadataArtifact{Path: artifact.Path, Changed: artifact.Changed, State: artifact.State}
			}
			result.Artifacts = outputs
		}
		return emitJSON(cmd.OutOrStdout(), result)
	}
	if flags.Quiet {
		return nil
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK instructions %s harness=muse dry_run=%t native_attention=false\n", verb, dryRun); err != nil {
		return err
	}
	for _, a := range artifacts {
		if err := writeAgentKVRow(cmd.OutOrStdout(), agentRowField("path", a.Path), agentRowField("state", a.State), agentRowField("changed", fmt.Sprint(a.Changed))); err != nil {
			return err
		}
		if dryRun {
			if _, err := fmt.Fprint(cmd.OutOrStdout(), a.Content); err != nil {
				return err
			}
		}
	}
	return nil
}
