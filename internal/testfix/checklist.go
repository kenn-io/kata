package testfix

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These IDs identify the two imported items in LostChecklistAdd.
const (
	ChecklistID      = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	ChecklistSibling = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
)

// LostChecklistAdd serves imported values, applies the add, then drops its
// response. Show must recover the generated ID without repeating the write.
func LostChecklistAdd(t *testing.T, issue map[string]any, custom string) http.HandlerFunc {
	t.Helper()
	items := jsontext.Value(`[{"id":"` + ChecklistID + `","text":"First","done":false,"extra":{"n":9007199254740993}},{"id":"` + ChecklistSibling + `","text":"Second","done":false,"extra":{"n":1.0000000000000000001,"custom":` + custom + `}}]`)
	var mu sync.Mutex
	var writes int
	t.Cleanup(func() { assert.Equal(t, 1, writes) })
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			writes++
			assert.Equal(t, `"rev-7"`, r.Header.Get("If-Match"))
			var body struct {
				Patch map[string]jsontext.Value `json:"patch"`
			}
			if assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
				assert.Len(t, body.Patch, 1)
				items = body.Patch["checklist"]
			}
			panic(http.ErrAbortHandler)
		}
		issue["revision"] = 7 + writes
		issue["metadata"] = map[string]any{"custom": jsontext.Value(custom), "checklist": items}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"issue": issue, "labels": []any{}, "comments": []any{}, "links": []any{}}))
	}
}

// CheckRecoveredChecklist verifies that recovery preserved imported values and added one item.
func CheckRecoveredChecklist(t *testing.T, wire []byte, custom string) {
	t.Helper()
	var out struct {
		Issue struct {
			Metadata struct {
				Custom    jsontext.Value `json:"custom"`
				Checklist []struct {
					ID    string                    `json:"id"`
					Text  string                    `json:"text"`
					Extra map[string]jsontext.Value `json:"extra"`
				} `json:"checklist"`
			} `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(wire, &out))
	md := out.Issue.Metadata
	require.Len(t, md.Checklist, 3)
	assert.Equal(t, custom, string(md.Custom))
	assert.Equal(t, ChecklistID, md.Checklist[0].ID)
	assert.Equal(t, "9007199254740993", string(md.Checklist[0].Extra["n"]))
	assert.Equal(t, ChecklistSibling, md.Checklist[1].ID)
	assert.Equal(t, "1.0000000000000000001", string(md.Checklist[1].Extra["n"]))
	assert.Equal(t, custom, string(md.Checklist[1].Extra["custom"]))
	assert.Len(t, md.Checklist[2].ID, 26)
	assert.Equal(t, "Third", md.Checklist[2].Text)
}
