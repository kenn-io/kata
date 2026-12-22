package db

import (
	"context"
	"database/sql"
)

// LookupFindingKey returns the unique match with its retained attribution.
func LookupFindingKey(ctx context.Context, tx *sql.Tx, query string, issueID int64, key string,
	scan func(*sql.Rows) (Comment, error), bind func(int) string, uidExpr string,
) (*Comment, error) {
	if key == "" {
		return nil, nil
	}
	comment, err := lookupUniqueFinding(ctx, tx, query, issueID, key, scan)
	if err != nil || comment == nil {
		return nil, err
	}
	if err := HydrateCommentDisplays(ctx, tx.QueryContext, []*Comment{comment}, bind, uidExpr); err != nil {
		return nil, err
	}
	return comment, nil
}

// Close the result before reading display history on the same transaction.
func lookupUniqueFinding(ctx context.Context, tx *sql.Tx, query string, issueID int64, key string, scan func(*sql.Rows) (Comment, error)) (*Comment, error) {
	rows, err := tx.QueryContext(ctx, query, issueID, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	comment, err := scan(rows)
	if err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, ErrAmbiguousFindingKey
	}
	return &comment, rows.Err()
}
