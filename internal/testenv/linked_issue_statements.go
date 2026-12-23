package testenv

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

// CheckLinkedIssueStatements checks that listing issues costs the same number
// of statements however many linked issues and parents the page holds, for the
// daemon owner, a project member and an issue-scoped token. store must count
// statements run under a sqlcount.Counter context.
func CheckLinkedIssueStatements(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
		require.NoError(t, createErr)
		return issue
	}
	link := func(from, to db.Issue, kind string) {
		_, linkErr := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: kind, Author: "tester"})
		require.NoError(t, linkErr)
	}
	root := create("Root")
	// Each family adds a parent with a child, a related pair and a blocker.
	family := func() {
		parent, child, blocked := create("Parent"), create("Child"), create("Blocked")
		link(parent, root, "parent")
		link(child, parent, "parent")
		link(blocked, parent, "parent")
		link(child, blocked, "blocks")
		link(parent, blocked, "related")
	}

	const ownerToken, memberToken, scopedToken = "owner-test-token", "member-test-token", "scoped-test-token" //nolint:gosec // G101: test-only bearer tokens.
	expires := time.Now().UTC().Add(time.Hour)
	for _, params := range []db.CreateAPITokenParams{
		{PlaintextToken: memberToken, Actor: "member", AdminActor: "admin"},
		{PlaintextToken: scopedToken, Actor: "worker", AdminActor: "admin", ExpiresAt: &expires, Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		}},
	} {
		_, _, err = store.CreateAPIToken(ctx, params)
		require.NoError(t, err)
	}
	server := daemon.NewServer(httpd.Config{
		DB: store, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: ownerToken, RequireTokenIdentity: true},
	})
	t.Cleanup(func() { _ = server.Close() })
	statements := func(path, token string) int64 {
		var counter sqlcount.Counter
		request := httptest.NewRequestWithContext(counter.Context(ctx), http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `"child_counts"`)
		return counter.Count()
	}
	type read struct{ path, token string }
	var reads []read
	for _, path := range []string{"/api/v1/issues", "/api/v1/ready"} {
		for _, token := range []string{ownerToken, memberToken, scopedToken} {
			reads = append(reads, read{path, token})
		}
	}

	family()
	few := map[read]int64{}
	for _, r := range reads {
		// The first request on a store may also load caches.
		statements(r.path, r.token)
		few[r] = statements(r.path, r.token)
		require.Positive(t, few[r])
	}
	for range 3 {
		family()
	}
	for _, r := range reads {
		require.Equal(t, few[r], statements(r.path, r.token), "%s as %s", r.path, r.token)
	}
}
