package endtoend

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Operators run the checks under "Prove the boundary" in the sandbox worker
// guide before they start a fleet. Two workers under one parent must get the
// results and error codes that the guide lists.
func TestSandboxWorkersStayIsolated(t *testing.T) {
	const bootstrap = "bootstrap-token"
	env := testenv.New(t, testenv.WithAuthToken(bootstrap), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	seed := func(title string, links ...db.InitialLink) db.Issue {
		t.Helper()
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "coordinator", Links: links})
		require.NoError(t, err)
		return issue
	}
	ref := func(issue db.Issue) string { return project.Name + "#" + issue.ShortID }

	runJSON := func(token string, dst any, args ...string) {
		t.Helper()
		t.Setenv("KATA_AUTH_TOKEN", token)
		out := realdaemon.RequireCmdOutput(t, env, append(args, "--json")...)
		require.NoError(t, json.Unmarshal([]byte(out), dst))
	}
	denied := func(token, code string, args ...string) {
		t.Helper()
		t.Setenv("KATA_AUTH_TOKEN", token)
		_, err := realdaemon.RunCmdOutput(t, env, args...)
		var ce *cli.Error
		require.ErrorAs(t, err, &ce)
		require.Equal(t, code, ce.Code)
	}
	read := func(token string, issue db.Issue) {
		t.Helper()
		var shown clitest.IssueResponse
		runJSON(token, &shown, "show", ref(issue))
		require.Equal(t, issue.UID, shown.Issue.UID)
	}
	search := func(token, word string) []clitest.IssueResponse {
		t.Helper()
		var found struct {
			Results []clitest.IssueResponse `json:"results"`
		}
		runJSON(token, &found, "search", word, "--project", project.Name)
		return found.Results
	}
	type tokenJSON struct {
		ID        int64      `json:"id"`
		Actor     string     `json:"actor"`
		Name      string     `json:"name"`
		ExpiresAt *time.Time `json:"expires_at"`
		Scope     struct {
			ProjectUID   string `json:"project_uid"`
			RootIssueUID string `json:"root_issue_uid"`
		} `json:"scope"`
	}
	mint := func(root db.Issue, actor, name string) (int64, string) {
		t.Helper()
		path := clitest.PrivateTokenFilePath(t)
		var created struct {
			Token tokenJSON `json:"token"`
		}
		runJSON(bootstrap, &created, "tokens", "create", "--issue", ref(root),
			"--actor", actor, "--name", name, "--expires-in", "4h", "--token-file", path)
		// The guide compares these fields before it delivers the token.
		require.Equal(t, actor, created.Token.Actor)
		require.Equal(t, project.UID, created.Token.Scope.ProjectUID)
		require.Equal(t, root.UID, created.Token.Scope.RootIssueUID)
		require.NotNil(t, created.Token.ExpiresAt)
		secret, err := os.ReadFile(path) //nolint:gosec // Test-owned token file.
		require.NoError(t, err)
		return created.Token.ID, strings.TrimSpace(string(secret))
	}

	parent := db.InitialLink{Type: "parent", ToNumber: seed("Batch").ID}
	a, b := seed("alphacase", parent), seed("betacase", parent)
	tokenAID, tokenA := mint(a, "case-a", "case-a-g1")
	tokenBID, tokenB := mint(b, "case-b", "case-b-g1")

	// After a lost response, the guide finds the token by actor and name.
	var listed struct {
		Tokens []tokenJSON `json:"tokens"`
	}
	runJSON(bootstrap, &listed, "tokens", "list")
	found := map[string]int64{}
	for _, token := range listed.Tokens {
		found[token.Actor+" "+token.Name] = token.ID
	}
	require.Equal(t, map[string]int64{"case-a case-a-g1": tokenAID, "case-b case-b-g1": tokenBID}, found)

	for _, worker := range []struct {
		token, actor string
		own, other   db.Issue
	}{
		{tokenA, "case-a", a, b},
		{tokenB, "case-b", b, a},
	} {
		read(worker.token, worker.own)
		var child struct {
			Issue struct {
				Author string `json:"author"`
			} `json:"issue"`
		}
		runJSON(worker.token, &child, "create", "Test result", "--project", project.Name, "--parent", ref(worker.own))
		require.Equal(t, worker.actor, child.Issue.Author)
		denied(worker.token, "issue_not_found", "show", ref(worker.other))
		require.Len(t, search(worker.token, worker.own.Title), 1)
		require.Empty(t, search(worker.token, worker.other.Title))
		denied(worker.token, "scoped_operation_forbidden", "tokens", "list")
	}

	var revoked json.RawMessage
	runJSON(bootstrap, &revoked, "tokens", "revoke", strconv.FormatInt(tokenAID, 10))
	denied(tokenA, "token_invalid", "show", ref(a))
	read(tokenB, b)

	shortID, short := mint(a, "case-a", "case-a-g2")
	read(short, a)
	_, err = env.DB.ExecContext(ctx, "UPDATE api_tokens SET expires_at = ? WHERE id = ?", "2000-01-01T00:00:00.000Z", shortID)
	require.NoError(t, err)
	denied(short, "token_invalid", "show", ref(a))
}
