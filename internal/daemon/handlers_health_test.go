package daemon_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/embedding"
)

func TestHealth_ReportsSchemaAndUptime(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	var body struct {
		OK               bool   `json:"ok"`
		SchemaVersion    int    `json:"schema_version"`
		APISchemaVersion string `json:"api_schema_version"`
		Uptime           string `json:"uptime"`
		DBPath           string `json:"db_path"`
	}
	resp, raw := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.True(t, body.OK)
	assert.Equal(t, db.CurrentSchemaVersion(), body.SchemaVersion)
	assert.Equal(t, httpd.APISchemaVersion, body.APISchemaVersion)
	assert.NotEmpty(t, body.APISchemaVersion)
	assert.NotEmpty(t, body.Uptime)
	assert.NotEmpty(t, body.DBPath)
}

func TestHealthIncludesEffectiveIdleShutdownCapability(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	deadline := time.Date(2026, 8, 17, 17, 15, 0, 0, time.UTC)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:        d.Db,
		StartedAt: d.Now,
		Auth:      config.AuthConfig{Token: "operator-token"},
		IdleShutdownHealth: func() httpd.IdleSnapshot {
			return httpd.IdleSnapshot{
				Timeout:  15 * time.Minute,
				State:    httpd.IdleStateArmed,
				Deadline: deadline,
			}
		},
	})

	var body struct {
		IdleShutdown *api.IdleShutdownHealth `json:"idle_shutdown"`
		LegacyIdle   jsontext.Value          `json:"idle"`
	}
	resp, raw := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil,
		map[string]string{"Authorization": "Bearer operator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	require.NotNil(t, body.IdleShutdown)
	assert.Nil(t, body.LegacyIdle)
	assert.Equal(t, "15m0s", body.IdleShutdown.Timeout)
	assert.Equal(t, "armed", body.IdleShutdown.State)
	require.NotNil(t, body.IdleShutdown.Deadline)
	assert.True(t, body.IdleShutdown.Deadline.Equal(deadline))
}

func TestHealthOmitsIdleShutdownWhenIneffective(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	var body struct {
		IdleShutdown *api.IdleShutdownHealth `json:"idle_shutdown"`
	}
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	assert.Nil(t, body.IdleShutdown)
}

func TestHealth_OmitsEmbeddingsWhenUnconfigured(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	var body struct {
		Embeddings *api.EmbeddingsHealth `json:"embeddings"`
	}
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	assert.Nil(t, body.Embeddings, "embeddings health must be absent when no ReconcilerHealth is wired")
}

func TestHealth_IncludesEmbeddingsWhenConfigured(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	last := time.Date(2026, 6, 22, 10, 0, 0, 0, time.UTC)
	started := last.Add(-time.Minute)
	lastProgress := last.Add(-time.Second)
	rate := 2.5
	eta := int64(2)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:        d.Db,
		StartedAt: d.Now,
		Auth:      config.AuthConfig{Token: "operator-token"},
		ReconcilerHealth: func() httpd.ReconcilerHealth {
			return httpd.ReconcilerHealth{
				Configured:      true,
				LastSuccessAt:   &last,
				LastError:       "provider reflected issue body: secret project content",
				LastErrorStatus: 400,
				Embedded:        7,
				Skipped:         1,
				Backlog:         5,
				RatePerSecond:   &rate,
				ETASeconds:      &eta,
				StartedAt:       &started,
				LastProgressAt:  &lastProgress,
			}
		},
	})

	var body struct {
		Embeddings *api.EmbeddingsHealth `json:"embeddings"`
	}
	resp, raw := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil,
		map[string]string{"Authorization": "Bearer operator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &body))
	require.NotNil(t, body.Embeddings, "embeddings health must surface when ReconcilerHealth is wired")
	assert.True(t, body.Embeddings.Configured)
	assert.Equal(t, int64(7), body.Embeddings.Embedded)
	assert.Equal(t, int64(1), body.Embeddings.Skipped)
	assert.Equal(t, int64(5), body.Embeddings.Backlog)
	require.NotNil(t, body.Embeddings.RatePerSecond)
	assert.InDelta(t, 2.5, *body.Embeddings.RatePerSecond, 0.001)
	require.NotNil(t, body.Embeddings.ETASeconds)
	assert.Equal(t, int64(2), *body.Embeddings.ETASeconds)
	require.NotNil(t, body.Embeddings.StartedAt)
	assert.True(t, body.Embeddings.StartedAt.Equal(started))
	require.NotNil(t, body.Embeddings.LastProgressAt)
	assert.True(t, body.Embeddings.LastProgressAt.Equal(lastProgress))
	assert.Equal(t, 400, body.Embeddings.LastErrorStatus)
	require.NotNil(t, body.Embeddings.LastSuccessAt)
	assert.True(t, body.Embeddings.LastSuccessAt.Equal(last))
}

func TestHealth_DoesNotExposeProviderDiagnosticsToPublicProbes(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	keyFile := filepath.Join(t.TempDir(), "missing", "docbank.key")
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:        d.Db,
		StartedAt: d.Now,
		ReconcilerHealth: func() httpd.ReconcilerHealth {
			return httpd.ReconcilerHealth{
				Configured:      true,
				LastError:       "embedding endpoint returned 400: reflected issue title",
				LastErrorStatus: 400,
				Backlog:         1,
			}
		},
		Docbank: docbank.NewClient("http://127.0.0.1:9", config.DocbankConfig{APIKeyFile: keyFile}.ResolveKey),
	})

	resp, bs := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil,
		map[string]string{"Forwarded": "for=198.51.100.1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	assert.NotContains(t, string(bs), "reflected issue title")
	assert.NotContains(t, string(bs), "docbank.key", "the Docbank key path is a daemon-host diagnostic")

	var body map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.NotContains(t, body, "embeddings")
	assert.NotContains(t, body, "docbank")
	assert.NotContains(t, body, "docbank_config")
}

func TestHealth_KeylessDaemonRejectsExplicitInvalidAuthorizationBeforeDiagnostics(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	resp, body := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil,
		map[string]string{"Authorization": "Bearer unknown-token"})
	require.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
	assert.Contains(t, string(body), `"token_invalid"`)
	assert.NotContains(t, string(body), "db_path")
	assert.NotContains(t, string(body), "federation")
}

func TestHealthReportsEmbeddingTransportErrorWithoutDetails(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now,
		ReconcilerHealth: func() httpd.ReconcilerHealth {
			return httpd.ReconcilerHealth{Configured: true, LastError: "secret-token transport failure"}
		},
	})
	resp, bs := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotContains(t, string(bs), "secret-token")
	var body struct {
		Embeddings map[string]any `json:"embeddings"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	require.Equal(t, true, body.Embeddings["error_present"])
}

func TestHealthFederationConfigOmitsBlockWhenUnconfigured(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	var body struct {
		FederationConfig *api.FederationConfigHealth `json:"federation_config"`
	}
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	assert.Nil(t, body.FederationConfig)
}

func TestHealthFederationConfigIncludesSanitizedAggregate(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	lastAttempt := time.Date(2026, 7, 23, 4, 0, 0, 0, time.UTC)
	lastSuccess := lastAttempt.Add(-time.Second)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:        d.Db,
		StartedAt: d.Now,
		Auth:      config.AuthConfig{Token: "operator-token"},
		FederationConfigHealth: func() api.FederationConfigHealth {
			return api.FederationConfigHealth{
				Configured:        4,
				Reconciled:        1,
				Pending:           2,
				Conflicted:        1,
				LastAttemptAt:     &lastAttempt,
				LastSuccessAt:     &lastSuccess,
				LastErrorCategory: "binding_conflict",
				LastErrorStatus:   http.StatusConflict,
			}
		},
	})

	resp, bs := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil,
		map[string]string{"Authorization": "Bearer operator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	var body struct {
		OK               bool                        `json:"ok"`
		FederationConfig *api.FederationConfigHealth `json:"federation_config"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	assert.True(t, body.OK, "pending and conflicted config must remain fail open")
	require.NotNil(t, body.FederationConfig)
	assert.Equal(t, api.FederationConfigHealth{
		Configured:        4,
		Reconciled:        1,
		Pending:           2,
		Conflicted:        1,
		LastAttemptAt:     &lastAttempt,
		LastSuccessAt:     &lastSuccess,
		LastErrorCategory: "binding_conflict",
		LastErrorStatus:   http.StatusConflict,
	}, *body.FederationConfig)

	for _, privateValue := range []string{
		"https://sensitive-hub.example",
		"sensitive-spoke",
		"sensitive-project",
		"sensitive-actor",
		"catalog-secret",
		"reflected response body",
	} {
		assert.NotContains(t, string(bs), privateValue)
	}
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(bs, &fields))
	var federationFields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(fields["federation_config"], &federationFields))
	assert.ElementsMatch(t, []string{
		"configured", "reconciled", "pending", "conflicted",
		"last_attempt_at", "last_success_at", "last_error_category", "last_error_status",
	}, daemontest.MapKeys(federationFields))
}

func TestHealthIncludesSafeEmbeddingCredentialWarning(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	emb, err := embedding.New(embedding.Config{BaseURL: "http://127.0.0.1:9", Model: "m", Dims: 2})
	require.NoError(t, err)
	emb.SetCredential(config.EmbeddingCredential{Source: "env:EXAMPLE_KEY", Reason: "no embedding API key (env EXAMPLE_KEY is unset)"})
	last := time.Date(2026, 6, 22, 10, 0, 0, 0, time.UTC)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Embedder: emb, ReconcilerHealth: func() httpd.ReconcilerHealth {
		return httpd.ReconcilerHealth{Configured: true, LastSuccessAt: &last}
	}})
	resp, raw := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		OK         bool                  `json:"ok"`
		Embeddings *api.EmbeddingsHealth `json:"embeddings"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.True(t, body.OK)
	require.NotNil(t, body.Embeddings)
	assert.Equal(t, "missing", body.Embeddings.Credential)
	assert.Equal(t, "env:EXAMPLE_KEY", body.Embeddings.CredentialSource)
	assert.Contains(t, body.Embeddings.CredentialReason, "unset")
	require.NotNil(t, body.Embeddings.LastSuccessAt)
	assert.True(t, body.Embeddings.LastSuccessAt.Equal(last), "credential state must not replace reconciliation time")
}

func TestHealthReportsDocbankKeySource(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "missing", "docbank.key")
	for _, tc := range []struct {
		name string
		key  func() (string, error)
		want api.DocbankHealth
	}{
		{
			name: "unreadable key file",
			key:  config.DocbankConfig{APIKeyFile: keyFile}.ResolveKey,
			want: api.DocbankHealth{Credential: "missing", CredentialSource: "file", CredentialReason: "file is missing"},
		},
		{
			name: "resolvable key",
			key:  func() (string, error) { return "test-key", nil },
			want: api.DocbankHealth{Credential: "ok"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			fake := docbanktest.New(t)
			ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Docbank: docbank.NewClient(fake.Server.URL, tc.key)})
			var body struct {
				OK      bool               `json:"ok"`
				Docbank *api.DocbankHealth `json:"docbank"`
				Config  jsontext.Value     `json:"docbank_config"`
			}
			daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
			require.True(t, body.OK, "a Docbank key problem is advisory")
			require.NotNil(t, body.Docbank)
			assert.Equal(t, tc.want, *body.Docbank)
			assert.JSONEq(t, `{"configured":true,"state":"remote"}`, string(body.Config))
			assert.Empty(t, fake.Requests())
		})
	}
}

func TestHealthOmitsDocbankKeyStateForLocalDocbank(t *testing.T) {
	privateHome := t.TempDir()
	teamHome := t.TempDir()
	t.Setenv("DOCBANK_HOME", privateHome)
	cfg, err := config.NormalizeDocbankConfig(config.DocbankConfig{Local: true, Home: teamHome})
	require.NoError(t, err)
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Docbank: docbank.New(cfg)})
	var body map[string]jsontext.Value
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	wantConfig, err := json.Marshal(map[string]any{"configured": true, "state": "local", "local_home": teamHome})
	require.NoError(t, err)
	assert.JSONEq(t, string(wantConfig), string(body["docbank_config"]))
	assert.NotContains(t, body, "docbank", "the local Docbank's key comes from its runtime record, not a key source")

	// Non-owner callers must not receive docbank_config or local_home.
	resp, raw := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/health", nil, map[string]string{"Forwarded": "for=198.51.100.1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), "docbank_config")
	assert.NotContains(t, string(raw), teamHome)
}

func TestHealthReportsUnconfiguredDocbank(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)
	var body map[string]jsontext.Value
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	assert.JSONEq(t, `{"configured":false,"state":"unconfigured"}`, string(body["docbank_config"]))
	assert.NotContains(t, body, "docbank")
}

func TestHealthSerializesSanitizedEmbeddingRejection(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("provider echoed example-key"))
	}))
	defer provider.Close()
	emb, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "m", Dims: 2, Credential: config.EmbeddingCredential{Key: "example-key", Source: "inline"}})
	require.NoError(t, err)
	_, err = emb.Embed(t.Context(), []string{"query"})
	require.Error(t, err)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Embedder: emb, ReconcilerHealth: func() httpd.ReconcilerHealth {
		return httpd.ReconcilerHealth{Configured: true}
	}})
	var body struct {
		OK         bool                  `json:"ok"`
		Embeddings *api.EmbeddingsHealth `json:"embeddings"`
	}
	daemontest.GetAndUnmarshal(t, ts, "/api/v1/health", http.StatusOK, &body)
	require.True(t, body.OK)
	require.NotNil(t, body.Embeddings)
	assert.Contains(t, body.Embeddings.LastError, "rejected the API key (401)")
	assert.NotContains(t, body.Embeddings.LastError, "example-key")
	assert.Equal(t, "rejected", body.Embeddings.Credential)
	require.NotNil(t, body.Embeddings.LastErrorAt)
	assert.Equal(t, http.StatusUnauthorized, body.Embeddings.LastErrorStatus)
}

const docbankProbePath = "/api/v1/docbank/probe"

func TestDocbankProbeReportsWhatDocbankAnswered(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		setup func(*docbanktest.Fake)
		want  api.DocbankProbe
	}{
		{name: "reachable and key accepted", key: "test-key", want: api.DocbankProbe{Reachable: true, KeyAccepted: true}},
		{name: "key rejected", key: "other-key", want: api.DocbankProbe{Reachable: true, HTTPStatus: http.StatusUnauthorized}},
		{name: "unexpected status", key: "test-key", setup: func(f *docbanktest.Fake) { f.Fault = "status:500" }, want: api.DocbankProbe{Reachable: true, HTTPStatus: http.StatusInternalServerError}},
		{name: "unreachable", key: "test-key", setup: func(f *docbanktest.Fake) {
			// Abort without an HTTP response while keeping the port reserved.
			// Closing the server would let another test's listener reuse it.
			f.BeforeResponse = func(_, _ string) { panic(http.ErrAbortHandler) }
		}, want: api.DocbankProbe{}},
		{name: "answers 200 with a body that is not Docbank's", key: "test-key", setup: func(f *docbanktest.Fake) { f.Fault = "status:200" }, want: api.DocbankProbe{Reachable: true}},
		{name: "answers 200 with a folder that has no identity", key: "test-key", setup: func(f *docbanktest.Fake) { f.Seed("/", docbank.Node{Kind: "dir"}, nil) }, want: api.DocbankProbe{Reachable: true}},
		{name: "answers 200 with a node that is not a directory", key: "test-key", setup: func(f *docbanktest.Fake) { f.Seed("/", docbank.Node{ID: 7, Kind: "file"}, nil) }, want: api.DocbankProbe{Reachable: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := docbanktest.New(t)
			if tc.setup != nil {
				tc.setup(fake)
			}
			d := daemontest.OpenTestDB(t)
			ts := daemontest.StartTestServer(t, httpd.Config{
				DB: d.Db, StartedAt: d.Now,
				Docbank: docbank.NewClient(fake.Server.URL, func() (string, error) { return tc.key, nil }),
			})
			var body api.DocbankProbe
			daemontest.GetAndUnmarshal(t, ts, docbankProbePath, http.StatusOK, &body)
			assert.Equal(t, tc.want, body)
		})
	}
}

func TestDocbankProbeSendsNoRequestWithoutResolvableKey(t *testing.T) {
	fake := docbanktest.New(t)
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Docbank: docbank.NewClient(fake.Server.URL, func() (string, error) { return "", errors.New("unset") })})
	resp, bs := daemontest.GetStatusBody(t, ts, docbankProbePath)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "docbank_key_unavailable")
	assert.Empty(t, fake.Requests())
}

func TestDocbankProbeIsHiddenFromCallersWithoutHealthDocbankDiagnostics(t *testing.T) {
	fake := docbanktest.New(t)
	d := daemontest.OpenTestDB(t)
	docbankClient := docbank.NewClient(fake.Server.URL, func() (string, error) { return "test-key", nil })
	for _, tc := range []struct {
		name    string
		cfg     httpd.Config
		headers map[string]string
	}{
		{"public caller", httpd.Config{DB: d.Db, StartedAt: d.Now, Docbank: docbankClient}, map[string]string{"Forwarded": "for=198.51.100.1"}},
		{"docbank not configured", httpd.Config{DB: d.Db, StartedAt: d.Now}, nil},
		{"local docbank has no key source", httpd.Config{DB: d.Db, StartedAt: d.Now, Docbank: docbank.NewLocalClient(docbank.Local{})}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := daemontest.StartTestServer(t, tc.cfg)
			resp, bs := daemontest.DoReq(t, ts, http.MethodGet, docbankProbePath, nil, tc.headers)
			assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(bs))
		})
	}
	assert.Empty(t, fake.Requests())
}
