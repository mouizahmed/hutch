package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

type integrationHarness struct {
	server      *Server
	ts          *httptest.Server
	adminSecret string
	mu          sync.Mutex
	files       map[string]string
	lastExec    api.ExecParams
	lastRun     api.ExecParams
}

func newIntegrationHarness(t *testing.T) *integrationHarness {
	t.Helper()

	s, err := New(Config{Dir: t.TempDir(), HTTPListen: "127.0.0.1:7420"})
	if err != nil {
		t.Fatal(err)
	}

	h := &integrationHarness{
		server: s,
		files:  map[string]string{"/workspace/hello.txt": "initial\n"},
	}

	claudeStream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-e2e-1"}`,
		`{"type":"assistant","session_id":"sess-e2e-1","message":{"content":[{"type":"text","text":"Inspecting workspace. "},{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","session_id":"sess-e2e-1","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"hello.txt"}]}}`,
		`{"type":"result","session_id":"sess-e2e-1","result":"All checks passed!","is_error":false,"total_cost_usd":0.015,"usage":{"input_tokens":120,"output_tokens":35,"cache_read_input_tokens":12}}`,
	}, "\n") + "\n"

	serveWorkerWithStreams(t, s, "w1", api.Worker{
		Name:   "host1",
		CPUs:   8,
		MemMiB: 16384,
		Disk:   api.Disk{Total: 100 << 30, Free: 80 << 30},
	}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			return api.Box{
				ID:      p.ID,
				State:   "running",
				Image:   p.Image,
				VCPUs:   p.VCPUs,
				MemMiB:  p.MemMiB,
				Created: time.Now().UTC(),
			}, nil
		},
		api.BoxSleep: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			b, err := s.store.box(p.ID)
			if err != nil {
				return nil, err
			}
			b.State = "asleep"
			return b, nil
		},
		api.BoxWake: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			b, err := s.store.box(p.ID)
			if err != nil {
				return nil, err
			}
			b.State = "running"
			return b, nil
		},
		api.BoxRm: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, nil
		},
		api.BoxExec: func(_ context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			h.mu.Lock()
			h.lastExec = p
			h.mu.Unlock()

			// Read file / list directory script.
			if len(p.Argv) >= 5 && p.Argv[0] == "sh" && p.Argv[1] == "-c" && strings.Contains(p.Argv[2], "head -c 4194304") {
				target := p.Argv[4]
				if target == "/workspace" {
					_ = out.Stdout([]byte("D\nhello.txt\n"))
					return rpc.ExitCode(0), nil
				}
				h.mu.Lock()
				content, ok := h.files[target]
				h.mu.Unlock()
				if !ok {
					return rpc.ExitCode(44), nil
				}
				_ = out.Stdout([]byte("F\n" + content))
				return rpc.ExitCode(0), nil
			}
			// Git diff script.
			if len(p.Argv) >= 3 && p.Argv[0] == "sh" && strings.Contains(p.Argv[2], "__HUTCH_DIFF__") {
				_ = out.Stdout([]byte("main\n__HUTCH_STATUS__\n M hello.txt\n\n__HUTCH_DIFF__\ndiff --git a/hello.txt b/hello.txt\n+updated\n"))
				return rpc.ExitCode(0), nil
			}
			// Regular exec.
			_ = out.Stdout([]byte("exec-ok\n"))
			_ = out.Stderr([]byte("exec-warn\n"))
			return rpc.ExitCode(0), nil
		},
	}, rpc.Streams{
		api.BoxExecIn: func(_ context.Context, params json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			// Write file stream.
			if len(p.Argv) >= 5 && p.Argv[0] == "sh" && strings.Contains(p.Argv[2], `cat > "$1"`) {
				target := p.Argv[4]
				var buf bytes.Buffer
				for {
					var in guestproto.Input
					if err := wire.Read(conn, &in); err != nil {
						return err
					}
					if in.Type == guestproto.InputStdin {
						buf.Write(in.Data)
					}
					if in.Type == guestproto.InputEOF {
						break
					}
				}
				h.mu.Lock()
				h.files[target] = buf.String()
				h.mu.Unlock()
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
			}

			// Headless run stream.
			h.mu.Lock()
			h.lastRun = p
			h.mu.Unlock()
			var in guestproto.Input
			if err := wire.Read(conn, &in); err != nil {
				return err
			}
			mid := len(claudeStream) / 2
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(claudeStream[:mid])})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(claudeStream[mid:])})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStderr, Data: []byte("agent-stderr\n")})
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
		},
	})

	admin, err := s.createToken(api.TokenCreateParams{Name: "bootstrap-admin"})
	if err != nil {
		t.Fatal(err)
	}
	h.adminSecret = admin.Secret

	h.ts = httptest.NewServer(s.HTTPHandler())
	t.Cleanup(h.ts.Close)

	return h
}

func TestSDKAgainstRealHTTPServer(t *testing.T) {
	h := newIntegrationHarness(t)
	ctx := t.Context()

	adminClient := apiclient.New(h.ts.URL, h.adminSecret)

	// 1. Health check.
	health, err := adminClient.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if health.Status != "ok" {
		t.Fatalf("health.Status = %q, want %q", health.Status, "ok")
	}

	// 2. Token lifecycle: CreateToken -> ListTokens -> use scoped token -> DeleteToken.
	scopedTokResp, err := adminClient.CreateToken(ctx, apiclient.CreateTokenRequest{
		Name:   "sdk-e2e-scoped",
		Scopes: []string{"boxes:read", "boxes:write", "exec", "run", "events"},
		TTL:    "1h",
	})
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if !strings.HasPrefix(scopedTokResp.Token.ID, "tok_") || !strings.HasPrefix(scopedTokResp.Secret, "ht_") {
		t.Fatalf("unexpected token response: %+v", scopedTokResp)
	}

	tokens, err := adminClient.ListTokens(ctx)
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	var foundScoped bool
	for _, tok := range tokens {
		if tok.ID == scopedTokResp.Token.ID && tok.Name == "sdk-e2e-scoped" {
			foundScoped = true
			break
		}
	}
	if !foundScoped {
		t.Fatalf("created token %q not found in ListTokens: %+v", scopedTokResp.Token.ID, tokens)
	}

	// Use the scoped token for box, exec, file, diff, run, and event operations.
	client := apiclient.New(h.ts.URL, scopedTokResp.Secret)

	// 3. CreateBox, ListBoxes, GetBox, SleepBox, WakeBox.
	created, err := client.CreateBox(ctx, apiclient.CreateBoxRequest{
		ID:     "sdk-box-1",
		Image:  "base",
		VCPUs:  2,
		MemMiB: 2048,
	})
	if err != nil {
		t.Fatalf("CreateBox: %v", err)
	}
	if created.ID != "sdk-box-1" || created.State != "running" {
		t.Fatalf("unexpected created box: %+v", created)
	}

	boxes, err := client.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("ListBoxes: %v", err)
	}
	if len(boxes) != 1 || boxes[0].ID != "sdk-box-1" {
		t.Fatalf("unexpected ListBoxes: %+v", boxes)
	}

	got, err := client.GetBox(ctx, "sdk-box-1")
	if err != nil {
		t.Fatalf("GetBox: %v", err)
	}
	if got.ID != "sdk-box-1" || got.State != "running" {
		t.Fatalf("unexpected GetBox: %+v", got)
	}

	slept, err := client.SleepBox(ctx, "sdk-box-1")
	if err != nil {
		t.Fatalf("SleepBox: %v", err)
	}
	if slept.State != "asleep" {
		t.Fatalf("SleepBox state = %q, want asleep", slept.State)
	}

	woken, err := client.WakeBox(ctx, "sdk-box-1")
	if err != nil {
		t.Fatalf("WakeBox: %v", err)
	}
	if woken.State != "running" {
		t.Fatalf("WakeBox state = %q, want running", woken.State)
	}

	// 4. Exec, WriteFile, ReadFile, GitDiff.
	execRes, err := client.Exec(ctx, "sdk-box-1", apiclient.ExecRequest{
		Command: "echo hello",
		Dir:     "/workspace",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if execRes.ExitCode != 0 || execRes.Stdout != "exec-ok\n" || execRes.Stderr != "exec-warn\n" {
		t.Fatalf("unexpected ExecResult: %+v", execRes)
	}

	if err := client.WriteFile(ctx, "sdk-box-1", "notes.txt", "sdk-content\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fc, err := client.ReadFile(ctx, "sdk-box-1", "notes.txt")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if fc.IsDir || fc.Path != "/workspace/notes.txt" || fc.Content != "sdk-content\n" {
		t.Fatalf("unexpected FileContent: %+v", fc)
	}

	diffRes, err := client.GitDiff(ctx, "sdk-box-1")
	if err != nil {
		t.Fatalf("GitDiff: %v", err)
	}
	if diffRes.Branch != "main" || !strings.Contains(diffRes.Status, "hello.txt") || !strings.Contains(diffRes.Diff, "diff --git") {
		t.Fatalf("unexpected GitDiffResult: %+v", diffRes)
	}

	// 5. Run (JSON collected mode).
	runRes, err := client.Run(ctx, "sdk-box-1", apiclient.RunRequest{
		Prompt: "check workspace",
		Agent:  "claude",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if runRes.SessionID != "sess-e2e-1" {
		t.Fatalf("Run.SessionID = %q, want sess-e2e-1", runRes.SessionID)
	}
	if runRes.Text != "All checks passed!" {
		t.Fatalf("Run.Text = %q, want %q", runRes.Text, "All checks passed!")
	}
	if len(runRes.ToolsUsed) != 1 || runRes.ToolsUsed[0] != "Bash" {
		t.Fatalf("Run.ToolsUsed = %+v, want [Bash]", runRes.ToolsUsed)
	}
	if runRes.ExitCode != 0 || runRes.IsError {
		t.Fatalf("Run exit/error = (%d, %v), want (0, false)", runRes.ExitCode, runRes.IsError)
	}
	if runRes.Usage == nil || runRes.Usage.InputTokens != 120 || runRes.Usage.OutputTokens != 35 {
		t.Fatalf("unexpected Run.Usage: %+v", runRes.Usage)
	}

	// 6. RunStream (SSE streaming mode).
	var streamEvents []headless.Event
	if err := client.RunStream(ctx, "sdk-box-1", apiclient.RunRequest{
		Prompt: "stream check",
		Agent:  "claude",
	}, func(ev headless.Event) error {
		streamEvents = append(streamEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("RunStream: %v", err)
	}

	wantOrder := []headless.EventType{
		headless.EventSession,
		headless.EventText,
		headless.EventToolUse,
		headless.EventResult,
		headless.EventExit,
	}
	orderIdx := 0
	for _, ev := range streamEvents {
		if orderIdx < len(wantOrder) && ev.Type == wantOrder[orderIdx] {
			orderIdx++
		}
	}
	if orderIdx != len(wantOrder) {
		gotTypes := make([]headless.EventType, len(streamEvents))
		for i, ev := range streamEvents {
			gotTypes[i] = ev.Type
		}
		t.Fatalf("RunStream event order mismatch: got %v, want subsequence %v", gotTypes, wantOrder)
	}

	// 7. Events (SSE): verify initial snapshot, live event on box creation/removal, and clean cancel.
	evCtx, cancelEvents := context.WithTimeout(ctx, 5*time.Second)
	defer cancelEvents()

	evCh := make(chan apiclient.SSEEvent, 64)
	evErrCh := make(chan error, 1)
	go func() {
		evErrCh <- client.Events(evCtx, func(ev apiclient.SSEEvent) error {
			select {
			case evCh <- ev:
			case <-evCtx.Done():
			}
			return nil
		})
	}()

	var sawInitialBox, sawSynced bool
	for !sawSynced {
		select {
		case rawEv := <-evCh:
			var ev api.Event
			if err := json.Unmarshal(rawEv.Data, &ev); err != nil {
				t.Fatalf("unmarshal SSE event data: %v", err)
			}
			if ev.Type == api.EventBox && ev.Box != nil && ev.Box.ID == "sdk-box-1" {
				sawInitialBox = true
			}
			if ev.Type == api.EventSynced {
				sawSynced = true
			}
		case <-evCtx.Done():
			t.Fatal("timed out waiting for initial SSE snapshot")
		}
	}
	if !sawInitialBox {
		t.Fatal("initial SSE snapshot did not include sdk-box-1")
	}

	// Trigger live create + remove events and verify they arrive over SSE.
	if _, err := client.CreateBox(ctx, apiclient.CreateBoxRequest{ID: "sdk-box-live", Image: "base"}); err != nil {
		t.Fatalf("CreateBox live: %v", err)
	}
	var sawLiveCreate bool
	for !sawLiveCreate {
		select {
		case rawEv := <-evCh:
			var ev api.Event
			if err := json.Unmarshal(rawEv.Data, &ev); err != nil {
				t.Fatalf("unmarshal live create event: %v", err)
			}
			if ev.Type == api.EventBox && ev.Box != nil && ev.Box.ID == "sdk-box-live" {
				sawLiveCreate = true
			}
		case <-evCtx.Done():
			t.Fatal("timed out waiting for live box create SSE event")
		}
	}

	if err := client.RemoveBox(ctx, "sdk-box-live", false); err != nil {
		t.Fatalf("RemoveBox live: %v", err)
	}
	var sawLiveRemove bool
	for !sawLiveRemove {
		select {
		case rawEv := <-evCh:
			var ev api.Event
			if err := json.Unmarshal(rawEv.Data, &ev); err != nil {
				t.Fatalf("unmarshal live remove event: %v", err)
			}
			if ev.Type == api.EventBoxRemoved && ev.ID == "sdk-box-live" {
				sawLiveRemove = true
			}
		case <-evCtx.Done():
			t.Fatal("timed out waiting for live box remove SSE event")
		}
	}

	// Cancel context and verify Events returns nil cleanly.
	cancelEvents()
	if err := <-evErrCh; err != nil {
		t.Fatalf("Events after context cancel returned error: %v, want nil", err)
	}

	// 8. Scoped token restricted to ["only-box"] -> 403 *apiclient.APIError when accessing another box.
	restrictedTok, err := adminClient.CreateToken(ctx, apiclient.CreateTokenRequest{
		Name:   "only-box-token",
		Scopes: []string{"boxes:read", "boxes:write", "exec", "run"},
		Boxes:  []string{"only-box"},
	})
	if err != nil {
		t.Fatalf("CreateToken restricted: %v", err)
	}
	restrictedClient := apiclient.New(h.ts.URL, restrictedTok.Secret)
	_, err = restrictedClient.GetBox(ctx, "sdk-box-1")
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("restricted GetBox err = %v, want *apiclient.APIError with status 403", err)
	}

	// 9. RemoveBox + verify GetBox returns 404 *apiclient.APIError.
	if err := client.RemoveBox(ctx, "sdk-box-1", false); err != nil {
		t.Fatalf("RemoveBox: %v", err)
	}
	_, err = client.GetBox(ctx, "sdk-box-1")
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("GetBox after RemoveBox err = %v, want *apiclient.APIError with status 404", err)
	}

	// 10. DeleteToken + verify token is revoked.
	if err := adminClient.DeleteToken(ctx, scopedTokResp.Token.ID); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	_, err = client.ListBoxes(ctx)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ListBoxes with deleted token err = %v, want *apiclient.APIError with status 401", err)
	}
}

func TestMCPOverSDKAgainstRealHTTPServer(t *testing.T) {
	h := newIntegrationHarness(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// What hutch mcp --url does: each message to /mcp.
	mcp := mcpserver.NewProxy(func(ctx context.Context, msg []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+"/mcp", bytes.NewReader(msg))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+h.adminSecret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- mcp.ServeStdio(ctx, inR, outW)
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)
	nextID := 1

	callRPC := func(method string, params any) map[string]any {
		t.Helper()
		id := nextID
		nextID++

		req := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
		}
		if params != nil {
			req["params"] = params
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal %s: %v", method, err)
		}
		b = append(b, '\n')
		if _, err := inW.Write(b); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}

		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response for %s: %v", method, err)
		}
		var resp map[string]any
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("unmarshal response for %s: %v (raw: %s)", method, err, string(line))
		}
		if resp["error"] != nil {
			t.Fatalf("unexpected JSON-RPC error for %s: %+v", method, resp["error"])
		}
		res, ok := resp["result"].(map[string]any)
		if !ok {
			t.Fatalf("missing result object for %s: %+v", method, resp)
		}
		return res
	}

	callTool := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res := callRPC("tools/call", map[string]any{
			"name":      name,
			"arguments": args,
		})
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool %s returned isError=true: %+v", name, res)
		}
		return res
	}

	// 1. initialize
	initRes := callRPC("initialize", map[string]any{
		"protocolVersion": mcpserver.ProtocolVersion,
		"clientInfo":      map[string]any{"name": "e2e-test", "version": "1.0"},
	})
	if initRes["protocolVersion"] != mcpserver.ProtocolVersion {
		t.Fatalf("initialize protocolVersion = %v, want %s", initRes["protocolVersion"], mcpserver.ProtocolVersion)
	}

	// 2. tools/list
	listToolsRes := callRPC("tools/list", nil)
	tools, ok := listToolsRes["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("unexpected tools/list result: %+v", listToolsRes)
	}

	// 3. hutch_create_box
	createRes := callTool("hutch_create_box", map[string]any{
		"id":      "mcp-e2e-box",
		"image":   "base",
		"vcpus":   2,
		"mem_mib": 2048,
	})
	createdBox := createRes["structuredContent"].(map[string]any)
	if createdBox["id"] != "mcp-e2e-box" || createdBox["state"] != "running" {
		t.Fatalf("unexpected hutch_create_box structuredContent: %+v", createdBox)
	}

	// 4. hutch_list_boxes
	listBoxesRes := callTool("hutch_list_boxes", map[string]any{})
	listed := listBoxesRes["structuredContent"].(map[string]any)["boxes"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["id"] != "mcp-e2e-box" {
		t.Fatalf("unexpected hutch_list_boxes result: %+v", listBoxesRes)
	}

	// 5. hutch_exec
	execRes := callTool("hutch_exec", map[string]any{
		"box":     "mcp-e2e-box",
		"command": "echo hi",
		"dir":     "/workspace",
	})
	execStruct := execRes["structuredContent"].(map[string]any)
	if int(execStruct["exit_code"].(float64)) != 0 || execStruct["stdout"] != "exec-ok\n" {
		t.Fatalf("unexpected hutch_exec result: %+v", execStruct)
	}

	// 6. hutch_write_file
	writeRes := callTool("hutch_write_file", map[string]any{
		"box":     "mcp-e2e-box",
		"path":    "mcp-note.txt",
		"content": "written via mcp\n",
	})
	writeStruct := writeRes["structuredContent"].(map[string]any)
	if okVal, _ := writeStruct["ok"].(bool); !okVal {
		t.Fatalf("unexpected hutch_write_file result: %+v", writeStruct)
	}

	// 7. hutch_read_file
	readRes := callTool("hutch_read_file", map[string]any{
		"box":  "mcp-e2e-box",
		"path": "mcp-note.txt",
	})
	readStruct := readRes["structuredContent"].(map[string]any)
	if readStruct["content"] != "written via mcp\n" || readStruct["path"] != "/workspace/mcp-note.txt" {
		t.Fatalf("unexpected hutch_read_file result: %+v", readStruct)
	}

	// 8. hutch_git_diff
	diffRes := callTool("hutch_git_diff", map[string]any{
		"box": "mcp-e2e-box",
	})
	diffStruct := diffRes["structuredContent"].(map[string]any)
	if diffStruct["branch"] != "main" || !strings.Contains(diffStruct["diff"].(string), "diff --git") {
		t.Fatalf("unexpected hutch_git_diff result: %+v", diffStruct)
	}

	// 9. hutch_run_agent
	runRes := callTool("hutch_run_agent", map[string]any{
		"box":    "mcp-e2e-box",
		"prompt": "verify repo",
		"agent":  "claude",
	})
	runStruct := runRes["structuredContent"].(map[string]any)
	if runStruct["session_id"] != "sess-e2e-1" || runStruct["text"] != "All checks passed!" || int(runStruct["exit_code"].(float64)) != 0 {
		t.Fatalf("unexpected hutch_run_agent result: %+v", runStruct)
	}

	// 10. resources/read hutch://boxes
	resourceRes := callRPC("resources/read", map[string]any{
		"uri": "hutch://boxes",
	})
	contents := resourceRes["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("unexpected resources/read contents: %+v", contents)
	}
	resText := contents[0].(map[string]any)["text"].(string)
	var resourceBoxes []mcpserver.BoxInfo
	if err := json.Unmarshal([]byte(resText), &resourceBoxes); err != nil {
		t.Fatalf("unmarshal hutch://boxes resource: %v", err)
	}
	if len(resourceBoxes) != 1 || resourceBoxes[0].ID != "mcp-e2e-box" {
		t.Fatalf("unexpected hutch://boxes resource boxes: %+v", resourceBoxes)
	}

	// 11. hutch_remove_box
	rmRes := callTool("hutch_remove_box", map[string]any{
		"id": "mcp-e2e-box",
	})
	rmStruct := rmRes["structuredContent"].(map[string]any)
	if okVal, _ := rmStruct["ok"].(bool); !okVal || rmStruct["id"] != "mcp-e2e-box" {
		t.Fatalf("unexpected hutch_remove_box result: %+v", rmStruct)
	}

	// Close stdin pipe and verify ServeStdio shuts down cleanly.
	if err := inW.Close(); err != nil {
		t.Fatalf("close inW: %v", err)
	}
	if err := <-serveErrCh; err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
}
