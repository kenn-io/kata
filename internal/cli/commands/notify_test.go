package commands

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func notificationMetadata(t *testing.T, raw jsontext.Value) map[string]string {
	t.Helper()
	var metadata map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &metadata))
	values := make(map[string]string, len(metadata))
	for key, value := range metadata {
		values[key] = string(value)
	}
	return values
}

func TestNotifyAgentOutputUsesCommandHeader(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "agent output")
	out := clitest.RunCLIAs(t, env, dir, "agent-a", "--agent", "notify", ref,
		"--to", "reviewer", "--message", "review it")
	assert.Contains(t, out, "OK notify "+ref+" to=reviewer changed=true")
}

func TestNotifyUsesAuthenticatedActor(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspaceOptions(t,
		testenv.WithAuthToken("bootstrap-token"),
		testenv.WithRequireTokenIdentity(),
	)
	const operatorToken = "operator-bearer"
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{ //nolint:gosec // test-only bearer credential
		PlaintextToken: operatorToken,
		Actor:          "operator",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "attributed request", Author: "operator",
	})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", operatorToken)

	out := clitest.RunCLIAs(t, env, dir, "agent-a", "--json", "notify", issue.ShortID,
		"--to", "reviewer", "--message", "review it")
	var response struct {
		Event db.Event `json:"event"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	assert.Equal(t, "operator", response.Event.Actor)

	var inbox inboxOutput
	require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, dir, "--json", "inbox", "--for", "reviewer")), &inbox))
	require.Len(t, inbox.Requests, 1)
	assert.Equal(t, "operator", inbox.Requests[0].From)
}

func TestNotifyRealDaemonInterleavedIssueChanges(t *testing.T) {
	for _, kind := range []string{"close", "other recipient"} {
		t.Run(kind, func(t *testing.T) {
			env, dir, pid := clitest.SetupCLIWorkspaceOptions(t, testenv.WithAuthToken("notify-proxy-owner-test-token"))
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "concurrent recipients", Author: "tester"})
			require.NoError(t, err)
			ref := issue.ShortID
			target, err := url.Parse(env.URL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			var interleave sync.Once
			proxy.ModifyResponse = func(response *http.Response) error {
				if response.Request.Method != http.MethodGet ||
					response.Request.URL.Path != "/api/v1/projects/"+clitest.Itoa(pid)+"/issues/"+ref {
					return nil
				}
				var interleaveErr error
				interleave.Do(func() {
					switch kind {
					case "close":
						closeURL := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/close", env.URL, pid, ref)
						request, requestErr := http.NewRequestWithContext(t.Context(), http.MethodPost,
							closeURL, strings.NewReader(`{"actor":"agent-b","source":"tui"}`))
						if requestErr != nil {
							interleaveErr = requestErr
							return
						}
						request.Header.Set("Content-Type", "application/json")
						request.Header.Set("Authorization", "Bearer notify-proxy-owner-test-token")
						closeResponse, requestErr := env.HTTP.Do(request)
						if requestErr != nil {
							interleaveErr = requestErr
							return
						}
						defer func() { _ = closeResponse.Body.Close() }()
						responseBody, readErr := io.ReadAll(closeResponse.Body)
						if readErr != nil {
							interleaveErr = readErr
							return
						}
						if closeResponse.StatusCode != http.StatusOK {
							interleaveErr = fmt.Errorf("close returned %d: %s", closeResponse.StatusCode, responseBody)
						}
					case "other recipient":
						_, interleaveErr = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
							IssueID: issue.ID,
							Actor:   "agent-b",
							Patch: map[string]jsontext.Value{
								"notify.b3Bz": jsontext.Value(`{"from":"agent-b","message":"check rollout"}`),
							},
						})
					}
				})
				return interleaveErr
			}
			var patchRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/metadata") {
					patchRequests.Add(1)
				}
				proxy.ServeHTTP(w, request)
			}))
			t.Cleanup(server.Close)

			clitest.ResetFlags(t)
			cmd := clitest.NewRootCmd()
			cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), server.URL))
			cmd.SetOut(io.Discard)
			cmd.SetArgs([]string{"--workspace", dir, "--as", "agent-a",
				"notify", ref, "--to", "reviewer", "--message", "review it"})
			notifyResult := cmd.Execute()
			stored, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			metadata := notificationMetadata(t, jsontext.Value(stored.Metadata))
			if kind == "close" {
				require.NoError(t, notifyResult)
				assert.Equal(t, int32(1), patchRequests.Load())
				assert.Equal(t, "closed", stored.Status)
				assert.JSONEq(t, `{"from":"agent-a","message":"review it"}`, metadata["notify.cmV2aWV3ZXI"])
				assert.Empty(t, clitest.RunCLI(t, env, dir, "inbox", "--for", "reviewer", "--context"))
				_, notifyErr := clitest.RunCLICapture(t, env, dir, "notify", ref,
					"--to", "reviewer", "--message", "closed update")
				_ = clitest.RequireCLIError(t, notifyErr, cli.ExitValidation)
				clitest.RunCLI(t, env, dir, "reopen", ref)
				assert.Contains(t, clitest.RunCLI(t, env, dir, "inbox", "--for", "reviewer"), "review it")
				return
			}

			require.NoError(t, notifyResult)
			assert.Equal(t, int32(1), patchRequests.Load())
			assert.JSONEq(t, `{"from":"agent-b","message":"check rollout"}`, metadata["notify.b3Bz"])
			assert.JSONEq(t, `{"from":"agent-a","message":"review it"}`, metadata["notify.cmV2aWV3ZXI"])
		})
	}
}

func issueMetadataJSON(t *testing.T, out string) jsontext.Value {
	t.Helper()
	var response struct {
		Issue struct {
			Metadata jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	return response.Issue.Metadata
}

func TestNotifyStoresReplacesAndClearsOneRecipient(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "review the callback")

	clitest.RunCLIAs(t, env, dir, "agent-a", "notify", ref,
		"--to", " reviewer ", "--message", "first pass")
	clitest.RunCLIAs(t, env, dir, "agent-b", "notify", ref,
		"--to", "ops", "--message", "check rollout")
	clitest.RunCLIAs(t, env, dir, "agent-c", "notify", ref,
		"--to", "reviewer", "--message", "second pass")

	metadata := notificationMetadata(t, issueMetadataJSON(t, clitest.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.JSONEq(t, `{"from":"agent-c","message":"second pass"}`, metadata["notify.cmV2aWV3ZXI"])
	assert.JSONEq(t, `{"from":"agent-b","message":"check rollout"}`, metadata["notify.b3Bz"])

	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "reviewer", "--clear")
	metadata = notificationMetadata(t, issueMetadataJSON(t, clitest.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.NotContains(t, metadata, "notify.cmV2aWV3ZXI")
	assert.Contains(t, metadata, "notify.b3Bz")
}

func TestNotifyRejectsClosedButClearIsAllowed(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "closed request")
	clitest.RunCLIAs(t, env, dir, "agent-a", "notify", ref,
		"--to", "reviewer", "--message", "look before close")
	clitest.RunCLIAs(t, env, dir, "agent-a", "notify", ref,
		"--to", "guarded", "--message", "look before close")
	clitest.RunCLIAs(t, env, dir, "agent-a", "close", ref, "--done", "--message",
		"completed the requested work and checked its focused behavior", "--commit", "deadbeef")

	_, err := clitest.RunCLICapture(t, env, dir, "notify", ref,
		"--to", "reviewer", "--message", "too late")
	cli := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, cli.Message, "closed")

	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "reviewer", "--clear")
	metadata := notificationMetadata(t, issueMetadataJSON(t, clitest.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.NotContains(t, metadata, "notify.cmV2aWV3ZXI")
	clitest.RunCLI(t, env, dir, "notify", ref, "--to", "guarded", "--clear", "--if-from", "agent-a")
	metadata = notificationMetadata(t, issueMetadataJSON(t, clitest.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.NotContains(t, metadata, notificationMetadataKey("guarded"))
}

func TestNotifyValidatesRecipientAndMessage(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "validation")
	for _, args := range [][]string{
		{"notify", ref, "--to", " ", "--message", "hello"},
		{"notify", ref, "--to", "review\ner", "--message", "hello"},
		{"notify", ref, "--to", strings.Repeat("r", 129), "--message", "hello"},
		{"notify", ref, "--to", "reviewer", "--message", ""},
		{"notify", ref, "--to", "reviewer", "--message", "hello", "--clear"},
	} {
		_, err := clitest.RunCLICapture(t, env, dir, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

func TestNotifyMessageLimit(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "message limit")
	message := strings.Repeat("é", 512)
	clitest.RunCLIAs(t, env, dir, "sender", "notify", ref,
		"--to", "reviewer", "--message", message)
	for _, oversized := range []string{strings.Repeat("x", 1025), message + "é"} {
		_, err := clitest.RunCLICapture(t, env, dir, "notify", ref,
			"--to", "reviewer", "--message", oversized)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
	var inbox inboxOutput
	require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, dir, "inbox", "--for", "reviewer", "--json")), &inbox))
	require.Len(t, inbox.Requests, 1)
	assert.Equal(t, message, inbox.Requests[0].Message)
}
