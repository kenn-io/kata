package main

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaim_TTLFreshSpokeBacklogDefaultBudget(t *testing.T) {
	testClaimTTLSpokeBacklog(t, false)
}

func TestClaim_TTLFreshTargetBeforeSlowSecondBatch(t *testing.T) {
	testClaimTTLSpokeBacklog(t, true)
}

func testClaimTTLSpokeBacklog(t *testing.T, targetFirst bool) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	require.NoError(t, os.Unsetenv("KATA_HTTP_TIMEOUT"))
	hub := testenv.New(t)
	hubProject, err := hub.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), hubProject.ID, "tester")
	require.NoError(t, err)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var ingests atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
			n := ingests.Add(1)
			delay := 200 * time.Millisecond
			if targetFirst && n > 1 {
				delay = 6 * time.Second
			}
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hubProject.UID)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, project.Name))
	_, err = spoke.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: front.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	enrollment, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "claim,push", Actor: "tester"})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: front.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
	var issue db.Issue
	if targetFirst {
		issue, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Fresh target", Author: "tester"})
		require.NoError(t, err)
	}
	count := 50
	if targetFirst {
		count = 35
	}
	for i := range count {
		body := ""
		if targetFirst {
			body = strings.Repeat("example issue body\n", 1536)
		}
		_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated " + strconv.Itoa(i), Body: body, Author: "tester"})
		require.NoError(t, err)
	}
	if !targetFirst {
		issue, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Fresh target", Author: "tester"})
		require.NoError(t, err)
	}
	start := time.Now()
	out, err := runCLICapture(t, spoke, dir, "--as", "tester", "claim", issue.ShortID, "--ttl", "2h")
	if targetFirst {
		_, lookupErr := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		t.Logf("ingests=%d target lookup=%v elapsed=%s", ingests.Load(), lookupErr, time.Since(start))
	}
	require.NoError(t, err, out)
	require.Less(t, time.Since(start), 5*time.Second)
	require.Contains(t, out, "assigned to tester")
	require.Positive(t, ingests.Load())
	if targetFirst {
		require.EqualValues(t, 1, ingests.Load())
		binding, err := spoke.DB.FederationBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		pending, err := spoke.DB.PendingFederationPushEvents(t.Context(), project.ID, spoke.DB.InstanceUID(), binding.PushCursorEventID, 1000)
		require.NoError(t, err)
		require.NotEmpty(t, pending)
	}
	remote, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, remote.Owner)
	require.Equal(t, "tester", *remote.Owner)
}
