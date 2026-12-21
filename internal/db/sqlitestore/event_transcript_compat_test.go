package sqlitestore_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
)

func TestEventTranscriptOldReader(t *testing.T) {
	binary := os.Getenv("KATA_TEST_PRE_STAMP_BINARY")
	if binary == "" {
		t.Skip("set KATA_TEST_PRE_STAMP_BINARY to the pre-stamp executable")
	}
	open := func(t *testing.T) db.Storage {
		store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
		require.NoError(t, err)
		return store
	}
	store := open(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, dbtest.CheckEventTranscript(t, store, dbtest.Backend{Open: open}))
	var exported bytes.Buffer
	require.NoError(t, jsonl.Export(t.Context(), store, &exported, jsonl.ExportOptions{IncludeDeleted: true}))
	home := t.TempDir()
	input, target := filepath.Join(home, "export.jsonl"), filepath.Join(home, "old.db")
	require.NoError(t, os.WriteFile(input, exported.Bytes(), 0600))
	cmd := exec.CommandContext(t.Context(), binary, "import", "--input", input, "--target", target)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "KATA_HOME=" + home}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	old, err := sqlitestore.Open(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, old.Close()) })
	originalEvents, err := store.EventsAfter(t.Context(), db.EventsAfterParams{Limit: 1000})
	require.NoError(t, err)
	oldEvents, err := old.EventsAfter(t.Context(), db.EventsAfterParams{Limit: 1000})
	require.NoError(t, err)
	byUID := make(map[string]db.Event, len(oldEvents))
	for _, event := range oldEvents {
		byUID[event.UID] = event
	}
	seen := map[string]bool{}
	for _, event := range originalEvents {
		if !strings.Contains(event.Payload, `"transcript"`) {
			continue
		}
		seen[event.Type] = true
		copied, ok := byUID[event.UID]
		require.True(t, ok, event.Type)
		require.Equal(t, event.Payload, copied.Payload, event.Type)
		require.Equal(t, event.ContentHash, copied.ContentHash, event.Type)
		if event.IssueUID != nil {
			current, err := store.IssueByUID(t.Context(), *event.IssueUID, db.IncludeDeletedYes)
			require.NoError(t, err)
			prior, err := old.IssueByUID(t.Context(), *event.IssueUID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, current, prior, event.Type)
			currentLabels, err := store.LabelsForIssue(t.Context(), current.ID)
			require.NoError(t, err)
			priorLabels, err := old.LabelsForIssue(t.Context(), prior.ID)
			require.NoError(t, err)
			require.ElementsMatch(t, currentLabels, priorLabels, event.Type)
			currentLinks, err := store.LinksByIssue(t.Context(), current.ID)
			require.NoError(t, err)
			priorLinks, err := old.LinksByIssue(t.Context(), prior.ID)
			require.NoError(t, err)
			require.ElementsMatch(t, currentLinks, priorLinks, event.Type)
		}
	}
	for _, kind := range []string{"issue.updated", "issue.metadata_updated", "issue.labeled", "issue.unlabeled", "issue.priority_set", "issue.priority_cleared", "issue.linked", "issue.unlinked", "issue.links_changed", "issue.reopened", "issue.soft_deleted", "issue.restored", "issue.moved"} {
		require.True(t, seen[kind], "missing stamped kind %s", kind)
	}
}
