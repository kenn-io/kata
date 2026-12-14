package daemon

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/hooks"
)

func TestEveryRegisteredOperationHasHostPolicy(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(func() { _ = srv.Close() })

	registered := make(map[string]struct{})
	for _, pathItem := range srv.API().OpenAPI().Paths {
		operations := []*huma.Operation{
			pathItem.Get, pathItem.Put, pathItem.Post, pathItem.Delete,
			pathItem.Options, pathItem.Head, pathItem.Patch, pathItem.Trace,
		}
		for _, operation := range operations {
			if operation == nil {
				continue
			}
			policy, ok := hostOperationPolicy(operation.OperationID)
			if !ok {
				t.Errorf("operation %q has no host policy", operation.OperationID)
				continue
			}
			if policy.Kind == "" || policy.Capability == "" {
				t.Errorf("operation %q has incomplete host policy: %+v", operation.OperationID, policy)
			}
			registered[operation.OperationID] = struct{}{}
		}
	}
	registered["openAPI"] = struct{}{}

	var stale []string
	for operationID := range hostOperationPolicies() {
		if _, ok := registered[operationID]; !ok {
			stale = append(stale, operationID)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("host policies reference unregistered operations: %v", stale)
	}
}

// TestServerConfig_NilHooks_FillsNoop verifies NewServer substitutes a
// hooks.NewNoop() Sink when ServerConfig.Hooks is nil so handler tests
// that don't wire a dispatcher can still trigger mutations safely.
func TestServerConfig_NilHooks_FillsNoop(t *testing.T) {
	cfg := ServerConfig{Hooks: nil}
	srv := NewServer(cfg)
	t.Cleanup(func() { _ = srv.Close() })
	if srv.cfg.Hooks == nil {
		t.Fatal("Hooks should default to NewNoop, not stay nil")
	}
	if _, ok := srv.cfg.Hooks.(*hooks.Dispatcher); ok {
		t.Fatal("default Hooks should be Noop, not Dispatcher")
	}
}

func TestNewServerClonesFederationCatalog(t *testing.T) {
	catalog := []config.CatalogDaemonConfig{{Name: "primary-hub", URL: "https://hub.example"}}
	srv := NewServer(ServerConfig{FederationCatalog: catalog})
	t.Cleanup(func() { _ = srv.Close() })

	catalog[0].URL = "https://changed.example"
	catalog = append(catalog, config.CatalogDaemonConfig{Name: "another-hub"})
	if len(catalog) != 2 {
		t.Fatalf("caller-owned catalog append failed: %+v", catalog)
	}

	if got := srv.cfg.FederationCatalog; len(got) != 1 || got[0].URL != "https://hub.example" {
		t.Fatalf("server catalog changed through caller-owned slice: %+v", got)
	}
}

func TestFederationRebindHostPolicyIsRestrictedMutation(t *testing.T) {
	policy, ok := hostOperationPolicy("rebindFederationReplica")
	if !ok {
		t.Fatal("rebindFederationReplica has no host operation policy")
	}
	if !policy.Mutation || !policy.restricted || policy.Kind != hostOperationFederationAdministration {
		t.Fatalf("unexpected rebind host policy: %+v", policy)
	}
}

func TestGetIssueMetadataHostPolicyIsTaskRead(t *testing.T) {
	policy, ok := hostOperationPolicy("getIssueMetadata")
	if !ok {
		t.Fatal("getIssueMetadata has no host operation policy")
	}
	if policy.Mutation || policy.restricted || policy.Kind != hostOperationTaskRead || policy.Capability != hostCapabilityRead {
		t.Fatalf("unexpected getIssueMetadata host policy: %+v", policy)
	}
}

func TestServerServesOpenAPIYAML(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(func() { _ = srv.Close() })

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openapi.yaml", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("GET /openapi.yaml status = %d, want %d; body: %s", rr.Code, http.StatusOK, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); got != "application/openapi+yaml" {
		t.Fatalf("Content-Type = %q, want application/openapi+yaml", got)
	}
	want, err := OpenAPIYAML()
	if err != nil {
		t.Fatalf("OpenAPIYAML: %v", err)
	}
	if !bytes.Equal(rr.Body.Bytes(), want) {
		t.Fatal("GET /openapi.yaml did not return the daemon OpenAPI YAML")
	}
}

func TestServerDoesNotServeDefaultOpenAPIJSON(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(func() { _ = srv.Close() })

	for _, path := range []string{"/openapi", "/openapi.json", "/docs"} {
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

		if rr.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want %d", path, rr.Code, http.StatusNotFound)
		}
	}
}

func TestRoamResearchLinkHostPolicy(t *testing.T) {
	for _, operation := range []string{"linkIssueStatus", "unlinkIssueStatus"} {
		policy, ok := hostOperationPolicy(operation)
		if !ok || !policy.Mutation || !policy.restricted || policy.Kind != hostOperationIntegrationAdministration {
			t.Errorf("unexpected host policy for %s: %+v", operation, policy)
		}
	}
}
