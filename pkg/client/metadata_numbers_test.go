package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestChecklistGeneratedMetadataNumberCompatibility(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issue":{"short_id":"abc1","revision":7,"metadata":{"nested":{"number":1.5}}}}`))
	}))
	t.Cleanup(server.Close)
	client, err := client.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	get, err := client.GetIssueMetadataWithResponse(t.Context(), &generated.GetIssueMetadataRequestOptions{PathParams: &generated.GetIssueMetadataPath{ProjectID: 42, Ref: "abc1"}})
	require.NoError(t, err)
	assert.Equal(t, 1.5, get.JSON200.Issue.Metadata["nested"].(map[string]any)["number"])
	patch, err := client.PatchIssueMetadataWithResponse(t.Context(), &generated.PatchIssueMetadataRequestOptions{PathParams: &generated.PatchIssueMetadataPath{ProjectID: 42, Ref: "abc1"}, Body: &generated.PatchIssueMetadataBody{Patch: map[string]any{"nested": 1}}})
	require.NoError(t, err)
	assert.Equal(t, 1.5, patch.JSON200.Issue.Metadata["nested"].(map[string]any)["number"])
}
