package tui

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
)

// SIGTERM cancels the context Run was given; the program then exits without a
// quit key. runProgram must wait for the stalled save's temp file to go.
func TestRunProgramContextCancelRemovesStalledSaveTempFile(t *testing.T) {
	started := make(chan struct{}, 1)
	// The running program also issues its own startup requests; only the
	// save's content download stalls and signals.
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/content") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
	m := attachmentModel(t, c, 2048, true, AuthInfo{})
	dir := t.TempDir()

	// The program's own context ends first, as SIGTERM ends Run's; the
	// transfer's context is still live when the program returns, so only
	// runProgram's cancel-and-wait can have removed the temp file by then.
	ctx := t.Context()
	progCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	done := make(chan error, 1)
	go func() {
		done <- runProgram(ctx, m, tea.WithContext(progCtx), tea.WithInput(in), tea.WithOutput(io.Discard), tea.WithWindowSize(120, 40), tea.WithFilter(dropStartupFetches))
	}()
	_, err := keys.Write([]byte("\tw" + filepath.Join(dir, "saved") + "\r"))
	require.NoError(t, err)
	<-started

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "the stalled save should have a partial temp file")

	cancel()
	<-done

	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// dropStartupFetches discards the results of Init's own fetches, which would
// overwrite the seeded detail view; keys and window messages pass through.
func dropStartupFetches(_ tea.Model, msg tea.Msg) tea.Msg {
	switch msg.(type) {
	case initialFetchMsg, linksFetchedMsg, authCapabilitiesMsg, projectsLoadedMsg,
		commentsFetchedMsg, detailFetchedMsg, eventsFetchedMsg:
		return nil
	}
	return msg
}
