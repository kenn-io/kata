package githubsync

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/issuesync"
)

func TestHTTPFetcherRepositoryUsesRESTBaseAndDecodesRepository(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/repos/example-owner/example-repo", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		writeHTTPFetcherTestResponse(t, w, `{"node_id":"R_example","id":123456789012,"full_name":"example-owner/example-repo"}`)
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	repo, err := fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.NoError(t, err)

	assert.Equal(t, Repository{
		NodeID:   "R_example",
		ID:       123456789012,
		FullName: "example-owner/example-repo",
	}, repo)
}

func TestRESTPageProgressSurvivesResourceLabelChange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		writeHTTPFetcherTestResponse(t, w, `[{"id":101,"number":1}]`)
	}))
	defer server.Close()
	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})
	binding := Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}
	session, err := fetcher.ForBinding(t.Context(), binding)
	require.NoError(t, err)
	requestURL, err := fetcher.restEndpointURL(binding, issuesEndpoint(binding, nil))
	require.NoError(t, err)
	var counts []int
	ctx := withProgressReporter(t.Context(), func(phase string, count, total int) {
		assert.Equal(t, "issues", phase)
		assert.Zero(t, total)
		counts = append(counts, count)
	})
	issues, err := fetchRESTPagesWithClient[Issue](ctx, fetcher, session.(*httpFetcherBindingSession).client, binding, requestURL, "repository issue records", "issues")
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, []int{1}, counts)
}

func TestHTTPFetcherIssuesPaginatesAndEncodesSince(t *testing.T) {
	var server *httptest.Server
	var seenPages []string
	var counts []int
	ctx := withProgressReporter(t.Context(), func(phase string, count, total int) {
		assert.Zero(t, total)
		assert.Equal(t, "issues", phase)
		counts = append(counts, count)
	})
	since := time.Date(2026, 6, 22, 10, 30, 15, 0, time.UTC)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/repos/example-owner/example-repo/issues", r.URL.Path)
		seenPages = append(seenPages, r.URL.Query().Get("page"))

		switch r.URL.Query().Get("page") {
		case "":
			query := r.URL.Query()
			assert.Equal(t, "all", query.Get("state"))
			assert.Equal(t, "updated", query.Get("sort"))
			assert.Equal(t, "asc", query.Get("direction"))
			assert.Equal(t, "100", query.Get("per_page"))
			assert.Equal(t, since.Format(time.RFC3339), query.Get("since"))
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/example-owner/example-repo/issues?page=2>; rel="next"`, server.URL))
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case "2":
			assert.Equal(t, []int{1}, counts)
			writeHTTPFetcherTestResponse(t, w, `[{"id":102,"node_id":"I_second","number":2,"title":"second"}]`)
		default:
			t.Fatalf("unexpected issues page %q", r.URL.Query().Get("page"))
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	issues, err := fetcher.Issues(ctx, Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, &since)
	require.NoError(t, err)

	require.Len(t, issues, 2)
	assert.Equal(t, "I_first", issues[0].NodeID)
	assert.Equal(t, "I_second", issues[1].NodeID)
	assert.Equal(t, []string{"", "2"}, seenPages)
	assert.Equal(t, []int{1, 2}, counts)
}

func TestHTTPFetcherIssuesPaginationUsesOriginGuardWithCanonicalCase(t *testing.T) {
	tokenEnv := "EXAMPLE_" + "GITHUB_TOKEN"
	t.Setenv(tokenEnv, "env-token")
	var server *httptest.Server
	var seenPaths []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer env-token", r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.URL.Path)
		switch r.URL.Query().Get("page") {
		case "":
			assert.Equal(t, "/repos/example-owner/example-repo/issues", r.URL.Path)
			w.Header().Set("Link", `<https://api.github.com/repos/Example-Owner/Example-Repo/issues?page=2>; rel="next"`)
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case "2":
			assert.Equal(t, "/repos/Example-Owner/Example-Repo/issues", r.URL.Path)
			writeHTTPFetcherTestResponse(t, w, `[{"id":102,"node_id":"I_second","number":2,"title":"second"}]`)
		default:
			t.Fatalf("unexpected guarded pagination page %q", r.URL.Query().Get("page"))
		}
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client: &http.Client{
			Transport: &rewriteHostRoundTripper{
				target: serverURL,
				next:   server.Client().Transport,
			},
		},
		CredentialResolver: NewCredentialResolver(config.GitHubSyncConfig{TokenEnv: tokenEnv}, &fakeCommandRunner{}),
	})

	issues, err := fetcher.Issues(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, nil)
	require.NoError(t, err)

	require.Len(t, issues, 2)
	assert.Equal(t, []string{"/repos/example-owner/example-repo/issues", "/repos/Example-Owner/Example-Repo/issues"}, seenPaths)
}

func TestHTTPFetcherIssuesPaginationRewritesNumericRepositoryURLs(t *testing.T) {
	tokenEnv := "EXAMPLE_" + "GITHUB_TOKEN"
	t.Setenv(tokenEnv, "env-token")
	var server *httptest.Server
	var seenPaths []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer env-token", r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.URL.Path)
		switch r.URL.Query().Get("page") {
		case "":
			assert.Equal(t, "/repos/example-owner/example-repo/issues", r.URL.Path)
			w.Header().Set("Link", `<https://api.github.com/repositories/123456789012/issues?page=2>; rel="next"`)
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case "2":
			assert.Equal(t, "/repos/example-owner/example-repo/issues", r.URL.Path)
			writeHTTPFetcherTestResponse(t, w, `[{"id":102,"node_id":"I_second","number":2,"title":"second"}]`)
		default:
			t.Fatalf("unexpected numeric pagination page %q", r.URL.Query().Get("page"))
		}
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client: &http.Client{
			Transport: &rewriteHostRoundTripper{
				target: serverURL,
				next:   server.Client().Transport,
			},
		},
		CredentialResolver: NewCredentialResolver(config.GitHubSyncConfig{TokenEnv: tokenEnv}, &fakeCommandRunner{}),
	})

	issues, err := fetcher.Issues(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, nil)
	require.NoError(t, err)

	require.Len(t, issues, 2)
	assert.Equal(t, []string{"/repos/example-owner/example-repo/issues", "/repos/example-owner/example-repo/issues"}, seenPaths)
}

func TestCanonicalGitHubPageURL(t *testing.T) {
	githubBinding := Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}
	enterpriseBinding := Binding{Host: "github.example.com", Owner: "example-owner", Repo: "example-repo"}

	tests := []struct {
		name    string
		binding Binding
		raw     string
		want    string
	}{
		{
			name:    "rewrites numeric repositories path",
			binding: githubBinding,
			raw:     "https://api.github.com/repositories/123456789012/issues?page=2",
			want:    "https://api.github.com/repos/example-owner/example-repo/issues?page=2",
		},
		{
			name:    "rewrites enterprise numeric repositories path",
			binding: enterpriseBinding,
			raw:     "https://github.example.com/api/v3/repositories/42/issues/7/comments?page=3",
			want:    "https://github.example.com/api/v3/repos/example-owner/example-repo/issues/7/comments?page=3",
		},
		{
			name:    "leaves canonical repos path unchanged",
			binding: githubBinding,
			raw:     "https://api.github.com/repos/example-owner/example-repo/issues?page=2",
			want:    "https://api.github.com/repos/example-owner/example-repo/issues?page=2",
		},
		{
			name:    "leaves empty URL unchanged",
			binding: githubBinding,
			raw:     "",
			want:    "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := canonicalGitHubPageURL(tc.binding, tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHTTPFetcherCommentsPaginates(t *testing.T) {
	var server *httptest.Server
	var seenPages []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/repos/example-owner/example-repo/issues/42/comments", r.URL.Path)
		seenPages = append(seenPages, r.URL.Query().Get("page"))

		switch r.URL.Query().Get("page") {
		case "":
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/example-owner/example-repo/issues/42/comments?page=2>; rel="next"`, server.URL))
			writeHTTPFetcherTestResponse(t, w, `[{"id":201,"node_id":"C_first","body":"first"}]`)
		case "2":
			writeHTTPFetcherTestResponse(t, w, `[{"id":202,"node_id":"C_second","body":"second"}]`)
		default:
			t.Fatalf("unexpected comments page %q", r.URL.Query().Get("page"))
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	comments, err := fetcher.Comments(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, 42)
	require.NoError(t, err)

	require.Len(t, comments, 2)
	assert.Equal(t, "C_first", comments[0].NodeID)
	assert.Equal(t, "C_second", comments[1].NodeID)
	assert.Equal(t, []string{"", "2"}, seenPages)
}

func TestHTTPFetcherIssuesRetriesRetryableRESTStatus(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		attempts++
		switch attempts {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			writeHTTPFetcherTestResponse(t, w, `{"message":"secondary rate limit"}`)
		case 2:
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_retry","number":1,"title":"retry"}]`)
		default:
			t.Fatalf("unexpected REST retry attempt %d", attempts)
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	issues, err := fetcher.Issues(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, nil)
	require.NoError(t, err)

	require.Len(t, issues, 1)
	assert.Equal(t, "I_retry", issues[0].NodeID)
	assert.Equal(t, 2, attempts)
}

func TestHTTPFetcherRESTRetryTotalBudgetSpansPages(t *testing.T) {
	var server *httptest.Server
	var attempts int
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		attempts++
		switch attempts {
		case 1:
			assert.Empty(t, r.URL.Query().Get("page"))
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			writeHTTPFetcherTestResponse(t, w, `{"message":"rate limited first page"}`)
		case 2:
			assert.Empty(t, r.URL.Query().Get("page"))
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/example-owner/example-repo/issues?page=2>; rel="next"`, server.URL))
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case 3:
			assert.Equal(t, "2", r.URL.Query().Get("page"))
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			writeHTTPFetcherTestResponse(t, w, `{"message":"rate limited second page"}`)
		case 4:
			assert.Equal(t, "2", r.URL.Query().Get("page"))
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/example-owner/example-repo/issues?page=3>; rel="next"`, server.URL))
			writeHTTPFetcherTestResponse(t, w, `[{"id":102,"node_id":"I_second","number":2,"title":"second"}]`)
		case 5:
			assert.Equal(t, "3", r.URL.Query().Get("page"))
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			writeHTTPFetcherTestResponse(t, w, `{"message":"rate limited third page"}`)
		default:
			t.Fatalf("unexpected REST retry budget attempt %d", attempts)
		}
	}))
	defer server.Close()

	var sleeps []time.Duration
	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})
	now := time.Now()
	fetcher.graphQLNow = func() time.Time { return now }
	fetcher.graphQLSleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		sleeps = append(sleeps, d)
		return nil
	}

	_, err := fetcher.Issues(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, nil)
	require.Error(t, err)

	assert.Equal(t, 5, attempts)
	assert.Equal(t, []time.Duration{30 * time.Second, 30 * time.Second}, sleeps)
	assert.Contains(t, err.Error(), "exceeds max total sleep")
}

func TestHTTPFetcherEnterpriseURLDerivation(t *testing.T) {
	allowGitHubEnterpriseHost(t, "github.example")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v3/repos/example-owner/example-repo", r.URL.Path)
		writeHTTPFetcherTestResponse(t, w, `{"node_id":"R_enterprise","id":987654321,"full_name":"example-owner/example-repo"}`)
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	rewrite := &rewriteHostRoundTripper{
		target: serverURL,
		next:   server.Client().Transport,
	}

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client: &http.Client{
			Transport: rewrite,
		},
		CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"),
	})

	repo, err := fetcher.Repository(t.Context(), "github.example", "example-owner", "example-repo")
	require.NoError(t, err)

	assert.Equal(t, "R_enterprise", repo.NodeID)
	require.Len(t, rewrite.seen, 1)
	assert.Equal(t, "https", rewrite.seen[0].Scheme)
	assert.Equal(t, "github.example", rewrite.seen[0].Host)
	assert.Equal(t, "/api/v3/repos/example-owner/example-repo", rewrite.seen[0].Path)
}

func TestHTTPFetcherAuthorizationDoesNotReachRedirectHost(t *testing.T) {
	var redirectAuthorization string
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectAuthorization = r.Header.Get("Authorization")
		writeHTTPFetcherTestResponse(t, w, `{"node_id":"R_redirected"}`)
	}))
	defer redirectTarget.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		http.Redirect(w, r, redirectTarget.URL+"/repos/example-owner/example-repo", http.StatusFound)
	}))
	defer origin.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              origin.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: origin.URL,
	})

	_, err := fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.Error(t, err)

	assert.Contains(t, err.Error(), "GitHub repository")
	assert.Contains(t, err.Error(), "302 Found")
	assert.Empty(t, redirectAuthorization)
}

func TestHTTPFetcherNon2xxErrorIncludesStatusAndRedactedBody(t *testing.T) {
	token := "g" + "hp_" + "exampleSecretMaterial"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		w.WriteHeader(http.StatusForbidden)
		writeHTTPFetcherTestResponse(t, w, fmt.Sprintf(`{"message":"bad token %s"}`, token))
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	_, err := fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.Error(t, err)

	assert.Contains(t, err.Error(), "403 Forbidden")
	assert.Contains(t, err.Error(), "[redacted]")
	assert.NotContains(t, err.Error(), token)
}

func TestHTTPFetcherDecodeErrorNamesGitHubResource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		writeHTTPFetcherTestResponse(t, w, `{"node_id":`)
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  newStaticHTTPFetcherTestResolver("test-token"),
		RESTBaseURLOverride: server.URL,
	})

	_, err := fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.Error(t, err)

	assert.Contains(t, err.Error(), "decode GitHub repository")
}

func TestHTTPFetcherBindingSessionReusesCredentialTransport(t *testing.T) {
	resolver := &countingHTTPFetcherTestResolver{token: "test-token"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/repos/example-owner/example-repo":
			writeHTTPFetcherTestResponse(t, w, `{"node_id":"R_example","id":123456789012,"full_name":"example-owner/example-repo"}`)
		case "/repos/example-owner/example-repo/issues":
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case "/repos/example-owner/example-repo/issues/1/comments":
			writeHTTPFetcherTestResponse(t, w, `[{"id":201,"node_id":"C_first","body":"first"}]`)
		case "/graphql":
			writeHTTPFetcherTestResponse(t, w, `{
				"data": {
					"repository": {
						"issues": {
							"pageInfo": {"hasNextPage": false, "endCursor": null},
							"nodes": [
								{"number": 1, "fullDatabaseId": "101", "parent": null}
							]
						}
					}
				}
			}`)
		default:
			t.Fatalf("unexpected session request path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  resolver,
		RESTBaseURLOverride: server.URL,
		GraphQLURLOverride:  server.URL + "/graphql",
	})
	session, err := fetcher.ForBinding(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	})
	require.NoError(t, err)

	_, err = session.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.NoError(t, err)
	_, err = session.Issues(t.Context(), Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, nil)
	require.NoError(t, err)
	_, err = session.Comments(t.Context(), Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, 1)
	require.NoError(t, err)
	_, err = session.ParentData(t.Context(), Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, ParentRequest{})
	require.NoError(t, err)

	assert.Equal(t, 1, resolver.calls)
}

func TestHTTPFetcherUnboundReadsResolveCredentialsOncePerCall(t *testing.T) {
	resolver := &countingHTTPFetcherTestResolver{token: "test-token"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/repos/example-owner/example-repo":
			writeHTTPFetcherTestResponse(t, w, `{"node_id":"R_example","id":123456789012,"full_name":"example-owner/example-repo"}`)
		case "/repos/example-owner/example-repo/issues":
			writeHTTPFetcherTestResponse(t, w, `[{"id":101,"node_id":"I_first","number":1,"title":"first"}]`)
		case "/repos/example-owner/example-repo/issues/1/comments":
			writeHTTPFetcherTestResponse(t, w, `[{"id":201,"node_id":"C_first","body":"first"}]`)
		case "/graphql":
			writeHTTPFetcherTestResponse(t, w, `{
				"data": {
					"repository": {
						"issues": {
							"pageInfo": {"hasNextPage": false, "endCursor": null},
							"nodes": [
								{"number": 1, "fullDatabaseId": "101", "parent": null}
							]
						}
					}
				}
			}`)
		default:
			t.Fatalf("unexpected unbound request path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              server.Client(),
		CredentialResolver:  resolver,
		RESTBaseURLOverride: server.URL,
		GraphQLURLOverride:  server.URL + "/graphql",
	})
	binding := Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}

	_, err := fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
	require.NoError(t, err)
	_, err = fetcher.Issues(t.Context(), binding, nil)
	require.NoError(t, err)
	_, err = fetcher.Comments(t.Context(), binding, 1)
	require.NoError(t, err)
	data, err := fetcher.ParentData(t.Context(), binding, ParentRequest{})
	require.NoError(t, err)

	assert.Equal(t, ParentScanComplete, data.Scan)
	assert.Equal(t, 4, resolver.calls)
}

func TestHTTPFetcherCommentsRejectsNonPositiveIssueNumberWithoutResolvingCredentials(t *testing.T) {
	resolver := &countingHTTPFetcherTestResolver{token: "test-token"}
	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:              http.DefaultClient,
		CredentialResolver:  resolver,
		RESTBaseURLOverride: "https://api.github.example",
	})

	_, err := fetcher.Comments(t.Context(), Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	}, 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub issue number must be positive")
	assert.Equal(t, 0, resolver.calls)
}

func assertHTTPFetcherHeaders(t testing.TB, r *http.Request) {
	t.Helper()
	assert.Equal(t, "application/vnd.github+json", r.Header.Get("Accept"))
	assert.Equal(t, "2022-11-28", r.Header.Get("X-GitHub-Api-Version"))
}

func writeHTTPFetcherTestResponse(t testing.TB, w http.ResponseWriter, body string) {
	t.Helper()
	_, err := fmt.Fprint(w, body)
	require.NoError(t, err)
}

type staticHTTPFetcherTestResolver struct {
	token string
}

func newStaticHTTPFetcherTestResolver(token string) staticHTTPFetcherTestResolver {
	return staticHTTPFetcherTestResolver{token: token}
}

func (r staticHTTPFetcherTestResolver) Transport(_ context.Context, _ Binding, base http.RoundTripper) (http.RoundTripper, error) {
	return staticHTTPFetcherBearerTransport{token: r.token, next: base}, nil
}

type countingHTTPFetcherTestResolver struct {
	token string
	calls int
}

func (r *countingHTTPFetcherTestResolver) Transport(_ context.Context, _ Binding, base http.RoundTripper) (http.RoundTripper, error) {
	r.calls++
	return staticHTTPFetcherBearerTransport{token: r.token, next: base}, nil
}

type staticHTTPFetcherBearerTransport struct {
	token string
	next  http.RoundTripper
}

func (t staticHTTPFetcherBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return nextRoundTripper(t.next).RoundTrip(clone)
}

type rewriteHostRoundTripper struct {
	target *url.URL
	next   http.RoundTripper
	seen   []url.URL
}

func (t *rewriteHostRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	t.seen = append(t.seen, *req.URL)
	clone := req.Clone(req.Context())
	rewritten := *clone.URL
	rewritten.Scheme = t.target.Scheme
	rewritten.Host = t.target.Host
	clone.URL = &rewritten
	return nextRoundTripper(t.next).RoundTrip(clone)
}

func TestHTTPFetcherRESTAndGraphQLTypedStatusErrors(t *testing.T) {
	for _, tc := range []struct {
		limited    bool
		retryAfter string
	}{{}, {limited: true}, {limited: true, retryAfter: "31"}} {
		for _, graphql := range []bool{false, true} {
			t.Run(fmt.Sprintf("limited=%t/graphql=%t/retryAfter=%s", tc.limited, graphql, tc.retryAfter), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.limited {
						w.Header().Set("X-RateLimit-Remaining", "0")
					}
					w.Header().Set("Retry-After", tc.retryAfter)
					w.WriteHeader(http.StatusForbidden)
					if tc.limited {
						_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
					}
				}))
				t.Cleanup(server.Close)
				fetcher := NewHTTPFetcher(HTTPFetcherConfig{
					Client: server.Client(), RESTBaseURLOverride: server.URL, GraphQLURLOverride: server.URL,
					CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"),
				})
				// The retries before the final error wait for real seconds otherwise.
				fetcher.graphQLSleep = func(context.Context, time.Duration) error { return nil }
				var err error
				if graphql {
					_, err = fetcher.ParentData(t.Context(), Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, ParentRequest{})
				} else {
					_, err = fetcher.Repository(t.Context(), "github.com", "example-owner", "example-repo")
				}
				var status *issuesync.StatusError
				require.ErrorAs(t, err, &status)
				require.Equal(t, http.StatusForbidden, status.HTTPStatus)
				require.Equal(t, tc.limited, status.RateLimited)
				if tc.retryAfter != "" {
					require.ErrorIs(t, err, errGitHubRetrySingleSleepExceeded)
				}
			})
		}
	}
}

func TestHTTPFetcherRepositoryComments(t *testing.T) {
	since := time.Date(2026, 6, 22, 10, 30, 15, 0, time.UTC)
	var server *httptest.Server
	var counts []int
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertHTTPFetcherHeaders(t, r)
		assert.Equal(t, "/repos/example-owner/example-repo/issues/comments", r.URL.Path)
		if r.URL.Query().Get("page") == "" {
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			assert.Equal(t, "created", r.URL.Query().Get("sort"))
			assert.Equal(t, "asc", r.URL.Query().Get("direction"))
			assert.Equal(t, since.Format(time.RFC3339), r.URL.Query().Get("since"))
			w.Header().Set("Link", `<https://api.github.com/repositories/101/issues/comments?page=2>; rel="next"`)
			writeHTTPFetcherTestResponse(t, w, `[{"id":1,"issue_url":"https://api.github.com/repos/example-owner/example-repo/issues/7"},{"id":2,"issue_url":"https://api.github.com/repos/example-owner/example-repo/issues/8"}]`)
		} else {
			assert.Equal(t, []int{2}, counts)
			writeHTTPFetcherTestResponse(t, w, `[{"id":3,"issue_url":"https://api.github.com/repos/example-owner/example-repo/issues/7"}]`)
		}
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	fetcher := NewHTTPFetcher(HTTPFetcherConfig{
		Client:             &http.Client{Transport: &rewriteHostRoundTripper{target: serverURL, next: server.Client().Transport}},
		CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"), RESTBaseURLOverride: server.URL,
	})
	ctx := withProgressReporter(t.Context(), func(phase string, count, total int) {
		assert.Equal(t, "comments", phase)
		assert.Zero(t, total)
		counts = append(counts, count)
	})
	comments, complete, err := fetcher.RepositoryComments(ctx, Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, &since)
	require.NoError(t, err)
	assert.True(t, complete)
	require.Len(t, comments[7], 2)
	assert.Equal(t, int64(1), comments[7][0].ID)
	assert.Equal(t, int64(3), comments[7][1].ID)
	require.Len(t, comments[8], 1)
	assert.Equal(t, int64(2), comments[8][0].ID)
	assert.Equal(t, []int{2, 3}, counts)
}

func TestHTTPFetcherRepositoryCommentsCompletenessAndMalformedURL(t *testing.T) {
	t.Run("completeness", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			rows     int
			complete bool
		}{
			{"empty", 0, true},
			{"full last page", 100, true},
			{"two full pages", 200, true},
			{"below feed limit", 29999, true},
			{"feed limit", 30000, false},
			{"above feed limit", 30001, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Empty(t, r.URL.Query().Get("since"))
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					if page == 0 {
						page = 1
					}
					start := (page - 1) * 100
					end := min(start+100, tc.rows)
					if end < tc.rows {
						w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=%d>; rel="next"`, r.Host, r.URL.Path, page+1))
					}
					rows := make([]map[string]any, end-start)
					for i := range rows {
						rows[i] = map[string]any{"id": start + i + 1, "issue_url": "https://api.github.com/repos/example-owner/example-repo/issues/1"}
					}
					require.NoError(t, json.MarshalWrite(w, rows))
				}))
				defer server.Close()
				fetcher := NewHTTPFetcher(HTTPFetcherConfig{Client: server.Client(), CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"), RESTBaseURLOverride: server.URL})
				comments, complete, err := fetcher.RepositoryComments(t.Context(), Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.complete, complete)
				assert.Len(t, comments[1], tc.rows)
			})
		}
	})
	t.Run("issue_url", func(t *testing.T) {
		for _, tc := range []struct {
			name, host, issueURL string
			number               int
		}{
			{"github", "github.com", "https://api.github.com/repos/example-owner/example-repo/issues/7", 7},
			{"GHES", "github.example.com", "https://github.example.com/api/v3/repos/example-owner/example-repo/issues/8", 8},
			{"malformed", "github.com", "bogus", 0},
			{"zero", "github.com", "https://api.github.com/repos/example-owner/example-repo/issues/0", 0},
			{"wrong resource", "github.com", "https://api.github.com/repos/example-owner/example-repo/pulls/1", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.host != "github.com" {
					allowGitHubEnterpriseHost(t, tc.host)
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Empty(t, r.URL.Query().Get("since"))
					require.NoError(t, json.MarshalWrite(w, []map[string]any{{"id": 17, "issue_url": tc.issueURL}}))
				}))
				defer server.Close()
				fetcher := NewHTTPFetcher(HTTPFetcherConfig{Client: server.Client(), CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"), RESTBaseURLOverride: server.URL})
				comments, complete, err := fetcher.RepositoryComments(t.Context(), Binding{Host: tc.host, Owner: "example-owner", Repo: "example-repo"}, nil)
				if tc.number == 0 {
					require.ErrorContains(t, err, "issue_url")
					return
				}
				require.NoError(t, err)
				assert.True(t, complete)
				require.Len(t, comments[tc.number], 1)
				assert.Equal(t, int64(17), comments[tc.number][0].ID)
			})
		}
	})
}

func TestLongNonEnglishGitHubErrorStaysReadable(t *testing.T) {
	// The body limit lands inside a character.
	resp := &http.Response{Status: "403 Forbidden", StatusCode: http.StatusForbidden, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader("a" + strings.Repeat("界", 4000)))}

	statusErr, _, err := gitHubHTTPStatusError("GitHub issues", resp)

	require.NoError(t, err)
	assert.True(t, utf8.ValidString(statusErr.Error()))
}

type silentTransport struct{ requests int }

func (s *silentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.requests++
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// Projects sync one after another, so a request that never gets an answer must
// end or it stops every other GitHub project.
func TestHTTPFetcherEndsRequestsWithoutAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &silentTransport{}
		fetcher := NewHTTPFetcher(HTTPFetcherConfig{
			Client: &http.Client{Transport: transport}, CredentialResolver: newStaticHTTPFetcherTestResolver("example-token"),
		})

		_, err := fetcher.Issues(t.Context(), Binding{Host: "github.com", Owner: "example-org", Repo: "example-repo"}, nil)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, gitHubMaxRetryAttempts, transport.requests)
	})
}

// The import claim expires without signs of life, and one issue or one event
// feed can need many pages.
func TestHTTPFetcherReportsActivityForEveryPage(t *testing.T) {
	const pages = 3
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if raw := r.URL.Query().Get("page"); raw != "" {
			page, _ = strconv.Atoi(raw)
		}
		if page < pages {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d>; rel="next"`, server.URL, r.URL.Path, page+1))
		}
		writeHTTPFetcherTestResponse(t, w, `[]`)
	}))
	defer server.Close()
	fetcher := NewHTTPFetcher(HTTPFetcherConfig{Client: server.Client(), CredentialResolver: newStaticHTTPFetcherTestResolver("test-token"), RESTBaseURLOverride: server.URL})
	binding := Binding{Host: "github.com", Owner: "example-owner", Repo: "example-repo"}
	for _, tc := range []struct {
		name string
		read func(context.Context) error
	}{
		{"comments of one issue", func(ctx context.Context) error {
			_, err := fetcher.Comments(ctx, binding, 42)
			return err
		}},
		{"parent events", func(ctx context.Context) error {
			_, _, err := fetcher.parentEventChildren(ctx, server.Client(), binding, time.Now(), &gitHubRetryBudget{})
			return err
		}},
		{"children of one issue", func(ctx context.Context) error {
			_, err := fetcher.sameRepositorySubIssues(ctx, server.Client(), binding, []int{42})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signs := 0
			ctx := issuesync.WithProgressReporter(t.Context(), func(phase string, _, _ int) {
				require.Empty(t, phase, "displayed counts stay unchanged")
				signs++
			})
			require.NoError(t, tc.read(ctx))
			require.Equal(t, pages, signs)
		})
	}
}
