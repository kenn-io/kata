package vector

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/sqlquery"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// QueryWindow is a bounded candidate page plus the score of the next raw KNN
// candidate when one exists. SQLite's probe is read before freshness joins, so
// a stale row cannot make a still-full raw window look exhausted. PostgreSQL's
// KNN query applies those joins before LIMIT, making its probe eligible by
// construction. Hits never contains more than the requested limit; the probe
// is metadata only.
type QueryWindow struct {
	Hits       []kitvec.Hit[string]
	ProbeScore float32
	HasProbe   bool
}

// Query runs cosine KNN against a single generation and returns chunk-level
// hits (callers roll up with kitvec.RollupByDocument). It deliberately does
// not use kitvec.Search: kata serves exactly one generation (the building one
// must not answer mid-fill) and embeds the query once under a tight timeout.
func (ix *Index) Query(ctx context.Context, key string, query kitvec.Vector, limit int) ([]kitvec.Hit[string], error) {
	if limit <= 0 {
		return nil, nil
	}
	if ix.pg != nil {
		return ix.pgStore.QueryGenerationWithPredicate(ctx, key, query, limit, projectPredicate(ctx))
	}
	if _, restricted := db.AuthorizedProjects(ctx); restricted {
		return ix.queryAuthorizedSQLite(ctx, ix.documentStore, key, query, limit)
	}
	candidates, err := ix.store.BuildCandidateQuery(ctx, ix.db, key, query, sqlitevec.CandidateQuery{CandidateLimit: limit})
	if err != nil {
		return nil, fmt.Errorf("vector: query generation %s: %w", key, err)
	}
	return candidates.All(ctx, ix.db, func(rows *sql.Rows) (kitvec.Hit[string], error) {
		var hit kitvec.Hit[string]
		var distance float64
		if err := rows.Scan(&hit.Doc, &hit.ChunkIndex, &hit.Revision, &distance); err != nil {
			return hit, err
		}
		score, err := sqlitevec.ScoreFromDistance(distance)
		if err != nil {
			return hit, err
		}
		hit.Score = score
		return hit, nil
	})
}

// QueryWithProbe returns at most limit hits and, when the candidate window is
// not exhausted, the score immediately beyond its raw KNN boundary.
// PostgreSQL applies freshness joins before LIMIT, so one extra ordinary hit
// is the probe. SQLite's vec0 KNN must apply LIMIT before those joins;
// Kit reads the raw slot directly so filtered stale rows cannot
// hide exhaustion state.
func (ix *Index) QueryWithProbe(ctx context.Context, key string, query kitvec.Vector, limit int) (QueryWindow, error) {
	if limit <= 0 {
		return QueryWindow{}, nil
	}
	_, restricted := db.AuthorizedProjects(ctx)
	if ix.pg != nil || restricted {
		hits, err := ix.Query(ctx, key, query, limit+1)
		if err != nil {
			return QueryWindow{}, err
		}
		return windowWithProbe(hits, limit), nil
	}

	window, err := ix.store.QueryGenerationWindow(ctx, key, query, limit)
	if err != nil {
		return QueryWindow{}, err
	}
	return QueryWindow{Hits: window.Hits, ProbeScore: window.ProbeScore, HasProbe: window.HasProbe}, nil
}

func projectPredicate(ctx context.Context) sqlquery.Predicate {
	var args []any
	predicate := db.AuthorizedProjectPredicate(ctx, "d.project_uid", func(value any) string { args = append(args, value); return "?" })
	return sqlquery.Predicate{SQL: predicate, Args: args}
}

func windowWithProbe(hits []kitvec.Hit[string], limit int) QueryWindow {
	window := QueryWindow{Hits: hits}
	if len(hits) > limit {
		window.ProbeScore = hits[limit].Score
		window.HasProbe = true
		window.Hits = hits[:limit]
	}
	return window
}

// QueryCommentsWithProbe returns current comment chunks keyed by their parent
// issue, ready for the same best-chunk rollup as issue hits.
func (ix *Index) QueryCommentsWithProbe(ctx context.Context, key string, query kitvec.Vector, limit int) (QueryWindow, error) {
	if !ix.commentsEnabled.Load() || limit <= 0 {
		return QueryWindow{}, nil
	}
	state, err := ix.generationState(ctx, ix.comments, key)
	if err != nil || state != string(kitvec.StateActive) {
		return QueryWindow{}, err
	}
	var hits []kitvec.Hit[string]
	if ix.pg == nil {
		hits, err = ix.queryAuthorizedSQLite(ctx, ix.comments, key, query, limit+1)
	} else {
		hits, err = ix.queryPostgresComments(ctx, key, query, limit+1)
	}
	if err != nil {
		return QueryWindow{}, err
	}
	return windowWithProbe(hits, limit), nil
}

func (ix *Index) queryPostgresComments(ctx context.Context, key string, query kitvec.Vector, limit int) ([]kitvec.Hit[string], error) {
	// Keep the revision-filtered candidates and their parent lookup on one
	// snapshot, even if a refresh reparents a comment between the two reads.
	tx, err := ix.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hits, err := ix.comments.pgStore.QueryGenerationWithPredicateTx(ctx, tx, key, query, limit, projectPredicate(ctx))
	if err != nil || len(hits) == 0 {
		return nil, err
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.Doc
	}
	owners, err := ix.commentOwners(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for i, h := range hits {
		hits[i].Doc = owners[h.Doc].issueUID
	}
	return hits, tx.Commit()
}

type commentOwner struct{ issueUID, projectUID string }

func (ix *Index) commentRows(ctx context.Context, q sqlquery.Queryer, columns string, ids []string) (*sql.Rows, error) {
	if ix.pg != nil {
		return q.QueryContext(ctx, `SELECT `+columns+` FROM comment_vector_mirror WHERE comment_uid=ANY($1::text[])`, ids)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	return q.QueryContext(ctx, `SELECT `+columns+` FROM comment_mirror WHERE comment_uid IN (SELECT value FROM json_each(?))`, string(encoded))
}

func (ix *Index) commentOwners(ctx context.Context, q sqlquery.Queryer, ids []string) (map[string]commentOwner, error) {
	rows, err := ix.commentRows(ctx, q, "comment_uid,issue_uid,project_uid", ids)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]commentOwner, len(ids))
	for rows.Next() {
		var uid string
		var owner commentOwner
		if err := rows.Scan(&uid, &owner.issueUID, &owner.projectUID); err != nil {
			return nil, err
		}
		out[uid] = owner
	}
	return out, rows.Err()
}
