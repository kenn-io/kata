package kata_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/web"
	"go.kenn.io/kata/webui"
	"golang.org/x/net/html"
)

func TestServiceMountedIconLinks(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte(`<link rel="icon" href="./favicon.ico"><link rel="icon" href="./icon.svg"><link rel="apple-touch-icon" href="./apple-touch-icon.png">`)}}
	for name, source := range map[string]string{"favicon.ico": "assets/icons/favicon.ico", "icon.svg": "docs/website/favicon.svg", "apple-touch-icon.png": "assets/icons/apple-touch-icon.png"} {
		data, err := os.ReadFile(source) //nolint:gosec // Paths are fixed repository fixtures.
		require.NoError(t, err)
		files[name] = &fstest.MapFile{Data: data}
	}
	ui, err := web.NewHandler(files)
	require.NoError(t, err)
	service, err := kata.New(t.Context(), kata.Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: kata.AuthConfig{TrustCallerAuthentication: true}, WebHandler: ui})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	handler, err := service.HandlerAt("/tools/tasks")
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	page, err := url.Parse(server.URL + "/tools/tasks/")
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, page.String(), nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/html")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	document, err := html.Parse(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	var links []string
	var visit func(*html.Node)
	visit = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "link" {
			for _, attribute := range node.Attr {
				if attribute.Key == "href" {
					links = append(links, attribute.Val)
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(document)
	require.Len(t, links, 3)
	for _, link := range links {
		reference, err := url.Parse(link)
		require.NoError(t, err)
		file, ok := files[strings.TrimPrefix(reference.Path, "./")]
		require.True(t, ok)
		target := page.ResolveReference(reference)
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, err := http.NewRequestWithContext(t.Context(), method, target.String(), nil)
			require.NoError(t, err)
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode)
			if method == http.MethodGet {
				require.Equal(t, file.Data, body)
			} else {
				require.Empty(t, body)
			}
		}
	}
}

func TestServiceDocbankAttachments(t *testing.T) {
	vault := docbanktest.New(t)
	service, err := kata.New(t.Context(), kata.Config{
		DSN:     filepath.Join(t.TempDir(), "service.db"),
		Auth:    kata.AuthConfig{TrustCallerAuthentication: true},
		Docbank: kata.DocbankConfig{URL: vault.Server.URL, APIKey: "test-key", Folder: "/embedded"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	project := createProject(t, server.URL, "example-project")
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues", server.URL, project.Project.ID), strings.NewReader(`{"title":"Attach files","actor":"user-a"}`))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var issue struct {
		Issue struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&issue))
	require.NoError(t, resp.Body.Close())
	req, reqErr = http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/attachments?name=file.txt&actor=user-a", server.URL, project.Project.ID, issue.Issue.UID), strings.NewReader("ok"))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
}

func TestServiceMountRunAndClose(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "service.db")
	service, err := kata.New(t.Context(), kata.Config{
		DSN:  dsn,
		Auth: kata.AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)

	server := httptest.NewServer(service.Handler())
	project := createProject(t, server.URL, "example-project")
	assert.Equal(t, "example-project", project.Project.Name)
	assert.True(t, project.Created)

	runCtx, cancelRun := context.WithCancel(t.Context())
	runDone := make(chan error, 1)
	go func() { runDone <- service.Run(runCtx) }()
	select {
	case err := <-runDone:
		require.Failf(t, "Run returned before cancellation", "error: %v", err)
	default:
	}
	cancelRun()
	select {
	case err := <-runDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		require.Fail(t, "Run did not stop after cancellation")
	}

	server.Close()
	require.NoError(t, service.Close())
	require.NoError(t, service.Close())

	reopened, err := kata.New(t.Context(), kata.Config{
		DSN:  dsn,
		Auth: kata.AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	reopenedServer := httptest.NewServer(reopened.Handler())
	t.Cleanup(reopenedServer.Close)
	projects := listProjects(t, reopenedServer.URL)
	require.Len(t, projects.Projects, 1)
	assert.Equal(t, "example-project", projects.Projects[0].Name)
}

func TestServiceHandlerAtMountsAPIAndBrowserApplication(t *testing.T) {
	webHandler, err := webui.NewEmbeddedHandler()
	require.NoError(t, err)
	service, err := kata.New(t.Context(), kata.Config{
		DSN:        filepath.Join(t.TempDir(), "service.db"),
		Auth:       kata.AuthConfig{TrustCallerAuthentication: true},
		WebHandler: webHandler,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	handler, err := service.HandlerAt("/tools/tasks")
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	request, err := http.NewRequestWithContext(t.Context(),
		http.MethodGet, server.URL+"/tools/tasks?view=today&label=ready", nil,
	)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/html")
	redirect, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = redirect.Body.Close() }()
	assert.Equal(t,
		server.URL+"/tools/tasks/?view=today&label=ready",
		redirect.Request.URL.String(),
	)
	assert.Equal(t, http.StatusOK, redirect.StatusCode)
	body, err := io.ReadAll(redirect.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "Kata UI assets are not built")

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/tools/tasks/api/v1/health", nil)
	require.NoError(t, reqErr)
	health, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = health.Body.Close() }()
	assert.Equal(t, http.StatusOK, health.StatusCode)

	req, reqErr = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/health", nil)
	require.NoError(t, reqErr)
	outside, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = outside.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, outside.StatusCode)
}

func TestServiceHandlerAtRejectsInvalidMountPaths(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: kata.AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	for _, mountPath := range []string{
		"", "/", "relative", "/trailing/", "/not/../clean", "/api", "/api/v1",
	} {
		t.Run(strings.ReplaceAll(mountPath, "/", "_"), func(t *testing.T) {
			handler, err := service.HandlerAt(mountPath)
			assert.Nil(t, handler)
			assert.ErrorContains(t, err, "mount path")
		})
	}
}

func TestServiceHandlerAtRejectsSiblingPathBeforeCallingService(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: kata.AuthConfig{TrustCallerAuthentication: true},
	})
	require.NoError(t, err)
	handler, err := service.HandlerAt("/tools/tasks")
	require.NoError(t, err)
	require.NoError(t, service.Close())

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/tools/tasks-other", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusNotFound, response.Code)
}

func TestNewRejectsMissingDSN(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{})

	assert.Nil(t, service)
	assert.EqualError(t, err, "kata: storage DSN is required")
}

func TestNewRejectsMissingAuthenticationPolicy(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN: filepath.Join(t.TempDir(), "service.db"),
	})

	assert.Nil(t, service)
	assert.EqualError(t, err, "kata: auth token is required unless caller authentication is explicitly trusted")
}

func TestNewRejectsInvalidDefaultTimezone(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN:             filepath.Join(t.TempDir(), "service.db"),
		DefaultTimezone: "Not/AZone",
		Auth:            kata.AuthConfig{TrustCallerAuthentication: true},
	})

	assert.Nil(t, service)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `default timezone "Not/AZone" is not a valid IANA timezone`)
}

func TestNewRejectsAmbiguousAuthenticationPolicy(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN: filepath.Join(t.TempDir(), "service.db"),
		Auth: kata.AuthConfig{
			Token:                     "service-token",
			TrustCallerAuthentication: true,
		},
	})

	assert.Nil(t, service)
	assert.EqualError(t, err,
		"kata: auth token, trusted caller authentication, and host access are mutually exclusive")
}

func TestServiceBearerAuthentication(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: kata.AuthConfig{Token: "service-token"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/projects", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)

	authorized, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/projects", nil)
	require.NoError(t, err)
	authorized.Header.Set("Authorization", "Bearer service-token")
	authorizedResponse, err := http.DefaultClient.Do(authorized)
	require.NoError(t, err)
	defer func() { _ = authorizedResponse.Body.Close() }()
	assert.Equal(t, http.StatusOK, authorizedResponse.StatusCode)
}

type projectResponse struct {
	Project struct {
		ID   int64  `json:"id"`
		UID  string `json:"uid"`
		Name string `json:"name"`
	} `json:"project"`
	Created bool `json:"created"`
}

func createProject(t *testing.T, baseURL, name string) projectResponse {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": name, "actor": "user-a"})
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/v1/projects", bytes.NewReader(body))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out projectResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out
}

type projectsResponse struct {
	Projects []struct {
		Name string `json:"name"`
	} `json:"projects"`
}

func listProjects(t *testing.T, baseURL string) projectsResponse {
	t.Helper()
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/projects", nil)
	require.NoError(t, reqErr)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out projectsResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out
}

func TestServiceRejectsInvalidEmbeddingConfig(t *testing.T) {
	for _, tc := range []struct {
		name       string
		embeddings kata.EmbeddingsConfig
		want       string
	}{
		{"partial", kata.EmbeddingsConfig{BaseURL: "http://127.0.0.1:1234"}, "kata: embeddings:"},
		{"off with partial provider", kata.EmbeddingsConfig{Off: true, BaseURL: "http://127.0.0.1:1234"}, "kata: embeddings:"},
		{"sqlite", kata.EmbeddingsConfig{BaseURL: "http://127.0.0.1:1234", Model: "test", Dims: 2}, "embeddings require Postgres"},
		{"local default width", kata.EmbeddingsConfig{Local: true, Dims: 384}, "embeddings require Postgres"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "service.db")
			service, err := kata.New(t.Context(), kata.Config{DSN: path, Auth: kata.AuthConfig{TrustCallerAuthentication: true}, Embeddings: tc.embeddings})
			require.Nil(t, service)
			require.ErrorContains(t, err, tc.want)
			_, err = os.Stat(path)
			require.True(t, os.IsNotExist(err), "database should not be created")
		})
	}
	t.Run("invalid batch budget", func(t *testing.T) {
		service, err := kata.New(t.Context(), kata.Config{
			DSN: "postgres://kata@127.0.0.1:1/kata?sslmode=disable", Auth: kata.AuthConfig{TrustCallerAuthentication: true},
			Embeddings: kata.EmbeddingsConfig{BaseURL: "http://127.0.0.1:1234", Model: "test", Dims: 2, MaxBatchTokens: 100},
		})
		if service != nil {
			require.NoError(t, service.Close())
		}
		require.ErrorContains(t, err, "embedding batching")
	})
}

func TestServiceSemanticSearchWithoutEmbeddings(t *testing.T) {
	service, err := kata.New(t.Context(), kata.Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: kata.AuthConfig{TrustCallerAuthentication: true}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	project := createProject(t, server.URL, "example-project")
	status, _, body := searchTitles(t.Context(), server, project.Project.ID, "search", "semantic")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, "embeddings are not configured")
}

type accessFunc func(context.Context, kata.AccessRequest) (kata.AccessDecision, error)

func (f accessFunc) Authorize(ctx context.Context, request kata.AccessRequest) (kata.AccessDecision, error) {
	return f(ctx, request)
}

func TestServiceCloseAnswersInFlightRequestWithShuttingDown(t *testing.T) {
	entered := make(chan struct{})
	service, err := kata.New(t.Context(), kata.Config{
		DSN: filepath.Join(t.TempDir(), "service.db"),
		Access: accessFunc(func(ctx context.Context, _ kata.AccessRequest) (kata.AccessDecision, error) {
			close(entered)
			<-ctx.Done()
			return kata.AccessDecision{}, ctx.Err()
		}),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	request = request.WithContext(kata.WithPrincipal(request.Context(), kata.Principal{Subject: "user-123", Actor: "Example User"}))
	response, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		service.Handler().ServeHTTP(response, request)
	}()

	<-entered
	require.NoError(t, service.Close())
	<-done
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"shutting_down"`)
}
