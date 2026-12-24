package issueapi_test

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// An unblock request appears when a blocker closes, so a reader who may not
// read that blocker must not see it: the request would expose the blocker's
// close and reopen. A reader who may read every blocker still sees it.
func TestUnblockRequestHiddenFromReadersDeniedABlocker(t *testing.T) {
	for _, tc := range []struct {
		name           string
		blockerOutside bool
	}{
		{name: "blocker outside scope", blockerOutside: true},
		{name: "blocker inside scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
			project, err := env.DB.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			root := testfix.CreateIssue(t, env.DB, project.ID, "Allowed root", nil)
			blocked := testfix.CreateIssue(t, env.DB, project.ID, "Waiting work", &root)
			parent := &root
			if tc.blockerOutside {
				parent = nil
			}
			blocker := testfix.CreateIssue(t, env.DB, project.ID, "Prerequisite", parent)
			_, err = env.DB.CreateLink(ctx, db.CreateLinkParams{
				FromIssueID: blocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "coordinator",
			})
			require.NoError(t, err)
			_, err = env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
				IssueID: blocked.ID, Actor: "coordinator",
				Patch: map[string]jsontext.Value{"notify_on_unblock": jsontext.Value(`true`)},
			})
			require.NoError(t, err)
			_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
				PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
				Scope: &db.APITokenScope{
					Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
				},
				ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
			})
			require.NoError(t, err)
			_, _, _, err = env.DB.CloseIssue(ctx, blocker.ID, "done", "coordinator", "", nil)
			require.NoError(t, err)
			sweeper := sweep.NewDueNotificationSweeper(
				env.DB, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), &daemontest.CaptureHookSink{}), "UTC",
			)
			require.NoError(t, sweeper.RunOnce(ctx, time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)))
			stored, err := env.DB.IssueByID(ctx, blocked.ID)
			require.NoError(t, err)
			require.Contains(t, stored.Metadata, "No open blockers remain.", "the sweep wrote the request")

			base := fmt.Sprintf("/api/v1/projects/%d/issues/%s", project.ID, blocked.ShortID)
			for _, path := range []string{base, base + "/metadata", fmt.Sprintf("/api/v1/projects/%d/events", project.ID)} {
				resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer worker-token"})
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				if tc.blockerOutside {
					require.NotContains(t, string(body), "No open blockers remain.", path)
				} else {
					require.Contains(t, string(body), "No open blockers remain.", path)
				}
			}
			// A refused replace:false names the held request only to a caller
			// who may read it.
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, base+"/notifications",
				map[string]any{"to": "coordinator", "message": "mine", "replace": false},
				map[string]string{"Authorization": "Bearer worker-token"})
			require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
			if tc.blockerOutside {
				require.NotContains(t, string(body), "No open blockers remain.")
			} else {
				require.Contains(t, string(body), "No open blockers remain.")
			}
		})
	}
}
