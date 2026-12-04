// Package tui implements the kata terminal UI built on Bubble Tea.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/lifecycle"
	"go.kenn.io/kata/internal/shortid"
	"go.uber.org/fx"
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

func (s *sseRestartState) cancelCurrent() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	cancel()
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
//
// Run is an fx application: constructors validate the options, boot the
// daemon connection and build the model and program; hooks start the event
// stream and the program and stop them again on every exit path.
func Run(ctx context.Context, opts Options) error {
	app, err := lifecycle.New(ctx, nil,
		fx.Supply(opts),
		fx.Provide(
			checkRunOptions,
			func(opts checkedOptions) (daemonConnection, error) { return bootClient(ctx, opts.Options) },
			newRunWorkers,
			func(workers *lifecycle.Workers) *sseRestartState {
				return newSSERestartState(ctx, func() {}, sseWorkerStarter(workers))
			},
			newRunModel,
			newProgram,
		),
		fx.Invoke(subscribeSSE, reportSession, func(lc fx.Lifecycle, sd fx.Shutdowner, workers *lifecycle.Workers, p *tea.Program) {
			runProgram(ctx, lc, sd, workers, p)
		}),
	)
	if err != nil {
		return err
	}
	return app.Run(ctx)
}

// checkedOptions are Options that passed checkRunOptions.
type checkedOptions struct{ Options }

func checkRunOptions(opts Options) (checkedOptions, error) {
	if opts.Limit != nil {
		if err := config.ValidateTUILimit(*opts.Limit); err != nil {
			return checkedOptions{}, fmt.Errorf("tui limit %w", err)
		}
	}
	if !isTerminal(os.Stdin) || !outputIsTerminal(opts.Stdout) {
		return checkedOptions{}, errNotATTY
	}
	return checkedOptions{opts}, nil
}

// newRunWorkers owns the event-stream and program goroutines. Its stop hook
// runs last, so it joins them after every other hook has stopped them.
func newRunWorkers(lc fx.Lifecycle) *lifecycle.Workers {
	workers := lifecycle.NewWorkers()
	workers.Attach(lc)
	return workers
}

func sseWorkerStarter(workers *lifecycle.Workers) sseStarter {
	return func(ctx context.Context, hc *http.Client, endpoint string, projectID *int64, ch chan tea.Msg, gen uint64) {
		workers.Go("event stream", func() { startSSEForConnection(ctx, hc, endpoint, projectID, ch, gen) })
	}
}

func newRunModel(opts checkedOptions, conn daemonConnection, sse *sseRestartState) Model {
	m := buildRunModel(opts.Options, conn.api, conn.init, conn)
	m.connGen = 1
	m.sseRestart = sse.restart
	return m
}

func newProgram(opts checkedOptions, m Model) *tea.Program {
	return tea.NewProgram(m, programOpts(opts.Options)...)
}

// subscribeSSE opens the booted connection's event stream at startup and
// cancels whichever stream is current at shutdown.
func subscribeSSE(lc fx.Lifecycle, sse *sseRestartState, conn daemonConnection, m Model) {
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			sse.restart(conn, m.connGen, m.sseCh)()
			return nil
		},
		OnStop: func(context.Context) error {
			sse.cancelCurrent()
			return nil
		},
	})
}

// reportSession reports how long the program ran. It is registered before
// runProgram, so it starts just before the program and stops just after it.
func reportSession(lc fx.Lifecycle, conn daemonConnection) {
	var started atomic.Pointer[time.Time]
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			now := time.Now()
			started.Store(&now)
			return nil
		},
		OnStop: func(context.Context) error {
			if at := started.Load(); at != nil {
				conn.api.ReportSessionEnded(time.Since(*at))
			}
			return nil
		},
	})
}

// runProgram runs the Bubble Tea program until the user quits, then asks the
// application to shut down. Its stop hook quits the program and returns the
// program's error, which Run returns.
func runProgram(ctx context.Context, lc fx.Lifecycle, sd fx.Shutdowner, workers *lifecycle.Workers, p *tea.Program) {
	var (
		done   atomic.Pointer[chan struct{}]
		runErr error
	)
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			finished := make(chan struct{})
			if !workers.Go("program", func() {
				defer close(finished)
				_, runErr = p.Run()
				_ = sd.Shutdown()
			}) {
				return errors.New("tui program not started: shutdown already began")
			}
			done.Store(&finished)
			return nil
		},
		// The stop context's deadline is ignored: Bubble Tea restores the
		// terminal before Run returns, and stopping must not finish first.
		OnStop: func(context.Context) error {
			finished := done.Load()
			if finished == nil {
				return nil
			}
			p.Quit()
			<-*finished
			if runErr == nil && ctx.Err() != nil {
				// A cancelled caller context ends the program as Bubble Tea
				// reports a context that kills it.
				return fmt.Errorf("%w: %w", tea.ErrProgramKilled, ctx.Err())
			}
			return runErr
		},
	})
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
//
// The program gets no context: runProgram's stop hook quits it, so Bubble Tea
// shuts down gracefully and joins its input reader before Run returns.
func programOpts(opts Options) []tea.ProgramOption {
	if opts.Stdout == nil {
		return nil
	}
	return []tea.ProgramOption{tea.WithOutput(opts.Stdout)}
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

// bootClient discovers the daemon and returns the connection: the typed HTTP
// client, the streaming-only client used for SSE, and the resolved initial
// scope.
//
// The SSE client is built with no overall Client.Timeout (only a 10s
// response-header ceiling) so a long-lived stream isn't reaped after 5s.
// We re-use NewHTTPClient with ResponseHeaderTimeout instead of building
// a bespoke transport so unix-socket dialing stays in one place.
func bootClient(ctx context.Context, opts Options) (daemonConnection, error) {
	conn, err := bootDaemonConnectionForTUI(ctx, opts)
	if err != nil {
		return daemonConnection{}, err
	}
	conn.init, err = applyInitialScopeSelectors(ctx, conn.api, conn.init, opts)
	if err != nil {
		return daemonConnection{}, err
	}
	conn.init, err = resolveInitialIssue(ctx, conn.api, conn.init, opts.InitialIssueRef)
	if err != nil {
		return daemonConnection{}, err
	}
	return conn, nil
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
