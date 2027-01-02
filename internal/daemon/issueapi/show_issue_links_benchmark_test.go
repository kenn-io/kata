package issueapi

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func BenchmarkShowIssueLinks(b *testing.B) {
	for _, linkCount := range []int{50, 500} {
		b.Run(fmt.Sprintf("blocks=%d", linkCount), func(b *testing.B) {
			ctx := b.Context()
			store, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(b, err)
			subject, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Subject", Author: "worker",
			})
			require.NoError(b, err)
			for i := range linkCount {
				peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: fmt.Sprintf("Peer %d", i), Author: "worker",
				})
				require.NoError(b, err)
				_, err = store.CreateLink(ctx, db.CreateLinkParams{
					FromIssueID: subject.ID, ToIssueID: peer.ID, Type: "blocks", Author: "worker",
				})
				require.NoError(b, err)
			}
			config := httpd.Config{DB: store, InsecureReadonly: true}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				resp, err := HydrateShowIssueResponse(ctx, config, subject, false)
				require.NoError(b, err)
				require.Len(b, resp.Body.Links, linkCount)
			}
		})
	}
}
