package federation_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/jsonl"
)

const publicationTarget = "01K00000000000000000000006"

func clientPublicationEnvelope(t *testing.T) []byte {
	t.Helper()
	p := dbtest.PublicationFixture(t, publicationTarget)
	p.Digest = ""
	raw, err := jsonl.EncodeFederationPublication(p)
	require.NoError(t, err)
	return raw
}

// Neither same-origin nor cross-origin redirects may receive the frozen
// envelope or its account credential.
func TestPublicationClientRedirectsAndErrorMapping(t *testing.T) {
	for _, mode := range []string{"redirect-publication", "cross-origin", "success", "preflight", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			var posts, leaked atomic.Int32
			type requestObservation struct {
				authorization string
				body          []byte
				err           error
			}
			observations := make(chan requestObservation, 2)
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				leaked.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(other.Close)
			envelope := clientPublicationEnvelope(t)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/federation/publications":
					posts.Add(1)
					raw, readErr := io.ReadAll(r.Body)
					observations <- requestObservation{r.Header.Get("Authorization"), raw, readErr}
					if mode == "redirect-publication" {
						http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
						return
					}
					if mode == "cross-origin" {
						http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
						return
					}
					if mode == "conflict" {
						w.WriteHeader(409)
						_, _ = w.Write([]byte(`{"status":409,"error":{"code":"federation_publication_conflict","message":"private upstream diagnostic"}}`))
						return
					}
					if mode == "preflight" {
						_, _ = w.Write([]byte(`{"status":"ready","project_uid":"01K00000000000000000000001","project_name":"published-project","account":"publisher","visibility":"all","counts":{"issues":2,"comments":2,"events":2},"replayed":false}`))
						return
					}
					_, _ = w.Write([]byte(`{"status":"published","project_uid":"01K00000000000000000000001","project_id":42,"project_name":"published-project","account":"publisher","visibility":"all","counts":{"issues":2,"comments":2,"events":2},"replayed":false}`))
				default:
					leaked.Add(1)
					w.WriteHeader(500)
				}
			}))
			t.Cleanup(hub.Close)
			client, err := federation.NewHubClient(t.Context(), config.CatalogDaemonConfig{URL: hub.URL, Token: "account-fixture"})
			require.NoError(t, err)
			result, err := client.PublishFederationProject(t.Context(), envelope, mode == "preflight")
			if mode == "success" || mode == "preflight" {
				require.NoError(t, err)
				if mode == "preflight" {
					require.Zero(t, result.ProjectID)
				} else {
					require.Equal(t, int64(42), result.ProjectID)
				}
			} else {
				require.Error(t, err)
				if mode == "conflict" {
					var apiErr *api.APIError
					require.True(t, errors.As(err, &apiErr))
					require.Equal(t, "federation_publication_conflict", apiErr.Code)
				}
				require.NotContains(t, err.Error(), "private upstream diagnostic")
				require.NotContains(t, err.Error(), "account-fixture")
			}
			require.Zero(t, leaked.Load())
			require.EqualValues(t, 1, posts.Load())
			observation := <-observations
			require.NoError(t, observation.err)
			require.Equal(t, "Bearer account-fixture", observation.authorization)
			require.Contains(t, string(observation.body), string(envelope), "transmit exact frozen bytes")
			if mode == "redirect-publication" || mode == "cross-origin" {
				mode = "success"
				result, err := client.PublishFederationProject(t.Context(), envelope, false)
				require.NoError(t, err, "redirect refusal retains the original pinned origin")
				require.Equal(t, int64(42), result.ProjectID)
				require.Zero(t, leaked.Load())
			}
		})
	}
}

// Local validation rejects arbitrary malformed envelopes before network access.
func FuzzPublicationClientRejectsMalformed(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if _, err := jsonl.DecodeFederationPublication(raw); err == nil {
			t.Skip("accepted codec documents use the success contract")
		}
		client, err := federation.NewHubClient(t.Context(), config.CatalogDaemonConfig{URL: "http://127.0.0.1:1", Token: "fixture"})
		require.NoError(t, err)
		_, err = client.PublishFederationProject(t.Context(), raw, false)
		var apiErr *api.APIError
		require.True(t, errors.As(err, &apiErr))
		require.Contains(t, []string{"federation_publication_invalid", "federation_publication_too_large"}, apiErr.Code)
	})
}
