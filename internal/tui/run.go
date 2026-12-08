// Package tui implements the kata terminal UI built on Bubble Tea.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kit/lifecycle"
	"golang.org/x/term"
)

const defaultHTTPTimeout = 5 * time.Second

type sseStarter func(context.Context, *http.Client, string, *int64, chan tea.Msg, uint64)

type sseRestartState struct {
	root   context.Context
	start  sseStarter
	mu     sync.Mutex
	latest uint64
	cancel context.CancelFunc
}

func newSSERestartState(root context.Context, cancel context.CancelFunc, start sseStarter) *sseRestartState {
	return &sseRestartState{
		root:   root,
		start:  start,
		cancel: cancel,
	}
}

func (s *sseRestartState) restart(conn daemonConnection, gen uint64, ch chan tea.Msg) tea.Cmd {
	s.mu.Lock()
	if gen > s.latest {
		s.latest = gen
	}
	s.mu.Unlock()
	return func() tea.Msg {
		s.mu.Lock()
		if gen != s.latest {
			s.mu.Unlock()
			return nil
		}
		s.cancel()
		sseCtx, cancel := context.WithCancel(s.root)
		s.cancel = cancel
		shouldStart := !conn.init.scope.empty && conn.sseHC != nil
		s.mu.Unlock()

		if shouldStart {
			s.start(sseCtx, conn.sseHC, conn.endpoint, sseProjectScope(conn.init.scope), ch, gen)
		}
		return nil
	}
}

// Options controls TUI behavior. Stable across versions; new fields
// must be optional.
//
// IncludeDeleted is intentionally absent: the daemon's ListIssuesRequest
// (internal/api/types.go) does not accept include_deleted, and
// db.ListIssues hard-codes deleted_at IS NULL, so there is no way for
// the TUI to surface soft-deleted rows today. Re-introducing the flag
// is deferred to a follow-up that adds wire + handler support.
//
// AllProjects is intentionally absent from Options: the boot flow
// always starts in single-project mode (resolved from the cwd) or empty
// state, and users toggle to all-projects via the R binding at runtime.
// Adding a CLI flag is reasonable as a future ergonomic but isn't
// required for the navigation surface.
type Options struct {
	Stdout           io.Writer // typically os.Stdout
	Stderr           io.Writer // typically os.Stderr
	DisplayUIDFormat string    // none, short, or full
	DaemonName       string    // named daemon catalog entry for this run
	Mouse            bool      // opt-in mouse capture and mouse-driven navigation
	SkipQuitConfirm  bool      // q quits immediately instead of opening the confirm modal
	Limit            *int      // max issues loaded into the list working set (nil = DefaultIssueLimit, 0 = no limit)
	InitialIssueRef  string    // optional issue ref to open directly
	ProjectName      string    // optional explicit project selector
	Workspace        string    // optional workspace path for project and daemon resolution
}

// Run starts the TUI. Blocks until the user quits or ctx is cancelled.
// Returns nil on clean exit. Returns errNotATTY when stdin or the
// active output stream is not a terminal so callers can print a
// friendly message.
func Run(ctx context.Context, opts Options) error {
	if opts.Limit != nil {
		if err := config.ValidateTUILimit(*opts.Limit); err != nil {
			return fmt.Errorf("tui limit %w", err)
		}
	}
	if !isTerminal(os.Stdin) || !outputIsTerminal(opts.Stdout) {
		return errNotATTY
	}
	c, sseHC, bi, endpoint, conn, err := bootClient(ctx, opts)
	if err != nil {
		return err
	}
	m := buildRunModel(opts, c, bi, conn)
	// Every event stream runs under streamCtx and is tracked by streams, so Run
	// cancels and joins them all, including one a late reconnect starts.
	streamCtx, cancelStreams := context.WithCancel(ctx)
	streams := lifecycle.NewWorkers()
	defer func() { _ = streams.Wait(context.WithoutCancel(ctx)) }()
	defer cancelStreams()
	startSSE := func(ctx context.Context, hc *http.Client, endpoint string, projectID *int64, ch chan tea.Msg, gen uint64) {
		streams.Go("event stream", func() { startSSEForConnection(ctx, hc, endpoint, projectID, ch, gen) })
	}
	sseCtx, cancelSSE := context.WithCancel(streamCtx)
	m.connGen = 1
	m.sseRestart = newSSERestartState(streamCtx, cancelSSE, startSSE).restart
	if !bi.scope.empty && sseHC != nil {
		startSSE(sseCtx, sseHC, endpoint, sseProjectScope(bi.scope), m.sseCh, m.connGen)
	}
	started := time.Now()
	err = runProgram(ctx, m, streams, opts.Stderr, programOpts(opts)...)
	c.ReportSessionEnded(time.Since(started))
	return err
}

// runProgram runs the program with attachment transfers tied to ctx. Once the
// program returns, by quit or by ctx ending (SIGTERM), it stops any transfer
// still running and waits, bounded, for its cleanup such as a save's temp-file
// removal.
func runProgram(ctx context.Context, m Model, streams *lifecycle.Workers, stderr io.Writer, opts ...tea.ProgramOption) error {
	lifeCtx, cancelLife := context.WithCancel(ctx)
	defer cancelLife()
	m.transfers = newTransferTracker(lifeCtx)
	err := runUntilQuit(ctx, tea.NewProgram(m, opts...), streams, stderr)
	cancelLife()
	m.transfers.shutdown(transferQuitWait)
	return err
}

// runUntilQuit runs p until the user quits or ctx ends. A cancelled ctx quits
// the program the way a keypress does, so Bubble Tea draws the final frame and
// joins its input reader before it restores the terminal. tea.WithContext
// kills the program instead, which closes the input reader while its read
// loop is still using it.
//
// streams recovers a stream that panics and leaves the program running
// without live updates. runUntilQuit quits the program, returns the failure,
// and writes the panic's stack to stderr once the terminal is restored.
func runUntilQuit(ctx context.Context, p *tea.Program, streams *lifecycle.Workers, stderr io.Writer) error {
	stop := context.AfterFunc(ctx, p.Quit)
	defer stop()
	// streams logs a panic when it happens. The program owns the terminal
	// then, so the line would draw over the UI and be lost on exit.
	streams.SetLogger(slog.New(slog.DiscardHandler))
	ended := make(chan struct{})
	streams.Go("stream failures", func() {
		select {
		case <-streams.Failure():
			p.Quit()
		case <-ended:
		}
	})
	_, err := p.Run()
	// The terminal is restored, so a stream that panics while Run joins the
	// streams is logged where the user can see it.
	streams.SetLogger(nil)
	close(ended)
	if failure := streams.Err(); failure != nil {
		if panicked, ok := errors.AsType[*lifecycle.PanicError](failure); ok {
			_, _ = fmt.Fprintf(stderr, "%s\n", panicked.Stack)
		}
		return failure
	}
	if err == nil && ctx.Err() != nil {
		// Report the cancellation as Bubble Tea reports a context that kills it.
		return fmt.Errorf("%w: %w", tea.ErrProgramKilled, ctx.Err())
	}
	return err
}

// buildRunModel seeds the initial model with the resolved client,
// scope, and view. When the boot path landed on viewProjects, the
// pre-fetched project rows are seeded into the cache maps so the first
// frame renders with stats.
func buildRunModel(opts Options, c *Client, bi bootInit, conns ...daemonConnection) Model {
	m := initialModel(opts)
	m.authCapabilitiesRequired = true
	m.authCapabilitiesReady = false
	// Guard against a typed-nil *Client becoming a non-nil KataAPI:
	// only assign when c carries a value, so m.api stays a true nil
	// interface otherwise and m.api != nil checks remain correct.
	if c != nil {
		m.telemetry = c.telemetry
		m.api = newUndoClient(c)
	}
	m.scope = bi.scope
	m.view = bi.view
	if len(conns) > 0 {
		m.activeDaemon = conns[0].target
		m.daemonTargets = conns[0].catalog
	}
	if len(bi.projects) > 0 {
		m.projectsByID = make(map[int64]string, len(bi.projects))
		m.projectUIDByID = make(map[int64]string, len(bi.projects))
		m.projectIdentByID = make(map[int64]string, len(bi.projects))
		m.projectStats = make(map[int64]ProjectStatsSummary, len(bi.projects))
		for _, r := range bi.projects {
			m.projectsByID[r.ID] = r.Name
			m.projectUIDByID[r.ID] = r.UID
			m.projectIdentByID[r.ID] = r.Name
			if r.Stats != nil {
				m.projectStats[r.ID] = *r.Stats
			}
		}
		m.projectsCursor = cursorForScope(projectsRows(m.projectsByID, m.projectIdentByID, m.projectStats), bi.scope)
	}
	if bi.initialIssue != nil {
		m = m.seedOpenDetail(*bi.initialIssue)
	}
	return m
}

// programOpts returns the tea.ProgramOption slice for tea.NewProgram.
// Alt screen and mouse mode are no longer options here — Bubble Tea v2
// moved them to declarative tea.View fields, set on every frame by
// Model.View.
func programOpts(opts Options) []tea.ProgramOption {
	if opts.Stdout != nil {
		return []tea.ProgramOption{tea.WithOutput(opts.Stdout)}
	}
	return nil
}

// sseProjectScope picks the project_id pointer to thread into startSSE.
// Always returns nil so the SSE stream carries every project's events
// regardless of the current scope. The TUI filters per-message via
// Model.eventAffectsView, so a user who toggles into all-projects mode
// (R binding) sees events from projects that weren't in scope at boot
// without restarting the SSE goroutine.
func sseProjectScope(_ scope) *int64 {
	return nil
}

// bootClient discovers the daemon, constructs the typed HTTP client, the
// streaming-only client used for SSE, and resolves the initial scope.
// Splitting this off Run keeps Run's cyclomatic complexity inside the
// project's ≤8 hard limit and isolates the network preflight from the
// Bubble Tea wiring.
//
// The SSE client is built with no overall Client.Timeout (only a 10s
// response-header ceiling) so a long-lived stream isn't reaped after 5s.
// We re-use NewHTTPClient with ResponseHeaderTimeout instead of building
// a bespoke transport so unix-socket dialing stays in one place.
func bootClient(ctx context.Context, opts Options) (*Client, *http.Client, bootInit, string, daemonConnection, error) {
	conn, err := bootDaemonConnectionForTUI(ctx, opts)
	if err != nil {
		return nil, nil, bootInit{}, "", daemonConnection{}, err
	}
	conn.init, err = applyInitialScopeSelectors(ctx, conn.api, conn.init, opts)
	if err != nil {
		return nil, nil, bootInit{}, "", daemonConnection{}, err
	}
	conn.init, err = resolveInitialIssue(ctx, conn.api, conn.init, opts.InitialIssueRef)
	if err != nil {
		return nil, nil, bootInit{}, "", daemonConnection{}, err
	}
	return conn.api, conn.sseHC, conn.init, conn.endpoint, conn, nil
}

var bootDaemonConnectionForTUI = bootDaemonConnection

type initialIssueAPI interface {
	GetIssueDetail(context.Context, int64, string) (*IssueDetail, error)
	ListProjects(context.Context) ([]ProjectSummary, error)
}

func resolveInitialIssue(
	ctx context.Context, api initialIssueAPI, bi bootInit, ref string,
) (bootInit, error) {
	if ref == "" {
		return bi, nil
	}
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return bootInit{}, fmt.Errorf("%q is not a valid issue ref: %w", ref, err)
	}
	projectID, apiRef, err := resolveInitialIssueTarget(ctx, api, &bi, parsed)
	if err != nil {
		return bootInit{}, err
	}
	detail, err := api.GetIssueDetail(ctx, projectID, apiRef)
	if err != nil {
		return bootInit{}, err
	}
	if detail == nil || detail.Issue == nil {
		return bootInit{}, fmt.Errorf("kata tui %q returned an empty issue response", ref)
	}
	bi.initialIssue = detail.Issue
	return bi, nil
}

func resolveInitialIssueTarget(
	ctx context.Context, api initialIssueAPI, bi *bootInit, ref shortid.Ref,
) (int64, string, error) {
	if ref.Project != "" {
		project, err := findProjectByName(ctx, api, ref.Project)
		if err != nil {
			return 0, "", err
		}
		selectInitialProject(bi, project)
		return project.ID, ref.ShortID, nil
	}
	if bi.scope.projectID == 0 || bi.scope.empty || bi.scope.allProjects {
		return 0, "", fmt.Errorf(
			"no project bound to this workspace; use a qualified ref (e.g. kata#abc4)",
		)
	}
	if ref.ULID != "" {
		return bi.scope.projectID, ref.ULID, nil
	}
	return bi.scope.projectID, ref.ShortID, nil
}

func applyInitialScopeSelectors(
	ctx context.Context, api initialIssueAPI, bi bootInit, opts Options,
) (bootInit, error) {
	qualified, err := initialIssueRefIsQualified(opts.InitialIssueRef)
	if err != nil {
		return bootInit{}, err
	}
	if qualified {
		return bi, nil
	}
	projectName := strings.TrimSpace(opts.ProjectName)
	if projectName == "" {
		return bi, nil
	}
	project, err := findProjectByName(ctx, api, projectName)
	if err != nil {
		return bootInit{}, err
	}
	selectInitialProject(&bi, project)
	return bi, nil
}

func initialIssueRefIsQualified(ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return false, fmt.Errorf("%q is not a valid issue ref: %w", ref, err)
	}
	return parsed.Project != "", nil
}

func selectInitialProject(bi *bootInit, project ProjectSummary) {
	bi.scope = scope{
		projectID:       project.ID,
		projectName:     project.Name,
		workspace:       bi.scope.workspace,
		homeProjectID:   project.ID,
		homeProjectName: project.Name,
	}
	bi.view = viewList
	bi.projects = []ProjectSummaryWithStats{{ProjectSummary: project}}
}

func findProjectByName(
	ctx context.Context, api initialIssueAPI, name string,
) (ProjectSummary, error) {
	projects, err := api.ListProjects(ctx)
	if err != nil {
		return ProjectSummary{}, err
	}
	for _, project := range projects {
		if project.Name == name {
			return project, nil
		}
	}
	return ProjectSummary{}, fmt.Errorf("project %q not found", name)
}

// scope describes the issue-set the TUI is browsing. Exactly one of
// projectID, allProjects, empty is set. The boot path drives the initial
// values; runtime transitions in viewProjects mutate scope before
// transitioning to viewList.
//
// homeProjectID/homeProjectName capture the project bootResolveScope
// picked from the cwd. They're zero when boot landed in viewProjects
// or viewEmpty.
type scope struct {
	projectID       int64
	allProjects     bool
	inbox           bool
	scopeGen        uint64
	empty           bool
	projectName     string
	workspace       string
	homeProjectID   int64
	homeProjectName string
}

// bootInit packages the resolved scope, the initial view, and any
// projects fetched during boot. When the boot path resolves into
// viewProjects, projects holds the rows from ListProjectsWithStats so
// the first frame can render with stats — no second roundtrip. For
// viewList and viewEmpty, projects is nil.
type bootInit struct {
	scope        scope
	view         viewID
	projects     []ProjectSummaryWithStats
	initialIssue *Issue
}

// bootResolveScope picks the initial scope + view from cwd. Spec §4.2:
//
//  1. POST /projects/resolve(cwd) success → single-project scope, viewList.
//  2. project_not_initialized + ≥1 registered project → empty scope,
//     viewProjects (the user browses the workspace). The fetched rows
//     are returned alongside so the model can render with stats on
//     the first frame.
//  3. project_not_initialized + 0 projects → empty scope (sc.empty=true),
//     viewEmpty.
//  4. Any other resolve error → propagate so Run fails loudly. Once we
//     cross the resolve gate (case 2 or 3), the projects-list call is
//     non-optional and a failure there is also treated as boot failure.
//
// On error, the bootInit is the zero value; callers must check err first.
func bootResolveScope(ctx context.Context, c *Client, cwd string) (bootInit, error) {
	return bootResolveScopeWith(ctx, c, cwd, c.ResolveProject)
}

func bootResolveScopePathFree(ctx context.Context, c *Client, cwd string) (bootInit, error) {
	return bootResolveScopeWith(ctx, c, cwd, c.ResolveProjectPathFree)
}

func bootResolveScopeWith(
	ctx context.Context,
	c *Client,
	cwd string,
	resolve func(context.Context, string) (*ResolveResp, error),
) (bootInit, error) {
	rr, err := resolve(ctx, cwd)
	if err == nil {
		return bootInit{
			scope: scope{
				projectID:       rr.Project.ID,
				projectName:     rr.Project.Name,
				workspace:       rr.WorkspaceRoot,
				homeProjectID:   rr.Project.ID,
				homeProjectName: rr.Project.Name,
			},
			// Seed the cache maps with the resolved project so its UID is
			// known from the first frame — the enroll flow's rejoin detection
			// must not wait on the async project-list fetch. The full fetch
			// replaces these maps when it lands.
			projects: []ProjectSummaryWithStats{{
				ID:   rr.Project.ID,
				Name: rr.Project.Name,
				UID:  rr.Project.UID,
			}},
			view: viewList,
		}, nil
	}
	var apiErr *APIError
	if !errors.Is(err, errPathFreeProjectNotInitialized) &&
		(!errors.As(err, &apiErr) || apiErr.Code != "project_not_initialized") {
		return bootInit{}, err
	}
	rows, err := c.ListProjectsWithStats(ctx)
	if err != nil {
		return bootInit{}, err
	}
	if len(rows) == 0 {
		return bootInit{scope: scope{empty: true}, view: viewEmpty}, nil
	}
	return bootInit{view: viewProjects, projects: rows}, nil
}

// errNotATTY indicates the TUI was launched outside a terminal.
var errNotATTY = errors.New("kata tui requires a terminal (stdin/stdout must be a tty)")

// isTerminal reports whether f is connected to a real terminal. We use
// golang.org/x/term so /dev/null and other character devices do not
// pass (an os.ModeCharDevice check would let those through).
func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	return term.IsTerminal(int(f.Fd())) //nolint:gosec // G115: fd fits int on every supported OS.
}

// outputIsTerminal validates the writer the TUI will actually render to.
// A nil opts.Stdout means "use os.Stdout". Only *os.File values can be
// terminals — bytes.Buffer and other in-memory writers always fail this
// check so Run refuses to emit alt-screen control sequences into a sink
// that cannot honor them.
func outputIsTerminal(w io.Writer) bool {
	if w == nil {
		return isTerminal(os.Stdout)
	}
	if f, ok := w.(*os.File); ok {
		return isTerminal(f)
	}
	return false
}
