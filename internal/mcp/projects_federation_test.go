package mcpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
)

const (
	federationAlphaUID = "01HAAAAAAAAAAAAAAAAAAAAAAA"
	federationBetaUID  = "01HBBBBBBBBBBBBBBBBBBBBBBB"
)

func federationProjectsDaemon(t *testing.T, version string) (*testenv.RequestLog, Options) {
	t.Helper()
	log := &testenv.RequestLog{}
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		log.Record(r)
		switch r.URL.Path {
		case "/api/v1/health":
			body := map[string]any{"ok": true}
			if version != "" {
				body["api_schema_version"] = version
			}
			writeJSON(w, body)
		case "/api/v1/projects":
			alpha := projectJSON(1, federationAlphaUID, "alpha")
			beta := projectJSON(2, federationBetaUID, "beta")
			if strings.Contains(r.URL.Query().Get("include"), "federation") {
				alpha["federation"] = map[string]any{
					"role": "leaf", "connection_state": "connected", "last_successful_sync_at": nil,
					"root_authority_uid": "01HCCCCCCCCCCCCCCCCCCCCCCC",
					"upstream": map[string]any{
						"catalog":      map[string]any{"status": "known", "name": "team-hub"},
						"instance_uid": "01HDDDDDDDDDDDDDDDDDDDDDDD", "project_uid": "01HEEEEEEEEEEEEEEEEEEEEEEE",
					},
				}
				beta["federation"] = map[string]any{
					"role": "standalone", "connection_state": "unconfigured", "last_successful_sync_at": "2026-08-11T00:00:00Z",
				}
			}
			writeJSON(w, map[string]any{"projects": []any{alpha, beta}})
		default:
			http.NotFound(w, r)
		}
	})
	options := Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test-version", ServeStartup: true}
	return log, options
}

func projectsCall(t *testing.T, session *sdkmcp.ClientSession, arguments map[string]any) map[string]any {
	t.Helper()
	return callAdministrationTool(t, session, "kata_projects", arguments)
}

func TestProjectsFederationRoundTrip(t *testing.T) {
	log, options := federationProjectsDaemon(t, "0.138.0")
	session := connectRawTestServerWithOptions(t, options)

	output := projectsCall(t, session, map[string]any{"include_federation": true})
	assert.Contains(t, output["federation_view"], "No live checks or global inventory")
	assert.Contains(t, output["federation_view"], "Owners can use kata_federation_status")
	projects := output["projects"].([]any)
	require.Len(t, projects, 2)
	alpha := projects[0].(map[string]any)["federation"].(map[string]any)
	assert.Equal(t, "leaf", alpha["role"])
	assert.Equal(t, "connected", alpha["connection_state"])
	assert.Contains(t, alpha, "last_successful_sync_at", "null stays explicit")
	assert.Nil(t, alpha["last_successful_sync_at"])
	upstream := alpha["upstream"].(map[string]any)
	assert.Equal(t, map[string]any{"status": "known", "name": "team-hub"}, upstream["catalog"])
	assert.Equal(t, "01HDDDDDDDDDDDDDDDDDDDDDDD", upstream["instance_uid"])
	beta := projects[1].(map[string]any)["federation"].(map[string]any)
	assert.Equal(t, "standalone", beta["role"])
	assert.Equal(t, "2026-08-11T00:00:00Z", beta["last_successful_sync_at"])
	assert.NotContains(t, beta, "upstream")

	assert.Equal(t, []string{"/api/v1/health?", "/api/v1/projects?include=federation"}, log.Snapshot())
}

func TestProjectsFederationRestrictedRowsOmitNote(t *testing.T) {
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"api_schema_version": "0.138.0"})
			return
		}
		writeJSON(w, map[string]any{"projects": []any{projectJSON(1, federationAlphaUID, "alpha")}})
	})
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test-version", ServeStartup: true})
	output := projectsCall(t, session, map[string]any{"include_federation": true})
	assert.NotContains(t, output, "federation_view")
}

func TestProjectsFederationDefaultOmitsAndSkipsVersionGate(t *testing.T) {
	log, options := federationProjectsDaemon(t, "") // an old daemon with no version at all
	session := connectRawTestServerWithOptions(t, options)

	output := projectsCall(t, session, map[string]any{})
	assert.NotContains(t, output, "federation_view")
	for _, project := range output["projects"].([]any) {
		assert.NotContains(t, project.(map[string]any), "federation")
	}
	assert.Equal(t, []string{"/api/v1/projects?"}, log.Snapshot())
}

func TestProjectsFederationComposesWithArchived(t *testing.T) {
	log, options := federationProjectsDaemon(t, "0.138.0")
	session := connectRawTestServerWithOptions(t, options)
	projectsCall(t, session, map[string]any{"include_archived": true, "include_federation": true})
	assert.Contains(t, log.Snapshot(), "/api/v1/projects?include=archived%2Cfederation")
}

func TestProjectsFederationScopesIntersectByUID(t *testing.T) {
	bound, err := NewBoundScope(ProjectIdentity{ID: 1, UID: federationAlphaUID, Name: "alpha"})
	require.NoError(t, err)
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: 2, UID: federationBetaUID, Name: "beta"}})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		scope *Scope
		want  []string
	}{"single": {bound, []string{"alpha"}}, "allowlist": {allow, []string{"beta"}}} {
		t.Run(name, func(t *testing.T) {
			log, options := federationProjectsDaemon(t, "0.138.0")
			options.Scope = tc.scope
			session := connectRawTestServerWithOptions(t, options)
			output := projectsCall(t, session, map[string]any{"include_federation": true})
			var names []string
			for _, project := range output["projects"].([]any) {
				entry := project.(map[string]any)
				names = append(names, entry["name"].(string))
				assert.Contains(t, entry, "federation")
			}
			assert.Equal(t, tc.want, names, "out-of-scope projects are dropped before output")
			assert.Equal(t, []string{"/api/v1/health?", "/api/v1/projects?include=federation"}, log.Snapshot())
		})
	}
}

func TestProjectsFederationVersionGate(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{"0.137.0", false}, {"0.138.0", true}, {"0.139.1", true}, {"1.0.0", true},
		{"", false}, {"not-a-version", false}, {"v0.138.0", false},
	} {
		t.Run("version="+tc.version, func(t *testing.T) {
			log, options := federationProjectsDaemon(t, tc.version)
			handlers := toolHandlers{options: options}
			_, output, err := handlers.projects(t.Context(), nil, ProjectsInput{IncludeFederation: true})
			if tc.ok {
				require.NoError(t, err)
				require.Len(t, output.Projects, 2)
				require.NotNil(t, output.Projects[0].Federation)
				assert.Equal(t, []string{"/api/v1/health?", "/api/v1/projects?include=federation"}, log.Snapshot())
				return
			}
			require.ErrorContains(t, err, "upgrade the daemon")
			require.ErrorContains(t, err, "0.138.0")
			assert.Equal(t, []string{"/api/v1/health?"}, log.Snapshot())
		})
	}
}

func TestProjectsFederationSchemasAreTyped(t *testing.T) {
	_, options := federationProjectsDaemon(t, "0.138.0")
	session := connectRawTestServerWithOptions(t, options)
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		if tool.Name != "kata_projects" {
			continue
		}
		input := string(mustJSON(t, tool.InputSchema))
		assert.Contains(t, input, `"include_federation"`)
		output := string(mustJSON(t, tool.OutputSchema))
		for _, field := range []string{`"federation"`, `"connection_state"`, `"last_successful_sync_at"`, `"root_authority_uid"`, `"catalog"`, `"federation_view"`} {
			assert.Contains(t, output, field)
		}
		var schema map[string]any
		require.NoError(t, json.Unmarshal([]byte(output), &schema))
		items := schema["properties"].(map[string]any)["projects"].(map[string]any)["items"].(map[string]any)
		federation := items["properties"].(map[string]any)["federation"]
		assert.NotContains(t, string(mustJSON(t, federation)), `"additionalProperties":true`, "the nested summary is typed, not an untyped bag")
		return
	}
	t.Fatal("kata_projects is not registered")
}
