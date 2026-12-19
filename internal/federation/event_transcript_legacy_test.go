package federation_test

import (
	"context"
	"debug/buildinfo"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/transcript"
)

// Build from commit 04d299d195921db8197680b56a34dc8bc6421eaa with VCS stamping enabled,
// then set KATA_TEST_PRE_EVENT_TRANSCRIPT_BINARY to the resulting executable.
// This optional gate must be provisioned to exercise the actual old peer.
func TestEventTranscriptOldPeerRoundTrip(t *testing.T) {
	binary := os.Getenv("KATA_TEST_PRE_EVENT_TRANSCRIPT_BINARY")
	if binary == "" {
		t.Skip("set KATA_TEST_PRE_EVENT_TRANSCRIPT_BINARY to the pinned pre-feature executable")
	}
	info, err := buildinfo.ReadFile(binary)
	require.NoError(t, err)
	var revision string
	var modified string
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			revision = setting.Value
		}
		if setting.Key == "vcs.modified" {
			modified = setting.Value
		}
	}
	require.Equal(t, "04d299d195921db8197680b56a34dc8bc6421eaa", revision)
	require.Equal(t, "false", modified)
	home := t.TempDir()
	workspace := t.TempDir()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	oldURL := "http://" + address
	env := []string{}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	env = append(env, "KATA_HOME="+home, "KATA_DB="+filepath.Join(home, "kata.db"), "KATA_AUTHOR=worker", "KATA_FEDERATION_PULL_INTERVAL_MS=100")
	//nolint:gosec // Owned test daemon binary, arguments and temporary directory.
	log, err := os.Create(filepath.Join(home, "daemon.log"))
	require.NoError(t, err)
	// t.Cleanup owns this process; t.Context() would kill it before that runs.
	//nolint:gosec // Owned test daemon binary, arguments and temporary directory.
	process := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "daemon", "start", "--foreground", "--listen", address)
	process.Env = env
	process.Dir = workspace
	process.Stdout = log
	process.Stderr = log
	require.NoError(t, process.Start())
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	t.Cleanup(func() {
		_ = process.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = process.Process.Kill()
			<-done
		}
		_ = log.Close()
	})
	//nolint:kennlint // sleeptest: An external daemon process cannot participate in synctest; poll its bounded public readiness/progress signal.
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, oldURL+"/api/v1/ping", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == 200
	}, 15*time.Second, 25*time.Millisecond)

	// The pre-feature executable acts as the hub, accepting events from a current
	// writer and returning them to a current reader without changing payload bytes.
	resp, raw := nativeRequest(t, oldURL+"/api/v1/projects", "", "", http.MethodPost, []byte(`{"name":"legacy-hub-project","actor":"worker"}`))
	require.Less(t, resp.StatusCode, 300, string(raw))
	var init struct {
		Project api.ProjectOut `json:"project"`
	}
	require.NoError(t, json.Unmarshal(raw, &init))
	resp, raw = nativeRequest(t, fmt.Sprintf("%s/api/v1/projects/%d/federation/enable", oldURL, init.Project.ID), "", "", http.MethodPost, []byte(`{"actor":"worker"}`))
	require.Equal(t, 200, resp.StatusCode, string(raw))
	source := nativeStore(t, "sqlite")
	project, err := source.CreateProjectWithUID(t.Context(), init.Project.Name, init.Project.UID)
	require.NoError(t, err)
	session := &transcript.Transcript{Agent: "example", SessionID: "session-one"}
	issue, created, err := source.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Synthetic issue", Author: "worker", Transcript: session})
	require.NoError(t, err)
	_, commented, err := source.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Synthetic comment", Transcript: session})
	require.NoError(t, err)
	input, err := json.Marshal(map[string]any{"spoke_instance_uid": source.InstanceUID(), "project_id": init.Project.ID, "capabilities": "pull,push", "actor": "worker"})
	require.NoError(t, err)
	resp, raw = nativeRequest(t, oldURL+"/api/v1/federation/enrollments", "", "", http.MethodPost, input)
	require.Less(t, resp.StatusCode, 300, string(raw))
	var enrollment api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(raw, &enrollment))
	client, err := federation.NewClient(t.Context(), oldURL, enrollment.Token, clientpkg.Opts{})
	require.NoError(t, err)
	var batch []api.FederationIngestEventEnvelope
	for _, event := range []db.Event{created, commented} {
		batch = append(batch, api.FederationIngestEventEnvelope{EventID: event.ID, EventUID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, ContentHash: event.ContentHash, Payload: jsontext.Value(event.Payload), CreatedAt: event.CreatedAt})
	}
	accepted, err := client.IngestProjectEvents(t.Context(), init.Project.ID, batch)
	require.NoError(t, err)
	require.Equal(t, 2, accepted.Accepted)
	page, err := client.PollProjectEvents(t.Context(), init.Project.ID, 0, 100)
	require.NoError(t, err)
	found := map[string]api.EventEnvelope{}
	for _, event := range page.Events {
		found[event.EventUID] = event
	}
	for _, event := range batch {
		got, ok := found[event.EventUID]
		require.True(t, ok, "missing %s", event.Type)
		require.Equal(t, event.Payload, got.Payload)
		require.Equal(t, event.ContentHash, got.ContentHash)
	}
}
