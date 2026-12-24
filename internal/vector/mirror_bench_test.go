package vector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	kitvec "go.kenn.io/kit/vector"
)

// BenchmarkRefreshMirrorPrune measures a refresh that drops issues from an
// index of 10,000. Release binaries use the pure-Go SQLite driver, so run it
// with CGO_ENABLED=0 as well. TMPDIR must be on a real disk, because the cost
// of a commit is mostly the disk sync.
func BenchmarkRefreshMirrorPrune(b *testing.B) {
	const total, dimensions = 10_000, 768
	ctx := b.Context()
	dir := b.TempDir()

	issues := make([]db.IssueContent, total)
	for i := range issues {
		issues[i] = db.IssueContent{
			ID: int64(i + 1), UID: fmt.Sprintf("%026d", i), ProjectUID: "p1",
			Title: fmt.Sprintf("issue %d", i), Body: strings.Repeat("lorem ipsum dolor ", 40+i%160), ContentRevision: 1,
		}
	}
	seedPath := filepath.Join(dir, "seed.db")
	b.Setenv("KATA_TEST_FAST_SQLITE", "1")
	seed, err := Open(ctx, seedPath)
	require.NoError(b, err)
	_, err = seed.RefreshMirror(ctx, &fakeStorage{issues: issues}, nil)
	require.NoError(b, err)
	gen := kitvec.Generation{Model: "example", Dimensions: dimensions}
	require.NoError(b, seed.EnsureBuilding(ctx, gen.Fingerprint(), gen))
	_, err = seed.Fill(ctx, gen.Fingerprint(), func(_ context.Context, texts []string) ([][]float32, error) {
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			vectors[i] = make([]float32, dimensions)
			vectors[i][len(text)%dimensions] = 1
		}
		return vectors, nil
	}, 0, nil, nil)
	require.NoError(b, err)
	_, err = seed.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(b, err)
	require.NoError(b, seed.Close())
	seeded, err := os.ReadFile(seedPath) //nolint:gosec // The benchmark owns this path.
	require.NoError(b, err)
	b.Setenv("KATA_TEST_FAST_SQLITE", "")

	for _, stale := range []int{1, 500, 2000} {
		b.Run(fmt.Sprintf("stale=%d", stale), func(b *testing.B) {
			live := &fakeStorage{}
			for i, issue := range issues {
				if i%(total/stale) != 0 {
					live.issues = append(live.issues, issue)
				}
			}
			path := filepath.Join(dir, "run.db")
			for b.Loop() {
				b.StopTimer()
				require.NoError(b, removeSidecar(path))
				// Sync the copy so that the first timed commit does not pay for it.
				file, err := os.Create(path) //nolint:gosec // The benchmark owns this path.
				require.NoError(b, err)
				_, err = file.Write(seeded)
				require.NoError(b, err)
				require.NoError(b, file.Sync())
				require.NoError(b, file.Close())
				ix, err := Open(ctx, path)
				require.NoError(b, err)
				b.StartTimer()

				changed, err := ix.RefreshMirror(ctx, live, nil)

				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, stale, changed)
				require.NoError(b, ix.Close())
				b.StartTimer()
			}
		})
	}
}
