package issueapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestImportEndpoint_CreatesAndReimports(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Imported",
			"body":        "body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"labels":      []string{"source:beads", "beads-id:beads-1"},
			"comments": []map[string]any{{
				"external_id": "c1",
				"author":      "alice",
				"body":        "comment",
				"created_at":  "2026-05-01T10:01:00Z",
			}},
		}},
	}
	var out struct {
		Source   string   `json:"source"`
		Created  int      `json:"created"`
		Comments int      `json:"comments"`
		Errors   []string `json:"errors"`
		Items    []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &out)
	assert.Equal(t, "beads", out.Source)
	assert.Equal(t, 1, out.Created)
	assert.Equal(t, 1, out.Comments)
	assert.NotNil(t, out.Errors, "success response should emit errors: []")
	assert.Empty(t, out.Errors)
	require.Len(t, out.Items, 1)

	var second struct {
		Created   int `json:"created"`
		Unchanged int `json:"unchanged"`
		Comments  int `json:"comments"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &second)
	assert.Equal(t, 0, second.Created)
	assert.Equal(t, 1, second.Unchanged)
	assert.Equal(t, 0, second.Comments)

	issue, err := env.DB.IssueByShortID(t.Context(), pid, out.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	var commentCount int
	err = env.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM comments WHERE issue_id = ?`, issue.ID).Scan(&commentCount)
	require.NoError(t, err)
	assert.Equal(t, 1, commentCount, "reimport should not duplicate mapped comments")
}

func TestImportEndpoint_BroadcastsAndEnqueuesHookEvents(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	bcast := httpd.NewEventBroadcaster()
	h, pid := daemontest.BootstrapProject(t, daemontest.WithHooksSink(sink), daemontest.WithBroadcaster(bcast))
	ts := h.Ts.(*httptest.Server)
	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: pid})
	defer sub.Unsub()

	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Imported",
			"body":        "body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"comments": []map[string]any{{
				"external_id": "c1",
				"author":      "alice",
				"body":        "comment",
				"created_at":  "2026-05-01T10:01:00Z",
			}},
		}},
	}

	resp, bs := daemontest.PostJSON(t, ts, daemontest.ImportEndpointPath(pid), body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "import status: %s", string(bs))

	broadcastTypes := []string{
		daemontest.ReceiveMsg(t, sub.Ch, time.Second, "issue created broadcast").Event.Type,
		daemontest.ReceiveMsg(t, sub.Ch, time.Second, "comment broadcast").Event.Type,
	}
	assert.Equal(t, []string{"issue.created", "issue.commented"}, broadcastTypes)

	captured := sink.Snapshot()
	require.Len(t, captured, 2)
	hookTypes := []string{captured[0].Type, captured[1].Type}
	assert.Equal(t, broadcastTypes, hookTypes)
}

func TestImportEndpoint_SourceNewerUpdatesIssue(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Old title",
			"body":        "old body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	var first struct {
		Created int `json:"created"`
		Items   []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &first)
	require.Equal(t, 1, first.Created)
	require.Len(t, first.Items, 1)

	body["items"] = []map[string]any{{
		"external_id":   "beads-1",
		"title":         "New title",
		"body":          "new body",
		"author":        "alice",
		"status":        "closed",
		"closed_reason": "done",
		"created_at":    "2026-05-01T10:00:00Z",
		"updated_at":    "2026-05-01T11:00:00Z",
		"closed_at":     "2026-05-01T11:00:00Z",
	}}
	var second struct {
		Updated int `json:"updated"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &second)
	assert.Equal(t, 1, second.Updated)

	issue, err := env.DB.IssueByShortID(t.Context(), pid, first.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "New title", issue.Title)
	assert.Equal(t, "new body", issue.Body)
	assert.Equal(t, "closed", issue.Status)
	require.NotNil(t, issue.ClosedReason)
	assert.Equal(t, "done", *issue.ClosedReason)
}

func TestImportEndpoint_BeadsDependencyLinesKeepLocalBodyEdit(t *testing.T) {
	const footer = "description\n---\nImported from Beads\nbeads_updated_at: 2026-05-01T10:00:00Z\n"
	const dependency = "beads_external_dependency: external:other:api\n"
	for name, bodies := range map[string]struct {
		first, second string
	}{
		"added":   {first: footer, second: footer + dependency},
		"removed": {first: footer + dependency, second: footer},
	} {
		t.Run(name, func(t *testing.T) {
			env := testenv.New(t)
			pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
			item := daemontest.ImportEndpointItem(map[string]any{"external_id": "beads-1", "body": bodies.first})
			body := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{item}}
			daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &struct{}{})
			mapping, err := env.DB.ImportMappingBySource(t.Context(), pid, "beads", "issue", "beads-1")
			require.NoError(t, err)
			require.NotNil(t, mapping.IssueID)
			edited := "edited in Kata"
			_, _, _, err = env.DB.EditIssue(t.Context(), db.EditIssueParams{
				IssueID: *mapping.IssueID, Body: &edited, Actor: "tester",
			})
			require.NoError(t, err)

			item["body"] = bodies.second
			daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &struct{}{})
			issue, err := env.DB.IssueByID(t.Context(), *mapping.IssueID)
			require.NoError(t, err)
			assert.Equal(t, edited, issue.Body)

			newer := strings.Replace(bodies.second, "beads_updated_at: 2026-05-01T10", "beads_updated_at: 2099-05-01T10", 1)
			item["body"], item["updated_at"] = newer, "2099-05-01T10:00:00Z"
			daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &struct{}{})
			issue, err = env.DB.IssueByID(t.Context(), *mapping.IssueID)
			require.NoError(t, err)
			assert.Equal(t, newer, issue.Body, "a newer Beads version writes its dependency lines")
		})
	}
}

func TestImportEndpoint_ExternalRootContentOwnedReturnsNeutralConflict(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "", "example-project")
	initial := map[string]any{
		"actor":  "importer",
		"source": "example-import",
		"items": []map[string]any{daemontest.ImportEndpointItem(map[string]any{
			"external_id": "bound-root",
			"title":       "External root",
			"body":        "External body",
		})},
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), initial, &struct{}{})
	mapping, err := env.DB.ImportMappingBySource(
		t.Context(), project.ID, "example-import", "issue", "bound-root",
	)
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)
	issue, err := env.DB.IssueByID(t.Context(), *mapping.IssueID)
	require.NoError(t, err)
	_, _, err = env.DB.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "example-connector",
		ExternalRootKey: "opaque-root-key", ExternalAccountKey: "opaque-account-key",
		Actor: "tester", ReceiveCommentsAfter: time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	beforeEventID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	priority := int64(2)
	changed := map[string]any{
		"actor":  "importer",
		"source": "example-import",
		"items": []map[string]any{daemontest.ImportEndpointItem(map[string]any{
			"external_id": "bound-root",
			"title":       "Forbidden imported title",
			"body":        "Forbidden imported body",
			"priority":    priority,
			"updated_at":  "2026-05-01T11:00:00Z",
		})},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), changed, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "external_root_content_owned")
	assert.Contains(t, string(raw), "kata bridge unbind")
	assert.NotContains(t, string(raw), "example-connector")
	assert.NotContains(t, string(raw), "opaque-root-key")
	after, readErr := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, readErr)
	assert.Equal(t, issue.Title, after.Title)
	assert.Equal(t, issue.Body, after.Body)
	assert.Equal(t, issue.Priority, after.Priority)
	assert.Equal(t, issue.Revision, after.Revision)
	afterEventID, readErr := env.DB.MaxEventID(t.Context())
	require.NoError(t, readErr)
	assert.Equal(t, beforeEventID, afterEventID)
}

func TestImportEndpoint_FederatedExistingIssueAllowsUnclaimedUpdate(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	initial := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Old title",
			"body":        "old body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	var first struct {
		Items []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), initial, &first)
	require.Len(t, first.Items, 1)
	issue, err := env.DB.IssueByShortID(ctx, project.ID, first.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleHub,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	update := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "New title",
			"body":        "new body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T11:00:00Z",
		}},
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), update, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Updated int `json:"updated"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, 1, out.Updated)
	changed, err := env.DB.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "New title", changed.Title)
}

func TestImportEndpoint_FederatedExistingIssueDeniesOtherLeaseHolder(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	initial := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Old title",
			"body":        "old body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	var first struct {
		Items []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), initial, &first)
	require.Len(t, first.Items, 1)
	issue, err := env.DB.IssueByShortID(ctx, project.ID, first.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "editor", Body: "Local note"})
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleHub,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "other",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	update := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "New title",
			"body":        "new body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T11:00:00Z",
		}},
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), update, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	unchanged, err := env.DB.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "Old title", unchanged.Title)
}

func TestImportEndpoint_FederatedPublishedCloseDeniesOtherLeaseHolder(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Published", Author: "alice"})
	require.NoError(t, err)
	recorded := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	_, err = env.DB.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: "beads", ObjectType: "issue", ExternalID: "beads-1", IssueID: &issue.ID, SourceUpdatedAt: &recorded, SourceSnapshot: &db.SourceSnapshot{ClosedBeforeAttach: true}})
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: project.ID, IssueRef: issue.ShortID, Principal: db.ClaimPrincipal{HolderInstanceUID: env.DB.InstanceUID(), Holder: "other", ClientKind: "cli"}, ClaimKind: "hard", Now: time.Now().UTC()})
	require.NoError(t, err)
	closed := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{{
		"external_id": "beads-1", "title": "Published", "author": "alice", "status": "closed", "closed_reason": "done",
		"created_at": "2026-05-01T10:00:00Z", "updated_at": "2026-05-01T10:30:00Z", "closed_at": "2026-05-01T10:30:00Z",
	}}}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), closed, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	unchanged, err := env.DB.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", unchanged.Status)
}

func TestImportEndpoint_FederatedCommentOnlyImportBypassesOtherLeaseHolder(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	initial := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Imported",
			"body":        "body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	var first struct {
		Items []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), initial, &first)
	require.Len(t, first.Items, 1)
	issue, err := env.DB.IssueByShortID(ctx, project.ID, first.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "other",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	commentOnly := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Imported",
			"body":        "body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"comments": []map[string]any{{
				"external_id": "c1",
				"author":      "alice",
				"body":        "append-only note",
				"created_at":  "2026-05-01T10:01:00Z",
			}},
		}},
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), commentOnly, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Unchanged int `json:"unchanged"`
		Comments  int `json:"comments"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, 1, out.Unchanged)
	assert.Equal(t, 1, out.Comments)
}

func TestImportEndpoint_FederatedIdempotentReimportDoesNotRequireLease(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-1",
			"title":       "Imported",
			"body":        "body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"comments": []map[string]any{{
				"external_id": "c1",
				"author":      "alice",
				"body":        "comment",
				"created_at":  "2026-05-01T10:01:00Z",
			}},
		}},
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), body, &struct{}{})
	_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	var out struct {
		Unchanged int `json:"unchanged"`
		Comments  int `json:"comments"`
	}

	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), body, &out)

	assert.Equal(t, 1, out.Unchanged)
	assert.Equal(t, 0, out.Comments)
}

func TestImportEndpoint_FederatedNewIssueLinkTargetDoesNotRequireTargetLease(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	parent := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "parent",
			"title":       "Parent",
			"body":        "parent body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), parent, &struct{}{})
	_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	child := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "child",
			"title":       "Child",
			"body":        "child body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"links": []map[string]any{{
				"type":               "parent",
				"target_external_id": "parent",
			}},
		}},
	}
	var out struct {
		Created int `json:"created"`
		Links   int `json:"links"`
	}

	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), child, &out)

	assert.Equal(t, 1, out.Created)
	assert.Equal(t, 1, out.Links)
}

func TestImportEndpoint_FederatedImportLinkAddDeniesOtherPeerLeaseHolder(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	parent := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "parent",
			"title":       "Parent",
			"body":        "parent body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), parent, &struct{}{})
	parentMapping, err := env.DB.ImportMappingBySource(ctx, project.ID, "beads", "issue", "parent")
	require.NoError(t, err)
	require.NotNil(t, parentMapping.IssueID)
	parentIssue, err := env.DB.IssueByID(ctx, *parentMapping.IssueID)
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  parentIssue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "other",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	child := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "child",
			"title":       "Child",
			"body":        "child body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
			"links": []map[string]any{{
				"type":               "parent",
				"target_external_id": "parent",
			}},
		}},
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), child, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	_, err = env.DB.ImportMappingBySource(ctx, project.ID, "beads", "issue", "child")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestImportEndpoint_FederatedImportLinkRemovalDeniesOtherPeerLeaseHolder(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata")
	initial := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{
			{
				"external_id": "source",
				"title":       "Source",
				"body":        "source body",
				"author":      "alice",
				"status":      "open",
				"created_at":  "2026-05-01T10:00:00Z",
				"updated_at":  "2026-05-01T10:00:00Z",
				"links": []map[string]any{{
					"type":               "blocks",
					"target_external_id": "peer",
				}},
			},
			{
				"external_id": "peer",
				"title":       "Peer",
				"body":        "peer body",
				"author":      "alice",
				"status":      "open",
				"created_at":  "2026-05-01T10:00:00Z",
				"updated_at":  "2026-05-01T10:00:00Z",
			},
		},
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), initial, &struct{}{})
	sourceMapping, err := env.DB.ImportMappingBySource(ctx, project.ID, "beads", "issue", "source")
	require.NoError(t, err)
	require.NotNil(t, sourceMapping.IssueID)
	peerMapping, err := env.DB.ImportMappingBySource(ctx, project.ID, "beads", "issue", "peer")
	require.NoError(t, err)
	require.NotNil(t, peerMapping.IssueID)
	sourceIssue, err := env.DB.IssueByID(ctx, *sourceMapping.IssueID)
	require.NoError(t, err)
	peerIssue, err := env.DB.IssueByID(ctx, *peerMapping.IssueID)
	require.NoError(t, err)
	link, err := env.DB.LinkByEndpoints(ctx, sourceIssue.ID, peerIssue.ID, "blocks")
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  peerIssue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "other",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	updateWithoutLink := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "source",
			"title":       "Source without link",
			"body":        "source body",
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T11:00:00Z",
		}},
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(project.ID), updateWithoutLink, nil)

	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	_, err = env.DB.LinkByID(ctx, link.ID)
	assert.NoError(t, err)

	// A partial replay can't remove the link to the absent peer.
	replay := updateWithoutLink["items"].([]map[string]any)[0]
	replay["title"], replay["updated_at"] = "Source", "2026-05-01T10:00:00Z"
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(project.ID), updateWithoutLink, &struct{}{})
}

func TestImportEndpoint_PriorityRoundtrips(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{daemontest.ImportEndpointItem(map[string]any{
			"external_id": "beads-prio",
			"priority":    1,
		})},
	}
	var out struct {
		Items []struct {
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &out)
	require.Len(t, out.Items, 1)
	issue, err := env.DB.IssueByShortID(t.Context(), pid, out.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, issue.Priority)
	assert.Equal(t, int64(1), *issue.Priority)
}

func TestImportEndpoint_PriorityOutOfRangeIsValidation(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	body := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{daemontest.ImportEndpointItem(map[string]any{
			"external_id": "beads-bad-prio",
			"priority":    9,
		})},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), body, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
}

func TestImportEndpoint_RejectsBlankActor(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{name: "missing", body: map[string]any{"source": "beads", "items": []map[string]any{}}},
		{name: "blank", body: map[string]any{"actor": "   ", "source": "beads", "items": []map[string]any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), tc.body, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
			assert.Contains(t, string(body), "actor")
		})
	}
}

func TestImportEndpoint_InvalidImportMapsToValidation(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	for _, tc := range []struct {
		name string
		item map[string]any
	}{
		{
			name: "status",
			item: daemontest.ImportEndpointItem(map[string]any{"status": "bad"}),
		},
		{
			name: "label",
			item: daemontest.ImportEndpointItem(map[string]any{"labels": []string{"BadCase"}}),
		},
		{
			name: "empty closed reason",
			item: daemontest.ImportEndpointItem(map[string]any{
				"status":        "closed",
				"closed_reason": "",
				"closed_at":     "2026-05-01T10:00:00Z",
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), map[string]any{
				"actor":  "importer",
				"source": "beads",
				"items":  []map[string]any{tc.item},
			}, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		})
	}
}

// TestImportEndpoint_AcceptsLargeBody guards against regressing to huma's
// default 1 MiB MaxBodyBytes — large beads imports (a few hundred issues with
// comments) easily exceed 1 MiB, and the importer does all of bd export + per-
// issue bd comments before POSTing, so a 413 wastes minutes of upstream work.
func TestImportEndpoint_AcceptsLargeBody(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	// 1.5 MiB body field puts the serialized request comfortably above
	// huma's 1 MiB default but well under any reasonable per-endpoint cap.
	largeBody := strings.Repeat("x", 1500000)
	req := map[string]any{
		"actor":  "importer",
		"source": "beads",
		"items": []map[string]any{{
			"external_id": "beads-large",
			"title":       "Imported",
			"body":        largeBody,
			"author":      "alice",
			"status":      "open",
			"created_at":  "2026-05-01T10:00:00Z",
			"updated_at":  "2026-05-01T10:00:00Z",
		}},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), req, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"large import body rejected (status=%d body=%s)", resp.StatusCode, string(raw))
}

func claimImportIssue(t *testing.T, env *testenv.Env, pid, id int64) {
	t.Helper()
	issue, err := env.DB.IssueByID(t.Context(), id)
	require.NoError(t, err)
	daemontest.AcquireClaimGateIssue(t, env, db.Project{ID: pid}, issue, "other")
}

func postFederatedImport(t *testing.T, env *testenv.Env, pid int64, items ...map[string]any) {
	t.Helper()
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), map[string]any{
		"actor": "importer", "source": "beads", "items": items,
	}, &struct{}{})
}

func TestImportEndpoint_FederatedDeletedIssueAndLinkTarget(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
	_, err := env.DB.EnableProjectFederation(ctx, pid, "tester")
	require.NoError(t, err)
	parent := daemontest.ImportEndpointItem(map[string]any{"external_id": "parent", "title": "Parent"})
	postFederatedImport(t, env, pid, parent)
	mapping, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", "parent")
	require.NoError(t, err)
	claimImportIssue(t, env, pid, *mapping.IssueID)
	deleted, _, _, err := env.DB.SoftDeleteIssue(ctx, *mapping.IssueID, "other", "")
	require.NoError(t, err)
	parent["title"] = "Edited"
	parent["updated_at"] = deleted.UpdatedAt.Add(time.Hour).Format(time.RFC3339)
	stored := func() db.Issue {
		t.Helper()
		issue, err := env.DB.IssueByID(ctx, *mapping.IssueID)
		require.NoError(t, err)
		return issue
	}
	onlyHolderCanImport := func() {
		t.Helper()
		before := stored()
		edit := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{parent}}
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), edit, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
		assert.Equal(t, before, stored())
		edit["actor"] = "other"
		daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), edit, &struct{}{})
	}
	onlyHolderCanImport()
	assert.Equal(t, "Edited", stored().Title)
	// Corrections that keep the source timestamp.
	parent["title"] = "Corrected"
	onlyHolderCanImport()
	assert.Equal(t, "Corrected", stored().Title)
	created := stored().CreatedAt.Add(-time.Hour)
	parent["created_at"] = created.Format(time.RFC3339)
	onlyHolderCanImport()
	assert.Equal(t, created.Unix(), stored().CreatedAt.Unix())
	postFederatedImport(t, env, pid, parent) // unchanged
	postFederatedImport(t, env, pid, daemontest.ImportEndpointItem(map[string]any{
		"external_id": "child", "title": "Child",
		"links": []map[string]any{{"type": "parent", "target_external_id": "parent"}},
	}))
}

func TestImportEndpoint_FederatedDeletedSourceRespectsPeerClaim(t *testing.T) {
	for _, action := range []string{"add", "remove"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			pid := daemontest.CreateImportTestProject(t, env, "github.com/wesm/kata", "kata").ID
			source := daemontest.ImportEndpointItem(map[string]any{"external_id": "source"})
			peer := daemontest.ImportEndpointItem(map[string]any{"external_id": "peer"})
			links := []map[string]any{{"type": "blocks", "target_external_id": "peer"}}
			if action == "remove" {
				source["links"] = links
			}
			postFederatedImport(t, env, pid, source, peer)
			from, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", "source")
			require.NoError(t, err)
			to, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", "peer")
			require.NoError(t, err)
			deleted, _, _, err := env.DB.SoftDeleteIssue(ctx, *from.IssueID, "alice", "")
			require.NoError(t, err)
			_, err = env.DB.EnableProjectFederation(ctx, pid, "tester")
			require.NoError(t, err)
			claimImportIssue(t, env, pid, *to.IssueID)

			req := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{source}}
			source["updated_at"] = deleted.UpdatedAt.Add(time.Hour).Format(time.RFC3339)
			if action == "add" {
				source["links"] = links
			} else {
				delete(source, "links")
			}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), req, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
			_, err = env.DB.LinkByEndpoints(ctx, *from.IssueID, *to.IssueID, "blocks")
			if action == "add" {
				require.ErrorIs(t, err, db.ErrNotFound)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestImportEndpoint_InvalidDate(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "", "example-project").ID
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	item := daemontest.ImportEndpointItem(map[string]any{"external_id": "bad", "deadline_on": "tomorrow"})
	body := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{daemontest.ImportEndpointItem(map[string]any{"external_id": "good"}), item}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), body, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, string(raw), "deadline_on")
	assert.NotContains(t, string(raw), "unexpected property")
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after)
	_, err = env.DB.ImportMappingBySource(t.Context(), pid, "beads", "issue", "good")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestImportEndpoint_FederatedDateOnly(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "", "example-project").ID
	_, err := env.DB.EnableProjectFederation(ctx, pid, "tester")
	require.NoError(t, err)
	item := daemontest.ImportEndpointItem(map[string]any{"external_id": "task"})
	postFederatedImport(t, env, pid, item)
	mapping, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", "task")
	require.NoError(t, err)
	claimImportIssue(t, env, pid, *mapping.IssueID)
	item["scheduled_on"] = "2027-01-05T08:00:00Z"
	body := map[string]any{"actor": "importer", "source": "beads", "items": []map[string]any{item}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), body, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	body["actor"] = "other"
	daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &struct{}{})
	postFederatedImport(t, env, pid, item)
}

// Kata keeps a relation that the other issue still lists, so dropping it from one
// issue changes nothing that the holder of the other issue has claimed.
func TestImportEndpoint_FederatedKeptRelationNeedsNoPeerClaim(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	pid := daemontest.CreateImportTestProject(t, env, "github.com/example/project", "project").ID
	related := func(id string) []map[string]any {
		return []map[string]any{{"type": "related", "target_external_id": id}}
	}
	one := daemontest.ImportEndpointItem(map[string]any{"external_id": "one", "links": related("two")})
	two := daemontest.ImportEndpointItem(map[string]any{"external_id": "two", "links": related("one")})
	postFederatedImport(t, env, pid, one, two)
	mappings := map[string]int64{}
	for _, id := range []string{"one", "two"} {
		mapping, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", id)
		require.NoError(t, err)
		mappings[id] = *mapping.IssueID
	}
	_, err := env.DB.EnableProjectFederation(ctx, pid, "tester")
	require.NoError(t, err)
	claimImportIssue(t, env, pid, mappings["two"])

	delete(one, "links")
	issue, err := env.DB.IssueByID(ctx, mappings["one"])
	require.NoError(t, err)
	one["updated_at"] = issue.UpdatedAt.Add(time.Hour).Format(time.RFC3339)
	postFederatedImport(t, env, pid, one, two)
	_, err = env.DB.LinkByEndpoints(ctx, mappings["one"], mappings["two"], "related")
	require.NoError(t, err)
}

// Beads can add a dependency without changing either issue's version. The link
// still changes both issues, so a claim on either one stops the import.
func TestImportEndpoint_FederatedBeadsDependencyOnlyClaim(t *testing.T) {
	for _, tc := range []struct {
		name, claimed, waiting string
		blockerOnly            bool
	}{
		{"blocker", "base", "existing", false},
		{"waiting issue", "existing", "existing", false},
		{"blocker of a new issue", "base", "new", false},
		{"blocker imported alone", "base", "existing", true},
		{"waiting issue left out", "existing", "existing", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			pid := daemontest.CreateImportTestProject(t, env, "github.com/example/project", "project").ID
			_, err := env.DB.EnableProjectFederation(ctx, pid, "tester")
			require.NoError(t, err)
			base := daemontest.ImportEndpointItem(map[string]any{"external_id": "base"})
			existing := daemontest.ImportEndpointItem(map[string]any{"external_id": "existing"})
			items := []map[string]any{base, existing}
			postFederatedImport(t, env, pid, items...)
			mapping, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", tc.claimed)
			require.NoError(t, err)
			claimImportIssue(t, env, pid, *mapping.IssueID)

			base["links"] = []map[string]string{{"type": "blocks", "target_external_id": tc.waiting}}
			if tc.waiting == "new" {
				items = append(items, daemontest.ImportEndpointItem(map[string]any{"external_id": "new"}))
			}
			if tc.blockerOnly {
				items = items[:1]
			}
			body := map[string]any{"actor": "importer", "source": "beads", "items": items}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ImportEndpointPath(pid), body, nil)
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")

			// The holder can import it. Repeating or keeping a removed link then
			// changes nothing, so it needs no claim.
			body["actor"] = "other"
			var out struct {
				Links int `json:"links"`
			}
			daemontest.EnvPostJSON(t, env, daemontest.ImportEndpointPath(pid), body, &out)
			assert.Equal(t, 1, out.Links)
			postFederatedImport(t, env, pid, items...)
			from, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", "base")
			require.NoError(t, err)
			to, err := env.DB.ImportMappingBySource(ctx, pid, "beads", "issue", tc.waiting)
			require.NoError(t, err)
			link, err := env.DB.LinkByEndpoints(ctx, *from.IssueID, *to.IssueID, "blocks")
			require.NoError(t, err)
			require.NoError(t, env.DB.DeleteLinkByID(ctx, link.ID))
			postFederatedImport(t, env, pid, items...)
		})
	}
}
