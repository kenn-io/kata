package dbtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
)

const linearProject = syncfixture.LinearTeam + "/33333333-3333-3333-3333-333333333333"

const otherLinearProject = syncfixture.LinearTeam + "/44444444-4444-4444-4444-444444444444"

func checkIssueSyncLinearReplayScopes(t *testing.T, store db.Storage) error {
	const team = syncfixture.LinearTeam
	for _, tc := range []struct {
		name, first, second string
	}{
		{"team_first", team, linearProject},
		{"project_first", linearProject, team},
		{"unknown_format", team, linearProject + "/extra"},
		{"invalid_uuid", team, team + "/bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := []db.ImportRecord{&db.ProjectExport{ID: 41, UID: "01HZZZZZZZZZZZZZZZZZZZZZ21", Name: "replay-project", CreatedAt: "2026-09-29T00:00:00Z"}}
			for i, scope := range []string{tc.first, tc.second} {
				records = append(records, &db.IssueSyncBindingExport{ID: int64(71 + i), ProjectID: 41, Provider: "linear", SourceKey: "linear:" + scope, RemoteID: scope, DisplayName: "source", Config: jsontext.Value(`{}`), Enabled: false, IntervalSeconds: 300, CreatedAt: "2026-09-29T00:00:00Z", UpdatedAt: "2026-09-29T00:00:00Z"})
			}
			require.ErrorIs(t, store.ImportReplay(t.Context(), records, db.ImportOptions{}), db.ErrImportValidation)
		})
	}
	return nil
}
