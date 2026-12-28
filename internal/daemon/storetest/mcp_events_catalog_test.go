package storetest

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/eventapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/mcpevents"
)

func TestMCPEventsCatalogChangesReloadOlderInboxContents(t *testing.T) {
	for _, change := range []string{"archive", "access grant"} {
		t.Run(change, func(t *testing.T) {
			projectAccessBackends(t, func(t *testing.T, store db.Storage) {
				ctx := t.Context()
				f := newEventsFixture(t, store)
				var recorder daemontest.PostRecorder
				svc, err := mcpevents.NewService(t.Context(), mcpevents.ServiceConfig{
					Store: store, Authority: f.authority,
					Keys:    mcpevents.NewFileKeyProvider(filepath.Join(t.TempDir(), "mcp-events.key")),
					Webhook: daemontest.MCPEventsWebhookRecording(t, &recorder),
				})
				require.NoError(t, err)
				subscribed, err := svc.Subscribe(ctx, f.outsider, mcpevents.ForwarderScope{All: true}, mcpevents.SubscribeRequest{
					Name: mcpevents.EventName, Arguments: mcpevents.Arguments{For: "example-user"},
					Delivery: mcpevents.Delivery{Mode: "webhook", URL: daemontest.MCPEventsURL, Secret: daemontest.MCPEventsSecret},
				})
				require.NoError(t, err)
				require.NoError(t, svc.Drain(ctx))
				require.Empty(t, recorder.All(), "new subscriptions start after existing pending requests")
				if change == "archive" {
					_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: f.public.ID, Actor: db.BootstrapActor, Force: true})
				} else {
					_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: f.hidden.UID, Visibility: "all"}, db.BootstrapActor)
				}
				require.NoError(t, err)
				svc.Recheck()
				require.NoError(t, svc.Drain(ctx))
				posts := recorder.All()
				require.Len(t, posts, 1, "catalog changes reload inbox state even when its requests are older than the subscription")
				assert.Empty(t, posts[0].Type, "a ping, not a control")
				after, err := store.GetMCPEventSubscription(ctx, subscribed.ID)
				require.NoError(t, err)
				assert.Equal(t, db.MCPEventStateActive, after.State)
				count := len(posts)
				svc.Recheck()
				require.NoError(t, svc.Drain(ctx))
				assert.Len(t, recorder.All(), count, "unchanged visibility does not ping again")
			})
		})
	}
}

// Neither a daemon restart nor a policy change that leaves the subscriber's
// visible projects unchanged asks the receiver to reload its inbox.
func TestMCPEventsUnchangedVisibilitySendsNoPing(t *testing.T) {
	for _, change := range []string{"restart", "unrelated project"} {
		t.Run(change, func(t *testing.T) {
			projectAccessBackends(t, func(t *testing.T, store db.Storage) {
				ctx := t.Context()
				f := newEventsFixture(t, store)
				keyPath := filepath.Join(t.TempDir(), "mcp-events.key")
				var recorder daemontest.PostRecorder
				newService := func() *mcpevents.Service {
					svc, err := mcpevents.NewService(t.Context(), mcpevents.ServiceConfig{
						Store: store, Authority: f.authority, Keys: mcpevents.NewFileKeyProvider(keyPath),
						Webhook: daemontest.MCPEventsWebhookRecording(t, &recorder),
					})
					require.NoError(t, err)
					return svc
				}
				svc := newService()
				_, err := svc.Subscribe(ctx, f.outsider, mcpevents.ForwarderScope{All: true}, mcpevents.SubscribeRequest{
					Name: mcpevents.EventName, Arguments: mcpevents.Arguments{For: "example-user"},
					Delivery: mcpevents.Delivery{Mode: "webhook", URL: daemontest.MCPEventsURL, Secret: daemontest.MCPEventsSecret},
				})
				require.NoError(t, err)
				require.NoError(t, svc.Drain(ctx))
				require.Empty(t, recorder.All())

				if change == "restart" {
					svc = newService()
				} else {
					// The outsider cannot see the new team project.
					project, err := store.CreateProject(ctx, "team-project")
					require.NoError(t, err)
					_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams", TeamUIDs: []string{f.teamUID}}, db.BootstrapActor)
					require.NoError(t, err)
					svc.Recheck()
				}
				require.NoError(t, svc.Drain(ctx))
				assert.Empty(t, recorder.All(), "the receiver's inbox view did not change")
			})
		})
	}
}

// A full restore can roll an inbox back, for example by bringing back a
// request that was later cleared, with no new event. The scan position never
// travels in a backup, so the first pass after a restore pings every active
// subscription once, even though its visible projects are unchanged.
func TestMCPEventsRestoreFromBackupPingsOnce(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		ctx := t.Context()
		f := newEventsFixture(t, store)
		keyPath := filepath.Join(t.TempDir(), "mcp-events.key")
		var recorder daemontest.PostRecorder
		svc, err := mcpevents.NewService(t.Context(), mcpevents.ServiceConfig{
			Store: store, Authority: f.authority, Keys: mcpevents.NewFileKeyProvider(keyPath),
			Webhook: daemontest.MCPEventsWebhookRecording(t, &recorder),
		})
		require.NoError(t, err)
		_, err = svc.Subscribe(ctx, f.outsider, mcpevents.ForwarderScope{All: true}, mcpevents.SubscribeRequest{
			Name: mcpevents.EventName, Arguments: mcpevents.Arguments{For: "example-user"},
			Delivery: mcpevents.Delivery{Mode: "webhook", URL: daemontest.MCPEventsURL, Secret: daemontest.MCPEventsSecret},
		})
		require.NoError(t, err)
		require.NoError(t, svc.Drain(ctx))
		require.Empty(t, recorder.All())

		var backup bytes.Buffer
		require.NoError(t, jsonl.Export(ctx, store, &backup, jsonl.ExportOptions{IncludeDeleted: true}))
		restored, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restored.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, restored.Close()) })
		require.NoError(t, jsonl.Import(ctx, &backup, restored))

		svc, err = mcpevents.NewService(t.Context(), mcpevents.ServiceConfig{
			Store: restored, Keys: mcpevents.NewFileKeyProvider(keyPath),
			Authority: eventapi.NewMCPEventsAuthority(httpd.Config{DB: restored, Auth: config.AuthConfig{Token: "configured", RequireTokenIdentity: true}}),
			Webhook:   daemontest.MCPEventsWebhookRecording(t, &recorder),
		})
		require.NoError(t, err)
		require.True(t, svc.Availability().Enabled, svc.Availability().Reason)
		require.NoError(t, svc.Drain(ctx))
		require.Len(t, recorder.All(), 1, "the restored subscription reloads")
		assert.Empty(t, recorder.All()[0].Type, "a ping, not a control")
		require.NoError(t, svc.Drain(ctx))
		assert.Len(t, recorder.All(), 1, "once")
	})
}
