package pgstore

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/searchexcerpt"
)

// SearchFTS returns issues that contain all normalized query terms.
func (s *Store) SearchFTS(ctx context.Context, p db.SearchFTSParams) ([]db.SearchCandidate, error) {
	return s.searchFTS(ctx, searchFTSRequest{params: p})
}

// SearchFTSAny finds at least one normalized query term in title and body
// documents only. Comments don't contribute candidates, scores, or MatchedIn flags.
func (s *Store) SearchFTSAny(ctx context.Context, p db.SearchFTSParams) ([]db.SearchCandidate, error) {
	return s.searchFTS(ctx, searchFTSRequest{params: p, any: true})
}

type searchFTSRequest struct {
	params db.SearchFTSParams
	any    bool
}

// commentWordHits matches and ranks comments for each term.
const commentWordHits = `
 UNION ALL (SELECT i.id, terms.word, ts_rank_cd(c.tsv, terms.q), c.id, false
 FROM terms JOIN comments c ON c.tsv @@ terms.q JOIN issues i ON i.id = c.issue_id
 WHERE %[1]s)`

// closeMessages selects the close messages of each issue. Its text must match
// the expression of idx_events_close_message_search.
const closeMessages = ` CROSS JOIN events e
 JOIN projects p ON p.id = e.project_id
 JOIN issues i ON i.id = coalesce(e.issue_id, (SELECT id FROM issues WHERE uid = e.issue_uid))
 WHERE e.type = 'issue.closed' AND jsonb_typeof(e.payload::jsonb -> 'message') = 'string' AND %[1]s AND %[2]s`

// closeWordHits matches close messages for each term, without a score.
const closeWordHits = `
 UNION ALL
 SELECT i.id, terms.word, NULL, NULL, true
 FROM terms` + closeMessages + `
   AND kata_search_vector(regexp_replace(left((e.payload::jsonb ->> 'message') || ' ', 100001), '[^[:space:][:punct:]]*$', '')) @@ terms.q`

// bodyStart is the part of a long body that kata_search_vector indexes. The cut
// must match that function, so that a word cut in two never matches.
const bodyStart = `regexp_replace(left(i.body || ' ', 100001), '[^[:space:][:punct:]]*$', '')`

// substringHits matches words inside unspaced text. Titles rank above bodies and comments.
const substringHits = `
 UNION ALL
 SELECT i.id, terms.word, CASE WHEN strpos(lower(public.unaccent(i.title)), terms.needle) > 0 THEN 1e-9 ELSE 1e-12 END, NULL, false
 FROM terms CROSS JOIN issues i
 WHERE terms.needle IS NOT NULL AND (strpos(lower(public.unaccent(i.title)), terms.needle) > 0
    OR strpos(lower(public.unaccent(i.body)), terms.needle) > 0) AND %[1]s
 UNION ALL
 SELECT i.id, terms.word, 1e-12, c.id, false
 FROM terms CROSS JOIN comments c JOIN issues i ON i.id = c.issue_id
 WHERE terms.needle IS NOT NULL AND strpos(lower(public.unaccent(c.body)), terms.needle) > 0 AND %[1]s
 UNION ALL
 SELECT i.id, terms.word, NULL, NULL, true
 FROM terms` + closeMessages + `
   AND terms.needle IS NOT NULL
   AND strpos(lower(public.unaccent(e.payload::jsonb ->> 'message')), terms.needle) > 0`

func (s *Store) searchFTS(ctx context.Context, request searchFTSRequest) ([]db.SearchCandidate, error) {
	queryText := strings.TrimSpace(request.params.Query)
	if queryText == "" {
		return nil, nil
	}
	limit := request.params.Limit
	if limit <= 0 {
		limit = 20
	} else if limit > 200 && !request.params.StableOrder {
		limit = 200
	}
	fields, runs := searchexcerpt.SearchWords(queryText, !request.any)
	words, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("search fts: %w", err)
	}
	predicateArgs := []any{string(words)}
	bind := numberedArg(&predicateArgs)
	var rowFilter strings.Builder
	if request.any || request.params.ProjectID != 0 {
		rowFilter.WriteString("i.project_id = " + bind(request.params.ProjectID))
	} else {
		rowFilter.WriteString("i.project_id IN (SELECT id FROM projects WHERE deleted_at IS NULL)")
		if ids := request.params.AllowedProjectIDs; ids != nil {
			rowFilter.WriteString(" AND i.project_id = ANY(" + bind(ids) + "::bigint[])")
		}
	}
	if !request.params.IncludeDeleted {
		rowFilter.WriteString("\n   AND i.deleted_at IS NULL")
	}
	if request.params.Status != "" {
		rowFilter.WriteString("\n   AND i.status = " + bind(request.params.Status))
	}
	// Label predicates mirror ListIssues (AND across Labels, exclusion for
	// ExcludeLabels) and live in the candidate row selection, so they narrow
	// the result set before LIMIT rather than after.
	for _, label := range request.params.Labels {
		rowFilter.WriteString("\n   AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = " + bind(strings.ToLower(label)) + ")")
	}
	for _, label := range request.params.ExcludeLabels {
		rowFilter.WriteString("\n   AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = " + bind(strings.ToLower(label)) + ")")
	}
	var scopeFilter strings.Builder
	if allowed, ok := allowedIssueIDsPredicate(request.params.AllowedIssueIDs, bind); ok {
		scopeFilter.WriteString("\n   AND " + allowed)
	}
	rowFilter.WriteString("\n   AND " + authorizedIssuePredicateWith(ctx, "i.project_id", bind))
	if scope := request.params.IssueScope; scope != nil {
		// Reuse the project parameter wherever the members CTE needs it.
		scopeFilter.WriteString("\n   AND i.id IN (" + strings.NewReplacer("$1", bind(scope.RootIssueUID), "$2", bind(scope.ProjectUID)).Replace(issueScopeMembersCTE) + " SELECT id FROM scope_members)")
	}
	rowFilter.WriteString(scopeFilter.String())
	if after := request.params.After; after != nil {
		rowFilter.WriteString("\n   AND (i.created_at,i.id) > (" + bind(formatStoredTime(after.CreatedAt)) + "," + bind(after.ID) + ")")
	}
	// Match split words as a phrase. Original lexemes have no positions,
	// so require all of them without checking their order.
	termQuery := "phraseto_tsquery('kata_simple_unaccent', kata_search_text(value)) || plainto_tsquery('kata_simple_unaccent', value)"
	minimum := "(SELECT count(*) FROM terms)"
	if request.any {
		// Similarity ignores word order, so any single word retrieves a candidate.
		termQuery = "quote_literal(unnest(tsvector_to_array(kata_search_vector(value))))::tsquery"
		minimum = "1"
	}
	historyHits := ""
	phraseTerms := ""
	if !request.any {
		eventFilter := authorizedEventPredicate(ctx, &predicateArgs)
		if request.params.CurrentProjectClosesOnly {
			eventFilter += " AND e.project_id = i.project_id"
		}
		// Federation can supply a related issue even on a close event.
		if scopeFilter.Len() != 0 {
			eventFilter += ` AND ((e.related_issue_id IS NULL AND coalesce(e.related_issue_uid,'') = '')
 OR EXISTS (SELECT 1 FROM issues i WHERE i.id = e.related_issue_id` + scopeFilter.String() + "))"
		}
		historyHits = fmt.Sprintf(commentWordHits+closeWordHits, rowFilter.String(), eventFilter)
		if len(runs) > 0 {
			input, err := json.Marshal(runs)
			if err != nil {
				return nil, err
			}
			phraseTerms = `
 UNION ALL
 SELECT DISTINCT lower(value), phraseto_tsquery('kata_simple_unaccent', kata_search_text(value)) || phraseto_tsquery('kata_simple_unaccent', value), lower(public.unaccent(value))
 FROM jsonb_array_elements_text(` + bind(string(input)) + `::jsonb)`
			historyHits += fmt.Sprintf(substringHits, rowFilter.String(), eventFilter)
		}
	}

	order := "candidates.score DESC NULLS LAST, i.id DESC"
	pageOrder := "score DESC NULLS LAST, doc_key DESC"
	if request.params.StableOrder {
		order = "i.created_at ASC, i.id ASC"
		pageOrder = "(SELECT i.created_at FROM issues i WHERE i.id = candidates.doc_key) ASC, doc_key ASC"
	}
	// Keep NULL until after sorting: a body match can rank zero past the position limit.
	// OFFSET 0 builds the vectors of each result once instead of once per term.
	// kata_search_vector can index a body with its title by the separated words at
	// the start, but the body alone by its original words, so check the start too.
	// Only the stored data decides whether the issue's own text matches.
	query := fmt.Sprintf(`WITH words AS (
 SELECT %s AS q
 FROM jsonb_array_elements_text($1::jsonb)
), terms AS (
 SELECT DISTINCT q::text AS word, q, NULL::text AS needle FROM words WHERE numnode(q) > 0%s
), hits AS (
 SELECT i.id AS issue_id, terms.word, ts_rank_cd(h.tsv, terms.q) AS score, NULL::bigint AS comment_id, false AS in_close
 FROM terms CROSS JOIN issues_search h JOIN issues i ON i.id = h.issue_id
 WHERE h.tsv @@ terms.q AND %s
   AND (strpos(terms.q::text, '<') = 0 OR kata_search_vector(i.title) @@ terms.q
        OR (length(i.body) > 100000 AND kata_search_vector(`+bodyStart+`) @@ terms.q)
        OR kata_search_vector(i.body) @@ terms.q)%s
), word_hits AS (
 SELECT issue_id, word, max(score) AS score, bool_or(in_close) AS in_close
 FROM hits GROUP BY issue_id, word
), candidates AS (
 SELECT issue_id AS doc_key, CASE WHEN count(score) = count(*) THEN sum(score) END AS score,
        bool_or(in_close) AS in_close
 FROM word_hits GROUP BY issue_id HAVING count(*) >= %s
), page AS MATERIALIZED (
 SELECT * FROM candidates ORDER BY %s LIMIT %s
)
SELECT `+issueColumns+`,
       coalesce(candidates.score, 0),
       EXISTS (SELECT 1 FROM terms WHERE vectors.title @@ terms.q OR (terms.needle IS NOT NULL AND strpos(lower(public.unaccent(i.title)), terms.needle) > 0)) AS in_title,
       EXISTS (SELECT 1 FROM terms WHERE (stored.tsv @@ terms.q AND (vectors.body_start @@ terms.q OR vectors.body @@ terms.q)) OR (terms.needle IS NOT NULL AND strpos(lower(public.unaccent(i.body)), terms.needle) > 0)) AS in_body,
       coalesce(matched.id,0), coalesce(matched.body,''), candidates.in_close
 FROM page AS candidates
 JOIN issues i ON i.id = candidates.doc_key
 LEFT JOIN issues_search stored ON stored.issue_id = i.id
 CROSS JOIN LATERAL (SELECT kata_search_vector(i.title) AS title, kata_search_vector(i.body) AS body,
       CASE WHEN length(i.body) > 100000 THEN kata_search_vector(`+bodyStart+`) END AS body_start OFFSET 0) vectors`+db.SearchCommentJoin+`
 JOIN projects p ON p.id = i.project_id
 ORDER BY %s`, termQuery, phraseTerms, rowFilter.String(), historyHits, minimum, pageOrder, bind(limit), instantKeySQL("c", "created_at"), order)
	rows, err := s.QueryContext(ctx, query, predicateArgs...)
	if err != nil {
		return nil, fmt.Errorf("search fts: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()

	var candidates []db.SearchCandidate
	for rows.Next() {
		var issue db.Issue
		var assignmentExpiresOn, closedAt, deletedAt storedNullTime
		var score float64
		var comment db.SearchCommentMatch
		var inTitle, inBody, inClose bool
		destinations := append(issueDestinations(&issue, &assignmentExpiresOn, &closedAt, &deletedAt),
			&score, &inTitle, &inBody, &comment.ID, &comment.Body, &inClose)
		if err := rows.Scan(destinations...); err != nil {
			return nil, fmt.Errorf("scan search candidate: %w", mapSQLError(err, nil))
		}
		issue.AssignmentExpiresOn = assignmentExpiresOn.Time
		issue.ClosedAt = closedAt.Time
		issue.DeletedAt = deletedAt.Time
		handle, _ := db.IssueTeammate(issue.Metadata)
		issue.SourceFallback(issue.Author, handle)
		db.RecordExposedIssue(ctx, issue.ID)
		matchedIn := make([]string, 0, 4)
		if inTitle {
			matchedIn = append(matchedIn, "title")
		}
		if inBody {
			matchedIn = append(matchedIn, "body")
		}
		if comment.ID != 0 {
			matchedIn = append(matchedIn, "comments")
		}
		if inClose {
			matchedIn = append(matchedIn, "close_message")
		}
		hit := db.SearchCandidate{Issue: issue, Score: score, MatchedIn: matchedIn}
		if comment.ID != 0 && len(matchedIn) == 1 {
			hit.MatchedComment = &comment
		}
		candidates = append(candidates, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search candidates: %w", mapSQLError(err, nil))
	}
	return candidates, nil
}

// SearchComments fills in matching comment details for the current page of hits.
func (s *Store) SearchComments(ctx context.Context, p db.SearchFTSParams, hits []db.SearchCandidate) error {
	return db.ReadSearchComments(ctx, s, p, hits, func(b *strings.Builder, args *[]any) {
		appendAllowedIssueIDsPostgresBuilder(b, args, p.AllowedIssueIDs)
		appendIssueScopePostgres(b, args, p.IssueScope)
	})
}
