package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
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

// mcpTool calls tool as tok, as /mcp does; a refusal is the error.
func mcpTool(t *testing.T, s *Server, tok *api.APIToken, tool string, args map[string]any) (string, error) {
	t.Helper()
	msg := mustJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	raw, _ := mcpserver.New(&tokenMCPBackend{s: s, tok: tok}, "test").HandleMessage(t.Context(), msg)
	var reply struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool `json:"isError"`
		}
		Error *struct{ Message string }
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatalf("%s: %v: %s", tool, err, raw)
	}
	if reply.Error != nil {
		return "", errors.New(reply.Error.Message)
	}
	if reply.Result.IsError {
		return "", errors.New(reply.Result.Content[0].Text)
	}
	return reply.Result.Content[0].Text, nil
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
	values := map[string]any{"box": "alpha-box", "environment": "alpha", "thread": 1, "port": 80, "commit": "abcd", "index": 0, "id": op.info.ID, "name": "alpha-box", "version": 1}
	// What a tool must be given beside its path, and its route with it.
	given := map[string]map[string]any{
		"hutch_create_boxes":      {"count": 1},
		"hutch_run_once":          {"command": "true"},
		"hutch_run_agent":         {"prompt": "hi"},
		"hutch_read_file":         {"path": "x"},
		"hutch_write_file":        {"path": "x", "content": "x"},
		"hutch_save_snapshot":     {"box": "alpha-box", "name": "before"},
		"hutch_read_recipe_file":  {"path": "on-create.sh"},
		"hutch_write_recipe_file": {"path": "on-create.sh", "text": "true"},
	}
	// These answer a token what it may see of a list, or box by box, rather than
	// refuse it.
	filtered := []string{"hutch_list_boxes", "hutch_list_environments", "hutch_list_snapshots", "hutch_list_operations", "hutch_create_boxes"}

	for _, tool := range mcpserver.RouteTools() {
		for _, name := range slices.Sorted(maps.Keys(tool.Routes)) {
			method, path, args := routeArgs(tool.Routes[name], values)
			body := map[string]any{}
			maps.Copy(args, given[tool.Name])
			maps.Copy(body, given[tool.Name])
			switch {
			case tool.Name == "hutch_update_environment_repos":
				switch name {
				case "set":
					args["repos"], body["repos"] = []any{}, []any{}
				case "add":
					args["add"], body["repo"] = map[string]any{"repo": "github.com/acme/alpha"}, "github.com/acme/alpha"
				case "remove":
					args["remove"], path = "x", path+"?path=x"
				}
			case tool.Name == "hutch_restore_recipe":
				if name == "restore" {
					args["revision"], body["revision"] = 1, 1
				}
			case tool.Name == "hutch_box_network" && name == "set":
				args["egress"], body["egress"] = "deny", "deny"
			case tool.Name == "hutch_box_ports" && name != "status" && name != "link":
				args[name] = true
			case tool.Name == "hutch_desktop":
				args["screenshot"], args["tool"], body["tool"] = name == "screenshot", "apps", "apps"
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
				onOp := strings.Contains(path, "/operations/")
				if !refused && (!strings.HasPrefix(kind, "other box") || onBox || onOp) && (kind == "no scope" || !slices.Contains(filtered, tool.Name)) {
					t.Errorf("%s: the route answered %d %s, want a refusal", what, resp.StatusCode, raw)
					continue
				}
				got, failed := mcpText(t, ts.URL, secret, tool.Name, args)
				if !refused {
					if strings.Contains(got, "forbidden") != strings.Contains(string(raw), "forbidden") {
						t.Errorf("%s: tool says %q, the route %s", what, got, raw)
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
