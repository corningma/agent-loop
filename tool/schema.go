// Package tool defines the tool abstraction: schema derivation from Go types,
// argument validation and the registry.
package tool

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// jsonSchema is the subset of JSON Schema models accept.
type jsonSchema struct {
	Type        string                 `json:"type,omitempty"`
	Description string                 `json:"description,omitempty"`
	Properties  map[string]*jsonSchema `json:"properties,omitempty"`
	Required    []string               `json:"required,omitempty"`
	Items       *jsonSchema            `json:"items,omitempty"`
	Enum        []any                  `json:"enum,omitempty"`
	Default     any                    `json:"default,omitempty"`
	Minimum     *float64               `json:"minimum,omitempty"`
	Maximum     *float64               `json:"maximum,omitempty"`
	MinLength   *int                   `json:"minLength,omitempty"`
	MaxLength   *int                   `json:"maxLength,omitempty"`
	Pattern     string                 `json:"pattern,omitempty"`
	Format      string                 `json:"format,omitempty"`
	// AdditionalProperties false keeps models from inventing fields.
	AdditionalProperties *bool `json:"additionalProperties,omitempty"`
}

var schemaCache sync.Map // reflect.Type -> map[string]any

// SchemaFor derives a JSON Schema object from a struct type. The generator
// understands `json`, `desc`, `enum`, `min`/`max`, `minlen`/`maxlen`,
// `pattern`, `format` and `default` struct tags.
//
// A nil or non-struct type yields an empty object schema, because every provider
// requires tool arguments to be an object at the top level.
func SchemaFor(t reflect.Type) map[string]any {
	if t == nil {
		return emptyObjectSchema()
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return emptyObjectSchema()
	}
	if cached, ok := schemaCache.Load(t); ok {
		return cached.(map[string]any)
	}

	schema := &jsonSchema{
		Type:       "object",
		Properties: map[string]*jsonSchema{},
	}
	required := []string{}
	buildStruct(schema, t, &required)
	schema.Required = required

	out := toMap(schema)
	schemaCache.Store(t, out)
	return out
}

func emptyObjectSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func buildStruct(schema *jsonSchema, t reflect.Type, required *[]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts := parseJSONTag(f)
		if name == "-" {
			continue
		}
		if name == "" {
			name = toSnake(f.Name)
		}
		prop := schemaForField(f.Type, f)
		schema.Properties[name] = prop

		switch {
		case opts.squash:
			// Inline the embedded struct's properties instead of nesting.
			delete(schema.Properties, name)
			if prop.Properties != nil {
				for k, v := range prop.Properties {
					schema.Properties[k] = v
				}
				*required = append(*required, prop.Required...)
			}
		case opts.omitempty:
			// Not required.
		default:
			*required = append(*required, name)
		}
	}
}

type jsonOpts struct {
	omitempty bool
	squash    bool
}

func parseJSONTag(f reflect.StructField) (string, jsonOpts) {
	tag := f.Tag.Get("json")
	if tag == "" {
		return "", jsonOpts{}
	}
	parts := strings.Split(tag, ",")
	opts := jsonOpts{}
	for _, p := range parts[1:] {
		switch p {
		case "omitempty":
			opts.omitempty = true
		case "squash", "inline":
			opts.squash = true
		}
	}
	return parts[0], opts
}

func schemaForField(t reflect.Type, f reflect.StructField) *jsonSchema {
	s := schemaForType(t)
	if desc := f.Tag.Get("desc"); desc != "" {
		s.Description = desc
	}
	if raw := f.Tag.Get("enum"); raw != "" {
		s.Enum = nil
		for _, v := range strings.Split(raw, ",") {
			s.Enum = append(s.Enum, strings.TrimSpace(v))
		}
	}
	if raw := f.Tag.Get("format"); raw != "" {
		s.Format = raw
	}
	if raw := f.Tag.Get("pattern"); raw != "" {
		s.Pattern = raw
	}
	applyNumericTag(f, "min", &s.Minimum)
	applyNumericTag(f, "max", &s.Maximum)
	applyIntTag(f, "minlen", &s.MinLength)
	applyIntTag(f, "maxlen", &s.MaxLength)
	if raw := f.Tag.Get("default"); raw != "" {
		s.Default = coerceDefault(raw, t)
	}
	return s
}

func applyNumericTag(f reflect.StructField, key string, target **float64) {
	raw := f.Tag.Get(key)
	if raw == "" {
		return
	}
	if v, err := strconv.ParseFloat(raw, 64); err == nil {
		*target = &v
	}
}

func applyIntTag(f reflect.StructField, key string, target **int) {
	raw := f.Tag.Get(key)
	if raw == "" {
		return
	}
	if v, err := strconv.Atoi(raw); err == nil {
		*target = &v
	}
}

func coerceDefault(raw string, t reflect.Type) any {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err == nil {
			return b
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return v
		}
	case reflect.Float32, reflect.Float64:
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			return v
		}
	}
	return raw
}

func schemaForType(t reflect.Type) *jsonSchema {
	for t.Kind() == reflect.Ptr {
		return schemaForType(t.Elem())
	}
	switch t.Kind() {
	case reflect.String:
		return &jsonSchema{Type: "string"}
	case reflect.Bool:
		return &jsonSchema{Type: "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &jsonSchema{Type: "integer"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &jsonSchema{Type: "integer"}
	case reflect.Float32, reflect.Float64:
		return &jsonSchema{Type: "number"}
	case reflect.Slice, reflect.Array:
		return &jsonSchema{Type: "array", Items: schemaForType(t.Elem())}
	case reflect.Map:
		return &jsonSchema{Type: "object"}
	case reflect.Struct:
		inner := &jsonSchema{Type: "object", Properties: map[string]*jsonSchema{}}
		required := []string{}
		buildStruct(inner, t, &required)
		inner.Required = required
		return inner
	case reflect.Interface:
		return &jsonSchema{}
	default:
		return &jsonSchema{Type: "string"}
	}
}

func toMap(s *jsonSchema) map[string]any {
	out := map[string]any{"type": s.Type}
	if s.Description != "" {
		out["description"] = s.Description
	}
	if len(s.Properties) > 0 {
		props := map[string]any{}
		for k, v := range s.Properties {
			props[k] = toMap(v)
		}
		out["properties"] = props
	}
	if len(s.Required) > 0 {
		out["required"] = s.Required
	}
	if s.Items != nil {
		out["items"] = toMap(s.Items)
	}
	if len(s.Enum) > 0 {
		out["enum"] = s.Enum
	}
	if s.Default != nil {
		out["default"] = s.Default
	}
	if s.Minimum != nil {
		out["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		out["maximum"] = *s.Maximum
	}
	if s.MinLength != nil {
		out["minLength"] = *s.MinLength
	}
	if s.MaxLength != nil {
		out["maxLength"] = *s.MaxLength
	}
	if s.Pattern != "" {
		out["pattern"] = s.Pattern
	}
	if s.Format != "" {
		out["format"] = s.Format
	}
	if s.AdditionalProperties != nil {
		out["additionalProperties"] = *s.AdditionalProperties
	}
	return out
}

// toSnake converts CamelCase to snake_case for schema property names.
func toSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r - 'A' + 'a')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

var _ = fmt.Sprintf
