package daemontest

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// NativeCronEnrollmentFixture starts a hub with a project, a parent issue, and
// a cron job definition for it.
func NativeCronEnrollmentFixture(t *testing.T, options ...testenv.Option) (*testenv.Env, db.Project, db.Issue, cron.JobDefinition) {
	t.Helper()
	env := testenv.New(t, options...)
	project := SeedProject(t, env, "hub-project")
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Periodic work", Author: "tester"})
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	definition := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review service"}, Overlap: "allow", Catchup: "all"}
	return env, project, parent, definition
}

// CronForwardFixture is a spoke that forwards cron writes to its hub. Target
// is the spoke's server; Writes and Polls count what reached the hub.
type CronForwardFixture struct {
	Hub, Spoke, Target *testenv.Env
	Hp, Sp             db.Project
	Parent             db.Issue
	Definition         cron.JobDefinition
	Credential         config.FederationCredential
	EnrollmentID       int64
	Writes, Polls      *atomic.Int32
}

// NewCronForwardFixture starts a CronForwardFixture. configure may change the
// spoke's server before it starts.
func NewCronForwardFixture(t *testing.T, configure func(*CronForwardFixture, *httpd.Config)) *CronForwardFixture {
	t.Helper()
	hub, hp, _, definition := NativeCronEnrollmentFixture(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	_, err := spoke.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	sp, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hp.UID)
	require.NoError(t, err)
	enrollment := CreateClaimEnrollment(t, hub, hp.ID, spoke.DB.InstanceUID(), "push,pull")
	upstream, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	var writes, polls atomic.Int32
	hubEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/cron/jobs") && r.Method != http.MethodGet {
			writes.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/federation/events") && r.Method == http.MethodGet {
			polls.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(hubEndpoint.Close)

	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: sp.ID, Role: db.FederationRoleSpoke, HubURL: hubEndpoint.URL, HubProjectID: hp.ID, HubProjectUID: hp.UID, Actor: "tester", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(sp.UID, config.FederationCredential{HubURL: hubEndpoint.URL, HubProjectID: hp.ID, Token: enrollment.Token, Actor: "tester", Capabilities: "push,pull"}))
	parent, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: sp.ID, Title: "Local parent", Author: "tester"})
	require.NoError(t, err)
	definition.Issue.ParentUID = parent.UID

	f := &CronForwardFixture{Hub: hub, Spoke: spoke, Hp: hp, Sp: sp, Parent: parent, Definition: definition, EnrollmentID: enrollment.Enrollment.ID, Writes: &writes, Polls: &polls,
		Credential: config.FederationCredential{HubURL: hubEndpoint.URL, HubProjectID: hp.ID, Token: enrollment.Token, Actor: "tester", Capabilities: "push,pull"}}
	cfg := ForwardingTestConfig(httpd.Config{DB: spoke.DB})
	if configure != nil {
		configure(f, &cfg)
	}
	srv := testenv.NewServer(cfg)
	handler := srv.Handler()
	if cfg.HostAccess != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.Handler().ServeHTTP(w, r.WithContext(httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "tester"})))
		})
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	f.Target = &testenv.Env{DB: spoke.DB, URL: server.URL, HTTP: server.Client()}
	return f
}

// Put writes the fixture's job through the spoke.
func (f *CronForwardFixture) Put(t *testing.T, uid, expected string) (*http.Response, []byte) {
	t.Helper()
	return EnvDoRaw(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", f.Sp.ID, url.PathEscape(uid)), map[string]any{"actor": "tester", "name": "Review", "definition": f.Definition, "expected_event_uid": expected}, nil)
}

// CronHTTP sends a cron request and returns the status and body.
func CronHTTP(t *testing.T, env *testenv.Env, method, path string, body any) (int, []byte) {
	t.Helper()
	raw := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		raw = string(encoded)
	}
	response := DoReqEnv(t, env, method, env.URL+path, raw, "")
	return response.StatusCode, ReadClose(t, response)
}
