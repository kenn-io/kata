package api_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/metadata"
)

// TestMetadataKeyConstantsMirrorRegistry verifies that every api-package
// metadata key constant resolves to a server-reserved registry entry,
// catching any typos or registry/constant skew at test time.
func TestMetadataKeyConstantsMirrorRegistry(t *testing.T) {
	for _, k := range []string{
		api.MetadataKeyScheduledOn, api.MetadataKeyDeadlineOn, api.MetadataKeySomeday,
		api.MetadataKeyChecklist, api.MetadataKeyTimezone,
	} {
		_, ok := metadata.IssueRegistry[k]
		assert.True(t, ok, "api constant %q absent from issue registry", k)
	}
	for _, k := range []string{
		api.ProjectMetadataKeyArea,
	} {
		_, ok := metadata.ProjectRegistry[k]
		assert.True(t, ok, "api constant %q absent from project registry", k)
	}
}
