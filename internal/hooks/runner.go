package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/processtree"
)

// runRecord is the JSONL line shape for runs.jsonl. The dispatcher's
// runs appender (Task 6) marshals these.
type runRecord struct {
	Version          int    `json:"kata_hook_runs_version"`
	EventID          int64  `json:"event_id"`
	EventType        string `json:"event_type"`
	HookIndex        int    `json:"hook_index"`
	HookCommand      string `json:"hook_command"`
	StartedAt        string `json:"started_at"`
	EndedAt          string `json:"ended_at"`
	DurationMS       int64  `json:"duration_ms"`
	ExitCode         int    `json:"exit_code"`
	Result           string `json:"result"`
	StdoutPath       string `json:"stdout_path"`
	StderrPath       string `json:"stderr_path"`
	StdoutBytes      int64  `json:"stdout_bytes"`
	StderrBytes      int64  `json:"stderr_bytes"`
	SpawnError       string `json:"spawn_error"`
	PayloadTruncated bool   `json:"payload_truncated"`
}

// runDeps is what runJob needs from its caller. The dispatcher (Task 8)
// fills these from DispatcherDeps + its own per-instance state.
type runDeps struct {
	OutputDir   string
	DaemonLog   *log.Logger
	Now         func() time.Time
	GraceWindow time.Duration
	Environment []string
	Project     projectResolver
	Issue       issueResolver
	Comment     commentResolver
	Alias       aliasResolver
	AppendRun   func(runRecord)
	// LogWorkingDirMissing is called by runJob when a hook's working_dir
	// is missing at fire time, so the dispatcher can rate-limit-log a
	// single line per spam window (master spec §8.8). Optional —
	// runJob no-ops if nil so unit tests don't have to wire it.
	LogWorkingDirMissing func(ResolvedHook)
}

// frozenAliasResolver returns a resolver that always reports the given
// snapshot/has/err triple. runJob hoists the real resolver call to one
// site and uses this wrapper to feed the result into buildStdinJSON
// without invoking the underlying resolver a second time.
func frozenAliasResolver(snap AliasSnapshot, has bool, err error) aliasResolver {
	return func(_ context.Context, _ db.Event) (AliasSnapshot, bool, error) {
		return snap, has, err
	}
}

// runContext holds the per-invocation state of one hook job. Methods on
// runContext encapsulate finalization and cleanup so runJob stays a
// short orchestrator.
type runContext struct {
	job       HookJob
	deps      runDeps
	outFile   *os.File
	errFile   *os.File
	outPath   string
	errPath   string
	startedAt time.Time
}

func newRunContext(job HookJob, deps runDeps) *runContext {
	return &runContext{
		job:       job,
		deps:      deps,
		outPath:   filepath.Join(deps.OutputDir, fmt.Sprintf("%d.%d.out", job.Event.ID, job.Hook.Index)),
		errPath:   filepath.Join(deps.OutputDir, fmt.Sprintf("%d.%d.err", job.Event.ID, job.Hook.Index)),
		startedAt: deps.Now(),
	}
}

// openOutputFiles creates the .out and .err capture files. On any
// failure both files are closed AND any successfully created file is
// removed from disk, so a half-created output never lingers as an
// untracked artifact while the runRecord reports empty paths.
func (rc *runContext) openOutputFiles() error {
	outFile, oErr := os.OpenFile(rc.outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: path is OutputDir + int64.int filename, daemon-controlled
	errFile, eErr := os.OpenFile(rc.errPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: path is OutputDir + int64.int filename, daemon-controlled
	if oErr != nil || eErr != nil {
		if outFile != nil {
			_ = outFile.Close()
			_ = os.Remove(rc.outPath)
		}
		if errFile != nil {
			_ = errFile.Close()
			_ = os.Remove(rc.errPath)
		}
		return fmt.Errorf("open output files: out=%v err=%v", oErr, eErr)
	}
	rc.outFile = outFile
	rc.errFile = errFile
	return nil
}

// closeFiles is a best-effort cleanup safety net; finalize() is the
// authoritative finalizer. After finalize runs, outFile and errFile
// are nil and these calls become no-ops.
func (rc *runContext) closeFiles() {
	_ = closeFile(rc.outFile)
	_ = closeFile(rc.errFile)
}

// finalize closes the capture files (so on-disk size is final),
// stat's them, and emits the runRecord.
func (rc *runContext) finalize(result, spawnErr string, exitCode int, payloadTruncated bool) {
	// Close before stat'ing so the on-disk size is final.
	_ = closeFile(rc.outFile)
	_ = closeFile(rc.errFile)
	rc.outFile = nil
	rc.errFile = nil

	var outBytes, errBytes int64
	if st, err := os.Stat(rc.outPath); err == nil {
		outBytes = st.Size()
	}
	if st, err := os.Stat(rc.errPath); err == nil {
		errBytes = st.Size()
	}
	ended := rc.deps.Now()
	rc.deps.AppendRun(runRecord{
		Version:          1,
		EventID:          rc.job.Event.ID,
		EventType:        rc.job.Event.Type,
		HookIndex:        rc.job.Hook.Index,
		HookCommand:      rc.job.Hook.Command,
		StartedAt:        rc.startedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:          ended.UTC().Format(time.RFC3339Nano),
		DurationMS:       ended.Sub(rc.startedAt).Milliseconds(),
		ExitCode:         exitCode,
		Result:           result,
		StdoutPath:       rc.outPath,
		StderrPath:       rc.errPath,
		StdoutBytes:      outBytes,
		StderrBytes:      errBytes,
		SpawnError:       spawnErr,
		PayloadTruncated: payloadTruncated,
	})
}

func closeFile(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}

// classifyWorkingDir checks fire-time existence/type of the working
// dir and translates failures into runRecord result/spawn_error
// strings. Returns ("", "") if the directory is usable. Distinct from
// the config-load-time validateWorkingDir (which only checks shape).
func classifyWorkingDir(path string) (result, spawnErr string) {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "working_dir_missing", err.Error()
		}
		return "spawn_failed", err.Error()
	}
	if !st.IsDir() {
		return "spawn_failed", "working_dir is not a directory"
	}
	return "", ""
}

// waitForCompletion owns the doneCh goroutine, the timeout timer, and
// the 3-way select between normal exit, timeout, and daemon shutdown.
// On timeout/shutdown branches it kills the process group with grace
// and drains doneCh so the wait goroutine exits cleanly.
type completionAction int

const (
	completionDone completionAction = iota
	completionTimeout
	completionShutdown
)

func waitForCompletion(tree *processtree.Tree, timeout time.Duration, shutdown <-chan struct{}, deps runDeps) (result string, exitCode int) {
	doneCh := make(chan error, 1)
	go func() { doneCh <- tree.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	action, waitErr := selectCompletion(doneCh, timer.C, shutdown)
	switch action {
	case completionDone:
		return "ok", exitCodeOf(waitErr)
	case completionTimeout:
		killTreeWithGrace(tree, deps.GraceWindow, deps.DaemonLog)
		w := <-doneCh
		return "timed_out", exitCodeOf(w)
	case completionShutdown:
		killTreeWithGrace(tree, deps.GraceWindow, deps.DaemonLog)
		w := <-doneCh
		return "daemon_shutdown", exitCodeOf(w)
	default:
		panic("unknown hook completion action")
	}
}

func selectCompletion(
	doneCh <-chan error,
	timeout <-chan time.Time,
	shutdown <-chan struct{},
) (completionAction, error) {
	select {
	case e := <-doneCh:
		return completionDone, e
	case <-timeout:
		if done, waitErr := pollCompletion(doneCh); done {
			return completionDone, waitErr
		}
		return completionTimeout, nil
	case <-shutdown:
		if done, waitErr := pollCompletion(doneCh); done {
			return completionDone, waitErr
		}
		return completionShutdown, nil
	}
}

func pollCompletion(doneCh <-chan error) (done bool, waitErr error) {
	select {
	case e := <-doneCh:
		return true, e
	default:
		return false, nil
	}
}

func runJob(ctx context.Context, shutdown <-chan struct{}, job HookJob, deps runDeps) {
	rc := newRunContext(job, deps)
	if err := rc.openOutputFiles(); err != nil {
		rc.finalize("spawn_failed", err.Error(), -1, false)
		return
	}
	defer rc.closeFiles()

	if result, spawnErr := classifyWorkingDir(job.Hook.WorkingDir); result != "" {
		if result == "working_dir_missing" && deps.LogWorkingDirMissing != nil {
			deps.LogWorkingDirMissing(job.Hook)
		}
		rc.finalize(result, spawnErr, -1, false)
		return
	}

	logf := func(format string, args ...any) { deps.DaemonLog.Printf(format, args...) }
	// The event keeps the name its writer used. Commands accept only the
	// project's current name on this computer.
	evt := job.Event
	if project, err := deps.Project(ctx, evt.ProjectID); err != nil {
		logf("hooks: project resolver: %v", err)
	} else {
		evt.ProjectName = project.Name
	}

	// Resolve the alias once and reuse for stdin payload AND env vars
	// (spec §6.1). Doubling the resolver call would double DB load and
	// risk inconsistent results if the underlying alias mutated.
	// The frozen wrapper still reports aliasErr so buildAliasBlock can
	// log it; buildEnv only sees the gated `useAlias` so a resolver
	// that returns (snap, true, err) doesn't leak KATA_ALIAS_* env
	// vars while the stdin payload omits the alias block.
	asnap, hasAlias, aliasErr := deps.Alias(ctx, evt)
	useAlias := hasAlias && aliasErr == nil
	stdinPayload, payloadTruncated := buildStdinJSON(ctx, evt, deps.Issue, deps.Comment,
		frozenAliasResolver(asnap, hasAlias, aliasErr), logf)

	cmd := exec.Command(job.Hook.Command, job.Hook.Args...) //nolint:gosec,noctx // G204: command validated at config load; processtree and waitForCompletion own timeout and shutdown.
	cmd.Dir = job.Hook.WorkingDir
	baseEnv := deps.Environment
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cmd.Env = buildEnv(baseEnv, job.Hook.UserEnv, evt, asnap, useAlias)
	cmd.Stdin = bytes.NewReader(stdinPayload)
	cmd.Stdout = rc.outFile
	cmd.Stderr = rc.errFile
	consolewindow.Hide(cmd)
	tree, err := processtree.New(cmd)
	if err != nil {
		rc.finalize("spawn_failed", err.Error(), -1, payloadTruncated)
		return
	}
	defer func() { _ = tree.Close() }()

	if err := tree.Start(); err != nil {
		rc.finalize("spawn_failed", err.Error(), -1, payloadTruncated)
		return
	}

	result, exitCode := waitForCompletion(tree, job.Hook.Timeout, shutdown, deps)
	rc.finalize(result, "", exitCode, payloadTruncated)
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	return -1
}

// HookVersionEnv is set on every hook child process; hook config cannot set KATA_ keys.
const HookVersionEnv = "KATA_HOOK_VERSION"

// buildEnv composes the child process's environment from baseEnv ⊕
// the hook's user-defined env ⊕ the KATA_* contract vars. Alias-related
// env is fed by the caller (runJob) which resolved it once for both
// the stdin payload and this env slice.
func buildEnv(baseEnv, userEnv []string, evt db.Event, asnap AliasSnapshot, hasAlias bool) []string {
	env := make([]string, 0, len(baseEnv)+len(userEnv)+8)
	for _, variable := range baseEnv {
		name, _, _ := strings.Cut(variable, "=")
		switch strings.ToUpper(name) {
		case "KATA_TEAMMATE", "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID":
			continue
		}
		env = append(env, variable)
	}
	env = append(env, userEnv...)
	env = append(env,
		HookVersionEnv+"=1",
		"KATA_EVENT_ID="+strconv.FormatInt(evt.ID, 10),
		"KATA_EVENT_TYPE="+evt.Type,
		"KATA_ACTOR="+evt.Actor,
		"KATA_CREATED_AT="+evt.CreatedAt.UTC().Format(time.RFC3339Nano),
		"KATA_PROJECT_ID="+strconv.FormatInt(evt.ProjectID, 10),
		"KATA_PROJECT_NAME="+evt.ProjectName,
	)
	if evt.IssueUID != nil {
		env = append(env, "KATA_ISSUE_UID="+*evt.IssueUID)
	}
	if hasAlias {
		env = append(env,
			"KATA_ALIAS_IDENTITY="+asnap.Identity,
		)
	}
	return env
}

func killTreeWithGrace(tree *processtree.Tree, grace time.Duration, daemonLog *log.Logger) {
	if err := tree.TerminateWithGrace(grace); err != nil {
		daemonLog.Printf("hooks: terminate process tree: %v", err)
	}
}
