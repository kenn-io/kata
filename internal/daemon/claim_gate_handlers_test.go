package daemon_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimGateCloseBusyHub(t *testing.T) {
	env, project, issue := setupClaimGateIssue(t, false)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("Rate exceeded."))
	}))
	t.Cleanup(hub.Close)
	_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 99, HubProjectUID: project.UID, PushEnabled: true, Actor: "agent", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: 99, Token: "test-token", Capabilities: "claim", Actor: "agent"}))
	body := map[string]any{"actor": "agent", "reason": "done", "message": "Closed after verifying the implementation and tests for this issue.", "evidence": []map[string]any{{"type": "commit", "sha": "abc1234"}}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/close"), body, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusTooManyRequests, "server_busy")
	require.Equal(t, "60", resp.Header.Get("Retry-After"))
	updated, err := env.DB.IssueByShortID(t.Context(), project.ID, issue.ShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, issue.Status, updated.Status)
}

func TestClaimGateEditCloseReopenPriorityAllowsUnclaimedFederatedHubIssueMutations(t *testing.T) {
	for _, tc := range []claimGateHTTPCase{
		{name: "EditTitle", build: claimGateEditTitleRequest},
		{name: "EditBody", build: claimGateEditBodyRequest},
		{name: "EditOwner", build: claimGateEditOwnerRequest},
		{name: "EditPriority", build: claimGateEditPriorityRequest},
		{name: "EditLinkDelta", build: claimGateEditLinkDeltaRequest},
		{name: "PriorityAction", build: claimGatePriorityRequest},
		{name: "Close", build: claimGateCloseRequest},
		{name: "Reopen", build: claimGateReopenRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, req := tc.build(t, true)

			resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		})
	}
}

func TestClaimGateLinkLabelAssignUnassignMetadataDeleteRestoreAllowsUnclaimedFederatedHubIssueMutations(t *testing.T) {
	for _, tc := range []claimGateHTTPCase{
		{name: "ClaimOwner", build: claimGateClaimOwnerRequest},
		{name: "Assign", build: claimGateAssignRequest},
		{name: "Unassign", build: claimGateUnassignRequest},
		{name: "LabelAdd", build: claimGateLabelAddRequest},
		{name: "LabelRemove", build: claimGateLabelRemoveRequest},
		{name: "LabelSwap", build: claimGateLabelSwapRequest},
		{name: "Metadata", build: claimGateMetadataRequest},
		{name: "Delete", build: claimGateDeleteRequest},
		{name: "Restore", build: claimGateRestoreRequest},
		{name: "LinkCreate", build: claimGateLinkCreateRequest},
		{name: "LinkDelete", build: claimGateLinkDeleteRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, req := tc.build(t, true)

			resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		})
	}
}

func TestClaimGateStableDenialCodes(t *testing.T) {
	t.Run("pending claim does not block unclaimed issue", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		_, err := env.DB.EnqueuePendingClaim(t.Context(), db.PendingClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: claimGatePrincipal(env, "agent"),
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		req := claimGateEditTitleRequestFor(project, issue)
		resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	})

	t.Run("other live holder denies", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: claimGatePrincipal(env, "other"),
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		req := claimGateEditTitleRequestFor(project, issue)
		resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	})

	t.Run("matching timed claim expired is treated as absent", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: claimGatePrincipal(env, "agent"),
			ClaimKind: "timed",
			TTL:       time.Minute,
			Now:       time.Now().Add(-2 * time.Minute).UTC(),
		})
		require.NoError(t, err)

		req := claimGateEditTitleRequestFor(project, issue)
		resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	})
}

func TestClaimGateLinkCreateAllowsUnclaimedPeer(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "links"), map[string]string{
		"actor":  "agent",
		"type":   "related",
		"to_ref": peer.ShortID,
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateLinkCreateDeniesOtherPeerClaimHolder(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	acquireClaimGateIssue(t, env, project, issue, "agent")
	acquireClaimGateIssue(t, env, project, peer, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "links"), map[string]string{
		"actor":  "agent",
		"type":   "related",
		"to_ref": peer.ShortID,
	}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

// TestClaimGateLinkCreateEvaluatesTargetAgainstItsOwnProject pins that the
// peer claim gate is evaluated against the PEER's project, not the URL
// project. The subject lives in a non-federated project (no binding), so the
// old per-URL-project gate would have silently passed; the foreign target
// lives in a federated project whose claim is held by another actor, which
// must deny the link.
// TestClaimGateCreateIdempotentRetryReusesDespiteChangedPeerClaim pins that a
// retry of an already-successful create (same Idempotency-Key + body) returns
// the stored reuse envelope even when a linked target's claim changed after
// the first request. The idempotency lookup must win over the federated claim
// gate: a safe retry of an issue that already exists must not 409 claim_denied.
func TestClaimGateCreateIdempotentRetryReusesDespiteChangedPeerClaim(t *testing.T) {
	env := testenv.New(t)
	project, _, peer := setupClaimGateProject(t, env, true)
	body := map[string]any{
		"actor": "agent",
		"title": "links to a federated peer",
		"links": []map[string]any{{"type": "related", "to_ref": peer.ShortID}},
	}
	headers := map[string]string{"Idempotency-Key": "create-reuse-1"}

	// First create: peer is unclaimed, so the claim gate passes and the
	// idempotency record is stored.
	first, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(project.ID), body, headers)
	require.Equal(t, http.StatusOK, first.StatusCode, string(raw))

	// A different actor now holds the peer's claim — a fresh claim gate for
	// "agent" would be denied.
	acquireClaimGateIssue(t, env, project, peer, "other")

	// Retry with the same key + body: must reuse, not re-run the claim gate.
	second, raw2 := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(project.ID), body, headers)
	require.Equal(t, http.StatusOK, second.StatusCode, string(raw2))
	var out struct {
		Reused  bool `json:"reused"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw2, &out))
	require.True(t, out.Reused, "idempotent retry must return the reuse envelope")
	require.False(t, out.Changed, "idempotent retry must not report a change")
}

// TestCreateIdempotentRetryReusesDespiteArchivedLinkTarget pins that a retry
// of an already-successful create (same Idempotency-Key + body) returns the
// stored reuse envelope even when a linked target's project was archived after
// the first request. The archived-target gate must run only on a fresh create
// (after the idempotency lookup), not during link resolution.
func TestCreateIdempotentRetryReusesDespiteArchivedLinkTarget(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	subj, err := env.DB.CreateProject(ctx, "subj")
	require.NoError(t, err)
	peerProj, err := env.DB.CreateProject(ctx, "peerproj")
	require.NoError(t, err)
	peer, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: peerProj.ID, Title: "peer", Author: "tester",
	})
	require.NoError(t, err)

	body := map[string]any{
		"actor": "agent",
		"title": "links to a cross-project peer",
		"links": []map[string]any{{"type": "related", "to_ref": "peerproj#" + peer.ShortID}},
	}
	headers := map[string]string{"Idempotency-Key": "create-archived-reuse-1"}

	// First create: peer's project is active, so the addable gate passes.
	first, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(subj.ID), body, headers)
	require.Equal(t, http.StatusOK, first.StatusCode, string(raw))

	// Archive the peer's project after the successful create.
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: peerProj.ID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	// Retry with the same key + body: must reuse, not fail link_target_archived.
	second, raw2 := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuesURL(subj.ID), body, headers)
	require.Equal(t, http.StatusOK, second.StatusCode, string(raw2))
	var out struct {
		Reused  bool `json:"reused"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw2, &out))
	require.True(t, out.Reused, "idempotent retry must return the reuse envelope")
	require.False(t, out.Changed, "idempotent retry must not report a change")
}

func TestClaimGateLinkCreateEvaluatesTargetAgainstItsOwnProject(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	src, err := env.DB.CreateProject(ctx, "src")
	require.NoError(t, err)
	subject, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: src.ID, Title: "subject", Author: "tester",
	})
	require.NoError(t, err)

	tgt, peer, _ := setupClaimGateProject(t, env, true)
	acquireClaimGateIssue(t, env, tgt, peer, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.IssuePathRef(src.ID, subject.ShortID, "links"), map[string]string{
			"actor":  "agent",
			"type":   "related",
			"to_ref": peer.UID,
		}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

func TestClaimGateDuplicateLinkCreateDoesNotRequirePeerClaim(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	_, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "links"), map[string]string{
		"actor":  "agent",
		"type":   "related",
		"to_ref": peer.ShortID,
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Changed bool      `json:"changed"`
		Event   *db.Event `json:"event"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.False(t, out.Changed)
	require.Nil(t, out.Event)
}

func TestClaimGateLinkDeleteAllowsUnclaimedPeer(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	link, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodDelete,
		daemontest.IssuePathRef(project.ID, issue.ShortID, "links/"+strconv.FormatInt(link.ID, 10))+"?actor=agent", nil, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateLinkDeleteDeniesOtherPeerClaimHolder(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	link, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, issue, "agent")
	acquireClaimGateIssue(t, env, project, peer, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodDelete,
		daemontest.IssuePathRef(project.ID, issue.ShortID, "links/"+strconv.FormatInt(link.ID, 10))+"?actor=agent", nil, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

func TestClaimGateLinkDeleteSkipsSoftDeletedPeerClaim(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	link, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), peer.ID, "tester", "")
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodDelete,
		daemontest.IssuePathRef(project.ID, issue.ShortID, "links/"+strconv.FormatInt(link.ID, 10))+"?actor=agent", nil, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateParentReplaceAllowsUnclaimedOldParent(t *testing.T) {
	env := testenv.New(t)
	project, child, oldParent := setupClaimGateProject(t, env, true)
	newParent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "new parent",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   oldParent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")
	acquireClaimGateIssue(t, env, project, newParent, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, child.ShortID, "links"), map[string]any{
		"actor":   "agent",
		"type":    "parent",
		"to_ref":  newParent.ShortID,
		"replace": true,
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateParentReplaceDeniesOtherOldParentClaimHolder(t *testing.T) {
	env := testenv.New(t)
	project, child, oldParent := setupClaimGateProject(t, env, true)
	newParent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "new parent",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   oldParent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")
	acquireClaimGateIssue(t, env, project, newParent, "agent")
	acquireClaimGateIssue(t, env, project, oldParent, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, child.ShortID, "links"), map[string]any{
		"actor":   "agent",
		"type":    "parent",
		"to_ref":  newParent.ShortID,
		"replace": true,
	}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

func TestClaimGateParentReplaceSkipsSoftDeletedOldParentClaim(t *testing.T) {
	env := testenv.New(t)
	project, child, oldParent := setupClaimGateProject(t, env, true)
	newParent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "new parent",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   oldParent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), oldParent.ID, "tester", "")
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")
	acquireClaimGateIssue(t, env, project, newParent, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, child.ShortID, "links"), map[string]any{
		"actor":   "agent",
		"type":    "parent",
		"to_ref":  newParent.ShortID,
		"replace": true,
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateEditLinksDeltaAllowsUnclaimedPeer(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, issue.ShortID, ""), map[string]any{
		"actor":       "agent",
		"links_delta": map[string]any{"add_related": []string{peer.ShortID}},
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateEditLinksDeltaDeniesOtherPeerClaimHolder(t *testing.T) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, true)
	acquireClaimGateIssue(t, env, project, issue, "agent")
	acquireClaimGateIssue(t, env, project, peer, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, issue.ShortID, ""), map[string]any{
		"actor":       "agent",
		"links_delta": map[string]any{"add_related": []string{peer.ShortID}},
	}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

func TestClaimGateEditLinksDeltaRemoveSkipsSoftDeletedPeerClaim(t *testing.T) {
	env := testenv.New(t)
	project, child, parent := setupClaimGateProject(t, env, true)
	_, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   parent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), parent.ID, "tester", "")
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, child.ShortID, ""), map[string]any{
		"actor":       "agent",
		"links_delta": map[string]any{"remove_parent": parent.ShortID},
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateEditLinksDeltaParentReplaceAllowsUnclaimedOldParent(t *testing.T) {
	env := testenv.New(t)
	project, child, oldParent := setupClaimGateProject(t, env, true)
	newParent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "new parent",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   oldParent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")
	acquireClaimGateIssue(t, env, project, newParent, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, child.ShortID, ""), map[string]any{
		"actor":       "agent",
		"links_delta": map[string]any{"set_parent": newParent.ShortID},
	}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateEditLinksDeltaParentReplaceDeniesOtherOldParentClaimHolder(t *testing.T) {
	env := testenv.New(t)
	project, child, oldParent := setupClaimGateProject(t, env, true)
	newParent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "new parent",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: child.ID,
		ToIssueID:   oldParent.ID,
		Type:        "parent",
		Author:      "tester",
	})
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, child, "agent")
	acquireClaimGateIssue(t, env, project, newParent, "agent")
	acquireClaimGateIssue(t, env, project, oldParent, "other")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, child.ShortID, ""), map[string]any{
		"actor":       "agent",
		"links_delta": map[string]any{"set_parent": newParent.ShortID},
	}, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
}

func TestClaimGateRestoreCanAcquireLeaseAfterSoftDelete(t *testing.T) {
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, true)
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
	require.NoError(t, err)
	acquireClaimGateIssue(t, env, project, issue, "agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/restore"),
		map[string]string{"actor": "agent"}, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimGateUsesResolvedTokenActorForFederatedMutation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, issue, _ := setupClaimGateProject(t, env, true)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: claimGatePrincipal(env, "alice"),
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		map[string]any{"actor": "bob", "title": "token actor should win"},
		map[string]string{"Authorization": "Bearer alice-token"})

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Events []struct {
			Actor string `json:"actor"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotEmpty(t, out.Events)
	require.Equal(t, "alice", out.Events[0].Actor)
}

func TestClaimGateCommentsCreateAndNonFederatedProjects(t *testing.T) {
	t.Run("comments bypass claim gate on federated project", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "comments"),
			map[string]string{"actor": "agent", "body": "comment without claim"}, nil)

		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	})

	t.Run("comments bypass other live holder on federated project", func(t *testing.T) {
		env, project, issue := setupClaimGateIssue(t, true)
		_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: claimGatePrincipal(env, "other"),
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "comments"),
			map[string]string{"actor": "agent", "body": "comment without claim"}, nil)

		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	})

	t.Run("issue create bypass on federated project", func(t *testing.T) {
		env := testenv.New(t)
		project := daemontest.CreateFederatedHubProject(t, env, "claim-gate-create")

		resp := envDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(project.ID)+"/issues",
			map[string]string{"actor": "agent", "title": "new issue without claim"}, nil)

		require.Equal(t, http.StatusOK, resp.StatusCode)
	})

	for _, tc := range []claimGateHTTPCase{
		{name: "EditTitle", build: claimGateEditTitleRequest},
		{name: "EditBody", build: claimGateEditBodyRequest},
		{name: "EditOwner", build: claimGateEditOwnerRequest},
		{name: "EditPriority", build: claimGateEditPriorityRequest},
		{name: "EditLinkDelta", build: claimGateEditLinkDeltaRequest},
		{name: "ClaimOwner", build: claimGateClaimOwnerRequest},
		{name: "Assign", build: claimGateAssignRequest},
		{name: "Unassign", build: claimGateUnassignRequest},
		{name: "PriorityAction", build: claimGatePriorityRequest},
		{name: "LabelAdd", build: claimGateLabelAddRequest},
		{name: "LabelRemove", build: claimGateLabelRemoveRequest},
		{name: "LabelSwap", build: claimGateLabelSwapRequest},
		{name: "Metadata", build: claimGateMetadataRequest},
		{name: "Close", build: claimGateCloseRequest},
		{name: "Reopen", build: claimGateReopenRequest},
		{name: "Delete", build: claimGateDeleteRequest},
		{name: "Restore", build: claimGateRestoreRequest},
		{name: "LinkCreate", build: claimGateLinkCreateRequest},
		{name: "LinkDelete", build: claimGateLinkDeleteRequest},
	} {
		t.Run("non-federated "+tc.name, func(t *testing.T) {
			env, req := tc.build(t, false)

			resp, raw := daemontest.EnvDoRaw(t, env, req.method, req.path, req.body, req.headers)

			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		})
	}
}

type claimGateHTTPCase struct {
	name  string
	build func(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest)
}

type claimGateHTTPRequest struct {
	method  string
	path    string
	body    any
	headers map[string]string
}

func setupClaimGateIssue(t *testing.T, federated bool) (*testenv.Env, db.Project, db.Issue) {
	t.Helper()
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, federated)
	return env, project, issue
}

func setupClaimGateProject(t *testing.T, env *testenv.Env, federated bool) (db.Project, db.Issue, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "claim-gate-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)
	peer, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
	}
	return project, issue, peer
}

func claimGatePrincipal(env *testenv.Env, actor string) db.ClaimPrincipal {
	return db.ClaimPrincipal{
		HolderInstanceUID: env.DB.InstanceUID(),
		Holder:            actor,
		ClientKind:        "",
	}
}

func acquireClaimGateIssue(t *testing.T, env *testenv.Env, project db.Project, issue db.Issue, actor string) {
	t.Helper()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: claimGatePrincipal(env, actor),
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
}

func claimGateEditTitleRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateEditTitleRequestFor(project, issue)
}

func claimGateEditTitleRequestFor(project db.Project, issue db.Issue) claimGateHTTPRequest {
	return claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		body:   map[string]any{"actor": "agent", "title": "updated title"},
	}
}

func claimGateEditBodyRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		body:   map[string]any{"actor": "agent", "body": "updated body"},
	}
}

func claimGateEditOwnerRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		body:   map[string]any{"actor": "agent", "owner": "owner-a"},
	}
}

func claimGateEditPriorityRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		body:   map[string]any{"actor": "agent", "set_priority": 1},
	}
}

func claimGateEditLinkDeltaRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, ""),
		body: map[string]any{
			"actor":       "agent",
			"links_delta": map[string]any{"add_related": []string{peer.ShortID}},
		},
	}
}

func claimGateAssignRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/assign"),
		body:   map[string]string{"actor": "agent", "owner": "owner-a"},
	}
}

func claimGateClaimOwnerRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/claim"),
		body:   map[string]string{"actor": "agent"},
	}
}

func claimGateUnassignRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, false)
	owner := "owner-a"
	_, _, _, err := env.DB.EditIssue(t.Context(), db.EditIssueParams{
		IssueID: issue.ID,
		Owner:   &owner,
		Actor:   "tester",
	})
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
		require.NoError(t, err)
	}
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/unassign"),
		body:   map[string]string{"actor": "agent"},
	}
}

func claimGatePriorityRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/priority"),
		body:   map[string]any{"actor": "agent", "priority": 2},
	}
}

func claimGateLabelAddRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "labels"),
		body:   map[string]string{"actor": "agent", "label": "area:db"},
	}
}

func claimGateLabelSwapRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPatch,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "labels"),
		body:   map[string]any{"actor": "agent", "add": []string{"area:db"}, "remove": []string{"area:ui"}},
	}
}

func claimGateLabelRemoveRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, false)
	_, _, err := env.DB.AddLabelAndEvent(t.Context(), issue.ID, db.LabelEventParams{
		EventType: "issue.labeled",
		Label:     "area:db",
		Actor:     "tester",
	})
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
		require.NoError(t, err)
	}
	return env, claimGateHTTPRequest{
		method: http.MethodDelete,
		path: daemontest.IssuePathRef(project.ID, issue.ShortID, "labels/"+url.PathEscape("area:db")) +
			"?actor=agent",
	}
}

func claimGateMetadataRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method:  http.MethodPost,
		path:    daemontest.IssuePathRef(project.ID, issue.ShortID, "metadata"),
		headers: map[string]string{"If-Match": `"rev-` + strconv.FormatInt(issue.Revision, 10) + `"`},
		body: map[string]any{
			"actor": "agent",
			"patch": map[string]jsontext.Value{"custom": jsontext.Value(`"value"`)},
		},
	}
}

func claimGateCloseRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/close"),
		body: map[string]any{
			"actor":   "agent",
			"reason":  "done",
			"message": "Closed after verifying the implementation and tests for this issue.",
			"evidence": []map[string]any{{
				"type": "commit",
				"sha":  "abc1234",
			}},
		},
	}
}

func claimGateReopenRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, false)
	_, _, _, err := env.DB.CloseIssue(t.Context(), issue.ID, "done", "tester", "", nil)
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
		require.NoError(t, err)
	}
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/reopen"),
		body:   map[string]string{"actor": "agent"},
	}
}

func claimGateDeleteRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env, project, issue := setupClaimGateIssue(t, federated)
	return env, claimGateHTTPRequest{
		method:  http.MethodPost,
		path:    daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/delete"),
		headers: map[string]string{"X-Kata-Confirm": "DELETE " + project.Name + "#" + issue.ShortID},
		body:    map[string]string{"actor": "agent"},
	}
}

func claimGateRestoreRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, _ := setupClaimGateProject(t, env, federated)
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
	require.NoError(t, err)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.UID, "actions/restore"),
		body:   map[string]string{"actor": "agent"},
	}
}

func claimGateLinkCreateRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, federated)
	return env, claimGateHTTPRequest{
		method: http.MethodPost,
		path:   daemontest.IssuePathRef(project.ID, issue.ShortID, "links"),
		body: map[string]string{
			"actor":  "agent",
			"type":   "related",
			"to_ref": peer.ShortID,
		},
	}
}

func claimGateLinkDeleteRequest(t *testing.T, federated bool) (*testenv.Env, claimGateHTTPRequest) {
	env := testenv.New(t)
	project, issue, peer := setupClaimGateProject(t, env, false)
	link, err := env.DB.CreateLink(t.Context(), db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)
	if federated {
		_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
		require.NoError(t, err)
	}
	return env, claimGateHTTPRequest{
		method: http.MethodDelete,
		path: daemontest.IssuePathRef(project.ID, issue.ShortID, "links/"+strconv.FormatInt(link.ID, 10)) +
			"?actor=agent",
	}
}
