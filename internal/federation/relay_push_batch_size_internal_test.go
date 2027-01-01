package federation

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

// Measure the exact HTTP body bytes produced by Client.AcceptRelayDeliveries
// (via the generated oapi-codegen-dd runtime).
func wireRelayBatchSizeForTest(t *testing.T, batch db.RelayBatch) int {
	t.Helper()
	var gotLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		gotLen = len(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"through":1,"digest":"`+strings.Repeat("0", 64)+`"}`)
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(t.Context(), srv.URL, "test-token", clientpkg.Opts{AllowInsecure: true})
	require.NoError(t, err)
	_, err = client.AcceptRelayDeliveries(t.Context(), 1, batch)
	require.NoError(t, err)
	return gotLen
}

func testRelayArtifactPair(seq int64, payloadBytes int) (db.RelayEnvelope, embedding.EmbeddingArtifact) {
	digest := fmt.Sprintf("%064x", seq)
	artifact := embedding.EmbeddingArtifact{
		ArtifactIdentity: embedding.ArtifactIdentity{
			ProjectUID:        "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			IssueUID:          "01ARZ3NDEKTSV4RRFFQ69G5FAW",
			Provider:          "provider<a&b>",
			Model:             "model<x&y>\u2028\u2029",
			ModelRevision:     "rev>1&2",
			Normalization:     "l2",
			Preprocessing:     "default<>&",
			RecipeFingerprint: digest,
			InputType:         "document",
			InputHash:         digest,
			Dimensions:        4,
			Encoding:          "f32le",
		},
		Chunks: []embedding.ChunkArtifact{{
			Index:        0,
			InputHash:    digest,
			VectorDigest: digest,
			VectorBytes:  []byte(strings.Repeat("v", payloadBytes)),
		}},
		Digest: digest,
	}
	envelope := db.RelayEnvelope{
		Version:             db.RelayProtocolVersion,
		BindingUID:          "01ARZ3NDEKTSV4RRFFQ69G5FAX",
		ProjectUID:          artifact.ProjectUID,
		AuthorityUID:        "01ARZ3NDEKTSV4RRFFQ69G5FAY",
		SenderInstanceUID:   "01ARZ3NDEKTSV4RRFFQ69G5FAZ",
		ReceiverInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FB0",
		Epoch:               1,
		Sequence:            seq,
		Stream:              db.RelayStreamArtifact,
		Path:                []string{"01ARZ3NDEKTSV4RRFFQ69G5FAZ"},
		SourceUID:           digest,
		SourceHash:          digest,
		Body:                []byte(`{"digest":"` + digest + `"}`),
		Digest:              digest,
	}
	return envelope, artifact
}

func TestNextRelayArtifactPushBatchMatchesWireBytesAndSplits(t *testing.T) {
	env1, art1 := testRelayArtifactPair(1, 256)
	env2, art2 := testRelayArtifactPair(2, 256)
	env3, art3 := testRelayArtifactPair(3, 256)

	oneBatchSize := wireRelayBatchSizeForTest(t, db.RelayBatch{
		Stream:    db.RelayStreamArtifact,
		Envelopes: []db.RelayEnvelope{env1},
		Artifacts: []embedding.EmbeddingArtifact{art1},
	})
	twoBatchSize := wireRelayBatchSizeForTest(t, db.RelayBatch{
		Stream:    db.RelayStreamArtifact,
		Envelopes: []db.RelayEnvelope{env1, env2},
		Artifacts: []embedding.EmbeddingArtifact{art1, art2},
	})
	require.Greater(t, twoBatchSize, oneBatchSize)

	// Set the limit to twoBatchSize-1: the batch must cut after env1 and stay
	// strictly within the exact HTTP wire byte limit (including ,"artifacts":[]
	// and JSON v1 HTML escaping of <, >, &).
	t.Cleanup(SetRelayPushBatchBodyBytesForTest(twoBatchSize - 1))
	gotEnvs, gotArts, err := nextRelayArtifactPushBatch(
		[]db.RelayEnvelope{env1, env2, env3},
		[]embedding.EmbeddingArtifact{art1, art2, art3},
	)
	require.NoError(t, err)
	require.Len(t, gotEnvs, 1)
	require.Len(t, gotArts, 1)
	require.Equal(t, int64(1), gotEnvs[0].Sequence)
	require.Equal(t, art1.Digest, gotArts[0].Digest)
	actualSize := wireRelayBatchSizeForTest(t, db.RelayBatch{
		Stream:    db.RelayStreamArtifact,
		Envelopes: gotEnvs,
		Artifacts: gotArts,
	})
	require.LessOrEqual(t, actualSize, twoBatchSize-1)

	// Set the limit to exact twoBatchSize: both env1 and env2 fit to the byte.
	t.Cleanup(SetRelayPushBatchBodyBytesForTest(twoBatchSize))
	gotEnvs, gotArts, err = nextRelayArtifactPushBatch(
		[]db.RelayEnvelope{env1, env2, env3},
		[]embedding.EmbeddingArtifact{art1, art2, art3},
	)
	require.NoError(t, err)
	require.Len(t, gotEnvs, 2)
	require.Len(t, gotArts, 2)
	require.Equal(t, twoBatchSize, wireRelayBatchSizeForTest(t, db.RelayBatch{
		Stream:    db.RelayStreamArtifact,
		Envelopes: gotEnvs,
		Artifacts: gotArts,
	}))

	// Manifest-only accepted prefix (env1 has no missing artifact) followed by
	// an oversized missing artifact (env2 + art2): cut after env1 so env1 can
	// be acknowledged first, then env2 + art2 goes alone on the next pass.
	oversizedEnv, oversizedArt := testRelayArtifactPair(2, 4096)
	t.Cleanup(SetRelayPushBatchBodyBytesForTest(oneBatchSize))
	gotEnvs, gotArts, err = nextRelayArtifactPushBatch(
		[]db.RelayEnvelope{env1, oversizedEnv},
		[]embedding.EmbeddingArtifact{oversizedArt},
	)
	require.NoError(t, err)
	require.Len(t, gotEnvs, 1)
	require.Empty(t, gotArts)
	require.Equal(t, int64(1), gotEnvs[0].Sequence)

	// Once env2 is first in line, it goes alone even though it exceeds the limit.
	gotEnvs, gotArts, err = nextRelayArtifactPushBatch(
		[]db.RelayEnvelope{oversizedEnv, env3},
		[]embedding.EmbeddingArtifact{oversizedArt, art3},
	)
	require.NoError(t, err)
	require.Len(t, gotEnvs, 1)
	require.Len(t, gotArts, 1)
	require.Equal(t, oversizedArt.Digest, gotArts[0].Digest)
}
