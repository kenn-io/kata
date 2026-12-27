package notionsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func openPublishNotion(t *testing.T, c *Client) issuesync.PublishSession {
	t.Helper()
	cfg, err := ResolveConfig(groupSchema(), Selectors{}, "")
	require.NoError(t, err)
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	session, err := NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "notion", SourceKey: "notion:" + sourceID, RemoteID: sourceID, Config: raw})
	require.NoError(t, err)
	return session
}
func TestPublishNotionTitleMarkdownAndRecovery(t *testing.T) {
	for _, body := range []string{"", "# Title\n\n世界 **body**"} {
		t.Run(body, func(t *testing.T) {
			creates, admissions := 0, 0
			c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "api.notion.com", r.URL.Host)
				require.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
				switch r.URL.Path {
				case "/v1/data_sources/" + sourceID:
					return jsonResponse(t, statusSchemaWire()), nil
				case "/v1/databases/" + databaseID:
					return jsonResponse(t, databaseWire()), nil
				case "/v1/pages":
					require.Equal(t, http.MethodPost, r.Method)
					creates++
					require.Equal(t, 1, admissions)
					var payload map[string]any
					require.NoError(t, json.UnmarshalRead(r.Body, &payload))
					require.Equal(t, map[string]any{"parent": map[string]any{"data_source_id": sourceID}, "properties": map[string]any{"title": map[string]any{"title": []any{map[string]any{"type": "text", "text": map[string]any{"content": "Native 🐟"}}}}, "s%3A1": map[string]any{"status": map[string]any{"id": "ready"}}}, "markdown": body}, payload)
					return jsonResponse(t, statusPageWire(new("ready"))), nil
				case "/v1/pages/" + testPageID:
					return jsonResponse(t, statusPageWire(new("ready"))), nil
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					return response(404, `{}`), nil
				}
			})
			s := openPublishNotion(t, c)
			remote, err := s.Create(t.Context(), db.Issue{Title: "Native 🐟", Body: body, Status: "open"}, func(context.Context) error { admissions++; return nil })
			require.NoError(t, err)
			require.Equal(t, "page:"+testPageID, remote.ExternalID)
			require.Equal(t, "open", remote.Status)
			adopted, err := s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: testPageID})
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, adopted.ExternalID)
			restored, err := s.ReadCreated(t.Context(), remote)
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, restored.ExternalID)
			require.Equal(t, 1, creates)
		})
	}
}

func TestPublishNotionExplicitTodoGroupCreatesOpen(t *testing.T) {
	ds := groupSchema()
	ds.Properties[1].Groups[2].Name = "Waiting"
	next, err := ResolveConfig(ds, Selectors{StatusSync: "one-way", TodoGroup: "g-todo"}, "")
	require.NoError(t, err)
	raw, err := EncodeConfig(next)
	require.NoError(t, err)

	creates := 0
	c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/data_sources/" + sourceID:
			return jsonResponse(t, statusSchemaWire()), nil
		case "/v1/databases/" + databaseID:
			return jsonResponse(t, databaseWire()), nil
		case "/v1/pages":
			creates++
			var payload map[string]any
			require.NoError(t, json.UnmarshalRead(r.Body, &payload))
			properties := payload["properties"].(map[string]any)
			require.Equal(t, map[string]any{"status": map[string]any{"id": "ready"}}, properties["s%3A1"])
			return jsonResponse(t, statusPageWire(new("ready"))), nil
		default:
			t.Fatalf("unexpected provider endpoint %s", r.URL.Path)
			return nil, nil
		}
	})
	s, err := NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "notion", SourceKey: "notion:" + sourceID, RemoteID: sourceID, Config: raw})
	require.NoError(t, err)
	_, err = s.Create(t.Context(), db.Issue{Title: "Native", Status: "open"}, func(context.Context) error { return nil })
	require.NoError(t, err)
	require.Equal(t, 1, creates)
}

func TestPublishNotionOneSendAndSourceFences(t *testing.T) {
	c, _ := testClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid binding reached provider")
		return nil, nil
	})
	_, err := NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "notion", Config: []byte(`{}`)})
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid), err)
	for _, scenario := range []string{"drop", "400", "409", "503", "malformed", "async", "redirect", "wrong_parent", "incomplete", "title_removed", "admission", "oversize", "no_open"} {
		t.Run(scenario, func(t *testing.T) {
			creates, admissions := 0, 0
			c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1/data_sources/" + sourceID:
					wire := statusSchemaWire()
					if scenario == "title_removed" {
						delete(wire["properties"].(map[string]any), "Task description")
					}
					return jsonResponse(t, wire), nil
				case "/v1/databases/" + databaseID:
					return jsonResponse(t, databaseWire()), nil
				case "/v1/pages":
					creates++
					require.Equal(t, 1, admissions)
					switch scenario {
					case "drop":
						return nil, errors.New("connection lost")
					case "400", "409", "503":
						status, err := strconv.Atoi(scenario)
						require.NoError(t, err)
						return response(status, `{"message":"secret"}`), nil
					case "malformed":
						return response(200, `{"id":`), nil
					case "async":
						return jsonResponse(t, map[string]any{"object": "async_task", "id": "task"}), nil
					case "redirect":
						res := response(307, `{}`)
						res.Header.Set("Location", "https://untrusted.example")
						return res, nil
					}
					wire := statusPageWire(new("ready"))
					if scenario == "wrong_parent" {
						wire["parent"].(map[string]any)["data_source_id"] = "99999999-9999-4999-8999-999999999999"
					}
					if scenario == "incomplete" {
						delete(wire, "last_edited_time")
					}
					return jsonResponse(t, wire), nil
				default:
					t.Errorf("unexpected path %s", r.URL.String())
					return response(404, `{}`), nil
				}
			})
			s := openPublishNotion(t, c)
			if scenario == "no_open" {
				cfg, err := ResolveConfig(groupSchema(), Selectors{}, "")
				require.NoError(t, err)
				cfg.TodoGroupID, cfg.OpenStatusID = "", ""
				raw, err := EncodeConfig(cfg)
				require.NoError(t, err)
				s, err = NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "notion", SourceKey: "notion:" + sourceID, RemoteID: sourceID, Config: raw})
				require.NoError(t, err)
			}
			body := "Body"
			if scenario == "oversize" {
				body = strings.Repeat("界", 200000)
			}
			remote, err := s.Create(t.Context(), db.Issue{Title: "Native", Body: body, Status: "open"}, func(context.Context) error {
				if scenario == "admission" {
					return errors.New("denied")
				}
				admissions++
				return nil
			})
			if scenario == "title_removed" || scenario == "oversize" || scenario == "no_open" {
				want := issuesync.PublicationSchemaInvalid
				switch scenario {
				case "oversize":
					want = issuesync.PublicationContentInvalid
				case "no_open":
					want = issuesync.PublicationOpenTargetRequired
				}
				require.Equal(t, issuesync.NewPublicationValidationError(want), err)
				return
			}
			require.Error(t, err)
			_, definitive := errors.AsType[*issuesync.DefinitiveCreateError](err)
			require.Equal(t, scenario == "400", definitive, "only a proven rejection may allow another create")
			if scenario == "400" || scenario == "503" {
				require.NotContains(t, err.Error(), "secret")
			}
			if scenario == "admission" {
				require.Zero(t, creates)
			} else {
				require.Equal(t, 1, creates)
			}
			if scenario == "wrong_parent" {
				require.Empty(t, remote.ExternalID)
			}
			if scenario == "incomplete" {
				require.Equal(t, "page:"+testPageID, remote.ExternalID)
			}
		})
	}
}

func TestPublishNotionLongTitlePreservesText(t *testing.T) {
	title := strings.Repeat("界", 2001)
	var sent struct {
		Properties map[string]struct {
			Title []struct {
				Text struct {
					Content string `json:"content"`
				} `json:"text"`
			} `json:"title"`
		} `json:"properties"`
	}
	c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost:
			require.NoError(t, json.UnmarshalRead(r.Body, &sent))
			return jsonResponse(t, statusPageWire(new("ready"))), nil
		case strings.HasPrefix(r.URL.Path, "/v1/data_sources/"):
			return jsonResponse(t, statusSchemaWire()), nil
		default:
			return jsonResponse(t, databaseWire()), nil
		}
	})
	_, err := openPublishNotion(t, c).Create(t.Context(), db.Issue{Title: title, Status: "open"}, func(context.Context) error { return nil })
	require.NoError(t, err)
	var joined string
	for _, part := range sent.Properties["title"].Title {
		joined += part.Text.Content
	}
	require.Equal(t, title, joined)
	require.Len(t, sent.Properties["title"].Title, 2, "Notion limits each title part to 2000 characters")
}
