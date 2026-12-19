package mcpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func TestEventTranscriptTools(t *testing.T) {
	t.Setenv("KATA_TRANSCRIPT_AGENT", "example")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "process-session")
	store, wrapped, disabled, source, target, _, issue := mcpFixedScopeFixture(t)
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: source.ID, UID: source.UID, Name: source.Name}, {ID: target.ID, UID: target.UID, Name: target.Name}})
	require.NoError(t, err)
	off := config.CloseTranscriptOff
	var stderr bytes.Buffer
	server, err := New(Options{Client: wrapped.client, Scope: scope, Actor: "worker", Version: "test",
		Stderr: &stderr,
		Transcript: config.CloseTranscriptConfig{Mode: config.CloseTranscriptAuto, AgentsViewURL: "https://viewer.example", Project: map[string]config.CloseTranscriptTarget{
			target.Name: {Mode: &off},
		}},
	})
	require.NoError(t, err)
	connect := func() *sdkmcp.ClientSession {
		client := connectServerSession(t, server, nil, nil)
		for _, name := range sectionLoaderNames {
			res, err := client.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: map[string]any{}})
			require.NoError(t, err)
			require.False(t, res.IsError)
		}
		return client
	}
	// Separate clients share the server but supply independent sessions.
	a, b := connect(), connect()
	call := func(client *sdkmcp.ClientSession, tool, key, project string, session map[string]string, wantError ...string) string {
		t.Helper()
		args := map[string]any{"idempotency_key": key}
		if tool == "kata_create" {
			args["title"], args["project"], args["force_new"] = key, project, true
		} else {
			args["body"], args["ref"] = key, source.Name+"#"+issue.ShortID
		}
		if session != nil {
			args["transcript"] = session
		}
		res, err := client.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
		if len(wantError) > 0 {
			var message string
			if err != nil {
				message = err.Error()
			} else {
				require.True(t, res.IsError)
				message = string(mustJSON(t, res.Content))
			}
			for _, part := range wantError {
				require.Contains(t, message, part)
			}
			return ""
		}
		require.NoError(t, err)
		require.False(t, res.IsError, string(mustJSON(t, res)))
		raw := mustJSON(t, res.StructuredContent)
		require.NotContains(t, string(raw), "transcript")
		var out struct{ Event EventSummary }
		require.NoError(t, json.Unmarshal(raw, &out))
		return out.Event.UID
	}
	one := map[string]string{"agent": "example", "session_id": "one"}
	two := map[string]string{"agent": "example", "session_id": "two"}
	for _, tool := range []string{"kata_create", "kata_comment"} {
		call(a, tool, "bad-"+tool, source.Name, map[string]string{"agent": "codex", "session_id": "invalid"}, "transcript session_id")
		call(a, tool, "url-"+tool, source.Name, map[string]string{"agent": "example", "session_id": "one", "url": "https://caller.example"}, "transcript", "additional properties", "url")
		call(disabled, tool, "disabled-"+tool, source.Name, one)
		uid := call(a, tool, "explicit-"+tool, source.Name, one)
		require.NotEmpty(t, uid)
		assert.Equal(t, uid, call(b, tool, "explicit-"+tool, source.Name, two), tool)
		call(b, tool, "second-"+tool, source.Name, two)
		call(a, tool, "missing-"+tool, source.Name, nil)
	}
	wrapped.requestsMu.Lock()
	wrapped.failHealth = true
	wrapped.requestsMu.Unlock()
	call(a, "kata_create", "health-create", source.Name, one)
	call(a, "kata_comment", "health-comment", source.Name, one)
	require.Equal(t, "mcp: transcript: daemon availability check failed; skipping attachment\n"+
		"mcp: transcript: daemon availability check failed; skipping attachment\n", stderr.String())
	stderr.Reset()
	wrapped.requestsMu.Lock()
	wrapped.failHealth = false
	wrapped.failIssueShow = true
	wrapped.requestsMu.Unlock()
	call(a, "kata_comment", "lookup", source.Name, one)
	wrapped.requestsMu.Lock()
	wrapped.failIssueShow = false
	wrapped.requestsMu.Unlock()
	assert.Equal(t, "mcp: transcript: project unavailable; skipping attachment\n", stderr.String())
	stderr.Reset()

	badURL := connectTestServerWithOptions(t, Options{Client: wrapped.client, Scope: scope, Actor: "worker", Version: "test",
		Stderr: &stderr, Transcript: config.CloseTranscriptConfig{Mode: config.CloseTranscriptAuto, AgentsViewURL: "https://viewer.example/?secret=value"},
	})
	call(badURL, "kata_create", "bad-url", source.Name, one)
	assert.Equal(t, "mcp: transcript: AgentsView URL invalid; attaching the session identifier only\n", stderr.String())
	stderr.Reset()

	wrapped.requestsMu.Lock()
	wrapped.healthAPIVersion = "0.134.0"
	wrapped.requestsMu.Unlock()
	call(a, "kata_comment", "old", source.Name, one)
	call(a, "kata_create", "old-create", source.Name, one)
	const warning = "mcp: transcript: requires daemon API 0.147.0 or newer; skipping attachment\n"
	require.Equal(t, warning+warning, stderr.String())
	stderr.Reset()
	// Keep the old daemon so checking its version before project consent
	// would produce a warning for the opt-out or the moved issue.
	wrapped.requestsMu.Lock()
	wrapped.requests = nil
	wrapped.strictOldComment = true
	wrapped.requestsMu.Unlock()
	call(a, "kata_create", "opt-out", target.Name, one)
	issue, err = store.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	mcpMoveOutside(t, store, source, target, issue)
	call(b, "kata_comment", "moved", source.Name, two)
	wrapped.requestsMu.Lock()
	requests := wrapped.requests
	wrapped.requestsMu.Unlock()
	require.Contains(t, requests, "GET /api/v1/health")
	require.Empty(t, stderr.String())
	wrapped.requestsMu.Lock()
	wrapped.failHealth = true
	wrapped.requestsMu.Unlock()
	call(b, "kata_comment", "moved-health-failure", source.Name, two)
	require.Contains(t, stderr.String(), "daemon availability check failed")

	recorded := map[string]string{}
	for _, p := range []db.Project{source, target} {
		events, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: p.ID, Limit: 100})
		require.NoError(t, err)
		for _, event := range events {
			if event.Type != "issue.created" && event.Type != "issue.commented" {
				continue
			}
			var payload struct {
				Key     string                 `json:"idempotency_key"`
				Session *transcript.Transcript `json:"transcript"`
			}
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			if payload.Key == "" {
				continue
			}
			require.NotContains(t, recorded, payload.Key)
			recorded[payload.Key] = ""
			if s := payload.Session; s != nil {
				if payload.Key == "bad-url" {
					require.Empty(t, s.URL)
				} else {
					require.Equal(t, "https://viewer.example/sessions/example/"+s.SessionID, s.URL)
				}
				recorded[payload.Key] = s.SessionID
			}
		}
	}
	require.Equal(t, map[string]string{
		"explicit-kata_create": "one", "explicit-kata_comment": "one",
		"second-kata_create": "two", "second-kata_comment": "two",
		"missing-kata_create": "", "missing-kata_comment": "", "disabled-kata_create": "", "disabled-kata_comment": "",
		"old": "", "old-create": "", "opt-out": "", "moved": "",
		"lookup": "", "bad-url": "one", "health-create": "", "health-comment": "", "moved-health-failure": "",
	}, recorded)
}

func TestEventTranscriptForcedLookupFailure(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "true")
	cfg, err := config.ReadCloseTranscriptConfig()
	require.NoError(t, err)
	_, wrapped, _, source, _, _, _ := mcpFixedScopeFixture(t)
	cfg.Project = map[string]config.CloseTranscriptTarget{source.Name: {AgentsViewURL: "https://viewer.example"}}
	var stderr bytes.Buffer
	h := toolHandlers{options: Options{Client: wrapped.client, Transcript: cfg, Stderr: &stderr}}
	input := &TranscriptInput{Agent: "example", SessionID: "one"}
	project := ProjectIdentity{ID: source.ID, Name: source.Name}
	session, guard, err := h.eventTranscript(t.Context(), input, project, "missing-ref")
	require.NoError(t, err)
	require.Nil(t, guard)
	require.NotNil(t, session)
	require.Equal(t, input.SessionID, session.SessionID)
	require.Nil(t, session.URL)
	assert.Equal(t, "mcp: transcript: project unavailable; omitting the AgentsView URL\n", stderr.String())
	stderr.Reset()
	wrapped.requestsMu.Lock()
	wrapped.healthAPIVersion = "0.134.0"
	wrapped.requestsMu.Unlock()
	session, guard, err = h.eventTranscript(t.Context(), input, project, "missing-ref")
	require.NoError(t, err)
	require.Nil(t, guard)
	require.Nil(t, session)
	require.Contains(t, stderr.String(), "0.147.0")
}

func TestEventTranscriptCommentMoveDuringWrite(t *testing.T) {
	for _, offSource := range []bool{true, false} {
		t.Run(fmt.Sprintf("source_off_%t", offSource), func(t *testing.T) {
			store, wrapped, _, source, target, _, issue := mcpFixedScopeFixture(t)
			off := config.CloseTranscriptOff
			offProject := target.Name
			if offSource {
				offProject = source.Name
			}
			scope, err := NewAllowlistScope([]ProjectIdentity{{ID: source.ID, UID: source.UID, Name: source.Name}, {ID: target.ID, UID: target.UID, Name: target.Name}})
			require.NoError(t, err)
			client := connectTestServerWithOptions(t, Options{Client: wrapped.client, Scope: scope, Actor: "worker", Version: "test", Transcript: config.CloseTranscriptConfig{Mode: config.CloseTranscriptAuto, Project: map[string]config.CloseTranscriptTarget{offProject: {Mode: &off}}}})
			wrapped.beforeComment = func() { mcpMoveOutside(t, store, source, target, issue) }
			res, err := client.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_comment", Arguments: map[string]any{
				"ref": source.Name + "#" + issue.ShortID, "body": "finding", "idempotency_key": "move-comment", "transcript": map[string]string{"agent": "example", "session_id": "one"},
			}})
			require.NoError(t, err)
			require.True(t, res.IsError, string(mustJSON(t, res)))
			require.Contains(t, string(mustJSON(t, res.Content)), "moved")
			comments, err := store.CommentsByIssue(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Empty(t, comments)
		})
	}
}
