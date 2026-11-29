package cronhistory

import (
	"testing"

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
}
