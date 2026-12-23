package issuecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestDaemonTransportPropagatesRequestTimeoutHeader(t *testing.T) {
	var seenHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader.Store(r.Header.Get(api.RequestTimeoutHeader))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("KATA_HTTP_TIMEOUT", "12s")
	hc, err := cli.MarkDaemonHTTPClient(srv.URL, &http.Client{Timeout: cli.EnvHTTPTimeout(cli.DefaultHTTPTimeout)})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/ping", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	raw, _ := seenHeader.Load().(string)
	ms, err := strconv.ParseInt(raw, 10, 64)
	require.NoError(t, err, "header %q", raw)
	assert.Greater(t, ms, int64(10_000))
	assert.LessOrEqual(t, ms, int64(12_000))
}

func TestClaim_StalledHubPushReturnsFederationOfflineNotDaemonUnavailable(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "1s")
	hub := testenv.New(t)
	hubProject, err := hub.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), hubProject.ID, "tester")
	require.NoError(t, err)

	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var claimCalls atomic.Int32
	stop := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claimCalls.Add(1)
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(func() { close(stop) })

	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hubProject.UID)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, project.Name))
	_, err = spoke.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: front.URL,
		HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID,
		ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	enrollment, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "claim,push", Actor: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL: front.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push",
	}))

	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Freshly created issue", Author: "tester",
	})
	require.NoError(t, err)

	_, err = clitest.RunCLICapture(t, spoke, dir, "--as", "tester", "claim", issue.ShortID, "--if-unowned", "--ttl", "2h")
	require.Error(t, err)
	cliErr := cli.ErrorFor(err, true)
	assert.Equal(t, "federation_offline", cliErr.Code, "expected federation_offline, got %+v", cliErr)
	assert.Equal(t, cli.KindFederationOffline, cliErr.Kind)
	assert.Equal(t, cli.ExitDaemonUnavail, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "spoke-project")
	assert.Contains(t, cliErr.Message, "claim was not sent")
	assert.Zero(t, claimCalls.Load())
}

func TestClaim_StalledHubClaimReturnsPendingAndRetryRecovers(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "1s")
	hub := testenv.New(t)
	hubProject, err := hub.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), hubProject.ID, "tester")
	require.NoError(t, err)

	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var claimCalls atomic.Int32
	firstEntered := make(chan struct{})
	firstProceed := make(chan struct{})
	firstDone := make(chan error, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
			bodyBytes, readErr := io.ReadAll(r.Body)
			close(firstEntered)
			<-firstProceed
			if readErr != nil {
				firstDone <- readErr
				return
			}
			fwd := r.Clone(context.WithoutCancel(r.Context()))
			fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			fwd.ContentLength = int64(len(bodyBytes))
			fwd.Host = target.Host
			proxy.ServeHTTP(httptest.NewRecorder(), fwd)
			firstDone <- nil
			return
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hubProject.UID)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, project.Name))
	_, err = spoke.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: front.URL,
		HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID,
		ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	enrollment, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "claim,push", Actor: "tester",
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL: front.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push",
	}
	require.NoError(t, config.WriteFederationCredential(project.UID, cred))

	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Pending claim CLI issue", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(spoke.DB, nil)(t.Context(), binding, cred))

	_, err = clitest.RunCLICapture(t, spoke, dir, "--as", "tester", "claim", issue.ShortID, "--if-unowned", "--ttl", "2h")
	<-firstEntered
	require.Error(t, err)
	cliErr := cli.ErrorFor(err, true)
	assert.Equal(t, api.CodeClaimPending, cliErr.Code, "expected claim_pending, got %+v", cliErr)
	assert.Equal(t, cli.KindClaimPending, cliErr.Kind)
	assert.Equal(t, cli.ExitDaemonUnavail, cliErr.ExitCode)
	assert.Contains(t, cliErr.Message, "spoke-project")

	// Let Attempt 1 finish committing on the hub, then retry with the same command.
	close(firstProceed)
	require.NoError(t, <-firstDone)
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	out, err := clitest.RunCLICapture(t, spoke, dir, "--as", "tester", "claim", issue.ShortID, "--if-unowned", "--ttl", "2h", "--json")
	require.NoError(t, err, out)
	var decoded struct {
		Issue struct {
			Owner               *string `json:"owner"`
			AssignmentExpiresOn *string `json:"assignment_expires_on"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	require.NotNil(t, decoded.Issue.Owner)
	assert.Equal(t, "tester", *decoded.Issue.Owner)
	require.NotNil(t, decoded.Issue.AssignmentExpiresOn)
}

// kata claim sends its daemon a budget that leaves a spoke's hub forward one
// full remote dial plus time to finish, after the daemon's 1 s headroom.
func TestClaimSendsBudgetThatOutlivesHubForward(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	env, dir := clitest.SetupCLIEnv(t)
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "claim budget")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	var claimBudget atomic.Value
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claimBudget.Store(r.Header.Get(api.RequestTimeoutHeader))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	proxied := *env
	proxied.URL = front.URL

	clitest.RunCLIAs(t, &proxied, dir, "agent1", "claim", issue.ShortID, "--ttl", "1h")

	raw, _ := claimBudget.Load().(string)
	ms, err := strconv.ParseInt(raw, 10, 64)
	require.NoError(t, err, "header %q", raw)
	assert.Greater(t, ms, int64(12_000))
	assert.LessOrEqual(t, ms, int64(15_000))
}

// Commands whose daemon request waits on a hub send a budget that outlives the
// daemon's 20 s hub request, so a hub reached on its second address still
// answers the CLI.
func TestHubForwardingCommandsSendBudgetThatOutlivesHubRequest(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	env, dir := clitest.SetupCLIEnv(t)
	project, err := env.DB.ProjectByName(t.Context(), "kata")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: project.UID, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	for _, tc := range []struct {
		name, pathSuffix string
		args             []string
	}{
		{"bridge connect", "/federation/bridges", []string{"federation", "bridge", "connect", "--project", "kata", "--hub-daemon", "hub", "--hub-project", "hub-project"}},
		{"bridge disconnect", "/disconnect", []string{"federation", "bridge", "disconnect", "--project", "kata"}},
		{"rebind", "/actions/rebind", []string{"federation", "rebind", "kata", "--hub", "hub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget atomic.Value
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, tc.pathSuffix) {
					budget.Store(r.Header.Get(api.RequestTimeoutHeader))
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			proxied := *env
			proxied.URL = front.URL

			out, cliErr := clitest.RunCLICapture(t, &proxied, dir, tc.args...)

			raw, _ := budget.Load().(string)
			ms, err := strconv.ParseInt(raw, 10, 64)
			require.NoError(t, err, "header %q; output: %s; error: %v", raw, out, cliErr)
			assert.Greater(t, ms, int64(20_000))
			assert.LessOrEqual(t, ms, int64(25_000))
		})
	}
}
