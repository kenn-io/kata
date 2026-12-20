package testenv

import (
	"context"
	"testing"

	"go.kenn.io/kata/internal/testenv/pgenv"
)

// PostgresTemplate creates isolated databases from a prepared template.
type PostgresTemplate = pgenv.PostgresTemplate

// NewPostgresTemplate returns a reusable database template.
func NewPostgresTemplate(prepare func(context.Context, string) error) *PostgresTemplate {
	return pgenv.NewPostgresTemplate(prepare)
}

// NewPostgresContainer creates an isolated PostgreSQL test database.
//
//nolint:revive // t is the canonical first arg for testing helpers
func NewPostgresContainer(t *testing.T, ctx context.Context) (string, func()) {
	return pgenv.NewPostgresContainer(t, ctx)
}

// NewPostgresWithPgvectorContainer creates a database with pgvector installed.
//
//nolint:revive // t is the canonical first arg for testing helpers
func NewPostgresWithPgvectorContainer(t *testing.T, ctx context.Context) (string, func()) {
	return pgenv.NewPostgresWithPgvectorContainer(t, ctx)
}

// NewPlainPostgresContainer creates a database without third-party extensions.
//
//nolint:revive // t is the canonical first arg for testing helpers
func NewPlainPostgresContainer(t *testing.T, ctx context.Context) (string, func()) {
	return pgenv.NewPlainPostgresContainer(t, ctx)
}
