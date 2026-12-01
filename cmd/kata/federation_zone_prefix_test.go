package main

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationStatusAfterZonedDateBoundary(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	project, err := hub.DB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	local, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-project", project.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, Actor: "worker"})
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &project.ID, Capabilities: "pull", Actor: "worker"})
	require.NoError(t, err)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events") {
			r.Header.Set(db.EventFeaturesHeader, db.CronEventFeature+","+db.IssueMoveEventFeature)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	creds := config.FederationCredential{HubURL: server.URL, HubProjectID: project.ID, Token: grant.Token, Actor: "worker", Capabilities: "pull"}
	before, event, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	zoned, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(ctx, spoke.DB, binding, creds))
	_, err = spoke.DB.IssueByUID(ctx, before.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = spoke.DB.IssueByUID(ctx, zoned.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	binding, err = spoke.DB.FederationBindingByProject(ctx, local.ID)
	require.NoError(t, err)
	require.Equal(t, event.ID, binding.PullCursorEventID)
	require.Error(t, federation.SyncFederationOnce(ctx, spoke.DB, binding, creds))
	out := requireCmdOutput(t, spoke, "federation", "status")
	require.Contains(t, out, db.IssueDateZoneEventFeature)
}
