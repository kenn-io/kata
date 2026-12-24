package sqlitestore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/similarity"
	"go.kenn.io/kit/search/lexical"
)

// SearchFTS finds terms across issues, comments, and close messages.
// Matches that require a close message score zero. Other matches retain
// the best issue or comment BM25 score for each word.
func (d *Store) SearchFTS(ctx context.Context, p db.SearchFTSParams) ([]db.SearchCandidate, error) {
	return d.searchFTS(ctx, searchFTSReq{params: p, mode: searchAll})
}

// SearchFTSAny finds at least one query term in title and body documents only.
// Look-alike checks score title and body overlap, so comments don't contribute
// candidates, scores, or MatchedIn flags. A single OR match sums BM25 relevance
// across query words for each issue. With TitleQuery on stores of 5k+ issues,
// SQLite can rank eligible titles by similarity score, then ID; TitleOnly makes
// that score the title overlap alone. When more than Limit rows qualify
// as look-alikes, it retains BM25 ranking.
func (d *Store) SearchFTSAny(ctx context.Context, p db.SearchFTSParams) ([]db.SearchCandidate, error) {
	return d.searchFTS(ctx, searchFTSReq{params: p, mode: searchAny})
}

type searchMode int

const (
	searchAll searchMode = iota // implicit AND across query tokens
	searchAny                   // explicit OR across query tokens
)

// searchFTSReq pairs the caller's params with the token-join mode the shared
// searchFTS implementation should use.
type searchFTSReq struct {
	params db.SearchFTSParams
	mode   searchMode
}

func (d *Store) searchFTS(ctx context.Context, r searchFTSReq) ([]db.SearchCandidate, error) {
	q := strings.TrimSpace(r.params.Query)
	if q == "" {
		return nil, nil
	}
	limit := r.params.Limit
	if limit <= 0 {
		limit = 20
	}
	// Cap unbounded callers before tokenizing the returned page text.
	if limit > 200 && !r.params.StableOrder {
		limit = 200
	}

	fields, runs := db.SearchWords(q, r.mode != searchAny)
	phrases, substrings, err := searchablePhrases(ctx, fields, runs)
	if err != nil {
		return nil, fmt.Errorf("search fts: %w", err)
	}
	if len(phrases) == 0 {
		return nil, nil
	}
	cjk, err := json.Marshal(substrings)
	if err != nil {
		return nil, err
	}
	colPhrase := strings.Join(phrases, " OR ")

	rowFilter := "AND i.deleted_at IS NULL"
	if r.params.IncludeDeleted {
		rowFilter = ""
	}
	// Label predicates mirror ListIssues (AND across Labels, exclusion for
	// ExcludeLabels) and live in the candidate row selection, so they narrow
	// the result set before LIMIT rather than after.
	filterArgs := []any{}
	if r.params.Status != "" {
		rowFilter += "\n\t\t  AND i.status = ?"
		filterArgs = append(filterArgs, r.params.Status)
	}
	for _, label := range r.params.Labels {
		rowFilter += "\n\t\t  AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)"
		filterArgs = append(filterArgs, strings.ToLower(label))
	}
	for _, label := range r.params.ExcludeLabels {
		rowFilter += "\n\t\t  AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)"
		filterArgs = append(filterArgs, strings.ToLower(label))
	}
	var scopeFilter strings.Builder
	scopeStart := len(filterArgs)
	appendAllowedIssueIDsSQLite(&scopeFilter, &filterArgs, r.params.AllowedIssueIDs)
	if scope := r.params.IssueScope; scope != nil {
		scopeFilter.WriteString(" AND i.id IN (" + strings.NewReplacer("$1", "?", "$2", "?").Replace(issueScopeMembersCTE) + " SELECT id FROM scope_members)")
		filterArgs = append(filterArgs, scope.RootIssueUID, scope.ProjectUID, scope.ProjectUID)
	}
	scopeArgs := filterArgs[scopeStart:]
	rowFilter += scopeFilter.String() + " AND " + authorizedIssuePredicate(ctx, "i.project_id", &filterArgs)
	if r.params.After != nil {
		key := creationKeySQL("i")
		rowFilter += fmt.Sprintf(" AND (%s > ? OR (%s = ? AND i.id > ?))", key, key)
		stamp := r.params.After.CreatedAt.UTC().Format(creationCursorTimeFormat)
		filterArgs = append(filterArgs, stamp, stamp, r.params.After.ID)
	}

	var issueCount int
	var eligibleIDs []int64
	var searchQ readQuerier = d
	largeStoreThreshold := d.lookalikeLargeStoreThreshold
	if largeStoreThreshold <= 0 {
		largeStoreThreshold = 5_000
	}
	if r.mode == searchAny && r.params.TitleQuery != "" && strings.IndexFunc(r.params.TitleQuery, func(r rune) bool { return r > unicode.MaxASCII }) < 0 {
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM issues LIMIT ?)`, largeStoreThreshold).Scan(&issueCount); err != nil {
			return nil, err
		}
	}
	if issueCount == largeStoreThreshold {
		titleMatch, common, err := d.lookalikeMatch(ctx, r.params, colPhrase)
		if err != nil {
			return nil, err
		}
		if titleMatch == "" && !common {
			return nil, nil
		}
		if !common {
			tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return nil, err
			}
			defer func() { _ = tx.Rollback() }()
			searchQ = tx
			// Selection and hydration read the same visibility snapshot.
			titleArgs := append([]any{titleMatch, r.params.ProjectID}, filterArgs...)
			rows, err := tx.QueryContext(ctx, `SELECT i.id, i.title FROM issues_fts
	 CROSS JOIN issues i ON i.id = issues_fts.rowid
	 WHERE issues_fts MATCH ? AND i.project_id = ? `+rowFilter, titleArgs...)
			if err != nil {
				return nil, fmt.Errorf("search titles: %w", err)
			}
			var ids []int64
			titleTokens := similarity.Tokenize(r.params.TitleQuery)
			for rows.Next() {
				var id int64
				var title string
				if err := rows.Scan(&id, &title); err != nil {
					_ = rows.Close()
					return nil, err
				}
				var eligible bool
				if r.params.TitleOnly {
					eligible = similarity.TitleScore(r.params.TitleQuery, title) >= similarity.Threshold
				} else {
					eligible = similarity.Jaccard(titleTokens, similarity.Tokenize(similarity.TitlePrefix(title))) >= similarity.MinTitleJaccard
				}
				if eligible {
					ids = append(ids, id)
					if len(ids) > 200 {
						break
					}
				}
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
			if len(ids) == 0 {
				return nil, nil
			}
			if len(ids) <= 200 {
				encoded, err := json.Marshal(ids)
				if err != nil {
					return nil, err
				}
				hydrationArgs := append([]any{string(encoded), r.params.ProjectID}, filterArgs...)
				out, err := searchCandidates(ctx, tx, `SELECT `+issueColumns+`, 0, 0, 0
 FROM issues i JOIN projects p ON p.id = i.project_id
 WHERE i.id IN (SELECT value FROM json_each(?)) AND i.project_id = ? `+rowFilter, hydrationArgs...)
				if err != nil {
					return nil, err
				}
				for i := range out {
					if r.params.TitleOnly {
						out[i].Score = similarity.TitleScore(r.params.TitleQuery, out[i].Issue.Title)
					} else {
						out[i].Score = similarity.Score(r.params.TitleQuery, r.params.TitleBody, out[i].Issue.Title, out[i].Issue.Body)
					}
				}
				// A same-title match can score less than a non-match. Only
				// qualifying issues should compete for a full page.
				if len(out) > limit {
					out = slices.DeleteFunc(out, func(c db.SearchCandidate) bool {
						return c.Score < similarity.Threshold && !similarity.SameTitle(r.params.TitleQuery, c.Issue.Title)
					})
				}
				if len(out) <= limit {
					slices.SortFunc(out, func(a, b db.SearchCandidate) int {
						if order := cmp.Compare(b.Score, a.Score); order != 0 {
							return order
						}
						return cmp.Compare(a.Issue.ID, b.Issue.ID)
					})
					if err := pageMatchedIn(ctx, colPhrase, string(cjk), out); err != nil {
						return nil, fmt.Errorf("search fts: %w", err)
					}
					return out, nil
				}
				eligibleIDs = ids[:0]
				for _, c := range out {
					eligibleIDs = append(eligibleIDs, c.Issue.ID)
				}
			}
		}
	}

	order := "candidates.score DESC, i.id ASC"
	pageOrder := "score DESC, doc_key ASC"
	if r.params.StableOrder {
		order = creationKeySQL("i") + " ASC, i.id ASC"
		pageOrder = "(SELECT " + creationKeySQL("i") + " FROM issues i WHERE i.id = candidates.doc_key) ASC, doc_key ASC"
	}
	var candidates string
	var args []any
	if r.mode == searchAny {
		candidates = fmt.Sprintf(`WITH candidates AS (
  SELECT i.id AS doc_key, -bm25(issues_fts) AS score, 0 AS comment_id, 0 AS in_close
  FROM issues_fts
  CROSS JOIN issues i ON i.id = issues_fts.rowid
  WHERE issues_fts MATCH ? AND i.project_id = ? %s`, rowFilter)
		args = append(args, colPhrase, r.params.ProjectID)
		args = append(args, filterArgs...)
		if len(eligibleIDs) > 0 {
			encoded, err := json.Marshal(eligibleIDs)
			if err != nil {
				return nil, err
			}
			// As in AND search, filter the MATCH scan instead of seeking each rowid.
			candidates += " AND issues_fts.rowid + 0 IN (SELECT value FROM json_each(?))"
			args = append(args, string(encoded))
		}
	} else {
		// Match words as rows with a fixed statement shape and one JSON parameter.
		words, err := json.Marshal(phrases)
		if err != nil {
			return nil, fmt.Errorf("search fts: %w", err)
		}
		// Every match contains every word, so the rarest word bounds the issues
		// worth scoring. Scoring walks each posting of a word, while skipping
		// postings outside that set is far cheaper.
		var anchor string
		// A word inside an unspaced run may have no postings.
		if len(phrases) > 1 && len(substrings) == 0 {
			var none bool
			anchor, none, err = d.anchorWord(ctx, words)
			if err != nil {
				return nil, fmt.Errorf("search fts: %w", err)
			}
			if none {
				return nil, nil
			}
		}
		// Relay resets can retain the UID without a local event issue_id.
		const closeIssueJoin = `CROSS JOIN issues i ON i.id = coalesce(e.issue_id, (SELECT id FROM issues WHERE uid = e.issue_uid))`
		const closeJoin = `CROSS JOIN events e ON e.id = close_messages_fts.rowid
  ` + closeIssueJoin
		anchorCTE, issueIn, commentIn, closeIn := "", "", "", ""
		if anchor != "" {
			anchorCTE = `anchor AS MATERIALIZED (
  SELECT rowid AS id FROM issues_fts WHERE issues_fts MATCH ?1
  UNION
  SELECT c.issue_id FROM comments_fts CROSS JOIN comments c ON c.id = comments_fts.rowid WHERE comments_fts MATCH ?1
  UNION
  SELECT i.id FROM close_messages_fts ` + closeJoin + ` WHERE close_messages_fts MATCH ?1
 ), `
			issueIn = " AND issues_fts.rowid + 0 IN (SELECT id FROM anchor)"
			commentIn = " AND c.issue_id + 0 IN (SELECT id FROM anchor)"
			closeIn = " AND i.id + 0 IN (SELECT id FROM anchor)"
			args = append(args, anchor)
		}
		args = append(args, string(words))
		for range 2 {
			args = append(args, r.params.ProjectID)
			args = append(args, filterArgs...)
		}
		for range 2 {
			args = append(args, string(cjk), r.params.ProjectID)
			args = append(args, filterArgs...)
		}
		closeArgs := append([]any{r.params.ProjectID}, filterArgs...)
		closeFilter := "i.project_id = ? " + rowFilter + " AND " + authorizedEventPredicate(ctx, &closeArgs)
		if r.params.CurrentProjectClosesOnly {
			closeFilter += " AND e.project_id = i.project_id"
		}
		// Federation can supply a related issue even on a close event.
		if scopeFilter.Len() != 0 {
			closeFilter += ` AND ((e.related_issue_id IS NULL AND coalesce(e.related_issue_uid,'') = '')
 OR EXISTS (SELECT 1 FROM issues i WHERE i.id = e.related_issue_id` + scopeFilter.String() + "))"
			closeArgs = append(closeArgs, scopeArgs...)
		}
		args = append(args, closeArgs...)
		args = append(args, string(cjk))
		args = append(args, closeArgs...)
		args = append(args, len(phrases))
		// Title substrings rank above body and comment substrings, which keep a
		// positive score because zero marks an issue that needs a close message.
		// A NULL word score means only closes supplied that word.
		// The whole issue then scores zero, so it ranks after every match that
		// needs no close message.
		candidates = fmt.Sprintf(`WITH %sterms AS (
  SELECT value AS word FROM json_each(?)
 ), hits AS MATERIALIZED (
  SELECT issues_fts.rowid AS issue_id, terms.word, -bm25(issues_fts) AS score, 0 AS comment_id, 0 AS in_close
  FROM terms CROSS JOIN issues_fts
  WHERE issues_fts MATCH terms.word%s AND EXISTS (
   SELECT 1 FROM issues i WHERE i.id = issues_fts.rowid AND i.project_id = ? %s
  )
  UNION ALL
  SELECT c.issue_id, terms.word, -bm25(comments_fts), c.id, 0
  FROM terms CROSS JOIN comments_fts
  CROSS JOIN comments c ON c.id = comments_fts.rowid
  WHERE comments_fts MATCH terms.word%s AND EXISTS (
   SELECT 1 FROM issues i WHERE i.id = c.issue_id AND i.project_id = ? %s
  )
  UNION ALL
  SELECT i.id, phrase.key, CASE WHEN instr(lower(i.title), lower(phrase.value)) > 0 THEN 1e-9 ELSE 1e-12 END, 0, 0
  FROM json_each(?) phrase CROSS JOIN issues i
  WHERE i.project_id = ? %s AND (
   instr(lower(i.title), lower(phrase.value)) > 0 OR instr(lower(i.body), lower(phrase.value)) > 0
  )
  UNION ALL
  SELECT i.id, phrase.key, 1e-12, c.id, 0
  FROM json_each(?) phrase CROSS JOIN issues i CROSS JOIN comments c ON c.issue_id = i.id
  WHERE i.project_id = ? %s AND instr(lower(c.body), lower(phrase.value)) > 0
  UNION ALL
  SELECT i.id, terms.word, NULL, 0, 1
  FROM terms CROSS JOIN close_messages_fts
  `+closeJoin+`
  CROSS JOIN projects p ON p.id = e.project_id
  WHERE close_messages_fts MATCH terms.word%s AND %s
  UNION ALL
  SELECT i.id, phrase.key, NULL, 0, 1
  FROM json_each(?) phrase CROSS JOIN issues i
  CROSS JOIN events e ON e.issue_id = i.id OR (e.issue_id IS NULL AND e.issue_uid = i.uid)
  CROSS JOIN projects p ON p.id = e.project_id
  WHERE e.type = 'issue.closed' AND json_type(e.payload, '$.message') = 'text'
   AND instr(lower(json_extract(e.payload, '$.message')), lower(phrase.value)) > 0 AND %s
 ), word_hits AS (
  SELECT issue_id, word, max(score) AS score, min(nullif(comment_id,0)) AS comment_id, max(in_close) AS in_close
  FROM hits GROUP BY issue_id, word
 ), candidates AS (
  SELECT issue_id AS doc_key, CASE WHEN count(score) = count(*) THEN sum(score) ELSE 0 END AS score,
         min(nullif(comment_id,0)) AS comment_id, max(in_close) AS in_close
  FROM word_hits GROUP BY issue_id HAVING count(*) >= ?`, anchorCTE, issueIn, rowFilter, commentIn, rowFilter, rowFilter, rowFilter, closeIn, closeFilter, closeFilter)
	}
	query := candidates + fmt.Sprintf(`
 ), page AS MATERIALIZED (
  SELECT * FROM candidates ORDER BY %s LIMIT ?
 )
 SELECT `+issueColumns+`,
        candidates.score,
        coalesce(candidates.comment_id,0), candidates.in_close
 FROM page AS candidates
 JOIN issues i ON i.id = candidates.doc_key
 JOIN projects p ON p.id = i.project_id
 ORDER BY %s`, pageOrder, order)
	args = append(args, limit)

	out, err := searchCandidates(ctx, searchQ, query, args...)
	if err != nil {
		return nil, err
	}
	if err := pageMatchedIn(ctx, colPhrase, string(cjk), out); err != nil {
		return nil, fmt.Errorf("search fts: %w", err)
	}
	return out, nil
}

func searchCandidates(ctx context.Context, q readQuerier, query string, args ...any) ([]db.SearchCandidate, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search fts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []db.SearchCandidate
	for rows.Next() {
		var i db.Issue
		var score float64
		var commentID int64
		var inClose bool
		if err := rows.Scan(&i.ID, &i.UID, &i.ProjectID, &i.ProjectUID, &i.ShortID, &i.Title, &i.Body, &i.Status,
			&i.ClosedReason, &i.Owner, &i.AssignmentExpiresOn, &i.Priority, &i.Author, &i.Metadata, &i.Revision, &i.ContentRevision,
			&i.RecurrenceID, &i.OccurrenceKey,
			&i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.DeletedAt, &i.AttributionView,
			&score, &commentID, &inClose); err != nil {
			return nil, fmt.Errorf("scan search row: %w", err)
		}
		handle, _ := db.IssueTeammate(i.Metadata)
		i.SourceFallback(i.Author, handle)
		db.RecordExposedIssue(ctx, i.ID)
		var matched []string
		if commentID != 0 {
			matched = []string{"comments"}
		}
		if inClose {
			matched = append(matched, "close_message")
		}
		hit := db.SearchCandidate{Issue: i, Score: score, MatchedIn: matched}
		if commentID != 0 && !inClose {
			hit.MatchedComment = &db.SearchCommentMatch{ID: commentID}
		}
		out = append(out, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// pageMatchedIn matches only the returned page with the index tokenizer,
// avoiding another read of every query word's postings in the store.
// It prepends title and body flags to the other source flags.
func pageMatchedIn(ctx context.Context, match, cjk string, page []db.SearchCandidate) error {
	if len(page) == 0 {
		return nil
	}
	probe, err := initializedSearchProbe(ctx)
	if err != nil {
		return err
	}
	tx, err := probe.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range page {
		if _, err := tx.ExecContext(ctx, `INSERT INTO page_fts(rowid, title, body) VALUES (?, ?, ?)`, c.Issue.ID, c.Issue.Title, c.Issue.Body); err != nil {
			return err
		}
	}
	matched := make(map[int64][]string, len(page))
	for _, column := range []string{"title", "body"} {
		//nolint:gosec // Only the fixed column names above enter the query; values are bound.
		query := fmt.Sprintf(`SELECT rowid FROM page_fts WHERE %[1]s MATCH ?
 UNION SELECT page_fts.rowid FROM json_each(?) phrase
 CROSS JOIN page_fts WHERE instr(lower(page_fts.%[1]s), lower(phrase.value)) > 0`, column)
		rows, err := tx.QueryContext(ctx, query, match, cjk)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			matched[id] = append(matched[id], column)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for i := range page {
		if len(matched[page[i].Issue.ID]) > 0 {
			page[i].MatchedComment = nil
		}
		page[i].MatchedIn = append(matched[page[i].Issue.ID], page[i].MatchedIn...)
	}
	return nil
}

// The probe shares the index tokenizer without writing to the store, including
// read-only stores. Each transaction owns the single connection until rollback.
var searchProbe = sync.OnceValues(func() (*sql.DB, error) {
	probe, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	probe.SetMaxOpenConns(1)
	return probe, nil
})

func initializedSearchProbe(ctx context.Context) (*sql.DB, error) {
	probe, err := searchProbe()
	if err != nil {
		return nil, err
	}
	const ftsConfig = "unicode61 remove_diacritics 2"
	if _, err := probe.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS query_fts USING fts5(text, tokenize='`+ftsConfig+`');
 CREATE VIRTUAL TABLE IF NOT EXISTS query_vocab USING fts5vocab(query_fts, instance);
 CREATE VIRTUAL TABLE IF NOT EXISTS page_fts USING fts5(title, body, tokenize='`+ftsConfig+`')`); err != nil {
		return nil, err
	}
	return probe, nil
}

// Keep CJK substrings even when unicode61 produces no tokens for them.
func searchablePhrases(ctx context.Context, fields, runs []string) ([]string, map[string]string, error) {
	words := []string{}
	phrases := make([]string, 0)
	analyzer := lexical.Literal()
	substrings := make(map[string]string)
	for _, word := range append(fields, runs...) {
		term, err := analyzer.PrepareLiteral(word)
		if err != nil {
			return nil, nil, err
		}
		words = append(words, word)
		phrases = append(phrases, term.Match)
	}
	input, err := json.Marshal(words)
	if err != nil {
		return nil, nil, err
	}
	probe, err := initializedSearchProbe(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := probe.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO query_fts(rowid,text) SELECT CAST(key AS INTEGER)+1,value FROM json_each(?)`, string(input)); err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH tokens AS (
 SELECT doc, group_concat(term, ' ' ORDER BY offset) AS phrase FROM query_vocab GROUP BY doc
 )
 SELECT q.rowid, lower(q.text), coalesce(tokens.phrase, '')
 FROM query_fts q LEFT JOIN tokens ON tokens.doc = q.rowid ORDER BY q.rowid`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var searchable []string
	seen := make(map[string]bool)
	for rows.Next() {
		var doc int
		var folded, normalized string
		if err := rows.Scan(&doc, &folded, &normalized); err != nil {
			return nil, nil, err
		}
		phrase, word := phrases[doc-1], words[doc-1]
		isRun := slices.Contains(runs, word)
		if isRun {
			normalized += "\x00" + folded
		}
		if normalized == "" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		searchable = append(searchable, phrase)
		if isRun {
			substrings[phrase] = word
		}
	}
	return searchable, substrings, rows.Err()
}

const anchorCap = 10_000 // postings counted per word and table

// anchorWord returns the query word with the fewest postings across all
// documents when that count stays under anchorCap. It returns "" when every word
// is common, and none when a word has no postings, since AND search then
// matches nothing.
func (d *Store) anchorWord(ctx context.Context, words []byte) (anchor string, none bool, err error) {
	counts, err := d.postingCounts(ctx, words, anchorCap, true)
	if err != nil {
		return "", false, err
	}
	phrases := make([]string, 0)
	if err := json.Unmarshal(words, &phrases); err != nil {
		return "", false, err
	}
	best := anchorCap
	for i, n := range counts {
		if n == 0 {
			return "", true, nil
		}
		if n < best {
			anchor, best = phrases[i], n
		}
	}
	return anchor, false, nil
}

func (d *Store) postingCounts(ctx context.Context, words []byte, limit int, includeHistory bool) ([]int, error) {
	count := `(SELECT count(*) FROM (SELECT 1 FROM issues_fts WHERE issues_fts MATCH j.value LIMIT ?1))`
	if includeHistory {
		count += ` + (SELECT count(*) FROM (SELECT 1 FROM comments_fts WHERE comments_fts MATCH j.value LIMIT ?1))`
		count += ` + (SELECT count(*) FROM (SELECT 1 FROM close_messages_fts WHERE close_messages_fts MATCH j.value LIMIT ?1))`
	}
	rows, err := d.QueryContext(ctx, `SELECT `+count+` FROM json_each(?2) j ORDER BY CAST(j.key AS INTEGER)`, limit, string(words))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var counts []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		counts = append(counts, n)
	}
	return counts, rows.Err()
}

// lookalikeMatch bounds the title scan before scoring. Weighted Jaccard
// needs at least half the distinct title tokens. Title-only overlap counts
// repeated words and stop words, so use the entire title query as one probe.
func (d *Store) lookalikeMatch(ctx context.Context, p db.SearchFTSParams, colPhrase string) (string, bool, error) {
	var titles []string
	if p.TitleOnly {
		titles = []string{"{title} : (" + colPhrase + ")"}
	} else {
		titles = similarity.Tokenize(p.TitleQuery)
		slices.Sort(titles)
		titles = slices.Compact(titles)
		if len(titles) == 0 {
			return "", true, nil
		}
		for i, token := range titles {
			titles[i] = `{title} : "` + token + `"*`
		}
	}
	words, err := json.Marshal(titles)
	if err != nil {
		return "", false, err
	}
	counts, err := d.postingCounts(ctx, words, 5_000, false)
	if err != nil {
		return "", false, err
	}
	frequencies := make(map[string]int, len(titles))
	for i, title := range titles {
		frequencies[title] = counts[i]
	}
	slices.SortStableFunc(titles, func(a, b string) int {
		if n := cmp.Compare(frequencies[a], frequencies[b]); n != 0 {
			return n
		}
		// Prefer longer terms when the bounded probe can't distinguish them.
		return cmp.Compare(len(b), len(a))
	})
	if frequencies[titles[0]] == 5_000 {
		return "", true, nil
	}
	return strings.Join(titles[:len(titles)/2+1], " OR "), false, nil
}

// SearchComments probes the page in one transaction because comments_fts is contentless.
func (d *Store) SearchComments(ctx context.Context, p db.SearchFTSParams, hits []db.SearchCandidate) error {
	matches, err := db.ReadSearchComments(ctx, d, p, hits, "c.body", nil, func(b *strings.Builder, args *[]any) {
		appendAllowedIssueIDsSQLite(b, args, p.AllowedIssueIDs)
		appendIssueScopeSQLite(b, args, p.IssueScope)
	})
	if err != nil || len(matches) == 0 {
		return err
	}
	fields, runs := db.SearchWords(p.Query, true)
	phrases, _, err := searchablePhrases(ctx, fields, runs)
	if err != nil {
		return err
	}
	probe, err := initializedSearchProbe(ctx)
	if err != nil {
		return err
	}
	tx, err := probe.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	clean := strings.NewReplacer("\x01", " ", "\x02", " ")
	for id, m := range matches {
		body := clean.Replace(m.Excerpt)
		m.Excerpt = db.SearchSubstringExcerpt(body, runs)
		if m.Excerpt != "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO query_fts(rowid,text) VALUES (?,?)`, id, body); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid,snippet(query_fts,0,?,?,'…',16) FROM query_fts WHERE query_fts MATCH ?`, db.SearchMatchStart, db.SearchMatchEnd, strings.Join(phrases, " OR "))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var snippet string
		if err := rows.Scan(&id, &snippet); err != nil {
			return err
		}
		matches[id].Excerpt = db.SearchCommentExcerpt(snippet)
	}
	return rows.Err()
}
