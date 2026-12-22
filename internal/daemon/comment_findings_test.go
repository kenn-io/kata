package daemon_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCommentFindingWriteAndKeyReuse(t *testing.T) {
	_, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "comments")
	body := map[string]any{"actor": "reviewer", "body": "The parser drops this value.", "finding_severity": "blocker", "finding_scope": " internal/parser.go:L10-L20 ", "finding_key": "review-r1-1"}
	first := postWithHeader(t, ts, path, nil, body)
	requireOK(t, first)
	var created struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(first.body, &created))
	require.True(t, created.Changed)
	require.Equal(t, db.CommentFinding{FindingSeverity: "blocker", FindingScope: "internal/parser.go:L10-L20", FindingKey: "review-r1-1"}, created.Comment.CommentFinding)

	body["body"] = "The same finding from a later review round."
	again := postWithHeader(t, ts, path, nil, body)
	requireOK(t, again)
	var reused struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(again.body, &reused))
	require.False(t, reused.Changed)
	require.Equal(t, created.Comment.UID, reused.Comment.UID)

	bad := map[string]any{"actor": "reviewer", "body": "Bad", "finding_scope": "a.go"}
	require.Equal(t, 400, postWithHeader(t, ts, path, nil, bad).status, "a scope without a severity reaches the store validator")

	handle := "c:" + strings.ToLower(created.Comment.UID[20:])
	accept := map[string]any{"actor": "owner", "body": "The parser path only runs in the offline importer, which nobody uses.", "reply_to": handle, "kind": "accept_risk"}
	accepted := postWithHeader(t, ts, path, nil, accept)
	requireOK(t, accepted)
	require.Contains(t, string(accepted.body), `"reply_kind":"accept_risk"`)

	var acceptedOut struct{ Comment db.Comment }
	require.NoError(t, json.Unmarshal(accepted.body, &acceptedOut))
	editPath := path + "/" + acceptedOut.Comment.UID
	resp, bs := patchJSON(t, ts, editPath, map[string]any{"actor": "owner", "body": "ok"})
	require.Equal(t, 400, resp.StatusCode, "an edit must keep the accepted-risk rationale: %s", bs)
	resp, bs = patchJSON(t, ts, editPath, map[string]any{"actor": "owner", "body": "The offline importer is the only caller of this parser path, and it is retired."})
	require.Equal(t, 200, resp.StatusCode, string(bs))
}

func TestCommentFindingRejectsEmptyKeys(t *testing.T) {
	_, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "comments")
	for _, key := range []string{"", "   ", " key "} {
		body := map[string]any{"actor": "reviewer", "body": "Finding", "finding_severity": "blocker", "finding_key": key}
		require.Equal(t, 400, postWithHeader(t, ts, path, nil, body).status, "key %q", key)
	}
}

func TestCloseReplayWarnsOpenBlockers(t *testing.T) {
	h, pid := bootstrapProject(t, withOpenBlockers(daemon.OpenBlockersWarn))
	ts := h.ts.(*httptest.Server)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
	require.NoError(t, err)
	blocker, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Blocker", FindingSeverity: "blocker"})
	require.NoError(t, err)
	path := issuePathRef(pid, issue.ShortID, "actions/close")
	headers := map[string]string{"Idempotency-Key": "replay-warning"}
	body := map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}, "retry_protocol": "close-v1"}
	requireOK(t, postWithHeader(t, ts, path, headers, body))
	replay := postWithHeader(t, ts, path, headers, body)
	requireOK(t, replay)
	require.Contains(t, string(replay.body), "c:"+strings.ToLower(blocker.UID[20:]))
	other, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Resolution"})
	require.NoError(t, err)
	_, _, err = h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "reviewer", Body: "Fixed and verified with the parser regression test.", ReplyToUID: blocker.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	replay = postWithHeader(t, ts, path, headers, body)
	requireOK(t, replay)
	require.NotContains(t, string(replay.body), "open_blocker_findings")
}

func TestCloseReplayReportsNewBlockerInBlockMode(t *testing.T) {
	h, pid := bootstrapProject(t, withOpenBlockers(daemon.OpenBlockersBlock))
	ts := h.ts.(*httptest.Server)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
	require.NoError(t, err)
	path := issuePathRef(pid, issue.ShortID, "actions/close")
	headers := map[string]string{"Idempotency-Key": "replay-new-blocker"}
	body := map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}, "retry_protocol": "close-v1"}
	requireOK(t, postWithHeader(t, ts, path, headers, body))
	blocker, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Blocker", FindingSeverity: "blocker"})
	require.NoError(t, err)
	replay := postWithHeader(t, ts, path, headers, body)
	requireOK(t, replay)
	require.Contains(t, string(replay.body), "c:"+strings.ToLower(blocker.UID[20:]))
}

func TestCommentFindingReuseIdempotency(t *testing.T) {
	h, pid := bootstrapProject(t)
	ts := h.ts.(*httptest.Server)
	ctx := t.Context()
	issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "reviewer", Title: "Review"})
	require.NoError(t, err)
	path := issuePathRef(pid, issue.ShortID, "comments")
	body := map[string]any{"actor": "reviewer", "body": "Original finding", "finding_severity": "major", "finding_key": "finding-one"}
	first := postWithHeader(t, ts, path, nil, body)
	requireOK(t, first)
	var original struct{ Comment db.Comment }
	require.NoError(t, json.Unmarshal(first.body, &original))
	body["body"] = "Reposted finding"
	headers := map[string]string{"Idempotency-Key": "retry-key"}
	for range 2 {
		resp := postWithHeader(t, ts, path, headers, body)
		requireOK(t, resp)
		var result struct {
			Comment db.Comment
			Changed bool
		}
		require.NoError(t, json.Unmarshal(resp.body, &result))
		require.Equal(t, original.Comment.UID, result.Comment.UID)
		require.False(t, result.Changed)
	}
	body["body"] = "Changed body"
	resp := postWithHeader(t, ts, path, headers, body)
	if resp.status != 409 {
		t.Errorf("changed body: expected 409, got %d: %s", resp.status, resp.body)
	} else {
		require.Contains(t, string(resp.body), "idempotency_mismatch")
	}
	body["body"] = "Reposted finding"
	body["finding_key"] = "finding-two"
	resp = postWithHeader(t, ts, path, headers, body)
	if resp.status != 409 {
		t.Errorf("changed finding key: expected 409, got %d: %s", resp.status, resp.body)
	} else {
		require.Contains(t, string(resp.body), "idempotency_mismatch")
	}
	comments, err := h.DB().CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	if len(comments) != 1 {
		t.Errorf("expected one comment, got %d", len(comments))
	}
	var commentEvents int
	for event, err := range h.DB().ExportEvents(ctx, db.ExportFilter{ProjectID: &pid}) {
		require.NoError(t, err)
		if event.Type == "issue.commented" {
			commentEvents++
		}
	}
	require.Equal(t, 1, commentEvents)
}

func TestCommentFindingReuseReceiptAfterMoveAndDelete(t *testing.T) {
	h, ts, source, issueID := bootstrapProjectWithIssue(t)
	ctx := t.Context()
	issue, err := h.DB().IssueByID(ctx, issueID)
	require.NoError(t, err)
	path := issueURL(source, issueID, "comments")
	body := map[string]any{"actor": "reviewer", "body": "Finding", "finding_severity": "major", "finding_key": "finding-one"}
	requireOK(t, postWithHeader(t, ts, path, nil, body))
	body["body"] = "Reposted finding"
	headers := map[string]string{"Idempotency-Key": "move-retry"}
	requireOK(t, postWithHeader(t, ts, path, headers, body))
	destination, err := h.DB().CreateProject(ctx, "example-destination")
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "reviewer"})
	require.NoError(t, err)
	requireOK(t, postWithHeader(t, ts, path, headers, body))
	body["body"] = "Changed finding"
	resp := postWithHeader(t, ts, issueURLRef(destination.ID, issue.UID, "comments"), headers, body)
	require.Equal(t, 409, resp.status, string(resp.body))
	require.Contains(t, string(resp.body), "idempotency_mismatch")
	body["body"] = "Reposted finding"
	_, _, _, err = h.DB().SoftDeleteIssue(ctx, issue.ID, "reviewer", "")
	require.NoError(t, err)
	resp = postWithHeader(t, ts, issueURLRef(destination.ID, issue.UID, "comments"), headers, body)
	require.Equal(t, 404, resp.status, string(resp.body))
}

func TestCommentFindingAmbiguousKeyConflict(t *testing.T) {
	h, pid := bootstrapProject(t)
	ts := h.ts.(*httptest.Server)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "reviewer", Title: "Review"})
	require.NoError(t, err)
	p := db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Finding", FindingSeverity: "major", FindingKey: "same-key"}
	_, _, err = h.DB().CreateComment(t.Context(), p)
	require.NoError(t, err)
	_, _, err = h.DB().CreateComment(t.Context(), p)
	require.NoError(t, err)
	result := postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "comments"), nil, map[string]any{"actor": "reviewer", "body": "Retry", "finding_severity": "major", "finding_key": "same-key"})
	require.Equal(t, 409, result.status, string(result.body))
	require.Contains(t, string(result.body), "ambiguous_finding_key")
	comments, err := h.DB().CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
}

func withOpenBlockers(mode string) serverOption {
	return func(cfg *daemon.ServerConfig) { cfg.CloseVerification.OpenBlockers = mode }
}

func TestShowFindingsAndOpenBlockerCloseGuard(t *testing.T) {
	for _, mode := range []string{daemon.OpenBlockersWarn, daemon.OpenBlockersBlock, daemon.OpenBlockersOff} {
		t.Run("mode="+mode, func(t *testing.T) {
			h, pid := bootstrapProject(t, withOpenBlockers(mode))
			ts := h.ts.(*httptest.Server)
			ctx := t.Context()
			issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
			require.NoError(t, err)
			other, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Other"})
			require.NoError(t, err)
			finding := func(issueID int64, severity string) db.Comment {
				c, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issueID, Author: "reviewer", Body: severity + " finding", FindingSeverity: severity})
				require.NoError(t, err)
				return c
			}
			blocker := finding(issue.ID, db.FindingSeverityBlocker)
			fixed := finding(issue.ID, db.FindingSeverityBlocker)
			_, _, err = h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "worker", Body: "Fixed in the parser and covered by the parser regression test.", ReplyToUID: fixed.UID, ReplyKind: "confirm"})
			require.NoError(t, err)
			blockerHandle := "c:" + strings.ToLower(blocker.UID[20:])

			path := issuePathRef(pid, issue.ShortID, "actions/close")
			body := map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}}
			if mode == daemon.OpenBlockersWarn {
				body["dry_run"] = true
				preview := postWithHeader(t, ts, path, nil, body)
				requireOK(t, preview)
				require.Contains(t, string(preview.body), blockerHandle)
				delete(body, "dry_run")
			}
			closed := postWithHeader(t, ts, path, nil, body)
			switch mode {
			case daemon.OpenBlockersBlock:
				require.Equal(t, 409, closed.status, string(closed.body))
				require.Contains(t, string(closed.body), "open_blocker_findings")
				require.Contains(t, string(closed.body), blockerHandle)
				accept := map[string]any{"actor": "owner", "body": "The blocking path only runs in the retired importer; we keep the risk.", "reply_to": blockerHandle, "kind": "accept_risk"}
				requireOK(t, postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "comments"), nil, accept))
				closed = postWithHeader(t, ts, path, nil, body)
				requireOK(t, closed)
				require.NotContains(t, string(closed.body), "open_blocker_findings")
			case daemon.OpenBlockersOff:
				requireOK(t, closed)
				require.NotContains(t, string(closed.body), "open_blocker_findings")
			default:
				var open struct {
					Comments []struct {
						UID string `json:"uid"`
					} `json:"comments"`
				}
				getAndUnmarshal(t, ts, issuePathRef(pid, issue.ShortID, "")+"?findings=open", 200, &open)
				require.Len(t, open.Comments, 1, "a confirm posted on another issue resolves its finding")
				require.Equal(t, blocker.UID, open.Comments[0].UID)

				requireOK(t, closed)
				var out struct {
					Changed             bool     `json:"changed"`
					OpenBlockerFindings []string `json:"open_blocker_findings"`
				}
				require.NoError(t, json.Unmarshal(closed.body, &out))
				require.True(t, out.Changed)
				require.Equal(t, []string{blockerHandle}, out.OpenBlockerFindings)
			}
		})
	}
}

func blockOpenBlockers(cfg *daemon.ServerConfig) {
	cfg.CloseVerification.OpenBlockers = daemon.OpenBlockersBlock
}

var doneClose = map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}}

func TestRefutedResolutionReopensBlocker(t *testing.T) {
	for _, resolution := range []db.CreateCommentParams{
		{ReplyKind: "confirm", Body: "Fixed in abc1234 and verified with the parser regression test."},
		{ReplyKind: db.ReplyKindAcceptRisk, Body: "We accept this risk because the importer has been retired."},
	} {
		t.Run(resolution.ReplyKind, func(t *testing.T) {
			h, pid := bootstrapProject(t, blockOpenBlockers)
			ts := h.ts.(*httptest.Server)
			ctx := t.Context()
			issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
			require.NoError(t, err)
			fixer, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Fix"})
			require.NoError(t, err)
			blocker, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Parser drops the last value.", FindingSeverity: db.FindingSeverityBlocker})
			require.NoError(t, err)
			resolution.IssueID, resolution.Author, resolution.ReplyToUID = fixer.ID, "worker", blocker.UID
			answer, _, err := h.DB().CreateComment(ctx, resolution)
			require.NoError(t, err)
			_, _, err = h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: fixer.ID, Author: "reviewer", Body: "The active importer still drops the last value for trailing commas.", ReplyToUID: answer.UID, ReplyKind: "refute"})
			require.NoError(t, err)

			var open struct {
				Comments []struct{ UID string } `json:"comments"`
			}
			getAndUnmarshal(t, ts, issuePathRef(pid, issue.ShortID, "")+"?findings=open", 200, &open)
			require.Len(t, open.Comments, 1, "a refuted resolution leaves the blocker open")
			closed := postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "actions/close"), nil, doneClose)
			require.Equal(t, 409, closed.status, string(closed.body))

			wontfix := map[string]any{"actor": "worker", "reason": "wontfix", "message": "We are retiring the parser this quarter, so this work will not happen."}
			requireOK(t, postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "actions/close"), nil, wontfix))
		})
	}
}

func TestOpenBlockerGuardCountsResolutionsOutsideTokenScope(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), blockOpenBlockers)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root := createScopedHTTPTestIssue(t, env, project.ID, "Allowed root", nil)
	inside := createScopedHTTPTestIssue(t, env, project.ID, "Reviewed work", &root)
	outside := createScopedHTTPTestIssue(t, env, project.ID, "Outside fix", nil)
	blocker, _, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: inside.ID, Author: "reviewer", Body: "Parser drops the last value.", FindingSeverity: db.FindingSeverityBlocker})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: outside.ID, Author: "coordinator", Body: "Fixed in abc1234 and verified with the parser regression test.", ReplyToUID: blocker.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID},
		ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
	})
	require.NoError(t, err)
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + inside.ShortID
	worker := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := envDoRaw(t, env, http.MethodGet, base, nil, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NotContains(t, string(body), "finding_status")
	resp, body = envDoRaw(t, env, http.MethodGet, base+"?findings=all", nil, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"finding_status":"resolved"`, "show agrees with the close guard")
	require.NotContains(t, string(body), "abc1234", "the outside resolution stays hidden")
	resp, body = envDoRaw(t, env, http.MethodGet, base+"?findings=open", nil, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NotContains(t, string(body), blocker.UID)
	resp, body = envDoRaw(t, env, http.MethodPost, base+"/actions/close", doneClose, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, "a blocker resolved outside the token scope is resolved: %s", body)
	require.NotContains(t, string(body), "open_blocker_findings")
}

func TestEditedShortVerdictReopensBlocker(t *testing.T) {
	h, pid := bootstrapProject(t, blockOpenBlockers)
	ts := h.ts.(*httptest.Server)
	ctx := t.Context()
	issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
	require.NoError(t, err)
	finding, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "The parser drops trailing values.", FindingSeverity: db.FindingSeverityBlocker})
	require.NoError(t, err)
	verdict, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Fixed the parser and verified the trailing values regression test.", ReplyToUID: finding.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	path := issuePathRef(pid, issue.ShortID, "comments/") + verdict.UID
	resp, body := patchJSON(t, ts, path, map[string]any{"actor": "worker", "body": "  ok  \n "})
	require.Equal(t, 200, resp.StatusCode, string(body))
	closed := postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "actions/close"), nil, doneClose)
	require.Equal(t, 409, closed.status, string(closed.body))
	require.Contains(t, string(closed.body), "open_blocker_findings")
}
