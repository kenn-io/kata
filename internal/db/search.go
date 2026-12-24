package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Keep the index's match boundaries until after whitespace normalization.
// A native window of 16 tokens can exceed 160 characters before the first hit.
const (
	SearchMatchStart = "\x01+\x02"
	SearchMatchEnd   = "\x01-\x02"
)

// SearchCommentExcerpt removes the native match markers and keeps the first
// matched term in view even when the surrounding tokens are very long.
func SearchCommentExcerpt(snippet string) string {
	const limit = 160
	snippet = strings.Join(strings.Fields(snippet), " ")
	before, rest, marked := strings.Cut(snippet, SearchMatchStart)
	term, _, _ := strings.Cut(rest, SearchMatchEnd)
	plain := strings.ReplaceAll(strings.ReplaceAll(snippet, SearchMatchStart, ""), SearchMatchEnd, "")
	runes := []rune(plain)
	if len(runes) <= limit {
		return plain
	}
	if !marked {
		return strings.TrimSpace(string(runes[:limit]))
	}
	context := max(0, limit-utf8.RuneCountInString(term))
	start := min(len(runes)-limit, max(0, utf8.RuneCountInString(before)-context/2))
	return strings.TrimSpace(string(runes[start : start+limit]))
}

// ReadSearchComments reads only the selected page. A peer can lengthen a handle
// only if it shares the suffix and is visible independently of search filters.
func ReadSearchComments(ctx context.Context, q SpokeNameReader, p SearchFTSParams, hits []SearchCandidate, text string, args []any, scope func(*strings.Builder, *[]any)) (map[int64]*SearchCommentMatch, error) {
	matches := make(map[int64]*SearchCommentMatch)
	issueUIDs := make(map[int64]string)
	var ids []string
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	for _, hit := range hits {
		if m := hit.MatchedComment; m != nil {
			ids = append(ids, bind(m.ID))
			issueUIDs[m.ID] = hit.Issue.UID
			*m = SearchCommentMatch{ID: m.ID}
			matches[m.ID] = m
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// CROSS JOIN keeps SQLite on the selected comment IDs without planner statistics.
	var query strings.Builder
	query.WriteString(`SELECT c.id,c.uid,src.uid,` + text + `,peer.uid
 FROM comments c CROSS JOIN issues src CROSS JOIN projects p
 LEFT JOIN comments peer ON lower(substr(peer.uid,21))=lower(substr(c.uid,21)) AND peer.id<>c.id
 AND (peer.issue_id=src.id OR EXISTS (SELECT 1 FROM issues i WHERE i.id=peer.issue_id AND i.project_id=src.project_id AND i.deleted_at IS NULL`)
	scope(&query, &args)
	query.WriteString(")) WHERE src.id=c.issue_id AND p.id=src.project_id AND c.id IN (" + strings.Join(ids, ",") + ") AND src.project_id=" + bind(p.ProjectID) + " AND p.deleted_at IS NULL AND " + AuthorizedProjectPredicate(ctx, "p.uid", bind))
	if !p.IncludeDeleted {
		query.WriteString(" AND src.deleted_at IS NULL")
	}
	rows, err := q.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var uid, issueUID, body string
		var peer sql.NullString
		if err := rows.Scan(&id, &uid, &issueUID, &body, &peer); err != nil {
			return nil, err
		}
		if issueUIDs[id] != issueUID {
			continue
		}
		m := matches[id]
		if m.UID == "" {
			m.UID = uid
			m.Excerpt = body
			m.SuffixPeerUIDs = []string{uid}
		}
		if peer.Valid {
			m.SuffixPeerUIDs = append(m.SuffixPeerUIDs, peer.String)
		}
	}
	return matches, rows.Err()
}

// SearchSubstringExcerpt centers a match inside an unspaced run that the
// full-text tokenizer treats as one word.
func SearchSubstringExcerpt(body string, runs []string) string {
	for _, run := range runs {
		if run == "" {
			continue
		}
		folded := strings.ToLower(body)
		if at := strings.Index(folded, strings.ToLower(run)); at >= 0 {
			start := utf8.RuneCountInString(folded[:at])
			end := start + utf8.RuneCountInString(run)
			chars := []rune(body)
			return SearchCommentExcerpt(string(chars[:start]) + SearchMatchStart + string(chars[start:end]) + SearchMatchEnd + string(chars[end:]))
		}
	}
	return ""
}
