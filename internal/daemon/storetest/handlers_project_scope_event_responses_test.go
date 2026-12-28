package storetest

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestProjectScopedCloseMutationHidesRestrictedParentReference(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		fixture := daemontest.NewProjectAccessFixture(t, store)
		child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: fixture.Public.ID, Title: "Task with restricted parent", Author: "member",
		})
		require.NoError(t, err)
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: child.ID, ToIssueID: fixture.Issue.ID,
			Type:   "parent",
			Author: "member",
		})
		require.NoError(t, err)

		status, _, body := fixture.Request(t, "POST",
			fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", fixture.Public.ID, child.ShortID),
			"nonmember", map[string]any{
				"actor": "nonmember", "reason": "done",
				"message":  "Completed task after confirming every requested check.",
				"evidence": []map[string]any{{"type": "test", "command": "go test ./..."}},
			}, nil)
		require.Equalf(t, 200, status, "response body: %s", body)
		var response struct {
			Issue   db.Issue  `json:"issue"`
			Event   *db.Event `json:"event"`
			Changed bool      `json:"changed"`
		}
		require.NoError(t, json.Unmarshal(body, &response))
		require.True(t, response.Changed, "the close mutation still commits")
		require.Nil(t, response.Event,
			"the response must follow event-read filtering when the close parent is restricted")
		require.NotContains(t, string(body), fixture.Issue.UID,
			"the response must not disclose an inaccessible parent UID")
		require.NotRegexp(t, `\b`+fixture.Issue.ShortID+`\b`, string(body),
			"the response must not disclose an inaccessible parent short ID")
		closed, err := store.IssueByID(t.Context(), child.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", closed.Status,
			"filtering response event references must not undo or block the close")
	})
}

func TestProjectScopedCloseRetryHidesRestrictedEvidenceReference(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		fixture := daemontest.NewProjectAccessFixture(t, store)
		source, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: fixture.Public.ID, Title: "Duplicate request", Author: "member",
		})
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", fixture.Public.ID, source.ShortID)
		headers := map[string]string{"Idempotency-Key": "close-duplicate-with-restricted-evidence"}
		body := map[string]any{
			"actor":          "member",
			"reason":         "duplicate",
			"message":        "This request duplicates the existing tracked issue.",
			"retry_protocol": "close-v1",
			"evidence": []map[string]any{{
				"type": "duplicate-of", "issue_ref": fixture.Visible.ShortID,
			}},
		}

		status, _, responseBody := fixture.Request(t, "POST", path, "member", body, headers)
		require.Equalf(t, 200, status, "first close response: %s", responseBody)
		var first struct {
			Event *db.Event `json:"event"`
		}
		require.NoError(t, json.Unmarshal(responseBody, &first))
		require.NotNil(t, first.Event)
		require.Contains(t, string(first.Event.Payload), fixture.Visible.UID)

		target, err := store.IssueByID(t.Context(), fixture.Visible.ID)
		require.NoError(t, err)
		_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: target.ID, FromProjectID: fixture.Public.ID, ToProjectID: fixture.Private.ID,
			IfMatchRev: target.Revision, Actor: "admin",
		})
		require.NoError(t, err)
		_, err = store.SetTeamMembership(t.Context(), fixture.Team.UID, "member", false, "admin")
		require.NoError(t, err)

		status, _, responseBody = fixture.Request(t, "POST", path, "member", body, headers)
		require.Equalf(t, 200, status, "idempotent close retry response: %s", responseBody)
		var retry struct {
			OriginalEvent *db.Event `json:"original_event"`
			Reused        bool      `json:"reused"`
		}
		require.NoError(t, json.Unmarshal(responseBody, &retry))
		require.True(t, retry.Reused)
		require.Nil(t, retry.OriginalEvent,
			"a receipt whose duplicate-of target is outside the current project scope must be omitted")
		require.NotRegexp(t, `\b`+fixture.Visible.ShortID+`\b`, string(responseBody),
			"the inaccessible evidence reference must not be returned by the retry")
	})
}

func TestProjectScopedCloseReceiptsResolveEvidenceReferenceForms(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		fixture := daemontest.NewProjectAccessFixture(t, store)
		for _, refCase := range []struct {
			name string
			ref  string
		}{
			{name: "ULID", ref: fixture.Visible.UID},
			{name: "qualified short ID", ref: fixture.Public.Name + "#" + fixture.Visible.ShortID},
		} {
			t.Run(refCase.name, func(t *testing.T) {
				source, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: fixture.Public.ID, Title: "Duplicate request " + refCase.name, Author: "member",
				})
				require.NoError(t, err)
				path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", fixture.Public.ID, source.ShortID)
				headers := map[string]string{"Idempotency-Key": "close-visible-evidence-" + source.ShortID}
				body := map[string]any{
					"actor": "member", "reason": "duplicate",
					"message":        "This request duplicates the existing tracked issue.",
					"retry_protocol": "close-v1",
					"evidence":       []map[string]any{{"type": "duplicate-of", "issue_ref": refCase.ref}},
				}

				status, _, responseBody := fixture.Request(t, "POST", path, "member", body, headers)
				require.Equalf(t, 200, status, "first close response: %s", responseBody)
				var first struct {
					Event *db.Event `json:"event"`
				}
				require.NoError(t, json.Unmarshal(responseBody, &first))
				require.NotNil(t, first.Event,
					"a successful close must retain its receipt when evidence uses a supported reference form")
				require.Contains(t, first.Event.Payload, fixture.Visible.UID)

				status, _, responseBody = fixture.Request(t, "POST", path, "member", body, headers)
				require.Equalf(t, 200, status, "idempotent close retry response: %s", responseBody)
				var retry struct {
					OriginalEvent *db.Event `json:"original_event"`
					Reused        bool      `json:"reused"`
				}
				require.NoError(t, json.Unmarshal(responseBody, &retry))
				require.True(t, retry.Reused)
				require.NotNil(t, retry.OriginalEvent,
					"a keyed retry must retain its receipt when evidence uses a supported reference form")
				require.Contains(t, retry.OriginalEvent.Payload, fixture.Visible.UID)
			})
		}
	})
}

func TestProjectScopedIssueShowOmitsRestrictedParent(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		fixture := daemontest.NewProjectAccessFixture(t, store)
		child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: fixture.Public.ID, Title: "Visible child", Author: "member",
		})
		require.NoError(t, err)
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: child.ID, ToIssueID: fixture.Issue.ID, Type: "parent", Author: "member",
		})
		require.NoError(t, err)

		status, _, body := fixture.Request(t, "GET",
			fmt.Sprintf("/api/v1/projects/%d/issues/%s", fixture.Public.ID, child.ShortID),
			"nonmember", nil, nil)
		require.Equalf(t, 200, status, "showing a visible issue must omit its inaccessible parent: %s", body)
		var response struct {
			Parent *struct {
				UID         string `json:"uid"`
				ShortID     string `json:"short_id"`
				QualifiedID string `json:"qualified_id"`
			} `json:"parent"`
		}
		require.NoError(t, json.Unmarshal(body, &response))
		require.Nil(t, response.Parent, "an inaccessible parent must be omitted from the visible child")
		require.NotContains(t, string(body), fixture.Issue.UID)
		require.NotRegexp(t, `\b`+fixture.Issue.ShortID+`\b`, string(body))
		require.NotContains(t, string(body), daemontest.ProjectAccessCanary)
	})
}

func TestProjectScopedLabelOmitsTranscript(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		status, _, body := f.Request(t, "POST", fmt.Sprintf("/api/v1/projects/%d/issues/%s/labels", f.Public.ID, f.Visible.ShortID), "nonmember",
			map[string]string{"actor": "nonmember", "label": "example"},
			map[string]string{"X-Kata-Transcript": `{"agent":"worker","session_id":"session-1"}`})
		require.Equalf(t, 200, status, "response body: %s", body)
		require.NotContains(t, string(body), "transcript")
		var response struct {
			Event db.Event `json:"event"`
		}
		require.NoError(t, json.Unmarshal(body, &response))
		events, err := store.EventsByUIDs(t.Context(), f.Public.ID, []string{response.Event.UID})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Contains(t, events[0].Payload, `"session_id":"session-1"`)
	})
}
