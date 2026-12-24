package daemon

import (
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
)

// artifactPath is the committed OpenAPI schema, relative to this package dir.
// A const (not a var) keeps gosec G304 quiet: the path is fixed, not caller-supplied.
const artifactPath = "../../api/openapi.yaml"
const clientSpecArtifactPath = "../../pkg/client/openapi.yaml"

func TestLocalEmbeddingsSchemaAcceptsEarlierResponse(t *testing.T) {
	doc := openAPIClientDocument()
	schemas := doc.Components.Schemas
	schema := schemas.Map()["LocalEmbeddingsStatus"]
	require.NotNil(t, schema)
	result := &huma.ValidateResult{}
	huma.Validate(schemas, schema, huma.NewPathBuffer(nil, 0), huma.ModeReadFromServer, map[string]any{
		"provider": "none", "download_bytes": float64(0), "ollama_available": false, "can_change": true,
	}, result)
	require.Empty(t, result.Errors, "a response from an earlier daemon must remain valid")
}

// TestOpenAPIArtifactUpToDate fails if the committed api/openapi.yaml no longer
// matches the schema generated from the current routes. Regenerate with
// `make openapi`.
func TestOpenAPIArtifactUpToDate(t *testing.T) {
	got, err := OpenAPIYAML()
	if err != nil {
		t.Fatalf("OpenAPIYAML: %v", err)
	}
	want, err := os.ReadFile(artifactPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `make openapi` to generate it)", artifactPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale; run `make api-generate` to regenerate", artifactPath)
	}
}

func TestOpenAPIClientSpecArtifactUpToDate(t *testing.T) {
	got, err := OpenAPIYAMLVersion("3.0")
	if err != nil {
		t.Fatalf("OpenAPIYAMLVersion(3.0): %v", err)
	}
	want, err := os.ReadFile(clientSpecArtifactPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `make api-generate` to generate it)", clientSpecArtifactPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale; run `make api-generate` to regenerate", clientSpecArtifactPath)
	}
}

func TestOpenAPIDocumentOrdinarySlicesAreNonNullable(t *testing.T) {
	doc := OpenAPIDocument()
	for schemaName, propertyName := range map[string]string{
		"ListProjectsResponseBody": "projects",
		"ShowProjectResponseBody":  "aliases",
	} {
		schema := doc.Components.Schemas.Map()[schemaName]
		require.NotNil(t, schema, "missing %s", schemaName)
		property := schema.Properties[propertyName]
		require.NotNil(t, property, "missing %s.%s", schemaName, propertyName)
		require.Equal(t, huma.TypeArray, property.Type)
		require.False(t, property.Nullable, "%s.%s must not accept null", schemaName, propertyName)
	}
}

func TestOpenAPICronRunObservationTeammateIsNullable(t *testing.T) {
	doc := OpenAPIDocument()
	schema := doc.Components.Schemas.Map()["ObserveCronRunBody"]
	require.NotNil(t, schema, "missing ObserveCronRunBody")
	teammate := schema.Properties["teammate"]
	require.NotNil(t, teammate, "missing ObserveCronRunBody.teammate")
	require.True(t, teammate.Nullable, "explicit null freezes an absent teammate attribution")
}

func TestOpenAPICronRunStalenessIsOptional(t *testing.T) {
	schema := OpenAPIDocument().Components.Schemas.Map()["CronRun"]
	require.NotNil(t, schema)
	require.Contains(t, schema.Properties, "uid", "existing fields remain flat")
	require.Contains(t, schema.Properties, "staleness")
	require.NotContains(t, schema.Required, "staleness", "older daemons omit the verdict")
}

// Daemons from before these fields omit them, and `make api-breaking` does not
// notice when an optional field becomes required.
func TestOpenAPIHealthFieldsFromOlderDaemonsStayOptional(t *testing.T) {
	health := OpenAPIDocument().Components.Schemas.Map()["HealthResponseBody"]
	require.NotNil(t, health)
	for _, field := range []string{"idle_shutdown", "federation_config"} {
		require.Contains(t, health.Properties, field)
		require.NotContains(t, health.Required, field)
	}
}

// TestOpenAPIDocumentJSONBlobShapes checks one representative component per
// opaque-JSON shape family. It is no longer an enumeration: the schemas come
// from the wire types themselves (huma.SchemaProvider), so there is no rule
// table here to keep in sync with one in another package.
func TestOpenAPIDocumentJSONBlobShapes(t *testing.T) {
	doc := OpenAPIDocument()

	// db.JSONBlob — the storage object form, on a response component.
	assertOpenObjectProperty(t, doc, "Issue", "metadata")
	// api.JSONRawMap — undecoded per-key values, on a request body.
	assertOpenObjectProperty(t, doc, "CreateIssueRequestBody", "metadata")
	assertOpenObjectProperty(t, doc, "PatchIssueMetadataRequestBody", "patch")
	// api.JSONMap — decoded Go values, on a request body and a response body.
	assertOpenObjectProperty(t, doc, "EnableIssueSyncRequestBody", "config")
	assertOpenObjectProperty(t, doc, "ErrorBody", "data")
	// api.JSONRawObject — raw bytes, on a request body.
	assertOpenObjectProperty(t, doc, "RecurrenceTemplateInput", "metadata")

	// db.JSONStringArray publishes an array of strings, not an object.
	labels := doc.Components.Schemas.Map()["Recurrence"].Properties["template_labels"]
	require.NotNil(t, labels, "missing Recurrence.template_labels schema")
	require.Equal(t, huma.TypeArray, labels.Type)
	require.NotNil(t, labels.Items, "template_labels must declare item schema")
	require.Equal(t, huma.TypeString, labels.Items.Type)

	// api.JSONNullableRawObject additionally admits an explicit null, which is
	// how a recurrence template patch clears metadata and how retained cron
	// history represents an unmaterialized null workflow document.
	updateMetadata := doc.Components.Schemas.Map()["RecurrenceTemplateUpdateInput"].Properties["metadata"]
	require.NotNil(t, updateMetadata, "missing RecurrenceTemplateUpdateInput.metadata schema")
	require.Equal(t, huma.TypeObject, updateMetadata.Type)
	require.True(t, updateMetadata.Nullable, "template patch metadata must allow null")

	cronVersionDefinition := doc.Components.Schemas.Map()["CronDefinitionVersion"].Properties["definition"]
	require.NotNil(t, cronVersionDefinition, "missing CronDefinitionVersion.definition schema")
	require.Equal(t, huma.TypeObject, cronVersionDefinition.Type)
	require.True(t, cronVersionDefinition.Nullable, "cron definition history must allow null retained definitions")
}

// assertOpenObjectProperty asserts that a component property publishes the
// arbitrary-JSON-object shape: type object with additionalProperties
// explicitly true.
func assertOpenObjectProperty(t *testing.T, doc *huma.OpenAPI, schemaName, propertyName string) {
	t.Helper()
	assertSchemaPropertyType(t, doc, schemaName, propertyName, huma.TypeObject)
	prop := doc.Components.Schemas.Map()[schemaName].Properties[propertyName]
	require.Equal(t, true, prop.AdditionalProperties,
		"%s.%s additionalProperties", schemaName, propertyName)
}

func TestOpenAPIDocumentArrayQueryParamsExplode(t *testing.T) {
	doc := OpenAPIDocument()
	op := doc.Paths["/api/v1/digest"].Get
	if op == nil {
		t.Fatal("missing GET /api/v1/digest")
	}
	var actor *huma.Param
	for _, param := range op.Parameters {
		if param.Name == "actor" && param.In == "query" {
			actor = param
			break
		}
	}
	if actor == nil {
		t.Fatal("missing digest actor query parameter")
	}
	if actor.Schema == nil || actor.Schema.Type != huma.TypeArray {
		t.Fatalf("digest actor schema = %+v, want array", actor.Schema)
	}
	if actor.Explode == nil || !*actor.Explode {
		t.Fatalf("digest actor explode = %v, want true", actor.Explode)
	}

	search := doc.Paths["/api/v1/projects/{project_id}/search"].Get
	if search == nil {
		t.Fatal("missing GET /api/v1/projects/{project_id}/search")
	}
	for _, name := range []string{"label", "exclude_label"} {
		var param *huma.Param
		for _, p := range search.Parameters {
			if p.Name == name && p.In == "query" {
				param = p
				break
			}
		}
		if param == nil {
			t.Fatalf("missing search %s query parameter", name)
		}
		if param.Schema == nil || param.Schema.Type != huma.TypeArray {
			t.Fatalf("search %s schema = %+v, want array", name, param.Schema)
		}
		if param.Explode == nil || !*param.Explode {
			t.Fatalf("search %s explode = %v, want true", name, param.Explode)
		}
	}

	globalList := doc.Paths["/api/v1/issues"].Get
	if globalList == nil {
		t.Fatal("missing GET /api/v1/issues")
	}
	for _, name := range []string{"label", "exclude_label", "meta"} {
		var param *huma.Param
		for _, p := range globalList.Parameters {
			if p.Name == name && p.In == "query" {
				param = p
				break
			}
		}
		if param == nil {
			t.Fatalf("missing global list %s query parameter", name)
		}
		if param.Schema == nil || param.Schema.Type != huma.TypeArray {
			t.Fatalf("global list %s schema = %+v, want array", name, param.Schema)
		}
		if param.Explode == nil || !*param.Explode {
			t.Fatalf("global list %s explode = %v, want true", name, param.Explode)
		}
	}
}

// TestRequestBodyRejectsAdditionalProperties guards the request side: relaxing
// responses must not loosen request validation. The daemon should keep
// rejecting unknown request fields, so request bodies stay strict.
func TestRequestBodyRejectsAdditionalProperties(t *testing.T) {
	doc := OpenAPIDocument()
	schema := doc.Components.Schemas.Map()["CreateIssueRequestBody"]
	require.NotNil(t, schema, "missing CreateIssueRequestBody schema")
	require.Equal(t, false, schema.AdditionalProperties, "request bodies must reject unknown fields")
}

func TestMetadataPatchGuardSchemaRequiresExactlyOneCondition(t *testing.T) {
	doc := OpenAPIDocument()
	schema := doc.Components.Schemas.Map()["MetadataPatchGuard"]
	require.NotNil(t, schema, "missing MetadataPatchGuard schema")
	require.Len(t, schema.OneOf, 2, "guard schema must expose mutually exclusive condition variants")
	require.Empty(t, schema.Properties, "guard fields must live in the exclusive variants")

	byCondition := make(map[string]*huma.Schema, len(schema.OneOf))
	for _, variant := range schema.OneOf {
		require.Contains(t, variant.Required, "key")
		require.Equal(t, false, variant.AdditionalProperties)
		for _, condition := range []string{"if_value", "if_absent"} {
			if slices.Contains(variant.Required, condition) {
				byCondition[condition] = variant
			}
		}
	}
	valueVariant := byCondition["if_value"]
	require.NotNil(t, valueVariant)
	require.ElementsMatch(t, []string{"key", "if_value"}, valueVariant.Required)
	require.ElementsMatch(t, []string{"key", "if_value"}, slices.Collect(maps.Keys(valueVariant.Properties)))
	absentVariant := byCondition["if_absent"]
	require.NotNil(t, absentVariant)
	require.ElementsMatch(t, []string{"key", "if_absent"}, absentVariant.Required)
	require.ElementsMatch(t, []string{"key", "if_absent"}, slices.Collect(maps.Keys(absentVariant.Properties)))
	require.Equal(t, []any{true}, absentVariant.Properties["if_absent"].Enum)
}

// TestAllResponseSchemasAllowAdditionalProperties is the policy invariant: every
// response-only object schema must permit unknown fields, so
// additive response evolution never breaks a client that strict-validates
// against the published schema. It walks responses independently of the
// production relaxation pass to cross-check that pass's coverage. Shared request
// types stay strict, as checked by TestSchemaSharedByRequestAndResponseStaysStrict.
func TestAllResponseSchemasAllowAdditionalProperties(t *testing.T) {
	doc := OpenAPIDocument()
	reg := doc.Components.Schemas
	seen := map[*huma.Schema]struct{}{}
	var strict []string
	requestSchemas := map[*huma.Schema]struct{}{}
	collectingRequests := true

	var walk func(name string, schema *huma.Schema)
	walk = func(name string, schema *huma.Schema) {
		if schema == nil {
			return
		}
		if schema.Ref != "" {
			walk(refName(schema.Ref), reg.SchemaFromRef(schema.Ref))
			return
		}
		if _, ok := seen[schema]; ok {
			return
		}
		seen[schema] = struct{}{}
		if collectingRequests {
			requestSchemas[schema] = struct{}{}
		} else {
			if _, shared := requestSchemas[schema]; !shared {
				if ap, ok := schema.AdditionalProperties.(bool); ok && !ap {
					strict = append(strict, name)
				}
			}
		}
		for _, prop := range schema.Properties {
			walk(name, prop)
		}
		walk(name, schema.Items)
		if sub, ok := schema.AdditionalProperties.(*huma.Schema); ok {
			walk(name, sub)
		}
		for _, child := range schema.OneOf {
			walk(name, child)
		}
		for _, child := range schema.AnyOf {
			walk(name, child)
		}
		for _, child := range schema.AllOf {
			walk(name, child)
		}
		walk(name, schema.Not)
	}

	for _, item := range doc.Paths {
		if item == nil {
			continue
		}
		for _, op := range []*huma.Operation{item.Get, item.Put, item.Post, item.Delete, item.Options, item.Head, item.Patch, item.Trace} {
			if op != nil && op.RequestBody != nil {
				for _, mt := range op.RequestBody.Content {
					walk("", mt.Schema)
				}
			}
		}
	}
	collectingRequests = false
	clear(seen)
	for _, item := range doc.Paths {
		if item == nil {
			continue
		}
		for _, op := range []*huma.Operation{
			item.Get, item.Put, item.Post, item.Delete,
			item.Options, item.Head, item.Patch, item.Trace,
		} {
			if op == nil {
				continue
			}
			for _, resp := range op.Responses {
				for _, mt := range resp.Content {
					walk("", mt.Schema)
				}
			}
		}
	}

	require.Empty(t, strict, "response-only schemas must permit unknown fields")
}

// TestSchemaSharedByRequestAndResponseStaysStrict ensures relaxing responses
// never loosens request validation. A schema reachable from both a request body
// and a response must keep additionalProperties:false so the daemon still
// rejects unknown request fields, while a response-only schema is still relaxed.
func TestSchemaSharedByRequestAndResponseStaysStrict(t *testing.T) {
	shared := &huma.Schema{Type: huma.TypeObject, AdditionalProperties: false}
	responseOnly := &huma.Schema{Type: huma.TypeObject, AdditionalProperties: false}
	doc := &huma.OpenAPI{
		Components: &huma.Components{
			Schemas: huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer),
		},
		Paths: map[string]*huma.PathItem{
			"/share": {Post: &huma.Operation{
				RequestBody: &huma.RequestBody{Content: map[string]*huma.MediaType{
					"application/json": {Schema: shared},
				}},
				Responses: map[string]*huma.Response{"200": {Content: map[string]*huma.MediaType{
					"application/json": {Schema: responseOnly},
				}}},
			}},
			"/echo": {Get: &huma.Operation{
				Responses: map[string]*huma.Response{"200": {Content: map[string]*huma.MediaType{
					"application/json": {Schema: shared},
				}}},
			}},
		},
	}

	relaxResponseAdditionalProperties(doc)

	require.Equal(t, false, shared.AdditionalProperties, "shared request/response schema must stay strict")
	require.Equal(t, true, responseOnly.AdditionalProperties, "response-only schema must be relaxed")
	response := doc.Paths["/echo"].Get.Responses["200"].Content["application/json"].Schema
	require.NotSame(t, shared, response)
	require.Equal(t, true, response.AdditionalProperties, "shared response use must permit additive fields")
}

// TestClientDocumentLeavesResponseAdditionalPropertiesUnset pins the client
// generator flavor (kata openapi --version 3.0): response schemas leave
// additionalProperties unset. Absence carries the same permissive semantics
// as the published 3.1 document's explicit true, but the Go client generator
// (oapi-codegen-dd) models optional object-typed properties as value types
// whenever the target schema carries an explicit additionalProperties
// constraint. Request schemas stay strict in both flavors.
func TestClientDocumentLeavesResponseAdditionalPropertiesUnset(t *testing.T) {
	doc := openAPIClientDocument()
	schemas := doc.Components.Schemas.Map()

	linkChanges := schemas["LinkChanges"]
	require.NotNil(t, linkChanges, "missing LinkChanges schema")
	require.Nil(t, linkChanges.AdditionalProperties,
		"client-flavor response schemas must leave additionalProperties unset")

	request := schemas["CreateIssueRequestBody"]
	require.NotNil(t, request, "missing CreateIssueRequestBody schema")
	require.Equal(t, false, request.AdditionalProperties,
		"client-flavor request bodies must stay strict")
}

func refName(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

func assertSchemaPropertyType(t *testing.T, doc *huma.OpenAPI, schemaName, propertyName, want string) {
	t.Helper()
	schema := doc.Components.Schemas.Map()[schemaName]
	if schema == nil {
		t.Fatalf("missing schema %s", schemaName)
	}
	prop := schema.Properties[propertyName]
	if prop == nil {
		t.Fatalf("missing %s.%s schema property", schemaName, propertyName)
	}
	if prop.Type != want {
		t.Fatalf("%s.%s type = %q, want %q", schemaName, propertyName, prop.Type, want)
	}
}

func TestOpenAPICronStatisticsNulls(t *testing.T) {
	doc := OpenAPIDocument()
	body := doc.Components.Schemas.Map()["CronRunStatsResponseBody"]
	require.NotNil(t, body)
	require.True(t, body.Properties["success_rate"].Nullable)
	duration := doc.Components.Schemas.Map()["DurationStats"]
	require.NotNil(t, duration)
	require.True(t, duration.Nullable)
	bucket := doc.Components.Schemas.Map()["RunStatBucket"]
	require.NotNil(t, bucket)
	require.True(t, bucket.Properties["median_duration_seconds"].Nullable)
}

func TestOpenAPIInboxRequiresRecipient(t *testing.T) {
	doc := OpenAPIDocument()
	path := doc.Paths["/api/v1/inbox"]
	require.NotNil(t, path)
	require.NotNil(t, path.Get)
	for _, p := range path.Get.Parameters {
		if p.In == "query" && p.Name == "for" {
			require.True(t, p.Required)
			return
		}
	}
	t.Fatal("inbox recipient query parameter missing")
}

func TestServerServesOpenAPIYAML(t *testing.T) {
	srv := testenv.NewServer(httpd.Config{})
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
