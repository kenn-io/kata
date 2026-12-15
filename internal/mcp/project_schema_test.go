package mcpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
)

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
	optional := []string{"kata_search", "kata_list", "kata_ready", "kata_next", "kata_labels", "kata_digest", "kata_events", "kata_inbox", "kata_projects", "kata_storage_export", "kata_cron_jobs", "kata_cron_runs", "kata_cron_new_uid"}
	for _, tc := range []struct {
		name         string
		scope        *Scope
		allSections  bool
		wantRequired bool
		local        bool
	}{
		{"bound", nil, false, false, false},
		{"one project allowlist", one, true, true, false},
		{"all projects", NewAllScope(), true, true, false},
		{"local allowlist", one, true, false, true},
		{"local all projects", NewAllScope(), true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := Options{Client: inertTestClient(t), Scope: tc.scope, Actor: "example-agent", Version: "test", StorageAdmin: admin, EnableTokenAdmin: true}
			if tc.local {
				options.ResolveCreateProject = func(context.Context) (int64, error) { return 1, nil }
			}
			if tc.scope == nil {
				options.ProjectID = 42
				options.ProjectName = "spoke-project"
			}
			if tc.allSections {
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
			if tc.allSections {
				wantOptional := append([]string{}, optional...)
				if tc.local {
					wantOptional = append(wantOptional, "kata_create")
				}
				require.ElementsMatch(t, wantOptional, optionalFound)
			}
			if tc.scope.Mode() == ScopeAll {
				result := searchToolSession(t, session, "kata_create", 1)
				require.Equal(t, "kata_create", result.Results[0].Name)
				require.Contains(t, result.Results[0].Inputs, discoveredInput{Name: "project", Types: []string{"string"}, Required: tc.wantRequired})
			}
		})
	}
}

func TestCreateSchemaRequiresProjectWhenWorkspaceCannotResolve(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   int64
		err  error
	}{
		{"unlinked", 0, errors.New("no linked project")},
		{"outside scope", 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "allowed"}})
			require.NoError(t, err)
			session := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), Scope: scope, Actor: "example-agent", Version: "test", StartupSections: []string{"issue_mutation"}, ResolveCreateProject: func(context.Context) (int64, error) { return tc.id, tc.err }})
			listed, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			for _, tool := range listed.Tools {
				if tool.Name == "kata_create" {
					inputs, err := toolSearchInputs(tool.InputSchema)
					require.NoError(t, err)
					for _, input := range inputs {
						if input.Name == "project" {
							require.True(t, input.Required)
							return
						}
					}
					t.Fatal("project input missing")
				}
			}
			t.Fatal("kata_create missing")
		})
	}
}
