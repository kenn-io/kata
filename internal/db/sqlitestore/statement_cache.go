package sqlitestore

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
)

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
	driver.RowsColumnScanner
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

// statementCache keeps one transaction's compiled statements. modernc compiles
// the SQL again on every ExecContext and QueryContext call, and compiling
// costs more than running most of the store's statements. SQLite recompiles a
// kept statement by itself after a schema change. Like the connection that
// owns it, the cache is never used concurrently.
type statementCache struct {
	idle       map[string]sqliteStmt
	generation uint64 // Rows may outlive the transaction that opened them.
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
		delete(s.idle, query)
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

// Keep only the first statement returned by nested reads of the same SQL.
func (s *statementCache) put(query string, stmt sqliteStmt) error {
	if s.idle[query] != nil {
		return stmt.Close()
	}
	if s.idle == nil {
		s.idle = make(map[string]sqliteStmt)
	}
	s.idle[query] = stmt
	return nil
}

func (s *statementCache) close() {
	for _, stmt := range s.idle {
		_ = stmt.Close()
	}
	s.idle = nil
	s.generation++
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
	return &cachedRows{sqliteRows: rows, cache: s, generation: s.generation, query: query, stmt: stmt}, nil
}

// cachedRows returns its statement to the cache when the reader finishes.
type cachedRows struct {
	sqliteRows
	cache      *statementCache
	generation uint64
	query      string
	stmt       sqliteStmt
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
	if r.generation != r.cache.generation {
		return stmt.Close()
	}
	return r.cache.put(r.query, stmt)
}
