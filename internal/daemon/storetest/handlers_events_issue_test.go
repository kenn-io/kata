package storetest

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

// A close pulled from a hub is stored with its issue UID in the header and no
// local issue row. Issue history must still return it and select it.
func TestPollProjectEventsIssuePulledClose(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store, "pulled")
		issue := f.Visible
		expiresAt := time.Now().UTC().Add(time.Hour)
		_, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
			PlaintextToken: "history-token-pulled", Actor: "member", AdminActor: db.BootstrapActor,
			Scope: &db.APITokenScope{
				Kind: db.APITokenScopeIssueSubtree, ProjectUID: f.Public.UID, RootIssueUID: issue.UID,
			}, ExpiresAt: &expiresAt,
		})
		require.NoError(t, err)
		_, closed, changed, err := store.CloseIssueWithEvents(t.Context(), issue.ID, "done", "member", "Closed before newer federated evidence.", nil)
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closed, 1)
		remote := db.RemoteEvent{
			EventUID: fmt.Sprintf("%026d", 1), OriginInstanceUID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ",
			ProjectUID: f.Public.UID, ProjectName: f.Public.Name, IssueUID: &issue.UID,
			Type: "issue.closed", Actor: "member", HLCPhysicalMS: closed[0].HLCPhysicalMS + 1,
			Payload:   jsontext.Value(`{"reason":"done","transcript":{"agent":"pi","session_id":"pulled-1"},"evidence":[{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}]}`),
			CreatedAt: closed[0].CreatedAt,
		}
		remote.ContentHash, err = db.RemoteEventContentHash(remote)
		require.NoError(t, err)
		inserted, err := store.InsertRemoteEvent(t.Context(), f.Public.ID, remote)
		require.NoError(t, err)
		require.True(t, inserted)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", daemontest.ScopedProjectPath(f.Public.ID, "events"), issue.UID)
		for _, token := range []string{"member-pulled-test-token", "history-token-pulled"} {
			status, _, body := f.Request(t, http.MethodGet, path, "", nil, map[string]string{"Authorization": "Bearer " + token})
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			require.Equal(t, remote.EventUID, page.EffectiveCloseEventUID, string(body))
			var selected *api.EventEnvelope
			for i := range page.Events {
				if page.Events[i].EventUID == remote.EventUID {
					selected = &page.Events[i]
				}
			}
			require.NotNil(t, selected, "the selected close must be returned in issue history")
			require.NotNil(t, selected.IssueUID)
			require.Equal(t, issue.UID, *selected.IssueUID)
			require.Contains(t, string(selected.Payload), "0123456789abcdef0123456789abcdef01234567")
			for _, query := range []string{"session=pulled-1", "issue=" + issue.UID + "&session=pulled-1"} {
				auditPath := fmt.Sprintf("/api/v1/audit/closes?project_id=%d&%s", f.Public.ID, query)
				status, _, body := f.Request(t, http.MethodGet, auditPath, "", nil, map[string]string{"Authorization": "Bearer " + token})
				require.Equal(t, http.StatusOK, status, string(body))
				var audit api.AuditClosesResponse
				require.NoError(t, json.Unmarshal(body, &audit.Body))
				require.Len(t, audit.Body.Rows, 1, "%s: %s", token, body)
				row := audit.Body.Rows[0]
				require.Equal(t, issue.ShortID, row.Issue)
				require.NotNil(t, row.Transcript)
				require.Equal(t, "pulled-1", row.Transcript.SessionID)
				require.Equal(t, []string{"commit"}, row.EvidenceTypes)
			}
		}
	})
}

func TestUISnapshotReturnsCloseBeyondHistoryLimit(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, closed, changed, err := store.CloseIssueWithEvents(t.Context(), f.Visible.ID, "done", "member", "Finished", nil)
		require.NoError(t, err)
		require.True(t, changed)
		for range 501 {
			_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.Visible.ID, Author: "member", Body: "follow-up"})
			require.NoError(t, err)
		}
		path := "/api/v1/ui/snapshot?view=all-open&include_history=true&selected_issue_uid=" + f.Visible.UID
		status, _, body := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var snapshot struct {
			Selected struct {
				EffectiveCloseEvent *db.Event  `json:"effective_close_event"`
				History             []db.Event `json:"history"`
			} `json:"selected"`
		}
		require.NoError(t, json.Unmarshal(body, &snapshot))
		require.Len(t, snapshot.Selected.History, 500)
		require.NotNil(t, snapshot.Selected.EffectiveCloseEvent)
		require.Equal(t, closed[0].UID, snapshot.Selected.EffectiveCloseEvent.UID)
		for _, event := range snapshot.Selected.History {
			require.NotEqual(t, closed[0].UID, event.UID)
		}
	})
}

func TestPollProjectEventsIssueHidesEffectiveCloseWithPrivateReference(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		for referenceForm := range 2 {
			for evidenceForm := range 2 {
				t.Run(fmt.Sprintf("reference-%d/evidence-%d", referenceForm, evidenceForm), func(t *testing.T) {
					visible, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
						ProjectID: f.Public.ID, Title: "Visible close evidence source", Author: "member",
					})
					require.NoError(t, err)

					evidenceType, reason := "duplicate-of", "duplicate"
					if evidenceForm == 1 {
						evidenceType, reason = "superseded-by", "superseded"
					}
					issueRef := f.Issue.UID
					if referenceForm == 1 {
						issueRef = f.Private.Name + "#" + f.Issue.ShortID
					}
					_, closeEvents, changed, err := store.CloseIssueWithEvents(t.Context(), visible.ID, reason, "member",
						"Closed with a reference to a restricted issue.", []db.Evidence{{
							Type: evidenceType, IssueRef: issueRef,
						}})
					require.NoError(t, err)
					require.True(t, changed)
					require.Len(t, closeEvents, 1)

					path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true", daemontest.ScopedProjectPath(f.Public.ID, "events"), url.QueryEscape(visible.UID))
					status, _, body := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
					require.Equal(t, http.StatusOK, status, string(body))
					var page api.PollEventsBody
					require.NoError(t, json.Unmarshal(body, &page))
					require.Empty(t, page.EffectiveCloseEventUID, string(body))
					for _, event := range page.Events {
						require.NotEqual(t, "issue.closed", event.Type, "a close with a hidden evidence target must remain omitted")
					}
				})
			}
		}
	})
}

func TestPollProjectEventsIssueOmitsCloseWhenEvidenceReferenceMovesBetweenAuthorizedProjects(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		target, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.Public.ID, Title: "Evidence target", Author: "member",
		})
		require.NoError(t, err)
		_, closeEvents, changed, err := store.CloseIssueWithEvents(t.Context(), f.Visible.ID, "duplicate", "member",
			"Closed with a historical short reference to its duplicate.", []db.Evidence{{
				Type: "duplicate-of", IssueRef: target.ShortID,
			}})
		require.NoError(t, err)
		require.True(t, changed)
		require.Len(t, closeEvents, 1)

		_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: target.ID, FromProjectID: f.Public.ID, ToProjectID: f.Private.ID,
			IfMatchRev: target.Revision, Actor: "member", Single: true,
		})
		require.NoError(t, err)

		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true",
			daemontest.ScopedProjectPath(f.Public.ID, "events"), url.QueryEscape(f.Visible.UID))
		status, _, body := f.Request(t, http.MethodGet, path, "member", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.Empty(t, page.EffectiveCloseEventUID, string(body))
		for _, event := range page.Events {
			require.NotEqual(t, "issue.closed", event.Type,
				"a close replaced by a reference reset must not be advertised as the effective close")
		}
	})
}

func TestPollProjectEventsIssueSurvivesUnrelatedPolicyChangeWithHiddenEndpoint(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, _, err := store.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
			FromIssueID: f.Visible.ID, ToIssueID: f.Issue.ID, Type: "blocks", Author: "member",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: f.Visible.ID,
			FromShortID: f.Visible.ShortID, FromUID: f.Visible.UID,
			ToShortID: f.Issue.ShortID, ToUID: f.Issue.UID, Actor: "member",
		})
		require.NoError(t, err)
		_, closed, _, err := store.CloseIssueWithEvents(t.Context(), f.Visible.ID, "done", "member",
			"Completed the visible task.", []db.Evidence{{Type: "commit", SHA: "0123456789abcdef0123456789abcdef01234567"}})
		require.NoError(t, err)
		require.Len(t, closed, 1)

		f = projectAccessFixtureWithStorage(t, f, projectAccessReleaseStore{
			Storage: store,
			afterEventsAfter: func([]db.Event) {
				_, err := store.SetTeamMembership(t.Context(), f.Team.UID, "unrelated-actor", true, "admin")
				require.NoError(t, err)
			},
		})
		path := fmt.Sprintf("%s?issue=%s&include_effective_close_event_uid=true",
			daemontest.ScopedProjectPath(f.Public.ID, "events"), url.QueryEscape(f.Visible.UID))
		status, _, body := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.Equal(t, closed[0].UID, page.EffectiveCloseEventUID)
	})
}

func TestPollProjectEventsIssueOmitsPrivatePeerEvents(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: f.Visible.ID, ToIssueID: f.Issue.ID, Type: "parent", Author: "member",
		})
		require.NoError(t, err)
		after, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		_, events, _, err := store.CloseIssueWithEvents(t.Context(), f.Visible.ID, "done", "member", "Completed visible task", nil)
		require.NoError(t, err)
		require.Len(t, events, 1)
		path := fmt.Sprintf("%s?issue=%s&after_id=%d", daemontest.ScopedProjectPath(f.Public.ID, "events"), f.Visible.UID, after)
		// Even a nonmatching filter must advance past the hidden close.
		status, _, body := f.Request(t, http.MethodGet, path+"&type=issue.reopened", "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var filtered api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &filtered))
		require.Empty(t, filtered.Events)
		require.Equal(t, events[0].ID, filtered.NextAfterID)
		_, comment, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.Visible.ID, Author: "member", Body: "Visible follow-up"})
		require.NoError(t, err)
		// History omits the event that names a private peer instead of
		// truncating the read at it.
		status, headers, body := f.Request(t, http.MethodGet, path, "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.Equal(t, f.Visible.UID, headers.Get("X-Kata-Events-Issue-UID"))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.False(t, page.ResetRequired)
		require.Len(t, page.Events, 1, string(body))
		require.Equal(t, comment.ID, page.Events[0].EventID)
		require.Equal(t, comment.ID, page.NextAfterID)
		require.NotContains(t, string(body), f.Issue.UID)
	})
}

func TestPollProjectEventsMovedIssueRespectsHistoricalProjectAccess(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: f.Issue.ID, FromProjectID: f.Private.ID, ToProjectID: f.Public.ID, IfMatchRev: f.Issue.Revision, Actor: "member"})
		require.NoError(t, err)
		path := fmt.Sprintf("%s?issue=%s", daemontest.ScopedProjectPath(f.Public.ID, "events"), f.Issue.UID)
		for _, tc := range []struct {
			actor       string
			wantCreated bool
		}{{"member", true}, {"nonmember", false}} {
			status, _, body := f.Request(t, http.MethodGet, path, tc.actor, nil, nil)
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			found := false
			for _, event := range page.Events {
				if event.Type == "issue.created" {
					found = true
				}
			}
			require.Equal(t, tc.wantCreated, found, string(body))
		}
	})
}
