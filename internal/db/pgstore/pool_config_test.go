package pgstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestConfigValidatePoolSizes(t *testing.T) {
	t.Parallel()

	invalid := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "negative max open",
			cfg:  Config{Schema: DefaultSchema, SchemaMode: SchemaModeBootstrap, MaxOpenConns: -1},
			want: "max_open_conns",
		},
		{
			name: "negative max idle",
			cfg:  Config{Schema: DefaultSchema, SchemaMode: SchemaModeBootstrap, MaxIdleConns: -1},
			want: "max_idle_conns",
		},
		{
			name: "negative federation lock max open",
			cfg:  Config{Schema: DefaultSchema, SchemaMode: SchemaModeBootstrap, FederationLockMaxOpenConns: -1},
			want: "federation_lock_max_open_conns",
		},
		{
			name: "negative idempotency max open",
			cfg:  Config{Schema: DefaultSchema, SchemaMode: SchemaModeBootstrap, IdempotencyMaxOpenConns: -1},
			want: "idempotency_max_open_conns",
		},
		{
			name: "max idle exceeds explicit max open",
			cfg: Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxOpenConns: 4,
				MaxIdleConns: 5,
			},
			want: "max_idle_conns",
		},
		{
			name: "max idle exceeds default max open",
			cfg: Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxIdleConns: defaultMaxOpenConns + 1,
			},
			want: "max_idle_conns",
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.cfg.Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}

	valid := []struct {
		name string
		cfg  Config
	}{
		{
			name: "zero defaults",
			cfg:  DefaultConfig(),
		},
		{
			name: "single primary connection allowed for non-serving config",
			cfg: Config{
				Schema:                     DefaultSchema,
				SchemaMode:                 SchemaModeBootstrap,
				MaxOpenConns:               1,
				FederationLockMaxOpenConns: 1,
				IdempotencyMaxOpenConns:    1,
			},
		},
		{
			name: "small max open with zero default idle",
			cfg: Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxOpenConns: 3,
			},
		},
		{
			name: "explicit idle equals max open",
			cfg: Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxOpenConns: 4,
				MaxIdleConns: 4,
			},
		},
		{
			name: "explicit idle within default max open",
			cfg: Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxIdleConns: 10,
			},
		},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, tc.cfg.Validate())
		})
	}
}

func TestConfigResolvePoolSizes(t *testing.T) {
	t.Parallel()

	assert.Equal(t, resolvedPoolSizes{
		maxOpen:               25,
		maxIdle:               5,
		federationLockMaxOpen: 25,
		federationLockMaxIdle: 1,
		idempotencyMaxOpen:    4,
		idempotencyMaxIdle:    1,
	}, DefaultConfig().resolvePoolSizes())

	assert.Equal(t, resolvedPoolSizes{
		maxOpen:               3,
		maxIdle:               3,
		federationLockMaxOpen: 1,
		federationLockMaxIdle: 1,
		idempotencyMaxOpen:    1,
		idempotencyMaxIdle:    1,
	}, Config{
		Schema:                     DefaultSchema,
		SchemaMode:                 SchemaModeBootstrap,
		MaxOpenConns:               3,
		FederationLockMaxOpenConns: 1,
		IdempotencyMaxOpenConns:    1,
	}.resolvePoolSizes())

	assert.Equal(t, resolvedPoolSizes{
		maxOpen:               10,
		maxIdle:               2,
		federationLockMaxOpen: 6,
		federationLockMaxIdle: 1,
		idempotencyMaxOpen:    2,
		idempotencyMaxIdle:    1,
	}, Config{
		Schema:                     DefaultSchema,
		SchemaMode:                 SchemaModeBootstrap,
		MaxOpenConns:               10,
		MaxIdleConns:               2,
		FederationLockMaxOpenConns: 6,
		IdempotencyMaxOpenConns:    2,
	}.resolvePoolSizes())
}

func TestOpenWithConfigRejectsInsufficientConnectionsInServingMode(t *testing.T) {
	t.Parallel()

	for _, maxOpen := range []int{1, 2} {
		t.Run(fmt.Sprintf("max_open_%d", maxOpen), func(t *testing.T) {
			t.Parallel()
			store, err := OpenWithConfig(t.Context(), "not-a-postgres-dsn", Config{
				Schema:       DefaultSchema,
				SchemaMode:   SchemaModeBootstrap,
				MaxOpenConns: maxOpen,
			}, db.Serving())
			assert.Nil(t, store)
			require.Error(t, err)
			assert.ErrorContains(t, err, "serving mode requires at least 3")
		})
	}
}

func TestOpenWithConfigPoolSizing(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ParallelTestSlot(t)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
	t.Cleanup(cleanup)

	t.Run("zero values preserve default pool ceilings", func(t *testing.T) {
		store, err := OpenWithConfig(ctx, dsn, DefaultConfig())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })

		assert.Equal(t, 25, store.DB.Stats().MaxOpenConnections)
		assert.Equal(t, 4, store.idempotencyDB.Stats().MaxOpenConnections)
		assert.Equal(t, 25, store.federationLockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 25, cap(store.federationLockSlots))
		assert.Equal(t, 2, store.eventClockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 2, store.pollWakeDB.Stats().MaxOpenConnections)
		assert.Zero(t, store.idempotencyDB.Stats().OpenConnections)
		assert.Zero(t, store.federationLockDB.Stats().OpenConnections)
		assert.Zero(t, store.eventClockDB.Stats().OpenConnections)
		assert.Zero(t, store.pollWakeDB.Stats().OpenConnections)
	})

	t.Run("custom caps apply to pools and federation lock slots", func(t *testing.T) {
		store, err := OpenWithConfig(ctx, dsn, Config{
			Schema:                     DefaultSchema,
			SchemaMode:                 SchemaModeBootstrap,
			MaxOpenConns:               6,
			MaxIdleConns:               3,
			FederationLockMaxOpenConns: 2,
			IdempotencyMaxOpenConns:    2,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })

		assert.Equal(t, 6, store.DB.Stats().MaxOpenConnections)
		assert.Equal(t, 2, store.idempotencyDB.Stats().MaxOpenConnections)
		assert.Equal(t, 2, store.federationLockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 2, cap(store.federationLockSlots))
		assert.Equal(t, 2, store.eventClockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 2, store.pollWakeDB.Stats().MaxOpenConnections)

		release1, err := store.AcquireFederationProjectSharedLock(ctx, 101)
		require.NoError(t, err)
		defer release1()
		release2, err := store.AcquireFederationProjectSharedLock(ctx, 102)
		require.NoError(t, err)
		defer release2()

		_, acquired, err := store.TryAcquireFederationProjectSharedLock(ctx, 103)
		require.NoError(t, err)
		assert.False(t, acquired, "third concurrent lock must see the 2-slot cap")

		release1()
		release3, acquired, err := store.TryAcquireFederationProjectSharedLock(ctx, 103)
		require.NoError(t, err)
		require.True(t, acquired, "releasing one slot must let another lock acquire")
		release3()
	})

	t.Run("serving store works at minimum 3 connections with federation runner lease", func(t *testing.T) {
		store, err := OpenWithConfig(ctx, dsn, Config{
			Schema:                     DefaultSchema,
			SchemaMode:                 SchemaModeBootstrap,
			MaxOpenConns:               3,
			FederationLockMaxOpenConns: 4,
			IdempotencyMaxOpenConns:    2,
		}, db.Serving())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })

		assert.NotNil(t, store.servingConn)
		assert.Equal(t, 3, store.DB.Stats().MaxOpenConnections)
		assert.Equal(t, 4, store.federationLockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 4, cap(store.federationLockSlots))
		assert.Equal(t, 2, store.idempotencyDB.Stats().MaxOpenConnections)

		releaseRunner, _, err := store.AcquireFederationRunnerLease(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, releaseRunner()) }()
		assert.GreaterOrEqual(t, store.DB.Stats().InUse, 2)
		require.NoError(t, store.ValidateFederationRunnerLease(ctx))

		project, err := store.CreateProject(ctx, "small-pool-project")
		require.NoError(t, err)

		releaseIdem, err := store.AcquireIdempotencyLock(ctx, project.ID, "idem-key-1")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "Small pool serving issue",
			Author:    "user-a",
		})
		require.NoError(t, err)
		assert.Equal(t, "Small pool serving issue", issue.Title)
		require.NoError(t, releaseIdem())

		releaseLock, err := store.AcquireFederationProjectSharedLock(ctx, project.ID)
		require.NoError(t, err)
		releaseLock()
	})

	t.Run("non-serving store allows single-connection caps", func(t *testing.T) {
		store, err := OpenWithConfig(ctx, dsn, Config{
			Schema:                     DefaultSchema,
			SchemaMode:                 SchemaModeBootstrap,
			MaxOpenConns:               1,
			FederationLockMaxOpenConns: 1,
			IdempotencyMaxOpenConns:    1,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })

		assert.Equal(t, 1, store.DB.Stats().MaxOpenConnections)
		assert.Equal(t, 1, store.idempotencyDB.Stats().MaxOpenConnections)
		assert.Equal(t, 1, store.federationLockDB.Stats().MaxOpenConnections)
		assert.Equal(t, 1, cap(store.federationLockSlots))
	})
}
