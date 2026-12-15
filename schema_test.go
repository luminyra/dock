package dock_test

import (
	"testing"

	"github.com/luminyra/dock"
)

func TestSchemaHelpers(t *testing.T) {
	base := dock.String()
	described := base.Describe("x")
	if _, ok := base["description"]; ok || described["description"] != "x" {
		t.Errorf("Describe modified its receiver: %v %v", base, described)
	}
	var nilSchema dock.Schema
	if s := nilSchema.With("type", "string"); s["type"] != "string" {
		t.Errorf("With on nil = %v", s)
	}
	if s := dock.Object(); s["required"] != nil || len(s["properties"].(map[string]any)) != 0 {
		t.Errorf("Object() = %v", s)
	}
	values := []string{"a"}
	e := dock.Enum(values...)
	values[0] = "b"
	if e["enum"].([]string)[0] != "a" {
		t.Error("Enum shares its argument")
	}
	if _, err := dock.ParseSchema([]byte(`null`)); err == nil {
		t.Error("null schema accepted")
	}
	if s := dock.MustParseSchema(`{"type":"object"}`); s["type"] != "object" {
		t.Errorf("MustParseSchema = %v", s)
	}
	defer func() {
		if recover() == nil {
			t.Error("MustParseSchema did not panic")
		}
	}()
	dock.MustParseSchema(`{`)
}

func TestVersions(t *testing.T) {
	v := dock.Versions()
	if len(v) != 4 || v[0] != dock.Version20260728 || v[3] != dock.Version20250326 {
		t.Errorf("Versions = %v", v)
	}
}
