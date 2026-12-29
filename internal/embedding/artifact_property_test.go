//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package embedding

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Exact portable float32 bits survive round trips across finite input values,
// including negative zero; changing any vector bytes invalidates the digest.
func TestEmbeddingArtifactFiniteRoundTrips(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		sign := hegel.Draw(ht, hegel.Integers[uint32](0, 1))
		exponent := hegel.Draw(ht, hegel.Integers[uint32](0, 254))
		mantissa := hegel.Draw(ht, hegel.Integers[uint32](0, 0x7fffff))
		dimensions := hegel.Draw(ht, hegel.Integers(1, 32768))
		for _, bits := range []uint32{sign<<31 | exponent<<23 | mantissa, 0, 1 << 31, 1, 0x007fffff, 0x00800000, 0x7f7fffff, 0xff7fffff} {
			x := math.Float32frombits(bits)
			identity := artifactTestIdentity()
			identity.Dimensions = dimensions
			identity.Normalization = "none"
			values := make([]float32, dimensions)
			for i := range values {
				values[i] = 1
			}
			values[0] = x
			artifact, err := NewArtifact(identity, "Input", [][]float32{values})
			require.NoError(ht, err)
			require.NoError(ht, ValidateArtifact(artifact, "Input", strings.Repeat("a", 64)))
			require.Equal(ht, math.Float32bits(x), binary.LittleEndian.Uint32(artifact.Chunks[0].VectorBytes))
			artifact.Chunks[0].VectorBytes[0] ^= 1
			require.Error(ht, ValidateArtifact(artifact, "Input", strings.Repeat("a", 64)))
		}
	})
}
