package federation

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestDirectPushFutureClockQuarantinesBatch(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project", "other-project")
	spoke, local, credentials := newHeldEventSpoke(t, "sqlite", hub, projects)
	t.Cleanup(func() { _ = spoke.Close() })
	valid, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local[0].ID, Title: "valid", Author: "worker"})
	require.NoError(t, err)
	future, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local[0].ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	event.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
	require.NoError(t, err)
	writer := spoke.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = writer.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1,content_hash=$2 WHERE uid=$3`, event.HLCPhysicalMS, event.ContentHash, event.UID)
	require.NoError(t, err)
	binding, err := spoke.FederationBindingByProject(ctx, local[0].ID)
	require.NoError(t, err)
	require.ErrorContains(t, SyncFederationOnce(ctx, spoke, binding, credentials[local[0].UID], credentials), event.UID)
	quarantine, err := spoke.ActiveFederationQuarantine(ctx, local[0].ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	require.Contains(t, quarantine.Error, event.UID)
	require.Contains(t, quarantine.Error, "2100-01-01")
	require.Contains(t, quarantine.Error, "ahead")
	server := httptest.NewServer(daemon.NewServer(daemon.ServerConfig{DB: spoke, Broadcaster: daemon.NewEventBroadcaster()}).Handler())
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/federation/status", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var status api.FederationStatusBody
	require.NoError(t, json.UnmarshalRead(response.Body, &status))
	var matched bool
	for _, project := range status.Statuses {
		if project.ProjectID == local[0].ID {
			require.Len(t, project.ActiveQuarantines, 1)
			require.Contains(t, project.ActiveQuarantines[0].Error, event.UID)
			require.Contains(t, project.ActiveQuarantines[0].Error, "2100-01-01")
			matched = true
		}
	}
	require.True(t, matched)
	_, err = hub.DB.IssueByUID(ctx, valid.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = hub.DB.IssueByUID(ctx, future.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	before := time.Now()
	_, hubEvent, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub edit", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, before.UnixMilli(), hubEvent.HLCPhysicalMS, 1000)
}
