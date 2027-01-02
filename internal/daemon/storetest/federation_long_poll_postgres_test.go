package storetest

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

type postgresHubProcess struct {
	store  *pgstore.Store
	reads  *daemontest.FederationReadProbe
	server *httptest.Server
}

func newPostgresHubProcess(t testing.TB, dsn string) postgresHubProcess {
	t.Helper()
	store, err := pgstore.Open(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reads := daemontest.NewFederationReadProbe(store)
	hub := daemon.NewServer(httpd.Config{DB: reads.HubStore(), StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = hub.Close() })
	server := httptest.NewServer(hub.Handler())
	t.Cleanup(server.Close)
	return postgresHubProcess{store: store, reads: reads, server: server}
}

func TestFederationPollWaitWakesAcrossPostgresHubProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	writer := newPostgresHubProcess(t, dsn)
	poller := newPostgresHubProcess(t, dsn)
	project, err := writer.store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = writer.store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	_, err = writer.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token: "long-poll-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	eventsURL := fmt.Sprintf("%s%s/federation/events", poller.server.URL, daemontest.ProjectPath(project.ID))
	first := sendLongPoll(t.Context(), http.DefaultClient, eventsURL+"?after_id=0")
	require.NoError(t, first.Err)
	cursor := first.Body.NextAfterID

	reads := poller.reads.ReadsReturned()
	done := make(chan daemontest.LongPollResult, 1)
	go func() {
		done <- sendLongPoll(t.Context(), http.DefaultClient, fmt.Sprintf("%s?after_id=%d&wait=30", eventsURL, cursor))
	}()
	// The poll subscribes to wakeups before its first read, so the commit
	// below reaches it only through the wake bridge.
	poller.reads.WaitForReads(t, reads+1)
	createIssueOnPostgresHub(t, writer.server.URL, project.ID, "Committed by another hub process")
	select {
	case result := <-done:
		require.NoError(t, result.Err)
		require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
		require.NotEmpty(t, result.Body.Events)
		require.Less(t, result.Elapsed, 10*time.Second)
	case <-time.After(15 * time.Second):
		t.Fatal("held poll on one hub process did not wake for an event committed by another")
	}
}

func createIssueOnPostgresHub(t testing.TB, baseURL string, projectID int64, title string) {
	t.Helper()
	body := fmt.Sprintf(`{"actor":"tester","title":%q}`, title)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		baseURL+daemontest.ProjectPath(projectID)+"/issues", bytes.NewBufferString(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request) //nolint:gosec // test-owned loopback daemon
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
}
