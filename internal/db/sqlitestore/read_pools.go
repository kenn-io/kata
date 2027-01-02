package sqlitestore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// readPools routes reads by the request they serve. The embedded pool serves
// reads and background work. Requests that change state look things up before
// and after they write, so those lookups get a pool of their own: otherwise a
// few slow searches or digests hold every connection and block each write.
type readPools struct {
	*sql.DB
	mutation *sql.DB
}

// openReadPools opens both pools on dsn. Neither connects until it is used.
func openReadPools(dsn string) (*readPools, error) {
	general, err := openQueuedSQLite(dsn)
	if err != nil {
		return nil, err
	}
	general.SetMaxOpenConns(sqliteMaxReadOpenConns)
	general.SetMaxIdleConns(sqliteMaxReadOpenConns)
	mutation, err := openQueuedSQLite(dsn)
	if err != nil {
		return nil, errors.Join(err, general.Close())
	}
	return &readPools{DB: general, mutation: mutation}, nil
}

func (p *readPools) pool(ctx context.Context) *sql.DB {
	if db.IsMutationRequest(ctx) {
		return p.mutation
	}
	return p.DB
}

func (p *readPools) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return p.pool(ctx).QueryContext(ctx, query, args...)
}

func (p *readPools) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return p.pool(ctx).QueryRowContext(ctx, query, args...)
}

func (p *readPools) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return p.pool(ctx).BeginTx(ctx, opts)
}

func (p *readPools) Close() error {
	return errors.Join(p.DB.Close(), p.mutation.Close())
}
