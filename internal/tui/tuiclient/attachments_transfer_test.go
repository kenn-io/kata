package tuiclient

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
)

func TestUploadRequiresA2xxResponseNamingTheAttachment(t *testing.T) {
	src := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{"redirect", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSeeOther) }, "303"},
		{"empty body", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }, "no attachment"},
		{"not json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`ok`)) }, "decode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, tt.handler)
			_, err := c.UploadAttachment(t.Context(), 7, "abc4", "tester", src)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func recoveryClient(t *testing.T, refreshed *atomic.Bool, recovered http.RoundTripper) *Client {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "tui.log")
	c := NewClient(clientpkg.UnixBase, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial unix /tmp/missing.sock: connect: no such file or directory")
	})})
	c.tuiClientLogPath = func() (string, error) { return logPath, nil }
	c.SetReconnect(func(context.Context) (*http.Client, error) {
		refreshed.Store(true)
		return &http.Client{Timeout: time.Second, Transport: recovered}, nil
	})
	return c
}

func TestSaveRecoversFromALocalDaemonRestart(t *testing.T) {
	var refreshed atomic.Bool
	c := recoveryClient(t, &refreshed, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, http.MethodGet, r.Method)
		resp := jsonResponse(t, nil)
		resp.Body = http.NoBody
		return resp, nil
	}))
	dest := filepath.Join(t.TempDir(), "saved")

	err := c.SaveAttachment(t.Context(), 7, "abc4", logAttachmentID, 0, dest)

	require.NoError(t, err)
	assert.True(t, refreshed.Load(), "the local client is refreshed and the GET replayed")
	assert.FileExists(t, dest)
}

func TestUploadNeitherReplaysNorLeaksItsQueryOnTransportFailure(t *testing.T) {
	var refreshed atomic.Bool
	c := recoveryClient(t, &refreshed, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("an upload body must not be replayed")
		return nil, errors.New("unreachable")
	}))
	src := filepath.Join(t.TempDir(), "secret-name.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))

	_, err := c.UploadAttachment(t.Context(), 7, "abc4", "tester-actor", src)

	require.Error(t, err)
	assert.True(t, refreshed.Load())
	assert.Contains(t, err.Error(), "local kata daemon connection failed")
	assert.NotContains(t, err.Error(), "secret-name")
	assert.NotContains(t, err.Error(), "tester-actor")
}
