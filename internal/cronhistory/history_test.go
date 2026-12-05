package cronhistory

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestDiffKeepsUnknownDefinitionOpaque(t *testing.T) {
	for _, kind := range []string{"job", "workflow"} {
		t.Run(kind, func(t *testing.T) {
			valid := []byte(`{"version":1}`)
			unknown := []byte(`{"version":2}`)
			page := db.CronVersionPage{Versions: []db.CronDefinitionVersion{{Name: "new", Definition: valid}, {Name: "opaque", Definition: unknown}, {Name: "old", Definition: valid}}}
			got, err := Diff(t.Context(), page, kind == "job", nil)
			require.NoError(t, err)
			require.Len(t, got.Versions, 3)
			require.JSONEq(t, `null`, string(got.Versions[0].Changes))
			require.JSONEq(t, `null`, string(got.Versions[1].Changes))
			page.Versions = []db.CronDefinitionVersion{{Name: "new", Definition: valid}, {Name: "old", Definition: valid}}
			got, err = Diff(t.Context(), page, kind == "job", nil)
			require.NoError(t, err)
			require.JSONEq(t, `[{"op":"replace","path":"/name","before":"old","after":"new"}]`, string(got.Versions[0].Changes))
		})
	}
	t.Run("lookahead and diagnostics", func(t *testing.T) {
		valid := []byte(`{"version":1}`)
		ids := make([]string, 21)
		for i := range ids {
			ids[i] = fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G5F%02d", i)
		}
		page := db.CronVersionPage{Versions: []db.CronDefinitionVersion{{Name: "new", Definition: valid}}, NextBeforeEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", SkippedEventUIDs: ids[1:]}
		fetch := func(_ context.Context, cursor string) (db.CronVersionPage, error) {
			require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAW", cursor)
			return db.CronVersionPage{Versions: []db.CronDefinitionVersion{{Name: "old", Definition: valid}}, SkippedEventUIDs: ids[:20]}, nil
		}
		got, err := Diff(t.Context(), page, true, fetch)
		require.NoError(t, err)
		require.JSONEq(t, `[{"op":"replace","path":"/name","before":"old","after":"new"}]`, string(got.Versions[0].Changes))
		require.Equal(t, ids[:20], got.SkippedEventUIDs)
		_, err = Diff(t.Context(), page, true, nil)
		require.ErrorIs(t, err, ErrChanged)
		empty := page
		empty.Versions = nil
		_, err = Diff(t.Context(), empty, true, fetch)
		require.ErrorIs(t, err, ErrChanged)
		for _, n := range []int{0, 2} {
			_, err = Diff(t.Context(), page, true, func(context.Context, string) (db.CronVersionPage, error) {
				return db.CronVersionPage{Versions: make([]db.CronDefinitionVersion, n)}, nil
			})
			require.ErrorIs(t, err, ErrChanged)
		}
		failure := errors.New("fetch failed")
		_, err = Diff(t.Context(), page, true, func(context.Context, string) (db.CronVersionPage, error) { return db.CronVersionPage{}, failure })
		require.ErrorIs(t, err, failure)
	})
	t.Run("unchanged and oldest", func(t *testing.T) {
		v := db.CronDefinitionVersion{Name: "same", Definition: []byte(`{"version":1}`)}
		got, err := Diff(t.Context(), db.CronVersionPage{Versions: []db.CronDefinitionVersion{v, v}}, true, nil)
		require.NoError(t, err)
		require.JSONEq(t, `[]`, string(got.Versions[0].Changes))
		require.JSONEq(t, `null`, string(got.Versions[1].Changes))
	})
	t.Run("document fields", func(t *testing.T) {
		deleted := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		page := db.CronVersionPage{Versions: []db.CronDefinitionVersion{
			{Name: "new", Definition: []byte(`{"version":1,"options":{"count":2}}`), DeletedAt: &deleted},
			{Name: "old", Definition: []byte(`{"version":1,"options":{"count":1}}`)},
		}}
		got, err := Diff(t.Context(), page, true, nil)
		require.NoError(t, err)
		require.JSONEq(t, `[{"op":"replace","path":"/definition/options/count","before":1,"after":2},{"op":"add","path":"/deleted_at","after":"2026-01-02T03:04:05Z"},{"op":"replace","path":"/name","before":"old","after":"new"}]`, string(got.Versions[0].Changes))
	})

}
