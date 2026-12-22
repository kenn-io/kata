package sqlitestore

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
)

// statementCacheSize bounds the compiled statements one connection keeps.
// Queries with a variable number of placeholders each count separately.
const statementCacheSize = 128

// sqliteStmt is the driver statement surface modernc implements.
type sqliteStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

// sqliteRows is the driver row surface modernc implements. cachedRows embeds
// it so database/sql still sees the column type methods.
type sqliteRows interface {
	driver.Rows
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

// statementCache keeps a connection's compiled statements. modernc compiles
// the SQL again on every ExecContext and QueryContext call, and compiling
// costs more than running most of the store's statements. SQLite recompiles a
// kept statement by itself after a schema change. Like the connection that
// owns it, the cache is never used concurrently.
type statementCache struct {
	idle  map[string]sqliteStmt
	order []string // Idle queries, least recently used first.
}

// cacheableStatement limits the cache to statements the store repeats. Schema
// changes, pragmas, and transaction control run once or keep no plan.
func cacheableStatement(query string) bool {
	word, _ := nextSQLWord(query)
	switch strings.ToUpper(word) {
	case "SELECT", "WITH", "VALUES", "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	}
	return false
}

// take removes the statement for query from the cache, or compiles it. The
// caller owns it until put, so a query still being read is compiled again
// instead of being reset under its reader.
func (s *statementCache) take(ctx context.Context, conn driver.ConnPrepareContext, query string) (sqliteStmt, error) {
	if stmt, ok := s.idle[query]; ok {
		s.remove(query)
		return stmt, nil
	}
	prepared, err := conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	stmt, ok := prepared.(sqliteStmt)
	if !ok {
		_ = prepared.Close()
		return nil, fmt.Errorf("sqlite driver statement %T lacks context support", prepared)
	}
	return stmt, nil
}

// put returns a finished statement and closes the one it displaces.
func (s *statementCache) put(query string, stmt sqliteStmt) error {
	if _, ok := s.idle[query]; ok {
		return stmt.Close()
	}
	if s.idle == nil {
		s.idle = make(map[string]sqliteStmt)
	}
	s.idle[query] = stmt
	s.order = append(s.order, query)
	if len(s.order) <= statementCacheSize {
		return nil
	}
	oldest := s.order[0]
	evicted, ok := s.idle[oldest]
	s.remove(oldest)
	if !ok {
		return nil
	}
	return evicted.Close()
}

func (s *statementCache) remove(query string) {
	delete(s.idle, query)
	for i, candidate := range s.order {
		if candidate == query {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func (s *statementCache) close() {
	for _, stmt := range s.idle {
		_ = stmt.Close()
	}
	s.idle, s.order = nil, nil
}

func (s *statementCache) exec(ctx context.Context, conn sqliteConn, query string, args []driver.NamedValue) (driver.Result, error) {
	if !cacheableStatement(query) {
		return conn.ExecContext(ctx, query, args)
	}
	stmt, err := s.take(ctx, conn, query)
	if err != nil {
		return nil, err
	}
	result, err := stmt.ExecContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	if err := s.put(query, stmt); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *statementCache) query(ctx context.Context, conn sqliteConn, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !cacheableStatement(query) {
		return conn.QueryContext(ctx, query, args)
	}
	stmt, err := s.take(ctx, conn, query)
	if err != nil {
		return nil, err
	}
	inner, err := stmt.QueryContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	rows, ok := inner.(sqliteRows)
	if !ok {
		_ = inner.Close()
		_ = stmt.Close()
		return nil, fmt.Errorf("sqlite driver rows %T lack column types", inner)
	}
	return &cachedRows{sqliteRows: rows, cache: s, query: query, stmt: stmt}, nil
}

// cachedRows returns its statement to the cache when the reader finishes.
type cachedRows struct {
	sqliteRows
	cache *statementCache
	query string
	stmt  sqliteStmt
}

func (r *cachedRows) Close() error {
	err := r.sqliteRows.Close()
	if r.stmt == nil {
		return err
	}
	stmt := r.stmt
	r.stmt = nil
	if err != nil {
		_ = stmt.Close()
		return err
	}
	return r.cache.put(r.query, stmt)
}
