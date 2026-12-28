package tuiclient

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

const (
	backlogParentUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	backlogEventUID  = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
)

// backlogJob describes one native recurring job stored on the issue being
// reopened. missed is how many one-minute occurrences passed since its progress
// stopped advancing; the extra half minute keeps the count stable while the
// test runs.
type backlogJob struct {
	uid        string
	catchup    string
	grace      int64
	missed     int
	deleted    bool
	unreadable bool
}

func (j backlogJob) definition() api.CronJob {
	def := api.CronJobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60},
		Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
		Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: backlogParentUID, Title: "Review"},
		Overlap: "allow", Catchup: j.catchup, GraceSeconds: j.grace,
	}
	var job api.CronJob
	job.UID, job.DefinitionEventUID, job.Definition = j.uid, backlogEventUID, def
	if j.deleted {
		now := time.Now().UTC()
		job.DeletedAt = &now
	}
	return job
}

func (j backlogJob) progress() cron.RecurringProgress {
	through := time.Now().UTC().Add(-time.Duration(j.missed)*time.Minute - 30*time.Second).Truncate(time.Second)
	return cron.RecurringProgress{Version: 1, Anchor: through, Through: through}
}

// backlogDaemon serves the two reads the reopen check makes: the issue's
// metadata and each job named by a progress key.
func backlogDaemon(t *testing.T, extraMeta map[string]any, jobs ...backlogJob) *Client {
	t.Helper()
	metadata := map[string]any{}
	byUID := map[string]backlogJob{}
	for _, j := range jobs {
		metadata[CronProgressPrefix+j.uid] = j.progress()
		byUID[j.uid] = j
	}
	maps.Copy(metadata, extraMeta)
	return newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/projects/7/issues/abcd/metadata":
			respondJSON(t, w, map[string]any{"issue": map[string]any{"short_id": "abcd", "metadata": metadata, "revision": 3}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/7/cron/jobs/"):
			job, ok := byUID[strings.TrimPrefix(r.URL.Path, "/api/v1/projects/7/cron/jobs/")]
			if !ok || job.unreadable {
				http.NotFound(w, r)
				return
			}
			respondJSON(t, w, map[string]any{"job": job.definition()})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

func TestReopenBacklogCountsRecurringJobs(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta map[string]any
		jobs []backlogJob
		want int
	}{
		{"no cron progress", map[string]any{"note": "text"}, nil, 0},
		{"all job missed several", nil, []backlogJob{{uid: "job-a", catchup: "all", missed: 3}}, 3},
		{"jobs on one parent are summed", nil, []backlogJob{
			{uid: "job-a", catchup: "all", missed: 3},
			{uid: "job-b", catchup: "all", missed: 4},
		}, 7},
		{"skip with several occurrences inside grace", nil, []backlogJob{{uid: "job-a", catchup: "skip", grace: 300, missed: 800}}, 5},
		{"latest delivers one", nil, []backlogJob{{uid: "job-a", catchup: "latest", missed: 500}}, 1},
		{"skip delivers only what is inside grace", nil, []backlogJob{{uid: "job-a", catchup: "skip", grace: 60, missed: 500}}, 1},
		{"nothing missed", nil, []backlogJob{{uid: "job-a", catchup: "all", missed: 0}}, 0},
		{"count is exact beyond one thousand", nil, []backlogJob{{uid: "job-a", catchup: "all", missed: 2503}}, 2503},
		{"deleted and unreadable jobs are ignored", nil, []backlogJob{
			{uid: "job-a", catchup: "all", missed: 3},
			{uid: "job-b", catchup: "all", missed: 9, deleted: true},
			{uid: "job-c", catchup: "all", missed: 9, unreadable: true},
		}, 3},
		{"latest and all mix", nil, []backlogJob{
			{uid: "job-a", catchup: "latest", missed: 50},
			{uid: "job-b", catchup: "all", missed: 2},
		}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := backlogDaemon(t, tc.meta, tc.jobs...)
			got, err := c.ReopenBacklog(t.Context(), 7, "abcd")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestReopenBacklogReportsMetadataFailure(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) })
	_, err := c.ReopenBacklog(t.Context(), 7, "abcd")
	require.Error(t, err)
}

// The lookup must read what a real daemon serves: a drift in the metadata or
// cron job responses would otherwise be swallowed as a zero backlog and the
// prompt would silently vanish.
func TestReopenBacklogAgainstRealDaemon(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Ongoing review", Author: "operator"})
	require.NoError(t, err)

	request := fmt.Sprintf(`{"actor":"operator","name":"Review every minute","definition":{"version":1,"kind":"job","enabled":true,`+
		`"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"notify","recipient":"operator/consumer"},`+
		`"issue":{"kind":"per-run","parent_uid":%q,"title":"Review service"},"overlap":"allow","catchup":"all"}}`, parent.UID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/projects/%d/cron/jobs", env.URL, project.ID), strings.NewReader(request))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := env.HTTP.Do(httpReq)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	var created struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal(body, &created))

	client := NewClient(env.URL, env.HTTP)
	_, err = client.Close(ctx, project.ID, parent.ShortID, "operator")
	require.NoError(t, err)

	// Closing pauses the job; move the progress the daemon stored back so
	// three occurrences came due while the parent was closed. The daemon's own
	// key is kept so a client reading a different key finds no backlog.
	stored, err := env.DB.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(stored.Metadata), &values))
	var progressKeys []string
	for key := range values {
		if strings.HasSuffix(key, created.Job.UID) {
			progressKeys = append(progressKeys, key)
		}
	}
	require.Len(t, progressKeys, 1, "job creation stores one progress checkpoint on the parent")
	stale, err := json.Marshal(backlogJob{uid: created.Job.UID, missed: 3}.progress())
	require.NoError(t, err)
	values[progressKeys[0]] = stale
	raw, err := json.Marshal(values)
	require.NoError(t, err)
	_, err = env.DB.ExecContext(ctx, `UPDATE issues SET metadata=? WHERE id=?`, string(raw), parent.ID)
	require.NoError(t, err)

	count, err := client.ReopenBacklog(ctx, project.ID, parent.ShortID)
	require.NoError(t, err)
	require.Equal(t, 3, count)
}

// A passover cutoff past the missed occurrences leaves nothing to deliver,
// and an invalid cutoff fails the lookup instead of counting discarded work.
func TestReopenBacklogPassover(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			job := backlogJob{uid: backlogParentUID, catchup: "all", missed: 5}
			cutoff := time.Now().UTC().Add(time.Hour)
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/metadata") {
					respondJSON(t, w, map[string]any{"issue": map[string]any{"metadata": map[string]any{CronProgressPrefix + job.uid: job.progress()}}})
					return
				}
				respondJSON(t, w, map[string]any{"job": job.definition(), "passover": db.CronPassoverState{Through: cutoff, Invalid: invalid}})
			})
			count, err := client.ReopenBacklog(t.Context(), 7, "abcd")
			require.Zero(t, count)
			if invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
