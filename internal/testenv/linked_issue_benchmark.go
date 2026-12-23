package testenv

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

const (
	linkedIssueProjects    = 5
	linkedIssueCount       = 1000
	linkedIssueOwnerToken  = "linked-issue-owner-token"  //nolint:gosec // G101: test-only bearer token.
	linkedIssueMemberToken = "linked-issue-member-token" //nolint:gosec // G101: test-only bearer token.
)

// BenchmarkLinkedIssues measures list and ready through the daemon HTTP
// handler on a store whose issues are densely linked, for the daemon owner and
// for a project member, whose access is checked for every linked issue. store
// must count statements run under a sqlcount.Counter context; each
// sub-benchmark reports them as stmts/op. afterSeed runs once the issues and
// links exist, so that a backend can collect table statistics.
func BenchmarkLinkedIssues(b *testing.B, store db.Storage, afterSeed func()) {
	ctx := b.Context()
	project := seedLinkedIssues(b, store)
	_, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: linkedIssueMemberToken, Actor: "member", AdminActor: "admin",
	})
	require.NoError(b, err)
	afterSeed()
	server := daemon.NewServer(httpd.Config{
		DB: store, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: linkedIssueOwnerToken, RequireTokenIdentity: true},
	})
	b.Cleanup(func() { _ = server.Close() })

	for _, read := range []struct{ name, path string }{
		{"list/all_projects", "/api/v1/issues?status=open"},
		{"list/one_project", fmt.Sprintf("/api/v1/projects/%d/issues?status=open", project.ID)},
		{"ready/all_projects", "/api/v1/ready"},
		{"ready/one_project", fmt.Sprintf("/api/v1/projects/%d/ready", project.ID)},
	} {
		for _, caller := range []struct{ name, token string }{
			{"owner", linkedIssueOwnerToken},
			{"member", linkedIssueMemberToken},
		} {
			b.Run(read.name+"/"+caller.name, func(b *testing.B) {
				var counter sqlcount.Counter
				request := httptest.NewRequestWithContext(counter.Context(b.Context()), http.MethodGet, read.path, nil)
				request.Header.Set("Authorization", "Bearer "+caller.token)
				get := func() {
					recorder := httptest.NewRecorder()
					server.Handler().ServeHTTP(recorder, request)
					if recorder.Code != http.StatusOK {
						b.Fatalf("%s: status %d: %s", read.path, recorder.Code, recorder.Body.String())
					}
				}
				// The first request may also load caches.
				get()
				counter.Reset()
				for b.Loop() {
					get()
				}
				b.ReportMetric(float64(counter.Count())/float64(b.N), "stmts/op")
			})
		}
	}
}

// seedLinkedIssues creates families of ten issues spread over the projects and
// returns the first project. Nine issues of a family are children of the
// tenth, four pairs block each other, and each issue is related to its
// counterpart in the next family.
func seedLinkedIssues(b *testing.B, store db.Storage) db.Project {
	b.Helper()
	ctx := b.Context()
	const family = 10
	projects := make([]db.Project, linkedIssueProjects)
	for i := range projects {
		project, err := store.CreateProject(ctx, fmt.Sprintf("example-project-%d", i))
		require.NoError(b, err)
		projects[i] = project
	}
	body := strings.Repeat("example body text ", 114) // about 2 KB
	issues := make([]db.Issue, linkedIssueCount)
	for i := range issues {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projects[(i/family)%len(projects)].ID, Title: fmt.Sprintf("Issue %d", i), Body: body, Author: "tester",
		})
		require.NoError(b, err)
		issues[i] = issue
	}
	link := func(from, to int, kind string) {
		_, err := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: issues[from].ID, ToIssueID: issues[to].ID, Type: kind, Author: "tester",
		})
		require.NoError(b, err)
	}
	for i := range issues {
		member := i % family
		if member != 0 {
			link(i, i-member, "parent")
		}
		if i+family < len(issues) {
			link(i, i+family, "related")
		}
		if member%2 == 1 && member != family-1 {
			link(i, i+1, "blocks")
		}
	}
	return projects[0]
}
