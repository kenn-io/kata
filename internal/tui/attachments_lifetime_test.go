package tui

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// Every program exit — whether a quit key (ctrl+c, q then y) or SIGTERM
// cancelling the context Run was given — must cancel a stalled save and wait
// for its temp file to be removed.
func TestRunProgramExitRemovesStalledSaveTempFile(t *testing.T) {
	tests := []struct {
		name    string
		exit    func(t *testing.T, keys io.Writer, cancel context.CancelFunc)
		wantErr error
	}{
		{
			name: "context cancel (SIGTERM)",
			exit: func(_ *testing.T, _ io.Writer, cancel context.CancelFunc) {
				cancel()
			},
			wantErr: context.Canceled,
		},
		{
			name: "ctrl+c",
			exit: func(t *testing.T, keys io.Writer, _ context.CancelFunc) {
				_, err := keys.Write([]byte{0x03})
				require.NoError(t, err)
			},
		},
		{
			name: "q then y",
			exit: func(t *testing.T, keys io.Writer, _ context.CancelFunc) {
				_, err := keys.Write([]byte("qy"))
				require.NoError(t, err)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
			m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
			dir := t.TempDir()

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
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the stalled save never reached the daemon")
			}

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.NotEmpty(t, entries, "the stalled save should have a partial temp file")

			tt.exit(t, keys, cancel)
			select {
			case err := <-done:
				require.ErrorIs(t, err, tt.wantErr)
			case <-time.After(5 * time.Second):
				t.Fatal("runProgram did not return after exit")
			}

			entries, err = os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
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
