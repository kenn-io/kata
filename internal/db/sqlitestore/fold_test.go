package sqlitestore_test

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kit/search/textmatch"
)

// Contract: stored search text is folded, so a change to what folding returns
// needs a schema step that rebuilds search on both backends. Update this digest
// only together with that step and kata_fold in pgstore.
func TestFoldDigestIsPinned(t *testing.T) {
	digest := sha256.New()
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		// Folding depends on the letter before a mark, so hash each code point
		// alone and after a Latin, a Greek, and a Cyrillic letter.
		for _, before := range []string{"", "a", "α", "е"} {
			_, err := fmt.Fprintf(digest, "%s\x00", textmatch.Fold(before+string(r)))
			require.NoError(t, err)
		}
	}
	require.Equal(t, "9135bf44d2eccd5ad60aed72d13061339542fb51d7c9a74c40db975017b66437", fmt.Sprintf("%x", digest.Sum(nil)))
}

// Contract: kata_fold, which folds only the parts of a text that need it,
// returns exactly what textmatch.Fold returns for the whole text.
func TestSQLiteFoldMatchesTextmatchOnMixedText(t *testing.T) {
	d, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	// Long plain stretches put the other characters in separate parts.
	plain := strings.Repeat("Plain Text ", 8)
	texts := []string{
		"", plain, "ОТЧЁТ Straße", "\u0301" + plain, "\xff" + plain,
		plain + "É" + plain,
		plain + "e\u0301" + plain, // a separate accent joins the ASCII letter
		plain + "İ" + plain + "ß" + plain + "Σ\u0345" + plain + "е\u0308",
		plain + "Ａ" + plain + "か\u3099" + plain + "\u1100\u1161" + plain + "季",
	}
	// Stretches around the length that ends a part.
	for _, gap := range []int{62, 63, 64, 65} {
		texts = append(texts, plain+"é"+strings.Repeat("A", gap)+"\u0308"+plain+"é"+strings.Repeat("A", gap)+"ü"+plain)
	}
	for _, text := range texts {
		var folded string
		require.NoError(t, d.QueryRowContext(t.Context(), `SELECT kata_fold(?)`, text).Scan(&folded))
		require.Equal(t, textmatch.Fold(text), folded, "%q", text)
	}
}

// Contract: schema 73 upgrades to 74 in place by rebuilding search from folded
// text, so text written before the upgrade is found, and later edits and
// deletes leave no stale hits.
func TestSearchFoldUpgradeVersion73InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	first := d
	t.Cleanup(func() { _ = first.Close() })
	definitions := func(d *sqlitestore.Store) string {
		t.Helper()
		var sql string
		require.NoError(t, d.QueryRowContext(ctx, `SELECT group_concat(sql, ';' ORDER BY name) FROM sqlite_master
			WHERE name LIKE '%\_fts' ESCAPE '\'`).Scan(&sql))
		return sql
	}
	fresh := definitions(d)
	_, err = d.ExecContext(ctx, searchSchema73)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, d, 73)

	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "ОТЧЁТ", Body: "Straße", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Łódź"})
	require.NoError(t, err)
	_, _, _, err = d.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Ｆｉｘｅｄ", nil)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.True(t, sqlitestore.UpgradesInPlace(73))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.Equal(t, fresh, definitions(d), "migrated and fresh schemas must agree")
	found := func(query string) int {
		t.Helper()
		hits, err := d.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		return len(hits)
	}
	for _, query := range []string{"отчет", "strasse", "lodz", "fixed"} {
		require.Equal(t, 1, found(query), query)
	}

	title, body := "replaced", "replaced"
	_, _, _, err = d.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Body: &body, Actor: "tester"})
	require.NoError(t, err)
	require.Zero(t, found("отчет"))
	require.Zero(t, found("strasse"))
	require.Equal(t, 1, found("replaced"))
	_, err = d.PurgeIssue(ctx, issue.ID, "tester", nil)
	require.NoError(t, err)
	for _, query := range []string{"replaced", "lodz", "fixed"} {
		require.Zero(t, found(query), query)
	}
}

// searchSchema73 replaces the full-text tables and triggers with schema 73's,
// which indexed text as written.
const searchSchema73 = `
DROP TRIGGER issues_ai_fts; DROP TRIGGER issues_au_fts; DROP TRIGGER issues_ad_fts;
DROP TRIGGER comments_ai_fts; DROP TRIGGER comments_au_fts; DROP TRIGGER comments_ad_fts;
DROP TRIGGER events_ai_close_fts; DROP TRIGGER events_ad_close_fts;
DROP TABLE issues_fts; DROP TABLE comments_fts; DROP TABLE close_messages_fts;
CREATE VIRTUAL TABLE issues_fts USING fts5(title, body, content='', tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE comments_fts USING fts5(body, content='', tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE close_messages_fts USING fts5(message, content='', tokenize='unicode61 remove_diacritics 2');
CREATE TRIGGER issues_ai_fts AFTER INSERT ON issues BEGIN
  INSERT INTO issues_fts(rowid, title, body) VALUES (NEW.id, NEW.title, NEW.body);
END;
CREATE TRIGGER issues_au_fts AFTER UPDATE OF title, body ON issues BEGIN
  INSERT INTO issues_fts(issues_fts, rowid, title, body) VALUES ('delete', OLD.id, OLD.title, OLD.body);
  INSERT INTO issues_fts(rowid, title, body) VALUES (NEW.id, NEW.title, NEW.body);
END;
CREATE TRIGGER issues_ad_fts AFTER DELETE ON issues BEGIN
  INSERT INTO issues_fts(issues_fts, rowid, title, body) VALUES ('delete', OLD.id, OLD.title, OLD.body);
END;
CREATE TRIGGER comments_ai_fts AFTER INSERT ON comments BEGIN
  INSERT INTO comments_fts(rowid, body) VALUES (NEW.id, NEW.body);
END;
CREATE TRIGGER comments_au_fts AFTER UPDATE OF body ON comments BEGIN
  INSERT INTO comments_fts(comments_fts, rowid, body) VALUES ('delete', OLD.id, OLD.body);
  INSERT INTO comments_fts(rowid, body) VALUES (NEW.id, NEW.body);
END;
CREATE TRIGGER comments_ad_fts AFTER DELETE ON comments BEGIN
  INSERT INTO comments_fts(comments_fts, rowid, body) VALUES ('delete', OLD.id, OLD.body);
END;
CREATE TRIGGER events_ai_close_fts AFTER INSERT ON events
WHEN NEW.type = 'issue.closed' AND json_type(NEW.payload, '$.message') = 'text'
  AND json_extract(NEW.payload, '$.message') <> ''
BEGIN
  INSERT INTO close_messages_fts(rowid, message) VALUES (NEW.id, json_extract(NEW.payload, '$.message'));
END;
CREATE TRIGGER events_ad_close_fts AFTER DELETE ON events
WHEN OLD.type = 'issue.closed' AND json_type(OLD.payload, '$.message') = 'text'
  AND json_extract(OLD.payload, '$.message') <> ''
BEGIN
  INSERT INTO close_messages_fts(close_messages_fts, rowid, message)
    VALUES ('delete', OLD.id, json_extract(OLD.payload, '$.message'));
END;`
