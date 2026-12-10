package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// constValues is the string values of api.go's constants of the given type.
func constValues(t *testing.T, typ string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "api.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var vals []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != typ {
				continue
			}
			s, err := strconv.Unquote(vs.Values[0].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			vals = append(vals, s)
		}
	}
	return vals
}

// tsUnion is the members of the console's `export type name = "a" | "b";`.
func tsUnion(t *testing.T, name string) []string {
	t.Helper()
	src, err := os.ReadFile("../../web/src/lib/api.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export type ` + name + ` =([^;]*);`).FindSubmatch(src)
	if m == nil {
		t.Fatalf("web/src/lib/api.ts has no type %s", name)
	}
	var vals []string
	for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(m[1], -1) {
		vals = append(vals, string(q[1]))
	}
	return vals
}

// The console's state unions must list the states hutchd sends, no more and no fewer.
func TestConsoleStatesMatchAPI(t *testing.T) {
	for _, c := range []struct{ goType, tsType string }{
		{"BoxState", "BoxState"},
		{"ThreadStatus", "ThreadState"},
	} {
		want, got := constValues(t, c.goType), tsUnion(t, c.tsType)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("web/src/lib/api.ts %s = [%s], api.%s = [%s]", c.tsType, strings.Join(got, " "), c.goType, strings.Join(want, " "))
		}
	}
}
