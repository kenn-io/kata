package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/notification"
)

func TestAttentionClientNotificationContext(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         []string
	}{
		{"comment request", `"re":"01ARZ3NDEKTSV4RRFFQ69G5FAV"`, []string{"re 01ARZ3NDEKTSV4RRFFQ69G5FAV", "Inspect evidence"}},
		{"reply", `"re":"01ARZ3NDEKTSV4RRFFQ69G5FAV","kind":"refute"`, []string{"refute", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "Inspect evidence"}},
		{"broadcast", `"broadcast":true,"re":"01ARZ3NDEKTSV4RRFFQ69G5FAV"`, []string{"broadcast", "re 01ARZ3NDEKTSV4RRFFQ69G5FAV", "Inspect evidence"}},
		{"malformed optional fields", `"re":42,"kind":false,"broadcast":"yes","teammate":42`, []string{"Inspect evidence", "sam"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := attentionFixture(t)
			raw := jsontext.Value(`{"from":"sam","message":"Inspect evidence",` + tc.fields + `}`)
			m.api = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/projects/7/issues", r.URL.Path)
				respondJSON(t, w, map[string]any{"issues": []any{map[string]any{
					"uid": "01ARZ3NDEKTSV4RRFFQ69G5FAA", "short_id": "5faa", "project_id": 7,
					"status": "open", "title": "Decide on the release",
					"metadata": map[string]any{notification.MetadataKey("alex"): raw},
				}}})
			})
			m, cmd := m.transitionToAttention()
			m = loadAttention(m, cmd)
			require.NoError(t, m.attention.err)
			require.Len(t, m.attention.rows, 1)
			for _, want := range tc.want {
				require.Contains(t, stripANSI(m.View().Content), want)
			}
			require.Equal(t, string(raw), string(m.attention.rows[0].Raw), "clearing must guard the complete original notification")
		})
	}
}

func TestAttentionFederatedSender(t *testing.T) {
	m, _ := attentionFixture(t)
	actor := "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	raw, err := json.Marshal(map[string]any{"from": actor, "message": "Please review"})
	require.NoError(t, err)
	m.api = newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(t, w, map[string]any{"issues": []any{map[string]any{"uid": "01ARZ3NDEKTSV4RRFFQ69G5FAA", "short_id": "5faa", "project_id": 7, "status": "open", "title": "Review", "metadata": map[string]any{notification.MetadataKey("alex"): jsontext.Value(raw)}}}})
	})
	m, cmd := m.transitionToAttention()
	m = loadAttention(m, cmd)
	require.NoError(t, m.attention.err)
	require.Len(t, m.attention.rows, 1)
	body := stripANSI(m.View().Content)
	require.Contains(t, body, "Ana")
	require.NotContains(t, body, "member:")
	require.Equal(t, string(raw), string(m.attention.rows[0].Raw))
}

func TestAttentionUndoClientForwarding(t *testing.T) {
	var listRequests, clearRequests int
	key := notification.MetadataKey("alex")
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			respondJSON(t, w, map[string]any{"api_schema_version": "0.13.0"})
		} else if r.Method == http.MethodGet {
			listRequests++
			require.Equal(t, "/api/v1/issues", r.URL.Path)
			respondJSON(t, w, map[string]any{"issues": []any{map[string]any{
				"uid": "01TEST-abc4", "short_id": "abc4", "status": "open",
				"metadata": map[string]any{key: map[string]any{"from": "sam", "message": "Review"}},
			}}})
		} else {
			clearRequests++
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "/api/v1/projects/7/issues/abc4/metadata", r.URL.Path)
			respondJSON(t, w, map[string]any{})
		}
	})
	wrapped := newUndoClient(c)
	rows, skipped, err := wrapped.ListAttentionRequests(t.Context(), nil, "alex")
	require.NoError(t, err)
	require.Zero(t, skipped)
	require.Len(t, rows, 1)
	require.Equal(t, "abc4", rows[0].Issue.ShortID)
	require.Equal(t, "Review", rows[0].Message)
	require.Equal(t, 1, listRequests, "list must reach the wrapped client")
	require.NoError(t, wrapped.ClearAttentionRequest(t.Context(), 7, "abc4", "key", jsontext.Value(`{}`), "writer"))
	require.Equal(t, 1, clearRequests, "clear must reach the wrapped client")
	require.Empty(t, wrapped.pending)
	unavailable := newUndoClient(&struct{ KataAPI }{})
	_, _, err = unavailable.ListAttentionRequests(t.Context(), nil, "alex")
	require.Error(t, err)
	require.Error(t, unavailable.ClearAttentionRequest(t.Context(), 7, "abc4", "key", nil, "writer"))
}

// Exact recipients must stay distinct across arbitrary valid addresses.
func FuzzAttentionClientExactRecipient(f *testing.F) {
	f.Add("alex", "Review")
	f.Add("alex/reviewer", "Check this")
	f.Fuzz(func(t *testing.T, recipient, message string) {
		if !utf8.ValidString(message) {
			return
		}
		recipient, err := notification.NormalizeRecipient(recipient)
		if err != nil {
			return
		}
		key := notification.MetadataKey(recipient)
		other := notification.MetadataKey(recipient + "/other")
		raw, err := json.Marshal(map[string]string{"from": "sam", "message": message})
		require.NoError(t, err)
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			respondJSON(t, w, map[string]any{"issues": []any{map[string]any{"status": "open", "short_id": "abc4", "metadata": map[string]any{key: jsontext.Value(raw)}}, map[string]any{"status": "open", "metadata": map[string]any{other: jsontext.Value(raw)}}}})
		})
		rows, skipped, err := c.ListAttentionRequests(t.Context(), nil, recipient)
		require.NoError(t, err)
		if strings.TrimSpace(message) == "" {
			require.Empty(t, rows)
			require.Equal(t, 1, skipped)
		} else {
			require.Equal(t, key, rows[0].Key)
			require.Equal(t, message, rows[0].Message)
			require.Len(t, rows, 1)
		}
	})
}
