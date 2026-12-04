package federation

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFederationHubErrorCodeWithoutMessage(t *testing.T) {
	assert.Equal(t, "unsupported_federation_schema", federationHubErrorCode(`{"error":{"code":"unsupported_federation_schema"}}`))
}
