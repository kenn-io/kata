package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestFederationDetailShowsRestoredHubError(t *testing.T) {
	defer snapshotInit(t)()
	message := `hub /api/v1/projects/1/federation/events returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"` + db.ErrFederationCursorAhead.Error() + `","hint":"Run kata federation leave and ask the hub administrator for a fresh join command. ` + strings.Repeat("Recovery guidance. ", 12) + `"}}`
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = 80, 24
	page := strings.Join(strings.Fields(stripANSI(renderFederation(model))), " ")
	require.Contains(t, page, db.ErrFederationCursorAhead.Error())
	require.Contains(t, page, "kata federation leave")
	require.Contains(t, page, "embedding: waiting")
	require.Less(t, strings.Index(page, "last error:"), strings.Index(page, "embedding: waiting"))
}
