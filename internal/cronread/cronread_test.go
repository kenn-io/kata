package cronread

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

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
	in, err := db.NormalizeCronRunList(db.CronRunList{ProjectID: 1, Limit: 5, BeforeUID: "01ARZ3NDEKTSV4RRFFQ69G5FA1", Statuses: []string{"failed"}, Teammates: []string{"runner"}, IssueUIDs: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA2"}, ExecutorLabels: []string{"executor"}, Reason: "failed", JobUID: "01ARZ3NDEKTSV4RRFFQ69G5FA0", Since: &at})
	require.NoError(t, err)
	require.Equal(t, &generated.ListCronRunsQuery{Limit: new(int64(5)), BeforeUID: new("01ARZ3NDEKTSV4RRFFQ69G5FA1"), JobUID: new("01ARZ3NDEKTSV4RRFFQ69G5FA0"), Reason: new("failed"), Status: []generated.ListCronRunsQueryStatus{"failed"}, Teammate: []string{"runner"}, IssueUID: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA2"}, ExecutorLabel: []string{"executor"}, Since: []string{"2026-01-02T03:04:05.000000006Z"}}, ProjectQuery(in))
	require.Equal(t, &generated.ListCronRunsQuery{Limit: new(int64(0))}, ProjectQuery(db.CronRunList{}))
}

func TestJobStatusesAndFleetRunFilterDetection(t *testing.T) {
	got, err := JobStatuses[generated.ListCronJobsQueryStatus]([]string{"never_ran", "failed", "failed"})
	require.NoError(t, err)
	require.Equal(t, []generated.ListCronJobsQueryStatus{"failed", "never_ran"}, got)
	_, err = JobStatuses[generated.ListCronJobsQueryStatus]([]string{"bogus"})
	require.ErrorContains(t, err, "never_ran")
	require.False(t, HasFleetRunFilters(db.CronRunFilters{Statuses: []string{"failed"}, Reason: "failed", JobUID: "01ARZ3NDEKTSV4RRFFQ69G5FA0"}))
	at := time.Unix(1000, 0).UTC()
	for _, f := range []db.CronRunFilters{
		{IssueUIDs: []string{"01ARZ3NDEKTSV4RRFFQ69G5FA0"}},
		{ExecutorLabels: []string{"runner"}},
		{Teammates: []string{"runner"}},
		{Since: &at},
	} {
		require.True(t, HasFleetRunFilters(f))
	}
}
