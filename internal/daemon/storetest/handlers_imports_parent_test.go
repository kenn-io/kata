package storetest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
)

// importParentBackend is one daemon to drive the imports endpoint through,
// with its store for checking what the request left behind.
type importParentBackend struct {
	url     string
	client  *http.Client
	store   db.Storage
	project int64
}

func importParentBackends() map[string]func(*testing.T) importParentBackend {
	return map[string]func(*testing.T) importParentBackend{
		"sqlite": func(t *testing.T) importParentBackend {
			env := testenv.New(t)
			project := daemontest.CreateImportTestProject(t, env, "", "spoke-project")
			return importParentBackend{url: env.URL, client: env.HTTP, store: env.DB, project: project.ID}
		},
		"postgres": func(t *testing.T) importParentBackend {
			if testing.Short() {
				t.Skip("requires postgres")
			}
			ctx := t.Context()
			dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
			t.Cleanup(cleanup)
			store, err := pgstore.Open(ctx, dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			project, err := store.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			server := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
			t.Cleanup(func() { _ = server.Close() })
			httpServer := httptest.NewServer(server.Handler())
			t.Cleanup(httpServer.Close)
			return importParentBackend{url: httpServer.URL, client: httpServer.Client(), store: store, project: project.ID}
		},
	}
}

func (b importParentBackend) post(t *testing.T, path string, body any) (int, []byte) {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, b.url+path, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out
}

// importItems imports the given items and returns each external ID's issue.
func (b importParentBackend) importItems(t *testing.T, items ...map[string]any) map[string]db.Issue {
	t.Helper()
	status, body := b.post(t, daemontest.ImportEndpointPath(b.project), map[string]any{
		"actor": "agent-a", "source": "example-source", "items": items,
	})
	require.Equal(t, http.StatusOK, status, string(body))
	var out struct {
		Items []struct {
			ExternalID   string `json:"external_id"`
			IssueShortID string `json:"issue_short_id"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	issues := map[string]db.Issue{}
	for _, item := range out.Items {
		issue, err := b.store.IssueByShortID(t.Context(), b.project, item.IssueShortID, db.IncludeDeletedNo)
		require.NoError(t, err)
		issues[item.ExternalID] = issue
	}
	return issues
}

func (b importParentBackend) setParent(t *testing.T, child, parent db.Issue) {
	t.Helper()
	status, body := b.post(t,
		"/api/v1/projects/"+strconv.FormatInt(b.project, 10)+"/issues/"+child.ShortID+"/links",
		map[string]any{"actor": "user-a", "type": "parent", "to_ref": parent.ShortID})
	require.Equal(t, http.StatusOK, status, string(body))
}

// importParentItem is one source item. Links are reconciled only for a new
// item or one the source changed since the last import, so a re-import
// passes a later updatedAt, as a sync would after a change in the source.
// sourceChangedAt is a source edit made after the local parent edits above;
// an older source timestamp loses to the local edit and the item is skipped.
func sourceChangedAt() string {
	return time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
}

func importParentItem(externalID, title, parentExternalID, updatedAt string) map[string]any {
	item := daemontest.ImportEndpointItem(map[string]any{"external_id": externalID, "title": title, "updated_at": updatedAt})
	if parentExternalID != "" {
		item["links"] = []map[string]any{{"type": "parent", "target_external_id": parentExternalID}}
	}
	return item
}

// requireImportRefusedUnchanged posts an import and requires the given client
// error with nothing from the batch written: no new events, no new issue, no
// changed title, and no new parent link.
func (b importParentBackend) requireImportRefusedUnchanged(
	t *testing.T, wantStatus int, wantCode string, child, newParent db.Issue, items ...map[string]any,
) {
	t.Helper()
	ctx := t.Context()
	eventsBefore, err := b.store.MaxEventID(ctx)
	require.NoError(t, err)

	status, body := b.post(t, daemontest.ImportEndpointPath(b.project), map[string]any{
		"actor": "agent-a", "source": "example-source", "items": items,
	})
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	require.Equal(t, wantStatus, status, string(body))
	require.Equal(t, wantCode, envelope.Error.Code, string(body))

	eventsAfter, err := b.store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, eventsBefore, eventsAfter, "a refused import must not record events")
	after, err := b.store.IssueByID(ctx, child.ID)
	require.NoError(t, err)
	require.Equal(t, child.Title, after.Title, "a refused import must not update its other items")
	_, err = b.store.ImportMappingBySource(ctx, b.project, "example-source", "issue", "issue-new")
	require.ErrorIs(t, err, db.ErrNotFound, "a refused import must not create its other items")
	_, err = b.store.LinkByEndpoints(ctx, child.ID, newParent.ID, "parent")
	require.ErrorIs(t, err, db.ErrNotFound, "a refused import must not store the parent link")
}

// An import whose parent link would close a loop with a local parent link is
// refused as invalid input, the same answer POST /links gives, and writes
// nothing. SQLite used to store the loop; PostgreSQL answered with a 500.
func TestImportEndpoint_ParentCycleIsValidationAndWritesNothing(t *testing.T) {
	for name, open := range importParentBackends() {
		t.Run(name, func(t *testing.T) {
			b := open(t)
			issues := b.importItems(t,
				importParentItem("issue-a", "Issue A", "", "2026-05-01T10:00:00Z"),
				importParentItem("issue-c", "Issue C", "", "2026-05-01T10:00:00Z"))
			a, c := issues["issue-a"], issues["issue-c"]
			b.setParent(t, c, a) // locally: C is a child of A

			// The source now says A is a child of C, which would close C → A → C.
			b.requireImportRefusedUnchanged(t, http.StatusBadRequest, "validation", a, c,
				importParentItem("issue-a", "Issue A renamed", "issue-c", sourceChangedAt()),
				importParentItem("issue-new", "New issue", "", sourceChangedAt()))

			_, err := b.store.LinkByEndpoints(t.Context(), c.ID, a.ID, "parent")
			require.NoError(t, err, "the local parent link must survive")
		})
	}
}

// An import that gives an issue a second parent is refused as a conflict, the
// same answer POST /links gives without replace, and writes nothing. Both
// backends answered with a 500.
func TestImportEndpoint_ParentAlreadySetIsConflictAndWritesNothing(t *testing.T) {
	for name, open := range importParentBackends() {
		t.Run(name, func(t *testing.T) {
			b := open(t)
			issues := b.importItems(t,
				importParentItem("issue-a", "Issue A", "", "2026-05-01T10:00:00Z"),
				importParentItem("issue-c", "Issue C", "", "2026-05-01T10:00:00Z"),
				importParentItem("issue-d", "Issue D", "", "2026-05-01T10:00:00Z"))
			a, c, d := issues["issue-a"], issues["issue-c"], issues["issue-d"]
			b.setParent(t, a, d) // locally: A is a child of D

			b.requireImportRefusedUnchanged(t, http.StatusConflict, "parent_already_set", a, c,
				importParentItem("issue-a", "Issue A renamed", "issue-c", sourceChangedAt()),
				importParentItem("issue-new", "New issue", "", sourceChangedAt()))

			_, err := b.store.LinkByEndpoints(t.Context(), a.ID, d.ID, "parent")
			require.NoError(t, err, "the local parent link must survive")
		})
	}
}
