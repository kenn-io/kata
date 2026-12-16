package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func newFederationStub(t *testing.T, version, projects string) (*testenv.Env, *testenv.ProjectsStub) {
	t.Helper()
	stub := &testenv.ProjectsStub{Version: version, Projects: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(projects))
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	return &testenv.Env{URL: srv.URL}, stub
}

const (
	cliAlphaUID = "00000000000000000000000001"
	cliBetaUID  = "00000000000000000000000002"
	cliGammaUID = "00000000000000000000000003"
	cliDeltaUID = "00000000000000000000000004"
	cliEpsUID   = "00000000000000000000000005"
	cliZetaUID  = "00000000000000000000000006"
	cliRootUID  = "00000000000000000000000009"
)

const federationProjectsBody = `{"projects":[
 {"id":4,"uid":"` + cliDeltaUID + `","name":"delta","stats":{"open":1,"closed":2},"federation":{"role":"leaf","connection_state":"unknown","last_successful_sync_at":null,"upstream":{"catalog":{"status":"unknown"},"project_uid":"up-d"}}},
 {"id":2,"uid":"` + cliBetaUID + `","name":"beta","stats":{"open":0,"closed":0},"federation":{"role":"root","connection_state":"enabled","last_successful_sync_at":null,"root_authority_uid":"` + cliRootUID + `"}},
 {"id":1,"uid":"` + cliAlphaUID + `","name":"alpha","stats":{"open":3,"closed":0},"federation":{"role":"relay","connection_state":"connected","last_successful_sync_at":"2026-08-11T00:00:00Z","root_authority_uid":"` + cliRootUID + `","upstream":{"catalog":{"status":"known","name":"team-hub"},"instance_uid":"mid","project_uid":"up-a","project_name":"upstream-alpha"}}},
 {"id":3,"uid":"` + cliGammaUID + `","name":"gamma","stats":{"open":0,"closed":0},"federation":{"role":"leaf","connection_state":"offline","last_successful_sync_at":null,"upstream":{"catalog":{"status":"withheld"},"project_uid":"up-g"}}},
 {"id":5,"uid":"` + cliEpsUID + `","name":"epsilon","stats":{"open":0,"closed":0},"federation":{"role":"leaf","connection_state":"paused","last_successful_sync_at":null,"upstream":{"catalog":{"status":"unconfigured"},"project_uid":"up-e"}}},
 {"id":6,"uid":"` + cliZetaUID + `","name":"zeta","stats":{"open":0,"closed":0},"federation":{"role":"leaf","connection_state":"connected","last_successful_sync_at":"2026-08-12T00:00:00Z","upstream":{"catalog":{"status":"known","name":"team-hub"},"project_uid":"up-z"}}},
 {"id":7,"uid":"0000000000000000000000000a","name":"old","stats":{"open":0,"closed":0}}
]}`

func TestProjectsListFederationHumanGroupsRowsAndFooter(t *testing.T) {
	env, stub := newFederationStub(t, "0.138.0", federationProjectsBody)
	out := requireCmdOutput(t, env, "projects", "list", "--federation")

	assert.Equal(t, []string{"/api/v1/health", "/api/v1/projects?include=federation"}, stub.Snapshot())
	want := "" +
		"catalog \"team-hub\":\n" +
		"  1  alpha  uid=" + cliAlphaUID + "  role=relay  state=connected  last_sync=2026-08-11T00:00:00Z\n" +
		"      upstream_project=upstream-alpha  upstream_project_uid=up-a  upstream_instance_uid=mid  root_authority=" + cliRootUID + "\n" +
		"  6  zeta  uid=" + cliZetaUID + "  role=leaf  state=connected  last_sync=2026-08-12T00:00:00Z\n" +
		"      upstream_project_uid=up-z\n" +
		"\n" +
		"standalone and root:\n" +
		"  2  beta  uid=" + cliBetaUID + "  role=root  state=enabled  last_sync=n/a\n" +
		"      root_authority=" + cliRootUID + "\n" +
		"\n" +
		"catalog unconfigured:\n" +
		"  5  epsilon  uid=" + cliEpsUID + "  role=leaf  state=paused  last_sync=never\n" +
		"      upstream_project_uid=up-e\n" +
		"\n" +
		"catalog unknown:\n" +
		"  4  delta  uid=" + cliDeltaUID + "  role=leaf  state=unknown  last_sync=never\n" +
		"      upstream_project_uid=up-d\n" +
		"\n" +
		"catalog withheld:\n" +
		"  3  gamma  uid=" + cliGammaUID + "  role=leaf  state=offline  last_sync=never\n" +
		"      upstream_project_uid=up-g\n" +
		"\n" +
		"summary unavailable:\n" +
		"  7  old  uid=0000000000000000000000000a  role=unavailable  state=unavailable  last_sync=unavailable\n" +
		"\n" +
		projectsFederationFooter + "\n"
	assert.Equal(t, want, out)
	assert.Contains(t, out, "No live checks or global inventory")
	assert.Contains(t, out, "Owners can run kata federation bridge status --project <name>")
}

func TestProjectsListFederationAgentAppendsFieldsAndSentinels(t *testing.T) {
	env, stub := newFederationStub(t, "0.138.0", federationProjectsBody)
	out := requireCmdOutput(t, env, "--agent", "projects", "list", "--federation")

	assert.Equal(t, []string{"/api/v1/health", "/api/v1/projects?include=stats%2Cfederation"}, stub.Snapshot())
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 8)
	assert.Equal(t, "OK projects count=7", lines[0])
	byProject := map[string]string{}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		byProject[strings.TrimPrefix(fields[1], "project=")] = line
	}
	assert.Equal(t, "- project=alpha id=1 open=3 closed=0 uid="+cliAlphaUID+" role=relay state=connected "+
		"catalog_status=known catalog=team-hub upstream_project_uid=up-a upstream_project=upstream-alpha upstream_instance_uid=mid "+
		"root_authority="+cliRootUID+" last_sync=2026-08-11T00:00:00Z", byProject["alpha"])
	assert.Equal(t, "- project=beta id=2 open=0 closed=0 uid="+cliBetaUID+" role=root state=enabled "+
		"catalog_status=none catalog=none upstream_project_uid=none upstream_instance_uid=none "+
		"root_authority="+cliRootUID+" last_sync=n/a", byProject["beta"])
	assert.Equal(t, "- project=gamma id=3 open=0 closed=0 uid="+cliGammaUID+" role=leaf state=offline "+
		"catalog_status=withheld catalog=withheld upstream_project_uid=up-g upstream_instance_uid=unknown "+
		"root_authority=unknown last_sync=never", byProject["gamma"])
	assert.Contains(t, byProject["delta"], "catalog_status=unknown catalog=unknown upstream_project_uid=up-d upstream_instance_uid=unknown root_authority=unknown")
	assert.Contains(t, byProject["epsilon"], "catalog_status=unconfigured catalog=none")
	assert.Contains(t, byProject["old"], "role=unavailable state=unavailable catalog_status=unavailable catalog=unavailable upstream_project_uid=unavailable upstream_instance_uid=unavailable root_authority=unavailable last_sync=unavailable")
}

func TestProjectsListFederationWithheldRoot(t *testing.T) {
	env, _ := newFederationStub(t, "0.138.0", `{"projects":[{"id":1,"uid":"root-uid","name":"root","stats":{"open":0,"closed":0},"federation":{"role":"root","connection_state":"enabled","last_successful_sync_at":null}}]}`)
	out := requireCmdOutput(t, env, "projects", "list", "--federation", "--agent")
	assert.Contains(t, out, "root_authority=withheld")
}

func TestProjectsListFederationLiteralStatusNames(t *testing.T) {
	body := strings.NewReplacer("team-hub", "unknown", "upstream-alpha", "unknown").Replace(federationProjectsBody)
	env, _ := newFederationStub(t, "0.138.0", body)
	human := requireCmdOutput(t, env, "projects", "list", "--federation")
	assert.Contains(t, human, "catalog \"unknown\":")
	assert.Contains(t, human, "catalog unknown:")
	agent := requireCmdOutput(t, env, "projects", "list", "--federation", "--agent")
	assert.Equal(t, 1, strings.Count(agent, " upstream_project="))
	assert.Contains(t, agent, " upstream_project=unknown ")
}

func TestProjectsListFederationJSONPassesDaemonBodyThrough(t *testing.T) {
	env, stub := newFederationStub(t, "0.138.0", `{"projects":[{"id":1,"uid":"u","name":"alpha","federation":{"role":"standalone","connection_state":"unconfigured","last_successful_sync_at":null}}]}`)
	out := requireCmdOutput(t, env, "--json", "projects", "list", "--federation")
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.JSONEq(t, `[{"id":1,"uid":"u","name":"alpha","federation":{"role":"standalone","connection_state":"unconfigured","last_successful_sync_at":null}}]`,
		string(got["projects"]), "the daemon rows pass through with no CLI-only fields")
	assert.Equal(t, []string{"/api/v1/health", "/api/v1/projects?include=federation"}, stub.Snapshot())
}

func TestProjectsListWithoutFederationIsUnchanged(t *testing.T) {
	env, stub := newFederationStub(t, "", federationProjectsBody)
	out := requireCmdOutput(t, env, "projects", "list")
	assert.Equal(t, "4  delta\n2  beta\n1  alpha\n3  gamma\n5  epsilon\n6  zeta\n7  old\n", out)
	assert.Equal(t, []string{"/api/v1/projects"}, stub.Snapshot(), "no version gate and no include without --federation")

	env, stub = newFederationStub(t, "", federationProjectsBody)
	agent := requireCmdOutput(t, env, "--agent", "projects", "list")
	assert.Contains(t, agent, "- project=alpha id=1 open=3 closed=0\n")
	assert.NotContains(t, agent, "uid=")
	assert.Equal(t, []string{"/api/v1/projects?include=stats"}, stub.Snapshot())
}

func TestProjectsListFederationVersionGate(t *testing.T) {
	for _, version := range []string{"0.137.0", "", "garbage", "0.138"} {
		t.Run("version="+version, func(t *testing.T) {
			env, stub := newFederationStub(t, version, federationProjectsBody)
			_, err := runCmdOutput(t, env, "projects", "list", "--federation")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "kata projects list --federation requires daemon API 0.138.0 or newer")
			assert.Contains(t, err.Error(), "upgrade the daemon")
			assert.Equal(t, []string{"/api/v1/health"}, stub.Snapshot(), "no project-list request and no per-project fallback")
		})
	}
	t.Run("newer daemon", func(t *testing.T) {
		env, _ := newFederationStub(t, "0.139.2", federationProjectsBody)
		_, err := runCmdOutput(t, env, "projects", "list", "--federation")
		require.NoError(t, err)
	})
}

func TestProjectsListFederationTransportAndDaemonErrors(t *testing.T) {
	env, stub := newFederationStub(t, "0.138.0", "")
	stub.Projects = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":"internal","message":"boom"}}`, http.StatusInternalServerError)
	}
	_, err := runCmdOutput(t, env, "projects", "list", "--federation")
	require.Error(t, err)
	assert.Equal(t, []string{"/api/v1/health", "/api/v1/projects?include=federation"}, stub.Snapshot())

	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	_, err = runCmdOutput(t, &testenv.Env{URL: url}, "projects", "list", "--federation")
	require.Error(t, err)
}

func TestProjectsListFederationHostileTextStaysWellFormed(t *testing.T) {
	hostile := "evil\\u001b[31m\\nforged  line"
	body := `{"projects":[{"id":1,"uid":"u1","name":"` + hostile + `","stats":{"open":0,"closed":0},"federation":{"role":"leaf","connection_state":"connected","last_successful_sync_at":null,"root_authority_uid":"` + hostile + `","upstream":{"catalog":{"status":"known","name":"` + hostile + `"},"project_uid":"` + hostile + `","project_name":"` + hostile + `"}}}]}`
	env, _ := newFederationStub(t, "0.138.0", body)
	human := requireCmdOutput(t, env, "projects", "list", "--federation")
	assert.NotContains(t, human, "\x1b")
	for line := range strings.SplitSeq(strings.TrimRight(human, "\n"), "\n") {
		assert.False(t, strings.HasPrefix(line, "forged"), "a hostile value must not start its own line: %q", line)
	}
	env, _ = newFederationStub(t, "0.138.0", body)
	agent := requireCmdOutput(t, env, "--agent", "projects", "list", "--federation")
	assert.NotContains(t, agent, "\x1b")
	assert.Len(t, strings.Split(strings.TrimRight(agent, "\n"), "\n"), 2, "header plus exactly one row")
}

func TestProjectsListFederationMatchesScopedMCP(t *testing.T) {
	setupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_AUTHOR", "example-agent")
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("discovery contacted the hub")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 7,
		HubProjectUID: project.UID, Actor: "sync-agent", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: 7, Actor: "sync-agent", HubCatalog: "team-hub",
		HubProjectName: "hub-project", Token: "token-canary",
	}))
	require.NoError(t, env.DB.RecordFederationSyncPullSuccess(ctx, project.ID, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)))

	raw := requireCmdOutput(t, env, "projects", "list", "--federation", "--json")
	var cli struct {
		Projects []struct {
			UID        string         `json:"uid"`
			Federation map[string]any `json:"federation"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &cli))
	require.Len(t, cli.Projects, 2)
	require.Equal(t, project.UID, cli.Projects[0].UID)
	require.Equal(t, "connected", cli.Projects[0].Federation["connection_state"])
	require.Equal(t, "unconfigured", cli.Projects[1].Federation["connection_state"])
	require.NotContains(t, raw, "token-canary")
	require.NotContains(t, raw, hub.URL)
	for _, out := range []string{
		requireCmdOutput(t, env, "projects", "list", "--federation"),
		requireCmdOutput(t, env, "projects", "list", "--federation", "--agent"),
	} {
		for _, value := range []string{project.UID, "team-hub", "hub-project", "role=leaf", "last_sync=2026-08-01T12:00:00Z"} {
			require.Contains(t, out, value)
		}
	}
	// Named discovery must survive malformed relay data on another visible project.
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: other.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 8,
		HubProjectUID: other.UID, Actor: "sync-agent", Enabled: true,
	})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(ctx, "UPDATE federation_bindings SET relay_config = 'invalid' WHERE project_id = ?", other.ID)
	require.NoError(t, err)
	send := linkedCreateSession(t, env.URL, "--projects", project.Name)
	for i, args := range []map[string]any{
		{"include_federation": true},
		{"include_federation": true, "project": project.Name},
	} {
		result := send(2+i, "tools/call", map[string]any{"name": "kata_projects", "arguments": args})
		require.NotEqual(t, true, result["isError"], "%v", result)
		projects := result["structuredContent"].(map[string]any)["projects"].([]any)
		require.Len(t, projects, 1)
		row := projects[0].(map[string]any)
		require.Equal(t, project.UID, row["uid"])
		require.Equal(t, cli.Projects[0].Federation, row["federation"])
		require.NotContains(t, fmt.Sprint(result), other.UID)
	}
}
