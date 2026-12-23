package sqlitestore_test

import (
	"context"
	"database/sql"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestSystemProjectInitializedAndHidden(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()

	sys, err := d.SystemProject(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.SystemProjectName, sys.Name)
	assert.Equal(t, db.SystemProjectUID, sys.UID)

	projects, err := d.ListProjects(ctx)
	require.NoError(t, err)
	for _, p := range projects {
		assert.NotEqual(t, db.SystemProjectName, p.Name)
	}
}

func TestEnsureSystemProjectRejectsConflictingSentinelUID(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	_, err := d.ExecContext(ctx, `DROP TRIGGER trg_projects_uid_immutable`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx,
		`UPDATE projects SET uid = ? WHERE name = ?`,
		"01HZNQ7VFPK1XGD8R5MABCD4EX", db.SystemProjectName)
	require.NoError(t, err)

	err = d.EnsureSystemProject(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), db.SystemProjectName)
}

func TestBatchProjectStatsHidesSystemProject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	sys, err := d.SystemProject(ctx)
	require.NoError(t, err)

	stats, err := d.BatchProjectStats(ctx)
	require.NoError(t, err)
	assert.NotContains(t, stats, sys.ID)
}

func TestBatchProjectAliasesHidesSystemProject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	sys, err := d.SystemProject(ctx)
	require.NoError(t, err)
	_, err = d.AttachAlias(ctx, sys.ID, "github.com/example/system", "git")
	require.NoError(t, err)

	aliases, err := d.BatchProjectAliases(ctx)
	require.NoError(t, err)
	assert.NotContains(t, aliases, sys.ID)
}

func TestCreateAPITokenStoresHashAndEmitsEvent(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	name := "laptop"

	tok, evt, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		Name:           &name,
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	assert.Equal(t, "wesm", tok.Actor)
	require.NotNil(t, tok.Name)
	assert.Equal(t, "laptop", *tok.Name)
	assert.Nil(t, tok.LastUsedAt)
	assert.Nil(t, tok.RevokedAt)

	var storedHash string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT token_hash FROM api_tokens WHERE id = ?`, tok.ID).Scan(&storedHash))
	assert.Equal(t, db.APITokenDigest("secret-token", db.APITokenAccessWrite), storedHash)
	assert.NotContains(t, storedHash, "secret-token")

	assert.Equal(t, "token.created", evt.Type)
	assert.Equal(t, db.BootstrapActor, evt.Actor)
	assert.Equal(t, db.SystemProjectName, evt.ProjectName)
	payload := unmarshalPayload[map[string]any](t, evt.Payload)
	assert.Equal(t, storedHash, payload["token_hash"])
	assert.Equal(t, "wesm", payload["target_actor"])
	assert.Equal(t, "laptop", payload["name"])
	assert.NotContains(t, evt.Payload, "secret-token")
}

func TestCreateAPITokenStoresExpiryInSortableUTCFormat(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	expiresAt := time.Date(2026, time.September, 15, 12, 34, 56, 789000000, time.FixedZone("test", 2*60*60))

	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "scoped-secret-token",
		Actor:          "worker-a",
		AdminActor:     db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind:         db.APITokenScopeIssueSubtree,
			ProjectUID:   "01HZNQ7VFPK1XGD8R5MABCD4EX",
			RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ",
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)

	var stored string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT CAST(expires_at AS TEXT) FROM api_tokens WHERE id = ?`, tok.ID).Scan(&stored))
	assert.Equal(t, "2026-09-15T10:34:56.789Z", stored)
}

func TestRevokeAPITokenSetsRevokedAtAndEmitsEvent(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	name := "laptop"
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		Name:           &name,
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	revoked, evt, err := d.RevokeAPIToken(ctx, tok.ID, db.BootstrapActor)
	require.NoError(t, err)
	require.NotNil(t, revoked.RevokedAt)
	assert.Equal(t, "token.revoked", evt.Type)
	assert.Equal(t, db.BootstrapActor, evt.Actor)
	payload := unmarshalPayload[map[string]any](t, evt.Payload)
	assert.InDelta(t, float64(tok.ID), payload["token_id"].(float64), 0)
	assert.Equal(t, "wesm", payload["target_actor"])
	assert.Equal(t, "laptop", payload["name"])
	assert.NotContains(t, evt.Payload, "secret-token")
	assert.NotContains(t, evt.Payload, db.APITokenDigest("secret-token", db.APITokenAccessWrite))
}

func TestRevokeAPITokenAlreadyRevokedDoesNotEmitDuplicateEvent(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, _, err = d.RevokeAPIToken(ctx, tok.ID, db.BootstrapActor)
	require.NoError(t, err)

	_, _, err = d.RevokeAPIToken(ctx, tok.ID, db.BootstrapActor)
	assert.ErrorIs(t, err, db.ErrNotFound)

	var n int
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE type = 'token.revoked'`).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestResolveAPITokenReturnsActiveToken(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	got, err := d.ResolveAPIToken(ctx, "secret-token")
	require.NoError(t, err)
	assert.Equal(t, tok.ID, got.ID)
	assert.Equal(t, "wesm", got.Actor)
}

func TestResolveAPITokenEnforcesExpiry(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	scope := &db.APITokenScope{
		Kind:         db.APITokenScopeIssueSubtree,
		ProjectUID:   "01HZNQ7VFPK1XGD8R5MABCD4EX",
		RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ",
	}

	futureExpiry := time.Now().UTC().Add(time.Hour)
	active, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "active-scoped-token",
		Actor:          "worker-a",
		AdminActor:     db.BootstrapActor,
		Scope:          scope,
		ExpiresAt:      &futureExpiry,
	})
	require.NoError(t, err)
	resolved, err := d.ResolveAPIToken(ctx, "active-scoped-token")
	require.NoError(t, err)
	assert.Equal(t, active.ID, resolved.ID)

	pastExpiry := time.Now().UTC().Add(-time.Hour)
	_, _, err = d.CreateAPIToken(ctx, db.CreateAPITokenParams{ //nolint:gosec // Deterministic test credential.
		PlaintextToken: "expired-scoped-token",
		Actor:          "worker-b",
		AdminActor:     db.BootstrapActor,
		Scope:          scope,
		ExpiresAt:      &pastExpiry,
	})
	require.NoError(t, err)
	_, err = d.ResolveAPIToken(ctx, "expired-scoped-token")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestResolveAPITokenRecordsUsageAfterShortWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		d := openTestDB(t)
		_, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: "secret-token",
			Actor:          "alice",
			AdminActor:     db.BootstrapActor,
		})
		require.NoError(t, err)

		tx, err := d.BeginTx(ctx, nil)
		require.NoError(t, err)
		released := make(chan error, 1)
		time.AfterFunc(50*time.Millisecond, func() { released <- tx.Rollback() })
		got, err := d.ResolveAPIToken(ctx, "secret-token")
		require.NoError(t, <-released)
		require.NoError(t, err)
		require.NotNil(t, got.LastUsedAt)
	})
}

func TestResolveAPITokenBoundsWriterWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fresh    bool
		conns    int
		external bool
	}{
		{name: "fresh", fresh: true, conns: 2},
		{name: "unused", conns: 2},
		{name: "full writer pool", conns: 1},
		{name: "external writer", external: true, conns: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, path := openTestDBWithPath(t)
			d.SetMaxOpenConns(tc.conns)
			tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
				PlaintextToken: "secret-token",
				Actor:          "alice",
				AdminActor:     db.BootstrapActor,
			})
			require.NoError(t, err)
			if tc.fresh {
				tok, err = d.ResolveAPIToken(ctx, "secret-token")
				require.NoError(t, err)
				require.NotNil(t, tok.LastUsedAt)
			}

			var release func() error
			if tc.external {
				conn := holdSQLiteWriteLock(ctx, t, path)
				release = func() error {
					_, err := conn.ExecContext(ctx, "ROLLBACK")
					return err
				}
			} else {
				tx, err := d.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				release = tx.Rollback
			}
			deadline, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			got, err := d.ResolveAPIToken(deadline, "secret-token")
			require.NoError(t, err)
			require.NoError(t, deadline.Err())
			require.Equal(t, tok.ID, got.ID)
			require.Equal(t, tok.LastUsedAt, got.LastUsedAt)

			require.NoError(t, release())
			got, err = d.ResolveAPIToken(ctx, "secret-token")
			require.NoError(t, err)
			require.NotNil(t, got.LastUsedAt)
		})
	}
}

func TestResolveAPITokenLazilyUpdatesLastUsedAt(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	got, err := d.ResolveAPIToken(ctx, "secret-token")
	require.NoError(t, err)
	require.NotNil(t, got.LastUsedAt)

	tokens, err := d.ListAPITokens(ctx)
	require.NoError(t, err)
	require.Len(t, tokens, 1)
	require.NotNil(t, tokens[0].LastUsedAt)
	assert.Equal(t, tok.ID, tokens[0].ID)

	firstUsed := *tokens[0].LastUsedAt
	got, err = d.ResolveAPIToken(ctx, "secret-token")
	require.NoError(t, err)
	require.NotNil(t, got.LastUsedAt)
	assert.Equal(t, firstUsed, *got.LastUsedAt)
}

func TestResolveAPITokenReturnsTokenWhenLastUsedUpdateFails(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `
		CREATE TRIGGER fail_api_token_last_used
		BEFORE UPDATE OF last_used_at ON api_tokens
		BEGIN
			SELECT RAISE(FAIL, 'last_used_at unavailable');
		END`)
	require.NoError(t, err)

	got, err := d.ResolveAPIToken(ctx, "secret-token")
	require.NoError(t, err)
	assert.Equal(t, tok.ID, got.ID)
	assert.Nil(t, got.LastUsedAt)
}

func TestResolveAPITokenDoesNotRetryBestEffortLastUsedUpdate(t *testing.T) { //nolint:paralleltest // asserts a real-time bound of 250ms
	d, path := openTestDBWithPath(t)
	ctx := t.Context()
	d.SetMaxOpenConns(1)
	d.SetMaxIdleConns(1)
	_, err := d.ExecContext(ctx, `PRAGMA busy_timeout=1`)
	require.NoError(t, err)

	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	lockDB, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(1)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockDB.Close() })
	conn, err := lockDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE TRANSACTION")
	require.NoError(t, err)
	// t.Context() is already canceled when cleanup runs.
	t.Cleanup(func() { _, _ = conn.ExecContext(context.WithoutCancel(t.Context()), "COMMIT") })

	deadlineCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	got, err := d.ResolveAPIToken(deadlineCtx, "secret-token")
	require.NoError(t, err)
	require.NoError(t, deadlineCtx.Err(), "token read must not block on an active SQLite writer")
	assert.Equal(t, tok.ID, got.ID)
}

func TestResolveAPITokenRejectsRevokedToken(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, _, err = d.RevokeAPIToken(ctx, tok.ID, db.BootstrapActor)
	require.NoError(t, err)

	_, err = d.ResolveAPIToken(ctx, "secret-token")
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestListAPITokensIncludesRevokedAndHidesHash(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	tok, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, _, err = d.RevokeAPIToken(ctx, tok.ID, db.BootstrapActor)
	require.NoError(t, err)

	tokens, err := d.ListAPITokens(ctx)
	require.NoError(t, err)
	require.Len(t, tokens, 1)
	assert.Empty(t, tokens[0].TokenHash)
	assert.NotNil(t, tokens[0].RevokedAt)
}

func TestCreateAPITokenRejectsReservedBootstrapActorCaseInsensitive(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()

	for _, actor := range []string{"bootstrap", "Bootstrap", " BOOTSTRAP "} {
		_, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: "secret-token",
			Actor:          actor,
			AdminActor:     db.BootstrapActor,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reserved")
	}
}
