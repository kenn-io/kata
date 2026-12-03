package kata

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

type federationRetryLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *federationRetryLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *federationRetryLog) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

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

func TestServicePostgresFederationRecoversAfterLeaseRefusal(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	hub, err := New(ctx, Config{DSN: filepath.Join(t.TempDir(), "hub.db"), Auth: AuthConfig{TrustCallerAuthentication: true}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	hubServer := httptest.NewServer(hub.Handler())
	t.Cleanup(hubServer.Close)
	hubProject, err := hub.store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	hubBinding, err := hub.store.EnableProjectFederation(ctx, hubProject.ID, "example-user")
	require.NoError(t, err)

	var logs federationRetryLog
	credentials := newServiceFederationCredentialStore()
	spoke, err := New(ctx, Config{
		DSN: dsn, Postgres: PostgresConfig{Schema: "federation_retry", SchemaMode: PostgresSchemaBootstrap},
		Auth: AuthConfig{TrustCallerAuthentication: true}, FederationCredentials: credentials,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })
	postgres := spoke.store.(*pgstore.Store)
	workerIssue := seedExpiredWorkerClaim(ctx, t, spoke)
	spokeProject, err := spoke.store.CreateProjectWithUID(ctx, "spoke-project", hubProject.UID)
	require.NoError(t, err)
	enrollment, err := hub.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.store.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "pull,push", Actor: "example-user",
	})
	require.NoError(t, err)
	_, err = spoke.store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeProject.ID, Role: db.FederationRoleSpoke, HubURL: hubServer.URL, HubProjectID: hubProject.ID,
		HubProjectUID: hubProject.UID, ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		PushEnabled: true, Actor: "example-user", AllowInsecure: true, Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(ctx, spokeProject.UID, FederationCredential{
		HubURL: hubServer.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, AllowInsecure: true,
	}))
	issue, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spokeProject.ID, Title: "sync after refusal", Author: "example-user"})
	require.NoError(t, err)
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
	require.Contains(t, logs.String(), "kata federation worker")
	//nolint:kennlint // sleeptest: wait for the independent timed-claim worker's database update.
	require.Eventually(t, func() bool {
		var released bool
		err := postgres.DB.QueryRowContext(ctx, `SELECT released_at IS NOT NULL FROM federation_retry.issue_claims WHERE issue_uid = $1`, workerIssue.UID).Scan(&released)
		return err == nil && released
	}, 5*time.Second, 10*time.Millisecond, "timed-claim worker must continue during lease refusal")
	_, err = postgres.DB.ExecContext(ctx, "ALTER ROLE "+roleName+" CONNECTION LIMIT -1")
	require.NoError(t, err)
	//nolint:kennlint // sleeptest: wait for the real federation exchange to push the spoke's issue.
	require.Eventually(t, func() bool {
		_, err := hub.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "the spoke must sync after lease acquisition recovers")
}
