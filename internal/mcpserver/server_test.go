package mcpserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type sent struct {
	request, key, contentType, body string
}

type fakeBackend struct {
	mu            sync.Mutex
	boxes         map[string]BoxInfo
	files         map[string]string
	sent          []sent
	status        int // what Route answers, when not 200
	reply         string
	threads       map[string][]ThreadInfo
	watchCanceled chan struct{}
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		boxes: map[string]BoxInfo{
			"box-1": {ID: "box-1", State: "running", Branch: "main", VCPUs: 4},
			"box-2": {ID: "box-2", State: "sleeping", Branch: "feat/mcp", VCPUs: 2},
		},
		files: map[string]string{},
	}
}

func (f *fakeBackend) Route(_ context.Context, method, target string, header http.Header, body []byte) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{method + " " + target, header.Get("Idempotency-Key"), header.Get("Content-Type"), string(body)})
	if f.status != 0 || f.reply != "" {
		return cmp.Or(f.status, 200), []byte(f.reply), nil
	}
	var v any = map[string]any{}
	path, query, _ := strings.Cut(target, "?")
	switch {
	case strings.HasSuffix(path, "/files") && method == http.MethodPut:
		f.files[query] = string(body)
	case strings.HasSuffix(path, "/files"):
		v = FileContent{Content: f.files[query]}
	case path == "/v1/boxes" && method == http.MethodGet:
		boxes := []BoxInfo{}
		for _, id := range slices.Sorted(maps.Keys(f.boxes)) {
			boxes = append(boxes, f.boxes[id])
		}
		v = boxes
	case method == http.MethodGet && strings.HasPrefix(path, "/v1/boxes/"):
		box, ok := f.boxes[strings.TrimPrefix(path, "/v1/boxes/")]
		if !ok {
			return 404, []byte(`{"error":"no such box"}`), nil
		}
		v = box
	}
	b, err := json.Marshal(v)
	return 200, b, err
}

func (f *fakeBackend) ListProfiles(context.Context) ([]ProfileInfo, error) {
	return []ProfileInfo{{Name: "default", Default: true, DefaultAgent: "claude"}}, nil
}

func (f *fakeBackend) GitDiff(context.Context, string) (GitDiffResult, error) {
	return GitDiffResult{Branch: "main"}, nil
}

func (f *fakeBackend) setState(box, state string, threads ...ThreadInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.boxes[box]
	b.State = state
	f.boxes[box] = b
	if f.threads == nil {
		f.threads = map[string][]ThreadInfo{}
	}
	f.threads[box] = threads
}

// Watch polls: what it reports is the same as an event stream's, only later.
func (f *fakeBackend) Watch(ctx context.Context, box string, state func(BoxInfo, []ThreadInfo) bool) error {
	var last string
	for {
		f.mu.Lock()
		b, ok := f.boxes[box]
		threads := slices.Clone(f.threads[box])
		f.mu.Unlock()
		if !ok {
			return fmt.Errorf("box %q not found", box)
		}
		if now := fmt.Sprint(b, threads); now != last {
			last = now
			if state(b, threads) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			if f.watchCanceled != nil {
				f.watchCanceled <- struct{}{}
			}
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

type decodedRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func callRPC(t *testing.T, srv *Server, payload string) (decodedRPCResponse, bool) {
	t.Helper()
	raw, ok := srv.HandleMessage(context.Background(), []byte(payload))
	if !ok {
		return decodedRPCResponse{}, false
	}
	var resp decodedRPCResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("failed to unmarshal response %q: %v", string(raw), err)
	}
	return resp, true
}

func TestCoreProtocolMethods(t *testing.T) {
	srv := New(newFakeBackend(), "1.2.3")

	t.Run("initialize", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test","version":"0.1"}}}`)
		if !ok {
			t.Fatal("expected response for initialize")
		}
		if resp.Error != nil {
			t.Fatalf("unexpected error: %+v", resp.Error)
		}
		var res initializeResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatalf("unmarshal initialize result: %v", err)
		}
		if res.ProtocolVersion != ProtocolVersion {
			t.Fatalf("protocolVersion = %q, want %q", res.ProtocolVersion, ProtocolVersion)
		}
		if res.ServerInfo.Name != "hutch" || res.ServerInfo.Version != "1.2.3" {
			t.Fatalf("unexpected serverInfo: %+v", res.ServerInfo)
		}
		if res.Capabilities.Tools == nil || res.Capabilities.Resources == nil {
			t.Fatalf("expected tools and resources capabilities, got %+v", res.Capabilities)
		}
	})

	t.Run("ping", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":"p1","method":"ping"}`)
		if !ok || resp.Error != nil {
			t.Fatalf("ping failed: ok=%v err=%+v", ok, resp.Error)
		}
		if string(resp.Result) != "{}" {
			t.Fatalf("ping result = %s, want {}", string(resp.Result))
		}
	})

	t.Run("notifications", func(t *testing.T) {
		for _, method := range []string{"notifications/initialized", "notifications/cancelled"} {
			raw, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","method":"`+method+`"}`))
			if ok || raw != nil {
				t.Fatalf("notification %s returned ok=%v raw=%q, want nil,false", method, ok, string(raw))
			}
		}
	})

	t.Run("protocol errors", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{broken json`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeParseError {
			t.Fatalf("expected -32700 parse error, got ok=%v resp=%+v", ok, resp)
		}

		resp, ok = callRPC(t, srv, `{"jsonrpc":"1.0","id":2,"method":"ping"}`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidRequest {
			t.Fatalf("expected -32600 invalid request, got ok=%v resp=%+v", ok, resp)
		}

		resp, ok = callRPC(t, srv, `{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeMethodNotFound {
			t.Fatalf("expected -32601 method not found, got ok=%v resp=%+v", ok, resp)
		}
	})
}

func TestToolsListSchemas(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")
	resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if !ok || resp.Error != nil {
		t.Fatalf("tools/list failed: ok=%v err=%+v", ok, resp.Error)
	}

	var parsed struct {
		Tools []toolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &parsed); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}

	wantNames := []string{
		"hutch_list_machines",
		"hutch_list_models",
		"hutch_list_providers",
		"hutch_list_profiles",
		"hutch_drain_machine",
		"hutch_undrain_machine",
		"hutch_list_boxes",
		"hutch_get_box",
		"hutch_list_operations",
		"hutch_get_operation",
		"hutch_create_box",
		"hutch_create_boxes",
		"hutch_exec",
		"hutch_run_once",
		"hutch_get_command",
		"hutch_list_runs",
		"hutch_get_run",
		"hutch_stop_run",
		"hutch_run_agent",
		"hutch_read_file",
		"hutch_write_file",
		"hutch_git_diff",
		"hutch_wake_box",
		"hutch_sleep_box",
		"hutch_remove_box",
		"hutch_use_template_version",
		"hutch_remove_template_version",
		"hutch_save_snapshot",
		"hutch_list_snapshots",
		"hutch_remove_snapshot",
		"hutch_read_recipe_file",
		"hutch_write_recipe_file",
		"hutch_import_recipe",
		"hutch_restore_recipe",
		"hutch_fork_box",
		"hutch_wait",
		"hutch_list_mcp_sign_ins",
		"hutch_list_mcp_servers",
		"hutch_list_environments",
		"hutch_get_environment",
		"hutch_create_environment",
		"hutch_update_environment_repos",
		"hutch_apply_environment_config",
		"hutch_update_environment",
		"hutch_remove_environment",
		"hutch_environment_secrets",
		"hutch_recipe_files",
		"hutch_template",
		"hutch_resize_box",
		"hutch_move_box",
		"hutch_update_box",
		"hutch_box_network",
		"hutch_box_ports",
		"hutch_desktop",
		"hutch_terminal",
		"hutch_git",
		"hutch_add_repo",
		"hutch_cancel_operation",
	}
	if len(parsed.Tools) != len(wantNames) {
		t.Fatalf("got %d tools, want %d", len(parsed.Tools), len(wantNames))
	}

	byName := make(map[string]toolDefinition, len(parsed.Tools))
	for _, td := range parsed.Tools {
		byName[td.Name] = td
	}

	for _, name := range wantNames {
		td, exists := byName[name]
		if !exists {
			t.Fatalf("missing tool %q", name)
		}
		if strings.TrimSpace(td.Description) == "" {
			t.Fatalf("tool %q has empty description", name)
		}
		if td.InputSchema["type"] != "object" {
			t.Fatalf("tool %q schema type = %v, want object", name, td.InputSchema["type"])
		}
		props, ok := td.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("tool %q schema properties missing or not object", name)
		}
		if reqRaw, hasReq := td.InputSchema["required"]; hasReq {
			reqSlice, ok := reqRaw.([]any)
			if !ok {
				t.Fatalf("tool %q schema required is not an array", name)
			}
			for _, field := range reqSlice {
				fieldName, _ := field.(string)
				if _, exists := props[fieldName]; !exists {
					t.Fatalf("tool %q required field %q not in properties", name, fieldName)
				}
			}
		}
		if td.InputSchema["additionalProperties"] != false {
			t.Fatalf("tool %q expected additionalProperties=false", name)
		}
	}
}

func TestToolsCallAllTools(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")
	if _, rpcErr := toolCall(t, srv, "hutch_nonexistent", `{}`); rpcErr == nil || rpcErr.Code != errCodeMethodNotFound {
		t.Fatalf("unknown tool: %+v", rpcErr)
	}
	resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":""}}`)
	if !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
		t.Fatalf("no tool name: %+v", resp)
	}
	for _, name := range []string{"hutch_list_profiles", "hutch_git_diff"} {
		args := `{}`
		if name == "hutch_git_diff" {
			args = `{"box":"box-1"}`
		}
		if res := mustTool(t, srv, name, args); res.IsError {
			t.Fatalf("%s: %+v", name, res)
		}
	}
}

func TestToolsSendTheirRoutes(t *testing.T) {
	const env = "/v1/environments/github.com%2Facme%2Fdemo"
	for _, c := range []struct{ tool, args, request, body string }{
		{"hutch_list_machines", `{}`, "GET /v1/workers", ""},
		{"hutch_drain_machine", `{"id":"w1"}`, "POST /v1/workers/w1/drain", `{}`},
		{"hutch_list_models", `{"profile":"work"}`, "GET /v1/models?profile=work", ""},
		{"hutch_list_providers", `{}`, "GET /v1/providers", ""},
		{"hutch_list_mcp_sign_ins", `{}`, "GET /v1/mcp/oauth", ""},
		{"hutch_list_mcp_servers", `{"environment":"demo"}`, "GET /v1/mcp?environment=demo", ""},
		{"hutch_create_box", `{"id":"b","image":"node","vcpus":2,"credentials":[],"idempotency_key":"k","egress":null}`, "POST /v1/boxes", `{"credentials":[],"id":"b","image":"node","vcpus":2}`},
		{"hutch_create_boxes", `{"count":2}`, "POST /v1/boxes/batch", `{"count":2}`},
		{"hutch_fork_box", `{"box":"box-1","name":"b"}`, "POST /v1/boxes/box-1/fork", `{"name":"b"}`},
		{"hutch_wake_box", `{"box":"box-1"}`, "POST /v1/boxes/box-1/wake", `{}`},
		{"hutch_remove_box", `{"box":"box-1","force":true}`, "DELETE /v1/boxes/box-1?force=true", ""},
		{"hutch_remove_box", `{"box":"box-1","dry_run":true}`, "DELETE /v1/boxes/box-1?dry_run=true", ""},
		{"hutch_exec", `{"box":"box-1","command":"ls","detach":true}`, "POST /v1/boxes/box-1/exec", `{"command":"ls","detach":true}`},
		{"hutch_get_command", `{"box":"box-1","id":"cmd_1"}`, "GET /v1/boxes/box-1/commands/cmd_1", ""},
		{"hutch_list_runs", `{"box":"box-1"}`, "GET /v1/boxes/box-1/runs", ""},
		{"hutch_get_run", `{"box":"box-1","id":"run_1"}`, "GET /v1/boxes/box-1/runs/run_1", ""},
		{"hutch_stop_run", `{"box":"box-1","id":"run_1"}`, "POST /v1/boxes/box-1/runs/run_1/stop", "{}"},
		{"hutch_run_once", `{"command":"make"}`, "POST /v1/run", `{"command":"make"}`},
		{"hutch_run_agent", `{"box":"box-1","prompt":"hi","attachments":["a.png"]}`, "POST /v1/boxes/box-1/run", `{"attachments":["a.png"],"prompt":"hi"}`},
		{"hutch_write_file", `{"box":"box-1","path":"a","content":""}`, "PUT /v1/boxes/box-1/files?path=a", ""},
		{"hutch_save_snapshot", `{"box":"box-1","name":"s"}`, "POST /v1/snapshots", `{"box":"box-1","name":"s"}`},
		{"hutch_list_snapshots", `{"box":"box-1"}`, "GET /v1/snapshots?box=box-1", ""},
		{"hutch_remove_snapshot", `{"name":"s"}`, "DELETE /v1/snapshots/s", ""},
		{"hutch_list_operations", `{"all":true}`, "GET /v1/operations?all=true", ""},
		{"hutch_get_operation", `{"id":"op-1"}`, "GET /v1/operations/op-1", ""},
		{"hutch_update_environment_repos", `{"environment":"github.com/acme/demo","repos":[]}`, "PUT " + env + "/repos", `{"repos":[]}`},
		{"hutch_update_environment_repos", `{"environment":"github.com/acme/demo","add":{"repo":"r","environment":"other"}}`, "POST " + env + "/repos", `{"repo":"r"}`},
		{"hutch_update_environment_repos", `{"environment":"github.com/acme/demo","remove":"a b"}`, "DELETE " + env + "/repos?path=a+b", ""},
		{"hutch_use_template_version", `{"environment":"github.com/acme/demo","version":2}`, "POST " + env + "/templates/2/use", `{}`},
		{"hutch_remove_template_version", `{"environment":"github.com/acme/demo","version":2,"force":true}`, "DELETE " + env + "/templates/2?force=true", ""},
		{"hutch_restore_recipe", `{"environment":"github.com/acme/demo"}`, "GET " + env + "/recipe/revisions", ""},
		{"hutch_restore_recipe", `{"environment":"github.com/acme/demo","revision":2}`, "POST " + env + "/recipe/restore", `{"revision":2}`},
		{"hutch_import_recipe", `{"environment":"github.com/acme/demo","repo":"r"}`, "POST " + env + "/recipe/import", `{"repo":"r"}`},
		{"hutch_add_repo", `{"box":"box-1","repo":"r","path":"p"}`, "POST /v1/boxes/box-1/repos", `{"path":"p","repo":"r"}`},
		{"hutch_git", `{"box":"box-1","operation":"status","repo":"a","worktree":"b"}`, "GET /v1/boxes/box-1/git/status?repo=a&wt=b", ""},
	} {
		fb := newFakeBackend()
		fb.reply = `{}`
		if strings.HasPrefix(c.tool, "hutch_list_machines") {
			fb.reply = `[]`
		}
		if res, rpcErr := toolCall(t, New(fb, "1"), c.tool, c.args); rpcErr != nil || res.IsError {
			t.Errorf("%s %s: %+v %+v", c.tool, c.args, rpcErr, res)
			continue
		}
		if len(fb.sent) != 1 || fb.sent[0].request != c.request || fb.sent[0].body != c.body {
			t.Errorf("%s %s sent %+v, want %s %s", c.tool, c.args, fb.sent, c.request, c.body)
		}
		if c.tool == "hutch_create_box" && fb.sent[0].key != "k" {
			t.Errorf("idempotency key %q", fb.sent[0].key)
		}
	}

	// A route would read a field left out as empty.
	for _, c := range []struct{ tool, args string }{
		{"hutch_write_file", `{"box":"box-1","path":"a"}`},
		{"hutch_write_file", `{"box":"box-1","path":"a","content":null}`},
		{"hutch_write_file", `{"box":"box-1","path":"a","content":"x","encoding":"rot13"}`},
		{"hutch_write_file", `{"box":"box-1","path":"a","content":"not base64!","encoding":"base64"}`},
		{"hutch_write_recipe_file", `{"environment":"demo","path":"on-create.sh"}`},
		{"hutch_get_box", `{}`},
		{"hutch_fork_box", `{"name":"x"}`},
		{"hutch_fork_box", `{"box":"box-1","from":"now"}`},
		{"hutch_create_boxes", `{"count":1,"dry_run":true}`},
	} {
		fb := newFakeBackend()
		if _, rpcErr := toolCall(t, New(fb, "1"), c.tool, c.args); rpcErr == nil || rpcErr.Code != errCodeInvalidParams || len(fb.sent) != 0 {
			t.Errorf("%s %s: %+v, sent %+v", c.tool, c.args, rpcErr, fb.sent)
		}
	}
}

// Only these do what no route does; any other tool is a row of RouteTools.
func TestOnlyThreeToolsHaveHandlers(t *testing.T) {
	routed := map[string]bool{}
	for _, r := range RouteTools() {
		routed[r.Name] = true
	}
	var own []string
	for _, d := range toolDefinitions() {
		if !routed[d.Name] {
			own = append(own, d.Name)
		}
	}
	if want := []string{"hutch_list_profiles", "hutch_git_diff", "hutch_wait"}; !slices.Equal(own, want) {
		t.Fatalf("tools with handlers of their own = %v, want %v", own, want)
	}
}

func TestToolAnswers(t *testing.T) {
	answer := func(status int, reply, tool, args string) toolCallResult {
		t.Helper()
		fb := newFakeBackend()
		fb.status, fb.reply = status, reply
		return mustTool(t, New(fb, "1"), tool, args)
	}
	for _, c := range []struct {
		status            int
		reply, tool, args string
		want              string
		failed            bool
	}{
		{200, `{"id":"b","state":"running","uid":"u","threads":[{"n":1}]}`, "hutch_get_box", `{"box":"b"}`, `{"id":"b","state":"running"}`, false},
		{201, `{"id":"b","state":"running","class":"c","thread":{"n":1,"box":"b","title":"t"}}`, "hutch_create_box", `{}`, `{"id":"b","state":"running","thread":{"n":1,"title":"t"}}`, false},
		{200, `{"machine":"m","vcpus":2}`, "hutch_create_box", `{"dry_run":true}`, `{"machine":"m","vcpus":2}`, false},
		{200, `{"text":"done","exit_code":0,"events":[{"type":"text"}]}`, "hutch_run_agent", `{"box":"b","prompt":"p"}`, `{"text":"done","exit_code":0}`, false},
		{200, `{"text":"","exit_code":1,"is_error":true}`, "hutch_run_agent", `{"box":"b","prompt":"p"}`, `{"text":"","exit_code":1,"is_error":true}`, true},
		{200, `[{"id":"w","name":"a","class":"amd64/gvisor-x","mem_mib":100,"reserved_mib":90,"used_mib":40},{"id":"g","gone":true}]`, "hutch_list_machines", `{}`, `[{"id":"w","name":"a","online":false,"lead":false,"draining":false,"runtime":"gvisor","cpus":0,"mem_free_mib":60,"disk_free_bytes":0}]`, false},
		{404, `{"error":"no box","code":"not_found"}`, "hutch_get_box", `{"box":"b"}`, `no box`, true},
		{409, `{"error":"kept","code":"conflict","goes":null,"lost":["work"],"blocked":""}`, "hutch_remove_box", `{"box":"b"}`, `{"error":"kept","code":"conflict","goes":null,"lost":["work"],"blocked":""}`, true},
	} {
		res := answer(c.status, c.reply, c.tool, c.args)
		if res.Content[0].Text != c.want || res.IsError != c.failed {
			t.Errorf("%s of %s = %s (error %v), want %s", c.tool, c.reply, res.Content[0].Text, res.IsError, c.want)
		}
	}
	if got := answer(200, `[{"name":"s"}]`, "hutch_list_snapshots", `{}`); fmt.Sprint(got.StructuredContent) != "map[snapshots:[map[name:s]]]" {
		t.Errorf("structured list = %v", got.StructuredContent)
	}
}

func TestResources(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")

	t.Run("resources/list", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
		if !ok || resp.Error != nil {
			t.Fatalf("resources/list failed: ok=%v err=%+v", ok, resp.Error)
		}
		var out struct {
			Resources []resourceDefinition `json:"resources"`
		}
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Resources) != 1 || out.Resources[0].URI != "hutch://boxes" {
			t.Fatalf("unexpected resources: %+v", out.Resources)
		}
	})

	t.Run("resources/templates/list", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":2,"method":"resources/templates/list"}`)
		if !ok || resp.Error != nil {
			t.Fatalf("resources/templates/list failed: ok=%v err=%+v", ok, resp.Error)
		}
		var out struct {
			ResourceTemplates []resourceTemplateDefinition `json:"resourceTemplates"`
		}
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.ResourceTemplates) != 1 || out.ResourceTemplates[0].URITemplate != "hutch://boxes/{id}" {
			t.Fatalf("unexpected resource templates: %+v", out.ResourceTemplates)
		}
	})

	t.Run("resources/read boxes list", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"hutch://boxes"}}`)
		if !ok || resp.Error != nil {
			t.Fatalf("resources/read failed: ok=%v err=%+v", ok, resp.Error)
		}
		var out struct {
			Contents []resourceContents `json:"contents"`
		}
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Contents) != 1 || out.Contents[0].URI != "hutch://boxes" {
			t.Fatalf("unexpected contents: %+v", out.Contents)
		}
		var boxes []BoxInfo
		if err := json.Unmarshal([]byte(out.Contents[0].Text), &boxes); err != nil {
			t.Fatalf("unmarshal boxes JSON: %v", err)
		}
		if len(boxes) != 2 {
			t.Fatalf("got %d boxes, want 2", len(boxes))
		}
	})

	t.Run("resources/read single box", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"hutch://boxes/box-1"}}`)
		if !ok || resp.Error != nil {
			t.Fatalf("resources/read box-1 failed: ok=%v err=%+v", ok, resp.Error)
		}
		var out struct {
			Contents []resourceContents `json:"contents"`
		}
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Contents) != 1 || out.Contents[0].URI != "hutch://boxes/box-1" {
			t.Fatalf("unexpected contents: %+v", out.Contents)
		}
		var box BoxInfo
		if err := json.Unmarshal([]byte(out.Contents[0].Text), &box); err != nil {
			t.Fatalf("unmarshal box JSON: %v", err)
		}
		if box.ID != "box-1" || box.State != "running" {
			t.Fatalf("unexpected box: %+v", box)
		}
	})

	t.Run("resources/read unknown uri", func(t *testing.T) {
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"hutch://unknown"}}`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
			t.Fatalf("expected -32602, got ok=%v resp=%+v", ok, resp)
		}
	})
}

func TestServeStdioAndLargePayload(t *testing.T) {
	fb := newFakeBackend()
	srv := New(fb, "1.0.0")

	// >128 KiB payload to verify bufio.Reader handles payloads well past bufio.Scanner's 64 KiB cap.
	largeContent := strings.Repeat("0123456789abcdef", 12*1024) // 192 KiB
	writeParams, err := json.Marshal(map[string]any{
		"name": "hutch_write_file",
		"arguments": map[string]any{
			"box":     "box-1",
			"path":    "/workspace/large.txt",
			"content": largeContent,
		},
	})
	if err != nil {
		t.Fatalf("marshal write params: %v", err)
	}

	// Requests run concurrently, so the read goes in a session after the write's.
	serve := func(input string) []string {
		t.Helper()
		var output bytes.Buffer
		if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &output); err != nil {
			t.Fatalf("ServeStdio returned error: %v", err)
		}
		return strings.Split(strings.TrimSpace(output.String()), "\n")
	}
	lines := serve(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		"\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":` + string(writeParams) + `}` + "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2", len(lines))
	}
	lines = serve(`{"jsonrpc":"2.0","id":4,"method":"ping"}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"hutch_read_file","arguments":{"box":"box-1","path":"/workspace/large.txt"}}}`) // trailing line without newline
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2", len(lines))
	}
	for _, l := range lines {
		if strings.Contains(l, `"id":3`) {
			lines[0] = l
		}
	}

	var readResp decodedRPCResponse
	if err := json.Unmarshal([]byte(lines[0]), &readResp); err != nil {
		t.Fatalf("unmarshal read response: %v", err)
	}
	if readResp.Error != nil {
		t.Fatalf("read error: %+v", readResp.Error)
	}
	var tcRes toolCallResult
	if err := json.Unmarshal(readResp.Result, &tcRes); err != nil {
		t.Fatalf("unmarshal toolCallResult: %v", err)
	}
	var fc FileContent
	if err := json.Unmarshal([]byte(tcRes.Content[0].Text), &fc); err != nil {
		t.Fatalf("unmarshal FileContent: %v", err)
	}
	if fc.Content != largeContent {
		t.Fatalf("large payload mismatch: got %d bytes, want %d bytes", len(fc.Content), len(largeContent))
	}
}

func TestServeStdioContextCancel(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ServeStdio(ctx, pr, io.Discard)
	}()

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStdio did not return promptly after context cancellation")
	}
}

func TestHTTPHandler(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")
	handler := srv.HTTPHandler()

	t.Run("POST request returns 200 JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		var resp decodedRPCResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.Error != nil || string(resp.Result) != "{}" {
			t.Fatalf("unexpected ping response: %+v", resp)
		}
	})

	t.Run("POST notification returns 202", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("expected empty body for 202, got %q", rec.Body.String())
		}
	})

	t.Run("POST invalid JSON returns 400 and -32700", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{not valid json`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var resp decodedRPCResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal error response: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != errCodeParseError {
			t.Fatalf("expected -32700 parse error, got %+v", resp)
		}
	})

	t.Run("GET returns 405 with Allow POST", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
			t.Fatalf("Allow = %q, want %q", allow, http.MethodPost)
		}
	})

	t.Run("DELETE returns 204", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
	})
}

func toolCall(t *testing.T, srv *Server, name, args string) (toolCallResult, *rpcError) {
	t.Helper()
	resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	if !ok {
		t.Fatal("no response")
	}
	if resp.Error != nil {
		return toolCallResult{}, resp.Error
	}
	var res toolCallResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	return res, nil
}

func TestWaitTool(t *testing.T) {
	decode := func(t *testing.T, res toolCallResult) WaitResult {
		t.Helper()
		if res.IsError {
			t.Fatalf("tool error: %s", res.Content[0].Text)
		}
		var w WaitResult
		if err := json.Unmarshal([]byte(res.Content[0].Text), &w); err != nil {
			t.Fatal(err)
		}
		return w
	}

	t.Run("already met", func(t *testing.T) {
		fb := newFakeBackend()
		fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadWaiting})
		w := decode(t, mustTool(t, New(fb, "1"), "hutch_wait", `{"box":"box-1"}`))
		if !w.Met || w.TimedOut || w.Until != UntilIdle || len(w.Threads) != 1 {
			t.Fatalf("got %+v", w)
		}
	})

	t.Run("an agent finishing", func(t *testing.T) {
		fb := newFakeBackend()
		fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadWorking}, ThreadInfo{N: 2, State: ThreadWorking})
		go func() {
			time.Sleep(50 * time.Millisecond)
			fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadVerifying}, ThreadInfo{N: 2, State: ThreadWorking})
			time.Sleep(50 * time.Millisecond)
			fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadWaiting}, ThreadInfo{N: 2, State: ThreadWorking})
		}()
		w := decode(t, mustTool(t, New(fb, "1"), "hutch_wait", `{"box":"box-1","timeout_seconds":5}`))
		if !w.Met || w.Threads[0].State != ThreadWaiting {
			t.Fatalf("got %+v", w)
		}
	})

	t.Run("one thread exiting", func(t *testing.T) {
		fb := newFakeBackend()
		fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadWaiting}, ThreadInfo{N: 2, Agent: "codex", State: ThreadWorking})
		go func() {
			time.Sleep(50 * time.Millisecond)
			fb.setState("box-1", "running", ThreadInfo{N: 1, Agent: "claude", State: ThreadWaiting}, ThreadInfo{N: 2, Agent: "codex", State: ThreadExited})
		}()
		w := decode(t, mustTool(t, New(fb, "1"), "hutch_wait", `{"box":"box-1","thread":2,"until":"exited","timeout_seconds":5}`))
		if !w.Met || w.Threads[1].State != ThreadExited {
			t.Fatalf("got %+v", w)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		fb := newFakeBackend()
		start := time.Now()
		w := decode(t, mustTool(t, New(fb, "1"), "hutch_wait", `{"box":"box-1","until":"asleep","timeout_seconds":1}`))
		if w.Met || !w.TimedOut || w.Box.State != "running" || time.Since(start) < time.Second {
			t.Fatalf("got %+v after %s", w, time.Since(start))
		}
	})

	t.Run("box removed", func(t *testing.T) {
		fb := newFakeBackend()
		go func() {
			time.Sleep(50 * time.Millisecond)
			fb.mu.Lock()
			defer fb.mu.Unlock()
			delete(fb.boxes, "box-1")
		}()
		res, rpcErr := toolCall(t, New(fb, "1"), "hutch_wait", `{"box":"box-1","until":"asleep","timeout_seconds":5}`)
		if rpcErr != nil || !res.IsError {
			t.Fatalf("got %+v %+v", rpcErr, res)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		srv := New(newFakeBackend(), "1")
		for _, args := range []string{`{}`, `{"box":"box-1","until":"done"}`, `{"box":"box-1","timeout_seconds":3601}`, `{"box":"box-1","thread":-1}`} {
			if _, rpcErr := toolCall(t, srv, "hutch_wait", args); rpcErr == nil || rpcErr.Code != errCodeInvalidParams {
				t.Fatalf("%s: got %+v", args, rpcErr)
			}
		}
	})
}

func mustTool(t *testing.T, srv *Server, name, args string) toolCallResult {
	t.Helper()
	res, rpcErr := toolCall(t, srv, name, args)
	if rpcErr != nil {
		t.Fatalf("%s: %+v", name, rpcErr)
	}
	return res
}

func TestWaitMet(t *testing.T) {
	agent := func(n int, state string) ThreadInfo { return ThreadInfo{N: n, Agent: "claude", State: state} }
	done := func(n int) ThreadInfo {
		t := agent(n, ThreadWaiting)
		t.Finished = &FinishedInfo{Verify: "passed", Attempts: 1}
		return t
	}
	for _, c := range []struct {
		r       WaitRequest
		state   string
		threads []ThreadInfo
		want    bool
	}{
		{WaitRequest{Until: UntilIdle}, "running", nil, true},
		{WaitRequest{Until: UntilIdle}, "running", []ThreadInfo{agent(1, ThreadWorking)}, false},
		{WaitRequest{Until: UntilIdle}, "running", []ThreadInfo{agent(1, ThreadVerifying)}, false},
		{WaitRequest{Until: UntilIdle}, "running", []ThreadInfo{agent(1, ThreadWaiting), agent(2, ThreadExited)}, true},
		{WaitRequest{Until: UntilIdle}, "running", []ThreadInfo{agent(1, ThreadWaiting), {N: 2, State: ThreadWorking}}, true},
		{WaitRequest{Until: UntilIdle, Thread: 2}, "running", []ThreadInfo{agent(1, ThreadWaiting)}, false},
		{WaitRequest{Until: UntilIdle, Thread: 2}, "running", []ThreadInfo{agent(1, ThreadWorking), {N: 2, State: ThreadWaiting}}, true},
		{WaitRequest{Until: UntilExited}, "running", []ThreadInfo{agent(1, ThreadWaiting)}, false},
		{WaitRequest{Until: UntilExited}, "running", []ThreadInfo{agent(1, ThreadExited)}, true},
		{WaitRequest{Until: UntilFinished}, "running", []ThreadInfo{agent(1, ThreadWaiting)}, false},
		{WaitRequest{Until: UntilFinished}, "running", []ThreadInfo{done(1), agent(2, ThreadWaiting)}, false},
		{WaitRequest{Until: UntilFinished}, "running", []ThreadInfo{done(1), done(2), {N: 3, State: ThreadWorking}}, true},
		{WaitRequest{Until: UntilFinished, Thread: 2}, "running", []ThreadInfo{agent(1, ThreadWorking), done(2)}, true},
		{WaitRequest{Until: UntilAsleep}, "running", nil, false},
		{WaitRequest{Until: UntilAsleep}, "asleep", nil, true},
		{WaitRequest{Until: UntilAsleep}, "archived", nil, true},
		{WaitRequest{Until: UntilAwake}, "asleep", nil, false},
		{WaitRequest{Until: UntilAwake}, "running", nil, true},
	} {
		if got := c.r.met(BoxInfo{State: c.state}, c.threads); got != c.want {
			t.Errorf("%+v on %s %+v: got %v, want %v", c.r, c.state, c.threads, got, c.want)
		}
	}
}

func TestProxyLocalTools(t *testing.T) {
	upstream := New(newFakeBackend(), "1.0.0")
	var forwarded []string
	var mu sync.Mutex
	forward := func(ctx context.Context, msg []byte) ([]byte, error) {
		mu.Lock()
		forwarded = append(forwarded, string(msg))
		mu.Unlock()
		resp, _ := upstream.HandleMessage(ctx, msg)
		return resp, nil
	}
	var got json.RawMessage
	srv := NewProxy(forward, LocalTool{
		Name:        "hutch_local_thing",
		Description: "Works here.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call: func(_ context.Context, args json.RawMessage) (any, error) {
			got = args
			if strings.Contains(string(args), "fail") {
				return nil, errors.New("it failed")
			}
			return map[string]any{"ok": true}, nil
		},
	})

	resp, _ := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var parsed struct {
		Tools []toolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &parsed); err != nil {
		t.Fatal(err)
	}
	if n := len(parsed.Tools); n != len(toolDefinitions())+1 || parsed.Tools[n-1].Name != "hutch_local_thing" {
		t.Fatalf("tools/list: %+v", parsed.Tools)
	}

	res := mustTool(t, srv, "hutch_local_thing", `{"x":1}`)
	if res.IsError || res.Content[0].Text != `{"ok":true}` || string(got) != `{"x":1}` {
		t.Fatalf("local call: %+v, args %s", res, got)
	}
	if res := mustTool(t, srv, "hutch_local_thing", `{"fail":true}`); !res.IsError || res.Content[0].Text != "it failed" {
		t.Fatalf("local error: %+v", res)
	}
	if res := mustTool(t, srv, "hutch_get_box", `{"box":"box-1"}`); res.IsError {
		t.Fatalf("forwarded call: %+v", res)
	}
	for _, m := range forwarded {
		if strings.Contains(m, "hutch_local_thing") {
			t.Fatalf("a local tool's call was forwarded: %s", m)
		}
	}
}

func TestServeStdioConcurrentAndCancel(t *testing.T) {
	fb := newFakeBackend()
	fb.watchCanceled = make(chan struct{}, 2)
	srv := New(fb, "1.0.0")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ServeStdio(context.Background(), inR, outW); outW.Close() }()
	replies := make(chan decodedRPCResponse, 8)
	go func() {
		dec := json.NewDecoder(outR)
		for {
			var r decodedRPCResponse
			if dec.Decode(&r) != nil {
				close(replies)
				return
			}
			replies <- r
		}
	}()
	send := func(line string) {
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	next := func() decodedRPCResponse {
		select {
		case r := <-replies:
			return r
		case <-time.After(3 * time.Second):
			t.Fatal("no reply")
		}
		return decodedRPCResponse{}
	}

	send(`{"jsonrpc":"2.0","id":"w1","method":"tools/call","params":{"name":"hutch_wait","arguments":{"box":"box-1","until":"asleep","timeout_seconds":60}}}`)
	send(`{"jsonrpc":"2.0","id":"w2","method":"tools/call","params":{"name":"hutch_wait","arguments":{"box":"box-1","until":"asleep","timeout_seconds":60}}}`)
	send(`{"jsonrpc":"2.0","id":"p","method":"ping"}`)
	if r := next(); string(r.ID) != `"p"` {
		t.Fatalf("ping waited behind hutch_wait: got reply %s", r.ID)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"w1"}}`)
	select {
	case <-fb.watchCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled hutch_wait did not stop")
	}
	fb.setState("box-1", "asleep")
	if r := next(); string(r.ID) != `"w2"` || r.Error != nil {
		t.Fatalf("got %s %+v", r.ID, r.Error)
	}
	inW.Close()
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if r, ok := <-replies; ok {
		t.Fatalf("the cancelled call replied: %s", r.ID)
	}
}

func TestWriteFileBase64(t *testing.T) {
	fb := newFakeBackend()
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	mustTool(t, New(fb, "1"), "hutch_write_file", `{"box":"box-1","path":"all.bin","encoding":"base64","content":"`+base64.StdEncoding.EncodeToString(all)+`"}`)
	if got := fb.files["path=all.bin"]; got != string(all) || fb.sent[0].contentType != "application/octet-stream" {
		t.Fatalf("sent %s with % x, want every byte value, raw", fb.sent[0].contentType, got)
	}
}

func TestEveryToolRefusesAnUnknownArgument(t *testing.T) {
	s := New(&fakeBackend{}, "test")
	for _, tool := range toolDefinitions() {
		_, rpcErr := s.handleToolCall(t.Context(), json.RawMessage(`{"name":"`+tool.Name+`","arguments":{"no_such_argument":1}}`))
		if rpcErr == nil || !strings.Contains(rpcErr.Message, `unknown field "no_such_argument"`) {
			t.Errorf("%s: %+v, want the unknown argument refused", tool.Name, rpcErr)
		}
	}
}
