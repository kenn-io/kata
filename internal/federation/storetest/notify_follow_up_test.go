package storetest

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/notification"
)

// A combined follow-up travels leaf -> relay -> root and survives replay.
func TestNotifyFollowUpRelayDelivery(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRecoveryRoot(t, backend)
			issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Await decision", Author: root.Account, Owner: new("waiting-owner")})
			require.NoError(t, err)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)
			status, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
			require.Equal(t, 200, status)
			require.True(t, acquired.Granted)
			local, err := leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			body := []byte(`{"to":"alex-outside","message":"Please decide","scheduled_on":"2099-11-10"}`)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/notifications", leaf.HTTP.URL, leaf.Project.ID, local.ShortID), bytes.NewReader(body))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+leaf.UserToken)
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, 200, response.StatusCode, string(raw))
			now := time.Date(2099, 11, 10, 0, 0, 0, 0, time.UTC)
			// Enabled spokes leave reminder generation to the root.
			sweeper := sweep.NewDueNotificationSweeper(leaf.Store, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), nil), "UTC")
			require.NoError(t, sweeper.RunOnce(t.Context(), now))
			local, err = leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.NotContains(t, string(local.Metadata), notification.MetadataKey("waiting-owner"))
			for range 2 { // A second synchronization must neither lose nor duplicate the mutation.
				federationtest.SyncRelayMatrixNode(t, leaf)
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
				saved, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				var values map[string]any
				require.NoError(t, json.Unmarshal([]byte(saved.Metadata), &values))
				require.Equal(t, "2099-11-10", values["scheduled_on"])
				require.Equal(t, map[string]any{"from": leaf.Account, "message": "Please decide"}, values[notification.MetadataKey("alex-outside")])
				events, err := node.Store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: node.Project.ID, IssueUID: issue.UID, Limit: 100})
				require.NoError(t, err)
				foldEvents := make([]db.FoldEvent, 0, len(events))
				for _, event := range events {
					var eventIssueUID string
					if event.IssueUID != nil {
						eventIssueUID = *event.IssueUID
					}
					foldEvents = append(foldEvents, db.FoldEvent{UID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, IssueUID: eventIssueUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, Payload: jsontext.Value(event.Payload)})
				}
				projection := db.FoldEvents(foldEvents)
				require.JSONEq(t, string(saved.Metadata), string(projection.IssueMetadata[issue.UID]))
			}
			rootSweeper := sweep.NewDueNotificationSweeper(root.Store, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), nil), "UTC")
			require.NoError(t, rootSweeper.RunOnce(t.Context(), now))
			saved, err := root.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Contains(t, string(saved.Metadata), notification.MetadataKey("waiting-owner"))
		})
	}
}
