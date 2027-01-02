package testenv

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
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
	server := NewServer(httpd.Config{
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

// CheckShowIssueLinkStatements checks that showing an issue costs the same
// number of statements however many links (blocks, related, parent/child, and
// cross-project) it carries, for owner, project member, and issue-scoped tokens.
func CheckShowIssueLinkStatements(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	otherProject, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	create := func(projectID int64, title string) db.Issue {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Author: "tester",
		})
		require.NoError(t, createErr)
		return issue
	}
	link := func(from, to db.Issue, kind string) {
		_, linkErr := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: from.ID, ToIssueID: to.ID, Type: kind, Author: "tester",
		})
		require.NoError(t, linkErr)
	}

	subject := create(project.ID, "Subject")
	// Out-of-scope peer in the same project to verify scoped tokens omit it
	// without issuing extra queries for hidden endpoints.
	hidden := create(project.ID, "Hidden peer")
	link(subject, hidden, "related")

	addBatch := func() {
		child := create(project.ID, "Child")
		blocked := create(project.ID, "Blocked")
		related := create(otherProject.ID, "Cross-project related")
		link(child, subject, "parent")
		link(subject, blocked, "blocks")
		link(blocked, subject, "parent")
		link(subject, related, "related")
	}

	const ownerToken, memberToken, scopedToken = "show-owner-token", "show-member-token", "show-scoped-token" //nolint:gosec // G101: test-only bearer tokens.
	expires := time.Now().UTC().Add(time.Hour)
	for _, params := range []db.CreateAPITokenParams{
		{PlaintextToken: memberToken, Actor: "member", AdminActor: "admin"},
		{PlaintextToken: scopedToken, Actor: "worker", AdminActor: "admin", ExpiresAt: &expires, Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: subject.UID,
		}},
	} {
		_, _, err = store.CreateAPIToken(ctx, params)
		require.NoError(t, err)
	}
	server := NewServer(httpd.Config{
		DB: store, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: ownerToken, RequireTokenIdentity: true},
	})
	t.Cleanup(func() { _ = server.Close() })

	showPath := fmt.Sprintf("/api/v1/projects/%d/issues/%s", project.ID, subject.ShortID)
	statements := func(token string) (int64, string) {
		var counter sqlcount.Counter
		request := httptest.NewRequestWithContext(counter.Context(ctx), http.MethodGet, showPath, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		return counter.Count(), recorder.Body.String()
	}

	addBatch()
	tokens := []string{ownerToken, memberToken, scopedToken}
	few := map[string]int64{}
	for _, token := range tokens {
		// Warm caches on the first request.
		statements(token)
		count, body := statements(token)
		require.Positive(t, count)
		require.Contains(t, body, `"links"`)
		if token == scopedToken {
			require.NotContains(t, body, hidden.UID)
		} else {
			require.Contains(t, body, hidden.UID)
		}
		few[token] = count
	}

	for range 5 {
		addBatch()
	}
	for _, token := range tokens {
		count, body := statements(token)
		require.Equal(t, few[token], count, "show %s as %s", showPath, token)
		if token == scopedToken {
			require.NotContains(t, body, hidden.UID)
		}
	}
}
