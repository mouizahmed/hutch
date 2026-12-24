package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
)

// mcpCall calls a tool over /mcp with a token, returning its structured result,
// or the text of the error it answered with.
func (v *repoVM) mcpCall(token, tool string, args map[string]any) (map[string]any, string) {
	v.t.Helper()
	body := wantStatus(v.t, doHTTPJSON(v.t, http.MethodPost, v.url+"/mcp", token, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}), http.StatusOK, tool)
	var reply struct {
		Result struct {
			Structured map[string]any `json:"structuredContent"`
			Content    []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		v.t.Fatalf("%s: %v: %s", tool, err, body)
	}
	switch {
	case reply.Error != nil:
		return nil, reply.Error.Message
	case reply.Result.IsError:
		return nil, reply.Result.Content[0].Text
	}
	return reply.Result.Structured, ""
}

func TestMCPEnvironmentTools(t *testing.T) {
	v := newRepoVM(t, "app", "private")
	ok := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		out, failed := v.mcpCall(v.token, tool, args)
		if failed != "" {
			t.Fatalf("%s: %s", tool, failed)
		}
		return out
	}
	text := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	ok("hutch_create_environment", map[string]any{"name": "sand", "recipe": map[string]any{"on-create.sh": "true\n"}})
	ok("hutch_create_environment", map[string]any{"name": "third", "isolated": true})
	ok("hutch_create_environment", map[string]any{"slug": "multi", "recipe_source": "hutch", "repos": []map[string]any{
		{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/private", "path": "private"}}})
	if _, failed := v.mcpCall(v.token, "hutch_create_environment", map[string]any{"name": "sand", "slug": "sand"}); !strings.Contains(failed, "taken") {
		t.Fatalf("duplicate = %q", failed)
	}
	// A build goes on as an operation; the environment is there at once.
	built := ok("hutch_create_environment", map[string]any{"name": "built", "mode": "build_snapshot", "recipe": map[string]any{"on-create.sh": "true\n"}})
	id, _ := built["operation"].(string)
	op, _, err := v.s.findOp(id)
	if err != nil || !strings.Contains(text(built), `"slug":"built"`) {
		t.Fatalf("create with a build = %v, %v", built, err)
	}
	<-op.done
	if _, err := op.outcome(); err != nil {
		t.Fatal(err)
	}

	list := text(ok("hutch_list_environments", nil))
	for _, want := range []string{`"slug":"sand"`, `"isolated":true`, `"slug":"multi"`, `"recipe_source":"hutch"`, `"config_version":1`} {
		if !strings.Contains(list, want) {
			t.Errorf("list has no %s: %s", want, list)
		}
	}

	repos := func(args map[string]any) []string {
		t.Helper()
		args["environment"] = "multi"
		var e api.Environment
		b, _ := json.Marshal(ok("hutch_update_environment_repos", args))
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, r := range e.Repos {
			paths = append(paths, r.Path)
		}
		return paths
	}
	if got := repos(map[string]any{"remove": "private"}); !slices.Equal(got, []string{"."}) {
		t.Fatalf("remove: %v", got)
	}
	if got := repos(map[string]any{"add": map[string]any{"repo": "github.com/acme/private"}}); !slices.Equal(got, []string{".", "private"}) {
		t.Fatalf("add: %v", got)
	}
	if got := repos(map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/app"}}}); !slices.Equal(got, []string{"."}) {
		t.Fatalf("set: %v", got)
	}
	if _, failed := v.mcpCall(v.token, "hutch_update_environment_repos", map[string]any{"environment": "multi"}); !strings.Contains(failed, "exactly one") {
		t.Fatalf("nothing to change = %q", failed)
	}

	read := ok("hutch_read_recipe_file", map[string]any{"environment": "sand", "path": "on-create.sh"})
	if read["source"] != "hutch" || read["text"] != "true\n" {
		t.Fatalf("read = %v", read)
	}
	write := map[string]any{"environment": "sand", "path": "on-create.sh", "text": "echo hi\n", "sha": read["sha"]}
	ok("hutch_write_recipe_file", write)
	if _, failed := v.mcpCall(v.token, "hutch_write_recipe_file", write); !strings.Contains(failed, "changed") {
		t.Fatalf("stale write = %q", failed)
	}

	// Boxes in blank and isolated environments.
	v.snapshot("sand", map[string]any{})
	ok("hutch_create_box", map[string]any{"id": "blank", "environment": "sand"})
	v.call(http.MethodPatch, "/v1/environments/sand", map[string]any{"isolated": true}, http.StatusOK)
	applied := text(ok("hutch_apply_environment_config", map[string]any{"environment": "sand"}))
	if !strings.Contains(applied, `"box":"blank"`) {
		t.Fatalf("applied = %s", applied)
	}
	v.snapshot("sand", map[string]any{})
	if plan := ok("hutch_create_box", map[string]any{"environment": "sand", "dry_run": true}); plan["egress"] != string(keys.EgressDeny) {
		t.Fatalf("plan = %v", plan)
	}
	ok("hutch_create_box", map[string]any{"id": "sealed", "environment": "sand"})
	v.clean("sealed", keys.EgressDeny)
	detail := text(ok("hutch_get_environment", map[string]any{"environment": "sand"}))
	for _, want := range []string{`"templates":[`, `"active_boxes":[`, `"sealed"`} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail has no %s: %s", want, detail)
		}
	}

	// Below admin: reading and creating, but nothing that changes one there is.
	writer, err := v.s.createToken(api.TokenCreateParams{Name: "writer", Scopes: []string{"boxes:read", "boxes:write"}})
	if err != nil {
		t.Fatal(err)
	}
	for tool, args := range map[string]map[string]any{
		"hutch_update_environment_repos": {"environment": "multi", "remove": "."},
		"hutch_apply_environment_config": {"environment": "sand"},
		"hutch_read_recipe_file":         {"environment": "sand", "path": "on-create.sh"},
		"hutch_write_recipe_file":        {"environment": "sand", "path": "on-create.sh", "text": "x"},
	} {
		if _, failed := v.mcpCall(writer.Secret, tool, args); !strings.Contains(failed, "forbidden") {
			t.Errorf("%s as writer = %q", tool, failed)
		}
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPatch, v.url+"/v1/environments/sand", writer.Secret, map[string]any{"isolated": false}), http.StatusForbidden, "writer un-isolates")
	wantStatus(t, doHTTPJSON(t, http.MethodDelete, v.url+"/v1/environments/sand", writer.Secret, nil), http.StatusForbidden, "writer deletes")

	scoped, err := v.s.createToken(api.TokenCreateParams{Name: "scoped", Scopes: []string{"boxes:read", "boxes:write"}, Environment: "multi"})
	if err != nil {
		t.Fatal(err)
	}
	if out, failed := v.mcpCall(scoped.Secret, "hutch_list_environments", nil); failed != "" || strings.Contains(text(out), `"slug":"sand"`) {
		t.Errorf("scoped list = %v, %q", out, failed)
	}
	for _, tool := range []string{"hutch_get_environment", "hutch_create_environment"} {
		args := map[string]any{"environment": "sand"}
		if tool == "hutch_create_environment" {
			args = map[string]any{"name": "nope"}
		}
		if _, failed := v.mcpCall(scoped.Secret, tool, args); !strings.Contains(failed, "forbidden") {
			t.Errorf("%s as scoped = %q", tool, failed)
		}
	}
}

func TestMCPRecipeFileInRepository(t *testing.T) {
	s, g := recipeServer(t)
	e, err := s.addEnvironment(t.Context(), api.EnvironmentParams{Slug: "bob", RecipeSource: api.RecipeRepo,
		GitHub: "bob", Repos: []api.EnvironmentRepo{{Repo: "github.com/bob/app"}}})
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.branches["main"] = "make\n"
	g.mu.Unlock()
	b := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"admin"}}}
	got, err := b.ReadRecipeFile(t.Context(), e.Slug, "", "on-create.sh", "")
	read, isFile := got.(recipeFileHTTPResponse)
	if err != nil || !isFile || read.Source != api.RecipeRepo || read.Text != "make\n" {
		t.Fatalf("read = %+v, %v", got, err)
	}
	saved, err := b.WriteRecipeFile(t.Context(), mcpserver.WriteRecipeFileRequest{Environment: e.Slug, Path: "on-create.sh", Text: "make all\n", SHA: read.SHA})
	if done, isSaved := saved.(recipeSavedHTTPResponse); err != nil || !isSaved || done.PullRequest == "" || done.Source != api.RecipeRepo {
		t.Fatalf("write = %+v, %v", saved, err)
	}
}
