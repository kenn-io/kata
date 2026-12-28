package db

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/searchexcerpt"
	"go.kenn.io/kit/search/textmatch"
)

// FoldSearchWords splits text into distinct folded query words.
func FoldSearchWords(text string) []string {
	words := strings.Fields(text)
	for i := range words {
		words[i] = textmatch.Fold(words[i])
	}
	slices.Sort(words)
	return slices.Compact(words)
}

// SearchCommentJoin selects the newest matching comment for each issue on the page.
const SearchCommentJoin = `
 LEFT JOIN comments matched ON matched.id = (
  SELECT c.id FROM hits h JOIN comments c ON c.id = h.comment_id
  WHERE h.issue_id = candidates.doc_key
  ORDER BY %s DESC, c.id DESC LIMIT 1
 )`

// ReadSearchComments reads only the selected page. A peer can lengthen a handle
// only if it shares the suffix and is visible independently of search filters.
func ReadSearchComments(ctx context.Context, q SpokeNameReader, p SearchFTSParams, hits []SearchCandidate, scope func(*strings.Builder, *[]any)) error {
	var args []any
	matches := make(map[int64]*SearchCommentMatch)
	issueUIDs := make(map[int64]string)
	var ids []string
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	for _, hit := range hits {
		if m := hit.MatchedComment; m != nil {
			ids = append(ids, strconv.FormatInt(m.ID, 10))
			issueUIDs[m.ID] = hit.Issue.UID
			*m = SearchCommentMatch{ID: m.ID, Body: m.Body}
			matches[m.ID] = m
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// CROSS JOIN keeps SQLite on the selected comment IDs without planner statistics.
	var query strings.Builder
	query.WriteString(`SELECT c.id,c.uid,src.uid,peer.uid
 FROM comments c CROSS JOIN issues src CROSS JOIN projects p
 LEFT JOIN comments peer ON lower(substr(peer.uid,21))=lower(substr(c.uid,21)) AND peer.id<>c.id
 AND (peer.issue_id=src.id OR EXISTS (SELECT 1 FROM issues i WHERE i.id=peer.issue_id AND i.project_id=src.project_id AND i.deleted_at IS NULL`)
	scope(&query, &args)
	query.WriteString(")) WHERE src.id=c.issue_id AND p.id=src.project_id AND c.id IN (" + strings.Join(ids, ",") + ") AND p.deleted_at IS NULL AND " + AuthorizedProjectPredicate(ctx, "p.uid", bind))
	if p.ProjectID != 0 {
		query.WriteString(" AND src.project_id=" + bind(p.ProjectID))
	}
	if !p.IncludeDeleted {
		query.WriteString(" AND src.deleted_at IS NULL")
	}
	rows, err := q.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var uid, issueUID string
		var peer sql.NullString
		if err := rows.Scan(&id, &uid, &issueUID, &peer); err != nil {
			return err
		}
		m := matches[id]
		if m == nil || issueUIDs[id] != issueUID {
			continue
		}
		if m.UID == "" {
			m.UID = uid
			m.Excerpt = searchexcerpt.Excerpt(p.Query, m.Body)
			m.SuffixPeerUIDs = []string{uid}
		}
		if peer.Valid {
			m.SuffixPeerUIDs = append(m.SuffixPeerUIDs, peer.String)
		}
	}
	return rows.Err()
}
