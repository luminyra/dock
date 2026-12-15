package dock

import (
	json "encoding/json/v2"
	"errors"
	"maps"
)

// Schema is a JSON Schema (draft 2020-12, the dialect MCP assumes) written
// out as a map. dock never derives a schema from a Go type: declare it with
// the builders below, or parse one with [ParseSchema]. dock checks that a
// tool's schemas are objects of type "object" and otherwise passes them to
// clients unchanged; arguments are checked by decoding them into the tool's
// input type and calling its Validate method.
type Schema map[string]any

// Property is one member of an [Object] schema.
type Property struct {
	name     string
	schema   Schema
	required bool
}

// Required declares a property that arguments must contain.
func Required(name string, s Schema) Property { return Property{name: name, schema: s, required: true} }

// Optional declares a property that arguments may omit.
func Optional(name string, s Schema) Property { return Property{name: name, schema: s} }

// Object returns a schema of type "object" with the given properties that
// rejects other members ("additionalProperties": false), matching the strict
// decoding dock applies to arguments by default. Object() with no properties
// is the schema of a tool without parameters.
func Object(props ...Property) Schema {
	properties := make(map[string]any, len(props))
	var required []string
	for _, p := range props {
		properties[p.name] = p.schema
		if p.required {
			required = append(required, p.name)
		}
	}
	s := Schema{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// String returns {"type": "string"}.
func String() Schema { return Schema{"type": "string"} }

// Integer returns {"type": "integer"}.
func Integer() Schema { return Schema{"type": "integer"} }

// Number returns {"type": "number"}.
func Number() Schema { return Schema{"type": "number"} }

// Boolean returns {"type": "boolean"}.
func Boolean() Schema { return Schema{"type": "boolean"} }

// Array returns {"type": "array", "items": items}.
func Array(items Schema) Schema { return Schema{"type": "array", "items": items} }

// Enum returns a string schema limited to values.
func Enum(values ...string) Schema {
	return Schema{"type": "string", "enum": append([]string(nil), values...)}
}

// Describe returns a copy of s with a description, which models read to
// decide what to pass.
func (s Schema) Describe(text string) Schema { return s.With("description", text) }

// With returns a copy of s with key set to value, for any keyword the
// builders do not cover, such as "minimum", "format" or "default".
func (s Schema) With(key string, value any) Schema {
	c := maps.Clone(s)
	if c == nil {
		c = Schema{}
	}
	c[key] = value
	return c
}

// ParseSchema decodes a schema written as JSON. It must be a JSON object.
func ParseSchema(data []byte) (Schema, error) {
	var s Schema
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, errors.Join(errors.New("dock: invalid schema"), err)
	}
	if s == nil {
		return nil, errors.New("dock: invalid schema: not an object")
	}
	return s, nil
}

// MustParseSchema is like [ParseSchema] but panics on error, for schemas in
// package-level variables.
func MustParseSchema(data string) Schema {
	s, err := ParseSchema([]byte(data))
	if err != nil {
		panic(err)
	}
	return s
}

// isObjectSchema reports whether s declares "type": "object".
func isObjectSchema(s Schema) bool {
	t, _ := s["type"].(string)
	return t == "object"
}
