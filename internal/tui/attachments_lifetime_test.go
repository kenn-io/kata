package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"
)

// SIGTERM cancels the context Run was given; the program then exits without
// delivering a quit key. Run waits for transfers so a stalled save's partial
// temp file is gone when the process ends.
func TestRunContextCancelRemovesStalledSaveTempFile(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	tracker := newTransferTracker(parent)

	started := make(chan struct{}, 1)
	m := attachmentModel(t, stallingSaveServer(t, started), 2048, true, AuthInfo{})
	m.transfers = tracker
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	dir := t.TempDir()
	m, cmd := enterPath(t, m, 'w', filepath.Join(dir, "saved"))
	require.NotNil(t, cmd)
	out := make(chan tea.Msg, 1)
	go func() { out <- cmd() }()
	<-started

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "the stalled save should have a partial temp file")

	cancelParent()
	tracker.shutdown(time.Minute)

	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	<-out
}
