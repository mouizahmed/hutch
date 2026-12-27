//go:build linux

package main

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/server"
)

// retired are names that mustn't come back where people see them. There are no
// named snapshots yet: whatever adds them drops "snapshot", and only that.
var retired = []string{
	"snapshot",
	"template snapshot", "template-snapshot", "template_snapshot", "build_snapshot",
	"from_state", "from-box", "from_box", "fork_now", "--cpus", "--mem ",
}

func TestRetiredNamesStayOut(t *testing.T) {
	check := func(where, text string) {
		t.Helper()
		text = strings.ToLower(text)
		for _, name := range retired {
			if i := strings.Index(text, name); i >= 0 {
				t.Errorf("%s says %q: …%s…", where, name, text[max(0, i-60):min(len(text), i+60)])
			}
		}
	}

	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		text := []string{c.Use, c.Short, c.Long, c.Example, strings.Join(c.Aliases, " ")}
		c.LocalFlags().VisitAll(func(f *pflag.Flag) { text = append(text, "--"+f.Name+" "+f.Usage) })
		check(c.CommandPath(), strings.Join(text, "\n"))
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(newRoot())

	s, err := server.New(server.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	spec := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(spec, httptest.NewRequest("GET", "http://127.0.0.1/v1/openapi.json", nil))
	if spec.Code != 200 {
		t.Fatalf("openapi.json: %d %s", spec.Code, spec.Body)
	}
	check("/v1/openapi.json", spec.Body.String())

	// hutchd's tools, and the ones hutch mcp adds to them.
	hutchd := mcpserver.New(nil, "")
	tools, _ := mcpserver.NewProxy(func(ctx context.Context, msg []byte) ([]byte, error) {
		reply, _ := hutchd.HandleMessage(ctx, msg)
		return reply, nil
	}, handoffTools(&mcpConn{})...).HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	for _, want := range []string{"hutch_create_box", "hutch_move_to_box"} {
		if !strings.Contains(string(tools), want) {
			t.Fatalf("tools/list lacks %s: %s", want, tools)
		}
	}
	check("the MCP tool list", string(tools))

	root := os.DirFS("../..")
	for _, dir := range []string{"README.md", "docs", "examples"} {
		err := fs.WalkDir(root, dir, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && (path == "docs/releases" || path == "docs/spikes"):
				return fs.SkipDir
			case d.IsDir() || !slices.Contains([]string{".md", ".mdx", ".json", ".sh"}, filepath.Ext(path)):
				return nil
			}
			data, err := fs.ReadFile(root, path)
			check(path, string(data))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
