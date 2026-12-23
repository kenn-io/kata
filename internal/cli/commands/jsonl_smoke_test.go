package commands

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/testenv"
)

func TestSmoke_ExportImport(t *testing.T) {
	env := testenv.New(t)
	dir := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/wesm/kata.git")

	firstOut := clitest.RunCLI(t, env, dir, "--json", "create", "export smoke one", "--body", "orchid body", "--label", "bug")
	var first struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(firstOut), &first))

	clitest.RunCLI(t, env, dir, "create", "export smoke two", "--body", "blocks first", "--blocks", first.Issue.ShortID)
	clitest.RunCLI(t, env, dir, "comment", first.Issue.ShortID, "--body", "watermelon note")

	before := clitest.RunCLI(t, env, dir, "--json", "list")
	beforeShow := clitest.RunCLI(t, env, dir, "--json", "show", first.Issue.ShortID)
	assert.Contains(t, beforeShow, "watermelon note")
	exportPath := filepath.Join(env.Home, "smoke.jsonl")
	clitest.RunCLI(t, env, dir, "export", "--output", exportPath)
	targetPath := filepath.Join(t.TempDir(), "imported.db")
	clitest.RunCLI(t, env, dir, "import", "--input", exportPath, "--target", targetPath)

	imported := testenv.NewFromDB(t, targetPath)
	after := clitest.RunCLI(t, imported, dir, "--json", "list")
	afterShow := clitest.RunCLI(t, imported, dir, "--json", "show", first.Issue.ShortID)

	assert.JSONEq(t, before, after)
	assert.JSONEq(t, beforeShow, afterShow)
}
