package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolname"

	"go.kenn.io/kata/internal/storageadmin"
)

func TestServerToolNames(t *testing.T) {
	admin, err := storageadmin.New(storageadmin.Config{Root: t.TempDir(), SourceDSN: "source.db"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })

	var sections []string
	for _, section := range toolSections(true, true) {
		sections = append(sections, section.section)
	}
	server, err := New(t.Context(), Options{
		Client: inertTestClient(t), Scope: NewAllScope(), Actor: "example-agent", Version: "test-version",
		Events: true, StorageAdmin: admin, EnableTokenAdmin: true, StartupSections: sections,
	})
	require.NoError(t, err)
	require.NoError(t, mcptoolname.Check(t.Context(), server))
}
