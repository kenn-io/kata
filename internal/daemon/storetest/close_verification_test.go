package storetest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
)

func postComment(t *testing.T, env *testenv.Env, projectID int64, issueRef, actor, body, replyTo, replyKind string) api.CommentOut {
	t.Helper()
	payload := map[string]any{"actor": actor, "body": body}
	if replyTo != "" {
		payload["reply_to"] = replyTo
		payload["kind"] = replyKind
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/comments", projectID, issueRef), payload, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var out struct {
		Comment api.CommentOut `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	if out.Comment.Handle == "" && len(out.Comment.UID) >= 6 {
		out.Comment.Handle = "c:" + strings.ToLower(out.Comment.UID[len(out.Comment.UID)-6:])
	}
	return out.Comment
}

func showIssue(t *testing.T, env *testenv.Env, projectID int64, issueRef string) api.ShowIssueResponseBody {
	t.Helper()
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s", projectID, issueRef), nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var out api.ShowIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestCloseVerification_ConfirmedAndVerifyRequired(t *testing.T) {
	env := testenv.New(t)
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID)
	msg := "Completed the implementation and verified behavior with an independent reviewer."

	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "alice",
		Patch:   map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
	})
	require.NoError(t, err)

	// verify.required blocks done close without confirmed evidence.
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "commit", "sha": "abcdef1"}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "confirmation_required")

	// Self-confirmation does not satisfy confirmed evidence.
	claim := postComment(t, env, p.ID, iss.ShortID, "alice", "Implemented and tested all paths.", "", "")
	selfConfirm := postComment(t, env, p.ID, iss.ShortID, "alice", "Confirmed my own implementation and checked all local unit test suites.", claim.Handle, "confirm")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")
	assert.Contains(t, string(raw), "no confirmation from another")

	// Citing a confirm reply instead of the claim is rejected.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": selfConfirm.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Independent confirmation from bob enables close, but an open refutation blocks it until rebutted.
	postComment(t, env, p.ID, iss.ShortID, "bob", "Independently verified the behavior against the test suite and requirements.", claim.Handle, "confirm")
	refute := postComment(t, env, p.ID, iss.ShortID, "carol", "Found a regression when running with an empty input set in the integration test.", claim.Handle, "refute")

	shown := showIssue(t, env, p.ID, iss.ShortID)
	require.NotNil(t, shown.Verification)
	assert.True(t, shown.Verification.Required)
	assert.Empty(t, shown.Verification.Confirmed)
	require.Len(t, shown.Verification.OpenRefutations, 1)
	assert.Equal(t, refute.Handle, shown.Verification.OpenRefutations[0].Refutation)

	// Contested claim fails both confirmed and refuted citations.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")
	assert.Contains(t, string(raw), "contested")

	// Rebutting the refutation restores eligibility.
	postComment(t, env, p.ID, iss.ShortID, "dave", "Checked the empty input case directly; the current contract explicitly expects that result.", refute.Handle, "refute")

	// Even when a confirmed claim exists, verify.required demands explicit citation.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "commit", "sha": "abcdef1"}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "confirmation_required")

	// Explicit confirmed citation closes cleanly, persists full claim.UID in the
	// close event payload, and renders claim.Handle on show.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var closeResult api.MutationResponse
	require.NoError(t, json.Unmarshal(raw, &closeResult.Body))
	require.NotNil(t, closeResult.Body.Event)
	var closePayload struct {
		Evidence []db.Evidence `json:"evidence"`
	}
	require.NoError(t, json.Unmarshal([]byte(closeResult.Body.Event.Payload), &closePayload))
	require.Len(t, closePayload.Evidence, 1)
	assert.Equal(t, "confirmed", closePayload.Evidence[0].Type)
	assert.Equal(t, claim.UID, closePayload.Evidence[0].Comment)

	afterClose := showIssue(t, env, p.ID, iss.ShortID)
	require.NotNil(t, afterClose.Verification)
	require.Len(t, afterClose.Verification.Evidence, 1)
	assert.Equal(t, db.VerdictEvidence{Type: "confirmed", Comment: claim.Handle}, afterClose.Verification.Evidence[0])
	assert.NotEmpty(t, afterClose.CloseEventUID)
}

func TestCloseVerification_ConfirmationPredatesClaimEdit(t *testing.T) {
	env := testenv.New(t)
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	claim := postComment(t, env, p.ID, iss.ShortID, "alice", "The first CSV column is named date.", "", "")
	reply := postComment(t, env, p.ID, iss.ShortID, "bob", "I opened the sample export and verified the first column is named date.", claim.Handle, "confirm")

	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID)
	payload := map[string]any{
		"actor": "alice", "reason": "done", "dry_run": true,
		"message":  "Checked the expected column names on the export fixture with a second reviewer.",
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, payload, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	for _, edit := range []db.EditCommentParams{
		{IssueID: iss.ID, CommentUID: claim.UID, Actor: "alice", Body: "The first CSV column is named timestamp."},
		{IssueID: iss.ID, CommentUID: reply.UID, Actor: "bob", Body: "I opened a new export and verified the first column is named timestamp."},
	} {
		_, _, changed, err := env.DB.EditComment(t.Context(), edit)
		require.NoError(t, err)
		require.True(t, changed)
	}

	postComment(t, env, p.ID, iss.ShortID, "alice", "I checked my own export again and the first column is named timestamp.", claim.Handle, "confirm")

	for _, dryRun := range []bool{true, false} {
		payload["dry_run"] = dryRun
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, payload, nil)
		refusal := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
		assert.Contains(t, refusal.Error.Message, claim.Handle)
		assert.Contains(t, refusal.Error.Message, "no qualifying confirmation newer than the claim's last edit")
		assert.Contains(t, refusal.Error.Message, "recheck")
		assert.Contains(t, refusal.Error.Message, "new confirmation")
		assert.Contains(t, refusal.Error.Message, "own teammate name")
		assert.Contains(t, refusal.Error.Message, "kata comment '"+p.Name+"#"+iss.ShortID+"' --confirm "+claim.Handle+` -m "<what you rechecked>"`)
		assert.Contains(t, refusal.Error.Message, "--force")
	}

	_, _, changed, err := env.DB.EditComment(t.Context(), db.EditCommentParams{
		IssueID: iss.ID, CommentUID: reply.UID, Actor: "bob", Body: "ok",
	})
	require.NoError(t, err)
	require.True(t, changed)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, payload, nil)
	refusal := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, refusal.Error.Message, "at least 40 characters after whitespace normalization")
	assert.NotContains(t, refusal.Error.Message+" "+refusal.Error.Hint, "--force")

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/comments", p.ID, iss.ShortID), map[string]any{
		"actor": "bob", "reply_to": claim.Handle, "kind": "confirm", "force": true,
		"body": "I rechecked the current export and verified the first column is named timestamp.",
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, payload, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestCloseVerification_EditedVerdict(t *testing.T) {
	for _, tc := range []struct{ kind, reason, evidence, replacement, rejection string }{
		{"confirm", "done", "confirmed", "ok", "no confirmation from another teammate or author"},
		{"refute", "wontfix", "refuted", "o" + strings.Repeat(" \t", 20) + "k", "no open refutation from another teammate or author"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			env := testenv.New(t)
			p, iss := daemontest.SeedProjectAndIssue(t, env)
			claim := postComment(t, env, p.ID, iss.ShortID, "alice", "All samples were calibrated in litres.", "", "")
			const body = "I recalculated the complete volume series and compared all calibrated samples."
			verdict := postComment(t, env, p.ID, iss.ShortID, "bob", body, claim.Handle, tc.kind)
			_, _, changed, err := env.DB.EditComment(t.Context(), db.EditCommentParams{
				IssueID: iss.ID, CommentUID: verdict.UID, Actor: "bob", Body: tc.replacement,
			})
			require.NoError(t, err)
			require.True(t, changed)

			closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID)
			payload := map[string]any{
				"actor": "alice", "reason": tc.reason,
				"message":  "Checked the daily volume measurements against the sample calibration report.",
				"evidence": []any{map[string]any{"type": tc.evidence, "comment": claim.Handle}},
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, payload, nil)
			refusal := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
			assert.Contains(t, refusal.Error.Message, tc.rejection)
			assert.Contains(t, refusal.Error.Message, "at least 40 characters after whitespace normalization")
		})
	}
}

type closeVerificationRaceStore struct {
	db.Storage
	beforeClose func(context.Context, db.CloseIssueParams) error
}

func (s *closeVerificationRaceStore) CloseIssueGuarded(ctx context.Context, p db.CloseIssueParams) (db.Issue, []db.Event, bool, error) {
	if s.beforeClose != nil {
		fn := s.beforeClose
		s.beforeClose = nil
		if err := fn(ctx, p); err != nil {
			return db.Issue{}, nil, false, err
		}
	}
	return s.Storage.CloseIssueGuarded(ctx, p)
}

func TestCloseVerification_RejectsConcurrentClaimEditAndVerifyRequired(t *testing.T) {
	var race *closeVerificationRaceStore
	env := testenv.New(t, func(cfg *httpd.Config) {
		race = &closeVerificationRaceStore{Storage: cfg.DB}
		cfg.DB = race
	})
	exerciseCloseVerificationConcurrency(t, env, env.DB, race)
}

func TestCloseVerification_PostgresConcurrentInvalidation(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
	t.Cleanup(cleanup)
	store, err := pgstore.Open(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	race := &closeVerificationRaceStore{Storage: store}
	d := daemon.NewServer(httpd.Config{
		DB:          race,
		StartedAt:   time.Now().UTC(),
		Broadcaster: httpd.NewEventBroadcaster(),
	})
	t.Cleanup(func() { _ = d.Close() })
	ts := httptest.NewServer(d.Handler())
	t.Cleanup(ts.Close)

	exerciseCloseVerificationConcurrency(t, &testenv.Env{URL: ts.URL, HTTP: ts.Client()}, store, race)
}

func exerciseCloseVerificationConcurrency(t *testing.T, env *testenv.Env, store db.Storage, race *closeVerificationRaceStore) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	dest, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "issue under concurrent verification", Author: "alice",
	})
	require.NoError(t, err)
	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", source.ID, iss.ShortID)
	msg := "Completed the requested fix and confirmed all unit tests pass locally."

	// Case 1: verify.required=true is set concurrently before a commit-only done close commits.
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, patchErr := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: iss.ID,
			Actor:   "bob",
			Patch:   map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
		})
		return patchErr
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "commit", "sha": "abcdef1"}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "confirmation_required")
	stillOpen, err := store.IssueByID(ctx, iss.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", stillOpen.Status)

	// verify.required=true is now active for all subsequent cases below.
	// Case 2: claim is edited after checkCloseVerification but before CloseIssueGuarded commits.
	claim := postComment(t, env, source.ID, iss.ShortID, "alice", "Initial claim verified by reviewer.", "", "")
	postComment(t, env, source.ID, iss.ShortID, "bob", "Independently verified the initial claim against the test suite.", claim.Handle, "confirm")
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, _, _, editErr := store.EditComment(ctx, db.EditCommentParams{
			IssueID:    iss.ID,
			CommentUID: claim.UID,
			Actor:      "alice",
			Body:       "Edited claim text after confirmation.",
		})
		return editErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")

	// Case 3: confirming issue in the same project is soft-deleted concurrently.
	delConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "confirming issue to soft-delete", Author: "reviewer-del",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, delConfirm.ShortID, "reviewer-del", "Independently verified the updated claim against the full test suite.", claim.UID, "confirm")
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, _, _, delErr := store.SoftDeleteIssue(ctx, delConfirm.ID, "reviewer-del", "withdrawn")
		return delErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")
	// Retrying now sees the deleted confirmation is gone.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Case 4: confirming issue is moved out of the project concurrently.
	moveConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "confirming issue to move out", Author: "reviewer-move",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, moveConfirm.ShortID, "reviewer-move", "Independently verified the claim before moving the issue out of project.", claim.UID, "confirm")
	moveConfirm, err = store.IssueByID(ctx, moveConfirm.ID)
	require.NoError(t, err)
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, moveErr := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID:       moveConfirm.ID,
			FromProjectID: source.ID,
			ToProjectID:   dest.ID,
			IfMatchRev:    moveConfirm.Revision,
			Single:        true,
			Actor:         "reviewer-move",
		})
		return moveErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Case 5: author rewrite concurrently turns the confirmation into a self-confirmation.
	rewriteConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "confirming issue for author rewrite", Author: "carol",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, rewriteConfirm.ShortID, "carol", "Independently verified the claim before author identity rewriting.", claim.UID, "confirm")
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, rewriteErr := store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
			ProjectID: source.ID,
			Actor:     "operator",
			From:      "carol",
			To:        "alice",
		})
		return rewriteErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Case 6: confirming issue is soft-deleted and purged concurrently between verification and close.
	purgeConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "confirming issue to purge", Author: "reviewer-purge",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, purgeConfirm.ShortID, "reviewer-purge", "Independently verified the claim before soft-delete and purge.", claim.UID, "confirm")
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		if _, _, _, delErr := store.SoftDeleteIssue(ctx, purgeConfirm.ID, "reviewer-purge", "cleanup"); delErr != nil {
			return delErr
		}
		reason := "cleanup"
		_, purgeErr := store.PurgeIssue(ctx, purgeConfirm.ID, "reviewer-purge", &reason)
		return purgeErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Case 6b: confirming issue is moved out, soft-deleted, and purged in dest
	// between verification and close; the propagated project stream reset on
	// source must reject the stale close.
	movePurgeConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "confirming issue to move, delete, and purge", Author: "reviewer-move-purge",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, movePurgeConfirm.ShortID, "reviewer-move-purge", "Independently verified the claim before move, soft-delete, and purge.", claim.UID, "confirm")
	movePurgeConfirm, err = store.IssueByID(ctx, movePurgeConfirm.ID)
	require.NoError(t, err)
	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		if _, moveErr := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID:       movePurgeConfirm.ID,
			FromProjectID: source.ID,
			ToProjectID:   dest.ID,
			IfMatchRev:    movePurgeConfirm.Revision,
			Single:        true,
			Actor:         "reviewer-move-purge",
		}); moveErr != nil {
			return moveErr
		}
		if _, _, _, delErr := store.SoftDeleteIssue(ctx, movePurgeConfirm.ID, "reviewer-move-purge", "cleanup"); delErr != nil {
			return delErr
		}
		reason := "cleanup"
		_, purgeErr := store.PurgeIssue(ctx, movePurgeConfirm.ID, "reviewer-move-purge", &reason)
		return purgeErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// Case 7: an earlier completed purge with no subsequent events does not block
	// a later valid independent confirmation (even with verify.required=true).
	validConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "valid independent confirming issue", Author: "dave",
	})
	require.NoError(t, err)
	postComment(t, env, source.ID, validConfirm.ShortID, "dave", "Independently verified the claim and confirmed it remains valid.", claim.UID, "confirm")
	earlierPurged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "unrelated issue purged before close", Author: "dave",
	})
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, earlierPurged.ID, "dave", "obsolete")
	require.NoError(t, err)
	earlierReason := "obsolete"
	_, err = store.PurgeIssue(ctx, earlierPurged.ID, "dave", &earlierReason)
	require.NoError(t, err)
	rawMaxID, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	purgeResetID, err := store.PurgeResetCheck(ctx, rawMaxID, source.ID)
	require.NoError(t, err)
	require.Greater(t, purgeResetID, rawMaxID)

	race.beforeClose = func(ctx context.Context, _ db.CloseIssueParams) error {
		_, labelErr := store.AddLabel(ctx, validConfirm.ID, "reviewed", "dave")
		return labelErr
	}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done", "message": msg,
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.Handle}},
	}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	closed, err := store.IssueByID(ctx, iss.ID)
	require.NoError(t, err)
	assert.Equal(t, "closed", closed.Status)
}

func TestCloseVerification_ScopedTokenRejectsConcurrentParentExpansion(t *testing.T) {
	ctx := t.Context()
	var race *closeVerificationRaceStore
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), func(cfg *httpd.Config) {
		race = &closeVerificationRaceStore{Storage: cfg.DB}
		cfg.DB = race
	})
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Scoped root issue", Author: "alice",
	})
	require.NoError(t, err)
	target, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Target issue inside scope", Author: "alice",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: target.ID, ToIssueID: root.ID, Type: "parent", Author: "alice",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: target.ID,
		FromShortID: target.ShortID, FromUID: target.UID,
		ToShortID: root.ShortID, ToUID: root.UID, Actor: "alice",
	})
	require.NoError(t, err)
	objector, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Initially outside scope holding refutation", Author: "carol",
	})
	require.NoError(t, err)

	claim, _, err := env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: target.ID, Author: "alice", Body: "Claim confirmed inside the scoped subtree.",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: target.ID, Author: "bob", Body: "Independently confirmed the claim against all unit tests.",
		ReplyToUID: claim.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: objector.ID, Author: "carol", Body: "Refuted the claim due to a failing edge case in production.",
		ReplyToUID: claim.UID, ReplyKind: "refute",
	})
	require.NoError(t, err)

	expiry := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "scoped-close-token", //nolint:gosec // Deterministic test credential.
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiry,
	})
	require.NoError(t, err)

	// Reparent objector under root between checkCloseVerification and CloseIssueGuarded,
	// admitting its open refutation into the scoped token's comment graph.
	race.beforeClose = func(stageCtx context.Context, _ db.CloseIssueParams) error {
		_, _, linkErr := env.DB.CreateLinkAndEvent(stageCtx, db.CreateLinkParams{
			FromIssueID: objector.ID, ToIssueID: root.ID, Type: "parent", Author: "carol",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: objector.ID,
			FromShortID: objector.ShortID, FromUID: objector.UID,
			ToShortID: root.ShortID, ToUID: root.UID, Actor: "carol",
		})
		return linkErr
	}

	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", project.ID, target.ShortID)
	headers := map[string]string{"Authorization": "Bearer scoped-close-token"}
	body := map[string]any{
		"actor": "alice", "reason": "done",
		"message":  "Attempting close while a refuting issue is reparented into scope.",
		"evidence": []any{map[string]any{"type": "confirmed", "comment": claim.UID}},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "verification_stale")

	// Retrying with the same scoped token now sees the refutation and rejects the close.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")
	stillOpen, err := env.DB.IssueByID(ctx, target.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", stillOpen.Status)
}

func TestCloseVerification_RefutedOnWontfixAndRejectedOnDone(t *testing.T) {
	env := testenv.New(t)
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID)

	claim := postComment(t, env, p.ID, iss.ShortID, "alice", "Proposed change would speed up lookups.", "", "")
	postComment(t, env, p.ID, iss.ShortID, "bob", "Measured regression on real workload; keep existing index.", claim.Handle, "refute")

	// --refuted is rejected on done.
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done",
		"message":  "Closing with wrong reason for a refuted claim to verify rejection.",
		"evidence": []any{map[string]any{"type": "refuted", "comment": claim.Handle}},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")

	// --refuted is accepted on wontfix.
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "wontfix",
		"message":  "Measured regression on real workload; keeping the existing implementation intact.",
		"evidence": []any{map[string]any{"type": "refuted", "comment": claim.Handle}},
	}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))

	shown := showIssue(t, env, p.ID, iss.ShortID)
	require.NotNil(t, shown.Verification)
	require.Len(t, shown.Verification.Evidence, 1)
	assert.Equal(t, db.VerdictEvidence{Type: "refuted", Comment: claim.Handle}, shown.Verification.Evidence[0])
}

func TestFileEvidence_CaptureVerifyDetectChangeAndUnverified(t *testing.T) {
	root := t.TempDir()
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FileEvidence = config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{
				"docs":   {Root: root, SHA256: true},
				"unhash": {Root: root, SHA256: false},
			},
		}
	})
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	exerciseFileEvidenceRoundTrip(t, env, root, p.ID, iss.ShortID)
}

func TestFileEvidence_PostgresCaptureAndVerify(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	root := t.TempDir()
	dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
	t.Cleanup(cleanup)
	store, err := pgstore.Open(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "pg file evidence", Author: "alice",
	})
	require.NoError(t, err)

	d := daemon.NewServer(httpd.Config{
		DB:          store,
		StartedAt:   time.Now().UTC(),
		Broadcaster: httpd.NewEventBroadcaster(),
		FileEvidence: config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{
				"docs":   {Root: root, SHA256: true},
				"unhash": {Root: root, SHA256: false},
			},
		},
	})
	t.Cleanup(func() { _ = d.Close() })
	ts := httptest.NewServer(d.Handler())
	t.Cleanup(ts.Close)

	exerciseFileEvidenceRoundTrip(t, &testenv.Env{URL: ts.URL, HTTP: ts.Client()}, root, project.ID, issue.ShortID)
}

func exerciseFileEvidenceRoundTrip(t *testing.T, env *testenv.Env, root string, projectID int64, issueRef string) {
	t.Helper()
	reportPath := filepath.Join(root, "reports", "summary.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(reportPath), 0o750))
	require.NoError(t, os.WriteFile(reportPath, []byte("initial report bytes"), 0o600))

	closeURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", projectID, issueRef)
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, closeURL, map[string]any{
		"actor": "alice", "reason": "done",
		"message": "Produced the final summary report and recorded its verifiable file reference.",
		"evidence": []any{
			map[string]any{"type": "file", "file": map[string]any{"source": "docs", "path": "reports/summary.txt"}},
			map[string]any{"type": "file", "file": map[string]any{"source": "unhash", "path": "reports/summary.txt"}},
		},
	}, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))

	shown := showIssue(t, env, projectID, issueRef)
	require.Len(t, shown.CloseEvidence, 2)
	assert.NotEmpty(t, shown.CloseEventUID)
	require.NotNil(t, shown.CloseEvidence[0].File)
	assert.Len(t, shown.CloseEvidence[0].File.SHA256, 64)
	assert.Empty(t, shown.CloseEvidence[1].File.SHA256)

	evURL := fmt.Sprintf("/api/v1/projects/%d/issues/%s/file-evidence", projectID, issueRef)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=0", nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var body issueapi.FileEvidenceBody
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "unchanged", body.Status)
	assert.Empty(t, body.Content)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=0&content=true", nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var withBytes struct {
		Status  string `json:"status"`
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal(raw, &withBytes))
	assert.Equal(t, "unchanged", withBytes.Status)
	decoded, err := base64.StdEncoding.DecodeString(withBytes.Content)
	require.NoError(t, err)
	assert.Equal(t, "initial report bytes", string(decoded))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=1", nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "unverified", body.Status)

	// Equal-length byte edit verifies SHA-256 comparison (size alone is unchanged).
	require.NoError(t, os.WriteFile(reportPath, []byte("changed report bytes"), 0o600))
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=0", nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "changed", body.Status)

	require.NoError(t, os.Remove(reportPath))
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=0", nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "missing", body.Status)

	resp, _ = daemontest.EnvDoRaw(t, env, http.MethodGet, evURL+"?index=5", nil, nil)
	assert.Equal(t, 404, resp.StatusCode)
}
