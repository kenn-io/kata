package importtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// checkSnapshotReplayNULText covers an export with a NUL character that SQLite
// saved before Kata refused it. SQLite must still restore its own backup, and
// PostgreSQL, which can't store the character, must say where it is.
func checkSnapshotReplayNULText(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	const (
		issueUID   = "01HZNQ7VFPK1XGD8R5MABCD4EX"
		commentUID = "01HZNQ7VFPK1XGD8R5MABCD4EY"
		created    = "2026-07-15T12:00:00.000Z"
	)
	records := []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: dbtest.ReplayInstanceUID},
		&db.ProjectExport{ID: 2, UID: dbtest.ReplayProjectUID, Name: "example-project", CreatedAt: created, Metadata: jsontext.Value(`{}`), Revision: 1},
		&db.IssueExport{ID: 3, UID: issueUID, ProjectID: 2, ShortID: "d4ex", Title: "Build fails", Status: "open", Author: "worker", CreatedAt: created, UpdatedAt: created},
		&db.CommentExport{ID: 4, UID: commentUID, IssueID: 3, Author: "worker", Body: "cut\x00off", CreatedAt: created},
	}
	err := store.ImportReplay(t.Context(), records, db.ImportOptions{})
	if backend.Name != "postgres" {
		require.NoError(t, err)
		return nil
	}
	require.ErrorContains(t, err, "comment "+commentUID)
	require.ErrorContains(t, err, "example-project#d4ex")
	require.ErrorContains(t, err, "NUL character")

	records[1].(*db.ProjectExport).Metadata = jsontext.Value(`{"note":"cut\u0000off"}`)
	err = store.ImportReplay(t.Context(), records, db.ImportOptions{})
	require.ErrorContains(t, err, "project example-project")
	return nil
}
