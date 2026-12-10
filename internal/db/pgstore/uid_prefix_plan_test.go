package pgstore_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

var (
	uidPrefixLowerBoundRe = regexp.MustCompile(`uid (?:~>=~|>=) `)
	uidPrefixUpperBoundRe = regexp.MustCompile(`uid (?:~<~|<) `)
)

// IssueUIDPrefixMatch must use bounded prefix index scans across all project
// authorization scopes under both custom and cached generic plans, without
// scanning unrelated or hidden issues. Case sensitivity and byte-order sorting
// stay consistent regardless of database locale.
func TestIssueUIDPrefixPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()

	store, dsn := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, conformanceConfig())

	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	second, err := store.CreateProject(ctx, "second-project")
	require.NoError(t, err)
	hidden, err := store.CreateProject(ctx, "hidden-project")
	require.NoError(t, err)

	const batchSize = 300
	seedBatch := func(offset int, prefix string, evenProject, oddProject int64) {
		_, err := store.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,author)
SELECT $2||lpad(x::text,22,'0'),lpad(x::text,6,'0'),CASE x%2 WHEN 0 THEN $3::bigint ELSE $4::bigint END,'Unrelated issue','agent'
FROM generate_series(1+$5::integer,$1+$5::integer) n(x)`, batchSize, prefix, evenProject, oddProject, offset)
		require.NoError(t, err)
	}
	seedBatch(batchSize, "01M4", project.ID, project.ID)
	seedBatch(0, "01ZZ", second.ID, project.ID)
	seedBatch(0, "01ZY", hidden.ID, hidden.ID)

	for _, params := range []db.CreateIssueParams{
		{ProjectID: hidden.ID, UID: "01ZQ0000000000000000000001", Title: "Hidden issue", Author: "agent"},
		{ProjectID: project.ID, UID: "01ZX0000000000000000000002", Title: "Matching issue", Author: "agent"},
		{ProjectID: second.ID, UID: "01ZX0000000000000000000001", Title: "Other matching issue", Author: "agent"},
		{ProjectID: project.ID, UID: "01ZY9999999999999999999999", Title: "Visible after hidden matches", Author: "agent"},
		{ProjectID: second.ID, UID: "01ZY9999999999999999999998", Title: "Other visible after hidden matches", Author: "agent"},
	} {
		_, _, err = store.CreateIssue(ctx, params)
		require.NoError(t, err)
	}

	_, err = store.ExecContext(ctx, `ANALYZE issues, projects`)
	require.NoError(t, err)

	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	stmtCounter := 0
	for _, include := range []db.IncludeDeleted{db.IncludeDeletedNo, db.IncludeDeletedYes} {
		for _, scope := range []string{"unrestricted", "one-project", "multiple-projects"} {
			for _, kind := range []string{"hit", "missing", "hidden-matches", "ambiguous"} {
				if scope == "unrestricted" && kind == "hidden-matches" {
					continue
				}
				t.Run(fmt.Sprintf("deleted=%v/%s/%s", include == db.IncludeDeletedYes, scope, kind), func(t *testing.T) {
					scopedCtx := ctx
					lookupPrefix, matchUID := "01ZX", "01ZX0000000000000000000001"
					wantIndex := "idx_issues_uid_prefix"
					switch scope {
					case "one-project":
						scopedCtx = db.WithAuthorizedProjects(ctx, []string{project.UID})
						matchUID = "01ZX0000000000000000000002"
						wantIndex = "idx_issues_project_uid_prefix"
					case "multiple-projects":
						scopedCtx = db.WithAuthorizedProjects(ctx, []string{project.UID, second.UID})
						wantIndex = "idx_issues_project_uid_prefix"
					}
					limit := 1
					switch kind {
					case "missing":
						lookupPrefix = "01ZQ"
						if scope == "unrestricted" {
							lookupPrefix = "01ZP"
						}
					case "hidden-matches":
						lookupPrefix, matchUID = "01ZY", "01ZY9999999999999999999998"
						if scope == "one-project" {
							matchUID = "01ZY9999999999999999999999"
						}
					case "ambiguous":
						lookupPrefix, limit = "01ZZ", 20
					}

					recorder.Reset()
					matches, err := store.IssueUIDPrefixMatch(recorder.Context(scopedCtx), lookupPrefix, limit, include)
					require.NoError(t, err)
					switch kind {
					case "hit", "hidden-matches":
						require.Len(t, matches, 1)
						require.Equal(t, matchUID, matches[0].UID)
					case "missing":
						require.Empty(t, matches)
					case "ambiguous":
						require.Len(t, matches, 20)
						for n, match := range matches {
							suffix := n + 1
							if scope == "one-project" {
								suffix = n*2 + 1
							}
							require.Equal(t, fmt.Sprintf("01ZZ%022d", suffix), match.UID)
						}
					}

					var captured []capturedQuietPollQuery
					for _, q := range recorder.Queries() {
						trimmed := strings.TrimSpace(q.SQL)
						if strings.Contains(trimmed, "uid ~>=~") {
							captured = append(captured, capturedQuietPollQuery{query: trimmed, args: q.Args})
						}
					}
					require.Len(t, captured, 1, "expected IssueUIDPrefixMatch to run one UID prefix query")

					maxRows := float64(4)
					if kind == "ambiguous" {
						// Restricted queries inspect up to limit candidates per
						// authorized project via LATERAL.
						maxRows = 20
						if scope == "multiple-projects" {
							maxRows = 40
						}
					}

					for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
						stmtCounter++
						stmtName := fmt.Sprintf("uid_prefix_%d", stmtCounter)
						plan := explainPreparedPlan(t, conn, stmtName, mode, captured[0])
						require.False(t, plan.hasExecutedSeqScan("issues"), "%s plan must not Seq Scan issues", mode)

						var matchedPrefixIndex bool
						for _, node := range plan.executedNodesOn("issues") {
							if node.IndexName == wantIndex {
								matchedPrefixIndex = true
								require.Regexp(t, uidPrefixLowerBoundRe, node.IndexCond, "%s plan missing lower bound on %s", mode, wantIndex)
								require.Regexp(t, uidPrefixUpperBoundRe, node.IndexCond, "%s plan missing upper bound on %s", mode, wantIndex)
							}
						}
						require.True(t, matchedPrefixIndex, "%s plan must scan issues via %s (nodes: %+v)", mode, wantIndex, plan.executedNodesOn("issues"))

						visited := plan.visitedRelation("issues")
						t.Logf("%s: visited issues=%.0f (budget <= %.0f)", mode, visited, maxRows)
						require.LessOrEqual(t, visited, maxRows, "%s plan must skip unrelated and hidden issues", mode)
					}
				})
			}
		}
	}

	// PostgreSQL's query contract stays case-sensitive and uses byte order in every locale.
	for _, row := range []struct {
		uid       string
		projectID int64
	}{
		{"02hznq7v000000000000000001", project.ID},
		{"02HZNQ7V000000000000000003", project.ID},
		{"02HZNQ7V000000000000000000", second.ID},
	} {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: row.projectID, UID: row.uid, Title: "Prefix match", Author: "agent"})
		require.NoError(t, err)
	}
	matches, err := store.IssueUIDPrefixMatch(ctx, "02hznq7v", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, "02hznq7v000000000000000001", matches[0].UID)
	matches, err = store.IssueUIDPrefixMatch(db.WithAuthorizedProjects(ctx, []string{second.UID}), "02hznq7v", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Empty(t, matches)
	for _, projects := range [][]string{nil, {project.UID}} {
		matches, err = store.IssueUIDPrefixMatch(db.WithAuthorizedProjects(ctx, projects), "02", 20, db.IncludeDeletedNo)
		require.NoError(t, err)
		expected := []string{"02HZNQ7V000000000000000000", "02HZNQ7V000000000000000003", "02hznq7v000000000000000001"}
		if projects != nil {
			expected = expected[1:]
		}
		require.Len(t, matches, len(expected))
		for i, uid := range expected {
			require.Equal(t, uid, matches[i].UID)
		}
	}

	// LIKE metacharacters in prefix must match literally, not as wildcards.
	matches, err = store.IssueUIDPrefixMatch(ctx, "01Z%", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Empty(t, matches)
	matches, err = store.IssueUIDPrefixMatch(ctx, "01Z_", 20, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Empty(t, matches)
}
