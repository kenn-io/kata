package daemon_test

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestInboxFilteredStreamChange(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-stream")
	issue := mkIssue(t, env, pid, "Request")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	reader := bufio.NewReader(resp.Body)
	frame := func() string {
		t.Helper()
		var lines strings.Builder
		for {
			line, err := reader.ReadString('\n')
			require.NoError(t, err)
			if line == "\n" {
				return lines.String()
			}
			lines.WriteString(line)
		}
	}
	require.Contains(t, frame(), "connected")
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", pid, issue.ShortID)
	written, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "message": "look", "actor": "sender"}, nil)
	require.Equal(t, http.StatusOK, written.StatusCode, string(body))
	require.Equal(t, "event: inbox.changed\ndata: {}\n", frame())
}

func TestInboxFilteredStreamRejectsInvalidSelectors(t *testing.T) {
	env := testenv.New(t)
	for _, query := range []string{"?for=", "?for=reader&for=other", "?for=reader&after_id=0"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+"/api/v1/events/stream"+query, nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := env.HTTP.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, query)
		require.NoError(t, resp.Body.Close())
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", "0")
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
}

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
		{"/api/v1/inbox?for=coordinator&project_id=-1", 400, 0},
		{"/api/v1/inbox", 400, 0},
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

func TestInboxScopedHiddenOversizedReference(t *testing.T) {
	env, _, issue, hidden, visible := scopedReplyFixture(t, true)
	raw, err := json.Marshal(map[string]string{"from": "sender", "message": "inspect", "re": hidden.UID})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): raw}})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET title=? WHERE id=?`, strings.Repeat("x", 70<<10), issue.ID)
	require.NoError(t, err)
	resp, body := envDoRaw(t, env, http.MethodGet, "/api/v1/inbox?for=reader", nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, 200, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"requests":[]`)
	require.NotContains(t, string(body), issue.UID)
	require.NotContains(t, string(body), issue.ShortID)
	require.NotContains(t, string(body), `"oversized"`)
	raw, err = json.Marshal(map[string]string{"from": "sender", "message": "inspect", "re": visible.UID})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): raw}})
	require.NoError(t, err)
	resp, body = envDoRaw(t, env, http.MethodGet, "/api/v1/inbox?for=reader", nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, 200, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"oversized"`)
	require.Contains(t, string(body), issue.ShortID)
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

// The initial snapshot establishes readiness before a real HTTP notification.
func TestInboxGoClientLivePush(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-client")
	issue := mkIssue(t, env, pid, "Request")
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient)
	require.NoError(t, err)
	next := watchInboxSnapshots(t, client)
	require.Empty(t, next().Requests)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", pid, issue.ShortID)
	resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "message": "look", "actor": "sender"}, nil)
	require.Equal(t, 200, resp.StatusCode, string(body))
	inbox := next()
	require.Len(t, inbox.Requests, 1)
	require.Equal(t, "look", inbox.Requests[0].Message)
	resp, body = envDoRaw(t, env, http.MethodPatch, fmt.Sprintf("/api/v1/projects/%d/issues/%s", pid, issue.ShortID), map[string]any{"title": "Renamed", "actor": "sender"}, nil)
	require.Equal(t, 200, resp.StatusCode, string(body))
	renamed := next()
	require.Len(t, renamed.Requests, 1)
	require.Equal(t, "Renamed", renamed.Requests[0].Title)
}

func TestInboxWatchScopedReplacement(t *testing.T) {
	env, project, issue, hidden, visible := scopedReplyFixture(t, true)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "writer-token", Actor: "writer", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
	write := func(ref string) {
		t.Helper()
		resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "re": ref, "message": "look"}, map[string]string{"Authorization": "Bearer writer-token"})
		require.Equal(t, 200, resp.StatusCode, string(body))
	}
	write(visible.UID)
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient, kataclient.WithRequestEditor(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer worker-token")
		return nil
	}))
	require.NoError(t, err)
	next := watchInboxSnapshots(t, client)
	require.Len(t, next().Requests, 1)
	write(hidden.UID)
	require.Empty(t, next().Requests)
	write(visible.UID)
	require.Len(t, next().Requests, 1)
}

func watchInboxSnapshots(t *testing.T, client *kataclient.Client) func() *generated.ListInboxResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	wakes := make(chan struct{}, 1)
	ready := make(chan struct{})
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event, err := range client.EventsWithConnect(ctx, kataclient.EventsOptions{For: "reader"}, func() { close(ready) }) {
			if err != nil {
				errs <- err
				return
			}
			if event.Type == "inbox.changed" {
				select {
				case wakes <- struct{}{}:
				default:
				}
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first := true
	return func() *generated.ListInboxResponse {
		t.Helper()
		if !first {
			select {
			case <-wakes:
			case err := <-errs:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		first = false
		page, err := client.ListInbox(ctx, &generated.ListInboxRequestOptions{Query: &generated.ListInboxQuery{For: "reader"}})
		require.NoError(t, err)
		return page
	}
}

// Hidden-only activity and repeated unchanged resets cannot signal a reader.
func TestInboxStreamSilentForHiddenActivityAndRepeatedReset(t *testing.T) {
	env, project, issue, hidden, visible := scopedReplyFixture(t, true)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "writer-token", Actor: "writer", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Authorization", "Bearer worker-token")
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	frames := make(chan string, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reader := bufio.NewReader(response.Body)
		var frame strings.Builder
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			if line == "\n" {
				select {
				case frames <- frame.String():
				case <-ctx.Done():
					return
				}
				frame.Reset()
			} else {
				frame.WriteString(line)
			}
		}
	}()
	t.Cleanup(func() { cancel(); _ = response.Body.Close(); <-done })
	select {
	case ready := <-frames:
		require.Contains(t, ready, "connected")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
	write := func(ref string) {
		t.Helper()
		resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "re": ref, "message": "look"}, map[string]string{"Authorization": "Bearer writer-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	write(hidden.UID)
	env.Broadcaster.Broadcast(daemon.NewResetMsg(project.ID, 1))
	env.Broadcaster.Broadcast(daemon.NewResetMsg(project.ID, 1))
	select {
	case frame := <-frames:
		t.Fatalf("hidden activity or unchanged reset leaked a frame: %q", frame)
	case <-time.After(200 * time.Millisecond): //nolint:kennlint // deadlinetest: absence of a frame is the contract
	}
	write(visible.UID)
	select {
	case frame := <-frames:
		require.Equal(t, "event: inbox.changed\ndata: {}\n", frame)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestInboxStreamSameIDOversizedReplacement(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "oversized-stream")
	issue := mkIssue(t, env, pid, "Request")
	_, err := env.DB.ExecContext(t.Context(), `UPDATE issues SET title=? WHERE id=?`, strings.Repeat("x", 70<<10), issue.ID)
	require.NoError(t, err)
	patch := func(message string) db.PatchIssueMetadataOut {
		t.Helper()
		raw, marshalErr := json.Marshal(map[string]string{"from": "sender", "message": message})
		require.NoError(t, marshalErr)
		out, patchErr := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): raw}})
		require.NoError(t, patchErr)
		return out
	}
	patch("first")
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient)
	require.NoError(t, err)
	next := watchInboxSnapshots(t, client)
	initial := next()
	require.NotEmpty(t, initial.Oversized)
	changed := patch("replacement")
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, changed.Event))
	current := next()
	require.Equal(t, initial.Oversized, current.Oversized)
}

func TestInboxStreamNotificationLifecycle(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "inbox-lifecycle")
	issue := mkIssue(t, env, pid, "Request")
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient)
	require.NoError(t, err)
	next := watchInboxSnapshots(t, client)
	require.Empty(t, next().Requests)
	base := fmt.Sprintf("/api/v1/projects/%d/issues/%s", pid, issue.ShortID)
	write := func(message string) {
		t.Helper()
		resp, body := envDoRaw(t, env, http.MethodPost, base+"/notifications", map[string]any{"to": "reader", "actor": "sender", "message": message}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	write("first")
	first := next()
	require.Len(t, first.Requests, 1)
	require.Equal(t, "first", first.Requests[0].Message)
	write("replacement")
	replacement := next()
	require.Len(t, replacement.Requests, 1)
	require.Equal(t, "replacement", replacement.Requests[0].Message)
	resp, body := envDoRaw(t, env, http.MethodPost, base+"/actions/close", map[string]any{"actor": "sender", "reason": "done", "message": "Completed the requested work and checked the result.", "evidence": []map[string]string{{"type": "commit", "sha": "abc1234"}}}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Empty(t, next().Requests)
	resp, body = envDoRaw(t, env, http.MethodPost, base+"/actions/reopen", map[string]any{"actor": "sender"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Len(t, next().Requests, 1)
	cleared, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`null`)}})
	require.NoError(t, err)
	require.True(t, cleared.Changed)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, cleared.Event))
	require.Empty(t, next().Requests)
}

func TestInboxStreamStopsWhenAccessRevoked(t *testing.T) {
	env, _, _, _, _ := scopedReplyFixture(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Authorization", "Bearer worker-token")
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	reader := bufio.NewReader(response.Body)
	require.Contains(t, scanCostFrame(t, reader), "connected")
	tokens, err := env.DB.ListAPITokens(ctx)
	require.NoError(t, err)
	var workerID int64
	for _, token := range tokens {
		if token.Actor == "worker" {
			workerID = token.ID
		}
	}
	require.NotZero(t, workerID)
	_, _, err = env.DB.RevokeAPIToken(ctx, workerID, db.BootstrapActor)
	require.NoError(t, err)
	env.Broadcaster.InvalidateInbox()
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Empty(t, remaining, "revoked access must close without a change or reset frame")
}

func TestInboxStreamOversizedMarkerTransition(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "oversized-transition")
	issue := mkIssue(t, env, pid, "Request")
	_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"sender","message":"look"}`)}})
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient)
	require.NoError(t, err)
	next := watchInboxSnapshots(t, client)
	initial := next()
	require.Len(t, initial.Requests, 1)
	require.Empty(t, initial.Oversized)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET owner=? WHERE id=?`, strings.Repeat("x", 70<<10), issue.ID)
	require.NoError(t, err)
	resp, body := envGetRaw(t, env, "/api/v1/inbox?for=reader")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NotContains(t, string(body), `"oversized"`, "unrelated owner data must not change the inbox representation")
	metadata, err := json.Marshal(map[string]any{notification.MetadataKey("reader"): map[string]string{
		"from": "sender", "message": "look", "padding": strings.Repeat("x", 70<<10),
	}})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET metadata=? WHERE id=?`, string(metadata), issue.ID)
	require.NoError(t, err)
	resp, body = envGetRaw(t, env, "/api/v1/inbox?for=reader")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"oversized"`)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, db.Event{ProjectID: pid, Type: "issue.updated"}))
	current := next()
	require.Empty(t, current.Requests)
	require.NotEmpty(t, current.Oversized)
	metadata, err = json.Marshal(map[string]any{notification.MetadataKey("reader"): map[string]string{"from": "sender", "message": "look"}})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET metadata=? WHERE id=?`, string(metadata), issue.ID)
	require.NoError(t, err)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(pid, db.Event{ProjectID: pid, Type: "issue.updated"}))
	last := next()
	require.Len(t, last.Requests, 1)
	require.Empty(t, last.Oversized)
}
