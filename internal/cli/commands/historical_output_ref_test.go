package commands

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestHistoricalIssueOutputRefRoundTripsToMovedIssue(t *testing.T) {
	for _, mode := range []string{"human", "agent", "json"} {
		for _, operation := range []string{"show", "edit", "label add", "label rm", "restore", "assign", "unassign", "claim", "comment", "comment edit"} {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				if mode == "human" && strings.HasPrefix(operation, "comment") {
					t.Skip("human comment acknowledgements contain no issue reference")
				}
				env, dir, target, moved, oldRef := realdaemon.HistoricalOutputFixture(t)
				args := []string{"show", oldRef}
				switch operation {
				case "edit":
					args = []string{"edit", oldRef, "--title", "Continued work"}
				case "label add":
					args = []string{"label", "add", "source-project#" + oldRef, "example-label"}
				case "label rm":
					_, err := env.DB.AddLabel(t.Context(), moved.ID, "example-label", "worker")
					require.NoError(t, err)
					args = []string{"label", "rm", oldRef, "example-label"}
				case "assign":
					args = []string{"assign", oldRef, "worker"}
				case "unassign":
					realdaemon.RunCLI(t, env, dir, "assign", oldRef, "worker")
					args = []string{"unassign", oldRef}
				case "claim":
					args = []string{"claim", oldRef}
				case "comment":
					args = []string{"comment", oldRef, "--body", "Continued discussion"}
				case "comment edit":
					comment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: moved.ID, Body: "Earlier discussion", Author: "worker"})
					require.NoError(t, err)
					args = []string{"comment", "edit", oldRef, comment.UID, "--body", "Updated discussion"}
				case "restore":
					_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), moved.ID, "worker", "")
					require.NoError(t, err)
					args = []string{"restore", oldRef}
				}
				args = append(args, "--format", mode)
				output := realdaemon.RunCLI(t, env, dir, args...)
				qualified := target.Name + "#" + moved.ShortID
				if mode == "json" {
					var response struct {
						Issue struct {
							ProjectID int64  `json:"project_id"`
							UID       string `json:"uid"`
							ShortID   string `json:"short_id"`
						} `json:"issue"`
					}
					require.NoError(t, json.Unmarshal([]byte(output), &response))
					require.Equal(t, moved.UID, response.Issue.UID)
					require.Equal(t, moved.ShortID, response.Issue.ShortID)
					require.Equal(t, target.ID, response.Issue.ProjectID)
					return
				}
				first := strings.Fields(strings.SplitN(output, "\n", 2)[0])
				ref := first[0]
				if mode == "agent" {
					ref = first[2]
					require.Contains(t, output, "Issue: "+qualified+" ")
				}
				require.Equal(t, qualified, ref, output)
				var shown struct {
					Issue struct {
						UID string `json:"uid"`
					} `json:"issue"`
				}
				require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "show", ref, "--json")), &shown))
				require.Equal(t, moved.UID, shown.Issue.UID, "copying the displayed ref must retain issue identity")
			})
		}
	}
}

func TestHistoricalOutputUsesResolvedProjectContext(t *testing.T) {
	for _, mode := range []string{"human", "agent"} {
		for _, historical := range []bool{false, true} {
			t.Run(mode+map[bool]string{false: "/current", true: "/historical"}[historical], func(t *testing.T) {
				env, dir, target, moved, oldRef := realdaemon.HistoricalOutputFixture(t)
				t.Chdir(dir)
				ref, expected := moved.ShortID, target.Name+"#"+moved.ShortID
				if historical {
					ref = "source-project#" + oldRef
				}
				output := realdaemon.RunCLI(t, env, dir, "--project", target.Name, "show", ref, "--format", mode)
				first := strings.Fields(strings.SplitN(output, "\n", 2)[0])
				if mode == "agent" {
					require.Equal(t, expected, first[2])
				} else {
					require.Equal(t, expected, first[0])
				}
			})
		}
	}
}

func TestHistoricalOutputLookupFailureUsesStableUID(t *testing.T) {
	for _, mode := range []string{"human", "agent", "json"} {
		for _, operation := range []string{"show", "label no-op", "assign no-op", "claim no-op"} {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				env, dir, target, moved, oldRef := realdaemon.HistoricalOutputFixture(t)
				upstream, err := url.Parse(env.URL)
				require.NoError(t, err)
				forward := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) { request.SetURL(upstream) }}
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == fmt.Sprintf("/api/v1/projects/%d", target.ID) {
						http.Error(w, "project display unavailable", http.StatusServiceUnavailable)
						return
					}
					forward.ServeHTTP(w, r)
				}))
				t.Cleanup(proxy.Close)
				env.URL = proxy.URL
				args := []string{"show", oldRef}
				if operation == "label no-op" {
					_, err := env.DB.AddLabel(t.Context(), moved.ID, "example-label", "worker")
					require.NoError(t, err)
					args = []string{"label", "add", "source-project#" + oldRef, "example-label"}
				}
				if operation == "assign no-op" || operation == "claim no-op" {
					realdaemon.RunCLIAs(t, env, dir, "worker", "assign", oldRef, "worker")
					args = []string{"assign", oldRef, "worker"}
					if operation == "claim no-op" {
						args = []string{"claim", oldRef}
					}
				}
				output := realdaemon.RunCLIAs(t, env, dir, "worker", append(args, "--format", mode)...)
				if mode == "json" {
					var response struct {
						Issue db.Issue `json:"issue"`
					}
					require.NoError(t, json.Unmarshal([]byte(output), &response))
					require.Equal(t, moved.UID, response.Issue.UID)
					require.Equal(t, moved.ShortID, response.Issue.ShortID)
					return
				}
				first := strings.Fields(strings.SplitN(output, "\n", 2)[0])
				ref := first[0]
				if mode == "agent" {
					ref = first[2]
				}
				require.Equal(t, moved.UID, ref, "failed display lookup must not print the unrelated source issue's short ID")
				var response struct {
					Issue db.Issue `json:"issue"`
				}
				require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "show", ref, "--json")), &response))
				require.Equal(t, moved.UID, response.Issue.UID)
			})
		}
	}
}

func TestQualifiedOutputRoundTrip(t *testing.T) {
	env, dir, target, issue, _ := realdaemon.HistoricalOutputFixture(t)
	t.Chdir(dir)
	ref := target.Name + "#" + issue.ShortID
	own := realdaemon.RunCLI(t, env, dir, "show", "source-project#"+issue.ShortID, "--agent")
	require.Equal(t, "source-project#"+issue.ShortID, strings.Fields(own)[2])
	workspace := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(workspace, target.Name))
	for _, args := range [][]string{
		{"show", ref},
		{"show", issue.ShortID, "--workspace", workspace},
		{"meta", "set", ref, "x.check", "new"},
		{"meta", "unset", ref, "x.check"},
		{"claim", ref},
		{"label", "add", ref, "example-label"},
	} {
		t.Run(strings.Join(args[:2], "_"), func(t *testing.T) {
			output := realdaemon.RunCLI(t, env, dir, append(args, "--agent")...)
			got := strings.Fields(output)[2]
			if args[0] == "meta" {
				got = strings.Fields(output)[3]
			}
			var shown struct {
				Issue cli.IssueIdentityForOutput `json:"issue"`
			}
			require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "show", got, "--json")), &shown))
			require.Equal(t, issue.UID, shown.Issue.UID, output)
		})
	}
	deleted := realdaemon.RunCLI(t, env, dir, "delete", ref, "--force", "--confirm", "DELETE "+ref, "--agent")
	require.Equal(t, ref, strings.Fields(deleted)[2])
}
