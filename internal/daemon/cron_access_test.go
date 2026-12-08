package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// The owner may administer independent local grants; ordinary project writers
// receive only their current grant and cannot select another actor for it.
func TestCronAccessAdministrationAndEnforcement(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		ctx := t.Context()
		f := newProjectAccessFixture(t, store)
		base := fmt.Sprintf("/api/v1/projects/%d/cron", f.public.ID)
		code, _, raw := f.request(t, http.MethodGet, base+"/access", "admin", nil, nil)
		require.Equal(t, 200, code, string(raw))
		var response struct {
			Policy db.ProjectCronAccessPolicy `json:"policy"`
			Event  db.Event                   `json:"event"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Zero(t, response.Policy.Revision)
		grants := map[string]any{"define": db.CronGrant{Mode: "teams", TeamUIDs: []string{f.team.UID}}, "observe": db.CronGrant{Mode: "teams", TeamUIDs: []string{}}}
		code, _, raw = f.request(t, http.MethodPut, base+"/access", "admin", grants, nil)
		require.Equal(t, 400, code, string(raw))
		body := map[string]any{"define": grants["define"], "observe": grants["observe"], "revision": 0}
		sub := f.broadcaster.Subscribe(daemon.SubFilter{})
		defer sub.Unsub()
		code, _, raw = f.request(t, http.MethodPut, base+"/access", "admin", body, nil)
		require.Equal(t, 200, code, string(raw))
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Equal(t, int64(1), response.Policy.Revision)
		require.Equal(t, "project.cron_access_changed", response.Event.Type)
		require.Equal(t, db.BootstrapActor, response.Event.Actor)
		select {
		case event := <-sub.Ch:
			require.Equal(t, response.Event.UID, event.Event.UID)
		default:
			t.Fatal("policy audit not published")
		}
		code, _, raw = f.request(t, http.MethodPut, base+"/access", "admin", body, nil)
		require.Equal(t, 409, code, string(raw))
		require.Contains(t, string(raw), "revision_conflict")
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			code, _, raw = f.request(t, method, base+"/access", "member", body, nil)
			require.Equal(t, 404, code, string(raw))
		}
		// The bootstrap token cannot make attributed writes, so it is offered no
		// grants even though its policy administration works.
		code, _, raw = f.request(t, http.MethodGet, base+"/capabilities", "admin", nil, nil)
		require.Equal(t, 200, code, string(raw))
		var capabilities struct {
			Access db.CronAccess `json:"access"`
		}
		require.NoError(t, json.Unmarshal(raw, &capabilities))
		require.Equal(t, db.CronAccess{}, capabilities.Access, "bootstrap remains read-only")
		jobBody := map[string]any{"actor": "member", "name": "Example job", "definition": cronHTTPDefinition(t)}
		code, _, raw = f.request(t, http.MethodPost, base+"/jobs", "nonmember", jobBody, nil)
		require.Equal(t, 403, code, string(raw))
		require.Contains(t, string(raw), "cron_permission_denied")
		require.Contains(t, string(raw), "define grant")
		code, _, raw = f.request(t, http.MethodPost, base+"/jobs", "member", jobBody, nil)
		require.Equal(t, 201, code, string(raw))
		var job struct {
			Job db.CronJob `json:"job"`
		}
		require.NoError(t, json.Unmarshal(raw, &job))
		runBody := map[string]any{"job_uid": job.Job.UID, "definition_event_uid": job.Job.DefinitionEventUID, "actor": "member", "status": "running", "summary": map[string]any{"version": 1}, "expected_revision": 0}
		code, _, raw = f.request(t, http.MethodPut, base+"/runs/"+cronHTTPUID(t), "member", runBody, nil)
		require.Equal(t, 403, code, string(raw))
		require.Contains(t, string(raw), "observe grant")
		_, err := store.SetTeamMembership(ctx, f.team.UID, "member", false, "owner")
		require.NoError(t, err)
		paused := job.Job.Definition
		paused.Enabled = false
		code, _, raw = f.request(t, http.MethodPut, base+"/jobs/"+job.Job.UID, "member", map[string]any{"actor": "member", "name": job.Job.Name, "definition": paused, "expected_event_uid": job.Job.DefinitionEventUID}, nil)
		require.Equal(t, 200, code, string(raw), "pure pause remains permitted")
		require.NoError(t, json.Unmarshal(raw, &job))
		// Resuming an execute job re-enables it, so it needs the define grant on
		// both resume paths, and a refused discard leaves no missed-run cutoff.
		for _, discard := range []bool{false, true} {
			resume := map[string]any{"actor": "member", "expected_event_uid": job.Job.DefinitionEventUID, "discard_missed": discard}
			code, _, raw = f.request(t, http.MethodPost, base+"/jobs/"+job.Job.UID+"/resume", "member", resume, nil)
			require.Equalf(t, 403, code, "discard=%v: %s", discard, raw)
			require.Contains(t, string(raw), "define grant")
		}
		stored, err := store.CronJob(ctx, f.public.ID, job.Job.UID)
		require.NoError(t, err)
		require.False(t, stored.Definition.Enabled)
		require.Equal(t, job.Job.DefinitionEventUID, stored.DefinitionEventUID)
		project, err := store.ProjectByID(ctx, f.public.ID)
		require.NoError(t, err)
		require.NotContains(t, string(project.Metadata), db.CronPassoverMetadataPrefix+job.Job.UID)
	})
}

func TestCronAccessReapRequiresObserveGrant(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		ctx := t.Context()
		f := newProjectAccessFixture(t, store)
		base := fmt.Sprintf("/api/v1/projects/%d/cron", f.public.ID)
		policy, err := store.CronAccessPolicy(ctx, f.public.UID)
		require.NoError(t, err)
		policy.Observe = db.CronGrant{Mode: "teams", TeamUIDs: []string{f.team.UID}}
		_, _, err = store.SetCronAccessPolicy(ctx, policy, "owner")
		require.NoError(t, err)
		code, _, raw := f.request(t, http.MethodPost, base+"/jobs", "member", map[string]any{"actor": "member", "name": "Example job", "definition": cronHTTPDefinition(t)}, nil)
		require.Equal(t, 201, code, string(raw))
		var job struct {
			Job db.CronJob `json:"job"`
		}
		require.NoError(t, json.Unmarshal(raw, &job))
		id := cronHTTPUID(t)
		runBody := map[string]any{"job_uid": job.Job.UID, "definition_event_uid": job.Job.DefinitionEventUID, "actor": "member", "status": "running", "summary": map[string]any{"version": 1}, "expected_revision": 0}
		code, _, raw = f.request(t, http.MethodPut, base+"/runs/"+id, "member", runBody, nil)
		require.Equal(t, 200, code, string(raw))
		before, err := store.CronRun(ctx, f.public.ID, id)
		require.NoError(t, err)
		path := base + "/runs/" + id + "/reap"
		body := map[string]any{"actor": "nonmember", "expected_revision": before.Revision, "force": true}
		code, _, raw = f.request(t, http.MethodPost, path, "nonmember", body, nil)
		require.Equal(t, 403, code, string(raw))
		require.Contains(t, string(raw), "observe grant")
		after, err := store.CronRun(ctx, f.public.ID, id)
		require.NoError(t, err)
		require.Equal(t, "running", after.Status)
		require.Equal(t, before.Revision, after.Revision)
		body["actor"] = "member"
		code, _, raw = f.request(t, http.MethodPost, path, "member", body, nil)
		require.Equal(t, 200, code, string(raw))
		after, err = store.CronRun(ctx, f.public.ID, id)
		require.NoError(t, err)
		require.Equal(t, "unknown", after.Status)
		require.Equal(t, before.Revision+1, after.Revision)
	})
}

// A grant naming a team that does not exist is a client error, distinct from a
// project the caller cannot see.
func TestCronAccessUnknownTeamIsInvalid(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		path := fmt.Sprintf("/api/v1/projects/%d/cron/access", f.public.ID)
		missing, err := uid.New()
		require.NoError(t, err)
		body := map[string]any{"define": db.CronGrant{Mode: "teams", TeamUIDs: []string{missing}}, "observe": db.CronGrant{Mode: "any", TeamUIDs: []string{}}, "revision": 0}
		code, _, raw := f.request(t, http.MethodPut, path, "admin", body, nil)
		require.Equal(t, 400, code, string(raw))
		require.Contains(t, string(raw), "invalid_team")
		policy, err := store.CronAccessPolicy(t.Context(), f.public.UID)
		require.NoError(t, err)
		require.Zero(t, policy.Revision)
	})
}

// Admission is not a grant lease: a revocation committed before storage begins
// must fence the mutation, including a membership-only revocation.
func TestCronAccessRevokedAfterAdmission(t *testing.T) {
	for _, kind := range []string{"policy", "membership"} {
		t.Run(kind, func(t *testing.T) {
			projectAccessBackends(t, func(t *testing.T, store db.Storage) {
				var projectUID, teamUID string
				wrapped := beforeCronJobStore{Storage: store, before: func() error {
					if kind == "membership" {
						_, err := store.SetTeamMembership(t.Context(), teamUID, "member", false, "owner")
						return err
					}
					policy, err := store.CronAccessPolicy(t.Context(), projectUID)
					if err != nil {
						return err
					}
					policy.Define = db.CronGrant{Mode: "teams"}
					_, _, err = store.SetCronAccessPolicy(t.Context(), policy, "owner")
					return err
				}}
				f := newProjectAccessFixture(t, wrapped)
				// The project is public, so this team carries only the cron grant.
				team, _, err := store.CreateTeam(t.Context(), "cron-definers", "owner")
				require.NoError(t, err)
				_, err = store.SetTeamMembership(t.Context(), team.UID, "member", true, "owner")
				require.NoError(t, err)
				projectUID, teamUID = f.public.UID, team.UID
				policy, err := store.CronAccessPolicy(t.Context(), projectUID)
				require.NoError(t, err)
				policy.Define = db.CronGrant{Mode: "teams", TeamUIDs: []string{teamUID}}
				_, _, err = store.SetCronAccessPolicy(t.Context(), policy, "owner")
				require.NoError(t, err)
				code, _, raw := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", f.public.ID), "member", map[string]any{"actor": "member", "name": "Example job", "definition": cronHTTPDefinition(t)}, nil)
				require.Equal(t, 403, code, string(raw))
				require.Contains(t, string(raw), "cron_permission_denied")
				jobs, err := store.ListCronJobs(t.Context(), db.CronList{ProjectID: f.public.ID})
				require.NoError(t, err)
				require.Empty(t, jobs)
			})
		})
	}
}

// A merge moves the source's executable definitions into the target, so the
// route needs the target's define grant from a caller the policy constrains.
// A source with no cron content is not constrained.
func TestCronAccessProjectMergeRequiresTargetGrants(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		ctx := t.Context()
		f := newProjectAccessFixture(t, store)
		newPair := func(name string) (db.Project, db.Project) {
			source, err := store.CreateProject(ctx, name+"-source")
			require.NoError(t, err)
			target, err := store.CreateProject(ctx, name+"-target")
			require.NoError(t, err)
			policy, err := store.CronAccessPolicy(ctx, target.UID)
			require.NoError(t, err)
			policy.Define = db.CronGrant{Mode: "teams", TeamUIDs: []string{f.team.UID}}
			policy.Observe = db.CronGrant{Mode: "teams", TeamUIDs: []string{f.team.UID}}
			_, _, err = store.SetCronAccessPolicy(ctx, policy, "owner")
			require.NoError(t, err)
			return source, target
		}
		merge := func(source, target db.Project, actor string) (int, []byte) {
			code, _, raw := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/merge", target.ID), actor, map[string]any{"source_project_id": source.ID, "actor": actor}, nil)
			return code, raw
		}
		// The source is unrestricted, so a project writer defines its job.
		source, target := newPair("executable")
		code, _, raw := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", source.ID), "nonmember", map[string]any{"actor": "nonmember", "name": "Example job", "definition": cronHTTPDefinition(t)}, nil)
		require.Equal(t, 201, code, string(raw))
		code, raw = merge(source, target, "nonmember")
		require.Equal(t, 403, code, string(raw))
		require.Contains(t, string(raw), "cron_permission_denied")
		require.Contains(t, string(raw), "define grant")
		jobs, err := store.ListCronJobs(ctx, db.CronList{ProjectID: source.ID})
		require.NoError(t, err)
		require.Len(t, jobs, 1, "a denied merge moves nothing")
		code, raw = merge(source, target, "member")
		require.Equal(t, 200, code, string(raw))
		jobs, err = store.ListCronJobs(ctx, db.CronList{ProjectID: target.ID})
		require.NoError(t, err)
		require.Len(t, jobs, 1)

		source, target = newPair("empty")
		code, raw = merge(source, target, "nonmember")
		require.Equal(t, 200, code, string(raw))
	})
}
