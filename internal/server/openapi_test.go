package server

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"
)

type schemaInner struct {
	N int `json:"n"`
}

type schemaEmbedded struct {
	E string `json:"e"`
}

type schemaSample struct {
	schemaEmbedded
	Name    string            `json:"name" doc:"The name"`
	Opt     string            `json:"opt,omitempty"`
	Skip    string            `json:"-"`
	hidden  string            //nolint:unused // unexported fields aren't encoded
	Ptr     *schemaInner      `json:"ptr,omitempty"`
	List    []schemaInner     `json:"list"`
	Tags    map[string]string `json:"tags"`
	When    time.Time         `json:"when"`
	Bytes   []byte            `json:"bytes"`
	Untag   bool
	Payload any `json:"payload"`
}

func TestOpenAPISchemaFollowsJSONTags(t *testing.T) {
	s := newSchemaSet()
	if ref := s.schema(reflect.TypeFor[schemaSample]()); ref["$ref"] != "#/components/schemas/SchemaSample" {
		t.Fatalf("ref = %v", ref)
	}
	o := s.components["SchemaSample"].(map[string]any)
	props := o["properties"].(map[string]any)
	if got, want := slices.Sorted(maps.Keys(props)), []string{"Untag", "bytes", "e", "list", "name", "opt", "payload", "ptr", "tags", "when"}; !slices.Equal(got, want) {
		t.Fatalf("properties = %v, want %v", got, want)
	}
	if got, want := o["required"], []string{"e", "name", "list", "tags", "when", "bytes", "Untag", "payload"}; !reflect.DeepEqual(got, want) {
		t.Errorf("required = %v, want %v", got, want)
	}
	if props["name"].(map[string]any)["description"] != "The name" {
		t.Errorf("name = %v, want its doc tag as description", props["name"])
	}
	if props["ptr"].(map[string]any)["$ref"] != "#/components/schemas/SchemaInner" {
		t.Errorf("ptr = %v, want a ref to SchemaInner", props["ptr"])
	}
	if props["when"].(map[string]any)["format"] != "date-time" || props["bytes"].(map[string]any)["contentEncoding"] != "base64" {
		t.Errorf("when = %v, bytes = %v", props["when"], props["bytes"])
	}

	// A request schema requires nothing, and a type also used in a response
	// gets a component of its own.
	s.request = true
	if ref := s.schema(reflect.TypeFor[schemaSample]()); ref["$ref"] != "#/components/schemas/SchemaSampleInput" {
		t.Fatalf("request ref = %v", ref)
	}
	if _, ok := s.components["SchemaSampleInput"].(map[string]any)["required"]; ok {
		t.Error("a request schema lists required fields")
	}
}

// Every component built from a Go type has exactly the fields encoding/json
// writes for it, so a field added to a request or response struct is in the
// spec, and one only in the spec fails here.
func TestOpenAPIComponentsMatchTheirStructs(t *testing.T) {
	s := newSchemaSet()
	openAPISpec(s)
	if len(s.names) < 50 {
		t.Fatalf("only %d components from Go types", len(s.names))
	}
	for name, typ := range s.names {
		var want []string
		for _, f := range jsonFields(typ) {
			want = append(want, f.name)
		}
		props, _ := s.components[name].(map[string]any)["properties"].(map[string]any)
		if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Errorf("%s (%s): properties %v, want the JSON fields %v", name, typ, got, want)
		}
	}
}

// postsWithoutBody are the POST operations whose handlers read no body.
var postsWithoutBody = map[string]bool{
	"/v1/github/oauth":                       true,
	"/v1/boxes/{id}/wake":                    true,
	"/v1/boxes/{id}/sleep":                   true,
	"/v1/boxes/{id}/desktop/install":         true,
	"/v1/boxes/{id}/threads/{n}/resume":      true,
	"/v1/workers/{id}/drain":                 true,
	"/v1/workers/{id}/undrain":               true,
	"/v1/credential-profiles/{name}/default": true,
	"/v1/github/accounts/{login}/main":       true,
	"/v1/operations/{id}/cancel":             true,
	"/v1/boxes/{id}/runs/{run}/stop":         true,
	"/v1/operations/{id}/give-up":            true,
	"/v1/notify/test":                        true,
	"/v1/webhooks/{id}/test":                 true,
}

// Every operation says what its success response holds, and every POST, PUT
// and PATCH what body it takes.
func TestOpenAPIOperationsHaveSchemas(t *testing.T) {
	spec := openAPISpec(newSchemaSet())
	for path, ops := range spec["paths"].(map[string]any) {
		for method, raw := range ops.(map[string]any) {
			op := raw.(map[string]any)
			switch method {
			case "post", "put", "patch":
				if _, ok := op["requestBody"]; !ok && !postsWithoutBody[path] {
					t.Errorf("%s %s has no request body", method, path)
				}
			}
			for code, r := range op["responses"].(map[string]any) {
				if code == "default" || code[0] != '2' || code == "204" {
					continue
				}
				if _, ok := r.(map[string]any)["content"]; !ok {
					t.Errorf("%s %s: %s response has no content", method, path, code)
				}
			}
		}
	}
}
