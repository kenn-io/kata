package sqlitestore

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Looking up a released or unknown project name must not read the unrelated
// event history, however old the rename is. Each noise event fills a page, and
// page fetches avoid timing.
func TestProjectByFormerNamePageBudget(t *testing.T) {
	d, err := Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	renamed, err := d.CreateProject(t.Context(), "shop")
	require.NoError(t, err)
	_, _, _, err = d.RenameProjectAndEvent(t.Context(), renamed.ID, "store", "tester")
	require.NoError(t, err)
	noise, err := d.CreateProject(t.Context(), "noise")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<200)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT printf('01N%023d',x),$1,$2,$3,'issue.updated','tester',json_object('body',hex(zeroblob(1500))),x,0,$4 FROM n`,
		d.InstanceUID(), noise.ID, noise.Name, strings.Repeat("a", 64))
	require.NoError(t, err)

	raw, err := sql.Open("sqlite", d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	store := d.WithSinglePoolForTest(raw)
	for _, name := range []string{"shop", "never-used"} {
		t.Run(name, func(t *testing.T) {
			conn, err := raw.Conn(t.Context())
			require.NoError(t, err)
			cronPullPageFetches(t, conn, true)
			require.NoError(t, conn.Close())
			current, _, err := store.ProjectByFormerName(t.Context(), name)
			if name == "shop" {
				require.NoError(t, err)
				require.Equal(t, "store", current.Name)
			} else {
				require.ErrorIs(t, err, db.ErrNotFound)
			}
			conn, err = raw.Conn(t.Context())
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			require.LessOrEqual(t, pages, 50, "former-name lookup must not read unrelated events")
		})
	}
}
