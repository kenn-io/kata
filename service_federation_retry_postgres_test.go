package kata

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

type separateRunnerLeaseStore struct {
	db.Storage
	postgres *pgstore.Store
}

func (s *separateRunnerLeaseStore) AcquireFederationRunnerLease(ctx context.Context) (func() error, bool, error) {
	return s.postgres.AcquireFederationRunnerLease(ctx)
}

func (s *separateRunnerLeaseStore) ValidateFederationRunnerLease(ctx context.Context) error {
	return s.postgres.ValidateFederationRunnerLease(ctx)
}

func TestServicePostgresFederationLogsLeaseRefusal(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	var logs testenv.SyncBuffer
	spoke, err := New(ctx, Config{
		DSN: dsn, Postgres: PostgresConfig{Schema: "federation_retry", SchemaMode: PostgresSchemaBootstrap},
		Auth: AuthConfig{TrustCallerAuthentication: true},
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })
	postgres := spoke.store.(*pgstore.Store)
	role := "federation_retry_" + strings.ToLower(spoke.store.InstanceUID())
	roleName := pgx.Identifier{role}.Sanitize()
	_, err = postgres.DB.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD 'test-password' CONNECTION LIMIT 0", roleName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := postgres.DB.ExecContext(context.WithoutCancel(ctx), "DROP ROLE "+roleName)
		require.NoError(t, err)
	})
	leasePostgres, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "federation_retry", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	ownerPool := leasePostgres.DB
	leaseURL, err := url.Parse(dsn)
	require.NoError(t, err)
	leaseURL.User = url.UserPassword(role, "test-password")
	leasePool, err := sql.Open("pgx", leaseURL.String())
	require.NoError(t, err)
	leasePostgres.DB = leasePool
	t.Cleanup(func() { require.NoError(t, leasePostgres.Close()); require.NoError(t, ownerPool.Close()) })
	spoke.store = &separateRunnerLeaseStore{Storage: spoke.store, postgres: leasePostgres}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- spoke.Run(runCtx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	//nolint:kennlint // sleeptest: wait for the worker to log PostgreSQL's refusal.
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "SQLSTATE 53300")
	}, 5*time.Second, 10*time.Millisecond)
	select {
	case err := <-done:
		done <- err
		t.Fatalf("service stopped after lease refusal: %v", err)
	default:
	}
}
