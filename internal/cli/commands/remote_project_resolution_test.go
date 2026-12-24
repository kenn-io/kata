package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func missingWorkspaceError(path string) *cli.Error {
	return &cli.Error{
		Message: fmt.Sprintf("workspace path %q does not exist", path),
		Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
	}
}

func TestRemoteProjectResolutionWithoutBinding(t *testing.T) {
	for _, source := range []string{"environment", "active", "named"} {
		t.Run(source, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
			_, err := env.DB.CreateProject(t.Context(), "daemon-project")
			require.NoError(t, err)
			bound := t.TempDir()
			testfix.WriteKataToml(t, bound, "daemon-project")
			for _, daemonState := range []string{"missing", "bound"} {
				t.Run(daemonState, func(t *testing.T) {
					daemonPath := bound
					if daemonState == "missing" {
						daemonPath = filepath.Join(t.TempDir(), "missing-daemon-directory")
					}
					server, recorder := realdaemon.ProjectResolutionProxy(t, env, daemonPath)
					workspace := t.TempDir()
					t.Chdir(workspace)
					selection := realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, source)
					for _, missing := range []bool{false, true} {
						for _, command := range [][]string{{"list"}, {"search", "example"}, {"create", "Example task"}} {
							for _, mode := range []string{"--agent", "--json"} {
								t.Run(fmt.Sprintf("%s/%s/missing=%t", command[0], mode, missing), func(t *testing.T) {
									args := append(append([]string{}, command...), selection...)
									args = append(args, mode)
									if missing {
										args = append(args, "--workspace", filepath.Join(workspace, "missing-client-directory"))
									}
									_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
									requests := recorder.Take()
									assert.Empty(t, requests, "client paths must never reach the remote project API")
									want := clitest.UnboundRemoteProjectError()
									if missing {
										want = missingWorkspaceError(filepath.Join(workspace, "missing-client-directory"))
									}
									clitest.AssertCLIErrorMatches(t, err, want)
									if mode == "--json" {
										envelope := clitest.ParseErrorEnvelope(t, []byte(stderr))
										assert.Equal(t, want.Code, envelope.Error.Code)
										assert.Equal(t, want.ExitCode, envelope.Error.ExitCode)
										assert.Equal(t, want.Message, envelope.Error.Message)
										assert.Equal(t, want.Hint, envelope.Error.Hint)
									} else {
										assert.Contains(t, stderr, "ERR "+command[0]+" "+string(want.Kind)+": "+want.Message)
										if want.Hint != "" {
											assert.Contains(t, stderr, "Hint: "+want.Hint+"\n")
										}
									}
								})
							}
						}
					}
				})
			}
		})
	}
}

func TestRemoteProjectResolutionSelectorsStayPathFree(t *testing.T) {
	for _, source := range []string{"environment", "workspace", "active", "named"} {
		for _, selector := range []string{"explicit", "binding", "git"} {
			t.Run(source+"/"+selector, func(t *testing.T) {
				env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
				project, err := env.DB.CreateProject(t.Context(), "example-project")
				require.NoError(t, err)
				issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: project.ID, Author: "fixture-actor", Title: "Example task",
				})
				require.NoError(t, err)
				workspace := t.TempDir()
				t.Chdir(workspace)
				args := []string{"list", "--json"}
				switch selector {
				case "explicit":
					args = append(args, "--project", project.Name, "--workspace", filepath.Join(workspace, "missing"))
					// Anchor a workspace URL while proving --project bypasses
					// both the missing path and an unrelated local binding.
					if source == "workspace" {
						testfix.WriteKataToml(t, workspace, "other-project")
					}
				case "binding":
					testfix.WriteKataToml(t, workspace, project.Name)
				case "git":
					clitest.RunGit(t, workspace, "init", "--quiet")
					clitest.RunGit(t, workspace, "remote", "add", "origin", "https://github.com/example-org/example-project.git")
					_, err = env.DB.AttachAlias(t.Context(), project.ID, "github.com/example-org/example-project", "git")
					require.NoError(t, err)
				}
				server, recorder := realdaemon.ProjectResolutionProxy(t, env, "")
				args = append(args, realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, source)...)
				stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
				require.NoError(t, err, stderr)
				var response struct {
					Issues []db.Issue `json:"issues"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &response))
				require.Len(t, response.Issues, 1)
				assert.Equal(t, issue.UID, response.Issues[0].UID)
				requests := recorder.Take()
				require.Len(t, requests, 2)
				assert.Equal(t, "/api/v1/projects/resolve", requests[0].Path)
				assert.NotContains(t, requests[0].Body, "start_path")
				assert.Equal(t, fmt.Sprintf("/api/v1/projects/%d/issues", project.ID), requests[1].Path)
				for _, request := range requests {
					assert.Equal(t, "Bearer fixture-token", request.Authorization)
				}
				if selector == "explicit" {
					assert.Equal(t, map[string]any{"name": project.Name}, requests[0].Body)
				}
			})
		}
	}
}

func TestRemoteProjectResolutionWorkspaceURLMissingPath(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
	workspace := t.TempDir()
	testfix.WriteKataToml(t, workspace, "example-project")
	t.Chdir(workspace)
	server, recorder := realdaemon.ProjectResolutionProxy(t, env, "")
	realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, "workspace")
	for _, command := range [][]string{{"list"}, {"search", "example"}, {"create", "Example task"}} {
		missing := filepath.Join(workspace, "missing")
		args := append(append([]string{}, command...), "--json", "--workspace", missing)
		_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		clitest.AssertCLIErrorMatches(t, err, missingWorkspaceError(missing))
		assert.Empty(t, recorder.Take())
	}
}

func TestRemoteProjectResolutionMalformedBinding(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = ["), 0o600))
	t.Chdir(workspace)
	server, recorder := realdaemon.ProjectResolutionProxy(t, env, "")
	realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, "environment")
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "list", "--json")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, ce.Message, "read .kata.toml:")
	assert.Empty(t, recorder.Take())
}

func TestRemoteMCPProjectResolutionWithoutBinding(t *testing.T) {
	for _, source := range []string{"environment", "workspace", "active", "named"} {
		t.Run(source, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
			workspace := t.TempDir()
			if source == "workspace" {
				testfix.WriteKataToml(t, workspace, "example-project")
			}
			t.Chdir(workspace)
			server, recorder := realdaemon.ProjectResolutionProxy(t, env, filepath.Join(t.TempDir(), "missing"))
			selection := realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, source)
			for _, missing := range []bool{false, true} {
				if source == "workspace" && !missing {
					// Workspace URLs require an ancestor binding; only the
					// missing descendant exercises its path fallback.
					continue
				}
				args := append([]string{"mcp", "serve", "--json"}, selection...)
				want := clitest.UnboundRemoteProjectError()
				if missing {
					path := filepath.Join(workspace, "missing")
					args = append(args, "--workspace", path)
					want = missingWorkspaceError(path)
				}
				_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
				assert.Empty(t, recorder.Take(), "MCP scope resolution must not send client paths")
				clitest.AssertCLIErrorMatches(t, err, want)
			}
		})
	}
}

func TestRemoteFederationProjectResolutionWithoutBinding(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
	workspace := t.TempDir()
	t.Chdir(workspace)
	t.Setenv("EXAMPLE_HUB_TOKEN", "fixture-token")
	server, recorder := realdaemon.ProjectResolutionProxy(t, env, filepath.Join(t.TempDir(), "missing"))
	for _, missing := range []bool{false, true} {
		args := []string{"federation", "enroll", "--json", "--hub-url", server.URL,
			"--spoke-instance", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "--capabilities", "pull",
			"--hub-token-env", "EXAMPLE_HUB_TOKEN"}
		want := clitest.UnboundRemoteProjectError()
		if missing {
			path := filepath.Join(workspace, "missing")
			args = append(args, "--workspace", path)
			want = missingWorkspaceError(path)
		}
		_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		assert.Empty(t, recorder.Take(), "hub scope resolution must not send client paths")
		clitest.AssertCLIErrorMatches(t, err, want)
	}
}

func TestLocalProjectResolutionKeepsPathFallback(t *testing.T) {
	env := testenv.New(t)
	clitest.ResetFlags(t)
	for _, tc := range []struct {
		name     string
		resolved client.ResolvedDaemon
	}{
		{"injected", client.ResolvedDaemon{Source: client.DaemonSourceInjected}},
		{"local runtime", client.ResolvedDaemon{Source: client.DaemonSourceLocalRuntime}},
		{"local catalog", client.ResolvedDaemon{Source: client.DaemonSourceNamedCatalog}},
		{"local profile", client.ResolvedDaemon{Source: client.DaemonSourceLocalConfig, LocalProfile: &client.LocalProfileIdentity{Home: env.Home}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), cli.ResolvedDaemonContextKey{}, tc.resolved)
			a := cli.DaemonAPI{Ctx: ctx, BaseURL: env.URL, Client: env.HTTP, Resolved: tc.resolved}
			for _, missing := range []bool{false, true} {
				path := t.TempDir()
				if missing {
					path = filepath.Join(path, "missing")
				}
				body, repair, err := cli.BuildResolveRequest(ctx, path)
				require.NoError(t, err)
				assert.Nil(t, repair)
				assert.Equal(t, map[string]any{"start_path": path}, body)
				_, _, err = cli.ResolveProjectIDAndNameWithClient(a, path)
				if missing {
					ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
					assert.Equal(t, "validation", ce.Code)
					assert.Contains(t, ce.Message, path)
				} else {
					ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
					assert.Equal(t, "project_not_initialized", ce.Code)
					assert.Equal(t, "no .kata.toml ancestor and no git ancestor", ce.Message)
				}
			}
		})
	}
}
