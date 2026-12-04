package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

const federationRestoreGuide = "https://katatracker.com/docs/operations/backup-restore/"

// restoredHubLastError is the error a spoke stores after pulling from a hub
// restored from an older backup.
func restoredHubLastError() string {
	hint := "If the administrator restored a backup, run `kata federation leave <project>` on this computer. Get a fresh `kata federation join` command from the hub administrator and run it without `--adopt-existing`. Changes the backup lost stay on this computer and aren't sent back.\\n\\nIf the administrator is rebuilding the hub's local project copy, wait for its next successful sync, then retry. Ask the administrator which operation ran if you're unsure.\\n\\nRestore guide: " + federationRestoreGuide
	return `error executing request: error sending request: hub /api/v1/projects/2/federation/events returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"` + db.ErrFederationCursorAhead.Error() + `","hint":"` + hint + `"}}`
}

func restoredHubDetailModel(width, height int) Model {
	message := restoredHubLastError()
	status := federationStatusFixture("spoke-project", "spoke")
	at := time.Date(2026, 6, 2, 12, 5, 0, 0, time.UTC)
	status.LastError, status.LastErrorAt = &message, &at
	status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
	m := setupFederationViewWithStatuses(status)
	m.federation.mode = federationModeDetail
	m.width, m.height = width, height
	return m
}

func TestFederationDetailKeepsHeaderWhileScrollingRestoredHubError(t *testing.T) {
	defer snapshotInit(t)()
	m := restoredHubDetailModel(32, 24)
	m.authCapabilitiesRequired, m.authCapabilitiesReady, m.sseStatus = true, true, sseReconnecting
	for press := range 40 {
		rows := strings.Split(stripANSI(m.viewContent()), "\n")
		require.Contains(t, rows[0], "kata / federation", "press %d", press)
		require.Contains(t, rows[1], "federation_cursor_ahead", "press %d", press)
		for _, row := range rows {
			require.NotContains(t, row, `{"`, "press %d", press)
			require.NotContains(t, row, `"}}`, "press %d", press)
			require.LessOrEqual(t, ansi.StringWidth(row), m.width, "press %d: %q", press, row)
		}
		m, _ = m.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyDown})
	}
}

func TestFederationDetailJoinedPushAndPullErrors(t *testing.T) {
	defer snapshotInit(t)()
	m := restoredHubDetailModel(80, 24)
	joined := `hub push: {"status":409,"error":{"code":"unsupported_federation_schema","message":"upgrade required"}}` + "\n" + *m.federation.statuses[0].LastError
	m.federation.statuses[0].LastError = &joined
	screens, _ := federationDetailScreens(t, m)
	all := flatScreen(strings.Join(screens, "\n"))
	require.Contains(t, all, "federation_cursor_ahead")
	require.Contains(t, all, "upgrade required")
	require.Contains(t, all, "If the administrator restored a backup")
	require.NotContains(t, all, `{"status"`)
}

// federationDetailScreens presses Down until the detail stops scrolling and
// returns each screen as rendered, then the model at the bottom.
func federationDetailScreens(t *testing.T, m Model) ([]string, Model) {
	t.Helper()
	screens := []string{renderFederation(m)}
	for {
		require.LessOrEqual(t, len(strings.Split(screens[len(screens)-1], "\n")), m.height)
		offset := m.federation.detailScroll
		m, _ = m.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyDown})
		if m.federation.detailScroll == offset {
			return screens, m
		}
		screens = append(screens, renderFederation(m))
	}
}

func flatScreen(screen string) string {
	return strings.Join(strings.Fields(stripANSI(screen)), " ")
}

func TestFederationDetailFitsEachRecoveryPathOnOneScreen(t *testing.T) {
	defer snapshotInit(t)()
	screens, _ := federationDetailScreens(t, restoredHubDetailModel(32, 24))
	path1 := "If the administrator restored a backup, run `kata federation leave <project>` on this computer. Get a fresh `kata federation join` command from the hub administrator and run it without `--adopt-existing`. Changes the backup lost stay on this computer and aren't sent back."
	path2 := "If the administrator is rebuilding the hub's local project copy, wait for its next successful sync, then retry. Ask the administrator which operation ran if you're unsure. Restore guide:"
	require.True(t, slices.ContainsFunc(screens, func(s string) bool { return strings.Contains(flatScreen(s), path1) }))
	i := slices.IndexFunc(screens, func(s string) bool {
		return strings.Contains(flatScreen(s), path2) && strings.Contains(stripANSI(s), "backup-restore/")
	})
	require.GreaterOrEqual(t, i, 0)
	var guide, opens []string
	for row := range strings.SplitSeq(screens[i], "\n") {
		if strings.Contains(row, "\x1b]8;") {
			open, _, _ := strings.Cut(row, "\x07")
			require.True(t, strings.HasSuffix(open, ";"+federationRestoreGuide), "row links the full address: %q", row)
			require.True(t, strings.HasSuffix(stripANSI(row), "/"), row)
			guide, opens = append(guide, stripANSI(row)), append(opens, open)
		}
	}
	// Bubble Tea's renderer resets a link at a row's end without forgetting
	// it, so a row whose link equals the row above is drawn unlinked.
	require.Equal(t, len(opens), len(slices.Compact(slices.Clone(opens))), "adjacent guide rows need distinct links")
	require.Greater(t, len(guide), 1, "the address wraps at 32 columns")
	require.Equal(t, federationRestoreGuide, strings.Join(guide, ""))
}

func TestFederationDetailReachesEveryFieldInOrder(t *testing.T) {
	defer snapshotInit(t)()
	labels := []string{"Federation for active daemon:", "selected project:", "last error:", "returned 409", "embedding: waiting", "spoke-project", "hub URL:", "hub project ID:", "hub project UID:", "actor:", "capabilities:", "push enabled:", "credential:", "allow_insecure:", "pull cursor:", "push cursor:", "pending push:", "pending push high water:", "pending claims:", "live claims:", "quarantine count:", "quarantine #7:", "reset blocker:", "claim violations:", "last pull success:", "last push success:", "last sync success:"}
	for _, width := range []int{32, 80} {
		m := restoredHubDetailModel(width, 24)
		screens, bottom := federationDetailScreens(t, m)
		header, _, footer := federationDetailLayout(m, m.federation.statuses[0])
		var body []string
		for offset, screen := range screens {
			rows := strings.Split(stripANSI(screen), "\n")
			require.Contains(t, rows[1], "error: federation_cursor_ahead")
			for i, row := range rows[len(header) : len(rows)-len(footer)-1] {
				if offset+i >= len(body) {
					body = append(body, row)
				}
			}
		}
		require.NotContains(t, stripANSI(screens[len(screens)-1]), "...", "width %d", width)
		page, at := strings.Join(body, "\n"), 0
		for _, label := range labels {
			next := strings.Index(page[at:], label)
			require.GreaterOrEqual(t, next, 0, "width %d: %q after offset %d", width, label, at)
			at += next + len(label)
		}
		top := bottom
		for range len(screens) - 1 {
			top, _ = top.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
		}
		require.Equal(t, screens[0], renderFederation(top), "width %d", width)

		bottom.height = 30
		resized := strings.Split(renderFederation(bottom), "\n")
		require.Len(t, resized, 30)
		require.Contains(t, stripANSI(strings.Join(resized, "\n")), "last sync success:")
		up, _ := bottom.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
		require.NotEqual(t, renderFederation(bottom), renderFederation(up), "width %d: first Up after resize scrolls", width)
	}
}

func TestFederationDetailShowsUndecodedErrorsAsStored(t *testing.T) {
	defer snapshotInit(t)()
	for _, message := range []string{
		"dial tcp 192.0.2.1:7777: connection refused",
		"hub /api/v1/projects/2/federation/events returned 502: {not json",
		`hub /api/v1/projects/2/federation/events returned 409: {"status":409,"error":{"message":"no code"}}`,
		`hub /api/v1/projects/2/federation/events returned 404: {"status":404,"error":{"code":"project_not_found","message":"project not found","hint":"Rejoin the project"}}`,
	} {
		m := restoredHubDetailModel(32, 100)
		rows := federationSpokeStatuses(m.federation.statuses)
		rows[0].LastError = &message
		m.federation.statuses = rows
		page := stripANSI(renderFederation(m))
		require.NotContains(t, strings.Split(page, "\n")[1], "error:", message)
		require.Contains(t, strings.Join(strings.Fields(page), ""), strings.ReplaceAll("last error: 2026-06-02 12:05:00Z "+message, " ", ""))
	}
	m := restoredHubDetailModel(32, 100)
	m.federation.statuses[0].LastError = nil
	page := stripANSI(renderFederation(m))
	require.Len(t, strings.Split(page, "\n")[0:2], 2)
	require.Contains(t, page, "last error: -")
	require.NotContains(t, strings.Split(page, "\n")[1], "error:")
}

// federationDetailRows presses Down to the bottom and returns every row above
// the footer shown on the way, checking each fits the terminal.
func federationDetailRows(t *testing.T, m Model) []string {
	t.Helper()
	screens, _ := federationDetailScreens(t, m)
	_, _, footer := federationDetailLayout(m, m.federation.statuses[0])
	var rows []string
	for _, screen := range screens {
		lines := strings.Split(stripANSI(screen), "\n")
		for _, row := range lines[:len(lines)-len(footer)] {
			require.LessOrEqual(t, ansi.StringWidth(row), m.width, "%q", row)
			rows = append(rows, row)
		}
	}
	return rows
}

func TestFederationDetailKeepsRestoredHubErrorReachableInShortTerminal(t *testing.T) {
	defer snapshotInit(t)()
	page := flatScreen(strings.Join(federationDetailRows(t, restoredHubDetailModel(32, 5)), "\n"))
	require.Contains(t, page, "error: federation_cursor_ahead")
	require.Contains(t, page, "If the administrator restored a backup")
	require.Contains(t, page, "last sync success:")
}

func TestFederationDetailWrapsRestoredHubErrorInNarrowTerminal(t *testing.T) {
	defer snapshotInit(t)()
	page := strings.Join(strings.Fields(strings.Join(federationDetailRows(t, restoredHubDetailModel(20, 24)), "")), "")
	require.Contains(t, page, "error:federation_cursor_ahead")
	require.Contains(t, page, "lasterror:2026-06-0212:05:00Z")
}
