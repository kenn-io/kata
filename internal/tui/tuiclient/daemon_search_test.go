package tuiclient

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClient_SearchIssues_SendsOnlyQueryAndLimitAndDecodesHitsInOrder(t *testing.T) {
	var path string
	var query url.Values
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.Query()
		respondJSON(t, w, map[string]any{
			"query": "payments", "mode": "hybrid", "complete": true, "truncated": false,
			"results": []map[string]any{
				{"issue": map[string]any{"uid": "u-2", "project_id": 7, "short_id": "bbb2", "title": "second"}, "matched_in": []string{"title"}},
				{"issue": map[string]any{"uid": "u-1", "project_id": 7, "short_id": "aaa1", "title": "first"}, "matched_in": []string{"title"}},
			},
		})
	})

	answer, err := c.SearchIssues(t.Context(), 7, SearchQuery{Query: "payments", Limit: 50})
	require.NoError(t, err)

	require.Equal(t, "/api/v1/projects/7/search", path)
	require.Equal(t, url.Values{"q": {"payments"}, "limit": {"50"}}, query)
	require.Equal(t, []string{"u-2", "u-1"}, []string{answer.Issues[0].UID, answer.Issues[1].UID})
	require.Equal(t, "hybrid", answer.Mode)
}
