package kata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestNewRejectsInvalidPostgresPoolConfig(t *testing.T) {
	t.Parallel()

	const dsn = "postgres://kata@127.0.0.1:1/kata?sslmode=disable"
	embeddings := EmbeddingsConfig{
		BaseURL:             "http://127.0.0.1:1234",
		Model:               "test-model",
		Dims:                2,
		TrustPrivateNetwork: true,
	}
	cases := []struct {
		name       string
		pg         PostgresConfig
		embeddings EmbeddingsConfig
		want       string
	}{
		{
			name: "negative max open",
			pg:   PostgresConfig{MaxOpenConns: -1},
			want: "max_open_conns",
		},
		{
			name: "negative max idle",
			pg:   PostgresConfig{MaxIdleConns: -1},
			want: "max_idle_conns",
		},
		{
			name: "negative federation lock max open",
			pg:   PostgresConfig{FederationLockMaxOpenConns: -1},
			want: "federation_lock_max_open_conns",
		},
		{
			name: "negative idempotency max open",
			pg:   PostgresConfig{IdempotencyMaxOpenConns: -1},
			want: "idempotency_max_open_conns",
		},
		{
			name: "max idle exceeds max open",
			pg:   PostgresConfig{MaxOpenConns: 4, MaxIdleConns: 5},
			want: "max_idle_conns",
		},
		{
			name: "single primary connection rejected in serving mode",
			pg:   PostgresConfig{MaxOpenConns: 1},
			want: "serving mode requires at least 3",
		},
		{
			name: "two primary connections rejected in serving mode",
			pg:   PostgresConfig{MaxOpenConns: 2},
			want: "serving mode requires at least 3",
		},
		{
			name:       "three primary connections rejected with embeddings enabled",
			pg:         PostgresConfig{MaxOpenConns: 3},
			embeddings: embeddings,
			want:       "embeddings require at least 4",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, err := New(t.Context(), Config{
				DSN:        dsn,
				Auth:       AuthConfig{TrustCallerAuthentication: true},
				Postgres:   tc.pg,
				Embeddings: tc.embeddings,
			})
			assert.Nil(t, svc)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestServicePostgresPoolCaps(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}

	t.Run("running service serves queries at minimum 3 connections without embeddings", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
		t.Cleanup(cleanup)

		svc, err := New(ctx, Config{
			DSN:  dsn,
			Auth: AuthConfig{TrustCallerAuthentication: true},
			Postgres: PostgresConfig{
				MaxOpenConns:               3,
				MaxIdleConns:               2,
				FederationLockMaxOpenConns: 2,
				IdempotencyMaxOpenConns:    2,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, svc.Close()) })

		pg, ok := svc.store.(*pgstore.Store)
		require.True(t, ok, "expected *pgstore.Store")
		assert.Equal(t, 3, pg.DB.Stats().MaxOpenConnections)

		release1, err := pg.AcquireFederationProjectSharedLock(ctx, 201)
		require.NoError(t, err)
		defer release1()
		release2, err := pg.AcquireFederationProjectSharedLock(ctx, 202)
		require.NoError(t, err)
		defer release2()
		_, acquired, err := pg.TryAcquireFederationProjectSharedLock(ctx, 203)
		require.NoError(t, err)
		assert.False(t, acquired, "service federation lock cap must apply to store")
		release1()
		release2()

		runCtx, stopRun := context.WithCancel(ctx)
		runDone := make(chan error, 1)
		go func() { runDone <- svc.Run(runCtx) }()
		defer func() {
			stopRun()
			require.NoError(t, <-runDone)
		}()

		//nolint:kennlint // sleeptest: waiting for background federation runner to acquire its Postgres lease.
		require.Eventually(t, func() bool {
			return pg.ValidateFederationRunnerLease(ctx) == nil
		}, 15*time.Second, 50*time.Millisecond)
		assert.GreaterOrEqual(t, pg.DB.Stats().InUse, 2)

		server := httptest.NewServer(svc.Handler())
		t.Cleanup(server.Close)

		reqCtx, reqCancel := context.WithTimeout(ctx, 10*time.Second)
		defer reqCancel()
		projectID := createPoolTestProject(reqCtx, t, server.URL, "example-project")
		createPoolTestIssue(reqCtx, t, server.URL, projectID, "Bounded pool issue")
		assertPoolTestProjectListed(reqCtx, t, server.URL, "example-project")
	})

	t.Run("running service serves queries and semantic search at minimum 4 connections with embeddings", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
		t.Cleanup(cleanup)

		endpoint := testenv.NewEmbeddingServer(t, func(input string) []float32 {
			if strings.Contains(input, "pool sizing") {
				return []float32{1, 0}
			}
			return []float32{0, 1}
		}, func() {})

		svc, err := New(ctx, Config{
			DSN:  dsn,
			Auth: AuthConfig{TrustCallerAuthentication: true},
			Postgres: PostgresConfig{
				MaxOpenConns:               4,
				MaxIdleConns:               2,
				FederationLockMaxOpenConns: 2,
				IdempotencyMaxOpenConns:    2,
			},
			Embeddings: EmbeddingsConfig{
				BaseURL:             endpoint.URL,
				Model:               "test-model",
				Dims:                2,
				TrustPrivateNetwork: true,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, svc.Close()) })

		pg, ok := svc.store.(*pgstore.Store)
		require.True(t, ok, "expected *pgstore.Store")
		assert.Equal(t, 4, pg.DB.Stats().MaxOpenConnections)

		runCtx, stopRun := context.WithCancel(ctx)
		runDone := make(chan error, 1)
		go func() { runDone <- svc.Run(runCtx) }()
		defer func() {
			stopRun()
			require.NoError(t, <-runDone)
		}()

		server := httptest.NewServer(svc.Handler())
		t.Cleanup(server.Close)

		//nolint:kennlint // sleeptest: waiting for both federation and reconciler leases to settle against Postgres.
		require.Eventually(t, func() bool {
			if pg.ValidateFederationRunnerLease(ctx) != nil {
				return false
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/health", nil)
			if err != nil {
				return false
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			var health struct {
				Embeddings *struct {
					LastSuccessAt *time.Time `json:"last_success_at"`
				} `json:"embeddings"`
			}
			return json.NewDecoder(resp.Body).Decode(&health) == nil &&
				health.Embeddings != nil && health.Embeddings.LastSuccessAt != nil
		}, 20*time.Second, 100*time.Millisecond)
		assert.GreaterOrEqual(t, pg.DB.Stats().InUse, 3)

		reqCtx, reqCancel := context.WithTimeout(ctx, 10*time.Second)
		defer reqCancel()
		projectID := createPoolTestProject(reqCtx, t, server.URL, "semantic-pool-project")
		createPoolTestIssue(reqCtx, t, server.URL, projectID, "Verify pool sizing under embeddings")
		assertPoolTestProjectListed(reqCtx, t, server.URL, "semantic-pool-project")

		//nolint:kennlint // sleeptest: reconciler indexes the created issue asynchronously over Postgres and HTTP.
		require.Eventually(t, func() bool {
			searchURL := fmt.Sprintf(
				"%s/api/v1/projects/%d/search?q=%s&mode=semantic",
				server.URL, projectID, url.QueryEscape("pool sizing"),
			)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
			if err != nil {
				return false
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				return false
			}
			var out struct {
				Results []struct {
					Issue struct {
						Title string `json:"title"`
					} `json:"issue"`
				} `json:"results"`
			}
			return json.NewDecoder(resp.Body).Decode(&out) == nil &&
				len(out.Results) > 0 && out.Results[0].Issue.Title == "Verify pool sizing under embeddings"
		}, 20*time.Second, 100*time.Millisecond)
	})
}

func createPoolTestProject(ctx context.Context, t *testing.T, baseURL, name string) int64 {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": name, "actor": "user-a"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/projects", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out.Project.ID
}

func createPoolTestIssue(ctx context.Context, t *testing.T, baseURL string, projectID int64, title string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"title": title, "actor": "user-a"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		fmt.Sprintf("%s/api/v1/projects/%d/issues", baseURL, projectID),
		bytes.NewReader(body),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func assertPoolTestProjectListed(ctx context.Context, t *testing.T, baseURL, wantName string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/projects", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Projects []struct {
			Name string `json:"name"`
		} `json:"projects"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	var names []string
	for _, p := range out.Projects {
		names = append(names, p.Name)
	}
	assert.Contains(t, names, wantName)
}
