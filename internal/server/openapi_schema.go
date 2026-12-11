package server

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
)

// schemaSet turns Go types into OpenAPI 3.1 schemas by reading their JSON
// tags, so the spec says what encoding/json reads and writes. A named struct
// becomes a component and is referred to by $ref; the rest are inlined.
//
// A response schema lists the fields without omitempty as required. A request
// schema lists none: decoding leaves a missing field at its zero value, and
// the handler says which it needs. A type used both ways gets one component of
// each, the request one named with Input.
type schemaSet struct {
	components map[string]any
	names      map[string]reflect.Type // component name -> the type it holds
	request    bool                    // building request schemas
	responses  map[reflect.Type]bool   // named types reached by a response
}

func newSchemaSet() *schemaSet {
	return &schemaSet{components: map[string]any{}, names: map[string]reflect.Type{}, responses: map[reflect.Type]bool{}}
}

var (
	timeType    = reflect.TypeFor[time.Time]()
	rawJSONType = reflect.TypeFor[json.RawMessage]()
)

// componentNames names the types whose Go names would collide or read badly.
var componentNames = map[reflect.Type]string{
	reflect.TypeFor[headless.Usage]():       "RunUsage",
	reflect.TypeFor[headless.Event]():       "RunEvent",
	reflect.TypeFor[guestproto.Status]():    "GuestStatus",
	reflect.TypeFor[guestproto.GitStatus](): "GuestGitStatus",
}

// componentName is t's name in components/schemas: its Go name, exported,
// without the HTTP its server-side request and response types carry.
func componentName(t reflect.Type) string {
	if n, ok := componentNames[t]; ok {
		return n
	}
	n := t.Name()
	n = strings.TrimPrefix(n, "http")
	n = strings.ReplaceAll(n, "HTTP", "")
	if strings.HasSuffix(n, "Resp") {
		n += "onse"
	}
	r := []rune(n)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// schema is t's schema, registering the named structs it reaches.
func (s *schemaSet) schema(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case rawJSONType:
		return map[string]any{}
	}
	if implements[json.Marshaler](t) {
		panic(fmt.Sprintf("openapi: %s marshals itself; give it a schema by hand", t))
	}
	if implements[encoding.TextMarshaler](t) {
		return map[string]any{"type": "string"}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Interface:
		return map[string]any{}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": s.schema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": s.schema(t.Elem())}
	case reflect.Struct:
		if t.Name() == "" {
			return s.object(t)
		}
		return map[string]any{"$ref": "#/components/schemas/" + s.register(t)}
	default:
		panic(fmt.Sprintf("openapi: no schema for %s", t))
	}
}

// register adds the named struct t to the components, once, and returns its name.
func (s *schemaSet) register(t reflect.Type) string {
	name := componentName(t)
	if s.request && s.responses[t] {
		name += "Input"
	}
	if !s.request {
		s.responses[t] = true
	}
	if prev, ok := s.names[name]; ok {
		if prev != t {
			panic(fmt.Sprintf("openapi: %s and %s are both component %s; name one in componentNames", prev, t, name))
		}
		return name
	}
	s.names[name] = t
	s.components[name] = nil // reserve it: t may refer to itself
	s.components[name] = s.object(t)
	return name
}

// object is struct t's schema: one property per field encoding/json writes,
// with an embedded struct's fields promoted.
func (s *schemaSet) object(t reflect.Type) map[string]any {
	props := map[string]any{}
	var required []string
	for _, f := range jsonFields(t) {
		p := s.schema(f.typ)
		if f.doc != "" {
			p = withDescription(p, f.doc)
		}
		props[f.name] = p
		if !f.omitempty && !s.request {
			required = append(required, f.name)
		}
	}
	o := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

// withDescription adds a description, wrapping a $ref, which takes no siblings
// in every generator.
func withDescription(p map[string]any, doc string) map[string]any {
	if _, ok := p["$ref"]; ok {
		return map[string]any{"allOf": []any{p}, "description": doc}
	}
	p["description"] = doc
	return p
}

type jsonField struct {
	name      string
	typ       reflect.Type
	omitempty bool
	doc       string // the field's doc tag
}

// jsonFields lists the fields encoding/json writes for struct t, in order,
// with embedded structs' fields promoted. It doesn't apply encoding/json's
// rule for two promoted fields of one name; hutch's types have none.
func jsonFields(t reflect.Type) []jsonField {
	var out []jsonField
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				out = append(out, jsonFields(ft)...)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		typ := f.Type
		if strings.Contains(opts, "string") {
			typ = reflect.TypeFor[string]()
		}
		out = append(out, jsonField{name: name, typ: typ, omitempty: strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"), doc: f.Tag.Get("doc")})
	}
	return out
}

func implements[I any](t reflect.Type) bool {
	i := reflect.TypeFor[I]()
	return t.Implements(i) || reflect.PointerTo(t).Implements(i)
}
