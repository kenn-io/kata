package metadata_test

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testfix"
)

func TestValidateChecklist(t *testing.T) {
	good := jsontext.Value(fmt.Sprintf(`[
		{"id":%q,"text":"draft","done":false},
		{"id":%q,"text":"ship","done":true}
	]`, testfix.ChecklistID, testfix.ChecklistSibling))
	assert.NoError(t, metadata.Validate(metadata.IssueRegistry, "checklist", good))

	badULID := jsontext.Value(`[{"id":"oops","text":"t","done":false}]`)
	assert.Error(t, metadata.Validate(metadata.IssueRegistry, "checklist", badULID))

	missingText := jsontext.Value(fmt.Sprintf(`[{"id":%q,"done":false}]`, testfix.ChecklistID))
	assert.Error(t, metadata.Validate(metadata.IssueRegistry, "checklist", missingText))
}

func TestValidateChecklist_MissingDoneRejected(t *testing.T) {
	// Item has id and text but no "done" field — must be rejected.
	noDone := jsontext.Value(fmt.Sprintf(`[{"id":%q,"text":"x"}]`, testfix.ChecklistID))
	err := metadata.Validate(metadata.IssueRegistry, "checklist", noDone)
	require.Error(t, err)
	assert.ErrorIs(t, err, metadata.ErrInvalidValue)
	assert.Contains(t, err.Error(), "done required")
}
