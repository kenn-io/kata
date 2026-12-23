package dbtest

import (
	"iter"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/similarity"
	"golang.org/x/text/unicode/norm"
)

func checkDuplicateSurvivesHigherWordCountDistractors(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	// Repeated body terms raise relevance in both backends while keeping the
	// duplicate's distinct term count below the distractors'.
	duplicate, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Author: "tester", Title: "fix login callback", Body: "session timeout session timeout",
	})
	require.NoError(t, err)
	for range 22 {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Author: "tester", Title: "fix session",
			Body: "timeout now login callback " + strings.Repeat("unrelated log detail ", 300),
		})
		require.NoError(t, err)
	}

	// Creation scores only 20 candidates. A duplicate matching five terms must
	// survive retrieval even when long distractors match all six query words.
	hits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{
		ProjectID: project.ID, Query: "fix login callback session timeout now", Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, hits, 20)
	ids := make([]int64, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Issue.ID)
	}
	require.Contains(t, ids, duplicate.ID, "relevance must retain the duplicate before the candidate limit")
	return nil
}

func checkLookalikeKeepsRewrittenBodyDuplicate(t *testing.T, store db.Storage) error {
	const title = "login callback drops session"
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	body, originalBody, distractors := RewrittenBodyFixture(title, 5_100)
	for title, body := range distractors {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "tester", Title: title, Body: body})
		require.NoError(t, err)
	}
	original, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Author: "tester", Title: title, Body: originalBody,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, similarity.Score(title, body, original.Title, original.Body), 0.7)
	hits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: similarity.LookalikeQuery(title, body), TitleQuery: title, TitleBody: body, Limit: 20})
	require.NoError(t, err)
	ids := make([]int64, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Issue.ID)
	}
	require.Contains(t, ids, original.ID, "rewritten-body duplicate must survive with the title query on both backends")
	return nil
}

// The same-title rule decides among the issues retrieval returns, so both
// backends must find a title that differs only in case or Unicode form. The
// bodies share no word, common words included, so only the title can retrieve
// the issue.
func checkLookalikeFindsEquivalentTitle(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	korean, japanese := "로그인 화면", "ガイド"
	for name, tc := range map[string]struct{ stored, title string }{
		"case":                {"Fix Login Race", "fix login race"},
		"Korean decomposed":   {norm.NFC.String(korean), norm.NFD.String(korean)},
		"Korean composed":     {norm.NFD.String(korean), norm.NFC.String(korean)},
		"Japanese decomposed": {norm.NFC.String(japanese), norm.NFD.String(japanese)},
		"Japanese composed":   {norm.NFD.String(japanese), norm.NFC.String(japanese)},
	} {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, tc.stored, tc.title)
			project, err := store.CreateProject(ctx, name)
			require.NoError(t, err)
			existing, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Author: "tester", Title: tc.stored, Body: "Safari double-submits the callback",
			})
			require.NoError(t, err)
			const body = "token refresh loses cookies"

			hits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{
				ProjectID: project.ID, Query: similarity.LookalikeQuery(tc.title, body), TitleQuery: tc.title, TitleBody: body, Limit: 20,
			})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, existing.ID, hits[0].Issue.ID)
		})
	}
	return nil
}

// RewrittenBodyFixture produces a duplicate whose rewritten body loses rare
// query words, among distractors that compete for title and body relevance.
func RewrittenBodyFixture(title string, count int) (body, originalBody string, distractors iter.Seq2[string, string]) {
	const common = "request response server client token account"
	const rare = "amber birch cedar delta elm fir grove hazel"
	const retained = "iris juniper maple oak"
	return common + " " + rare + " " + retained, common + " " + retained + " rewritten narrative", func(yield func(string, string) bool) {
		words := strings.Fields(title)
		for n := range count {
			title, body := "unrelated issue", common
			if n < len(words)*100 {
				title = words[n/100] + " unrelated issue"
			}
			if n >= 400 && n < 424 {
				body += " " + rare + " " + strings.Repeat("padding ", 120)
			}
			if n >= 800 && n < 900 {
				body += " " + retained + " " + strings.Repeat("padding ", 120)
			}
			if !yield(title, body) {
				return
			}
		}
	}
}
