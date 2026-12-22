package metadata

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
)

func TestChecklistEditPreservesManySiblings(t *testing.T) {
	items := make([]map[string]any, 1000)
	for i := range items {
		id, err := uid.New()
		require.NoError(t, err)
		items[i] = map[string]any{"id": id, "text": fmt.Sprintf("Item %d", i), "done": false, "extra": i}
	}
	raw, err := json.Marshal(items)
	require.NoError(t, err)
	edit, err := NewChecklistEdit("done", items[500]["id"].(string), "")
	require.NoError(t, err)
	result, _, err := edit.Apply(jsontext.Value(raw))
	require.NoError(t, err)
	items[500]["done"] = true
	want, err := json.Marshal(items)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(result))
}
