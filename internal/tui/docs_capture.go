package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	defaultDocsCaptureWidth       = 120
	defaultDocsCaptureHeight      = 30
	defaultDocsCaptureHubDaemon   = "demo-hub"
	normalizedDocsHubAuthority    = "demo-hub.localhost:7777"
	normalizedDocsSpokeAuthority  = "demo-spoke.localhost:7778"
	normalizedDocsULID            = "01D3M0D3M0D3M0D3M0D3M0D3"
	normalizedDocsVersion         = "dev"
	maxDocsCaptureDrainIterations = 256
)

var (
	docsCaptureFixedNow    = time.Date(2026, time.August, 8, 12, 0, 0, 0, time.UTC)
	docsCaptureULIDPattern = regexp.MustCompile(`01[0-9A-HJKMNP-TV-Z]{24}`)
)

// DocsCaptureOptions configures programmatic capture of documentation TUI frames
// against live disposable daemons.
type DocsCaptureOptions struct {
	Workspace       string
	ProjectName     string
	InitialIssueRef string
	HubDaemonName   string
	HubAuthority    string
	SpokeAuthority  string
	Width           int
	Height          int
}

// DocsCaptureFrame holds one normalized ANSI terminal frame ready for SVG rendering.
type DocsCaptureFrame struct {
	Name string
	ANSI string
}

// CaptureDocsScreenshots drives the real TUI model through the documented issue
// hierarchy and federation enrollment flows against live disposable daemons and
// returns deterministic viewport-sized ANSI frames without terminal scraping.
func CaptureDocsScreenshots(ctx context.Context, opts DocsCaptureOptions) ([]DocsCaptureFrame, error) {
	if opts.Width <= 0 {
		opts.Width = defaultDocsCaptureWidth
	}
	if opts.Height <= 0 {
		opts.Height = defaultDocsCaptureHeight
	}
	if opts.HubDaemonName == "" {
		opts.HubDaemonName = defaultDocsCaptureHubDaemon
	}

	prevMode, prevDark := activeColorMode, activeHasDarkBackground
	prevTickAfter := tickAfter
	prevRenderNow := renderNow
	prevVersion := kataVersion
	defer func() {
		kataVersion = prevVersion
		renderNow = prevRenderNow
		tickAfter = prevTickAfter
		applyColorMode(prevMode, prevDark)
	}()

	// Disable real timers and pin the render clock and version so Init/Update
	// commands settle synchronously and timestamps or build versions never drift.
	tickAfter = func(time.Duration, func(time.Time) tea.Msg) tea.Cmd { return nil }
	renderNow = func() time.Time { return docsCaptureFixedNow }
	kataVersion = normalizedDocsVersion

	tuiOpts := Options{
		Workspace:       opts.Workspace,
		ProjectName:     opts.ProjectName,
		InitialIssueRef: opts.InitialIssueRef,
	}
	c, _, bi, _, conn, err := bootClient(ctx, tuiOpts)
	if err != nil {
		return nil, fmt.Errorf("boot TUI client: %w", err)
	}

	m := buildRunModel(tuiOpts, c, bi, conn)
	defer m.detail.cancelReads()
	// Force dark palette after initialModel() runs applyDefaultColorMode().
	applyColorMode(colorDark, true)
	m.connGen = 1
	m.toastNow = func() time.Time { return docsCaptureFixedNow }
	// Disconnect the SSE bridge so waitForSSE terminates immediately and no
	// background SSE toast races with captured frames.
	m.sseCh = nil

	m, err = stepDocsModel(ctx, m, tea.WindowSizeMsg{Width: opts.Width, Height: opts.Height})
	if err != nil {
		return nil, fmt.Errorf("resize TUI to %dx%d: %w", opts.Width, opts.Height, err)
	}
	m, err = drainDocsCmds(ctx, m, m.Init())
	if err != nil {
		return nil, fmt.Errorf("initialize TUI model: %w", err)
	}
	if err := checkDocsBootSettled(m, opts.InitialIssueRef != ""); err != nil {
		return nil, err
	}

	// Keep row ordering independent of sub-millisecond wall-clock ties during seeding.
	slices.SortStableFunc(m.list.issues, compareDocsCaptureIssues)
	m.list = m.list.restoreCursorToSelection()

	frames := make([]DocsCaptureFrame, 0, 6)
	capture := func(name string, cur Model) {
		raw := normalizeDocsCaptureModel(cur).viewContent()
		normalized := normalizeDocsCaptureANSI(raw, opts.HubAuthority, opts.SpokeAuthority, opts.Width, opts.Height)
		frames = append(frames, DocsCaptureFrame{Name: name, ANSI: normalized})
	}

	m, err = captureHeroFrame(ctx, m, opts.InitialIssueRef != "", capture)
	if err != nil {
		return nil, err
	}
	m, err = captureFederationFrames(ctx, m, opts, capture)
	if err != nil {
		return nil, err
	}
	return frames, nil
}

func captureHeroFrame(
	ctx context.Context,
	m Model,
	openedDetail bool,
	capture func(string, Model),
) (Model, error) {
	if openedDetail {
		var err error
		m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if err != nil {
			return m, fmt.Errorf("return from initial detail view: %w", err)
		}
		if m.view != viewList {
			return m, fmt.Errorf("expected viewList after Escape, got view=%v", m.view)
		}
	}
	var err error
	m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyRight})
	if err != nil {
		return m, fmt.Errorf("expand root issue in list view: %w", err)
	}
	if len(m.list.expanded) == 0 {
		return m, errors.New("pressing Right on the root issue did not expand any hierarchy row")
	}
	capture("tui/hero", m)
	return m, nil
}

func captureFederationFrames(
	ctx context.Context,
	m Model,
	opts DocsCaptureOptions,
	capture func(string, Model),
) (Model, error) {
	var err error

	// Open federation list view (F).
	m, err = stepDocsModel(ctx, m, docsKeyRune('F'))
	if err != nil {
		return m, fmt.Errorf("open federation view: %w", err)
	}
	if err := requireFederationState(m, federationModeList, "open federation list"); err != nil {
		return m, err
	}
	if m.federation.loading {
		return m, errors.New("federation list still loading after draining commands")
	}
	capture("federation-tui/list", m)

	// Start enrollment (n) and confirm the pre-selected local spoke project (Enter).
	m, err = stepDocsModel(ctx, m, docsKeyRune('n'))
	if err != nil {
		return m, fmt.Errorf("start federation enrollment: %w", err)
	}
	if err := requireFederationState(m, federationModeSelectLocalProject, "start enrollment"); err != nil {
		return m, err
	}
	localRows := federationLocalProjectRows(m)
	if len(localRows) == 0 {
		return m, errors.New("no local project choices available for federation enrollment")
	}
	selectedLocal := localRows[clampFederationIndex(m.federation.localProjectCursor, len(localRows), 0)]
	if opts.ProjectName != "" && (selectedLocal.createReplica || selectedLocal.project.Name != opts.ProjectName) {
		return m, fmt.Errorf("expected pre-selected local project %q, got %q (createReplica=%t)",
			opts.ProjectName, selectedLocal.project.Name, selectedLocal.createReplica)
	}
	m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if err != nil {
		return m, fmt.Errorf("select local spoke project: %w", err)
	}
	if err := requireFederationState(m, federationModeSelectHub, "select local spoke project"); err != nil {
		return m, err
	}
	capture("federation-tui/select-hub", m)

	// Move cursor to the configured demo hub daemon and select it.
	m, err = moveToFederationHub(ctx, m, opts.HubDaemonName)
	if err != nil {
		return m, err
	}
	m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if err != nil {
		return m, fmt.Errorf("select hub daemon %q: %w", opts.HubDaemonName, err)
	}
	if err := requireFederationState(m, federationModeSelectHubProject, "select hub daemon"); err != nil {
		return m, err
	}
	if m.federation.hubProjectsLoading {
		return m, errors.New("hub projects still loading after draining commands")
	}
	if len(m.federation.hubProjects) == 0 {
		return m, fmt.Errorf("hub daemon %q returned no hub projects", opts.HubDaemonName)
	}
	capture("federation-tui/select-hub-project", m)

	// Open enrollment preview (Enter).
	m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if err != nil {
		return m, fmt.Errorf("open enrollment preview: %w", err)
	}
	if err := requireFederationState(m, federationModePreview, "open enrollment preview"); err != nil {
		return m, err
	}
	if m.federation.draft.BlockedReason != "" {
		return m, fmt.Errorf("enrollment preview blocked: %s", m.federation.draft.BlockedReason)
	}
	capture("federation-tui/preview", m)

	// Confirm enrollment (and typed adoption confirmation if required).
	m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if err != nil {
		return m, fmt.Errorf("confirm enrollment preview: %w", err)
	}
	if m.federation.mode == federationModeAdoptConfirm {
		confirmName := m.federation.draft.SpokeProjectName
		for _, r := range confirmName {
			m, err = stepDocsModel(ctx, m, docsKeyRune(r))
			if err != nil {
				return m, fmt.Errorf("type adoption confirmation: %w", err)
			}
		}
		m, err = stepDocsModel(ctx, m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if err != nil {
			return m, fmt.Errorf("submit adoption confirmation: %w", err)
		}
	}
	if err := requireFederationState(m, federationModeResult, "complete enrollment"); err != nil {
		return m, err
	}
	if m.federation.op.running {
		return m, errors.New("federation enrollment still running after draining commands")
	}
	if m.federation.loading {
		return m, errors.New("federation status refresh still loading after enrollment")
	}
	if m.federation.op.enroll.Metadata.ProjectUID == "" {
		return m, errors.New("enrollment result missing hub project UID")
	}
	capture("federation-tui/result", m)
	return m, nil
}

func moveToFederationHub(ctx context.Context, m Model, wantName string) (Model, error) {
	rows := federationHubRows(m)
	if len(rows) == 0 {
		return m, errors.New("no hub daemons available in catalog")
	}
	for range len(rows) {
		cur := rows[clampFederationIndex(m.federation.hubCursor, len(rows), 0)]
		if daemonName(cur.target) == wantName {
			return m, nil
		}
		var err error
		m, err = stepDocsModel(ctx, m, docsKeyRune('j'))
		if err != nil {
			return m, fmt.Errorf("move hub cursor: %w", err)
		}
	}
	return m, fmt.Errorf("hub daemon %q not found in federation catalog", wantName)
}

func checkDocsBootSettled(m Model, expectDetail bool) error {
	if !m.authCapabilitiesReady {
		return errors.New("auth capabilities did not settle during TUI boot")
	}
	if status := m.activeConnectionStatus(); status != "" {
		return fmt.Errorf("unexpected active connection banner after TUI boot: %s", status)
	}
	if m.list.loading {
		return errors.New("initial issue list still loading after draining Init commands")
	}
	if m.list.err != nil {
		return fmt.Errorf("initial issue list load failed: %w", m.list.err)
	}
	if len(m.list.issues) == 0 {
		return errors.New("initial issue list is empty")
	}
	if expectDetail && m.view != viewDetail {
		return fmt.Errorf("expected initial viewDetail for InitialIssueRef, got view=%v", m.view)
	}
	return nil
}

func requireFederationState(m Model, wantMode federationMode, step string) error {
	if m.view != viewFederation {
		return fmt.Errorf("%s: expected viewFederation, got view=%v", step, m.view)
	}
	if m.federation.err != nil {
		return fmt.Errorf("%s: federation error: %w", step, m.federation.err)
	}
	if m.federation.op.err != nil {
		return fmt.Errorf("%s: federation operation error: %w", step, m.federation.op.err)
	}
	if m.federation.mode != wantMode {
		return fmt.Errorf("%s: expected federation mode %d, got %d", step, wantMode, m.federation.mode)
	}
	return nil
}

func docsKeyRune(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func stepDocsModel(ctx context.Context, m Model, msg tea.Msg) (Model, error) {
	next, cmd := m.Update(msg)
	nm, ok := next.(Model)
	if !ok {
		return m, fmt.Errorf("unexpected tea.Model type %T", next)
	}
	return drainDocsCmds(ctx, nm, cmd)
}

func drainDocsCmds(ctx context.Context, m Model, initial tea.Cmd) (Model, error) {
	if initial == nil {
		return m, nil
	}
	queue := []tea.Cmd{initial}
	steps := 0
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		steps++
		if steps > maxDocsCaptureDrainIterations {
			return m, fmt.Errorf("exceeded %d drained TUI commands without settling", maxDocsCaptureDrainIterations)
		}
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		msg := cur()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		next, nextCmd := m.Update(msg)
		nm, ok := next.(Model)
		if !ok {
			return m, fmt.Errorf("unexpected tea.Model type %T", next)
		}
		m = nm
		if nextCmd != nil {
			queue = append(queue, nextCmd)
		}
	}
	return m, nil
}

func compareDocsCaptureIssues(a, b Issue) int {
	if c := cmp.Compare(b.Revision, a.Revision); c != 0 {
		return c
	}
	if c := cmp.Compare(b.ID, a.ID); c != 0 {
		return c
	}
	return cmp.Compare(a.Title, b.Title)
}

func normalizeDocsCaptureModel(m Model) Model {
	m.toastNow = func() time.Time { return docsCaptureFixedNow }

	if len(m.list.issues) > 0 {
		order := make([]int, len(m.list.issues))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int {
			ia, ib := m.list.issues[a], m.list.issues[b]
			if c := cmp.Compare(ia.ID, ib.ID); c != 0 {
				return c
			}
			if c := cmp.Compare(ia.Title, ib.Title); c != 0 {
				return c
			}
			return cmp.Compare(ia.UID, ib.UID)
		})

		shortByKey := make(map[issueKey]string, len(m.list.issues))
		shortByUID := make(map[string]string, len(m.list.issues))
		for rank, idx := range order {
			iss := m.list.issues[idx]
			stable := fmt.Sprintf("k%03d", rank+1)
			shortByKey[issueKey{projectID: iss.ProjectID, shortID: iss.ShortID}] = stable
			if iss.UID != "" {
				shortByUID[iss.UID] = stable
			}
		}

		issues := slices.Clone(m.list.issues)
		for i := range issues {
			iss := issues[i]
			oldShort := iss.ShortID
			if stable, ok := shortByKey[issueKey{projectID: iss.ProjectID, shortID: oldShort}]; ok {
				iss.ShortID = stable
				iss.QualifiedID = replaceQualifiedShortID(iss.QualifiedID, oldShort, stable)
			}
			if iss.Parent != nil {
				parent := *iss.Parent
				oldParentShort := parent.ShortID
				if stable, ok := shortByUID[parent.UID]; ok {
					parent.ShortID = stable
					parent.QualifiedID = replaceQualifiedShortID(parent.QualifiedID, oldParentShort, stable)
				}
				iss.Parent = &parent
			}
			iss.CreatedAt = docsCaptureFixedNow
			iss.UpdatedAt = docsCaptureFixedNow
			if iss.ClosedAt != nil {
				iss.ClosedAt = new(docsCaptureFixedNow)
			}
			issues[i] = iss
		}
		m.list.issues = issues

		if len(m.list.expanded) > 0 {
			expanded := make(expansionSet, len(m.list.expanded))
			for key, ok := range m.list.expanded {
				if stable, mapped := shortByKey[key]; mapped {
					key.shortID = stable
				}
				expanded[key] = ok
			}
			m.list.expanded = expanded
		}
	}

	if len(m.federation.statuses) > 0 {
		statuses := slices.Clone(m.federation.statuses)
		for i := range statuses {
			if statuses[i].LastSuccessfulSyncAt != nil {
				statuses[i].LastSuccessfulSyncAt = new(docsCaptureFixedNow)
			}
			if len(statuses[i].ActiveQuarantines) > 0 {
				qs := slices.Clone(statuses[i].ActiveQuarantines)
				for j := range qs {
					qs[j].CreatedAt = docsCaptureFixedNow
				}
				statuses[i].ActiveQuarantines = qs
			}
		}
		m.federation.statuses = statuses
	}

	return m
}

func replaceQualifiedShortID(qualified, oldShort, newShort string) string {
	if qualified == "" || oldShort == "" {
		return qualified
	}
	suffix := "#" + oldShort
	if prefix, ok := strings.CutSuffix(qualified, suffix); ok {
		return prefix + "#" + newShort
	}
	return qualified
}

func normalizeDocsCaptureANSI(raw, hubAuthority, spokeAuthority string, width, height int) string {
	out := raw
	if hubAuthority != "" {
		out = strings.ReplaceAll(out, hubAuthority, normalizedDocsHubAuthority)
	}
	if spokeAuthority != "" {
		out = strings.ReplaceAll(out, spokeAuthority, normalizedDocsSpokeAuthority)
	}
	out = docsCaptureULIDPattern.ReplaceAllString(out, normalizedDocsULID)

	lines := strings.Split(out, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for i, line := range lines {
		if ansi.StringWidth(line) > width {
			lines[i] = ansi.Truncate(line, width, "")
		}
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n") + "\n"
}
