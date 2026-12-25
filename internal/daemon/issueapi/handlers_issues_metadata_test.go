package issueapi_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// TestCreateIssue_AcceptsMetadata pins that the create body's metadata (opaque
// + reserved-valid keys) is validated and persisted.
func TestCreateIssue_AcceptsMetadata(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	var out struct {
		Issue db.Issue `json:"issue"`
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
		"actor": "tester",
		"title": "with metadata",
		"metadata": map[string]jsontext.Value{
			"work.branch":  jsontext.Value(`"feature/x"`),
			"scheduled_on": jsontext.Value(`"2026-01-02"`),
		},
	}, &out)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	got, err := env.DB.IssueByID(t.Context(), out.Issue.ID)
	require.NoError(t, err)
	var m map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(got.Metadata), &m))
	assert.JSONEq(t, `"feature/x"`, string(m["work.branch"]))
	assert.JSONEq(t, `"2026-01-02"`, string(m["scheduled_on"]))
}

// TestCreateIssue_RejectsInvalidReservedMetadata pins the 400
// invalid_metadata_value error shape (same as the patch endpoint).
func TestCreateIssue_RejectsInvalidReservedMetadata(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
		"actor": "tester",
		"title": "bad reserved",
		"metadata": map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"not-a-date"`),
		},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "invalid_metadata_value")
}

// TestCreateIssue_RejectsNullMetadata pins that a JSON null value at creation
// is a 400 invalid_metadata_value (nothing to clear).
func TestCreateIssue_RejectsNullMetadata(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
		"actor": "tester",
		"title": "null value",
		"metadata": map[string]jsontext.Value{
			"work.branch": jsontext.Value(`null`),
		},
	}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "invalid_metadata_value")
}

// TestCreateIssue_IdempotencyFoldsMetadata pins that create-time metadata is
// part of the idempotency fingerprint now that create persists it:
//   - same key + same metadata → reuse (no new issue).
//   - same key + different metadata → 409 idempotency_mismatch.
//   - same key + no metadata on either request → reuse (unchanged from before
//     metadata joined the fingerprint).
func TestCreateIssue_IdempotencyFoldsMetadata(t *testing.T) {
	post := func(t *testing.T, env *testenv.Env, projectID int64, key string, body map[string]any) (*http.Response, []byte) {
		return daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", body,
			map[string]string{"Idempotency-Key": key})
	}

	t.Run("same_metadata_reuses", func(t *testing.T) {
		env := testenv.New(t)
		projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
		body := map[string]any{
			"actor": "tester",
			"title": "idem",
			"metadata": map[string]jsontext.Value{
				"work.branch": jsontext.Value(`"feature/x"`),
			},
		}
		var out1 struct {
			Issue db.Issue `json:"issue"`
		}
		resp1, bs1 := post(t, env, projectID, "k1", body)
		require.Equalf(t, http.StatusOK, resp1.StatusCode, "body: %s", string(bs1))
		require.NoError(t, json.Unmarshal(bs1, &out1))

		var out2 struct {
			Issue  db.Issue `json:"issue"`
			Reused bool     `json:"reused"`
		}
		resp2, bs2 := post(t, env, projectID, "k1", body)
		require.Equalf(t, http.StatusOK, resp2.StatusCode, "body: %s", string(bs2))
		require.NoError(t, json.Unmarshal(bs2, &out2))
		assert.True(t, out2.Reused, "identical metadata must reuse the original issue")
		assert.Equal(t, out1.Issue.ID, out2.Issue.ID)
	})

	t.Run("different_metadata_conflicts", func(t *testing.T) {
		env := testenv.New(t)
		projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
		first := map[string]any{
			"actor": "tester",
			"title": "idem",
			"metadata": map[string]jsontext.Value{
				"work.branch": jsontext.Value(`"original"`),
			},
		}
		resp1, bs1 := post(t, env, projectID, "k1", first)
		require.Equalf(t, http.StatusOK, resp1.StatusCode, "body: %s", string(bs1))

		replay := map[string]any{
			"actor": "tester",
			"title": "idem",
			"metadata": map[string]jsontext.Value{
				"work.branch": jsontext.Value(`"changed"`),
			},
		}
		resp2, bs2 := post(t, env, projectID, "k1", replay)
		daemontest.AssertAPIError(t, resp2.StatusCode, bs2, http.StatusConflict, "idempotency_mismatch")
	})

	t.Run("no_metadata_reuses", func(t *testing.T) {
		env := testenv.New(t)
		projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
		body := map[string]any{
			"actor": "tester",
			"title": "idem",
		}
		var out1 struct {
			Issue db.Issue `json:"issue"`
		}
		resp1, bs1 := post(t, env, projectID, "k1", body)
		require.Equalf(t, http.StatusOK, resp1.StatusCode, "body: %s", string(bs1))
		require.NoError(t, json.Unmarshal(bs1, &out1))

		var out2 struct {
			Issue  db.Issue `json:"issue"`
			Reused bool     `json:"reused"`
		}
		resp2, bs2 := post(t, env, projectID, "k1", body)
		require.Equalf(t, http.StatusOK, resp2.StatusCode, "body: %s", string(bs2))
		require.NoError(t, json.Unmarshal(bs2, &out2))
		assert.True(t, out2.Reused, "metadata-free replay must still reuse")
		assert.Equal(t, out1.Issue.ID, out2.Issue.ID)
	})
}

// TestListIssues_MetaQueryFilters pins the meta query param on the per-project
// list endpoint (presence and equality forms).
func TestListIssues_MetaQueryFilters(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	mk := func(title, attention string) string {
		var out struct {
			Issue db.Issue `json:"issue"`
		}
		resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
			"actor": "tester",
			"title": title,
			"metadata": map[string]jsontext.Value{
				"work.attention": jsontext.Value(`"` + attention + `"`),
			},
		}, &out)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return out.Issue.ShortID
	}
	stuck := mk("stuck one", "stuck")
	_ = mk("ok one", "ok")

	// Equality form.
	var eqOut struct {
		Issues []struct {
			ShortID string `json:"short_id"`
		} `json:"issues"`
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodGet,
		daemontest.ProjectPath(projectID)+"/issues?meta=work.attention=stuck", nil, &eqOut)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, eqOut.Issues, 1)
	assert.Equal(t, stuck, eqOut.Issues[0].ShortID)

	// Presence form matches both.
	var presOut struct {
		Issues []struct {
			ShortID string `json:"short_id"`
		} `json:"issues"`
	}
	resp = daemontest.EnvDoJSON(t, env, http.MethodGet,
		daemontest.ProjectPath(projectID)+"/issues?meta=work.attention", nil, &presOut)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Len(t, presOut.Issues, 2)
}

// assertListIssuesProjection creates one issue with body and three metadata keys,
// checks the projected list query on both list routes, and verifies the unprojected
// full query still returns the original body and all metadata.
func assertListIssuesProjection(
	t *testing.T,
	query string,
	fullQuery string,
	wantMeta map[string]jsontext.Value,
	checkRaw func(t *testing.T, path string, row map[string]jsontext.Value),
) {
	t.Helper()
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	fullMeta := map[string]jsontext.Value{
		"work.attention": jsontext.Value(`"stuck"`),
		"scheduled_on":   jsontext.Value(`"2026-12-25"`),
		"other.key":      jsontext.Value(`{"large":"value"}`),
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
		"actor": "tester", "title": "projection one", "body": "a long body",
		"metadata": fullMeta,
	}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	type row struct {
		Body     string                    `json:"body"`
		Metadata map[string]jsontext.Value `json:"metadata"`
	}
	for _, path := range []string{daemontest.ProjectPath(projectID) + "/issues?sort=created&", "/api/v1/issues?"} {
		resp, bs := daemontest.EnvGetRaw(t, env, path+query)
		require.Equal(t, http.StatusOK, resp.StatusCode, path)

		var projected struct {
			Issues []row `json:"issues"`
		}
		require.NoError(t, json.Unmarshal(bs, &projected), path)
		require.Len(t, projected.Issues, 1, path)
		assert.Empty(t, projected.Issues[0].Body, path)
		assert.Equal(t, wantMeta, projected.Issues[0].Metadata, path)

		if checkRaw != nil {
			var raw struct {
				Issues []map[string]jsontext.Value `json:"issues"`
			}
			require.NoError(t, json.Unmarshal(bs, &raw), path)
			require.Len(t, raw.Issues, 1, path)
			checkRaw(t, path, raw.Issues[0])
		}

		var full struct {
			Issues []row `json:"issues"`
		}
		resp = daemontest.EnvDoJSON(t, env, http.MethodGet, path+fullQuery, nil, &full)
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		require.Len(t, full.Issues, 1, path)
		assert.Equal(t, "a long body", full.Issues[0].Body, path)
		assert.Equal(t, fullMeta, full.Issues[0].Metadata, path)
	}
}

// A compact list leaves out bodies and every metadata key the filters do not
// name, on both list routes. Without compact the rows are unchanged.
func TestListIssues_CompactRowsCarryOnlyFilteredMetadata(t *testing.T) {
	assertListIssuesProjection(
		t,
		"meta=work.attention&compact=true",
		"meta=work.attention",
		map[string]jsontext.Value{"work.attention": jsontext.Value(`"stuck"`)},
		nil,
	)
}

// omit_body=true returns "body":"" on both list routes, keeping all metadata
// intact. Without omit_body the rows are unchanged.
func TestListIssues_OmitBodyKeepsMetadata(t *testing.T) {
	assertListIssuesProjection(
		t,
		"omit_body=true",
		"",
		map[string]jsontext.Value{
			"work.attention": jsontext.Value(`"stuck"`),
			"scheduled_on":   jsontext.Value(`"2026-12-25"`),
			"other.key":      jsontext.Value(`{"large":"value"}`),
		},
		func(t *testing.T, path string, row map[string]jsontext.Value) {
			t.Helper()
			rawBody, ok := row["body"]
			require.True(t, ok, "raw JSON must contain body key: %s", path)
			assert.Equal(t, `""`, string(rawBody), path)
		},
	)
}

// A compact row too large to send whole keeps only its identity and status,
// so a page of compact rows stays small and its cursor still moves on.
func TestListIssues_CompactOversizedRowKeepsOnlyIdentity(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	var created struct {
		Issue db.Issue `json:"issue"`
	}
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.ProjectPath(projectID)+"/issues", map[string]any{
		"actor": "tester", "title": strings.Repeat("t", 80<<10),
		"metadata": map[string]jsontext.Value{"work.attention": jsontext.Value(`"stuck"`)},
	}, &created)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	for _, path := range []string{daemontest.ProjectPath(projectID) + "/issues?sort=created&", "/api/v1/issues?"} {
		var page struct {
			Issues []map[string]jsontext.Value `json:"issues"`
		}
		resp = daemontest.EnvDoJSON(t, env, http.MethodGet, path+"meta=work.attention&compact=true", nil, &page)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, page.Issues, 1, path)
		row := page.Issues[0]
		assert.JSONEq(t, `true`, string(row["oversized"]), path)
		assert.JSONEq(t, `"`+created.Issue.UID+`"`, string(row["uid"]), path)
		assert.JSONEq(t, `""`, string(row["title"]), path)
		assert.Less(t, len(row["metadata"]), 16, path)
	}
}

// TestListIssues_MetaEmptyKeyRejected pins that a meta param with an empty key
// is a validation error.
func TestListIssues_MetaEmptyKeyRejected(t *testing.T) {
	env := testenv.New(t)
	projectID := daemontest.MakeProject(t, env, "github.com/test/a", "a")

	resp, bs := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(projectID)+"/issues?meta==value")
	daemontest.AssertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
}
