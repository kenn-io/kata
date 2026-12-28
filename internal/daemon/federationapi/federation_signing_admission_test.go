package federationapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/testenv"
)

// Every listener authenticates enrollment and applies its signing policy.
func TestFederationSigningAdmission(t *testing.T) {
	t.Setenv("TEST_REQUIRED_POLICY_KEY", strings.Repeat("k", 64))
	source := signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_REQUIRED_POLICY_KEY"}
	env := testenv.New(t)
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token: "enrollment", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull", Actor: "example-actor",
	})
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		v, err := federationsigning.NewVerifier("https://hub.example", []signingpolicy.Key{
			{Source: source, EnrollmentID: enrollment.Enrollment.ID},
		}, state)
		require.NoError(t, err)
		defer func() { require.NoError(t, v.Close()) }()
		path := "https://hub.example" + daemontest.ProjectPath(project.ID) + "/federation/metadata"
		ingress, err := testenv.NewServer(httpd.Config{DB: env.DB, FederationSigning: v}).HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerFederation})
		require.NoError(t, err)
		signedRequest := func(digest string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+enrollment.Token)
			require.NoError(t, federationsigning.Sign(req, source))
			if digest != "" {
				req.Header.Set("Content-Digest", digest)
			}
			w := httptest.NewRecorder()
			ingress.ServeHTTP(w, req)
			return w
		}
		// During replay warm-up a signed request is told to retry
		// instead of being reported as a bad signature.
		w := signedRequest("")
		daemontest.AssertAPIError(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "signing_warming")
		require.Equal(t, "5", w.Header().Get("Retry-After"))
		time.Sleep(federationsigning.Quarantine)
		w = signedRequest("sha-256=:" + strings.Repeat("A", 43) + "=:")
		daemontest.AssertAPIError(t, w.Code, w.Body.Bytes(), http.StatusUnauthorized, "signature_invalid")
		require.Empty(t, w.Header().Get("Retry-After"))
		const digest = "sha-256=:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=:"
		for _, required := range []bool{false, true} {
			srv := testenv.NewServer(httpd.Config{DB: env.DB, Auth: config.AuthConfig{Token: "owner-bearer"}, FederationSigning: v, FederationSigningRequired: required})
			main, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerSharedTCP, Origin: "https://hub.example"})
			require.NoError(t, err)
			ingress, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerFederation})
			require.NoError(t, err)
			for name, handler := range map[string]http.Handler{"main": main, "socket": srv.Handler(), "ingress": ingress} {
				if !required && name == "main" {
					continue
				}
				type admissionCase struct {
					name, token, header, value, code string
					signed                           bool
					status                           int
				}
				cases := []admissionCase{
					{"unsigned", enrollment.Token, "", "", "hub_signing_required", false, http.StatusPreconditionRequired},
				}
				if required {
					cases = append(cases,
						admissionCase{"digest only", enrollment.Token, "Content-Digest", digest, "hub_signing_required", false, http.StatusPreconditionRequired},
						admissionCase{"unknown enrollment", "unknown-enrollment", "", "", "auth_invalid", false, http.StatusForbidden},
					)
				} else if name == "socket" {
					cases[0].status, cases[0].code = http.StatusOK, ""
					cases = append(cases, admissionCase{"digest only", enrollment.Token, "Content-Digest", digest, "", false, http.StatusOK})
				} else {
					cases = append(cases, admissionCase{"signed", enrollment.Token, "", "", "", true, http.StatusOK})
				}
				for _, tc := range cases {
					path := "https://hub.example" + daemontest.ProjectPath(project.ID) + "/federation/metadata"
					req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
					req.Header.Set("Authorization", "Bearer "+tc.token)
					if tc.signed {
						require.NoError(t, federationsigning.Sign(req, source))
					}
					if tc.header != "" {
						req.Header.Set(tc.header, tc.value)
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, req)
					require.Equal(t, tc.status, w.Code, "required=%t/%s/%s: %s", required, name, tc.name, w.Body.String())
					if tc.code != "" {
						var envelope api.ErrorEnvelope
						require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))
						require.Equal(t, tc.code, envelope.Error.Code, "required=%t/%s/%s", required, name, tc.name)
					}
				}
			}
		}
	})
}

// Two real ingest handlers wait for upload bytes while metadata and leases use
// the same daemon's other admission pool. Channels control upload progress.
func TestFederationSigningUploadAdmissionPreservesControlRequests(t *testing.T) {
	t.Setenv("TEST_ADMISSION_KEY", strings.Repeat("k", 64))
	source := signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_ADMISSION_KEY"}
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssueNamed(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token: "enrollment", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull,push,claim", Actor: "example-actor",
	})
	require.NoError(t, err)
	raw, err := json.Marshal(daemontest.FederationIngestBody())
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		v, err := federationsigning.NewVerifier("https://hub.example", []signingpolicy.Key{
			{Source: source, EnrollmentID: enrollment.Enrollment.ID},
		}, state)
		require.NoError(t, err)
		defer func() { require.NoError(t, v.Close()) }()
		time.Sleep(federationsigning.Quarantine)
		srv := testenv.NewServer(httpd.Config{DB: env.DB, FederationSigning: v, FederationSigningRequired: true})
		ingress, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerFederation})
		require.NoError(t, err)
		request := func(method, path string, body []byte) *http.Request {
			req := httptest.NewRequestWithContext(t.Context(), method, "https://hub.example"+path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+enrollment.Token)
			require.NoError(t, federationsigning.Sign(req, source))
			return req
		}
		path := daemontest.ProjectPath(project.ID) + "/federation/events:ingest"
		entered, release := make(chan struct{}, 2), make(chan struct{})
		var unblock sync.Once
		defer unblock.Do(func() { close(release) })
		done := make(chan *httptest.ResponseRecorder, 2)
		for _, handler := range []http.Handler{srv.Handler(), ingress} {
			req := request(http.MethodPost, path, raw)
			req.Body = &pausedFederationUpload{Reader: bytes.NewReader(raw), entered: entered, release: release}
			go func() {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				done <- w
			}()
		}
		for range 2 {
			select {
			case <-entered:
			case w := <-done:
				t.Fatalf("upload ended before reading its body: %d %s", w.Code, w.Body.String())
			}
		}
		for _, controlPath := range []string{
			daemontest.ProjectPath(project.ID) + "/federation/metadata",
			daemontest.ProjectPath(project.ID) + "/federation/events?after=0&limit=10",
			fmt.Sprintf("/api/v1/projects/%d/issues/%s/lease", project.ID, issue.ShortID),
		} {
			w := httptest.NewRecorder()
			ingress.ServeHTTP(w, request(http.MethodGet, controlPath, nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		}
		for _, action := range []string{"acquire", "renew", "release"} {
			leasePath := fmt.Sprintf("/api/v1/projects/%d/issues/%s/lease/actions/%s", project.ID, issue.ShortID, action)
			body := []byte(`{"holder":"example-actor","client_kind":"cli","claim_kind":"timed","ttl_seconds":300,"purpose":"edit"}`)
			w := httptest.NewRecorder()
			ingress.ServeHTTP(w, request(http.MethodPost, leasePath, body))
			require.Equal(t, http.StatusOK, w.Code, "%s: %s", action, w.Body.String())
		}
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, request(http.MethodPost, path, raw))
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		require.Equal(t, "1", w.Header().Get("Retry-After"))
		recoveryPath := daemontest.ProjectPath(project.ID) + "/federation/relay/root-key-transitions"
		transition := `{"version":1,"previous_key_id":"` + strings.Repeat("a", 64) + `","next":{"project_uid":"` + strings.Repeat("b", 26) + `","authority_uid":"` + strings.Repeat("c", 26) + `","key_id":"` + strings.Repeat("d", 64) + `","public_key":""}}`
		recoveryBody := []byte(`{"transitions":[` + strings.Repeat(transition+",", 300) + transition + `]}`)
		require.Greater(t, len(recoveryBody), 64<<10)
		w = httptest.NewRecorder()
		ingress.ServeHTTP(w, request(http.MethodPost, recoveryPath, recoveryBody))
		require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
		unblock.Do(func() { close(release) })
		for range 2 {
			w := <-done
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		}
		w = httptest.NewRecorder()
		ingress.ServeHTTP(w, request(http.MethodPost, recoveryPath, recoveryBody))
		daemontest.AssertAPIError(t, w.Code, w.Body.Bytes(), http.StatusForbidden, "auth_invalid")
		for _, knownLength := range []bool{true, false} {
			req := request(http.MethodGet, daemontest.ProjectPath(project.ID)+"/federation/metadata", bytes.Repeat([]byte("x"), (64<<10)+1))
			if !knownLength {
				req.ContentLength = -1
			}
			w := httptest.NewRecorder()
			ingress.ServeHTTP(w, req)
			require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "known length %t: %s", knownLength, w.Body.String())
		}
	})
}

type pausedFederationUpload struct {
	*bytes.Reader
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (b *pausedFederationUpload) Read(p []byte) (int, error) {
	b.once.Do(func() { b.entered <- struct{}{} })
	<-b.release
	return b.Reader.Read(p)
}

func (*pausedFederationUpload) Close() error { return nil }

// Contract: on ordinary listeners, an auto-start idle deadline cannot expire
// while the daemon reads and verifies a signed federation upload.
func TestSignedUploadHoldsIdleForegroundDuringVerification(t *testing.T) {
	t.Setenv("TEST_IDLE_SIGNING_KEY", strings.Repeat("k", 64))
	source := signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_IDLE_SIGNING_KEY"}
	env := testenv.New(t)
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token: "enrollment", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull,push", Actor: "example-actor",
	})
	require.NoError(t, err)
	raw, err := json.Marshal(daemontest.FederationIngestBody())
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		v, err := federationsigning.NewVerifier("https://hub.example", []signingpolicy.Key{
			{Source: source, EnrollmentID: enrollment.Enrollment.ID},
		}, state)
		require.NoError(t, err)
		defer func() { require.NoError(t, v.Close()) }()
		time.Sleep(federationsigning.Quarantine)
		idle := httpd.NewIdleController(time.Hour, func() {})
		idle.Start()
		defer idle.Stop()
		srv := testenv.NewServer(httpd.Config{DB: env.DB, FederationSigning: v, IdleAdmission: idle})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"https://hub.example"+daemontest.ProjectPath(project.ID)+"/federation/events:ingest", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+enrollment.Token)
		require.NoError(t, federationsigning.Sign(req, source))
		entered, release := make(chan struct{}, 1), make(chan struct{})
		req.Body = &pausedFederationUpload{Reader: bytes.NewReader(raw), entered: entered, release: release}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			done <- w
		}()
		<-entered
		require.Equal(t, httpd.IdleStateForeground, idle.Snapshot().State,
			"signed body verification must run under a foreground idle lease")
		close(release)
		w := <-done
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, httpd.IdleStateArmed, idle.Snapshot().State)
	})
}

// Signed transfers can wait on network or Docbank I/O for much longer than an
// event ingest. Their admission budget must not block federation sync.
func TestFederationSigningTransfersDoNotBlockIngest(t *testing.T) {
	t.Setenv("TEST_TRANSFER_ADMISSION_KEY", strings.Repeat("k", 64))
	source := signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_TRANSFER_ADMISSION_KEY"}
	env := testenv.New(t)
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "enrollment", SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "pull,push", Actor: "example-actor"})
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		verifier, err := federationsigning.NewVerifier("https://hub.example", []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.Enrollment.ID}}, state)
		require.NoError(t, err)
		defer func() { require.NoError(t, verifier.Close()) }()
		time.Sleep(federationsigning.Quarantine)
		srv := testenv.NewServer(httpd.Config{DB: env.DB, FederationSigning: verifier, FederationSigningRequired: true})
		t.Cleanup(func() { require.NoError(t, srv.Close()) })
		ingress, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerFederation})
		require.NoError(t, err)
		request := func(path string, body []byte, contentType string) *http.Request {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://hub.example"+path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+enrollment.Token)
			req.Header.Set("Content-Type", contentType)
			require.NoError(t, federationsigning.Sign(req, source))
			return req
		}
		entered, release := make(chan struct{}, 2), make(chan struct{})
		var unblock sync.Once
		defer unblock.Do(func() { close(release) })
		done := make(chan struct{}, 2)
		for range 2 {
			body := []byte("fixture attachment")
			path := daemontest.ProjectPath(project.ID) + "/federation/docbank/issues/example/uploads?project_uid=" + project.UID + "&origin=" + env.DB.InstanceUID() + "&name=file.pdf"
			req := request(path, body, "application/octet-stream")
			original := req.Body
			req.Body = &pausedFederationUpload{Reader: bytes.NewReader(body), entered: entered, release: release}
			_ = original.Close()
			go func() { ingress.ServeHTTP(httptest.NewRecorder(), req); done <- struct{}{} }()
		}
		for range 2 {
			<-entered
		}
		raw, err := json.Marshal(daemontest.FederationIngestBody())
		require.NoError(t, err)
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, request(daemontest.ProjectPath(project.ID)+"/federation/events:ingest", raw, "application/json"))
		unblock.Do(func() { close(release) })
		for range 2 {
			<-done
		}
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
}

type signingAuthorizationFaultStore struct {
	db.Storage
	calls int
}

func (s *signingAuthorizationFaultStore) AuthorizeFederationToken(ctx context.Context, token string, projectID int64, capability string) (db.FederationEnrollment, error) {
	s.calls++
	if s.calls == 2 {
		return db.FederationEnrollment{}, errors.New("synthetic authorization failure")
	}
	return s.Storage.AuthorizeFederationToken(ctx, token, projectID, capability)
}

func TestFederationSigningAuthorizationFailureIsLogged(t *testing.T) {
	t.Setenv("TEST_AUTH_LOG_KEY", strings.Repeat("k", 64))
	source := signingpolicy.Source{KeyID: "key-a", KeyEnv: "TEST_AUTH_LOG_KEY"}
	env := testenv.New(t)
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "enrollment", SpokeInstanceUID: daemontest.FederationTestSpokeUID, ProjectID: &project.ID, Capabilities: "pull", Actor: "example-actor"})
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		verifier, err := federationsigning.NewVerifier("https://hub.example", []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.Enrollment.ID}}, state)
		require.NoError(t, err)
		defer func() { require.NoError(t, verifier.Close()) }()
		time.Sleep(federationsigning.Quarantine)
		var logs bytes.Buffer
		srv := testenv.NewServer(httpd.Config{DB: &signingAuthorizationFaultStore{Storage: env.DB}, FederationSigning: verifier, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		t.Cleanup(func() { _ = srv.Close() })
		ingress, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: httpd.ListenerFederation})
		require.NoError(t, err)
		path := daemontest.ProjectPath(project.ID) + "/federation/metadata"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://hub.example"+path+"?secret=hidden", nil)
		req.Header.Set("Authorization", "Bearer "+enrollment.Token)
		require.NoError(t, federationsigning.Sign(req, source))
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, req)
		daemontest.AssertAPIError(t, w.Code, w.Body.Bytes(), http.StatusInternalServerError, "internal")
		require.Contains(t, w.Body.String(), `"message":"internal error"`)
		require.Contains(t, logs.String(), "authorize federation token")
		require.Contains(t, logs.String(), "synthetic authorization failure")
		require.Contains(t, logs.String(), "GET")
		require.Contains(t, logs.String(), path)
		require.NotContains(t, logs.String(), "secret=hidden")
	})
}
