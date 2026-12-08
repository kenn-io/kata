package daemon_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCloseConfirmationRequired(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "example-workspace")
	id := createIssueViaHTTP(t, env, pid, "Claim")
	claim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Completion claim"})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: id, Actor: "worker", Patch: map[string]jsontext.Value{"verify.required": jsontext.Value("true")}})
	require.NoError(t, err)
	body := map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the feature and checked the focused package.", "evidence": []map[string]any{{"type": "commit", "sha": "abc1234"}}}
	closeIssue := func() (int, []byte) {
		resp, raw := envDoRaw(t, env, http.MethodPost, issuePath(pid, id, "actions/close"), body, nil)
		return resp.StatusCode, raw
	}
	code, raw := closeIssue()
	require.Equal(t, 409, code, string(raw))
	require.Contains(t, string(raw), "confirmation_required")
	body["source"] = "tui"
	code, raw = closeIssue()
	require.Equal(t, 409, code, string(raw))
	delete(body, "source")
	body["evidence"] = []map[string]any{{"type": "confirmed", "comment": claim.UID}}
	code, raw = closeIssue()
	require.Equal(t, 400, code, string(raw))
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Self confirmation", ReplyToUID: claim.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	code, raw = closeIssue()
	require.Equal(t, 400, code, string(raw))
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Teammate: "reviewer", Body: "Independent confirmation", ReplyToUID: claim.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	body["evidence"] = []map[string]any{{"type": "commit", "sha": "abc1234"}}
	code, raw = closeIssue()
	require.Equal(t, 409, code, string(raw), "an uncited confirmation must not satisfy verify.required")
	body["evidence"] = []map[string]any{{"type": "confirmed", "comment": claim.UID}}
	code, raw = closeIssue()
	require.Equal(t, 200, code, string(raw))
	var result struct {
		Event struct {
			Payload string `json:"payload"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	var payload struct {
		Evidence []struct {
			Type    string `json:"type"`
			Comment string `json:"comment"`
		} `json:"evidence"`
	}
	require.NoError(t, json.Unmarshal([]byte(result.Event.Payload), &payload))
	require.Len(t, payload.Evidence, 1)
	require.Equal(t, "confirmed", payload.Evidence[0].Type)
	require.NotEmpty(t, payload.Evidence[0].Comment)
	resp, raw := envDoRaw(t, env, http.MethodGet, "/api/v1/audit/closes?project_id="+strconv.FormatInt(pid, 10), nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var audit struct {
		Rows []struct {
			VerdictEvidence []struct {
				Type    string `json:"type"`
				Comment string `json:"comment"`
			} `json:"verdict_evidence"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(raw, &audit))
	require.Len(t, audit.Rows, 1)
	require.Len(t, audit.Rows[0].VerdictEvidence, 1)
	require.Equal(t, "confirmed", audit.Rows[0].VerdictEvidence[0].Type)
	require.Equal(t, payload.Evidence[0].Comment, audit.Rows[0].VerdictEvidence[0].Comment)
}

func TestCloseConfirmedCitationMustBeClean(t *testing.T) {
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.CloseVerification = "block" })
	pid := initLocalWorkspace(t, env, "example-workspace")
	id := createIssueViaHTTP(t, env, pid, "Claim")
	claim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Completion claim"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "reviewer", Body: "Confirmation", ReplyToUID: claim.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	r, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "reviewer", Body: "Dispute", ReplyToUID: claim.UID, ReplyKind: "refute"})
	require.NoError(t, err)
	resp, raw := envDoRaw(t, env, http.MethodPost, issuePath(pid, id, "actions/close"), map[string]any{"actor": "worker", "reason": "done", "message": strings.Repeat("Evidence of completed work. ", 3), "evidence": []map[string]any{{"type": "confirmed", "comment": claim.UID}}, "overrule": []string{r.UID}}, nil)
	require.Equal(t, 400, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "open refutation")
}

func TestIssueScopedCloseCannotCiteRedactedVerdictReply(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedHTTPTestIssue(t, env, project.ID, "Root", nil)
	hiddenIssue := createScopedHTTPTestIssue(t, env, project.ID, "Outside subtree", nil)
	hiddenClaim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: hiddenIssue.ID, Author: "worker-a", Body: "Hidden claim",
	})
	require.NoError(t, err)
	verdictReply, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: root.ID, Author: "reviewer-a", Body: "Confirmation on a hidden claim",
		ReplyToUID: hiddenClaim.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: root.ID, Author: "reviewer-b", Body: "Confirmation of the visible reply",
		ReplyToUID: verdictReply.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: root.ID, Actor: "coordinator",
		Patch: map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
	})
	require.NoError(t, err)
	expiresAt := time.Now().UTC().Add(time.Hour)
	scope := &db.APITokenScope{
		Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
	}
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: scope, ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	showResp, showRaw := envDoRaw(t, env, http.MethodGet, issuePathRef(project.ID, root.ShortID, ""), nil, headers)
	require.Equalf(t, http.StatusOK, showResp.StatusCode, "show body: %s", showRaw)
	body := map[string]any{
		"actor": "worker-a", "reason": "done",
		"message":  "Completed the requested work and checked its focused tests.",
		"evidence": []map[string]any{{"type": "confirmed", "comment": verdictReply.UID}},
	}
	resp, raw := envDoRaw(t, env, http.MethodPost, issuePathRef(project.ID, root.ShortID, "actions/close"), body,
		headers)
	require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "body: %s", raw)
	require.Contains(t, string(raw), "verdict reply")
}

func TestCloseRefutedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, reason, kind string
		self, contested    bool
		want               int
	}{
		{"wontfix", "wontfix", "refuted", false, false, 200},
		{"duplicate", "duplicate", "refuted", false, false, 200},
		{"superseded", "superseded", "refuted", false, false, 200},
		{"self", "wontfix", "refuted", true, false, 400},
		{"contested", "wontfix", "refuted", false, true, 400},
		{"tui done", "done", "refuted", false, false, 400},
		{"audit", "audit-no-change", "refuted", false, false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			pid := initLocalWorkspace(t, env, "example-workspace")
			id := createIssueViaHTTP(t, env, pid, "Claim")
			claim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Claim"})
			require.NoError(t, err)
			author := "reviewer"
			if tc.self {
				author = "worker"
			}
			_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: author, Body: "Refutation", ReplyToUID: claim.UID, ReplyKind: "refute"})
			require.NoError(t, err)
			if tc.contested {
				_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "reviewer", Body: "Confirmation", ReplyToUID: claim.UID, ReplyKind: "confirm"})
				require.NoError(t, err)
			}

			evidence := []map[string]any{{"type": tc.kind, "comment": claim.UID}}
			if tc.reason == "audit-no-change" {
				evidence = append(evidence, map[string]any{"type": "no-change-audit", "rationale": "Reviewed the implementation and found no required change."})
			}
			if tc.reason == "duplicate" || tc.reason == "superseded" {
				target := createIssueViaHTTP(t, env, pid, "Target")
				i, err := env.DB.IssueByID(t.Context(), target)
				require.NoError(t, err)
				tag := "duplicate-of"
				if tc.reason == "superseded" {
					tag = "superseded-by"
				}
				evidence = append(evidence, map[string]any{"type": tag, "issue_ref": i.ShortID})
			}
			resp, raw := envDoRaw(t, env, http.MethodPost, issuePath(pid, id, "actions/close"), map[string]any{"actor": "worker", "reason": tc.reason, "source": map[bool]string{true: "tui"}[tc.name == "tui done"], "message": strings.Repeat("Reviewed this claim and reproduced the observed behavior. ", 2), "evidence": evidence}, nil)
			require.Equal(t, tc.want, resp.StatusCode, string(raw))
			if tc.self {
				require.Contains(t, string(raw), "has no open refutation from another teammate or author")
			}
			if tc.contested {
				require.Contains(t, string(raw), "is contested")
			}
			if tc.reason == "done" {
				require.Contains(t, string(raw), "--overrule")
			}
			if tc.reason == "audit-no-change" {
				require.Contains(t, string(raw), `evidence type \"refuted\" not allowed`)
			}
		})
	}
}
