package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cli"
)

func TestAttachmentFileNameLeavesHiddenAndUnusualNamesToTheUser(t *testing.T) {
	for _, name := range []string{"report.pdf", "Ünïcode notes.txt", "archive.tar.gz"} {
		got, err := attachmentFileName(name)
		require.NoError(t, err)
		assert.Equal(t, name, got)
	}
	for _, name := range []string{".kata.local.toml", ".envrc", "..", "", "a/b.txt", "notes.txt:stream"} {
		_, err := attachmentFileName(name)
		var ce *cli.Error
		require.ErrorAs(t, err, &ce, name)
		assert.Contains(t, ce.Hint, "-o <file>")
	}
}
