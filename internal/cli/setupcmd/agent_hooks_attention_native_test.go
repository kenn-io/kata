package setupcmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestE2E_NativeAttentionExplicitIdentity(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "native lifecycle work")
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Setenv("KATA_REF", "unrelated")
	t.Setenv("KATA_SESSION_ID", "example-launch")
	invoke := func(mode, session string) {
		t.Helper()
		clitest.ResetFlags(t)
		out, stderr, err := executeAttentionAtDaemon(t, env, unreadableHookInput{}, "agent-hook", "attention-native", "pi", mode, "--session", session, "--host-pid", strconv.Itoa(os.Getpid()), "--ref", ref, "--workspace", dir, "--source", "kata-agent-hook-"+mode)
		require.NoError(t, err)
		require.Empty(t, out)
		require.Empty(t, stderr)
	}
	invoke("start", "old-session")
	got, _ := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
	// Same-launch duplicate must preserve an explicit handoff.
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, "stuck")
	invoke("start", "old-session")
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "stuck", got)
	// Native replacement establishes a new owner; detached old end is fenced.
	invoke("start", "new-session")
	invoke("end", "old-session")
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
	invoke("end", "new-session")
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "needs-human", got)
	// Resuming a native ID in a new launch establishes the next baseline.
	t.Setenv("KATA_SESSION_ID", "next-launch")
	invoke("start", "new-session")
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
}

func TestNativeAttentionInvalidPayloadIsSilent(t *testing.T) {
	t.Setenv("KATA_REF", "")
	for _, payload := range []string{"", `{`, `[]`, `{"session_id":3}`, `{"session_id":"one","sessionId":"two"}`} {
		out, stderr, err := clitest.ExecuteAgentHook(t, strings.NewReader(payload), "agent-hook", "attention-native", "claude", "start")
		require.NoError(t, err)
		require.Empty(t, out)
		require.Empty(t, stderr)
	}
}

func TestNativeAttentionReportsTransientDaemonLookupFailure(t *testing.T) {
	clitest.ResetFlags(t)
	var issueLookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			require.Equal(t, http.MethodPost, r.Method)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"project": map[string]any{"id": 42, "name": "example-project"},
			}))
		case "/api/v1/projects/42/issues/abc4":
			require.Equal(t, http.MethodGet, r.Method)
			issueLookups.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	workspace := t.TempDir()
	stderr, err := executeNativeAttentionForTest(t, server.URL,
		"agent-hook", "attention-native", "pi", "start", "--session", "retry-session",
		"--host-pid", strconv.Itoa(os.Getpid()), "--ref", "abc4", "--workspace", workspace)
	require.EqualValuesf(t, 1, issueLookups.Load(), "stderr=%q err=%v", stderr, err)
	require.ErrorContains(t, err, "native attention start: issue lookup unavailable")
	require.Contains(t, stderr, "native attention start: issue lookup unavailable")
}

func TestNativeAttentionReportsTransientMetadataWriteFailure(t *testing.T) {
	for _, mode := range []string{"start", "end"} {
		t.Run(mode, func(t *testing.T) {
			clitest.ResetFlags(t)
			const session = "retry-session"
			hostPID := os.Getpid()
			generation, err := nativeAttentionLaunchGeneration(hostPID)
			require.NoError(t, err)
			sum := sha256.Sum256([]byte("pi\x00" + generation + "\x00" + session))
			owner := hex.EncodeToString(sum[:])
			var metadataWrites atomic.Int32
			storedOwner := "prior-owner"
			if mode == "end" {
				storedOwner = owner
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					require.Equal(t, http.MethodPost, r.Method)
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"project": map[string]any{"id": 42, "name": "example-project"},
					}))
				case "/api/v1/projects/42/issues/abc4":
					require.Equal(t, http.MethodGet, r.Method)
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"issue": map[string]any{
						"short_id": "abc4", "status": "open", "revision": int64(17),
						"metadata": map[string]string{cli.AttentionKey: attnValueOK, attentionSessionKey: storedOwner},
					}}))
				case "/api/v1/projects/42/issues/abc4/metadata":
					require.Equal(t, http.MethodPost, r.Method)
					metadataWrites.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)

			workspace := t.TempDir()
			stderr, err := executeNativeAttentionForTest(t, server.URL,
				"agent-hook", "attention-native", "pi", mode, "--session", session,
				"--host-pid", strconv.Itoa(hostPID), "--ref", "abc4", "--workspace", workspace)
			require.EqualValuesf(t, 1, metadataWrites.Load(), "stderr=%q err=%v", stderr, err)
			want := "native attention " + mode + ": metadata update failed"
			require.ErrorContains(t, err, want)
			require.Contains(t, stderr, want)
		})
	}
}

func executeNativeAttentionForTest(t *testing.T, baseURL string, args ...string) (string, error) {
	return executeNativeAttentionPayloadForTest(t, baseURL, "", args...)
}

func executeNativeAttentionPayloadForTest(t *testing.T, baseURL, payload string, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cli.Flags.Project = "example-project"
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), baseURL))
	var output bytes.Buffer
	cmd.SetIn(strings.NewReader(payload))
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err != nil {
		cli.EmitRootError(&output, cmd, args, err, cli.RunEEntered)
	}
	return output.String(), err
}

func TestNativeAttentionLaunchGeneration(t *testing.T) {
	t.Setenv("KATA_SESSION_ID", "")
	first, err := nativeAttentionLaunchGeneration(os.Getpid())
	require.NoError(t, err)
	require.NotEmpty(t, first)
	second, err := nativeAttentionLaunchGeneration(os.Getpid())
	require.NoError(t, err)
	require.Equal(t, first, second)
	_, err = nativeAttentionLaunchGeneration(-1)
	require.Error(t, err)
}

func TestNativeAttentionPayload(t *testing.T) {
	cwd := nativeAttentionTestWorkspace(t, "cwd")
	root := nativeAttentionTestWorkspace(t, "root")
	for _, tc := range []struct {
		payload               map[string]any
		wantID, wantWorkspace string
	}{
		{map[string]any{"session_id": "native-one", "cwd": cwd}, "native-one", cwd},
		{map[string]any{"sessionId": "copilot-one", "cwd": cwd}, "copilot-one", cwd},
		{map[string]any{"conversation_id": "cursor-one", "workspace_roots": []string{root}}, "cursor-one", root},
		{map[string]any{"session_id": "same-workspace", "cwd": cwd, "workspace_roots": []string{cwd}}, "same-workspace", cwd},
	} {
		id, dir, err := readNativeAttentionPayload(strings.NewReader(nativeAttentionTestPayload(t, tc.payload)))
		require.NoError(t, err)
		require.Equal(t, tc.wantID, id)
		require.Equal(t, tc.wantWorkspace, dir)
	}
}

func nativeAttentionTestWorkspace(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

func nativeAttentionTestPayload(t *testing.T, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return string(raw)
}

func TestNativeAttentionRejectsAmbiguousWorkspaceIdentity(t *testing.T) {
	one := nativeAttentionTestWorkspace(t, "one")
	two := nativeAttentionTestWorkspace(t, "two")
	for name, payload := range map[string]map[string]any{
		"multiple workspace roots":        {"session_id": "one", "hook_event_name": "SessionStart", "workspace_roots": []string{one, two}},
		"multiple workspace paths":        {"session_id": "one", "hook_event_name": "SessionStart", "workspacePaths": []string{one, two}},
		"conflicting workspace selectors": {"session_id": "one", "hook_event_name": "SessionStart", "cwd": one, "workspace_roots": []string{two}},
		"malformed workspace roots":       {"session_id": "one", "hook_event_name": "SessionStart", "workspace_roots": "not-an-array"},
		"empty workspace root":            {"session_id": "one", "hook_event_name": "SessionStart", "workspace_roots": []string{}},
		"invalid cwd type":                {"session_id": "one", "hook_event_name": "SessionStart", "cwd": 3},
		"empty cwd":                       {"session_id": "one", "hook_event_name": "SessionStart", "cwd": ""},
		"relative workspace":              {"session_id": "one", "hook_event_name": "SessionStart", "cwd": filepath.Join("workspace", "one")},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := readNativeAttentionPayloadFor("pi", "start", strings.NewReader(nativeAttentionTestPayload(t, payload)))
			require.Error(t, err)
		})
	}
}

func TestNativeAttentionAmbiguousWorkspaceStopsBeforeDaemonLookup(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_REF", "abc4")
	t.Setenv("KATA_SESSION_ID", "test-launch")
	one := nativeAttentionTestWorkspace(t, "one")
	two := nativeAttentionTestWorkspace(t, "two")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	stderr, err := executeNativeAttentionPayloadForTest(t, server.URL,
		nativeAttentionTestPayload(t, map[string]any{"session_id": "native-session", "hook_event_name": "SessionStart", "workspace_roots": []string{one, two}}),
		"agent-hook", "attention-native", "pi", "start")
	require.NoError(t, err)
	require.Empty(t, stderr)
	require.Zero(t, requests.Load(), "ambiguous native workspace must fail closed before daemon lookup")
}

func TestNativeAttentionEndConflictRechecksSessionOwner(t *testing.T) {
	d := &fakeAttnDaemon{lookupSequence: []attnLookup{
		{kind: lookupOpen, attention: "ok", session: "old-owner", revision: 3},
		{kind: lookupOpen, attention: "ok", session: "new-owner", revision: 4},
	}, conditionalResults: []attnWriteResult{attnWriteConflict}}
	require.NoError(t, attnEndSession(d, "abc4", "old-owner"))
	require.Len(t, d.conditionalWrites, 1)
	require.Equal(t, map[string]any{attentionSessionKey: "ended:old-owner", cli.AttentionKey: "needs-human", cli.AttentionMsgKey: "session ended without hand-off"}, d.conditionalWrites[0].patch)
}

func TestNativeAttentionSessionHelpersReportTransientFailures(t *testing.T) {
	for _, mode := range []string{"start", "end"} {
		for _, failure := range []string{"lookup", "write", "conflicts"} {
			t.Run(mode+"/"+failure, func(t *testing.T) {
				owner := "previous-owner"
				if mode == "end" {
					owner = "current-owner"
				}
				open := attnLookup{kind: lookupOpen, attention: attnValueOK, session: owner, revision: 13}
				d := &fakeAttnDaemon{lookups: map[string]attnLookup{"abc4": open}}
				want := "native attention " + mode + ": "
				switch failure {
				case "lookup":
					d.lookupSequence = []attnLookup{{kind: lookupTransient}}
					want += "issue lookup unavailable"
				case "write":
					d.conditionalResults = []attnWriteResult{attnWriteFailed}
					want += "metadata update failed"
				case "conflicts":
					d.lookupSequence = make([]attnLookup, attnWriteAttempts)
					d.conditionalResults = make([]attnWriteResult, attnWriteAttempts)
					for i := range d.lookupSequence {
						d.lookupSequence[i] = open
						d.conditionalResults[i] = attnWriteConflict
					}
					want += "metadata changed repeatedly"
				}

				var err error
				if mode == "start" {
					err = attnStartSession(d, "abc4", "current-owner")
				} else {
					err = attnEndSession(d, "abc4", owner)
				}
				require.ErrorContains(t, err, want)
			})
		}
	}
}

func TestNativeAttentionSessionHelpersKeepNonActionableCasesSilent(t *testing.T) {
	missing := &fakeAttnDaemon{lookups: map[string]attnLookup{"abc4": {kind: lookupGone}}}
	require.NoError(t, attnStartSession(missing, "abc4", "current-owner"))
	require.NoError(t, attnEndSession(missing, "abc4", "current-owner"))
	stale := &fakeAttnDaemon{lookups: map[string]attnLookup{"abc4": {
		kind: lookupOpen, attention: attnValueOK, session: "new-owner", revision: 14,
	}}}
	require.NoError(t, attnEndSession(stale, "abc4", "old-owner"))
	require.Empty(t, stale.conditionalWrites)
}

func TestNativeAttentionExplicitHostResumeWithoutLauncherOverride(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "resumed native work")
	t.Setenv("KATA_SESSION_ID", "")
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	invoke := func(mode string, host int) {
		t.Helper()
		clitest.ResetFlags(t)
		_, _, err := executeAttentionAtDaemon(t, env, unreadableHookInput{}, "agent-hook", "attention-native", "pi", mode, "--session", "resumed-id", "--host-pid", strconv.Itoa(host), "--ref", ref, "--workspace", dir)
		require.NoError(t, err)
	}
	invoke("start", os.Getpid())
	invoke("end", os.Getpid())
	got, _ := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "needs-human", got)
	// Use the still-live parent as a distinct launch identity; creation time is
	// resolved from the actual OS, with no optional launcher token.
	invoke("start", os.Getppid())
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
	// A detached end from the previous host cannot end the resumed host.
	invoke("end", os.Getpid())
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
}

func TestE2E_NativeAttentionRejectsWrongEventAndSubagent(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "parent session work")
	t.Setenv("KATA_SESSION_ID", "event-launch")
	t.Setenv("KATA_REF", ref)
	clitest.ResetFlags(t)
	_, _, err := executeAttentionAtDaemon(t, env, unreadableHookInput{}, "agent-hook", "attention-native", "grok", "start", "--session", "parent-session", "--host-pid", strconv.Itoa(os.Getpid()), "--ref", ref, "--workspace", dir)
	require.NoError(t, err)
	for _, payload := range []string{
		`{"sessionId":"parent-session","hookEventName":"Stop"}`,
		`{"sessionId":"parent-session","hookEventName":"SessionStart"}`,
		`{"sessionId":"parent-session","hookEventName":"SessionEnd","subagentType":"explorer"}`,
		`{"sessionId":"parent-session"}`,
	} {
		clitest.ResetFlags(t)
		_, _, err = executeAttentionAtDaemon(t, env, strings.NewReader(payload), "agent-hook", "attention-native", "grok", "end", "--workspace", dir)
		require.NoError(t, err)
		got, _ := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
		require.Equal(t, "ok", got, payload)
	}
	clitest.ResetFlags(t)
	_, _, err = executeAttentionAtDaemon(t, env, strings.NewReader(`{"sessionId":"parent-session","hookEventName":"SessionEnd"}`), "agent-hook", "attention-native", "grok", "end", "--workspace", dir)
	require.NoError(t, err)
	got, _ := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "needs-human", got)
}

func TestNativeAttentionLifecyclePayload(t *testing.T) {
	cursorWorkspace := nativeAttentionTestWorkspace(t, "cursor")
	copilotWorkspace := nativeAttentionTestWorkspace(t, "copilot")
	antigravityWorkspace := nativeAttentionTestWorkspace(t, "antigravity")
	unsupportedStopReasonWorkspace := nativeAttentionTestWorkspace(t, "unsupported-stop-reason")
	for _, tc := range []struct {
		name, target, mode, raw string
		valid                   bool
	}{
		{"hermes start reset", "hermes", "start", `{"session_id":"one","hook_event_name":"on_session_reset"}`, true},
		{"hermes end finalize", "hermes", "end", `{"session_id":"one","hook_event_name":"on_session_finalize"}`, true},
		{"hermes rejects nonterminal event", "hermes", "end", `{"session_id":"one","hook_event_name":"on_session_end"}`, false},
		{"cursor start", "cursor", "start", nativeAttentionTestPayload(t, map[string]any{"conversation_id": "one", "hook_event_name": "sessionStart", "workspace_roots": []string{cursorWorkspace}}), true},
		{"copilot start", "copilot", "start", nativeAttentionTestPayload(t, map[string]any{"sessionId": "one", "source": "resume", "cwd": copilotWorkspace}), true},
		{"copilot end", "copilot", "end", nativeAttentionTestPayload(t, map[string]any{"sessionId": "one", "reason": "user_exit", "cwd": copilotWorkspace}), true},
		{"copilot rejects unsupported stop reason", "copilot", "end", nativeAttentionTestPayload(t, map[string]any{"sessionId": "one", "stopReason": "end_turn", "cwd": unsupportedStopReasonWorkspace}), false},
		{"antigravity start with hookEventName", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "one", "hookEventName": "SessionStart", "workspacePaths": []string{antigravityWorkspace}, "cwd": antigravityWorkspace}), true},
		{"antigravity start without hookEventName", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "one", "workspacePaths": []string{antigravityWorkspace}}), true},
		{"antigravity rejects PreInvocation", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "one", "workspacePaths": []string{antigravityWorkspace}, "invocationNum": 0}), false},
		{"antigravity rejects Stop", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "one", "hookEventName": "Stop", "workspacePaths": []string{antigravityWorkspace}}), false},
		{"antigravity rejects parentConversationId", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "child", "parentConversationId": "parent", "hookEventName": "SessionStart", "workspacePaths": []string{antigravityWorkspace}}), false},
		{"antigravity rejects mismatched rootConversationId", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "child", "rootConversationId": "root", "hookEventName": "SessionStart", "workspacePaths": []string{antigravityWorkspace}}), false},
		{"antigravity allows matching rootConversationId", "antigravity", "start", nativeAttentionTestPayload(t, map[string]any{"conversationId": "root", "rootConversationId": "root", "hookEventName": "SessionStart", "workspacePaths": []string{antigravityWorkspace}}), true},
		{"claude rejects unsupported SessionEnd", "claude", "start", `{"session_id":"one","hook_event_name":"SessionEnd"}`, false},
		{"grok rejects conflicting lifecycle fields", "grok", "end", `{"sessionId":"one","hookEventName":"SessionEnd","hook_event_name":"Stop"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := readNativeAttentionPayloadFor(tc.target, tc.mode, strings.NewReader(tc.raw))
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestE2E_NativeAttentionAntigravitySubagentPreservesHandoff(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "antigravity session work")
	t.Setenv("KATA_REF", ref)
	t.Setenv("KATA_SESSION_ID", "antigravity-launch-1")

	invoke := func(conversationID string) {
		t.Helper()
		clitest.ResetFlags(t)
		payload := nativeAttentionTestPayload(t, map[string]any{
			"hookEventName":  "SessionStart",
			"conversationId": conversationID,
			"workspacePaths": []string{dir},
			"cwd":            dir,
		})
		out, stderr, err := executeAttentionAtDaemon(t, env, strings.NewReader(payload), "agent-hook", "attention-native", "antigravity", "start")
		require.NoError(t, err)
		require.Empty(t, out)
		require.Empty(t, stderr)
	}

	invoke("root-conversation")
	got, _ := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)

	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, "stuck")
	beforeChild := attentionSnapshot(t, env, pid, ref)

	// Subagents fire SessionStart with a new conversationId and no parent id
	// inside the same host launch. They must not clobber an explicit handoff.
	invoke("child-subagent-conversation")
	afterChild := attentionSnapshot(t, env, pid, ref)
	require.Equal(t, `"stuck"`, string(afterChild.Issue.Metadata[cli.AttentionKey]))
	require.Equal(t, beforeChild.Issue.Revision, afterChild.Issue.Revision)

	// A new launch establishes a fresh baseline.
	t.Setenv("KATA_SESSION_ID", "antigravity-launch-2")
	invoke("next-launch-conversation")
	got, _ = attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.Equal(t, "ok", got)
}
