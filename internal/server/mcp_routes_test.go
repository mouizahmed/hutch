package server

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

var pathName = regexp.MustCompile(`\{(\w+)\}`)

// routeArgs is a value for each {name} of route, and the path they make.
func routeArgs(route string, values map[string]any) (method, path string, args map[string]any) {
	method, path, _ = strings.Cut(route, " ")
	args = map[string]any{}
	path = pathName.ReplaceAllStringFunc(path, func(m string) string {
		name := strings.Trim(m, "{}")
		args[name] = values[name]
		b, _ := json.Marshal(values[name])
		return strings.Trim(string(b), `"`)
	})
	return method, path, args
}

func mcpText(t *testing.T, url, token, tool string, args map[string]any) (text string, failed bool) {
	t.Helper()
	body := wantStatus(t, doHTTPJSON(t, http.MethodPost, url+"/mcp", token, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}), http.StatusOK, tool)
	var reply struct {
		Result *struct {
			Content []struct{ Text string }
			IsError bool `json:"isError"`
		}
		Error *struct{ Message string }
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("%s: %v: %s", tool, err, body)
	}
	if reply.Result == nil {
		return reply.Error.Message, true
	}
	return reply.Result.Content[0].Text, reply.Result.IsError
}

func TestMCPRouteToolsAreRefusedAsTheirRoutes(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)
	// Without a repository, what a token may do fetches nothing from GitHub.
	if err := s.store.setEnvironmentRepos("github.com/acme/alpha", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.ops.running.Wait)
	op, err := s.startOp(api.OpResize, "alpha-box", func(ctx context.Context, _ *rpc.Out) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(op.cancel)

	token := func(name string, p api.TokenCreateParams) string {
		p.Name = name
		res, err := s.createToken(p)
		if err != nil {
			t.Fatal(err)
		}
		return res.Secret
	}
	all := []string{"boxes:read", "boxes:write", "exec", "run", "logins"}
	kinds := map[string]string{
		"no scope":                 token("none", api.TokenCreateParams{Scopes: []string{"events"}}),
		"other box":                token("box", api.TokenCreateParams{Scopes: all, Boxes: []string{"beta-box"}}),
		"other box, admin":         token("box-admin", api.TokenCreateParams{Scopes: []string{"admin"}, Boxes: []string{"beta-box"}}),
		"other environment":        token("env", api.TokenCreateParams{Scopes: all, Environment: "beta"}),
		"other environment, admin": token("env-admin", api.TokenCreateParams{Scopes: []string{"admin"}, Environment: "beta"}),
	}
	values := map[string]any{"box": "alpha-box", "environment": "alpha", "thread": 1, "port": 80, "commit": "abcd", "index": 0, "id": op.info.ID}

	for _, tool := range mcpserver.RouteTools() {
		for _, name := range slices.Sorted(maps.Keys(tool.Routes)) {
			method, path, args := routeArgs(tool.Routes[name], values)
			body := map[string]any{}
			switch {
			case tool.Name == "hutch_box_network" && name == "set":
				args["egress"], body["egress"] = "deny", "deny"
			case tool.Name == "hutch_cancel_operation":
				args["give_up"] = name == "give_up"
			case len(tool.Routes) > 1 && tool.Name != "hutch_box_ports" && tool.Name != "hutch_box_network":
				args["operation"] = name
			}
			if tool.Name == "hutch_environment_secrets" && name == "delete" {
				args["path"], path = ".env", path+"?path=.env"
			}
			var send any
			if method != http.MethodGet && method != http.MethodDelete {
				send = body
			}
			for kind, secret := range kinds {
				what := tool.Name + " " + name + " with " + kind
				resp := doHTTPJSON(t, method, ts.URL+path, secret, send)
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				refused := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound
				// An environment's route doesn't ask which boxes a token is limited to.
				_, onBox := args["box"]
				_, onOp := args["id"]
				if !refused && (!strings.HasPrefix(kind, "other box") || onBox || onOp) {
					t.Errorf("%s: the route answered %d %s, want a refusal", what, resp.StatusCode, raw)
					continue
				}
				got, failed := mcpText(t, ts.URL, secret, tool.Name, args)
				if !refused {
					if strings.Contains(got, "forbidden") {
						t.Errorf("%s: refused %q, which the route isn't", what, got)
					}
					continue
				}
				var want struct{ Error string }
				if err := json.Unmarshal(raw, &want); err != nil || !failed || got != want.Error {
					t.Errorf("%s: tool says %q (error %v), the route %s", what, got, failed, raw)
				}
			}
		}
	}
}

func TestMCPSecretFilesNeverReturnContents(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(args map[string]any) string {
		t.Helper()
		args["environment"] = "alpha"
		text, failed := mcpText(t, ts.URL, admin.Secret, "hutch_environment_secrets", args)
		if failed || strings.Contains(text, "hunter2") || strings.Contains(text, "aHVudGVyMg") {
			t.Fatalf("%v answered (error %v) %s", args, failed, text)
		}
		return text
	}
	call(map[string]any{"operation": "set", "path": ".env", "text": "hunter2"})
	if files, _, err := s.environmentSecretFiles("github.com/acme/alpha"); err != nil || len(files) != 1 || string(files[0].Data) != "hunter2" {
		t.Fatalf("stored %v, %v", files, err)
	}
	if got := call(map[string]any{"operation": "list"}); !strings.Contains(got, ".env") {
		t.Fatalf("list = %s", got)
	}
	call(map[string]any{"operation": "delete", "path": ".env"})
	if files, _, err := s.environmentSecretFiles("github.com/acme/alpha"); err != nil || len(files) != 0 {
		t.Fatalf("after delete: %v, %v", files, err)
	}
}

func TestMCPLongRouteToolsReturnTheirOperation(t *testing.T) {
	release := make(chan struct{})
	s, ts := setupEnvironmentTokenTestServer(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.ops.running.Wait)
	// Another operation on the box holds it, so the resize can't have ended.
	_, unhold, err := s.hold(t.Context(), "alpha-box", holdOpen, "held by the test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(release); unhold() })

	text, failed := mcpText(t, ts.URL, admin.Secret, "hutch_resize_box", map[string]any{"box": "alpha-box", "vcpus": 4})
	var out struct{ Operation string }
	if err := json.Unmarshal([]byte(text), &out); err != nil || failed || out.Operation == "" {
		t.Fatalf("resize = %s (error %v)", text, failed)
	}
	op, info, err := s.findOp(out.Operation)
	if err != nil || info.Kind != api.OpResize || info.Box != "alpha-box" || info.State != api.OperationRunning {
		t.Fatalf("operation = %+v, %v", info, err)
	}
	op.cancel()

	if _, failed := mcpText(t, ts.URL, admin.Secret, "hutch_box_network", map[string]any{"box": "alpha-box", "wake": "1"}); !failed {
		t.Fatal("an argument the tool doesn't have was taken")
	}
}

// Every /v1 route on boxes, environments, snapshots, templates and operations
// has a tool, or is in the table of docs/api-and-mcp.md with why not.
func TestEveryBoxAndEnvironmentRouteHasATool(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mux := s.apiRoutes()
	// The tools that aren't a RouteTool.
	covered := map[string]string{
		"GET /v1/boxes": "hutch_list_boxes", "POST /v1/boxes": "hutch_create_box", "POST /v1/boxes/batch": "hutch_create_boxes", "POST /v1/run": "hutch_run_once",
		"GET /v1/boxes/{id}": "hutch_get_box", "DELETE /v1/boxes/{id}": "hutch_remove_box",
		"POST /v1/boxes/{id}/wake": "hutch_wake_box", "POST /v1/boxes/{id}/sleep": "hutch_sleep_box", "POST /v1/boxes/{id}/fork": "hutch_fork_box",
		"POST /v1/boxes/{id}/exec": "hutch_exec", "GET /v1/boxes/{id}/commands/{cid}": "hutch_get_command", "POST /v1/boxes/{id}/run": "hutch_run_agent",
		"GET /v1/boxes/{id}/files": "hutch_read_file", "PUT /v1/boxes/{id}/files": "hutch_write_file",
		"GET /v1/snapshots": "hutch_list_snapshots", "GET /v1/snapshots/{name}": "hutch_list_snapshots",
		"POST /v1/snapshots": "hutch_save_snapshot", "DELETE /v1/snapshots/{name}": "hutch_remove_snapshot",
		"GET /v1/environments": "hutch_list_environments", "POST /v1/environments": "hutch_create_environment",
		"GET /v1/environments/{id}": "hutch_get_environment", "PUT /v1/environments/{id}/repos": "hutch_update_environment_repos",
		"POST /v1/environments/{id}/repos": "hutch_update_environment_repos", "DELETE /v1/environments/{id}/repos": "hutch_update_environment_repos",
		"POST /v1/environments/{id}/apply-config": "hutch_apply_environment_config",
		"GET /v1/environments/{id}/recipe/file":   "hutch_read_recipe_file", "PUT /v1/environments/{id}/recipe/file": "hutch_write_recipe_file",
		"GET /v1/environments/{id}/recipe/revisions": "hutch_restore_recipe", "POST /v1/environments/{id}/recipe/restore": "hutch_restore_recipe",
		"POST /v1/environments/{id}/recipe/import":           "hutch_import_recipe",
		"DELETE /v1/environments/{id}/templates/{version}":   "hutch_remove_template_version",
		"POST /v1/environments/{id}/templates/{version}/use": "hutch_use_template_version",
		"GET /v1/operations":                                 "hutch_list_operations", "GET /v1/operations/{id}": "hutch_get_operation",
	}
	list, _ := mcpserver.New(nil, "").HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	for route, tool := range covered {
		if !strings.Contains(string(list), `"name":"`+tool+`"`) {
			t.Errorf("%s: there is no tool %s", route, tool)
		}
	}
	values := map[string]any{"box": "b", "environment": "e", "thread": 1, "port": 80, "commit": "abcd", "index": 0, "id": "o"}
	for _, tool := range mcpserver.RouteTools() {
		for _, route := range tool.Routes {
			method, path, _ := routeArgs(route, values)
			_, pattern := mux.Handler(httptest.NewRequest(method, path, nil))
			if !strings.HasPrefix(pattern, method+" /v1/") {
				t.Errorf("%s calls %s, which no route serves (%q)", tool.Name, route, pattern)
			}
			covered[pattern] = tool.Name
		}
	}

	docs, err := os.ReadFile("../../docs/api-and-mcp.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(docs), "### Routes without a tool")
	if !found {
		t.Fatal("docs/api-and-mcp.md has no list of routes without a tool")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	left := map[string]bool{}
	for _, row := range regexp.MustCompile(`(?m)^\| (`+"`"+`.*?) \| (.*) \|$`).FindAllStringSubmatch(section, -1) {
		for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(row[1], -1) {
			left[m[1]] = strings.TrimSpace(row[2]) != ""
		}
	}

	routes := registeredRoutes(t)
	ours := regexp.MustCompile(`/v1/(boxes|environments|snapshots|templates|operations|run)($|/)`)
	for route := range routes {
		if !ours.MatchString(route) {
			continue
		}
		switch {
		case covered[route] == "" && !left[route]:
			t.Errorf("%s is new: give it a tool, or add it to \"Routes without a tool\" in docs/api-and-mcp.md with why", route)
		case covered[route] != "" && left[route]:
			t.Errorf("%s has %s and is also listed as having none", route, covered[route])
		}
	}
	for route := range left {
		if !routes[route] {
			t.Errorf("docs/api-and-mcp.md lists %s, which isn't a route", route)
		}
	}
}
