package httpd

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// apiSchemaSource generates each API schema once per process. Building a schema
// by reflection is most of the cost of creating a server, and tests create
// thousands of servers. Registries copy what they need, so changing one
// server's schemas never reaches another.
var apiSchemaSource = struct {
	sync.Mutex
	registry huma.Registry
	memo     map[apiSchemaKey]*huma.Schema
}{
	registry: huma.NewMapRegistry(apiSchemaPrefix, huma.DefaultSchemaNamer),
	memo:     map[apiSchemaKey]*huma.Schema{},
}

const apiSchemaPrefix = "#/components/schemas/"

type apiSchemaKey struct {
	t    reflect.Type
	hint string
}

func newAPISchemaRegistry() huma.Registry {
	return &apiSchemaRegistry{schemas: map[string]*huma.Schema{}}
}

// apiSchemaRegistry holds one server's copies of the schemas it registered.
type apiSchemaRegistry struct {
	schemas map[string]*huma.Schema
}

func (r *apiSchemaRegistry) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.schemas, json.Deterministic(true))
}

func (r *apiSchemaRegistry) MarshalYAML() (any, error) {
	return r.schemas, nil
}

func (r *apiSchemaRegistry) Map() map[string]*huma.Schema {
	return r.schemas
}

func (r *apiSchemaRegistry) SchemaFromRef(ref string) *huma.Schema {
	name, ok := strings.CutPrefix(ref, apiSchemaPrefix)
	if !ok {
		return nil
	}
	return r.schemas[name]
}

func (r *apiSchemaRegistry) TypeFromRef(ref string) reflect.Type {
	apiSchemaSource.Lock()
	defer apiSchemaSource.Unlock()
	return apiSchemaSource.registry.TypeFromRef(ref)
}

// RegisterTypeAlias is unsupported because schemas are shared by every server.
func (r *apiSchemaRegistry) RegisterTypeAlias(t, alias reflect.Type) {
	panic(fmt.Sprintf("API schema alias from %s to %s is not supported", t, alias))
}

func (r *apiSchemaRegistry) Schema(t reflect.Type, allowRef bool, hint string) *huma.Schema {
	apiSchemaSource.Lock()
	defer apiSchemaSource.Unlock()
	key := apiSchemaKey{t: t, hint: hint}
	source, ok := apiSchemaSource.memo[key]
	if !ok {
		source = apiSchemaSource.registry.Schema(t, true, hint)
		apiSchemaSource.memo[key] = source
	}
	schema := r.copySchema(source)
	if !allowRef && schema != nil && schema.Ref != "" {
		return r.SchemaFromRef(schema.Ref)
	}
	return schema
}

// copySchema copies source, and every registered schema it refers to, into r.
// Arrays are never null in the API. The caller holds apiSchemaSource.
func (r *apiSchemaRegistry) copySchema(source *huma.Schema) *huma.Schema {
	if source == nil {
		return nil
	}
	if name, ok := strings.CutPrefix(source.Ref, apiSchemaPrefix); ok && r.schemas[name] == nil {
		// Register before copying, because schemas can refer to themselves.
		registered := &huma.Schema{}
		r.schemas[name] = registered
		*registered = *r.copySchema(apiSchemaSource.registry.SchemaFromRef(source.Ref))
	}
	schema := *source
	if schema.Type == huma.TypeArray {
		schema.Nullable = false
	}
	schema.Items = r.copySchema(source.Items)
	schema.Not = r.copySchema(source.Not)
	schema.OneOf = r.copySchemas(source.OneOf)
	schema.AnyOf = r.copySchemas(source.AnyOf)
	schema.AllOf = r.copySchemas(source.AllOf)
	schema.Extensions = maps.Clone(source.Extensions)
	schema.Required = slices.Clone(source.Required)
	schema.Enum = slices.Clone(source.Enum)
	schema.Examples = slices.Clone(source.Examples)
	schema.Minimum = clonePointer(source.Minimum)
	schema.ExclusiveMinimum = clonePointer(source.ExclusiveMinimum)
	schema.Maximum = clonePointer(source.Maximum)
	schema.ExclusiveMaximum = clonePointer(source.ExclusiveMaximum)
	schema.MultipleOf = clonePointer(source.MultipleOf)
	schema.MinLength = clonePointer(source.MinLength)
	schema.MaxLength = clonePointer(source.MaxLength)
	schema.MinItems = clonePointer(source.MinItems)
	schema.MaxItems = clonePointer(source.MaxItems)
	schema.MinProperties = clonePointer(source.MinProperties)
	schema.MaxProperties = clonePointer(source.MaxProperties)
	schema.Discriminator = clonePointer(source.Discriminator)
	if schema.Discriminator != nil {
		schema.Discriminator.Mapping = maps.Clone(source.Discriminator.Mapping)
	}
	schema.DependentRequired = maps.Clone(source.DependentRequired)
	for name, fields := range schema.DependentRequired {
		schema.DependentRequired[name] = slices.Clone(fields)
	}
	if source.Properties != nil {
		schema.Properties = make(map[string]*huma.Schema, len(source.Properties))
		for name, property := range source.Properties {
			schema.Properties[name] = r.copySchema(property)
		}
	}
	if additional, ok := source.AdditionalProperties.(*huma.Schema); ok {
		schema.AdditionalProperties = r.copySchema(additional)
	}
	return &schema
}

func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	value := *p
	return &value
}

func (r *apiSchemaRegistry) copySchemas(source []*huma.Schema) []*huma.Schema {
	if source == nil {
		return nil
	}
	schemas := make([]*huma.Schema, len(source))
	for i, schema := range source {
		schemas[i] = r.copySchema(schema)
	}
	return schemas
}

func unmarshalAPIJSON(data []byte, value any) error {
	if err := json.Unmarshal(data, value); err != nil {
		return err
	}

	target := reflect.TypeOf(value)
	if target == nil {
		return nil
	}
	for target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	if target.Kind() == reflect.Interface {
		return nil
	}

	// A push from a spoke carries history that is already saved there, so the
	// hub's store decides what it can take.
	if _, pushed := value.(*api.FederationIngestEventsRequestBody); !pushed {
		if location, found := db.NULTextLocation(data); found {
			return fmt.Errorf("%.200q contains a NUL character (U+0000); remove it and try again", location)
		}
	}

	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	return rejectNullArrays(decoded, target, "body")
}

func rejectNullArrays(value any, target reflect.Type, path string) error {
	for target.Kind() == reflect.Pointer {
		target = target.Elem()
	}

	if target.Kind() == reflect.Slice && target.Elem().Kind() != reflect.Uint8 {
		if value == nil {
			return fmt.Errorf("%s: null is not allowed for an array", path)
		}
		items, ok := value.([]any)
		if !ok {
			return nil
		}
		for i, item := range items {
			if err := rejectNullArrays(item, target.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	}

	if target.Kind() == reflect.Array {
		if value == nil {
			return fmt.Errorf("%s: null is not allowed for an array", path)
		}
		items, ok := value.([]any)
		if !ok {
			return nil
		}
		for i, item := range items {
			if err := rejectNullArrays(item, target.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	}

	if target.Kind() != reflect.Struct || value == nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for name, member := range object {
		fieldType, ok := jsonFieldType(target, name)
		if !ok {
			if allowsAdditionalJSONProperties(target) {
				continue
			}
			return fmt.Errorf("%s.%s: unknown object member", path, name)
		}
		if err := rejectNullArrays(member, fieldType, path+"."+name); err != nil {
			return err
		}
	}
	return nil
}

func allowsAdditionalJSONProperties(target reflect.Type) bool {
	for field := range target.Fields() {
		if field.Tag.Get("additionalProperties") == "true" {
			return true
		}
	}
	return false
}

func jsonFieldType(target reflect.Type, name string) (reflect.Type, bool) {
	for field := range target.Fields() {
		if !field.IsExported() {
			continue
		}
		tag := field.Tag.Get("json")
		parts := strings.Split(tag, ",")
		if parts[0] == "-" {
			continue
		}
		inline := field.Anonymous && parts[0] == ""
		for _, option := range parts[1:] {
			inline = inline || option == "inline"
		}
		if inline {
			embedded := field.Type
			for embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				if fieldType, ok := jsonFieldType(embedded, name); ok {
					return fieldType, true
				}
			}
			continue
		}
		fieldName := parts[0]
		if fieldName == "" {
			fieldName = field.Name
		}
		if fieldName == name {
			return field.Type, true
		}
	}
	return nil, false
}
