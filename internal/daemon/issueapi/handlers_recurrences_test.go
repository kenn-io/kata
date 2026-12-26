package issueapi_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func seedRecurrence(t *testing.T, env *testenv.Env, projectID int64, rule, dtstart, tz, title string) db.Recurrence {
	t.Helper()
	rec, _, err := env.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{
		ProjectID: projectID, Actor: "tester",
		Rule: rule, DTStart: dtstart, Timezone: tz,
		Template: db.RecurrenceTemplate{Title: title},
	})
	require.NoError(t, err)
	return rec
}

func TestPostRecurrence_HappyPath(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")

	body := `{
		"actor":"tester",
		"rrule":"FREQ=WEEKLY",
		"dtstart":"2026-05-15",
		"timezone":"America/New_York",
		"template":{"title":"Weekly review"}
	}`
	resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), body)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusCreated, resp.StatusCode, "body: %s", raw)

	var out struct {
		Recurrence struct {
			UID string `json:"uid"`
		} `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Len(t, out.Recurrence.UID, 26)
}

func TestRecurrencePriorityLabels(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rec, _, err := env.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{
		ProjectID: p.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2026-05-15", Timezone: "UTC",
		Template: db.RecurrenceTemplate{Title: "old", Labels: []string{"p2"}},
	})
	require.NoError(t, err)
	baseURL := fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID)
	for _, label := range []string{"p0", " P2 ", " Priority:High "} {
		resp := daemontest.DoPost(t, env, baseURL, fmt.Sprintf(`{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":"UTC","template":{"title":"review","labels":[%q]}}`, label))
		raw := daemontest.ReadClose(t, resp)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
		assert.Contains(t, string(raw), "priority field")
	}
	resp := daemontest.DoPatch(t, env, baseURL+"/"+rec.UID, `{"actor":"tester","template":{"title":"new"}}`, `"rev-1"`)
	raw := daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "priority field")
	resp = daemontest.DoPatch(t, env, baseURL+"/"+rec.UID, `{"actor":"tester","template":{"title":"new"}}`, `"rev-2"`)
	raw = daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusPreconditionFailed, resp.StatusCode, string(raw))
	resp = daemontest.DoPatch(t, env, baseURL+"/"+rec.UID, `{"actor":"tester","template":{"labels":["area:ui","p2"]}}`, `"rev-1"`)
	raw = daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "remove the priority label from the issue or template and set the template priority")
	resp = daemontest.DoPatch(t, env, baseURL+"/"+rec.UID, `{"actor":"tester","template":{"title":"new","labels":["area:ui"]}}`, `"rev-1"`)
	raw = daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestPostRecurrence_AttachesInitialIssueAndAdvancesOnClose(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Weekly review", Author: "user-a",
	})
	require.NoError(t, err)

	body := fmt.Sprintf(`{
		"actor":"user-a",
		"initial_issue_ref":%q,
		"rrule":"FREQ=WEEKLY",
		"dtstart":"2026-08-03",
		"timezone":"UTC",
		"template":{"title":"Weekly review"}
	}`, issue.ShortID)
	resp := daemontest.DoPost(t, env,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, project.ID), body)
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusCreated, resp.StatusCode, "body: %s", raw)

	attached, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.NotNil(t, attached.RecurrenceID)
	require.NotNil(t, attached.OccurrenceKey)
	assert.Equal(t, "2026-08-03", *attached.OccurrenceKey)

	_, events, changed, err := env.DB.CloseIssueWithEvents(
		t.Context(), issue.ID, "done", "user-a", "Completed the scheduled review and recorded its outcome.", nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.GreaterOrEqual(t, len(events), 3)
	assert.Equal(t, "issue.created", events[len(events)-2].Type)
	assert.Equal(t, "recurrence.materialized", events[len(events)-1].Type)
	created, err := env.DB.IssueByID(t.Context(), *events[len(events)-2].IssueID)
	require.NoError(t, err)
	require.NotNil(t, created.OccurrenceKey)
	assert.Equal(t, "2026-08-10", *created.OccurrenceKey)
}

func TestPostRecurrence_InitialIssueRequiresFederatedClaim(t *testing.T) {
	for _, tc := range []struct {
		name        string
		claimHolder string
		wantStatus  int
	}{
		{name: "other actor", claimHolder: "user-b", wantStatus: http.StatusConflict},
		{name: "current actor", claimHolder: "user-a", wantStatus: http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			project := daemontest.CreateFederatedHubProject(t, env, "example-project")
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: project.ID, Title: "Weekly review", Author: "user-a",
			})
			require.NoError(t, err)
			_, err = env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
				ProjectID: project.ID,
				IssueRef:  issue.ShortID,
				Principal: db.ClaimPrincipal{
					HolderInstanceUID: env.DB.InstanceUID(),
					Holder:            tc.claimHolder,
				},
				ClaimKind: "hard",
				Purpose:   "edit recurring task",
				Now:       time.Now().UTC(),
			})
			require.NoError(t, err)

			body := fmt.Sprintf(`{
				"actor":"user-a",
				"initial_issue_ref":%q,
				"rrule":"FREQ=WEEKLY",
				"dtstart":"2026-08-03",
				"timezone":"UTC",
				"template":{"title":"Weekly review"}
			}`, issue.ShortID)
			resp := daemontest.DoPost(t, env,
				fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, project.ID), body)
			raw := daemontest.ReadClose(t, resp)
			if tc.wantStatus == http.StatusConflict {
				daemontest.AssertAPIError(t, resp.StatusCode, raw, tc.wantStatus, "claim_denied")
			} else {
				assert.Equal(t, tc.wantStatus, resp.StatusCode, string(raw))
			}
		})
	}
}

func TestPatchRecurrence_RequiresIfMatch(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "old")

	// No If-Match header — handler must reject with 400.
	resp := daemontest.DoPatch(t, env,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
		`{"actor":"tester","template":{"title":"new"}}`, "")
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestPatchRecurrence_HappyPathReturnsNewETag(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "old")

	resp := daemontest.DoPatch(t, env,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
		`{"actor":"tester","template":{"title":"new"}}`, `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, `"rev-2"`, resp.Header.Get("ETag"))
}

func TestPatchRecurrence_ClearsTemplateOwnerAndPriority(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	owner := "user-a"
	priority := int64(2)
	recurrence, _, err := env.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "tester",
		Rule: "FREQ=WEEKLY", DTStart: "2026-05-15", Timezone: "UTC",
		Template: db.RecurrenceTemplate{
			Title: "Weekly review", Owner: &owner, Priority: &priority,
		},
	})
	require.NoError(t, err)

	response := daemontest.DoPatch(t, env,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, project.ID, recurrence.UID),
		`{"actor":"tester","template":{"clear_owner":true,"clear_priority":true}}`, `"rev-1"`)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)

	updated, err := env.DB.GetRecurrenceByID(t.Context(), recurrence.ID)
	require.NoError(t, err)
	assert.Nil(t, updated.TemplateOwner)
	assert.Nil(t, updated.TemplatePriority)
}

func TestDeleteRecurrence_SoftDeletes(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "x")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s?actor=tester", env.URL, p.ID, rec.UID), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("If-Match", `"rev-1"`)

	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Listing should be empty now.
	list, err := env.DB.ListRecurrencesByProject(t.Context(), p.ID)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestDeleteRecurrence_StaleIfMatchReturns412(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	recurrence := seedRecurrence(t, env, project.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "old")
	recurrenceURL := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, project.ID, recurrence.UID)

	patched := daemontest.DoPatch(t, env, recurrenceURL,
		`{"actor":"user-a","template":{"title":"new"}}`, `"rev-1"`)
	require.Equal(t, http.StatusOK, patched.StatusCode)
	require.NoError(t, patched.Body.Close())

	response := daemontest.DoReqEnv(t, env, http.MethodDelete, recurrenceURL+"?actor=user-a", "", `"rev-1"`)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusPreconditionFailed, response.StatusCode)

	active, err := env.DB.GetRecurrenceByID(t.Context(), recurrence.ID)
	require.NoError(t, err)
	assert.Nil(t, active.DeletedAt)
	assert.Equal(t, int64(2), active.Revision)
}

func TestShowRecurrence_AfterDeleteReturns404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "p")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "x")
	recURL := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)

	// Delete the recurrence.
	resp := daemontest.DoDeleteWithIfMatch(t, env, recURL+"?actor=tester", `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// GET after soft-delete must return 404.
	resp2 := daemontest.DoGet(t, env, recURL)
	defer func() { _ = resp2.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

func TestPatchRecurrence_AfterDeleteReturns404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "p")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "x")
	recURL := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)

	// Delete the recurrence.
	resp := daemontest.DoDeleteWithIfMatch(t, env, recURL+"?actor=tester", `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// PATCH after soft-delete must return 404, not 500.
	resp2 := daemontest.DoPatch(t, env, recURL, `{"actor":"tester","template":{"title":"new"}}`, `"rev-2"`)
	defer func() { _ = resp2.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

func TestDeleteRecurrence_AfterDeleteReturns404(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "p")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "x")
	recURL := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)

	// First delete.
	resp := daemontest.DoDeleteWithIfMatch(t, env, recURL+"?actor=tester", `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Second delete must return 404, not 500.
	resp2 := daemontest.DoDeleteWithIfMatch(t, env, recURL+"?actor=tester", `"rev-1"`)
	defer func() { _ = resp2.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

func TestListRecurrences_ByProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	_ = seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "a")
	_ = seedRecurrence(t, env, p.ID, "FREQ=MONTHLY", "2026-05-01", "UTC", "b")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer tok")

	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var out struct {
		Recurrences []db.Recurrence `json:"recurrences"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	assert.Len(t, out.Recurrences, 2)
}

func TestCreateRecurrence_InvalidLabelReturns400(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")

	body := `{
		"actor":"tester",
		"rrule":"FREQ=WEEKLY",
		"dtstart":"2026-05-15",
		"timezone":"UTC",
		"template":{"title":"t","labels":["hello world"]}
	}`
	resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), body)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestPatchRecurrence_InvalidLabelReturns400(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "t")

	body := `{"actor":"tester","template":{"labels":["hello world"]}}`
	resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
		body, `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// TestCreateRecurrence_InvalidInputsReturn400 covers the
// ErrInvalidRecurrence → 400 mapping on POST. Without these mappings each
// case would surface as a 500 — only ErrLabelInvalid was previously bridged
// to 400.
func TestCreateRecurrence_InvalidInputsReturn400(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"bad_timezone", `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":"Not/AZone","template":{"title":"t"}}`},
		{"lowercase_local", `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":"local","template":{"title":"t"}}`},
		{"padded_local", `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":" Local ","template":{"title":"t"}}`},
		{"bad_rrule", `{"actor":"tester","rrule":"NOT-A-VALID-RRULE","dtstart":"2026-05-15","timezone":"UTC","template":{"title":"t"}}`},
		{"blank_title", `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":"UTC","template":{"title":"   "}}`},
		{"null_metadata", `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-05-15","timezone":"UTC","template":{"title":"t","metadata":null}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			p := daemontest.SeedProject(t, env, "src")
			resp := daemontest.DoPost(t, env,
				fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), tc.body)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestPatchRecurrence_InvalidInputsReturn400 covers the patch-side
// ErrInvalidRecurrence → 400 mapping: the effective (rrule, dtstart, tz)
// triple plus template invariants (non-blank title, object metadata) are
// validated before write so unparseable state can't persist and explode at
// materialization time.
func TestPatchRecurrence_InvalidInputsReturn400(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"bad_timezone", `{"actor":"tester","timezone":"Not/AZone"}`},
		{"lowercase_local", `{"actor":"tester","timezone":"local"}`},
		{"padded_local", `{"actor":"tester","timezone":" Local "}`},
		{"bad_rrule", `{"actor":"tester","rrule":"NOT-A-VALID-RRULE"}`},
		{"blank_title", `{"actor":"tester","template":{"title":"   "}}`},
		{"non_object_metadata", `{"actor":"tester","template":{"metadata":[1,2,3]}}`},
		// "metadata":null is intentionally NOT tested here: the patch
		// shape uses *jsontext.Value, and encoding/json decodes a JSON
		// null into a nil pointer — so the daemon treats it as "no
		// metadata patch supplied" and the validation branch never runs.
		// The create-side equivalent IS rejected (see the create test
		// table) because that field is a value-type jsontext.Value.
		// TestPatchRecurrence_NullMetadata_NoOp pins the no-op contract.
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			p := daemontest.SeedProject(t, env, "src")
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "t")
			resp := daemontest.DoPatch(t, env,
				fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
				tc.body, `"rev-1"`)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestPatchRecurrence_NullMetadata_NoOp pins the null-as-absent semantics
// for the *jsontext.Value Metadata field on RecurrenceTemplateUpdateInput.
// Sending `{"template":{"metadata":null}}` decodes the pointer to nil, which
// the handler treats identically to omitting the field — the row is not
// touched and the revision is not bumped. Codified so a future tri-state
// refactor cannot silently flip the meaning to "clear the metadata blob".
func TestPatchRecurrence_NullMetadata_NoOp(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	seeded := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-05-15", "UTC", "t")

	resp := daemontest.DoPatch(t, env,
		fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, seeded.UID),
		`{"actor":"tester","template":{"metadata":null}}`, `"rev-1"`)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	assert.Equal(t, `"rev-1"`, resp.Header.Get("ETag"))
	assert.Contains(t, string(raw), `"changed":false`)

	got, err := env.DB.GetRecurrenceByUID(t.Context(), seeded.UID)
	require.NoError(t, err)
	assert.Equal(t, seeded.Revision, got.Revision)
	assert.Equal(t, seeded.TemplateMetadata, got.TemplateMetadata)
}

// The admission contract forbids introducing Local, without mutating any state.
func TestPostRecurrenceRejectsLocal(t *testing.T) {
	for _, attach := range []bool{false, true} {
		t.Run(fmt.Sprintf("attach=%t", attach), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			p := daemontest.SeedProject(t, env, "example-project")
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: p.ID, Title: "Weekly review", Author: "tester",
			})
			require.NoError(t, err)
			ref := ""
			if attach {
				ref = issue.ShortID
			}
			before := recurrenceWriteCursor(t, env)
			body := fmt.Sprintf(`{"actor":"tester","initial_issue_ref":%q,"rrule":"FREQ=WEEKLY","dtstart":"2026-08-03","timezone":"Local","template":{"title":"Weekly review"}}`, ref)
			resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), body)
			assertLocalTimezoneError(t, resp.StatusCode, daemontest.ReadClose(t, resp))
			recs, err := env.DB.ListRecurrencesByProject(t.Context(), p.ID)
			require.NoError(t, err)
			assert.Empty(t, recs)
			afterIssue, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			assert.Equal(t, issue, afterIssue)
			assert.Equal(t, before, recurrenceWriteCursor(t, env))
		})
	}
}

func TestPatchRecurrenceRejectsLocalTimezoneChange(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-08-03", "UTC", "Weekly review")
	before := recurrenceWriteCursor(t, env)
	resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
		`{"actor":"tester","timezone":"Local","rrule":"FREQ=DAILY","template":{"title":"Changed"}}`, `"rev-1"`)
	assertLocalTimezoneError(t, resp.StatusCode, daemontest.ReadClose(t, resp))
	after, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
	require.NoError(t, err)
	assert.Equal(t, rec, after)
	assert.Equal(t, before, recurrenceWriteCursor(t, env))
}

func TestPatchRecurrenceLocalStaleRevision(t *testing.T) {
	for _, originalZone := range []string{"UTC", "Local"} {
		t.Run(originalZone, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			p := daemontest.SeedProject(t, env, "example-project")
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-08-03", originalZone, "Weekly review")
			url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
			// Another writer switches away from legacy Local (or updates UTC).
			resp := daemontest.DoPatch(t, env, url, `{"actor":"tester","timezone":"UTC","template":{"title":"Updated"}}`, `"rev-1"`)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
			current, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
			require.NoError(t, err)
			before := recurrenceWriteCursor(t, env)
			for _, revision := range []int64{math.MinInt64, -1, 0, 1, 3, math.MaxInt64} {
				resp = daemontest.DoPatch(t, env, url, `{"actor":"tester","timezone":"Local"}`, fmt.Sprintf(`"rev-%d"`, revision))
				daemontest.AssertAPIError(t, resp.StatusCode, daemontest.ReadClose(t, resp), http.StatusPreconditionFailed, "revision_conflict")
			}
			after, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
			require.NoError(t, err)
			assert.Equal(t, current, after)
			assert.Equal(t, before, recurrenceWriteCursor(t, env))
		})
	}
}

// Track both the event log and browser snapshot cursor, so rejected writes
// cannot silently invalidate snapshots or leave an event behind.
func recurrenceWriteCursor(t require.TestingT, env *testenv.Env) [2]int64 {
	event, err := env.DB.MaxEventID(context.Background())
	require.NoError(t, err)
	cursor, err := env.DB.UIEventCursor(context.Background())
	require.NoError(t, err)
	return [2]int64{event, cursor}
}

func assertLocalTimezoneError(t require.TestingT, status int, raw []byte) {
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	var out struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "validation", out.Error.Code)
	for _, word := range []string{"timezone", "Local", "host", "IANA"} {
		require.Contains(t, out.Error.Message, word)
	}
}

// Generate valid schedules and nonblank Unicode titles. The date/interval
// subset keeps recurrence evaluation cheap; text is capped at materialization.
func drawRecurrenceFields(t *rapid.T) (rule, date, title string) {
	first := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2100, 12, 31, 0, 0, 0, 0, time.UTC)
	days := int(last.Sub(first) / (24 * time.Hour))
	date = first.AddDate(0, 0, rapid.IntRange(0, days).Draw(t, "start date offset")).Format("2006-01-02")
	frequency := rapid.SampledFrom([]string{"DAILY", "WEEKLY", "MONTHLY", "YEARLY"}).Draw(t, "frequency")
	interval := rapid.IntRange(1, 30).Draw(t, "interval")
	rule = fmt.Sprintf("FREQ=%s;INTERVAL=%d", frequency, interval)
	text := []rune(rapid.String().Draw(t, "title"))
	if len(text) > 128 {
		text = text[:128]
	}
	return rule, date, "Review " + string(text)
}

func TestPatchRecurrenceLocalCompatibilityProperty(t *testing.T) {
	// Rapid configures case counts per process; keep this test's existing budget.
	previousChecks := flag.Lookup("rapid.checks").Value.String()
	require.NoError(t, flag.Set("rapid.checks", "24"))
	defer func() { require.NoError(t, flag.Set("rapid.checks", previousChecks)) }()
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rapid.Check(t, func(rt *rapid.T) {
		rule, date, title := drawRecurrenceFields(rt)
		for _, echo := range []bool{false, true} {
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "1999-01-01", "Local", "Old title")
			body := map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "template": map[string]any{"title": title}}
			if echo {
				body["timezone"] = "Local"
			}
			raw, err := json.Marshal(body)
			require.NoError(rt, err)
			url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
			resp := daemontest.DoPatch(t, env, url, string(raw), `"rev-1"`)
			require.Equal(rt, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
			require.Equal(rt, `"rev-2"`, resp.Header.Get("ETag"))
			// Read via HTTP too: historical values remain visible unchanged.
			resp = daemontest.DoGet(t, env, url)
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			require.Equal(rt, http.StatusOK, resp.StatusCode)
			require.NoError(rt, json.Unmarshal(daemontest.ReadClose(t, resp), &out))
			require.Equal(rt, "Local", out.Recurrence.Timezone)
			require.Equal(rt, rule, out.Recurrence.RRule)
			require.Equal(rt, date, out.Recurrence.DTStart)
			require.Equal(rt, title, out.Recurrence.TemplateTitle)
			require.Equal(rt, int64(2), out.Recurrence.Revision)
			require.Equal(rt, &date, out.Recurrence.NextOccurrenceKey)
		}
	})
}

func TestPostRecurrenceAcceptedTimezoneProperty(t *testing.T) {
	previousChecks := flag.Lookup("rapid.checks").Value.String()
	require.NoError(t, flag.Set("rapid.checks", "24"))
	defer func() { require.NoError(t, flag.Set("rapid.checks", previousChecks)) }()
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rapid.Check(t, func(rt *rapid.T) {
		rule, date, title := drawRecurrenceFields(rt)
		// Enumerate the supported value classes; generate their schedules.
		for _, zone := range []string{"UTC", "America/New_York", "Europe/London", "Asia/Kathmandu", "US/Eastern", "Etc/GMT+5", ""} {
			body, err := json.Marshal(map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "timezone": zone, "template": map[string]any{"title": title}})
			require.NoError(rt, err)
			resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), string(body))
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			raw := daemontest.ReadClose(t, resp)
			require.Equal(rt, http.StatusCreated, resp.StatusCode, string(raw))
			require.NoError(rt, json.Unmarshal(raw, &out))
			require.Equal(rt, zone, out.Recurrence.Timezone)
			require.Equal(rt, rule, out.Recurrence.RRule)
			require.Equal(rt, date, out.Recurrence.DTStart)
			require.Equal(rt, title, out.Recurrence.TemplateTitle)
			require.Equal(rt, &date, out.Recurrence.NextOccurrenceKey)
		}
	})
}

func TestPatchRecurrenceLocalAdvancement(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Weekly review", Author: "tester"})
	require.NoError(t, err)
	legacy, err := env.DB.CreateRecurrenceForIssue(t.Context(), db.CreateRecurrenceForIssueIn{
		IssueID:    issue.ID,
		Recurrence: db.CreateRecurrenceIn{ProjectID: p.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2026-08-03", Timezone: "Local", Template: db.RecurrenceTemplate{Title: "Weekly review"}},
	})
	require.NoError(t, err)
	// A schedule edit must still recompute from the last materialized issue.
	resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, legacy.Recurrence.UID),
		`{"actor":"tester","rrule":"FREQ=DAILY;INTERVAL=2","timezone":"Local"}`, fmt.Sprintf(`"rev-%d"`, legacy.Recurrence.Revision))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	current, err := env.DB.GetRecurrenceByUID(t.Context(), legacy.Recurrence.UID)
	require.NoError(t, err)
	require.NotNil(t, current.NextOccurrenceKey)
	assert.Equal(t, "2026-08-05", *current.NextOccurrenceKey)
	resp = daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/close", env.URL, p.ID, issue.ShortID),
		`{"actor":"tester","reason":"done","message":"Completed the scheduled review and recorded its outcome.","evidence":[{"type":"reviewed-paths","paths":["review.md"]}]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	current, err = env.DB.GetRecurrenceByUID(t.Context(), legacy.Recurrence.UID)
	require.NoError(t, err)
	require.NotNil(t, current.LastMaterializedUID)
	next, err := env.DB.IssueByUID(t.Context(), *current.LastMaterializedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, next.OccurrenceKey)
	assert.Equal(t, "2026-08-05", *next.OccurrenceKey)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(next.Metadata), &metadata))
	assert.Equal(t, "Local", metadata["timezone"])
	assert.Equal(t, "2026-08-05", metadata["scheduled_on"])
	require.NotNil(t, current.NextOccurrenceKey)
	assert.Equal(t, "2026-08-07", *current.NextOccurrenceKey)
}

func TestPatchRecurrenceLocalSwitchAwayAndBackProperty(t *testing.T) {
	previousChecks := flag.Lookup("rapid.checks").Value.String()
	require.NoError(t, flag.Set("rapid.checks", "24"))
	defer func() { require.NoError(t, flag.Set("rapid.checks", previousChecks)) }()
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rapid.Check(t, func(rt *rapid.T) {
		rule, date, title := drawRecurrenceFields(rt)
		for _, zone := range []string{"UTC", "America/New_York", "Europe/London", "Asia/Kathmandu", "US/Eastern", "Etc/GMT+5", ""} {
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "1999-01-01", "Local", "Old title")
			body, err := json.Marshal(map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "timezone": zone, "template": map[string]any{"title": title}})
			require.NoError(rt, err)
			resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID), string(body), `"rev-1"`)
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			raw := daemontest.ReadClose(t, resp)
			require.Equal(rt, http.StatusOK, resp.StatusCode, string(raw))
			require.NoError(rt, json.Unmarshal(raw, &out))
			require.Equal(rt, zone, out.Recurrence.Timezone)
			require.Equal(rt, rule, out.Recurrence.RRule)
			require.Equal(rt, date, out.Recurrence.DTStart)
			require.Equal(rt, title, out.Recurrence.TemplateTitle)
			require.Equal(rt, &date, out.Recurrence.NextOccurrenceKey)
			before := recurrenceWriteCursor(rt, env)
			resp = daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
				`{"actor":"tester","timezone":"Local"}`, fmt.Sprintf(`"rev-%d"`, out.Recurrence.Revision))
			assertLocalTimezoneError(rt, resp.StatusCode, daemontest.ReadClose(t, resp))
			after, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
			require.NoError(rt, err)
			require.Equal(rt, out.Recurrence, after)
			require.Equal(rt, before, recurrenceWriteCursor(rt, env))
		}
	})
}

func TestPostRecurrenceRejectsLocalBeforeClaimRefresh(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project, issue := daemontest.CreateShowClaimSpokeProject(t, env)
	now := time.Now().UTC()
	cachedAt := now.Add(-time.Minute)
	err := env.DB.ApplyClaimStatus(t.Context(), project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4CD",
			Holder:            "cached-holder",
			ClientKind:        "cli",
		},
		Claim:  daemontest.ShowIssueCachedClaim(issue, "cached-holder", cachedAt),
		HubNow: cachedAt,
	})
	require.NoError(t, err)
	var calls int
	hubNow := now.Add(time.Second)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "Bearer claim-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v1/projects/42/issues/"+issue.ShortID+"/lease", r.URL.Path)
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
			Held: true,
			Holder: api.ClaimPrincipalOut{
				HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
				Holder:            "hub-holder",
				ClientKind:        "cli",
			},
			Claim:  daemontest.ShowIssueClaimOut(issue, "hub-holder", hubNow),
			HubNow: hubNow,
		}))
	}))
	t.Cleanup(hub.Close)
	daemontest.WriteShowClaimSpokeBinding(t, env, project, hub.URL, "claim-token", "claim")
	binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	binding.PushEnabled = true
	binding.Actor = "tester"
	_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	beforeClaim, err := env.DB.ClaimStatusReadOnly(t.Context(), project.ID, issue.ShortID, now)
	require.NoError(t, err)
	before := recurrenceWriteCursor(t, env)
	body := fmt.Sprintf(`{"actor":"tester","initial_issue_ref":%q,"rrule":"FREQ=WEEKLY","dtstart":"2026-08-03","timezone":"Local","template":{"title":"Weekly review"}}`, issue.ShortID)
	resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, project.ID), body)
	raw := daemontest.ReadClose(t, resp)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	if resp.StatusCode == http.StatusBadRequest {
		assertLocalTimezoneError(t, resp.StatusCode, raw)
	}
	afterClaim, err := env.DB.ClaimStatusReadOnly(t.Context(), project.ID, issue.ShortID, now)
	require.NoError(t, err)
	assert.Equal(t, 0, calls)
	assert.Equal(t, beforeClaim, afterClaim)
	afterIssue, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, issue, afterIssue)
	recs, err := env.DB.ListRecurrencesByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, recs)
	assert.Equal(t, before, recurrenceWriteCursor(t, env))
}

// Return a snapshot taken before another writer commits. This deterministically
// places that commit between the handler's read and storage's revision check.
type recurrenceReadInterleaveStorage struct {
	db.Storage
	once      sync.Once
	afterRead func(context.Context, db.Recurrence) error
}

func (s *recurrenceReadInterleaveStorage) GetRecurrenceByUID(ctx context.Context, uid string) (db.Recurrence, error) {
	rec, err := s.Storage.GetRecurrenceByUID(ctx, uid)
	if err == nil {
		s.once.Do(func() { err = s.afterRead(ctx, rec) })
	}
	return rec, err
}

func TestPatchRecurrenceLocalFutureRevisionInterleaving(t *testing.T) {
	for _, originalZone := range []string{"UTC", "Local"} {
		t.Run(originalZone, func(t *testing.T) {
			var storage *recurrenceReadInterleaveStorage
			env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) {
				storage = &recurrenceReadInterleaveStorage{Storage: cfg.DB}
				cfg.DB = storage
			})
			p := daemontest.SeedProject(t, env, "example-project")
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-08-03", originalZone, "Weekly review")
			type committedState struct {
				rec    db.Recurrence
				cursor [2]int64
			}
			committed := make(chan committedState, 1)
			storage.afterRead = func(ctx context.Context, read db.Recurrence) error {
				zone, title := "UTC", "Concurrent edit"
				result, err := storage.PatchRecurrence(ctx, db.PatchRecurrenceIn{
					RecurrenceID: read.ID, IfMatchRev: read.Revision, Actor: "other-writer",
					Update: db.RecurrenceUpdate{Timezone: &zone, TemplateTitle: &title},
				})
				if err != nil {
					return err
				}
				event, err := env.DB.MaxEventID(ctx)
				if err != nil {
					return err
				}
				cursor, err := env.DB.UIEventCursor(ctx)
				if err != nil {
					return err
				}
				committed <- committedState{result.Recurrence, [2]int64{event, cursor}}
				return nil
			}
			resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
				`{"actor":"tester","timezone":"Local"}`, `"rev-2"`)
			daemontest.AssertAPIError(t, resp.StatusCode, daemontest.ReadClose(t, resp), http.StatusPreconditionFailed, "revision_conflict")
			want := <-committed
			after, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
			require.NoError(t, err)
			assert.Equal(t, "UTC", after.Timezone)
			assert.Equal(t, int64(2), after.Revision)
			assert.Equal(t, want.rec, after)
			assert.Equal(t, want.cursor, recurrenceWriteCursor(t, env))
		})
	}
}

func TestRecurrenceRejectsHostDependentTimezone(t *testing.T) {
	const zone = "EST"
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-08-03", "UTC", "Weekly review")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Existing", Author: "tester"})
	require.NoError(t, err)
	before := recurrenceWriteCursor(t, env)
	for _, ref := range []string{"", issue.ShortID} {
		body := fmt.Sprintf(`{"actor":"tester","initial_issue_ref":%q,"rrule":"FREQ=WEEKLY","dtstart":"2026-08-03","timezone":%q,"template":{"title":"New"}}`, ref, zone)
		resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), body)
		raw := daemontest.ReadClose(t, resp)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), zone)
	}
	url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
	resp := daemontest.DoPatch(t, env, url, fmt.Sprintf(`{"actor":"tester","timezone":%q}`, zone), `"rev-1"`)
	raw := daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), zone)
	resp = daemontest.DoPatch(t, env, url, fmt.Sprintf(`{"actor":"tester","timezone":%q}`, zone), `"rev-99"`)
	daemontest.AssertAPIError(t, resp.StatusCode, daemontest.ReadClose(t, resp), http.StatusPreconditionFailed, "revision_conflict")
	assert.Equal(t, before, recurrenceWriteCursor(t, env))
}

func TestRecurrenceTemplateTimezoneWriteValidation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2026-08-03", "UTC", "Weekly review")
	url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID)
	resp := daemontest.DoPost(t, env, url, `{"actor":"tester","rrule":"FREQ=WEEKLY","dtstart":"2026-08-03","timezone":"UTC","template":{"title":"New","metadata":{"deadline_on":"2026-08-20[EST]"}}}`)
	raw := daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	resp = daemontest.DoPatch(t, env, url+"/"+rec.UID, `{"actor":"tester","template":{"metadata":{"deadline_on":"2026-08-20[EST]"}}}`, `"rev-1"`)
	raw = daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
}

func TestRecurrenceLegacyTimezoneAndTemplate(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	for _, echo := range []bool{false, true} {
		rec, _, err := env.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{ProjectID: p.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2026-08-03", Timezone: "EST", Template: db.RecurrenceTemplate{Title: "Legacy", Metadata: []byte(`{"deadline_on":"2026-08-20[EST]"}`)}})
		require.NoError(t, err)
		body := `{"actor":"tester","template":{"metadata":{"deadline_on":"2026-08-20[EST]","custom":"new"}}}`
		if echo {
			body = `{"actor":"tester","timezone":"EST","template":{"metadata":{"deadline_on":"2026-08-20[\u0045ST]","custom":"new"}}}`
		}
		url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
		resp := daemontest.DoPatch(t, env, url, body, `"rev-1"`)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	}
}

func TestRecurrenceOpaqueLargeNumber(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	rec, _, err := env.DB.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{ProjectID: p.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2026-08-03", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Example", Metadata: []byte(`{"big":1e400}`)}})
	require.NoError(t, err)
	url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
	resp := daemontest.DoPatch(t, env, url, `{"actor":"tester","template":{"metadata":{"big":1}}}`, `"rev-1"`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
}

func TestRecurrencePullOnlySpoke(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "spoke-project")
	_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: 42, HubProjectUID: p.UID, Enabled: true, PushEnabled: false, Actor: "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(p.ID)+"/recurrences", map[string]any{
		"actor": "tester", "rrule": "FREQ=WEEKLY", "dtstart": "2027-02-01", "timezone": "UTC",
		"template": map[string]string{"title": "Weekly report"},
	}, map[string]string{"Authorization": "Bearer tok"})
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "%s", raw)
	var response api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &response))
	assert.Equal(t, "federated_read_only", response.Error.Code)
	assert.NotContains(t, response.Error.Hint, "--repeat -")
}

func TestRecurrenceWritableSpoke(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "spoke-project")
	rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "2027-02-01", "UTC", "Weekly review")
	_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: 42, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "tester",
	})
	require.NoError(t, err)

	path := daemontest.ProjectPath(p.ID) + "/recurrences"
	headers := map[string]string{"Authorization": "Bearer tok", "If-Match": `"rev-1"`}
	check := func(method, path string, body any, headers map[string]string, message, hint string) {
		t.Helper()
		resp, raw := daemontest.EnvDoRaw(t, env, method, path, body, headers)
		require.Equalf(t, http.StatusConflict, resp.StatusCode, "%s", raw)
		var response api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &response))
		assert.Equal(t, "federated_read_only", response.Error.Code)
		assert.Equal(t, message, response.Error.Message)
		assert.Equal(t, hint, response.Error.Hint)
	}
	check(http.MethodPost, path, map[string]any{
		"actor": "tester", "rrule": "FREQ=WEEKLY", "dtstart": "2027-02-01", "timezone": "UTC",
		"template": map[string]string{"title": "Weekly report"},
	}, map[string]string{"Authorization": "Bearer tok"},
		"repeating tasks are set up and changed on the project's owning hub",
		"If this issue already repeats on this computer, stop that first with kata schedule <ref> --repeat - here. Then set up the repeat on the project's owning hub with --daemon <hub-name>.")
	path += "/" + rec.UID
	check(http.MethodPatch, path, map[string]string{"actor": "tester", "rrule": "FREQ=DAILY"}, headers,
		"this repeat is held on this computer; stop it here first, then set it up on the project's owning hub",
		"Run kata schedule <ref> --repeat - here, then set up the repeat with --daemon <hub-name>.")
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodDelete, path+"?actor=tester", nil, headers)
	require.Equalf(t, http.StatusNoContent, resp.StatusCode, "%s", raw)
}
