//go:build unix

package tui

import (
	"net/http"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadRefusesAFifoWithoutOpeningIt(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	c := newTestClient(t, func(http.ResponseWriter, *http.Request) { t.Error("nothing is sent") })

	errs := make(chan error, 1)
	go func() {
		_, err := c.UploadAttachment(t.Context(), 7, "abc4", "tester", fifo)
		errs <- err
	}()
	select {
	case err := <-errs:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("opening the FIFO blocked")
	}
}
