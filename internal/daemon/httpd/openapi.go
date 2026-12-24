package httpd

import (
	"reflect"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
)

// APISchemaVersion is the version stamped into the daemon's OpenAPI document
// (info.version). It tracks the HTTP API contract, not the build version, so
// the committed schema artifact stays stable across builds and is bumped
// deliberately when the wire contract changes.
const APISchemaVersion = "0.155.0"

// DocumentOperations returns every operation defined across the document's paths.
func DocumentOperations(doc *huma.OpenAPI) []*huma.Operation {
	var ops []*huma.Operation
	for _, item := range doc.Paths {
		if item == nil {
			continue
		}
		for _, op := range []*huma.Operation{
			item.Get, item.Put, item.Post, item.Delete,
			item.Options, item.Head, item.Patch, item.Trace,
		} {
			if op != nil {
				ops = append(ops, op)
			}
		}
	}
	return ops
}

// applyErrorEnvelopeResponses replaces Huma's process-global default error
// model in this API's document only. Runtime framework errors are converted by
// api.TransformHumaError; keeping the same transformation local here preserves
// the published wire contract without changing other Huma APIs in the process.
func applyErrorEnvelopeResponses(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}

	registry := doc.Components.Schemas
	errorSchema := registry.Schema(reflect.TypeFor[api.ErrorEnvelope](), true, "ErrorEnvelope")
	for _, operation := range DocumentOperations(doc) {
		for code, response := range operation.Responses {
			status, err := strconv.Atoi(code)
			if code != "default" && (err != nil || status < 400) {
				continue
			}
			response.Content = map[string]*huma.MediaType{
				"application/json": {Schema: errorSchema},
			}
		}
	}

	// These framework schemas are no longer referenced after every error
	// response is rewritten. Do not leak unrelated Huma error components into
	// Kata's committed API artifact.
	delete(registry.Map(), "ErrorDetail")
	delete(registry.Map(), "ErrorModel")
}
