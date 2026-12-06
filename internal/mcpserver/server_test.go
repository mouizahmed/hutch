package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	mu      sync.Mutex
	boxes   map[string]BoxInfo
	files   map[string]map[string]string // box -> path -> content
	errByOp map[string]error
	execFn  func(req ExecRequest) (ExecResult, error)
	agentFn func(req RunAgentRequest) (RunAgentResult, error)
	diffBy  map[string]GitDiffResult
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

func (f *fakeBackend) CreateBox(_ context.Context, req CreateBoxRequest) (BoxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("CreateBox"); err != nil {
		return BoxInfo{}, err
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

func (f *fakeBackend) RemoveBox(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkErrLocked("RemoveBox"); err != nil {
		return err
	}
	if _, ok := f.boxes[id]; !ok {
		return fmt.Errorf("box %q not found", id)
	}
	delete(f.boxes, id)
	delete(f.files, id)
	return nil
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
		"hutch_list_boxes",
		"hutch_get_box",
		"hutch_create_box",
		"hutch_exec",
		"hutch_run_agent",
		"hutch_read_file",
		"hutch_write_file",
		"hutch_git_diff",
		"hutch_wake_box",
		"hutch_sleep_box",
		"hutch_remove_box",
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
			validArgs:   `{"id":"box-1"}`,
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
			validArgs:   `{"id":"box-new","image":"ubuntu","branch":"dev","vcpus":2,"mem_mib":1024}`,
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
			validArgs:   `{"id":"box-2"}`,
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
			validArgs:   `{"id":"box-1"}`,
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
			validArgs:   `{"id":"box-2"}`,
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

	var input bytes.Buffer
	input.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n")
	input.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	input.WriteString("\n") // blank line should be skipped
	input.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":` + string(writeParams) + `}` + "\n")
	input.WriteString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"hutch_read_file","arguments":{"box":"box-1","path":"/workspace/large.txt"}}}` + "\n")
	input.WriteString(`{"jsonrpc":"2.0","id":4,"method":"ping"}`) // trailing line without newline

	var output bytes.Buffer
	if err := srv.ServeStdio(context.Background(), &input, &output); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d responses, want 4", len(lines))
	}

	// Verify response #3 (hutch_read_file) round-tripped the entire 192 KiB payload.
	var readResp decodedRPCResponse
	if err := json.Unmarshal([]byte(lines[2]), &readResp); err != nil {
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
