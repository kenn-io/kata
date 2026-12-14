package mcpserver

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
)

// Multi-project servers must tell clients when a project is needed on the first call.
func TestProjectRequiredInToolSchemas(t *testing.T) {
	projects := []ProjectIdentity{
		{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "spoke-project"},
		{ID: 2, UID: "01HBBBBBBBBBBBBBBBBBBBBBBB", Name: "hub-project"},
	}
	one, err := NewAllowlistScope(projects[:1])
	require.NoError(t, err)
	two, err := NewAllowlistScope(projects)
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
	}{
		{"bound", nil, false, false},
		{"one project allowlist", one, false, true},
		{"two project allowlist", two, true, true},
		{"all projects", NewAllScope(), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Scope: tc.scope, Actor: "example-agent", Version: "test", StorageAdmin: admin, EnableTokenAdmin: true}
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
				require.ElementsMatch(t, optional, optionalFound)
			}
			if tc.scope == two {
				result := searchToolSession(t, session, "kata_create", 10)
				found := false
				for _, tool := range result.Results {
					if tool.Name != "kata_create" {
						continue
					}
					found = true
					idx := slices.IndexFunc(tool.Inputs, func(input discoveredInput) bool { return input.Name == "project" })
					require.NotEqual(t, -1, idx)
					require.True(t, tool.Inputs[idx].Required)
				}
				require.True(t, found)
			}
		})
	}
}
