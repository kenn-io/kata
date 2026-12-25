package daemontest

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testenv"
)

// defaultActor is the actor string used by the un-parameterized helpers
// (PostLink, PostLabel, CreateIssueViaHTTP). Tests that need cross-actor
// scenarios should use the *As variants.
const defaultActor = "tester"

// EnvDoJSON sends a JSON-bodied request against env's daemon. When body is
// non-nil it is JSON-encoded and Content-Type is set automatically. When out
// is non-nil and the response is 2xx the body is decoded into out; otherwise
// the body is drained. The response is returned for status assertions.
func EnvDoJSON(t *testing.T, env *testenv.Env, method, path string, body, out any) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		js, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(js)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, env.URL+path, bodyReader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := env.HTTP.Do(req) //nolint:gosec // test request to loopback URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		require.NoError(t, json.UnmarshalRead(resp.Body, out))
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return resp
}

// EnvGetRaw is the GET shorthand for envDoRaw — no body, no extra headers.
func EnvGetRaw(t *testing.T, env *testenv.Env, path string) (*http.Response, []byte) {
	t.Helper()
	return EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
}

// EnvPostJSON POSTs body and decodes the response into out, asserting 200.
// For non-2xx assertions, use EnvDoJSON directly.
func EnvPostJSON(t *testing.T, env *testenv.Env, path string, body, out any) {
	t.Helper()
	resp := EnvDoJSON(t, env, http.MethodPost, path, body, out)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "POST %s expected 200, got %d", path, resp.StatusCode)
}

// EnvGetJSON GETs path and decodes the response into out, asserting 200.
func EnvGetJSON(t *testing.T, env *testenv.Env, path string, out any) {
	t.Helper()
	resp := EnvDoJSON(t, env, http.MethodGet, path, nil, out)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "GET %s expected 200, got %d", path, resp.StatusCode)
}

// Rfc3339Offset returns now+d formatted as RFC3339 in UTC; convenient for
// digest tests building ?since= / ?until= query params.
func Rfc3339Offset(d time.Duration) string {
	return time.Now().Add(d).UTC().Format(time.RFC3339)
}

// IssuePath returns the URL for a specific issue under a project. The int64
// parameter is the issue's row id (as returned by CreateIssueAs); the helper
// resolves it to the issue's short_id via the env-scoped registry below.
// Negative-path callers can still pass an int that points at no row — the
// fallback formats it as a string ref.
func IssuePath(projectID, issueID int64, suffix string) string {
	ref := strconv.FormatInt(issueID, 10)
	if currentEnvForIssuePath != nil {
		issue, err := currentEnvForIssuePath.DB.IssueByID(context.Background(), issueID)
		if err == nil && issue.ShortID != "" {
			ref = issue.ShortID
		}
	}
	return IssuePathRef(projectID, ref, suffix)
}

// currentEnvForIssuePath mirrors currentHandleForIssueURL for env-based
// tests. Set by InitLocalWorkspace; never read in parallel because
// tests in this package do not call t.Parallel().
var currentEnvForIssuePath *testenv.Env

// InitLocalWorkspace seeds the project state that most daemon handler tests
// need without paying for git process startup or exercising project init.
func InitLocalWorkspace(t *testing.T, env *testenv.Env, projectName string) int64 {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, projectName))
	project, err := env.DB.CreateProject(t.Context(), projectName)
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	currentEnvForIssuePath = env
	t.Cleanup(func() {
		if currentEnvForIssuePath == env {
			currentEnvForIssuePath = nil
		}
	})
	return project.ID
}

// SetupOneIssue creates a workspace + one issue, returns (project_id, issue_number).
func SetupOneIssue(t *testing.T, env *testenv.Env) (int64, int64) {
	t.Helper()
	pid := InitLocalWorkspace(t, env, "kata")
	n := CreateIssueViaHTTP(t, env, pid, "x")
	return pid, n
}

// SetupTwoIssues creates a workspace + two issues, returns (project_id, a_number, b_number).
func SetupTwoIssues(t *testing.T, env *testenv.Env) (int64, int64, int64) {
	t.Helper()
	pid := InitLocalWorkspace(t, env, "kata")
	a := CreateIssueViaHTTP(t, env, pid, "a")
	b := CreateIssueViaHTTP(t, env, pid, "b")
	return pid, a, b
}

// CreateIssueViaHTTP creates an issue with the default actor and returns its row id.
func CreateIssueViaHTTP(t *testing.T, env *testenv.Env, projectID int64, title string) int64 {
	t.Helper()
	return CreateIssueAs(t, env, projectID, defaultActor, title)
}

// CreateIssueAs creates an issue attributed to actor and returns its row id.
// Callers that need the issue's short_id should look it up via env.DB.
func CreateIssueAs(t *testing.T, env *testenv.Env, projectID int64, actor, title string) int64 {
	t.Helper()
	var out struct {
		Issue struct {
			ID int64 `json:"id"`
		} `json:"issue"`
	}
	EnvPostJSON(t, env, ProjectPath(projectID)+"/issues",
		map[string]string{"actor": actor, "title": title}, &out)
	return out.Issue.ID
}

// RefForIssue returns an issue's short_id given its row id. Used in tests that
// build raw POST/DELETE payloads where the daemon expects to_ref / from_ref to
// carry a short_id (or qualified short_id / ULID).
func RefForIssue(t *testing.T, env *testenv.Env, issueID int64) string {
	t.Helper()
	iss, err := env.DB.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	require.NotEmpty(t, iss.ShortID, "issue %d has no short_id", issueID)
	return iss.ShortID
}

// PostCommentAs posts a comment attributed to actor.
func PostCommentAs(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor, body string) {
	t.Helper()
	EnvPostJSON(t, env, IssuePath(projectID, issueNumber, "comments"),
		map[string]string{"actor": actor, "body": body}, nil)
}

// CloseIssueAs closes an issue attributed to actor. Provides a substantive
// message and per-reason evidence sized to satisfy the daemon's close
// validation (spec §3.4 + §3.5) so digest/event helper tests don't have to
// hand-roll close payloads.
//
// duplicate and superseded are intentionally not supported: their evidence
// items require a target issue number that the helper cannot manufacture
// safely. Callers that need those reasons should call EnvPostJSON directly
// with an explicit evidence array referencing a real target.
func CloseIssueAs(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor, reason string) {
	t.Helper()
	body := map[string]any{"actor": actor, "reason": reason}
	switch reason {
	case "done", "audit-no-change":
		body["message"] = "Closed after verifying the fix end to end across the affected code paths."
	case "wontfix":
		body["message"] = "Decided not to fix this; out of scope for this milestone and not aligned with roadmap."
	case "duplicate", "superseded":
		t.Fatalf("closeIssueAs: reason %q requires an explicit target issue; call envPostJSON directly", reason)
		return
	default:
		body["message"] = "Closed after verifying the fix end to end across the affected code paths."
	}
	switch reason {
	case "done":
		body["evidence"] = []map[string]any{{"type": "commit", "sha": "abc1234"}}
	case "audit-no-change":
		body["evidence"] = []map[string]any{
			{"type": "no-change-audit", "rationale": "metadata-only review"},
		}
	}
	EnvPostJSON(t, env, IssuePath(projectID, issueNumber, "actions/close"), body, nil)
}

// LabelResp is the decoded shape of an AddLabelResponse body.
type LabelResp struct {
	Issue struct {
		ShortID string `json:"short_id"`
	} `json:"issue"`
	Label struct {
		Label string `json:"label"`
	} `json:"label"`
	Event *struct {
		Type string `json:"type"`
	} `json:"event"`
	Changed bool `json:"changed"`
}

// PostLabel calls POST /labels with the default actor and returns the decoded response.
func PostLabel(t *testing.T, env *testenv.Env, projectID, issueNumber int64, label string) LabelResp {
	t.Helper()
	return PostLabelAs(t, env, projectID, issueNumber, defaultActor, label)
}

// PostLabelAs calls POST /labels attributed to actor and returns the decoded response.
func PostLabelAs(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor, label string) LabelResp {
	t.Helper()
	var out LabelResp
	EnvPostJSON(t, env, IssuePath(projectID, issueNumber, "labels"),
		map[string]string{"actor": actor, "label": label}, &out)
	return out
}

// DeleteLabel calls DELETE /labels/{label} with the default actor and returns
// the response paired with the decoded LabelResp. The decoded body is only
// populated for 2xx responses; callers asserting on error envelopes should
// inspect resp.StatusCode and ignore the LabelResp.
func DeleteLabel(t *testing.T, env *testenv.Env, projectID, issueNumber int64, label string) (*http.Response, LabelResp) {
	t.Helper()
	return DeleteLabelAs(t, env, projectID, issueNumber, defaultActor, label)
}

// DeleteLabelAs calls DELETE /labels/{label} attributed to actor.
func DeleteLabelAs(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor, label string) (*http.Response, LabelResp) {
	t.Helper()
	path := IssuePath(projectID, issueNumber, "labels/"+url.PathEscape(label)) +
		"?actor=" + url.QueryEscape(actor)
	var out LabelResp
	resp := EnvDoJSON(t, env, http.MethodDelete, path, nil, &out)
	return resp, out
}

// LinkResp is the decoded shape of a CreateLinkResponse body. The Event UID
// fields are populated only by handlers that emit them (e.g. issue.linked);
// other paths leave them nil.
type LinkResp struct {
	Issue struct {
		ShortID string `json:"short_id"`
	} `json:"issue"`
	Link struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
		From struct {
			UID     string `json:"uid"`
			ShortID string `json:"short_id"`
		} `json:"from"`
		To struct {
			UID     string `json:"uid"`
			ShortID string `json:"short_id"`
		} `json:"to"`
	} `json:"link"`
	Event *struct {
		Type            string  `json:"type"`
		ProjectUID      string  `json:"project_uid"`
		IssueUID        *string `json:"issue_uid"`
		RelatedIssueUID *string `json:"related_issue_uid"`
	} `json:"event"`
	Changed bool `json:"changed"`
}

// PostLink calls POST /links with the default actor and returns the decoded response.
func PostLink(t *testing.T, env *testenv.Env, projectID, fromNumber int64, linkType string, toNumber int64) LinkResp {
	t.Helper()
	return PostLinkAs(t, env, projectID, fromNumber, defaultActor, linkType, toNumber)
}

// PostLinkAs calls POST /links attributed to actor and returns the decoded response.
func PostLinkAs(t *testing.T, env *testenv.Env, projectID, fromNumber int64, actor, linkType string, toNumber int64) LinkResp {
	t.Helper()
	var out LinkResp
	toRef := strconv.FormatInt(toNumber, 10)
	if currentEnvForIssuePath != nil {
		if toIssue, err := currentEnvForIssuePath.DB.IssueByID(t.Context(), toNumber); err == nil && toIssue.ShortID != "" {
			toRef = toIssue.ShortID
		}
	}
	EnvPostJSON(t, env, IssuePath(projectID, fromNumber, "links"),
		map[string]any{"actor": actor, "type": linkType, "to_ref": toRef}, &out)
	return out
}

// PostLinkRaw calls POST /links with an arbitrary payload (e.g. replace=true,
// blank actor) and returns the response paired with the decoded body. The
// decoded body is only populated for 2xx responses; callers asserting on error
// envelopes should inspect resp.StatusCode and ignore the LinkResp.
func PostLinkRaw(t *testing.T, env *testenv.Env, projectID, fromNumber int64, payload map[string]any) (*http.Response, LinkResp) {
	t.Helper()
	var out LinkResp
	resp := EnvDoJSON(t, env, http.MethodPost, IssuePath(projectID, fromNumber, "links"), payload, &out)
	return resp, out
}

// DeleteLink calls DELETE /links/{id} with the default actor and returns the
// response paired with the decoded LinkResp.
func DeleteLink(t *testing.T, env *testenv.Env, projectID, issueNumber, linkID int64) (*http.Response, LinkResp) {
	t.Helper()
	return DeleteLinkAs(t, env, projectID, issueNumber, defaultActor, linkID)
}

// DeleteLinkAs calls DELETE /links/{id} attributed to actor.
func DeleteLinkAs(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor string, linkID int64) (*http.Response, LinkResp) {
	t.Helper()
	path := IssuePath(projectID, issueNumber, "links/"+strconv.FormatInt(linkID, 10)) +
		"?actor=" + url.QueryEscape(actor)
	var out LinkResp
	resp := EnvDoJSON(t, env, http.MethodDelete, path, nil, &out)
	return resp, out
}

// OwnerResp is the decoded shape of an Assign/Unassign response body.
type OwnerResp struct {
	Issue struct {
		Owner *string `json:"owner"`
	} `json:"issue"`
	Event *struct {
		Type string `json:"type"`
	} `json:"event"`
	Changed bool `json:"changed"`
}

// PostAssign POSTs to /actions/assign and returns the response paired with the
// decoded body. The body is only populated for 2xx responses; callers asserting
// on error envelopes should inspect resp.StatusCode and ignore OwnerResp.
func PostAssign(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor, owner string) (*http.Response, OwnerResp) {
	t.Helper()
	var out OwnerResp
	resp := EnvDoJSON(t, env, http.MethodPost, IssuePath(projectID, issueNumber, "actions/assign"),
		map[string]string{"actor": actor, "owner": owner}, &out)
	return resp, out
}

// PostUnassign POSTs to /actions/unassign and returns the response paired with
// the decoded body.
func PostUnassign(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor string) (*http.Response, OwnerResp) {
	t.Helper()
	var out OwnerResp
	resp := EnvDoJSON(t, env, http.MethodPost, IssuePath(projectID, issueNumber, "actions/unassign"),
		map[string]string{"actor": actor}, &out)
	return resp, out
}

// ClaimResp mirrors api.ClaimResponse for test decoding.
type ClaimResp struct {
	Issue         jsontext.Value  `json:"issue"`
	Event         *jsontext.Value `json:"event,omitempty"`
	Changed       bool            `json:"changed"`
	PreviousOwner *string         `json:"previous_owner,omitempty"`
}

// PostClaim POSTs to /actions/claim and returns the response paired with the
// decoded body. The body is only populated for 2xx responses.
func PostClaim(t *testing.T, env *testenv.Env, projectID, issueNumber int64, actor string, force bool) (*http.Response, ClaimResp) {
	t.Helper()
	var out ClaimResp
	body := map[string]any{"actor": actor}
	if force {
		body["force"] = true
	}
	resp := EnvDoJSON(t, env, http.MethodPost, IssuePath(projectID, issueNumber, "actions/claim"),
		body, &out)
	return resp, out
}

// LastEventPayload returns the JSON payload of the most recently inserted event
// of eventType for projectID. Used by tests verifying side-effect events that
// aren't surfaced in the HTTP response (e.g. the trailing unlink emitted by a
// parent --replace).
func LastEventPayload(t *testing.T, env *testenv.Env, projectID int64, eventType string) string {
	t.Helper()
	var payload string
	require.NoError(t, env.DB.QueryRowContext(t.Context(),
		`SELECT payload FROM events
		 WHERE project_id = ? AND type = ?
		 ORDER BY id DESC LIMIT 1`, projectID, eventType).Scan(&payload))
	return payload
}

// DeleteLinkBlocksAs removes a blocks link from fromNumber → toNumber. The
// daemon doesn't expose a /links GET, so the link id is recovered from the
// issue show payload before the DELETE. The DELETE attribution is to actor,
// who gets credit for the unblock event.
func DeleteLinkBlocksAs(t *testing.T, env *testenv.Env, projectID, fromNumber int64, actor string, toNumber int64) {
	t.Helper()
	toShortID := ""
	if currentEnvForIssuePath != nil {
		toIssue, err := currentEnvForIssuePath.DB.IssueByID(t.Context(), toNumber)
		require.NoError(t, err)
		toShortID = toIssue.ShortID
	}
	var view struct {
		Links []struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
			To   struct {
				ShortID string `json:"short_id"`
			} `json:"to"`
		} `json:"links"`
	}
	EnvGetJSON(t, env, IssuePath(projectID, fromNumber, ""), &view)
	var linkID int64
	for _, l := range view.Links {
		if l.Type == "blocks" && l.To.ShortID == toShortID {
			linkID = l.ID
			break
		}
	}
	require.NotZerof(t, linkID, "no blocks link to %s found on issue %d", toShortID, fromNumber)

	delPath := IssuePath(projectID, fromNumber, "links/"+strconv.FormatInt(linkID, 10)) +
		"?actor=" + url.QueryEscape(actor)
	resp := EnvDoJSON(t, env, http.MethodDelete, delPath, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
