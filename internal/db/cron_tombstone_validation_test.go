package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
)

func newUID(t *testing.T) string {
	t.Helper()
	value, err := uid.New()
	require.NoError(t, err)
	return value
}

func TestCronWorkflowBackupRetainsLegacyRawDocuments(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	var base CronWorkflowExport
	base.CronDefinition = CronDefinition{ID: 1, ProjectID: 1, UID: newUID(t), Name: "Review", DefinitionEventUID: newUID(t), DefinitionHLC: CronDefinitionHLC{Version: 1, PhysicalMS: now.UnixMilli(), OriginInstanceUID: newUID(t)}, Author: "worker", Revision: 1, CreatedAt: now, UpdatedAt: now}
	for _, document := range []string{`null`, `{"steps":null}`, `{"steps":[null]}`, `{"steps":[{"kind":null}]}`, `{"version":1,"steps":[{"kind":"argv"}]}`} {
		base.RawDefinition = jsontext.Value(document)
		raw, err := json.Marshal(base)
		require.NoError(t, err)
		var restored CronWorkflowExport
		require.NoError(t, json.Unmarshal(raw, &restored, json.RejectUnknownMembers(true)))
		require.JSONEq(t, document, string(restored.RawDefinition))
		require.NoError(t, ValidateCronRecord(&restored))
		project := &ProjectExport{ID: 1, UID: newUID(t), Name: "example-project", CreatedAt: now.Format(time.RFC3339Nano), Revision: 1}
		require.NoError(t, ValidateImportReplay([]ImportRecord{project, &restored}, ImportOptions{}))
		_, err = PrepareProjectMergeRecords([]ImportRecord{project, &restored}, ProjectMergeOffsets{TargetProjectID: 2}, nil)
		require.Error(t, err, "merge must refuse the held definition")
	}
}
