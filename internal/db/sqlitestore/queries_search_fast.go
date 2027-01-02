package sqlitestore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/textmatch"
)

const searchProbeCap = 2_000 // postings counted per word and table for multi-word routing

type wordTableCounts struct {
	issues   int
	comments int
	closes   int
}

type rankedCandidate struct {
	id               int64
	score            float64
	inClose          bool
	matchedCommentID int64 // 0 if unknown or none
	commentChecked   bool  // true when matchedCommentID is authoritative (0 means no matching comment)
}

func (d *Store) postingTableCounts(ctx context.Context, q readQuerier, words []byte, limit int) ([]wordTableCounts, error) {
	rows, err := q.QueryContext(ctx, `SELECT
  (SELECT count(*) FROM (SELECT 1 FROM issues_fts WHERE issues_fts MATCH j.value LIMIT ?1)),
  (SELECT count(*) FROM (SELECT 1 FROM comments_fts WHERE comments_fts MATCH j.value LIMIT ?1)),
  (SELECT count(*) FROM (SELECT 1 FROM close_messages_fts WHERE close_messages_fts MATCH j.value LIMIT ?1))
 FROM json_each(?2) j ORDER BY CAST(j.key AS INTEGER)`, limit, string(words))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var counts []wordTableCounts
	for rows.Next() {
		var c wordTableCounts
		if err := rows.Scan(&c.issues, &c.comments, &c.closes); err != nil {
			return nil, err
		}
		counts = append(counts, c)
	}
	return counts, rows.Err()
}

// searchAllFast executes non-CJK implicit-AND searches without materializing
// and grouping every posting across all three FTS tables. It returns handled=false
// when the caller should fall back to the general SQL query (currently only
// StableOrder with comments or close-message postings).
func (d *Store) searchAllFast(
	ctx context.Context,
	phrases []string,
	colPhrase string,
	limit int,
	stableOrder bool,
	rowFilter string,
	filterArgs []any,
	closeFilter string,
	closeArgs []any,
) (out []db.SearchCandidate, handled bool, err error) {
	words, err := json.Marshal(phrases)
	if err != nil {
		return nil, true, fmt.Errorf("search fts: %w", err)
	}

	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = tx.Rollback() }()

	probeLimit := 1
	if len(phrases) > 1 {
		probeLimit = searchProbeCap
	}
	counts, err := d.postingTableCounts(ctx, tx, words, probeLimit)
	if err != nil {
		return nil, true, fmt.Errorf("search fts: %w", err)
	}
	if len(counts) != len(phrases) {
		return nil, true, nil
	}

	anyComments, anyCloses := false, false
	allInIssues, allPositivePossible := true, true
	for _, c := range counts {
		if c.issues+c.comments+c.closes == 0 {
			return nil, true, nil
		}
		if c.comments > 0 {
			anyComments = true
		}
		if c.closes > 0 {
			anyCloses = true
		}
		if c.issues == 0 {
			allInIssues = false
		}
		if c.issues+c.comments == 0 {
			allPositivePossible = false
		}
	}

	// Pure issues_fts path: single streaming native multi-word FTS5 query,
	// valid for both BM25 ranking and StableOrder.
	if !anyComments && !anyCloses {
		allMatch := strings.Join(phrases, " ")
		pageOrder := "score DESC, doc_key ASC"
		order := "page.score DESC, i.id ASC"
		if stableOrder {
			pageOrder = creationKeySQL("i") + " ASC, i.id ASC"
			order = creationKeySQL("i") + " ASC, i.id ASC"
		}
		args := make([]any, 0, 1+len(filterArgs)+1)
		args = append(args, allMatch)
		args = append(args, filterArgs...)
		args = append(args, limit)
		query := fmt.Sprintf(`WITH page AS MATERIALIZED (
  SELECT i.id AS doc_key, -bm25(issues_fts) AS score
  FROM issues_fts
  CROSS JOIN issues i ON i.id = issues_fts.rowid
  WHERE issues_fts MATCH ? %s
  ORDER BY %s
  LIMIT ?
 )
 SELECT `+issueColumns+`, page.score, 0, '', 0
 FROM page
 JOIN issues i ON i.id = page.doc_key
 JOIN projects p ON p.id = i.project_id
 ORDER BY %s`, rowFilter, pageOrder, order)
		res, err := searchCandidates(ctx, tx, query, args...)
		if err != nil {
			return nil, true, err
		}
		if err := pageMatchedIn(ctx, colPhrase, "{}", res); err != nil {
			return nil, true, fmt.Errorf("search fts: %w", err)
		}
		return res, true, nil
	}

	if stableOrder {
		return nil, false, nil
	}

	// Ranked (!StableOrder) search with comments and/or close messages.
	var ranked []rankedCandidate
	if allPositivePossible {
		switch {
		case !anyComments:
			ranked, err = searchTopIssues(ctx, tx, strings.Join(phrases, " "), rowFilter, filterArgs, limit)
		case len(phrases) == 1:
			ranked, err = searchSingleWordPositive(ctx, tx, phrases[0], counts[0], rowFilter, filterArgs, limit)
		default:
			ranked, err = searchMultiWordPositive(ctx, tx, phrases, counts, allInIssues, rowFilter, filterArgs, limit)
		}
		if err != nil {
			return nil, true, fmt.Errorf("search fts: %w", err)
		}
	}

	// Only scan close_messages_fts for score-0 matches when positive matches
	// do not already fill the requested page.
	if len(ranked) < limit && anyCloses {
		need := limit - len(ranked)
		exclude := make(map[int64]struct{}, len(ranked))
		for _, c := range ranked {
			exclude[c.id] = struct{}{}
		}
		var closeOnlyIDs []int64
		if len(phrases) == 1 {
			closeOnlyIDs, err = searchSingleWordCloseOnly(ctx, tx, phrases[0], closeFilter, closeArgs, exclude, need)
		} else {
			closeOnlyIDs, err = searchMultiWordCloseOnly(ctx, tx, phrases, counts, rowFilter, filterArgs, closeFilter, closeArgs, exclude, need)
		}
		if err != nil {
			return nil, true, fmt.Errorf("search fts: %w", err)
		}
		for _, id := range closeOnlyIDs {
			ranked = append(ranked, rankedCandidate{id: id, score: 0, inClose: true})
		}
	}

	if len(ranked) == 0 {
		return nil, true, nil
	}

	res, err := hydrateFastPage(ctx, tx, ranked, colPhrase, anyComments, anyCloses, closeFilter, closeArgs)
	if err != nil {
		return nil, true, fmt.Errorf("search fts: %w", err)
	}
	return res, true, nil
}

func searchTopIssues(ctx context.Context, q readQuerier, match, rowFilter string, filterArgs []any, limit int) ([]rankedCandidate, error) {
	args := make([]any, 0, 1+len(filterArgs)+1)
	args = append(args, match)
	args = append(args, filterArgs...)
	args = append(args, limit)
	rows, err := q.QueryContext(ctx, `SELECT i.id AS doc_key, -bm25(issues_fts) AS score
 FROM issues_fts
 CROSS JOIN issues i ON i.id = issues_fts.rowid
 WHERE issues_fts MATCH ? `+rowFilter+`
 ORDER BY score DESC, doc_key ASC
 LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []rankedCandidate
	for rows.Next() {
		var c rankedCandidate
		if err := rows.Scan(&c.id, &c.score); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func searchSingleWordPositive(
	ctx context.Context,
	q readQuerier,
	phrase string,
	cnt wordTableCounts,
	rowFilter string,
	filterArgs []any,
	limit int,
) ([]rankedCandidate, error) {
	topIssues := make([]rankedCandidate, 0)
	var err error
	if cnt.issues > 0 {
		topIssues, err = searchTopIssues(ctx, q, phrase, rowFilter, filterArgs, limit)
		if err != nil {
			return nil, err
		}
	}

	hasThreshold := len(topIssues) == limit && len(topIssues) > 0
	var topComments []rankedCandidate
	if cnt.comments > 0 {
		if hasThreshold {
			minScore := topIssues[len(topIssues)-1].score
			args := make([]any, 0, 2+len(filterArgs)+1)
			args = append(args, phrase, minScore)
			args = append(args, filterArgs...)
			args = append(args, limit)
			// Only comments beating the issue-only floor can enter the top-limit.
			rows, err := q.QueryContext(ctx, `WITH comment_hits AS MATERIALIZED (
  SELECT c.issue_id AS doc_key, -bm25(comments_fts) AS score
  FROM comments_fts
  CROSS JOIN comments c ON c.id = comments_fts.rowid
  WHERE comments_fts MATCH ? AND -bm25(comments_fts) >= ?
    AND EXISTS (SELECT 1 FROM issues i WHERE i.id = c.issue_id `+rowFilter+`)
 )
 SELECT doc_key, max(score) AS score
 FROM comment_hits
 GROUP BY doc_key
 ORDER BY score DESC, doc_key ASC
 LIMIT ?`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var c rankedCandidate
				if err := rows.Scan(&c.id, &c.score); err != nil {
					_ = rows.Close()
					return nil, err
				}
				topComments = append(topComments, c)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		} else {
			// Without a floor we inspect all matching comments and can record
			// the newest matching comment ID directly, avoiding any extra scan.
			args := make([]any, 0, 1+len(filterArgs)+1)
			args = append(args, phrase)
			args = append(args, filterArgs...)
			args = append(args, limit)
			rows, err := q.QueryContext(ctx, fmt.Sprintf(`WITH comment_hits AS MATERIALIZED (
  SELECT c.issue_id AS doc_key, c.id AS comment_id, -bm25(comments_fts) AS score
  FROM comments_fts
  CROSS JOIN comments c ON c.id = comments_fts.rowid
  WHERE comments_fts MATCH ?
    AND EXISTS (SELECT 1 FROM issues i WHERE i.id = c.issue_id %s)
 ), top_c AS MATERIALIZED (
  SELECT doc_key, max(score) AS score
  FROM comment_hits
  GROUP BY doc_key
  ORDER BY score DESC, doc_key ASC
  LIMIT ?
 )
 SELECT t.doc_key, t.score,
  (SELECT c.id FROM comment_hits h JOIN comments c ON c.id = h.comment_id
   WHERE h.doc_key = t.doc_key ORDER BY %s DESC, c.id DESC LIMIT 1)
 FROM top_c t
 ORDER BY t.score DESC, t.doc_key ASC`, rowFilter, creationKeySQL("c")), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var c rankedCandidate
				if err := rows.Scan(&c.id, &c.score, &c.matchedCommentID); err != nil {
					_ = rows.Close()
					return nil, err
				}
				c.commentChecked = true
				topComments = append(topComments, c)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}

	return mergeRanked(topIssues, topComments, !hasThreshold, limit), nil
}

func mergeRanked(issues, comments []rankedCandidate, commentsComplete bool, limit int) []rankedCandidate {
	byID := make(map[int64]rankedCandidate, len(issues)+len(comments))
	for _, c := range issues {
		if commentsComplete {
			c.commentChecked = true
		}
		byID[c.id] = c
	}
	for _, c := range comments {
		if prev, ok := byID[c.id]; ok {
			if c.score > prev.score {
				prev.score = c.score
			}
			if c.commentChecked {
				prev.matchedCommentID = c.matchedCommentID
				prev.commentChecked = true
			}
			byID[c.id] = prev
		} else {
			byID[c.id] = c
		}
	}
	merged := make([]rankedCandidate, 0, len(byID))
	for _, c := range byID {
		merged = append(merged, c)
	}
	sortRanked(merged)
	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

func sortRanked(items []rankedCandidate) {
	slices.SortFunc(items, func(a, b rankedCandidate) int {
		if order := cmp.Compare(b.score, a.score); order != 0 {
			return order
		}
		return cmp.Compare(a.id, b.id)
	})
}

func searchMultiWordPositive(
	ctx context.Context,
	q readQuerier,
	phrases []string,
	counts []wordTableCounts,
	allInIssues bool,
	rowFilter string,
	filterArgs []any,
	limit int,
) ([]rankedCandidate, error) {
	// Phase 1: score pure-issue matches in one native FTS5 multi-word scan.
	var topPure []rankedCandidate
	var err error
	if allInIssues {
		topPure, err = searchTopIssues(ctx, q, strings.Join(phrases, " "), rowFilter, filterArgs, limit)
		if err != nil {
			return nil, err
		}
	}

	// Phase 2: intersect issue IDs across all words (without calling bm25) to
	// find eligible issues that contain all words AND have a matching comment.
	matchedCommentIssues, err := intersectCommentTouchedIssues(ctx, q, phrases, counts, rowFilter, filterArgs)
	if err != nil {
		return nil, err
	}
	if len(matchedCommentIssues) == 0 {
		for i := range topPure {
			topPure[i].commentChecked = true
		}
		return topPure, nil
	}

	// Phase 3: compute exact per-word max(issue_bm25, comment_bm25) ONLY for
	// matchedCommentIssues, with zero SQLite temp B-trees or GROUP BYs.
	commentScored, err := scoreMultiWordIssues(ctx, q, phrases, counts, matchedCommentIssues)
	if err != nil {
		return nil, err
	}
	return mergeRanked(topPure, commentScored, true, limit), nil
}

// intersectCommentTouchedIssues returns eligible issue IDs that satisfy
// rowFilter and are a superset (or exact set) of comment-touched issues
// matching every word in phrases across issues_fts ∪ comments_fts. Once the
// candidate set shrinks to <= searchProbeCap, it returns early so
// scoreMultiWordIssues can verify the remaining words and score in one pass.
func intersectCommentTouchedIssues(
	ctx context.Context,
	q readQuerier,
	phrases []string,
	counts []wordTableCounts,
	rowFilter string,
	filterArgs []any,
) ([]int64, error) {
	var issueOnly []string
	var mixedIdx []int
	for i, c := range counts {
		if c.comments == 0 {
			issueOnly = append(issueOnly, phrases[i])
		} else {
			mixedIdx = append(mixedIdx, i)
		}
	}
	slices.SortFunc(mixedIdx, func(a, b int) int {
		return cmp.Compare(counts[a].issues+counts[a].comments, counts[b].issues+counts[b].comments)
	})

	var candidates map[int64]bool // value: true if any comment matched at least one word so far
	filtered := false

	filterCandidates := func() error {
		if filtered || len(candidates) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(candidates))
		for id := range candidates {
			ids = append(ids, id)
		}
		eligible, err := filterIssueIDs(ctx, q, ids, rowFilter, filterArgs)
		if err != nil {
			return err
		}
		next := make(map[int64]bool, len(eligible))
		for _, id := range eligible {
			next[id] = candidates[id]
		}
		candidates = next
		filtered = true
		return nil
	}

	finishEarly := func() ([]int64, error) {
		if err := filterCandidates(); err != nil {
			return nil, err
		}
		ids := make([]int64, 0, len(candidates))
		for id := range candidates {
			ids = append(ids, id)
		}
		return ids, nil
	}

	if len(issueOnly) > 0 {
		ids, err := queryIssueFTSRowIDs(ctx, q, strings.Join(issueOnly, " "))
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		candidates = make(map[int64]bool, len(ids))
		for _, id := range ids {
			candidates[id] = false
		}
		if len(candidates) <= searchProbeCap {
			return finishEarly()
		}
	}

	for step, idx := range mixedIdx {
		phrase := phrases[idx]
		cnt := counts[idx]
		if candidates == nil {
			candidates = make(map[int64]bool)
			if cnt.issues > 0 {
				ids, err := queryIssueFTSRowIDs(ctx, q, phrase)
				if err != nil {
					return nil, err
				}
				for _, id := range ids {
					candidates[id] = false
				}
			}
			if cnt.comments > 0 {
				ids, err := queryCommentFTSIssueIDs(ctx, q, phrase)
				if err != nil {
					return nil, err
				}
				for _, id := range ids {
					candidates[id] = true
				}
			}
			if len(candidates) == 0 {
				return nil, nil
			}
		} else {
			next := make(map[int64]bool, min(len(candidates), cnt.issues+cnt.comments))
			if cnt.issues > 0 {
				rows, err := q.QueryContext(ctx, `SELECT rowid FROM issues_fts WHERE issues_fts MATCH ?`, phrase)
				if err != nil {
					return nil, err
				}
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						_ = rows.Close()
						return nil, err
					}
					if hadComment, ok := candidates[id]; ok {
						if prev, exists := next[id]; !exists || !prev {
							next[id] = hadComment
						}
					}
				}
				err = rows.Err()
				_ = rows.Close()
				if err != nil {
					return nil, err
				}
			}
			if cnt.comments > 0 {
				rows, err := q.QueryContext(ctx, `SELECT DISTINCT c.issue_id FROM comments_fts CROSS JOIN comments c ON c.id = comments_fts.rowid WHERE comments_fts MATCH ?`, phrase)
				if err != nil {
					return nil, err
				}
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						_ = rows.Close()
						return nil, err
					}
					if _, ok := candidates[id]; ok {
						next[id] = true
					}
				}
				err = rows.Err()
				_ = rows.Close()
				if err != nil {
					return nil, err
				}
			}
			candidates = next
			if len(candidates) == 0 {
				return nil, nil
			}
		}
		// Once the candidate set is small, let scoreMultiWordIssues verify any
		// remaining words and compute BM25 scores in one pass.
		if step < len(mixedIdx)-1 && len(candidates) <= searchProbeCap {
			return finishEarly()
		}
	}

	// All words were intersected: keep only issues that had a comment match.
	var withComments []int64
	for id, hadComment := range candidates {
		if hadComment {
			withComments = append(withComments, id)
		}
	}
	if len(withComments) == 0 {
		return nil, nil
	}
	if !filtered {
		return filterIssueIDs(ctx, q, withComments, rowFilter, filterArgs)
	}
	return withComments, nil
}

func scoreMultiWordIssues(
	ctx context.Context,
	q readQuerier,
	phrases []string,
	counts []wordTableCounts,
	issueIDs []int64,
) ([]rankedCandidate, error) {
	issueIDsJSON, err := json.Marshal(issueIDs)
	if err != nil {
		return nil, err
	}

	// Fetch comments of the surviving issues in newest-first order so the first
	// comment seen matching any query word is automatically the newest match.
	// Issues with no comments at all are already handled by searchTopIssues.
	commentRows, err := q.QueryContext(ctx, fmt.Sprintf(`SELECT c.id, c.issue_id
 FROM comments c
 WHERE c.issue_id IN (SELECT value FROM json_each(?))
 ORDER BY c.issue_id, %s DESC, c.id DESC`, creationKeySQL("c")), string(issueIDsJSON))
	if err != nil {
		return nil, err
	}
	var commentIDs []int64
	var commentedIssueIDs []int64
	idxOf := make(map[int64]int)
	commentToIssueIdx := make(map[int64]int)
	commentRank := make(map[int64]int) // smaller = newer within an issue
	for commentRows.Next() {
		var cid, iid int64
		if err := commentRows.Scan(&cid, &iid); err != nil {
			_ = commentRows.Close()
			return nil, err
		}
		iIdx, ok := idxOf[iid]
		if !ok {
			iIdx = len(commentedIssueIDs)
			idxOf[iid] = iIdx
			commentedIssueIDs = append(commentedIssueIDs, iid)
		}
		commentIDs = append(commentIDs, cid)
		commentToIssueIdx[cid] = iIdx
		commentRank[cid] = len(commentIDs)
	}
	err = commentRows.Err()
	_ = commentRows.Close()
	if err != nil {
		return nil, err
	}
	if len(commentIDs) == 0 {
		return nil, nil
	}
	if len(commentedIssueIDs) < len(issueIDs) {
		issueIDsJSON, err = json.Marshal(commentedIssueIDs)
		if err != nil {
			return nil, err
		}
	}
	issueIDs = commentedIssueIDs

	// Track per-word best score and match presence per issue: [wordIdx][issueIdx].
	nWords := len(phrases)
	nIssues := len(issueIDs)
	bestWord := make([]float64, nWords*nIssues)
	matchedWord := make([]bool, nWords*nIssues)

	// Score issues_fts across all words with issue postings in one statement.
	issueWordIdx := make([]int, 0, len(phrases))
	issueWords := make([]string, 0, len(phrases))
	for j, c := range counts {
		if c.issues > 0 {
			issueWordIdx = append(issueWordIdx, j)
			issueWords = append(issueWords, phrases[j])
		}
	}
	if len(issueWords) > 0 {
		wordsJSON, err := json.Marshal(issueWords)
		if err != nil {
			return nil, err
		}
		rows, err := q.QueryContext(ctx, `WITH target AS MATERIALIZED (
  SELECT value AS id FROM json_each(?1)
 ), terms AS (
  SELECT CAST(key AS INTEGER) AS pos, value AS word FROM json_each(?2)
 )
 SELECT terms.pos, issues_fts.rowid, -bm25(issues_fts)
 FROM terms CROSS JOIN issues_fts
 WHERE issues_fts MATCH terms.word AND issues_fts.rowid + 0 IN (SELECT id FROM target)`,
			string(issueIDsJSON), string(wordsJSON))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pos int
			var iid int64
			var score float64
			if err := rows.Scan(&pos, &iid, &score); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if pos < 0 || pos >= len(issueWordIdx) {
				continue
			}
			w := issueWordIdx[pos]
			cell := w*nIssues + idxOf[iid]
			matchedWord[cell] = true
			if score > bestWord[cell] {
				bestWord[cell] = score
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}

	// Score comments_fts across all words with comment postings in one statement,
	// simultaneously recording the newest matching comment for each issue.
	newestCommentID := make([]int64, nIssues)
	newestCommentRank := make([]int, nIssues)
	commentWordIdx := make([]int, 0, len(phrases))
	commentWords := make([]string, 0, len(phrases))
	for j, c := range counts {
		if c.comments > 0 {
			commentWordIdx = append(commentWordIdx, j)
			commentWords = append(commentWords, phrases[j])
		}
	}
	if len(commentWords) > 0 {
		commentIDsJSON, err := json.Marshal(commentIDs)
		if err != nil {
			return nil, err
		}
		wordsJSON, err := json.Marshal(commentWords)
		if err != nil {
			return nil, err
		}
		rows, err := q.QueryContext(ctx, `WITH target AS MATERIALIZED (
  SELECT value AS id FROM json_each(?1)
 ), terms AS (
  SELECT CAST(key AS INTEGER) AS pos, value AS word FROM json_each(?2)
 )
 SELECT terms.pos, comments_fts.rowid, -bm25(comments_fts)
 FROM terms CROSS JOIN comments_fts
 WHERE comments_fts MATCH terms.word AND comments_fts.rowid + 0 IN (SELECT id FROM target)`,
			string(commentIDsJSON), string(wordsJSON))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pos int
			var cid int64
			var score float64
			if err := rows.Scan(&pos, &cid, &score); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if pos < 0 || pos >= len(commentWordIdx) {
				continue
			}
			w := commentWordIdx[pos]
			iIdx := commentToIssueIdx[cid]
			cell := w*nIssues + iIdx
			matchedWord[cell] = true
			if score > bestWord[cell] {
				bestWord[cell] = score
			}
			r := commentRank[cid]
			if newestCommentRank[iIdx] == 0 || r < newestCommentRank[iIdx] {
				newestCommentRank[iIdx] = r
				newestCommentID[iIdx] = cid
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}

	out := make([]rankedCandidate, 0, nIssues)
	for i, id := range issueIDs {
		if newestCommentID[i] == 0 {
			continue
		}
		var sum float64
		allMatched := true
		for w := range nWords {
			cell := w*nIssues + i
			if !matchedWord[cell] {
				allMatched = false
				break
			}
			sum += bestWord[cell]
		}
		if !allMatched {
			continue
		}
		out = append(out, rankedCandidate{
			id:               id,
			score:            sum,
			matchedCommentID: newestCommentID[i],
			commentChecked:   true,
		})
	}
	return out, nil
}

func searchSingleWordCloseOnly(
	ctx context.Context,
	q readQuerier,
	phrase string,
	closeFilter string,
	closeArgs []any,
	exclude map[int64]struct{},
	need int,
) ([]int64, error) {
	const closeJoin = `CROSS JOIN events e ON e.id = close_messages_fts.rowid
  CROSS JOIN issues i ON i.id = coalesce(e.issue_id, (SELECT id FROM issues WHERE uid = e.issue_uid))
  CROSS JOIN projects p ON p.id = e.project_id`
	args := make([]any, 0, 1+len(closeArgs)+1)
	args = append(args, phrase)
	args = append(args, closeArgs...)
	excludeSQL := ""
	if len(exclude) > 0 {
		ids := make([]int64, 0, len(exclude))
		for id := range exclude {
			ids = append(ids, id)
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		excludeSQL = " AND i.id NOT IN (SELECT value FROM json_each(?))"
		args = append(args, string(encoded))
	}
	args = append(args, need)
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT i.id
 FROM close_messages_fts `+closeJoin+`
 WHERE close_messages_fts MATCH ? AND `+closeFilter+excludeSQL+`
 ORDER BY i.id ASC
 LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func searchMultiWordCloseOnly(
	ctx context.Context,
	q readQuerier,
	phrases []string,
	counts []wordTableCounts,
	rowFilter string,
	filterArgs []any,
	closeFilter string,
	closeArgs []any,
	exclude map[int64]struct{},
	need int,
) ([]int64, error) {
	const closeJoin = `CROSS JOIN events e ON e.id = close_messages_fts.rowid
  CROSS JOIN issues i ON i.id = coalesce(e.issue_id, (SELECT id FROM issues WHERE uid = e.issue_uid))
  CROSS JOIN projects p ON p.id = e.project_id`

	order := make([]int, len(phrases))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(
			counts[a].issues+counts[a].comments+counts[a].closes,
			counts[b].issues+counts[b].comments+counts[b].closes,
		)
	})

	var candidates map[int64]struct{}
	for _, idx := range order {
		phrase := phrases[idx]
		cnt := counts[idx]
		wordSet := make(map[int64]struct{})
		if cnt.issues > 0 {
			ids, err := queryIssueFTSRowIDs(ctx, q, phrase)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				if _, skip := exclude[id]; !skip {
					if candidates == nil {
						wordSet[id] = struct{}{}
					} else if _, ok := candidates[id]; ok {
						wordSet[id] = struct{}{}
					}
				}
			}
		}
		if cnt.comments > 0 {
			ids, err := queryCommentFTSIssueIDs(ctx, q, phrase)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				if _, skip := exclude[id]; !skip {
					if candidates == nil {
						wordSet[id] = struct{}{}
					} else if _, ok := candidates[id]; ok {
						wordSet[id] = struct{}{}
					}
				}
			}
		}
		if cnt.closes > 0 {
			args := make([]any, 0, 1+len(closeArgs))
			args = append(args, phrase)
			args = append(args, closeArgs...)
			rows, err := q.QueryContext(ctx, `SELECT i.id FROM close_messages_fts `+closeJoin+` WHERE close_messages_fts MATCH ? AND `+closeFilter, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return nil, err
				}
				if _, skip := exclude[id]; !skip {
					if candidates == nil {
						wordSet[id] = struct{}{}
					} else if _, ok := candidates[id]; ok {
						wordSet[id] = struct{}{}
					}
				}
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		}
		candidates = wordSet
		if len(candidates) == 0 {
			return nil, nil
		}
	}

	ids := make([]int64, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	eligible, err := filterIssueIDs(ctx, q, ids, rowFilter, filterArgs)
	if err != nil {
		return nil, err
	}
	slices.Sort(eligible)
	if len(eligible) > need {
		eligible = eligible[:need]
	}
	return eligible, nil
}

func hydrateFastPage(
	ctx context.Context,
	q readQuerier,
	ranked []rankedCandidate,
	colPhrase string,
	anyComments, anyCloses bool,
	closeFilter string,
	closeArgs []any,
) ([]db.SearchCandidate, error) {
	pageIDs := make([]int64, len(ranked))
	rankPos := make(map[int64]int, len(ranked))
	for i, c := range ranked {
		pageIDs[i] = c.id
		rankPos[c.id] = i
	}
	pageIDsJSON, err := json.Marshal(pageIDs)
	if err != nil {
		return nil, err
	}

	rawHits, err := searchCandidates(ctx, q, `SELECT `+issueColumns+`, 0, 0, '', 0
 FROM issues i
 JOIN projects p ON p.id = i.project_id
 WHERE i.id IN (SELECT value FROM json_each(?))`, string(pageIDsJSON))
	if err != nil {
		return nil, err
	}

	out := make([]db.SearchCandidate, len(ranked))
	present := make([]bool, len(ranked))
	for _, hit := range rawHits {
		pos, ok := rankPos[hit.Issue.ID]
		if !ok {
			continue
		}
		hit.Score = ranked[pos].score
		out[pos] = hit
		present[pos] = true
	}

	// Fill in newest matching comment for the <= limit returned rows.
	matchedComments := make(map[int64]*db.SearchCommentMatch)
	if anyComments {
		var knownCommentIDs []int64
		var uncheckedIssueIDs []int64
		for i, c := range ranked {
			if !present[i] {
				continue
			}
			if c.commentChecked {
				if c.matchedCommentID != 0 {
					knownCommentIDs = append(knownCommentIDs, c.matchedCommentID)
				}
			} else {
				uncheckedIssueIDs = append(uncheckedIssueIDs, c.id)
			}
		}
		if len(knownCommentIDs) > 0 {
			encoded, err := json.Marshal(knownCommentIDs)
			if err != nil {
				return nil, err
			}
			rows, err := q.QueryContext(ctx, `SELECT id, issue_id, body FROM comments WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var m db.SearchCommentMatch
				var iid int64
				if err := rows.Scan(&m.ID, &iid, &m.Body); err != nil {
					_ = rows.Close()
					return nil, err
				}
				matchedComments[iid] = &m
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
		}
		if len(uncheckedIssueIDs) > 0 {
			found, err := findNewestMatchingComments(ctx, q, uncheckedIssueIDs, colPhrase)
			if err != nil {
				return nil, err
			}
			maps.Copy(matchedComments, found)
		}
	}

	// Check close-message matches on just the <= limit returned rows via
	// indexed event lookups instead of scanning close_messages_fts.
	inCloseSet := make(map[int64]bool, len(ranked))
	var checkCloseIDs []int64
	for i, c := range ranked {
		if !present[i] {
			continue
		}
		if c.inClose {
			inCloseSet[c.id] = true
		} else if anyCloses {
			checkCloseIDs = append(checkCloseIDs, c.id)
		}
	}
	if len(checkCloseIDs) > 0 {
		matchedClose, err := findMatchingCloseIssues(ctx, q, checkCloseIDs, colPhrase, closeFilter, closeArgs)
		if err != nil {
			return nil, err
		}
		for iid := range matchedClose {
			inCloseSet[iid] = true
		}
	}

	compact := out[:0]
	for i, c := range ranked {
		if !present[i] {
			continue
		}
		hit := out[i]
		cm := matchedComments[c.id]
		inClose := inCloseSet[c.id]
		if cm != nil {
			hit.MatchedIn = append(hit.MatchedIn, "comments")
		}
		if inClose {
			hit.MatchedIn = append(hit.MatchedIn, "close_message")
		}
		if cm != nil && !inClose {
			hit.MatchedComment = cm
		}
		compact = append(compact, hit)
	}

	if err := pageMatchedIn(ctx, colPhrase, "{}", compact); err != nil {
		return nil, err
	}
	return compact, nil
}

func findNewestMatchingComments(
	ctx context.Context,
	q readQuerier,
	issueIDs []int64,
	colPhrase string,
) (map[int64]*db.SearchCommentMatch, error) {
	encoded, err := json.Marshal(issueIDs)
	if err != nil {
		return nil, err
	}
	// Read comments for the page issues in newest-first order. When the page
	// issues have <= 500 comments total, match them in the in-memory probe FTS;
	// otherwise fall back to comments_fts filtered to these issue IDs.
	type commentRec struct {
		id      int64
		issueID int64
		body    string
	}
	rows, err := q.QueryContext(ctx, fmt.Sprintf(`SELECT c.id, c.issue_id, c.body
 FROM comments c
 WHERE c.issue_id IN (SELECT value FROM json_each(?))
 ORDER BY c.issue_id, %s DESC, c.id DESC
 LIMIT 501`, creationKeySQL("c")), string(encoded))
	if err != nil {
		return nil, err
	}
	var recs []commentRec
	for rows.Next() {
		var r commentRec
		if err := rows.Scan(&r.id, &r.issueID, &r.body); err != nil {
			_ = rows.Close()
			return nil, err
		}
		recs = append(recs, r)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}

	out := make(map[int64]*db.SearchCommentMatch)
	if len(recs) <= 500 {
		docs := make([]probeDoc, len(recs))
		for i, r := range recs {
			docs[i] = probeDoc{id: r.id, text: r.body}
		}
		matched, err := probeMatchDocs(ctx, colPhrase, docs)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if _, exists := out[r.issueID]; exists {
				continue
			}
			if matched[r.id] {
				out[r.issueID] = &db.SearchCommentMatch{ID: r.id, Body: r.body}
			}
		}
		return out, nil
	}

	// Mega-issue fallback: filter comments_fts scan to the page's issue IDs.
	ftsRows, err := q.QueryContext(ctx, fmt.Sprintf(`SELECT c.issue_id, c.id, c.body
 FROM comments_fts
 CROSS JOIN comments c ON c.id = comments_fts.rowid
 WHERE comments_fts MATCH ? AND c.issue_id + 0 IN (SELECT value FROM json_each(?))
 ORDER BY c.issue_id, %s DESC, c.id DESC`, creationKeySQL("c")), colPhrase, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = ftsRows.Close() }()
	for ftsRows.Next() {
		var iid int64
		var m db.SearchCommentMatch
		if err := ftsRows.Scan(&iid, &m.ID, &m.Body); err != nil {
			return nil, err
		}
		if _, exists := out[iid]; !exists {
			out[iid] = &m
		}
	}
	return out, ftsRows.Err()
}

func findMatchingCloseIssues(
	ctx context.Context,
	q readQuerier,
	issueIDs []int64,
	colPhrase string,
	closeFilter string,
	closeArgs []any,
) (map[int64]bool, error) {
	encoded, err := json.Marshal(issueIDs)
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, 2*(1+len(closeArgs)))
	args = append(args, string(encoded))
	args = append(args, closeArgs...)
	args = append(args, string(encoded))
	args = append(args, closeArgs...)
	// Split issue_id and detached issue_uid lookups into UNION branches so
	// SQLite uses idx_events_issue and idx_events_issue_uid_id directly.
	rows, err := q.QueryContext(ctx, `SELECT i.id, e.id, json_extract(e.payload, '$.message')
 FROM issues i
 JOIN events e ON e.issue_id = i.id
 JOIN projects p ON p.id = e.project_id
 WHERE i.id IN (SELECT value FROM json_each(?))
   AND e.type = 'issue.closed' AND json_type(e.payload, '$.message') = 'text'
   AND `+closeFilter+`
 UNION
 SELECT i.id, e.id, json_extract(e.payload, '$.message')
 FROM issues i
 JOIN events e ON e.issue_uid = i.uid AND e.issue_id IS NULL
 JOIN projects p ON p.id = e.project_id
 WHERE i.id IN (SELECT value FROM json_each(?))
   AND e.type = 'issue.closed' AND json_type(e.payload, '$.message') = 'text'
   AND `+closeFilter, args...)
	if err != nil {
		return nil, err
	}
	var docs []probeDoc
	eventToIssue := make(map[int64]int64)
	for rows.Next() {
		var iid, eid int64
		var msg string
		if err := rows.Scan(&iid, &eid, &msg); err != nil {
			_ = rows.Close()
			return nil, err
		}
		docs = append(docs, probeDoc{id: eid, text: msg})
		eventToIssue[eid] = iid
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(docs) == 0 {
		return nil, err
	}
	matchedEvents, err := probeMatchDocs(ctx, colPhrase, docs)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(matchedEvents))
	for eid := range matchedEvents {
		out[eventToIssue[eid]] = true
	}
	return out, nil
}

type probeDoc struct {
	id   int64
	text string
}

// probeMatchDocs evaluates colPhrase against small document sets using the
// in-memory FTS5 probe so tokenization matches the store's FTS5 tables.
func probeMatchDocs(ctx context.Context, match string, docs []probeDoc) (map[int64]bool, error) {
	probe, err := initializedSearchProbe(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := probe.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, doc := range docs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO query_fts(rowid, text) VALUES (?, ?)`, doc.id, textmatch.Fold(doc.text)); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid FROM query_fts WHERE query_fts MATCH ?`, match)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	matched := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		matched[id] = true
	}
	return matched, rows.Err()
}

func queryIssueFTSRowIDs(ctx context.Context, q readQuerier, match string) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT rowid FROM issues_fts WHERE issues_fts MATCH ?`, match)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func queryCommentFTSIssueIDs(ctx context.Context, q readQuerier, match string) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT c.issue_id FROM comments_fts CROSS JOIN comments c ON c.id = comments_fts.rowid WHERE comments_fts MATCH ?`, match)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func filterIssueIDs(ctx context.Context, q readQuerier, ids []int64, rowFilter string, filterArgs []any) ([]int64, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, 1+len(filterArgs))
	args = append(args, string(encoded))
	args = append(args, filterArgs...)
	rows, err := q.QueryContext(ctx, `SELECT i.id FROM issues i WHERE i.id IN (SELECT value FROM json_each(?)) `+rowFilter, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
