package mcpserver

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
)

func resolveToolInputSchema(t *testing.T, input any) *jsonschema.Resolved {
	t.Helper()
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(mustJSON(t, input), &schema))
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	return resolved
}

// Multi-project servers must tell clients when a project is needed on the first call.
func TestProjectRequiredInToolSchemas(t *testing.T) {
	projects := []ProjectIdentity{
		{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "spoke-project"},
	}
	one, err := NewAllowlistScope(projects)
	require.NoError(t, err)
	admin, err := storageadmin.New(storageadmin.Config{Root: t.TempDir(), SourceDSN: "source.db"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	optional := []string{"kata_audit_closes", "kata_search", "kata_list", "kata_ready", "kata_next", "kata_labels", "kata_digest", "kata_events", "kata_inbox", "kata_projects", "kata_storage_export", "kata_cron_jobs", "kata_cron_runs", "kata_cron_new_uid"}
	for _, tc := range []struct {
		name         string
		scope        *Scope
		wantRequired bool
		local        bool
	}{
		{"bound", nil, false, false},
		{"one project allowlist", one, true, false},
		{"all projects", NewAllScope(), true, false},
		{"local all projects with repository resolution", NewAllScope(), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resolutions atomic.Int32
			options := Options{Client: inertTestClient(t), Scope: tc.scope, Actor: "example-agent", Version: "test", StorageAdmin: admin, EnableTokenAdmin: true}
			if tc.local {
				options.ResolveCreateProject = func(context.Context) (int64, error) {
					resolutions.Add(1)
					return 1, nil
				}
			}
			if tc.scope == nil {
				options.ProjectID = 42
				options.ProjectName = "spoke-project"
			}
			if tc.scope != nil {
				for _, section := range toolSections(true, true) {
					if tc.scope.Mode() != ScopeAll && (section.section == "teams" || section.section == "tokens") {
						continue
					}
					options.StartupSections = append(options.StartupSections, section.section)
				}
			} else {
				options.StartupSections = []string{"issue_mutation"}
			}
			session := connectRawTestServerWithOptions(t, options)
			listed, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			var optionalFound []string
			foundCreate := false
			for _, tool := range listed.Tools {
				if tool.Name == "kata_audit_closes" && tc.scope != nil {
					resolved := resolveToolInputSchema(t, tool.InputSchema)
					require.NoError(t, resolved.Validate(map[string]any{"issue": "spoke-project#abc4"}))
					require.NoError(t, resolved.Validate(map[string]any{"project": "spoke-project", "session": "example"}))
					require.Error(t, resolved.Validate(map[string]any{"issue": "abc4"}))
					require.Error(t, resolved.Validate(map[string]any{"session": "example"}))
				}
				inputs, err := toolSearchInputs(tool.InputSchema)
				require.NoError(t, err)
				for _, input := range inputs {
					if input.Name != "project" {
						continue
					}
					if tool.Name == "kata_create" {
						foundCreate = true
						require.Equal(t, tc.wantRequired, input.Required)
					}
					if !input.Required {
						optionalFound = append(optionalFound, tool.Name)
					}
				}
			}
			require.True(t, foundCreate)
			if tc.scope != nil {
				wantOptional := append([]string{}, optional...)
				if !tc.wantRequired {
					wantOptional = append(wantOptional, "kata_create")
				}
				require.ElementsMatch(t, wantOptional, optionalFound)
			}
			if tc.scope.Mode() == ScopeAll {
				result := searchToolSession(t, session, "kata_create", 1)
				require.Equal(t, "kata_create", result.Results[0].Name)
				require.Contains(t, result.Results[0].Inputs, discoveredInput{Name: "project", Types: []string{"string"}, Required: tc.wantRequired})
			}
			if tc.local {
				require.Zero(t, resolutions.Load(), "tool discovery must not resolve or link a repository")
			}
		})
	}
}
