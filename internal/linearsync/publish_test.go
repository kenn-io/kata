package linearsync

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func openPublishLinear(t *testing.T, c *Client, cfg Config) issuesync.PublishSession {
	t.Helper()
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	session, err := NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "linear", SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(), Config: raw})
	require.NoError(t, err)
	return session
}
func publishLinearTransport(t *testing.T, create func(map[string]any) (*http.Response, error), read func() map[string]any, noOpen ...bool) roundTrip {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		require.Equal(t, endpoint, r.URL.String())
		require.Equal(t, "example-key", r.Header.Get("Authorization"))
		query, v := requestBody(t, r)
		switch {
		case strings.Contains(query, "KataLinearScope"):
			return dataResponse(map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspaceID}}, "team": map[string]any{"id": teamID, "name": "Example team", "organization": map[string]any{"id": workspaceID}, "archivedAt": nil}}), nil
		case strings.Contains(query, "KataLinearProject"):
			return dataResponse(map[string]any{"project": map[string]any{"id": projectID, "name": "Example project", "archivedAt": nil, "trashed": false, "teams": map[string]any{"nodes": []any{map[string]any{"id": teamID}}}}}), nil
		case strings.Contains(query, "KataLinearStates"):
			if len(noOpen) > 0 && noOpen[0] {
				return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": stateID, "type": "completed", "position": 0, "team": map[string]any{"id": teamID}}}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
			}
			return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": stateID, "type": "unstarted", "position": 0, "team": map[string]any{"id": teamID}, "archivedAt": nil}}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearCreate"):
			return create(v)
		case strings.Contains(query, "KataLinearPublished"):
			require.Equal(t, issueID, v["id"])
			return dataResponse(map[string]any{"issue": read()}), nil
		default:
			t.Errorf("unexpected query %s", query)
			return response(400, `{}`), nil
		}
	}
}
func TestPublishLinearCreateAndRead(t *testing.T) {
	for _, withProject := range []bool{false, true} {
		for _, body := range []string{"", "**世界**\nBody"} {
			t.Run(body+map[bool]string{false: "team", true: "project"}[withProject], func(t *testing.T) {
				cfg := testConfig()
				if withProject {
					cfg.ProjectID = projectID
				}
				creates, admissions := 0, 0
				wire := func() map[string]any {
					i := wireIssue()
					if withProject {
						i["project"] = map[string]any{"id": projectID}
					}
					return i
				}
				c := mockClient(t, publishLinearTransport(t, func(v map[string]any) (*http.Response, error) {
					creates++
					require.Equal(t, 1, admissions)
					input := map[string]any{"teamId": teamID, "title": "Native 🐟", "description": body, "stateId": stateID}
					if withProject {
						input["projectId"] = projectID
					}
					require.Equal(t, map[string]any{"input": input}, v)
					return dataResponse(map[string]any{"issueCreate": map[string]any{"success": true, "issue": wire()}}), nil
				}, wire))
				s := openPublishLinear(t, c, cfg)
				remote, err := s.Create(t.Context(), db.Issue{Title: "Native 🐟", Body: body, Status: "open"}, func(context.Context) error { admissions++; return nil })
				require.NoError(t, err)
				require.Equal(t, "issue:"+issueID, remote.ExternalID)
				require.Equal(t, "open", remote.Status)
				restored, err := s.ReadCreated(t.Context(), remote)
				require.NoError(t, err)
				require.Equal(t, remote.ExternalID, restored.ExternalID)
				adopted, err := s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: issueID})
				require.NoError(t, err)
				require.Equal(t, remote.ExternalID, adopted.ExternalID)
				require.Equal(t, 1, creates)
			})
		}
	}
}
func TestPublishLinearOneSendAndIdentityFences(t *testing.T) {
	for _, scenario := range []string{"drop", "503", "false", "errors", "refused", "null_data", "rate_limited", "malformed", "redirect", "wrong_team", "wrong_project", "incomplete", "admission", "oversize", "no_open"} {
		t.Run(scenario, func(t *testing.T) {
			creates := 0
			cfg := testConfig()
			cfg.ProjectID = projectID
			wire := func() map[string]any {
				i := wireIssue()
				i["project"] = map[string]any{"id": projectID}
				switch scenario {
				case "wrong_team":
					i["team"] = map[string]any{"id": workspaceID}
				case "wrong_project":
					i["project"] = nil
				case "incomplete":
					delete(i, "updatedAt")
				}
				return i
			}
			c := mockClient(t, publishLinearTransport(t, func(map[string]any) (*http.Response, error) {
				creates++
				switch scenario {
				case "drop":
					return nil, errors.New("response lost")
				case "503":
					return response(503, `{}`), nil
				case "malformed":
					return response(200, `{"data":`), nil
				case "errors":
					return response(200, `{"errors":[{"message":"secret failure"}]}`), nil
				case "refused":
					return response(400, `{"errors":[{"message":"secret failure"}]}`), nil
				case "null_data":
					return response(400, `{"data":null,"errors":[{"message":"secret failure"}]}`), nil
				case "rate_limited":
					return response(400, `{"errors":[{"extensions":{"code":"RATELIMITED"}}]}`), nil
				case "redirect":
					res := response(307, `{}`)
					res.Header.Set("Location", "https://untrusted.example")
					return res, nil
				}
				return dataResponse(map[string]any{"issueCreate": map[string]any{"success": scenario != "false", "issue": wire()}}), nil
			}, wire, scenario == "no_open"))
			s := openPublishLinear(t, c, cfg)
			issue := db.Issue{Title: "Native", Status: "open"}
			if scenario == "oversize" {
				issue.Body = strings.Repeat("x", (1<<20)+1)
			}
			remote, err := s.Create(t.Context(), issue, func(context.Context) error {
				if scenario == "admission" {
					return errors.New("denied")
				}
				return nil
			})
			if scenario == "oversize" || scenario == "no_open" {
				want := issuesync.PublicationContentInvalid
				if scenario == "no_open" {
					want = issuesync.PublicationOpenTargetRequired
				}
				require.Equal(t, issuesync.NewPublicationValidationError(want), err)
				return
			}
			require.Error(t, err)
			_, definitive := errors.AsType[*issuesync.DefinitiveCreateError](err)
			require.Equal(t, scenario == "refused", definitive, "only a proven rejection may allow another create")
			if scenario == "errors" || scenario == "refused" {
				require.NotContains(t, err.Error(), "secret")
			}
			if scenario == "admission" {
				require.Zero(t, creates)
			} else {
				require.Equal(t, 1, creates)
			}
			if scenario == "incomplete" {
				require.Equal(t, "issue:"+issueID, remote.ExternalID)
			}
			if scenario == "wrong_team" || scenario == "wrong_project" {
				require.Empty(t, remote.ExternalID)
				read, readErr := s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: issueID})
				require.Error(t, readErr)
				require.Empty(t, read.ExternalID)
			}
		})
	}
}

func TestPublishLinearSourceTimestampUsesImportPrecision(t *testing.T) {
	cfg := testConfig()
	wire := wireIssue()
	wire["updatedAt"] = "2026-10-01T09:00:00.123456Z"
	c := mockClient(t, publishLinearTransport(t, func(map[string]any) (*http.Response, error) {
		return dataResponse(map[string]any{"issueCreate": map[string]any{"success": true, "issue": wire}}), nil
	}, func() map[string]any { return wire }))
	s := openPublishLinear(t, c, cfg)
	remote, err := s.Create(t.Context(), db.Issue{Title: "Native", Status: "open"}, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.NotNil(t, remote.SourceUpdatedAt)
	require.Equal(t, time.Date(2026, 10, 1, 9, 0, 0, 123000000, time.UTC), *remote.SourceUpdatedAt)
}
