package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mouizahmed/hutch/internal/api"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	mu            sync.Mutex
	boxes         map[string]BoxInfo
	files         map[string]map[string]string // box -> path -> content
	errByOp       map[string]error
	execFn        func(req ExecRequest) (ExecResult, error)
	agentFn       func(req RunAgentRequest) (RunAgentResult, error)
	diffBy        map[string]GitDiffResult
	threads       map[string][]ThreadInfo
	forced        []bool        // RemoveBox's force, per call
	watchCanceled chan struct{} // notified when Watch returns due to ctx cancellation
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		boxes: map[string]BoxInfo{
			"box-1": {
				ID:       "box-1",
				State:    "running",
				Machine:  "local",
				Worker:   "w1",
				Image:    "ubuntu-24.04",
				Branch:   "main",
				VCPUs:    4,
				MemMiB:   4096,
				Changes:  2,
				Unpushed: 1,
			},
			"box-2": {
				ID:     "box-2",
				State:  "sleeping",
				Image:  "ubuntu-24.04",
				Branch: "feat/mcp",
				VCPUs:  2,
				MemMiB: 2048,
			},
		},
		files: map[string]map[string]string{
			"box-1": {
				"/workspace/hello.txt": "hello world\n",
			},
		},
		errByOp: map[string]error{},
		diffBy: map[string]GitDiffResult{
			"box-1": {
				Branch: "main",
				Status: " M hello.txt\n",
				Diff:   "diff --git a/hello.txt b/hello.txt\n",
			},
		},
	}
}

func (f *fakeBackend) setErr(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.errByOp, op)
		return
	}
	f.errByOp[op] = err
}

func (f *fakeBackend) checkErrLocked(op string) error {
	return f.errByOp[op]
}

func (f *fakeBackend) ListMachines(context.Context) ([]MachineInfo, error) {
	return []MachineInfo{}, nil
}
func (f *fakeBackend) ListProfiles(context.Context) ([]ProfileInfo, error) {
	return []ProfileInfo{{Name: "default", Default: true, DefaultAgent: "claude"}, {Name: "work", DefaultAgent: "codex"}}, nil
}

func (f *fakeBackend) ListProviders(context.Context, string) (any, error) {
	return map[string]any{"providers": []any{}}, nil
}
func (f *fakeBackend) ListMCPServers(context.Context, string, string) (any, error) {
	return map[string]any{"profile": "default", "servers": []any{}}, nil
}

func (f *fakeBackend) ListModels(context.Context, string) (any, error) {
	return map[string]any{"lists": []any{}}, nil
}
func (f *fakeBackend) SetMachineDraining(context.Context, string, bool) error { return nil }

func (f *fakeBackend) ListBoxes(_ context.Context) ([]BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("ListBoxes"); err != nil {
		return nil, err
	}
	out := make([]BoxInfo, 0, len(f.boxes))
	for _, b := range f.boxes {
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeBackend) GetBox(_ context.Context, id string) (BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("GetBox"); err != nil {
		return BoxInfo{}, err
	}
	b, ok := f.boxes[id]
	if !ok {
		return BoxInfo{}, fmt.Errorf("box %q not found", id)
	}
	return b, nil
}

func (f *fakeBackend) CreateBoxes(context.Context, CreateBoxesRequest) (any, error) {
	return CreateBoxesResult{}, nil
}

func (f *fakeBackend) CreateBox(_ context.Context, req CreateBoxRequest) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("CreateBox"); err != nil {
		return nil, err
	}
	id := req.ID
	if id == "" {
		id = fmt.Sprintf("box-%d", len(f.boxes)+1)
	}
	b := BoxInfo{
		ID:     id,
		State:  "running",
		Image:  req.Image,
		Branch: req.Branch,
		Worker: req.Worker,
		VCPUs:  req.VCPUs,
		MemMiB: req.MemMiB,
	}
	f.boxes[id] = b
	return b, nil
}

func (f *fakeBackend) WakeBox(_ context.Context, id string) (BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("WakeBox"); err != nil {
		return BoxInfo{}, err
	}
	b, ok := f.boxes[id]
	if !ok {
		return BoxInfo{}, fmt.Errorf("box %q not found", id)
	}
	b.State = "running"
	f.boxes[id] = b
	return b, nil
}

func (f *fakeBackend) SleepBox(_ context.Context, id string) (BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("SleepBox"); err != nil {
		return BoxInfo{}, err
	}
	b, ok := f.boxes[id]
	if !ok {
		return BoxInfo{}, fmt.Errorf("box %q not found", id)
	}
	b.State = "sleeping"
	f.boxes[id] = b
	return b, nil
}

func (f *fakeBackend) PreviewDelete(context.Context, string, string, int) (api.DeletePlan, error) {
	return api.DeletePlan{}, errors.New("unexpected delete preview")
}

func (f *fakeBackend) RemoveBox(_ context.Context, id string, force bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forced = append(f.forced, force)
	if err := f.checkErrLocked("RemoveBox"); err != nil {
		return "", err
	}
	if _, ok := f.boxes[id]; !ok {
		return "", fmt.Errorf("box %q not found", id)
	}
	delete(f.boxes, id)
	delete(f.files, id)
	return "", nil
}

func (f *fakeBackend) UseTemplateVersion(context.Context, string, int, bool) (any, error) {
	return nil, nil
}

func (f *fakeBackend) SaveSnapshot(_ context.Context, req SaveSnapshotRequest) (any, error) {
	return req, f.checkErrLocked("SaveSnapshot")
}

func (f *fakeBackend) ListSnapshots(_ context.Context, box, environment string) (any, error) {
	return []string{box, environment}, f.checkErrLocked("ListSnapshots")
}

func (f *fakeBackend) RemoveSnapshot(context.Context, string) (string, error) {
	return "w2 is offline", f.checkErrLocked("RemoveSnapshot")
}

func (f *fakeBackend) RemoveTemplateVersion(_ context.Context, _ string, _ int, _ bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "", f.checkErrLocked("RemoveTemplateVersion")
}

func (f *fakeBackend) ListEnvironments(context.Context) (any, error) {
	return []map[string]any{{"slug": "api"}}, nil
}

func (f *fakeBackend) GetEnvironment(_ context.Context, environment string) (any, error) {
	return map[string]any{"slug": environment}, nil
}

func (f *fakeBackend) CreateEnvironment(_ context.Context, req CreateEnvironmentRequest) (any, error) {
	return req, nil
}

func (f *fakeBackend) UpdateEnvironmentRepos(_ context.Context, req UpdateEnvironmentReposRequest) (any, error) {
	return req, nil
}

func (f *fakeBackend) ApplyEnvironmentConfig(_ context.Context, environment string, boxes []string) (any, error) {
	return map[string]any{"environment": environment, "boxes": boxes}, nil
}

func (f *fakeBackend) RecipeHistory(context.Context, string) (any, error) {
	return "history", nil
}

func (f *fakeBackend) RestoreRecipe(_ context.Context, _ string, revision int) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]int{"restored": revision}, f.checkErrLocked("RestoreRecipe")
}

func (f *fakeBackend) ImportRecipe(_ context.Context, req ImportRecipeRequest) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return req, f.checkErrLocked("ImportRecipe")
}

func (f *fakeBackend) ReadRecipeFile(_ context.Context, environment, path string, _ int) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]string{"environment": environment, "path": path, "sha": "s1"}, f.checkErrLocked("ReadRecipeFile")
}

func (f *fakeBackend) WriteRecipeFile(_ context.Context, req WriteRecipeFileRequest) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]string{"branch": "from-" + req.SHA}, f.checkErrLocked("WriteRecipeFile")
}

func (f *fakeBackend) StartCommand(_ context.Context, req ExecRequest) (CommandInfo, error) {
	return CommandInfo{ID: "cmd_1", Box: req.Box, Status: "running"}, nil
}

func (f *fakeBackend) GetCommand(_ context.Context, box, id string) (CommandInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("GetCommand"); err != nil {
		return CommandInfo{}, err
	}
	return CommandInfo{ID: id, Box: box, Status: "exited", Stdout: "done"}, nil
}

func (f *fakeBackend) ListOperations(_ context.Context, all bool, _ string) ([]OperationInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("ListOperations"); err != nil {
		return nil, err
	}
	ops := []OperationInfo{{ID: "op-1", Kind: "move", Box: "box-1", State: "running"}}
	if all {
		ops = append(ops, OperationInfo{ID: "op-2", Kind: "resize", Box: "box-2", State: "done"})
	}
	return ops, nil
}

func (f *fakeBackend) GetOperation(_ context.Context, id string) (OperationInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("GetOperation"); err != nil {
		return OperationInfo{}, err
	}
	return OperationInfo{ID: id, Kind: "move", Box: "box-1", State: "interrupted", Error: "hutchd stopped before it finished"}, nil
}

func (f *fakeBackend) Exec(_ context.Context, req ExecRequest) (ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("Exec"); err != nil {
		return ExecResult{}, err
	}
	if _, ok := f.boxes[req.Box]; !ok {
		return ExecResult{}, fmt.Errorf("box %q not found", req.Box)
	}
	if f.execFn != nil {
		return f.execFn(req)
	}
	cmd := req.Command
	if cmd == "" {
		cmd = strings.Join(req.Argv, " ")
	}
	return ExecResult{
		ExitCode: 0,
		Stdout:   "ran: " + cmd,
		Stderr:   "",
	}, nil
}

func (f *fakeBackend) RunAgent(_ context.Context, req RunAgentRequest) (RunAgentResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("RunAgent"); err != nil {
		return RunAgentResult{}, err
	}
	if _, ok := f.boxes[req.Box]; !ok {
		return RunAgentResult{}, fmt.Errorf("box %q not found", req.Box)
	}
	if f.agentFn != nil {
		return f.agentFn(req)
	}
	return RunAgentResult{
		SessionID: "sess-123",
		Text:      "completed: " + req.Prompt,
		ToolsUsed: []string{"read", "edit"},
		ExitCode:  0,
	}, nil
}

func (f *fakeBackend) ReadFile(_ context.Context, box, path string) (FileContent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("ReadFile"); err != nil {
		return FileContent{}, err
	}
	boxFiles, ok := f.files[box]
	if !ok {
		return FileContent{}, fmt.Errorf("box %q not found", box)
	}
	content, ok := boxFiles[path]
	if !ok {
		return FileContent{}, fmt.Errorf("file %q not found", path)
	}
	return FileContent{
		Path:    path,
		Content: content,
	}, nil
}

func (f *fakeBackend) WriteFile(_ context.Context, box, path, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("WriteFile"); err != nil {
		return err
	}
	if _, ok := f.boxes[box]; !ok {
		return fmt.Errorf("box %q not found", box)
	}
	if f.files[box] == nil {
		f.files[box] = map[string]string{}
	}
	f.files[box][path] = content
	return nil
}

func (f *fakeBackend) RunOnce(_ context.Context, req RunOnceRequest) (RunOnceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("RunOnce"); err != nil {
		return RunOnceResult{}, err
	}
	return RunOnceResult{Box: "box-tmp", ExitCode: 3, Stdout: fmt.Sprintf("%s %d files", req.Command, len(req.Files))}, nil
}

func (f *fakeBackend) GitDiff(_ context.Context, box string) (GitDiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("GitDiff"); err != nil {
		return GitDiffResult{}, err
	}
	diff, ok := f.diffBy[box]
	if !ok {
		return GitDiffResult{}, fmt.Errorf("box %q not found", box)
	}
	return diff, nil
}

func (f *fakeBackend) ForkBox(_ context.Context, req ForkBoxRequest) (BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("ForkBox"); err != nil {
		return BoxInfo{}, err
	}
	src, ok := f.boxes[req.Box]
	if !ok {
		return BoxInfo{}, fmt.Errorf("box %q not found", req.Box)
	}
	b := src
	b.ID = req.Name
	if b.ID == "" {
		b.ID = req.Box + "-fork"
	}
	if req.Branch != "" {
		b.Branch = req.Branch
	}
	f.boxes[b.ID] = b
	return b, nil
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

func (f *fakeBackend) Route(context.Context, string, string, []byte) (int, []byte, error) {
	return 200, []byte(`{}`), nil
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
		"hutch_box_network",
		"hutch_box_ports",
		"hutch_terminal",
		"hutch_git",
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
	t.Run("unknown tool returns -32601", func(t *testing.T) {
		srv := New(newFakeBackend(), "1.0.0")
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_nonexistent","arguments":{}}}`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeMethodNotFound {
			t.Fatalf("expected -32601, got ok=%v resp=%+v", ok, resp)
		}
	})

	t.Run("malformed tools/call params returns -32602", func(t *testing.T) {
		srv := New(newFakeBackend(), "1.0.0")
		resp, ok := callRPC(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":""}}`)
		if !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
			t.Fatalf("expected -32602, got ok=%v resp=%+v", ok, resp)
		}
	})

	cases := []struct {
		name        string
		op          string
		validArgs   string
		invalidArgs string
		check       func(t *testing.T, res toolCallResult)
	}{
		{
			name:        "hutch_list_boxes",
			op:          "ListBoxes",
			validArgs:   `{}`,
			invalidArgs: `{"unexpected":true}`,
			check: func(t *testing.T, res toolCallResult) {
				var boxes []BoxInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &boxes); err != nil {
					t.Fatalf("unmarshal boxes: %v", err)
				}
				if len(boxes) != 2 {
					t.Fatalf("got %d boxes, want 2", len(boxes))
				}
			},
		},
		{
			name:        "hutch_get_box",
			op:          "GetBox",
			validArgs:   `{"box":"box-1"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var box BoxInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &box); err != nil {
					t.Fatalf("unmarshal box: %v", err)
				}
				if box.ID != "box-1" || box.State != "running" {
					t.Fatalf("unexpected box: %+v", box)
				}
			},
		},
		{
			name:        "hutch_create_box",
			op:          "CreateBox",
			validArgs:   `{"id":"box-new","image":"ubuntu","branch":"dev","vcpus":2,"mem_mib":1024,"disk_bytes":1073741824,"from":"box-1","egress":"allowlist","domains":["proxy.golang.org"],"thread":{"agent":"codex","prompt":"hi","model":"m","provider":"p","cmd":""},"dry_run":false}`,
			invalidArgs: `{"vcpus":-1}`,
			check: func(t *testing.T, res toolCallResult) {
				var box BoxInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &box); err != nil {
					t.Fatalf("unmarshal box: %v", err)
				}
				if box.ID != "box-new" || box.VCPUs != 2 {
					t.Fatalf("unexpected created box: %+v", box)
				}
			},
		},
		{
			name:        "hutch_exec",
			op:          "Exec",
			validArgs:   `{"box":"box-1","command":"echo hi"}`,
			invalidArgs: `{"box":"box-1"}`,
			check: func(t *testing.T, res toolCallResult) {
				var er ExecResult
				if err := json.Unmarshal([]byte(res.Content[0].Text), &er); err != nil {
					t.Fatalf("unmarshal exec result: %v", err)
				}
				if er.ExitCode != 0 || er.Stdout != "ran: echo hi" {
					t.Fatalf("unexpected exec result: %+v", er)
				}
			},
		},
		{
			name:        "hutch_list_operations",
			op:          "ListOperations",
			validArgs:   `{"all":true}`,
			invalidArgs: `{"all":"yes"}`,
			check: func(t *testing.T, res toolCallResult) {
				var ops []OperationInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &ops); err != nil {
					t.Fatalf("unmarshal operations: %v", err)
				}
				if len(ops) != 2 || ops[0].ID != "op-1" || ops[1].State != "done" {
					t.Fatalf("unexpected operations: %+v", ops)
				}
			},
		},
		{
			name:        "hutch_get_operation",
			op:          "GetOperation",
			validArgs:   `{"id":"op-9"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var o OperationInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &o); err != nil {
					t.Fatalf("unmarshal operation: %v", err)
				}
				if o.ID != "op-9" || o.State != "interrupted" {
					t.Fatalf("unexpected operation: %+v", o)
				}
			},
		},
		{
			name:        "hutch_get_command",
			op:          "GetCommand",
			validArgs:   `{"box":"box-1","id":"cmd_1"}`,
			invalidArgs: `{"box":"box-1"}`,
			check: func(t *testing.T, res toolCallResult) {
				var c CommandInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &c); err != nil {
					t.Fatalf("unmarshal command: %v", err)
				}
				if c.ID != "cmd_1" || c.Status != "exited" || c.Stdout != "done" {
					t.Fatalf("unexpected command: %+v", c)
				}
			},
		},
		{
			name:        "hutch_run_once",
			op:          "RunOnce",
			validArgs:   `{"command":"make test","files":{"Makefile":"test:\\n\\ttrue\\n"}}`,
			invalidArgs: `{"files":{}}`,
			check: func(t *testing.T, res toolCallResult) {
				var r RunOnceResult
				if err := json.Unmarshal([]byte(res.Content[0].Text), &r); err != nil {
					t.Fatalf("unmarshal run-once result: %v", err)
				}
				if r.Box != "box-tmp" || r.ExitCode != 3 || r.Stdout != "make test 1 files" {
					t.Fatalf("unexpected run-once result: %+v", r)
				}
			},
		},
		{
			name:        "hutch_run_agent",
			op:          "RunAgent",
			validArgs:   `{"box":"box-1","prompt":"fix tests","agent":"codex"}`,
			invalidArgs: `{"box":"box-1"}`,
			check: func(t *testing.T, res toolCallResult) {
				var ar RunAgentResult
				if err := json.Unmarshal([]byte(res.Content[0].Text), &ar); err != nil {
					t.Fatalf("unmarshal agent result: %v", err)
				}
				if ar.SessionID != "sess-123" || ar.Text != "completed: fix tests" {
					t.Fatalf("unexpected agent result: %+v", ar)
				}
			},
		},
		{
			name:        "hutch_read_file",
			op:          "ReadFile",
			validArgs:   `{"box":"box-1","path":"/workspace/hello.txt"}`,
			invalidArgs: `{"box":"box-1"}`,
			check: func(t *testing.T, res toolCallResult) {
				var fc FileContent
				if err := json.Unmarshal([]byte(res.Content[0].Text), &fc); err != nil {
					t.Fatalf("unmarshal file content: %v", err)
				}
				if fc.Content != "hello world\n" {
					t.Fatalf("unexpected file content: %+v", fc)
				}
			},
		},
		{
			name:        "hutch_write_file",
			op:          "WriteFile",
			validArgs:   `{"box":"box-1","path":"/workspace/out.txt","content":"abc"}`,
			invalidArgs: `{"box":"box-1","path":"/workspace/out.txt"}`,
			check: func(t *testing.T, res toolCallResult) {
				var out map[string]any
				if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
					t.Fatalf("unmarshal write result: %v", err)
				}
				if out["ok"] != true || out["bytes"] != float64(3) {
					t.Fatalf("unexpected write result: %+v", out)
				}
			},
		},
		{
			name:        "hutch_git_diff",
			op:          "GitDiff",
			validArgs:   `{"box":"box-1"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var gd GitDiffResult
				if err := json.Unmarshal([]byte(res.Content[0].Text), &gd); err != nil {
					t.Fatalf("unmarshal git diff: %v", err)
				}
				if gd.Branch != "main" || !strings.Contains(gd.Diff, "hello.txt") {
					t.Fatalf("unexpected git diff: %+v", gd)
				}
			},
		},
		{
			name:        "hutch_wake_box",
			op:          "WakeBox",
			validArgs:   `{"box":"box-2"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var box BoxInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &box); err != nil {
					t.Fatalf("unmarshal wake box: %v", err)
				}
				if box.State != "running" {
					t.Fatalf("expected state=running, got %q", box.State)
				}
			},
		},
		{
			name:        "hutch_sleep_box",
			op:          "SleepBox",
			validArgs:   `{"box":"box-1"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var box BoxInfo
				if err := json.Unmarshal([]byte(res.Content[0].Text), &box); err != nil {
					t.Fatalf("unmarshal sleep box: %v", err)
				}
				if box.State != "sleeping" {
					t.Fatalf("expected state=sleeping, got %q", box.State)
				}
			},
		},
		{
			name:        "hutch_remove_box",
			op:          "RemoveBox",
			validArgs:   `{"box":"box-2"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				var out map[string]any
				if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
					t.Fatalf("unmarshal remove result: %v", err)
				}
				if out["ok"] != true || out["id"] != "box-2" {
					t.Fatalf("unexpected remove result: %+v", out)
				}
			},
		},
		{
			name:        "hutch_save_snapshot",
			op:          "SaveSnapshot",
			validArgs:   `{"box":"box-1","name":"before"}`,
			invalidArgs: `{"box":"box-1"}`,
			check: func(t *testing.T, res toolCallResult) {
				if res.Content[0].Text != `{"box":"box-1","name":"before"}` {
					t.Fatalf("save = %+v", res)
				}
			},
		},
		{
			name:        "hutch_list_snapshots",
			op:          "ListSnapshots",
			validArgs:   `{"box":"box-1","environment":"demo"}`,
			invalidArgs: `{"name":"before"}`,
			check: func(t *testing.T, res toolCallResult) {
				if res.Content[0].Text != `["box-1","demo"]` {
					t.Fatalf("list = %+v", res)
				}
			},
		},
		{
			name:        "hutch_remove_snapshot",
			op:          "RemoveSnapshot",
			validArgs:   `{"name":"before"}`,
			invalidArgs: `{}`,
			check: func(t *testing.T, res toolCallResult) {
				if res.Content[0].Text != `{"name":"before","ok":true,"pending":"w2 is offline"}` {
					t.Fatalf("remove = %+v", res)
				}
			},
		},
		{
			name:        "hutch_remove_template_version",
			op:          "RemoveTemplateVersion",
			validArgs:   `{"environment":"github.com/acme/demo","version":2,"force":true}`,
			invalidArgs: `{"environment":"github.com/acme/demo","version":0}`,
			check: func(t *testing.T, res toolCallResult) {
				var out map[string]any
				if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
					t.Fatalf("unmarshal remove version result: %v", err)
				}
				if out["ok"] != true || out["environment"] != "github.com/acme/demo" || out["version"] != float64(2) {
					t.Fatalf("unexpected remove version result: %+v", out)
				}
			},
		},
		{
			name:        "hutch_read_recipe_file",
			op:          "ReadRecipeFile",
			validArgs:   `{"environment":"demo","path":"on-create.sh"}`,
			invalidArgs: `{"environment":"demo"}`,
			check: func(t *testing.T, res toolCallResult) {
				if !strings.Contains(res.Content[0].Text, "s1") {
					t.Fatalf("unexpected read recipe result: %+v", res)
				}
			},
		},
		{
			name:        "hutch_write_recipe_file",
			op:          "WriteRecipeFile",
			validArgs:   `{"environment":"demo","path":"on-create.sh","text":"npm ci","sha":"s1"}`,
			invalidArgs: `{"path":"on-create.sh","text":"npm ci"}`,
			check: func(t *testing.T, res toolCallResult) {
				if !strings.Contains(res.Content[0].Text, "from-s1") {
					t.Fatalf("unexpected write recipe result: %+v", res)
				}
			},
		},
		{
			name:        "hutch_import_recipe",
			op:          "ImportRecipe",
			validArgs:   `{"environment":"demo","repo":"github.com/acme/demo"}`,
			invalidArgs: `{"environment":"demo","repo":"github.com/acme/demo","template_box":true}`,
			check: func(t *testing.T, res toolCallResult) {
				if !strings.Contains(res.Content[0].Text, "github.com/acme/demo") {
					t.Fatalf("unexpected import recipe result: %+v", res)
				}
			},
		},
		{
			name:        "hutch_restore_recipe",
			op:          "RestoreRecipe",
			validArgs:   `{"environment":"demo","revision":2}`,
			invalidArgs: `{"revision":2}`,
			check: func(t *testing.T, res toolCallResult) {
				if !strings.Contains(res.Content[0].Text, "restored") {
					t.Fatalf("unexpected restore recipe result: %+v", res)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBackend()
			srv := New(fb, "1.0.0")

			// 1. Happy path
			payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.name, tc.validArgs)
			resp, ok := callRPC(t, srv, payload)
			if !ok || resp.Error != nil {
				t.Fatalf("happy path failed: ok=%v err=%+v", ok, resp.Error)
			}
			var res toolCallResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				t.Fatalf("unmarshal toolCallResult: %v", err)
			}
			if res.IsError {
				t.Fatalf("expected isError=false, got true: %+v", res)
			}
			if len(res.Content) != 1 || res.Content[0].Type != "text" {
				t.Fatalf("unexpected content: %+v", res.Content)
			}
			tc.check(t, res)

			// 2. Validation error -> JSON-RPC -32602
			badPayload := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.name, tc.invalidArgs)
			resp, ok = callRPC(t, srv, badPayload)
			if !ok || resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
				t.Fatalf("expected -32602 for invalid args, got ok=%v resp=%+v", ok, resp)
			}

			// 3. Backend error -> MCP tool result with isError=true
			fb.setErr(tc.op, errors.New("boom: "+tc.op))
			resp, ok = callRPC(t, srv, payload)
			if !ok || resp.Error != nil {
				t.Fatalf("backend error should return MCP tool result, not JSON-RPC error: ok=%v err=%+v", ok, resp.Error)
			}
			var errRes toolCallResult
			if err := json.Unmarshal(resp.Result, &errRes); err != nil {
				t.Fatalf("unmarshal error toolCallResult: %v", err)
			}
			if !errRes.IsError {
				t.Fatalf("expected isError=true for backend error")
			}
			if len(errRes.Content) != 1 || !strings.Contains(errRes.Content[0].Text, "boom: "+tc.op) {
				t.Fatalf("unexpected error content: %+v", errRes.Content)
			}
		})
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
		"\n" + // blank line should be skipped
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

	// Verify response #3 (hutch_read_file) round-tripped the entire 192 KiB payload.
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

func TestForkBoxTool(t *testing.T) {
	fb := newFakeBackend()
	srv := New(fb, "1.0.0")
	res, rpcErr := toolCall(t, srv, "hutch_fork_box", `{"box":"box-1","name":"box-1b","branch":"try-2"}`)
	if rpcErr != nil || res.IsError {
		t.Fatalf("fork failed: %+v %+v", rpcErr, res)
	}
	var b BoxInfo
	if err := json.Unmarshal([]byte(res.Content[0].Text), &b); err != nil {
		t.Fatal(err)
	}
	if b.ID != "box-1b" || b.Branch != "try-2" || fb.boxes["box-1b"].ID != "box-1b" {
		t.Fatalf("got %+v", b)
	}
	if _, rpcErr := toolCall(t, srv, "hutch_fork_box", `{"name":"x"}`); rpcErr == nil || rpcErr.Code != errCodeInvalidParams {
		t.Fatalf("fork without box: %+v", rpcErr)
	}
	if _, rpcErr := toolCall(t, srv, "hutch_fork_box", `{"box":"box-1","from":"now"}`); rpcErr == nil || rpcErr.Code != errCodeInvalidParams {
		t.Fatalf("unknown argument: %+v", rpcErr)
	}
	if res, _ := toolCall(t, srv, "hutch_fork_box", `{"box":"nope"}`); !res.IsError {
		t.Fatal("forking a missing box should be a tool error")
	}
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
			fb.RemoveBox(context.Background(), "box-1", false)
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

// A long call doesn't hold up the others, and a cancelled one gets no reply.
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

func TestRemoveBoxPassesForce(t *testing.T) {
	fb := newFakeBackend()
	srv := New(fb, "1")
	for _, args := range []string{`{"box":"box-1"}`, `{"box":"box-2","force":true}`} {
		if res, rpcErr := toolCall(t, srv, "hutch_remove_box", args); rpcErr != nil || res.IsError {
			t.Fatalf("%s: %+v %+v", args, rpcErr, res)
		}
	}
	if len(fb.forced) != 2 || fb.forced[0] || !fb.forced[1] {
		t.Fatalf("force per call = %v, want [false true]", fb.forced)
	}
}

func TestWriteFileBase64(t *testing.T) {
	fb := newFakeBackend()
	srv := New(fb, "1.0.0")
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	call := func(args map[string]any) decodedRPCResponse {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "hutch_write_file", "arguments": args}})
		resp, _ := callRPC(t, srv, string(payload))
		return resp
	}
	resp := call(map[string]any{"box": "box-1", "path": "/workspace/all.bin", "encoding": "base64", "content": base64.StdEncoding.EncodeToString(all)})
	if resp.Error != nil {
		t.Fatalf("base64 write: %+v", resp.Error)
	}
	if got := fb.files["box-1"]["/workspace/all.bin"]; got != string(all) {
		t.Fatalf("backend got % x, want every byte value", got)
	}
	for _, args := range []map[string]any{
		{"box": "box-1", "path": "/workspace/x", "encoding": "base64", "content": "not base64!"},
		{"box": "box-1", "path": "/workspace/x", "encoding": "rot13", "content": "x"},
	} {
		if resp := call(args); resp.Error == nil || resp.Error.Code != errCodeInvalidParams {
			t.Fatalf("%v: want invalid params, got %+v", args, resp)
		}
	}
}

func TestProviderAndModelTools(t *testing.T) {
	srv := New(newFakeBackend(), "1.0.0")
	for _, name := range []string{"hutch_list_providers", "hutch_list_models"} {
		result, rpcErr := toolCall(t, srv, name, `{"profile":"work"}`)
		if rpcErr != nil || result.IsError {
			t.Fatalf("%s: result=%+v error=%+v", name, result, rpcErr)
		}
		_, rpcErr = toolCall(t, srv, name, `{"unexpected":true}`)
		if rpcErr == nil {
			t.Fatalf("%s accepted unknown argument", name)
		}
	}
}

// Every tool refuses an argument it doesn't have, by name.
func TestEveryToolRefusesAnUnknownArgument(t *testing.T) {
	s := New(&fakeBackend{}, "test")
	for _, tool := range toolDefinitions() {
		_, rpcErr := s.handleToolCall(t.Context(), json.RawMessage(`{"name":"`+tool.Name+`","arguments":{"no_such_argument":1}}`))
		if rpcErr == nil || !strings.Contains(rpcErr.Message, `unknown field "no_such_argument"`) {
			t.Errorf("%s: %+v, want the unknown argument refused", tool.Name, rpcErr)
		}
	}
}
