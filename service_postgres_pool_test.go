package kata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestNewRejectsInvalidPostgresPoolConfig(t *testing.T) {
	t.Parallel()

	const dsn = "postgres://kata@127.0.0.1:1/kata?sslmode=disable"
	cases := []struct {
		name string
		pg   PostgresConfig
		want string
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
			want: "serving mode requires at least 2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, err := New(t.Context(), Config{
				DSN:      dsn,
				Auth:     AuthConfig{TrustCallerAuthentication: true},
				Postgres: tc.pg,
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

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	svc, err := New(ctx, Config{
		DSN:  dsn,
		Auth: AuthConfig{TrustCallerAuthentication: true},
		Postgres: PostgresConfig{
			MaxOpenConns:               4,
			MaxIdleConns:               2,
			FederationLockMaxOpenConns: 2,
			IdempotencyMaxOpenConns:    2,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	pg, ok := svc.store.(*pgstore.Store)
	require.True(t, ok, "expected *pgstore.Store")
	assert.Equal(t, 4, pg.DB.Stats().MaxOpenConnections)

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

	server := httptest.NewServer(svc.Handler())
	t.Cleanup(server.Close)

	createProjectBody := bytes.NewBufferString(`{"name":"example-project","actor":"user-a"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/projects", createProjectBody)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var projectResp struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&projectResp))
	require.NoError(t, resp.Body.Close())

	issueReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		fmt.Sprintf("%s/api/v1/projects/%d/issues", server.URL, projectResp.Project.ID),
		strings.NewReader(`{"title":"Bounded pool issue","actor":"user-a"}`),
	)
	require.NoError(t, err)
	issueReq.Header.Set("Content-Type", "application/json")
	issueResp, err := http.DefaultClient.Do(issueReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, issueResp.StatusCode)
	require.NoError(t, issueResp.Body.Close())
}
