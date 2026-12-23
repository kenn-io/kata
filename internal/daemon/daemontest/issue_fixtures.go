package daemontest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// ScopedAgentReporter records telemetry event names in Events.
type ScopedAgentReporter struct{ Events []string }

// Enabled reports that telemetry is on.
func (*ScopedAgentReporter) Enabled() bool { return true }

// EventAllowed allows every event.
func (*ScopedAgentReporter) EventAllowed(string) bool { return true }

// SanitizeProperties drops every property.
func (*ScopedAgentReporter) SanitizeProperties(string, map[string]any) (map[string]any, error) {
	return nil, nil
}

// Capture records event.
func (r *ScopedAgentReporter) Capture(event string, _ map[string]any) error {
	r.Events = append(r.Events, event)
	return nil
}

// CloseEvidenceHostAccess is a host that refuses one project.
type CloseEvidenceHostAccess struct {
	DeniedProjectID int64
}

// Authorize refuses requests that touch the denied project.
func (a CloseEvidenceHostAccess) Authorize(_ context.Context, request httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if a.DeniedProjectID != 0 && (request.Operation.AllProjects || slices.Contains(request.Operation.ProjectIDs, a.DeniedProjectID)) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

// DaemonSettingsFixture is a settings service that counts saves.
type DaemonSettingsFixture struct {
	Saves   int
	SaveErr error
}

// Status returns fixed settings.
func (f *DaemonSettingsFixture) Status(context.Context) (api.DaemonSettings, error) {
	return api.DaemonSettings{Timezone: "UTC"}, nil
}

// Save counts the save and fails with SaveErr when it is set.
func (f *DaemonSettingsFixture) Save(_ context.Context, in api.DaemonSettingsInput) (api.DaemonSettings, error) {
	f.Saves++
	if f.SaveErr != nil {
		return api.DaemonSettings{}, f.SaveErr
	}
	return api.DaemonSettings{Timezone: *in.Timezone}, nil
}

// MakeProject creates a project and makes IssuePath resolve issues in env.
func MakeProject(t *testing.T, env *testenv.Env, _ string, name string) int64 {
	t.Helper()
	p, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	// Register env for IssuePath's int64→short_id resolution.
	currentEnvForIssuePath = env
	t.Cleanup(func() {
		if currentEnvForIssuePath == env {
			currentEnvForIssuePath = nil
		}
	})
	return p.ID
}

// MakeIssue creates an issue.
func MakeIssue(t *testing.T, env *testenv.Env, projectID int64, title string) db.Issue {
	t.Helper()
	is, _ := MakeIssueWithEvent(t, env, projectID, title)
	return is
}

// MakeIssueWithEvent creates an issue and returns its creation event.
func MakeIssueWithEvent(t *testing.T, env *testenv.Env, projectID int64, title string) (db.Issue, db.Event) {
	t.Helper()
	is, evt, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: title, Author: "tester",
	})
	require.NoError(t, err)
	return is, evt
}

// OpenStream opens the event stream at path and returns the response while it
// is still open.
func OpenStream(t *testing.T, env *testenv.Env, path string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		env.URL+path, nil)
	require.NoError(t, err)
	maps.Copy(req.Header, header)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	return resp
}

// RecordingSink captures every Enqueue for assertion. Lives only in tests;
// production paths use the real *hooks.Dispatcher.
type RecordingSink struct {
	mu     sync.Mutex
	events []db.Event
}

// Enqueue records evt.
func (r *RecordingSink) Enqueue(evt db.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, evt)
}

// Snapshot returns a copy of the recorded events.
func (r *RecordingSink) Snapshot() []db.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]db.Event, len(r.events))
	copy(out, r.events)
	return out
}

// ContextHTTPClient adapts an http.Client to the generated API client.
type ContextHTTPClient struct {
	Client *http.Client
}

// Do sends req with ctx.
func (c ContextHTTPClient) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return c.Client.Do(req.WithContext(ctx)) //nolint:gosec // test client targets the local daemon
}

// LocalEmbeddingsFixture is a local embeddings service that counts its calls.
type LocalEmbeddingsFixture struct {
	Calls       int
	Restarts    int
	Busy        bool
	Configured  bool
	Restartable atomic.Bool
	RestartErr  error
}

// Status describes the state that the fixture's fields set.
func (f *LocalEmbeddingsFixture) Status(context.Context) (api.LocalEmbeddingsStatus, error) {
	if f.Restartable.Load() {
		return api.LocalEmbeddingsStatus{Provider: "built_in", Endpoint: "http://127.0.0.1:1234/v1", Model: "nomic-embed-text", Dimensions: 768, CanRestart: true, Job: &api.LocalEmbeddingsJob{State: "restart"}}, nil
	}
	if f.Configured {
		return api.LocalEmbeddingsStatus{Provider: "other", Endpoint: "https://embeddings.example/v1", Model: "example-model", Dimensions: 768, CanTurnOff: true}, nil
	}
	return api.LocalEmbeddingsStatus{Provider: "none", CanChange: !f.Busy, DownloadBytes: 290_000_000, Job: &api.LocalEmbeddingsJob{State: "failed", Error: "setup provider detail"}}, nil
}

// TurnOn counts the call, or fails when Busy is set.
func (f *LocalEmbeddingsFixture) TurnOn(context.Context) error {
	if f.Busy {
		return httpd.ErrLocalEmbeddingsBusy
	}
	f.Calls++
	return nil
}

// TurnOff counts the call, or fails when the fixture is busy or not
// configured.
func (f *LocalEmbeddingsFixture) TurnOff(context.Context) error {
	if f.Busy {
		return httpd.ErrLocalEmbeddingsBusy
	}
	if !f.Configured {
		return httpd.ErrLocalEmbeddingsOff
	}
	f.Calls++
	return nil
}

// Restart counts the call and returns RestartErr.
func (f *LocalEmbeddingsFixture) Restart(context.Context) error { f.Restarts++; return f.RestartErr }

// SeedMovePair sets up two projects (src, tgt) and one issue in src.
func SeedMovePair(t *testing.T, env *testenv.Env) (db.Project, db.Project, db.Issue) {
	t.Helper()
	src, err := env.DB.CreateProject(t.Context(), "src")
	require.NoError(t, err)
	tgt, err := env.DB.CreateProject(t.Context(), "tgt")
	require.NoError(t, err)
	iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: src.ID, Title: "Move me", Author: "tester",
	})
	require.NoError(t, err)
	return src, tgt, iss
}

// DrainBroadcastIDs collects the event ids of every event frame already queued
// on ch, stopping when the channel goes quiet for idle. Reset frames are
// recorded as 0 so a stray reset is visible in the comparison.
func DrainBroadcastIDs(t *testing.T, ch <-chan httpd.StreamMsg, idle time.Duration) []int64 {
	t.Helper()
	var ids []int64
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return ids
			}
			if msg.Kind == httpd.StreamKindEvent {
				require.NotNil(t, msg.Event, "event frame must carry an event")
				ids = append(ids, msg.Event.ID)
				continue
			}
			ids = append(ids, 0)
		case <-time.After(idle):
			return ids
		}
	}
}

// NewScopedTokens creates worker-token, limited to root's subtree, and
// coordinator-token, which has no limit.
func NewScopedTokens(t *testing.T, env *testenv.Env, project db.Project, root db.Issue) {
	t.Helper()
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		}, ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "coordinator-token", Actor: "coordinator", AdminActor: db.BootstrapActor,
	})
	require.NoError(t, err)
}

// MapKeys returns the keys of values in no order.
func MapKeys(values map[string]jsontext.Value) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

// InsertRemoteIssueHistoryEvent stores an event that another instance recorded
// for issue.
func InsertRemoteIssueHistoryEvent(
	t *testing.T,
	env *testenv.Env,
	project db.Project,
	issue db.Issue,
	eventUID, originUID, eventType string,
	hlcPhysicalMS, hlcCounter int64,
	payload string,
	createdAt time.Time,
) {
	t.Helper()
	issueUID := issue.UID
	event := db.RemoteEvent{
		EventUID: eventUID, OriginInstanceUID: originUID,
		ProjectUID: project.UID, ProjectName: project.Name, IssueUID: &issueUID,
		Type: eventType, Actor: "tester", HLCPhysicalMS: hlcPhysicalMS, HLCCounter: hlcCounter,
		Payload: jsontext.Value(payload), CreatedAt: createdAt,
	}
	hash, err := db.RemoteEventContentHash(event)
	require.NoError(t, err)
	event.ContentHash = hash
	inserted, err := env.DB.InsertRemoteEvent(t.Context(), project.ID, event)
	require.NoError(t, err)
	require.True(t, inserted)
}

// PurgeProjectPath returns the route that purges a project.
func PurgeProjectPath(projectID int64) string {
	return fmt.Sprintf("/api/v1/projects/%d/actions/purge", projectID)
}

// ScopedEnvelope is the wire shape of one event envelope shared by poll
// responses and SSE frames.
type ScopedEnvelope struct {
	EventID           int64          `json:"event_id"`
	OriginInstanceUID string         `json:"origin_instance_uid"`
	Type              string         `json:"type"`
	IssueUID          *string        `json:"issue_uid"`
	ContentHash       string         `json:"content_hash"`
	Payload           jsontext.Value `json:"payload"`
}

// AssertMinimalScopedProject asserts that a project response has only the
// fields an issue-scoped caller may see.
func AssertMinimalScopedProject(t *testing.T, raw map[string]any, project db.Project) {
	t.Helper()
	require.EqualValues(t, project.ID, raw["id"])
	require.Equal(t, project.UID, raw["uid"])
	require.Equal(t, project.Name, raw["name"])
	require.EqualValues(t, project.Revision, raw["revision"])
	require.Equal(t, true, raw["active"])
	require.Equal(t, map[string]any{}, raw["metadata"])
	require.Equal(t, "0001-01-01T00:00:00Z", raw["created_at"])
	for _, forbidden := range []string{"deleted_at", "stats"} {
		require.NotContains(t, raw, forbidden)
	}
}

// AssertScopedCommentEventReplyRedacted asserts that a scoped caller sees the
// reply's event without its target, in a poll and in a snapshot.
func AssertScopedCommentEventReplyRedacted(
	t *testing.T,
	env *testenv.Env,
	source db.Issue,
	reply db.Comment,
	targetUID string,
	afterID int64,
) {
	t.Helper()
	paths := []struct {
		name    string
		path    string
		history bool
	}{
		{name: "poll", path: "/api/v1/events?after_id=" + strconv.FormatInt(afterID, 10)},
		{
			name:    "snapshot history",
			path:    "/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + source.UID + "&include_history=true",
			history: true,
		},
	}
	for _, test := range paths {
		t.Run(test.name, func(t *testing.T) {
			resp, body := EnvDoRaw(t, env, http.MethodGet, test.path, nil,
				map[string]string{"Authorization": "Bearer worker-token"})
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
			require.NotContains(t, string(body), targetUID,
				"the reply target UID must not reach a scoped caller")
			var payload jsontext.Value
			if test.history {
				var snapshot struct {
					Selected struct {
						History []db.Event `json:"history"`
					} `json:"selected"`
				}
				require.NoError(t, json.Unmarshal(body, &snapshot))
				for _, event := range snapshot.Selected.History {
					if event.Type == "issue.commented" && strings.Contains(event.Payload, reply.UID) {
						payload = jsontext.Value(event.Payload)
						break
					}
				}
			} else {
				var polled struct {
					Events []ScopedEnvelope `json:"events"`
				}
				require.NoError(t, json.Unmarshal(body, &polled))
				for _, event := range polled.Events {
					if event.Type == "issue.commented" && strings.Contains(string(event.Payload), reply.UID) {
						payload = event.Payload
						break
					}
				}
			}
			require.NotEmpty(t, payload, "scoped event projection should retain the source comment")
			require.Contains(t, string(payload), reply.UID)
			require.NotContains(t, string(payload), `"reply_to_uid"`)
			require.NotContains(t, string(payload), `"reply_kind"`)
		})
	}
}

// ScopedReplyFixture starts a server with a scoped token and a comment reply.
// The reply's target is outside the token's subtree when targetOutsideSubtree
// is set.
func ScopedReplyFixture(t *testing.T, targetOutsideSubtree bool) (
	*testenv.Env, db.Project, db.Issue, db.Comment, db.Comment,
) {
	t.Helper()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Allowed root", nil)
	source := testfix.CreateIssue(t, env.DB, project.ID, "Reply source", &root)
	var target db.Issue
	if targetOutsideSubtree {
		target = testfix.CreateIssue(t, env.DB, project.ID, "Outside target", nil)
	} else {
		target = testfix.CreateIssue(t, env.DB, project.ID, "Inside target", &root)
	}
	targetComment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: target.ID, Author: "coordinator", Body: "Target comment",
	})
	require.NoError(t, err)
	replyComment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: source.ID, Author: "worker", Body: "Reply comment",
		ReplyToUID: targetComment.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
	})
	require.NoError(t, err)
	return env, project, source, targetComment, replyComment
}

// RequireScopedEnvelopeRedacted requires that an event omits what a scoped
// caller may not see.
func RequireScopedEnvelopeRedacted(t *testing.T, event ScopedEnvelope) {
	t.Helper()
	require.Empty(t, event.ContentHash, "scoped events must not carry content_hash")
	require.Empty(t, event.OriginInstanceUID,
		"scoped events must not carry origin_instance_uid (infrastructure identity)")
}
