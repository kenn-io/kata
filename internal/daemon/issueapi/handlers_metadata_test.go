package issueapi_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type getIssueMetadataBody struct {
	Issue struct {
		ShortID  string                    `json:"short_id"`
		Metadata map[string]jsontext.Value `json:"metadata"`
		Revision int64                     `json:"revision"`
	} `json:"issue"`
}

func TestGetIssueMetadataReturnsLocalFieldsWithoutClaimRefresh(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateShowClaimSpokeProject(t, env)
	patched, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: issue.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"custom": jsontext.Value(`{"nested":[1,true,"x"]}`),
		},
	})
	require.NoError(t, err)

	var claimStatusCalls atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		claimStatusCalls.Add(1)
		http.Error(w, "claim status must not be called", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)
	daemontest.WriteShowClaimSpokeBinding(t, env, project, hub.URL, "claim-token", "claim")

	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", project.ID, issue.ShortID)
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	assert.Equal(t, int64(0), claimStatusCalls.Load())

	var body getIssueMetadataBody
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, issue.ShortID, body.Issue.ShortID)
	assert.Equal(t, patched.Issue.Revision, body.Issue.Revision)
	require.JSONEq(t, `{"nested":[1,true,"x"]}`, string(body.Issue.Metadata["custom"]))
	var envelope map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var issueObject map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(envelope["issue"], &issueObject))
	assert.NotContains(t, issueObject, "status")
}

func TestGetIssueMetadataPreservesEmptyObject(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.SeedProjectAndIssue(t, env)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", project.ID, issue.ShortID)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var body getIssueMetadataBody
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.NotNil(t, body.Issue.Metadata)
	assert.Empty(t, body.Issue.Metadata)
	assert.Contains(t, string(raw), `"metadata":{}`)
}

func TestGetIssueMetadataRejectsInvisibleReferences(t *testing.T) {
	t.Run("deleted issue", func(t *testing.T) {
		env := testenv.New(t)
		project, issue := daemontest.SeedProjectAndIssue(t, env)
		_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", project.ID, issue.ShortID)
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusNotFound, "issue_not_found")
	})

	t.Run("cross project uid", func(t *testing.T) {
		env := testenv.New(t)
		project, _ := daemontest.SeedProjectAndIssue(t, env)
		otherProject, err := env.DB.CreateProject(t.Context(), "other-project")
		require.NoError(t, err)
		otherIssue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: otherProject.ID, Title: "other issue", Author: "tester",
		})
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", project.ID, otherIssue.UID)
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusNotFound, "issue_not_found")
	})

	t.Run("archived project", func(t *testing.T) {
		env := testenv.New(t)
		project, issue := daemontest.SeedProjectAndIssue(t, env)
		_, _, err := env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
			ProjectID: project.ID, Actor: "tester", Force: true,
		})
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", project.ID, issue.ShortID)
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusNotFound, "project_not_found")
	})
}

// metadataSubject parameterises the issue + project metadata tests over a
// common setup that returns the patch URL and starting revision for the
// subject entity. The PATCH wire shape is identical across both subjects;
// envKey is the top-level response JSON key ("issue" or "project") under
// which the entity's metadata and revision are nested so the test body
// can decode both response shapes without hand-rolling per-subject structs.
type metadataSubject struct {
	name   string
	envKey string
	setup  func(t *testing.T, env *testenv.Env) (url string, rev int64)
}

func metadataSubjects() []metadataSubject {
	return []metadataSubject{
		{
			"issue", "issue",
			func(t *testing.T, env *testenv.Env) (string, int64) {
				p, iss := daemontest.SeedProjectAndIssue(t, env)
				return fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata",
					env.URL, p.ID, iss.ShortID), iss.Revision
			},
		},
		{
			"project", "project",
			func(t *testing.T, env *testenv.Env) (string, int64) {
				p := daemontest.SeedProject(t, env, "proj")
				return fmt.Sprintf("%s/api/v1/projects/%d/metadata",
					env.URL, p.ID), p.Revision
			},
		},
	}
}

// decodeMetadataEnvelope pulls the {metadata, revision} pair from the
// subject-specific envelope key in a PATCH response body. metadata is a JSON
// object on the wire; the helper returns it as the raw bytes (rendered as a
// string for substring assertions on the well-formed marshal output).
func decodeMetadataEnvelope(t *testing.T, raw []byte, envKey string) (metadata string, rev int64) {
	t.Helper()
	var envelope map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var inner struct {
		Metadata jsontext.Value `json:"metadata"`
		Revision int64          `json:"revision"`
	}
	require.NoError(t, json.Unmarshal(envelope[envKey], &inner))
	return string(inner.Metadata), inner.Revision
}

// TestPatchMetadata_HappyPath_200 covers the happy-path PATCH for both the
// issue and project metadata endpoints. Each subject supplies its own URL,
// starting revision, a registered key/value to patch, and the substring to
// assert in the persisted metadata blob.
func TestPatchMetadata_HappyPath_200(t *testing.T) {
	cases := []struct {
		subject metadataSubject
		patch   string // value inside `"patch": {...}`
		expect  string // substring required in the decoded metadata blob
	}{
		{metadataSubjects()[0], `{"scheduled_on":"2026-05-20"}`, `"scheduled_on":"2026-05-20"`},
		{metadataSubjects()[1], `{"area":"Personal"}`, `"area":"Personal"`},
	}
	for _, c := range cases {
		t.Run(c.subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, rev := c.subject.setup(t, env)
			ifMatch := fmt.Sprintf(`"rev-%d"`, rev)
			body := fmt.Sprintf(`{"actor":"tester","patch":%s}`, c.patch)
			resp := daemontest.DoPostWithIfMatch(t, env, url, body, ifMatch)
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
			assert.Equal(t, fmt.Sprintf(`"rev-%d"`, rev+1), resp.Header.Get("ETag"))

			metadata, newRev := decodeMetadataEnvelope(t, raw, c.subject.envKey)
			assert.Equal(t, rev+1, newRev)
			assert.Contains(t, metadata, c.expect)
			assert.Contains(t, string(raw), `"changed":true`)
		})
	}
}

// TestPatchMetadata_PresentEmptyIfMatch_400 pins that a present-but-empty
// If-Match header is treated as a malformed conditional write, not as an
// absent header. Huma's typed binding reads headers via Header.Get, which
// collapses absent and present-empty to "", so an empty conditional would
// otherwise be silently downgraded to an unconditional last-write-wins patch.
// It must be rejected with the standard 400 validation error instead.
func TestPatchMetadata_PresentEmptyIfMatch_400(t *testing.T) {
	for _, subject := range metadataSubjects() {
		t.Run(subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, _ := subject.setup(t, env)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url,
				strings.NewReader(`{"actor":"tester","patch":{}}`))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", "") // present but empty
			resp, err := env.HTTP.Do(req)  //nolint:gosec // G704: test server URL.
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			body, _ := io.ReadAll(resp.Body)
			require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "body: %s", body)
		})
	}
}

// TestPatchMetadata_NullTopLevelPatchRejected pins the wire contract for the
// patch field on both subjects: it must be a JSON object, never null. The
// Huma schema validator rejects `"patch":null` upfront with 400 — this test
// locks that behavior so a future tri-state refactor cannot accidentally
// loosen the schema and let null reach the handler (where a nil map would
// silently no-op). Per-key delete is `{"k":null}` inside the object; null at
// the top level is always invalid.
func TestPatchMetadata_NullTopLevelPatchRejected(t *testing.T) {
	for _, subject := range metadataSubjects() {
		t.Run(subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, rev := subject.setup(t, env)
			ifMatch := fmt.Sprintf(`"rev-%d"`, rev)
			resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":null}`, ifMatch)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestPatchMetadata_StaleIfMatch_412 covers stale If-Match for both subjects.
func TestPatchMetadata_StaleIfMatch_412(t *testing.T) {
	cases := []struct {
		subject metadataSubject
		patch   string
	}{
		{metadataSubjects()[0], `{"scheduled_on":"2026-05-20"}`},
		{metadataSubjects()[1], `{"area":"Work"}`},
	}
	for _, c := range cases {
		t.Run(c.subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, _ := c.subject.setup(t, env)
			body := fmt.Sprintf(`{"actor":"tester","patch":%s}`, c.patch)
			resp := daemontest.DoPostWithIfMatch(t, env, url, body, `"rev-99"`)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusPreconditionFailed, resp.StatusCode)
		})
	}
}

// TestPatchMetadata_InvalidValueOnKnownKey_400 covers the validator path for
// both subjects: a registered key with a wrong JSON type must produce a 400
// envelope, not a 500.
func TestPatchMetadata_InvalidValueOnKnownKey_400(t *testing.T) {
	cases := []struct {
		subject metadataSubject
		patch   string // registered key with a value of the wrong JSON type
	}{
		{metadataSubjects()[0], `{"timezone":"EST"}`},
		{metadataSubjects()[0], `{"timezone":"Japan"}`},
		{metadataSubjects()[0], `{"timezone":"Local"}`},
		{metadataSubjects()[0], `{"scheduled_on":"2026-08-20T09:30[EST]"}`},
		{metadataSubjects()[0], `{"scheduled_on":123}`}, // scheduled_on expects a date string
		{metadataSubjects()[1], `{"area":123}`},         // area is TypeString
	}
	for _, c := range cases {
		t.Run(c.subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, rev := c.subject.setup(t, env)
			ifMatch := fmt.Sprintf(`"rev-%d"`, rev)
			body := fmt.Sprintf(`{"actor":"tester","patch":%s}`, c.patch)
			resp := daemontest.DoPostWithIfMatch(t, env, url, body, ifMatch)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestPatchIssueMetadata_UnknownKey_Accepted: the daemon doesn't enforce a
// closed metadata schema. Unknown keys are written through as opaque values
// so consumers can carry their own UI hints without daemon releases.
func TestPatchIssueMetadata_UnknownKey_Accepted(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, iss := daemontest.SeedProjectAndIssue(t, env)

	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, iss.ShortID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, iss.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"definitely_not_a_key":"yellow"}}`, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	assert.Equal(t, fmt.Sprintf(`"rev-%d"`, iss.Revision+1), resp.Header.Get("ETag"))

	var out struct {
		Issue struct {
			Metadata jsontext.Value `json:"metadata"`
			Revision int64          `json:"revision"`
		} `json:"issue"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.True(t, out.Changed)
	assert.Equal(t, iss.Revision+1, out.Issue.Revision)
	assert.Contains(t, string(out.Issue.Metadata), `"definitely_not_a_key":"yellow"`,
		"unknown key must round-trip into the persisted metadata blob")

	// GET-after view confirms the key is durably stored and surfaced.
	getReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url[:len(url)-len("/metadata")], nil)
	require.NoError(t, err)
	getReq.Header.Set("Authorization", "Bearer tok")
	getResp, err := env.HTTP.Do(getReq) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	getBody, _ := io.ReadAll(getResp.Body)
	require.Equalf(t, http.StatusOK, getResp.StatusCode, "GET body: %s", getBody)

	var view struct {
		Issue struct {
			Metadata jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(getBody, &view))
	assert.Contains(t, string(view.Issue.Metadata), `"definitely_not_a_key":"yellow"`,
		"GET-after must surface the opaque key alongside the reserved ones")
}

func TestPatchIssueMetadata_GuardFailureReturnsConflictWithoutMutation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"deck.rank": jsontext.Value(`"current"`),
		},
	})
	require.NoError(t, err)

	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, iss.ShortID)
	resp := daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"tester","patch":{"deck.rank":"replacement"},"guard":{"key":"deck.rank","if_value":"\"stale\""}}`, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusConflict, resp.StatusCode, "body: %s", raw)
	assert.Contains(t, string(raw), `"code":"metadata_guard_failed"`)

	stored, err := env.DB.IssueByID(t.Context(), iss.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"deck.rank":"current"}`, string(stored.Metadata))
}

func TestPatchIssueMetadata_GuardRejectsInvalidGuards(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, iss.ShortID)

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "if_value with if_absent true",
			body: `{"actor":"tester","patch":{"deck.rank":"next"},"guard":{"key":"deck.rank","if_value":"\"current\"","if_absent":true}}`,
		},
		{
			name: "if_value with if_absent false",
			body: `{"actor":"tester","patch":{"deck.rank":"next"},"guard":{"key":"deck.rank","if_value":"\"current\"","if_absent":false}}`,
		},
		{
			name: "whitespace-padded null if_value",
			body: `{"actor":"tester","patch":{"deck.rank":"next"},"guard":{"key":"deck.rank","if_value":" null "}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := daemontest.DoPostWithIfMatch(t, env, url, tc.body, "")
			raw := daemontest.ReadClose(t, resp)
			require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "body: %s", raw)
			assert.Contains(t, string(raw), `"code":"invalid_metadata_guard"`)
		})
	}
}

// TestPatchMetadata_NoIfMatch_UnconditionalWrite pins the concurrency contract
// for both subjects: If-Match is OPTIONAL on the metadata patch endpoints.
// Without it the patch is unconditional last-write-wins — the intended default
// for convention keys (e.g. work.attention) whose writers must never see a
// spurious 412 from a concurrent same-key update. The write must succeed even
// when the entity's revision has advanced past its creation value; a caller
// that genuinely needs read-modify-write opts in by sending If-Match.
func TestPatchMetadata_NoIfMatch_UnconditionalWrite(t *testing.T) {
	for _, subject := range metadataSubjects() {
		t.Run(subject.name, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			url, rev := subject.setup(t, env)

			// Advance the revision with a conditional patch so the follow-up
			// unconditional write cannot accidentally match the initial rev.
			resp := daemontest.DoPostWithIfMatch(t, env, url,
				`{"actor":"tester","patch":{"advance_marker":"one"}}`,
				fmt.Sprintf(`"rev-%d"`, rev))
			raw := daemontest.ReadClose(t, resp)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "setup patch body: %s", raw)

			resp = daemontest.DoPostWithIfMatch(t, env, url,
				`{"actor":"tester","patch":{"work.attention":"needs-human"}}`, "")
			raw = daemontest.ReadClose(t, resp)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
			assert.Equal(t, fmt.Sprintf(`"rev-%d"`, rev+2), resp.Header.Get("ETag"))

			metadata, newRev := decodeMetadataEnvelope(t, raw, subject.envKey)
			assert.Equal(t, rev+2, newRev)
			assert.Contains(t, metadata, `"work.attention":"needs-human"`)
			assert.Contains(t, string(raw), `"changed":true`)
		})
	}
}

// TestPatchProjectMetadata_UnknownKey_Accepted mirrors the issue test: the
// project metadata blob also accepts unknown keys opaquely. The ShowProject
// wire shape does not project the metadata blob, so durable persistence is
// verified by re-reading the project row directly.
func TestPatchProjectMetadata_UnknownKey_Accepted(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, err := env.DB.CreateProject(t.Context(), "proj3")
	require.NoError(t, err)

	url := fmt.Sprintf("%s/api/v1/projects/%d/metadata", env.URL, p.ID)
	ifMatch := fmt.Sprintf(`"rev-%d"`, p.Revision)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"definitely_not_a_key":"yellow"}}`, ifMatch)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	assert.Equal(t, fmt.Sprintf(`"rev-%d"`, p.Revision+1), resp.Header.Get("ETag"))

	var out struct {
		Project struct {
			Metadata jsontext.Value `json:"metadata"`
			Revision int64          `json:"revision"`
		} `json:"project"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.True(t, out.Changed)
	assert.Equal(t, p.Revision+1, out.Project.Revision)
	assert.Contains(t, string(out.Project.Metadata), `"definitely_not_a_key":"yellow"`,
		"unknown key must round-trip into the persisted metadata blob")

	// DB-side check: confirm the key is durably stored (the ShowProject wire
	// shape doesn't expose the metadata blob, so we re-read the row).
	stored, err := env.DB.ProjectByID(t.Context(), p.ID)
	require.NoError(t, err)
	assert.Contains(t, string(stored.Metadata), `"definitely_not_a_key":"yellow"`,
		"opaque key must survive a fresh DB read")
}

// TestPatchIssueMetadata_Broadcasts pins that a metadata patch that actually
// changes something wakes SSE followers: the handler must broadcast the
// issue.metadata_updated event through cfg.Broadcaster (the same path
// kata events --tail subscribes to). A no-op patch must NOT broadcast.
func TestPatchIssueMetadata_Broadcasts(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: p.ID})
	defer sub.Unsub()

	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, iss.ShortID)
	resp := daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"tester","patch":{"scheduled_on":"2026-05-20"}}`,
		fmt.Sprintf(`"rev-%d"`, iss.Revision))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", daemontest.ReadClose(t, resp))

	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "issue metadata patch broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "issue.metadata_updated", msg.Event.Type)
	assert.Equal(t, p.ID, msg.ProjectID)

	// A no-op patch (deleting an absent key) must not broadcast.
	resp = daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"tester","patch":{"nonexistent_key":null}}`, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "no-op body: %s", raw)
	assert.Contains(t, string(raw), `"changed":false`, "no-op patch must report changed=false")
	daemontest.AssertNoReceive(t, sub.Ch, 200*time.Millisecond, "no-op issue metadata patch must not broadcast") //nolint:kennlint // deadlinetest: bounded absence checks that no-op issue metadata patch must not broadcast
}

// TestPatchProjectMetadata_Broadcasts is the project-subject mirror: a changing
// project metadata patch must broadcast project.metadata_updated, and a no-op
// patch must stay silent.
func TestPatchProjectMetadata_Broadcasts(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "bcast")
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: p.ID})
	defer sub.Unsub()

	url := fmt.Sprintf("%s/api/v1/projects/%d/metadata", env.URL, p.ID)
	resp := daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"tester","patch":{"area":"Work"}}`,
		fmt.Sprintf(`"rev-%d"`, p.Revision))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", daemontest.ReadClose(t, resp))

	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "project metadata patch broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.metadata_updated", msg.Event.Type)
	assert.Equal(t, p.ID, msg.ProjectID)

	resp = daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"tester","patch":{"nonexistent_key":null}}`, "")
	raw := daemontest.ReadClose(t, resp)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "no-op body: %s", raw)
	assert.Contains(t, string(raw), `"changed":false`, "no-op patch must report changed=false")
	daemontest.AssertNoReceive(t, sub.Ch, 200*time.Millisecond, "no-op project metadata patch must not broadcast") //nolint:kennlint // deadlinetest: bounded absence checks that no-op project metadata patch must not broadcast
}

func TestPatchProjectMetadata_DesignatesInboxAtomically(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	previous := daemontest.SeedProject(t, env, "previous-inbox")
	target := daemontest.SeedProject(t, env, "example-project")
	_, err := env.DB.PatchProjectMetadata(t.Context(), db.PatchProjectMetadataIn{
		ProjectID: previous.ID,
		Actor:     "user-a",
		Patch:     map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
	})
	require.NoError(t, err)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{})
	defer sub.Unsub()

	url := fmt.Sprintf("%s/api/v1/projects/%d/metadata", env.URL, target.ID)
	resp := daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"user-a","patch":{"role":"inbox"}}`,
		fmt.Sprintf(`"rev-%d"`, target.Revision))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", daemontest.ReadClose(t, resp))

	projectIDs := map[int64]bool{}
	for range 2 {
		msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "Inbox designation broadcast")
		require.NotNil(t, msg.Event)
		projectIDs[msg.ProjectID] = true
	}
	assert.Equal(t, map[int64]bool{previous.ID: true, target.ID: true}, projectIDs)
	previous, err = env.DB.ProjectByID(t.Context(), previous.ID)
	require.NoError(t, err)
	target, err = env.DB.ProjectByID(t.Context(), target.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(previous.Metadata))
	assert.JSONEq(t, `{"role":"inbox"}`, string(target.Metadata))
}

func TestPatchProjectMetadata_RejectsCombinedInboxDesignation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	previous := daemontest.SeedProject(t, env, "previous-inbox")
	target := daemontest.SeedProject(t, env, "example-project")
	_, err := env.DB.PatchProjectMetadata(t.Context(), db.PatchProjectMetadataIn{
		ProjectID: previous.ID,
		Actor:     "user-a",
		Patch:     map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
	})
	require.NoError(t, err)

	url := fmt.Sprintf("%s/api/v1/projects/%d/metadata", env.URL, target.ID)
	resp := daemontest.DoPostWithIfMatch(t, env, url,
		`{"actor":"user-a","patch":{"role":"inbox","area":"Work"}}`,
		fmt.Sprintf(`"rev-%d"`, target.Revision))
	require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "body: %s", daemontest.ReadClose(t, resp))

	previous, err = env.DB.ProjectByID(t.Context(), previous.ID)
	require.NoError(t, err)
	target, err = env.DB.ProjectByID(t.Context(), target.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"role":"inbox"}`, string(previous.Metadata))
	assert.JSONEq(t, `{}`, string(target.Metadata))
}

func TestIssueTimezoneWriteValidation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "src")
	for _, tc := range []struct {
		key, value string
		want       int
	}{
		{"timezone", "EST", http.StatusBadRequest}, {"timezone", "Japan", http.StatusBadRequest}, {"timezone", "Local", http.StatusBadRequest},
		{"scheduled_on", "2026-08-20T09:30[EST]", http.StatusBadRequest}, {"deadline_on", "2026-08-20[Japan]", http.StatusBadRequest},
		{"timezone", "UTC", http.StatusOK}, {"timezone", "America/New_York", http.StatusOK},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			body := fmt.Sprintf(`{"actor":"tester","title":%q,"metadata":{%q:%q}}`, tc.value, tc.key, tc.value)
			resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/issues", env.URL, p.ID), body)
			raw := daemontest.ReadClose(t, resp)
			require.Equal(t, tc.want, resp.StatusCode, string(raw))
			if tc.want == http.StatusBadRequest {
				assert.Contains(t, string(raw), tc.key)
			}
		})
	}
}

func TestPatchIssueMetadataLegacyTimezone(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, issue := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "tester", Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`"EST"`), "scheduled_on": jsontext.Value(`"2026-08-20[EST]"`)}})
	require.NoError(t, err)
	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, issue.ShortID)
	for _, patch := range []string{`{"timezone":"EST","scheduled_on":"2026-08-20[EST]"}`, `{"timezone":"\u0045ST","scheduled_on":"2026-08-20[EST]"}`} {
		resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":`+patch+`}`, "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	}
	for _, patch := range []string{`{"timezone":"Japan"}`, `{"scheduled_on":"2026-08-27[EST]"}`} {
		resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":`+patch+`}`, "")
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	}
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"custom":"value"}}`, fmt.Sprintf(`"rev-%d"`, current.Revision))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	current, err = env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Contains(t, string(current.Metadata), `"timezone":"EST"`)
	resp = daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"timezone":null}}`, fmt.Sprintf(`"rev-%d"`, current.Revision))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	current, err = env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.NotContains(t, string(current.Metadata), `"timezone"`)
}

// updateBeforeMetadataPatch simulates another writer after the handler reads the issue.
type updateBeforeMetadataPatch struct{ db.Storage }

func (s updateBeforeMetadataPatch) PatchIssueMetadata(ctx context.Context, in db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	_, err := s.Storage.PatchIssueMetadata(db.WithMetadataPatchHook(ctx, nil), db.PatchIssueMetadataIn{
		IssueID: in.IssueID, Actor: "tester", Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`"UTC"`)},
	})
	if err != nil {
		return db.PatchIssueMetadataOut{}, err
	}
	return s.Storage.PatchIssueMetadata(ctx, in)
}

func TestPatchMetadataLiveLegacyValue(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.DB = updateBeforeMetadataPatch{cfg.DB} })
	p, issue := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "tester", Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`"EST"`)}})
	require.NoError(t, err)
	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, issue.ShortID)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"timezone":"EST"}}`, "")
	body := daemontest.ReadClose(t, resp)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "invalid_metadata_value")
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"timezone":"UTC"}`, string(current.Metadata))
}

func TestPatchMetadataOpaqueLargeNumber(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p, issue := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "tester", Patch: map[string]jsontext.Value{"big": jsontext.Value(`1e400`)}})
	require.NoError(t, err)
	url := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, p.ID, issue.ShortID)
	resp := daemontest.DoPostWithIfMatch(t, env, url, `{"actor":"tester","patch":{"big":1}}`, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"big":1}`, string(current.Metadata))
}
