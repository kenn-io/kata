package daemon_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// An inbox addresses exactly one recipient and contains only valid requests.
func TestInboxHTTPExactRecipient(t *testing.T) {
	h, ts, _, id := bootstrapProjectWithIssue(t)
	_, err := h.DB().PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: id, Actor: "sender", Patch: map[string]jsontext.Value{
		notification.MetadataKey("coordinator/reviewer"): jsontext.Value(`{"from":"sender","message":"review"}`),
	}})
	require.NoError(t, err)
	for _, tc := range []struct {
		path          string
		status, count int
	}{
		{"/api/v1/inbox?for=coordinator/reviewer", 200, 1},
		{"/api/v1/inbox?for=coordinator", 200, 0},
		{"/api/v1/inbox?for=%20", 400, 0},
		{"/api/v1/inbox?for=coordinator&limit=101", 400, 0},
		{"/api/v1/inbox?for=coordinator&project_id=0", 400, 0},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+tc.path, nil)
		require.NoError(t, err)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		var body struct {
			Requests []struct {
				Message string `json:"message"`
			} `json:"requests"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		require.NoError(t, resp.Body.Close())
		require.Equal(t, tc.status, resp.StatusCode)
		if tc.status == 200 {
			require.Len(t, body.Requests, tc.count)
		}
	}
}

// A filtered stream replays the recipient's notification and ignores others.
func TestInboxStreamReplay(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-stream")
	issue := mkIssue(t, env, pid, "Request")
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", pid, issue.ShortID)
	for _, recipient := range []string{"other", "reader"} {
		resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": recipient, "message": "look", "actor": "sender"}, nil)
		require.Equal(t, 200, resp.StatusCode, string(body))
	}
	resp := openSSE(t, env, fmt.Sprintf("after_id=%d&for=reader", cursor), nil)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, 200, resp.StatusCode)
	frame, ok := newSSEFramer(resp.Body).Next(t, 2*time.Second)
	require.True(t, ok)
	require.Contains(t, frame.data, notification.MetadataKey("reader"))
	require.NotContains(t, frame.data, notification.MetadataKey("other"))
}

func TestInboxScopedHiddenReference(t *testing.T) {
	env, _, issue, hidden, _ := scopedReplyFixture(t, true)
	raw, err := json.Marshal(map[string]string{"from": "sender", "message": "inspect", "re": hidden.UID})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): raw}})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := envDoRaw(t, env, http.MethodGet, "/api/v1/inbox?for=reader", nil, headers)
	require.Equal(t, 200, resp.StatusCode, string(body))
	require.NotContains(t, string(body), hidden.UID)
	require.Contains(t, string(body), `"requests":[]`)
}

type inboxReadyTransport struct {
	base  http.RoundTripper
	ready chan struct{}
}

func (tr inboxReadyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.base.RoundTrip(req)
	if err == nil && req.URL.Path == "/api/v1/events/stream" {
		close(tr.ready)
	}
	return resp, err
}

// Exercise a real Go client connection and an HTTP notification on fixture data.
func TestInboxGoClientLivePush(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-client")
	issue := mkIssue(t, env, pid, "Request")
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	ready := make(chan struct{})
	httpClient := &http.Client{Transport: inboxReadyTransport{base: http.DefaultTransport, ready: ready}}
	client, err := kataclient.NewWithHTTPClient(env.URL, httpClient)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	events := make(chan kataclient.Event, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event, err := range client.Events(ctx, kataclient.EventsOptions{For: "reader", LastEventID: cursor}) {
			if err == nil {
				events <- event
			}
			return
		}
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", pid, issue.ShortID)
	resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "message": "look", "actor": "sender"}, nil)
	require.Equal(t, 200, resp.StatusCode, string(body))
	select {
	case event := <-events:
		require.Equal(t, "issue.metadata_updated", event.Type)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result, err := client.ListInbox(ctx, &generated.ListInboxRequestOptions{Query: &generated.ListInboxQuery{For: "reader"}})
	require.NoError(t, err)
	require.Len(t, result.Requests, 1)
	require.Equal(t, "look", result.Requests[0].Message)
}

func TestInboxEmptyFilteredPageHasCursor(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-pages")
	first := mkIssue(t, env, pid, "Malformed")
	second := mkIssue(t, env, pid, "Valid")
	key := notification.MetadataKey("reader")
	for _, tc := range []struct {
		id  int64
		raw string
	}{{first.ID, `{"from":"sender"}`}, {second.ID, `{"from":"sender","message":"valid","teammate":"builder","kind":"reply","broadcast":true}`}} {
		_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: tc.id, Actor: "sender", Patch: map[string]jsontext.Value{key: jsontext.Value(tc.raw)}})
		require.NoError(t, err)
	}
	resp, body := envGetRaw(t, env, "/api/v1/inbox?for=reader&limit=1")
	require.Equal(t, 200, resp.StatusCode, string(body))
	var page struct {
		Requests   []json.RawMessage `json:"requests"`
		NextCursor string            `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(body, &page))
	require.Empty(t, page.Requests)
	require.NotEmpty(t, page.NextCursor)
	resp, body = envGetRaw(t, env, "/api/v1/inbox?for=reader&limit=1&cursor="+url.QueryEscape(page.NextCursor))
	require.Equal(t, 200, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &page))
	require.Len(t, page.Requests, 1)
	require.Contains(t, string(page.Requests[0]), `"from_address":"sender/builder"`)
	require.Contains(t, string(page.Requests[0]), `"broadcast":true`)
}

func TestInboxStreamRejectsBlankRecipient(t *testing.T) {
	env := testenv.New(t)
	resp := openSSE(t, env, "for=%20", nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestInboxStreamTitleReplay(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-title")
	selected := mkIssue(t, env, pid, "Selected")
	other := mkIssue(t, env, pid, "Other")
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: selected.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"sender","message":"look"}`)}})
	require.NoError(t, err)
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	for _, issue := range []db.Issue{other, selected} {
		_, _, _, err := env.DB.EditIssue(t.Context(), db.EditIssueParams{IssueID: issue.ID, Actor: "sender", Title: new("Renamed")})
		require.NoError(t, err)
	}
	resp := openSSE(t, env, fmt.Sprintf("after_id=%d&for=reader", cursor), nil)
	defer func() { _ = resp.Body.Close() }()
	frame, ok := newSSEFramer(resp.Body).Next(t, 2*time.Second)
	require.True(t, ok)
	require.Contains(t, frame.data, selected.UID)
	require.Contains(t, frame.data, "Renamed")
}

func TestInboxProjectAndLifecycle(t *testing.T) {
	env := testenv.New(t)
	firstProject := mkProject(t, env, "", "inbox-one")
	secondProject := mkProject(t, env, "", "inbox-two")
	first := mkIssue(t, env, firstProject, "First")
	second := mkIssue(t, env, secondProject, "Second")
	for _, issue := range []db.Issue{first, second} {
		_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"sender","message":"look"}`)}})
		require.NoError(t, err)
	}
	check := func(path string, present, absent string) {
		t.Helper()
		resp, body := envGetRaw(t, env, path)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.Contains(t, string(body), present)
		require.NotContains(t, string(body), absent)
	}
	check(fmt.Sprintf("/api/v1/inbox?for=reader&project_id=%d", firstProject), first.UID, second.UID)
	_, _, _, err := env.DB.CloseIssue(t.Context(), first.ID, "done", "sender", "Completed the requested work and verified the result.", nil)
	require.NoError(t, err)
	check("/api/v1/inbox?for=reader", second.UID, first.UID)
}

func TestInboxStreamRejectsRepeatedRecipient(t *testing.T) {
	env := testenv.New(t)
	resp := openSSE(t, env, "for=reader&for=other", nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
