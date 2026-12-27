package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// DecodeStrict is json.Unmarshal of data into *v, refusing a field v has no
// place for by its name, with the one probably meant.
func DecodeStrict(data []byte, v any) error {
	var tree any
	if err := json.Unmarshal(data, &tree); err != nil {
		return err
	}
	if err := unknownField(tree, reflect.TypeOf(v), ""); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func unknownField(value any, t reflect.Type, at string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return nil
	}
	switch v := value.(type) {
	case []any:
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			for i, e := range v {
				if err := unknownField(e, t.Elem(), fmt.Sprintf("%s[%d].", strings.TrimSuffix(at, "."), i)); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		switch t.Kind() {
		case reflect.Map:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if err := unknownField(v[k], t.Elem(), at+k+"."); err != nil {
					return err
				}
			}
		case reflect.Struct:
			fields := jsonFields(t)
			for _, k := range slices.Sorted(maps.Keys(v)) {
				name := k
				if _, ok := fields[name]; !ok {
					// As encoding/json, which matches names whatever their case.
					for f := range fields {
						if strings.EqualFold(f, k) {
							name = f
						}
					}
				}
				field, ok := fields[name]
				if !ok {
					return UnknownField(at, k, slices.Sorted(maps.Keys(fields)))
				}
				if err := unknownField(v[k], field, at+k+"."); err != nil {
					return err
				}
			}
		default:
		}
	}
	return nil
}

// jsonFields are the fields t is read from JSON into, by name.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		// An embedded struct's fields are listed in their own right.
		if !f.IsExported() || name == "-" || f.Anonymous && name == "" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

// UnknownField refuses the field name at a path, naming the one of known probably meant.
func UnknownField(at, name string, known []string) error {
	msg := fmt.Sprintf("unknown field %q", at+name)
	plain := func(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }
	best, distance := "", 3
	for _, k := range known {
		if d := editDistance(plain(name), plain(k)); d < distance && d < len(plain(k)) {
			best, distance = k, d
		}
	}
	switch {
	case best != "":
		return fmt.Errorf("%s: did you mean %q?", msg, at+best)
	case len(known) == 0:
		return fmt.Errorf("%s: there are no fields here", msg)
	}
	return fmt.Errorf("%s: the fields here are %s", msg, strings.Join(known, ", "))
}

func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}
			diagonal, row[j+1] = row[j+1], min(row[j+1]+1, row[j]+1, diagonal+cost)
		}
	}
	return row[len(b)]
}
