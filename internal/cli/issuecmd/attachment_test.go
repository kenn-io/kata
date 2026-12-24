package issuecmd

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/metadata"
)

func TestAttachmentCLIRawUpload(t *testing.T) {
	file := filepath.Join(t.TempDir(), "shot.png")
	require.NoError(t, os.WriteFile(file, []byte("image"), 0600))
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			c := &http.Client{Transport: clitest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "shot.png", r.URL.Query().Get("name"))
				require.Equal(t, "operator", r.URL.Query().Get("actor"))
				if reuse {
					require.Equal(t, "true", r.URL.Query().Get("reuse_existing"))
				} else {
					require.False(t, r.URL.Query().Has("reuse_existing"))
				}
				require.EqualValues(t, 5, r.ContentLength)
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, "image", string(data))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"attachment_id":"saved"}`)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})}
			id, err := uploadAttachmentCLI(t.Context(), c, "https://daemon.example", 7, "abc4", "operator", file, reuse)
			require.NoError(t, err)
			require.Equal(t, "saved", id)
		})
	}
}
func TestAttachmentCLIDownloadSizeFailurePreservesDestination(t *testing.T) {
	for _, body := range []string{"short", "too long"} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%t", body, force), func(t *testing.T) {
				c := &http.Client{Transport: clitest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})}
				dest := filepath.Join(t.TempDir(), "download.png")
				if force {
					require.NoError(t, os.WriteFile(dest, []byte("existing"), 0600))
				}
				err := downloadAttachmentCLI(t.Context(), c, "https://daemon.example/content", metadata.Attachment{Size: 6}, dest, force)
				require.Error(t, err)
				if force {
					data, err := os.ReadFile(dest) //nolint:gosec // Destination is inside t.TempDir.
					require.NoError(t, err)
					require.Equal(t, "existing", string(data))
				} else {
					_, err := os.Stat(dest)
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			})
		}
	}
}

func TestAttachmentCLIAddFailure(t *testing.T) {
	for _, files := range [][]string{{"missing.txt"}, {"notes.txt", "missing.txt"}} {
		d := newBoundFakeDaemon(t)
		respondAttachments(d)
		require.NoError(t, os.WriteFile("notes.txt", []byte("sample"), 0o600))
		out, _, err := d.Run(append([]string{"--agent", "docbank", "attachments", "add", "abc4"}, files...)...)
		require.Error(t, err)
		assert.NotContains(t, out, "OK ")
		assert.Regexp(t, `- file=missing.txt attachment_id="" error=".+missing.txt.*"`, out)
		if len(files) == 2 {
			assert.Contains(t, out, `- file=notes.txt attachment_id=01ATTACHMENT error=""`)
		}
	}
}
