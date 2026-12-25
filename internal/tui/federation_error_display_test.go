package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestFederationDetailShowsRestoredHubError(t *testing.T) {
	defer snapshotInit(t)()
	message := "hub /api/v1/projects/1/federation/events returned 409: federation_cursor_ahead: " + feddb.ErrFederationCursorAhead.Error() + ". Run kata federation leave and ask the hub administrator for a fresh join command. " + strings.Repeat("Recovery guidance. ", 12)
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 80, 24
	page := strings.Join(strings.Fields(stripANSI(renderFederation(model))), " ")
	require.Contains(t, page, feddb.ErrFederationCursorAhead.Error())
	require.Contains(t, page, "kata federation leave")
	require.Contains(t, page, "federation_cursor_ahead:")
	require.NotContains(t, page, `{"status":409`)
	require.Contains(t, page, "embedding: waiting")
	require.Less(t, strings.Index(page, "last error:"), strings.Index(page, "embedding: waiting"))
}

func TestFederationDetailScrollsRestoredHubError(t *testing.T) {
	defer snapshotInit(t)()
	message := strings.Repeat("Recovery guidance. ", 30) + "final recovery instruction"
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 32, 24
	seen := ""
	for range 100 {
		page := stripANSI(renderFederation(model))
		require.LessOrEqual(t, len(strings.Split(page, "\n")), model.height)
		seen += " " + strings.Join(strings.Fields(page), " ")
		model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	require.Contains(t, seen, "final recovery instruction")
	require.Contains(t, seen, "last sync success:")
	model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
	// The title row stays under the tab header; the first scrolled row does not.
	require.NotContains(t, stripANSI(renderFederation(model)), "Federation for active daemon")
}
