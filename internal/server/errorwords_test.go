package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// An error made here is read in the console, over /v1 and by an agent over MCP
// as much as in a terminal, so it says what to do in words.
func TestErrorsNameNoCommand(t *testing.T) {
	// Machines are set up with the CLI alone, and only the CLI makes the call
	// the last one answers.
	allowed := []string{"hutch machine", "hutch setup", "hutch config set", "--machine", "--on", "hutch user sync"}
	// The flags of those machine commands.
	machineFlags := []string{"--lost", "--from-backup", "--name"}
	command := regexp.MustCompile(`hutch config set|hutch [a-z<%][\w<>%-]*( sync)?|(?:^|[^\w-])(--[a-z][a-z-]*)`)
	// Calls whose strings are errors, or end up in one.
	makes := regexp.MustCompile(`^(errors\.New|fmt\.Errorf|rpc\.Errorf|fmt\.Sprintf|writeJSONError(Code)?|invalidParams)$`)
	// What runs a program, or is run by one, takes flags.
	argv := regexp.MustCompile(`\bgit |\bgh |\bsudo |#!|\$\(|\$1| -j `)

	for _, dir := range []string{".", "../config", "../worker", "../keys", "../durable"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no Go files in %s: %v", dir, err)
		}
		fset := token.NewFileSet()
		var parsed []*ast.File
		consts := map[string]ast.Expr{}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			a, err := parser.ParseFile(fset, f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			parsed = append(parsed, a)
			ast.Inspect(a, func(n ast.Node) bool {
				if v, ok := n.(*ast.ValueSpec); ok && len(v.Values) == len(v.Names) {
					for i, name := range v.Names {
						consts[name.Name] = v.Values[i]
					}
				}
				return true
			})
		}
		var check func(e ast.Node)
		check = func(e ast.Node) {
			ast.Inspect(e, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					if v, ok := consts[x.Name]; ok {
						if lit, ok := v.(*ast.BasicLit); ok {
							check(lit)
						}
					}
				case *ast.BasicLit:
					s, err := strconv.Unquote(x.Value)
					if x.Kind != token.STRING || err != nil || argv.MatchString(s) {
						return true
					}
					for _, m := range command.FindAllStringSubmatch(s, -1) {
						found := m[0]
						if m[2] != "" {
							found = m[2]
						}
						machine := strings.Contains(s, "hutch machine") && slices.Contains(machineFlags, found)
						if !machine && !slices.Contains(allowed, found) {
							t.Errorf("%s: an error names %q: %q", fset.Position(x.Pos()), found, s)
						}
					}
				}
				return true
			})
		}
		for _, a := range parsed {
			ast.Inspect(a, func(n ast.Node) bool {
				// Doctor's findings are advice for whoever runs the machine, not errors.
				if strings.HasPrefix(filepath.Base(fset.Position(a.Pos()).Filename), "doctor") {
					return false
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch f := call.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					if x, ok := f.X.(*ast.Ident); ok {
						name = x.Name + "." + f.Sel.Name
					}
				}
				if makes.MatchString(name) {
					for _, arg := range call.Args {
						check(arg)
					}
				}
				return true
			})
		}
	}
}
