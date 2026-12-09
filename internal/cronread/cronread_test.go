package cronread

import (
	"encoding/json/v2"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

// Contract: new predicates require their echo; unfiltered and job-only reads
// keep working against daemons that predate the echo.
func TestVerifyFiltersCompatibility(t *testing.T) {
	require.NoError(t, VerifyFilters([]byte(`{"runs":[]}`), db.CronRunFilters{}))
	require.NoError(t, VerifyFilters([]byte(`{"runs":[]}`), db.CronRunFilters{JobUID: "01ARZ3NDEKTSV4RRFFQ69G5FA0"}))
	// Status and reason predate the echo; callers gate them by daemon version.
	require.NoError(t, VerifyFilters([]byte(`{"runs":[]}`), db.CronRunFilters{Statuses: []string{"failed"}, Reason: "failed"}))
	at := time.Unix(1000, 1).UTC()
	want := db.CronRunFilters{Statuses: []string{"failed"}, IssueUIDs: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA0"}, ExecutorLabels: []string{"a", "b"}, Teammates: []string{"runner"}, Since: &at}
	echo, err := json.Marshal(map[string]any{"filters": want, "runs": []any{}})
	require.NoError(t, err)
	require.NoError(t, VerifyFilters(echo, want))
	var withFuture map[string]any
	require.NoError(t, json.Unmarshal(echo, &withFuture))
	withFuture["filters"].(map[string]any)["future_filter"] = "value"
	echo, err = json.Marshal(withFuture)
	require.NoError(t, err)
	require.NoError(t, VerifyFilters(echo, want), "unknown echo fields are ignored")
	for _, mutate := range []func(*db.CronRunFilters){
		func(f *db.CronRunFilters) { f.Statuses = nil },
		func(f *db.CronRunFilters) { f.IssueUIDs = nil },
		func(f *db.CronRunFilters) { f.ExecutorLabels = []string{"a"} },
		func(f *db.CronRunFilters) { f.Teammates = []string{"other"} },
		func(f *db.CronRunFilters) { f.Since = nil },
		func(f *db.CronRunFilters) { f.JobUID = "01ARZ3NDEKTSV4RRFFQ69G5FA1" },
	} {
		got := want
		mutate(&got)
		raw, err := json.Marshal(map[string]any{"filters": got})
		require.NoError(t, err)
		require.ErrorContains(t, VerifyFilters(raw, want), "daemon does not support cron run filters")
	}
	require.ErrorContains(t, VerifyFilters([]byte(`{"runs":[]}`), want), "daemon does not support cron run filters")
}

// Contract: the fleet query carries every project query field, so a filter
// added to the API cannot reach one route and silently miss the other.
func TestFleetQueryCopiesEveryProjectQueryField(t *testing.T) {
	project := reflect.TypeFor[generated.ListCronRunsQuery]()
	fleet := reflect.TypeFor[generated.ListAllCronRunsQuery]()
	require.Equal(t, project.NumField()+1, fleet.NumField(), "the fleet query adds only project_ids")
	sample := func(kind reflect.Type, index int, name string) reflect.Value {
		switch kind.Kind() {
		case reflect.String:
			return reflect.ValueOf(name).Convert(kind)
		case reflect.Int64:
			return reflect.ValueOf(int64(index + 1)).Convert(kind)
		}
		t.Fatalf("unexpected query value type %s", kind)
		return reflect.Value{}
	}
	var source generated.ListCronRunsQuery
	value := reflect.ValueOf(&source).Elem()
	for index, field := range value.Fields() {
		switch field.Kind() {
		case reflect.Pointer:
			field.Set(reflect.New(field.Type().Elem()))
			field.Elem().Set(sample(field.Type().Elem(), index.Index[0], index.Name))
		case reflect.Slice:
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
			field.Index(0).Set(sample(field.Type().Elem(), index.Index[0], index.Name))
		default:
			t.Fatalf("unexpected field kind %s", field.Kind())
		}
	}
	out := reflect.ValueOf(FleetQuery(&source, []int64{7})).Elem()
	// The two routes use distinct generated enum types with the same values.
	show := func(v reflect.Value) string {
		if v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		return fmt.Sprint(v.Interface())
	}
	for fieldType, fieldValue := range value.Fields() {
		require.Equal(t, show(fieldValue), show(out.FieldByName(fieldType.Name)), fieldType.Name)
	}
	require.Equal(t, []int64{7}, out.FieldByName("ProjectIds").Interface())
}

// Contract: project queries carry normalized predicates and omit absent ones.
func TestProjectQueryFromNormalizedList(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	in, err := db.NormalizeCronRunList(db.CronRunList{ProjectID: 1, Limit: 5, BeforeUID: "01ARZ3NDEKTSV4RRFFQ69G5FA1", CronRunFilters: db.CronRunFilters{Statuses: []string{"failed"}, Teammates: []string{"runner"}, IssueUIDs: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA2"}, ExecutorLabels: []string{"executor"}, Reason: "failed", JobUID: "01ARZ3NDEKTSV4RRFFQ69G5FA0", Since: &at}})
	require.NoError(t, err)
	require.Equal(t, &generated.ListCronRunsQuery{Limit: new(int64(5)), BeforeUID: new("01ARZ3NDEKTSV4RRFFQ69G5FA1"), JobUID: new("01ARZ3NDEKTSV4RRFFQ69G5FA0"), Reason: new("failed"), Status: []generated.ListCronRunsQueryStatus{"failed"}, Teammate: []string{"runner"}, IssueUID: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA2"}, ExecutorLabel: []string{"executor"}, Since: []string{"2026-01-02T03:04:05.000000006Z"}}, ProjectQuery(in))
	require.Equal(t, &generated.ListCronRunsQuery{Limit: new(int64(0))}, ProjectQuery(db.CronRunList{}))
}
