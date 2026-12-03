package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/mattn/go-runewidth"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

func TestFederationDetailShowsEmbeddingReuseAndProducer(t *testing.T) {
	defer snapshotInit(t)()
	status := federationStatusFixture("shared-project", "spoke")
	status.Embedding = &api.FederationEmbeddingStatus{
		State: "reused", ArtifactLimit: 32, Limited: true,
		Producer:  &db.ProjectEmbeddingProducer{ProducerInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", Recipe: embedding.ArtifactIdentity{Model: "example-model", Dimensions: 2}},
		Artifacts: []api.FederationEmbeddingArtifactStatus{{State: "generated"}, {State: "reused"}, {State: "incompatible"}, {State: "stored_unindexed"}},
	}
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.federation.cursor = 0
	model.width, model.height = 100, 80
	page := stripANSI(renderFederation(model))
	for _, want := range []string{"embedding: reused", "embedding producer: 01HZNQ7VFPK1XGD8R5MABCD4EA", "embedding recipe: example-model / 2 dimensions", "generated=1", "reused=1", "incompatible=1", "stored_unindexed=1", "4 retained / 32 limit (limited)"} {
		require.Contains(t, page, want)
	}
	t.Logf("Federation detail:\n%s", page)
}

func TestFederationDetailScrollRevealsHiddenFields(t *testing.T) {
	for _, width := range []int{32, 80} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			message := `hub returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"cursor ahead","hint":"rejoin after a restore"}}`
			status := federationStatusFixture("shared-project", "spoke")
			status.LastError = &message
			status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
			model := setupFederationViewWithStatuses(status)
			model.federation.mode = federationModeDetail
			model.width, model.height = width, 22
			var pages strings.Builder
			for range 80 {
				model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyDown})
				pages.WriteString(stripANSI(model.viewContent()))
			}
			page := stripANSI(model.viewContent())
			require.Contains(t, pages.String(), "hub project UID:")
			require.Contains(t, pages.String(), "embedding:")
			require.LessOrEqual(t, len(strings.Split(page, "\n")), model.height)
			model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
			require.NotEqual(t, page, stripANSI(model.viewContent()))
			for range 80 {
				model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
			}
			require.Contains(t, stripANSI(model.viewContent()), "cursor ahead")
		})
	}
}

func TestFederationDetailWrapsLastError(t *testing.T) {
	message := "federation push quarantined\nerror executing request: error sending request: hub /api/v1/projects/1/federation/events returned 409: {\"status\":409,\"error\":{\"code\":\"federation_cursor_ahead\",\"message\":\"this spoke's cursor is ahead of its hub's history\",\"hint\":\"If the hub was restored from a backup, reconnect the spoke as the backup and restore guide describes. If the hub is still replaying a replica reset, let the hub complete a successful sync, then retry.\"}}"
	status := federationStatusFixture("shared-project", "spoke")
	status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
	status.LastError = &message
	status.PendingPushCount = 3
	status.ActiveQuarantineCount = 1
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	status.LastErrorAt = &at
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 80, 24
	page := stripANSI(renderFederation(model))
	for _, want := range []string{"hub URL: " + status.HubURL, "credential: present", "pending push: 3", "pending claims:", "live claims:", "quarantine count: 1", "reset blocker:", "last pull success:", "last push success:", "last sync success:"} {
		require.Contains(t, page, want)
	}
	require.Contains(t, page, "last error: ")
	_, errorBlock, _ := strings.Cut(page, "last error: ")
	errorBlock, _, _ = strings.Cut(errorBlock, "\n\n")
	require.True(t, strings.HasPrefix(errorBlock, "2026-12-02 12:00:00Z: "))
	for _, line := range strings.Split(errorBlock, "\n")[1:] {
		require.True(t, strings.HasPrefix(line, "            "), "%q", line)
	}
	require.Contains(t, errorBlock, "federation push quarantined")
	require.Contains(t, strings.Join(strings.Fields(errorBlock), " "), "this spoke's cursor is ahead of its hub's history")
	require.Contains(t, strings.Join(strings.Fields(errorBlock), " "), "If the hub was restored from a backup, reconnect the spoke as the backup and restore guide describes.")
	require.Contains(t, strings.Join(strings.Fields(errorBlock), " "), "If the hub is still replaying a replica reset, let the hub complete a successful sync, then retry.")
	for line := range strings.SplitSeq(errorBlock, "\n") {
		require.LessOrEqual(t, runewidth.StringWidth(line), 80)
	}
}

func TestFederationDetailRecoveryAtNarrowWidth(t *testing.T) {
	message := `hub returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"this spoke's cursor is ahead of its hub's history","hint":"After a restore, rejoin: https://katatracker.com/docs/operations/backup-restore/ (during a replica reset, wait for the hub to sync)."}}`
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	status.LastErrorAt = &at
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 32, 22
	page := stripANSI(model.viewContent())
	flat := strings.Join(strings.Fields(page), " ")
	for _, want := range []string{"kata / federation", "this spoke's cursor is ahead of its hub's history", "After a restore, rejoin:", "during a replica reset, wait for the hub to sync", "pending push: 3", "quarantine count: 1", "last sync success:", "..."} {
		require.Contains(t, flat, want)
	}
	require.Contains(t, strings.ReplaceAll(page, "\n", ""), status.HubURL)
	require.Contains(t, flat, "hub's history. After a restore")
	require.Contains(t, strings.ReplaceAll(page, "\n", ""), "https://katatracker.com/docs/operations/backup-restore/")
	require.Contains(t, page, "[↑↓] scroll  [esc] back")
	require.Contains(t, page, "[r] refresh  [q] quit  [?] help")
	lines := strings.Split(page, "\n")
	require.LessOrEqual(t, len(lines), model.height)
	require.Equal(t, "[↑↓] scroll  [esc] back", lines[len(lines)-2])
	require.Equal(t, "[r] refresh  [q] quit  [?] help", lines[len(lines)-1])
	for _, line := range lines {
		require.LessOrEqual(t, runewidth.StringWidth(line), model.width)
	}
}

func TestFederationDetailLegacyRecoveryAtNarrowWidth(t *testing.T) {
	message := `hub returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"this spoke's cursor is ahead of its hub's history","hint":"If the hub was restored from a backup, reconnect the spoke as the backup and restore guide describes. If the hub is still replaying a replica reset, let the hub complete a successful sync, then retry."}}`
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	status.LastErrorAt = &at
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 32, 22
	page := stripANSI(model.viewContent())
	flat := strings.Join(strings.Fields(page), " ")
	require.Contains(t, flat, "If the hub is still replaying a replica reset, let the hub complete a successful sync, then retry.")
	require.Contains(t, flat, "last sync success:")
}

func TestFederationEmbeddingLinesWrapAndKeepUnavailableProducerExplicit(t *testing.T) {
	status := &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32,
		Producer:  &db.ProjectEmbeddingProducer{ProducerInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", Recipe: embedding.ArtifactIdentity{Model: "example-model", Dimensions: 4001}},
		Artifacts: []api.FederationEmbeddingArtifactStatus{{State: "stored_unindexed"}},
	}
	for _, width := range []int{80, 32} {
		lines := federationEmbeddingLines(status, width)
		for _, line := range lines {
			require.LessOrEqual(t, runewidth.StringWidth(line), width)
		}
		require.Contains(t, strings.Join(lines, ""), "stored_unindexed=1")
		t.Logf("%d-column embedding status:\n%s", width, strings.Join(lines, "\n"))
	}
	lines := federationEmbeddingLines(&api.FederationEmbeddingStatus{State: "unconfigured", ArtifactLimit: 32}, 80)
	require.Contains(t, lines, "embedding producer: none")
	require.NotContains(t, strings.Join(lines, "\n"), "(limited)")
}
