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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/guesttest"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func serveWorkerWithStreams(t *testing.T, s *Server, id string, info api.Worker, mux rpc.Mux, streams rpc.Streams) {
	t.Helper()
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := yamux.Server(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close(); srv.Close() })
	ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
	// box.files: a booted box gets the user layer written into it.
	for _, m := range []string{api.WorkerSettings, api.WorkerKeys, api.BoxFiles} {
		if mux[m] == nil {
			mux[m] = ok
		}
	}
	// A box without an environment forks the machine's default template, built
	// once: booted, given the agents (already "there" here), then put to sleep.
	if mux[api.BoxExec] == nil {
		mux[api.BoxExec] = func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return rpc.ExitCode(0), nil }
	}
	if mux[api.BoxSave] == nil {
		mux[api.BoxSave] = rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) { return s.store.box(p.ID) })
	}
	if mux[api.BoxSleep] == nil {
		mux[api.BoxSleep] = func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			b, _ := s.store.box(p.ID)
			b.State, b.Generation = "asleep", b.Generation+1
			return b, nil
		}
	}
	if mux[api.BoxWake] == nil {
		mux[api.BoxWake] = func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			b, _ := s.store.box(p.ID)
			b.State = "running"
			return b, nil
		}
	}
	if mux[api.BoxSetStore] == nil {
		mux[api.BoxSetStore] = func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.SetStoreParams
			_ = json.Unmarshal(raw, &p)
			b, _ := s.store.box(p.ID)
			return b, nil
		}
	}
	if mux[api.BoxResize] == nil {
		mux[api.BoxResize] = func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ResizeParams
			_ = json.Unmarshal(raw, &p)
			b, _ := s.store.box(p.ID)
			if p.VCPUs > 0 {
				b.VCPUs = p.VCPUs
			}
			if p.MemMiB > 0 {
				b.MemMiB = p.MemMiB
			}
			return b, nil
		}
	}
	if mux[api.BoxFork] == nil {
		mux[api.BoxFork] = func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			src, _ := s.store.box(p.Source)
			return api.Box{ID: p.ID, State: "running", Image: src.Image, VCPUs: src.VCPUs, MemMiB: src.MemMiB, Created: time.Now().UTC()}, nil
		}
	}
	fakeNetwork(s, mux)
	go rpc.Serve(t.Context(), srv, mux, guesttest.Streams(mux, streams))
	if err := s.store.ensureWorker(id, info.Name); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen(id, info); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.workers[id] = &workerConn{id: id, sess: sess, info: info, environments: map[string]bool{}}
	s.mu.Unlock()
}

func doHTTPJSON(t *testing.T, method, url, token string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// Every /v1 route registered on the mux in this package's source must be in
// the OpenAPI spec, so a route added without a spec entry fails here.
func TestOpenAPIDocumentsEveryV1Route(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir(), HTTPListen: "127.0.0.1:7420"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/openapi.json", "", nil)
	defer resp.Body.Close()
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}

	pattern := regexp.MustCompile(`^(?:([A-Z]+) )?(/v1/\S*)$`)
	for pat := range registeredRoutes(t) {
		m := pattern.FindStringSubmatch(pat)
		if m == nil {
			continue
		}
		method, path := strings.ToLower(m[1]), strings.ReplaceAll(m[2], "...}", "}")
		ops, ok := spec.Paths[path]
		if !ok {
			t.Errorf("%s: openapi spec missing path %s", pat, path)
		} else if _, ok := ops[method]; method != "" && !ok {
			t.Errorf("%s: openapi spec path %s has no %s operation", pat, path, method)
		}
	}
}

func TestHTTPHealthAndOpenAPI(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir(), HTTPListen: "127.0.0.1:7420"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Health (unauthenticated).
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/health", "", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/health status = %d, want 200", resp.StatusCode)
	}
	var health map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "ok" || health["api_listen"] != "127.0.0.1:7420" {
		t.Fatalf("unexpected health payload: %+v", health)
	}

	// OpenAPI 3.1 (unauthenticated).
	resp2 := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/openapi.json", "", nil)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/openapi.json status = %d, want 200", resp2.StatusCode)
	}
	var spec struct {
		OpenAPI string         `json:"openapi"`
		Paths   map[string]any `json:"paths"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	if spec.OpenAPI != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", spec.OpenAPI)
	}
	for _, p := range []string{"/v1/health", "/v1/boxes", "/v1/boxes/{id}/run", "/v1/events", "/v1/tokens", "/mcp"} {
		if _, ok := spec.Paths[p]; !ok {
			t.Errorf("openapi spec missing path %q", p)
		}
	}
	// Create and fork take an Idempotency-Key header.
	for _, p := range []string{"/v1/boxes", "/v1/boxes/{id}/fork"} {
		op, _ := spec.Paths[p].(map[string]any)["post"].(map[string]any)
		params, _ := json.Marshal(op["parameters"])
		if !strings.Contains(string(params), `"in":"header"`) || !strings.Contains(string(params), `"name":"Idempotency-Key"`) {
			t.Errorf("POST %s parameters %s: want the Idempotency-Key header", p, params)
		}
	}

	// api.info RPC.
	infoRes, err := s.apiInfo(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	info := infoRes.(api.APIInfoResult)
	if info.Listen != "127.0.0.1:7420" || info.Active {
		t.Fatalf("unexpected api.info: %+v", info)
	}
}

func TestHTTPTokensAuthScopesAndBoxAllowlist(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "alpha", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "beta", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// Create bootstrap admin token.
	res, err := s.createToken(api.TokenCreateParams{Name: "admin-cli"})
	if err != nil {
		t.Fatal(err)
	}
	adminTok := res
	if !strings.HasPrefix(adminTok.Token.ID, "tok_") || !strings.HasPrefix(adminTok.Secret, "ht_") {
		t.Fatalf("unexpected token format: id=%q secret=%q", adminTok.Token.ID, adminTok.Secret)
	}
	if !adminTok.Token.HasScope("admin") || !adminTok.Token.HasScope("run") {
		t.Fatalf("default scopes should include admin: %+v", adminTok.Token.Scopes)
	}

	// Reject unknown scope.
	if _, err := s.createToken(api.TokenCreateParams{Name: "bad", Scopes: []string{"nope"}}); err == nil {
		t.Fatal("expected error for unknown scope")
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Missing bearer -> 401.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", resp.StatusCode)
	}

	// Invalid bearer -> 401.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", "ht_invalid", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid bearer status = %d, want 401", resp.StatusCode)
	}

	// Create scoped token restricted to box "alpha" with boxes:read only via HTTP.
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/tokens", adminTok.Secret, api.TokenCreateParams{
		Name:   "reader-alpha",
		Scopes: []string{"boxes:read"},
		Boxes:  []string{"alpha"},
		TTL:    "1h",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/tokens status = %d, want 201", resp.StatusCode)
	}
	var readTok api.TokenCreateResult
	if err := json.NewDecoder(resp.Body).Decode(&readTok); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// GET /v1/boxes with restricted token returns only "alpha".
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", readTok.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/boxes status = %d, want 200", resp.StatusCode)
	}
	var boxes []api.Box
	if err := json.NewDecoder(resp.Body).Decode(&boxes); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(boxes) != 1 || boxes[0].ID != "alpha" {
		t.Fatalf("expected only box alpha, got %+v", boxes)
	}

	// GET /v1/boxes/beta -> 403 (box allowlist).
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/beta", readTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v1/boxes/beta status = %d, want 403", resp.StatusCode)
	}

	// POST /v1/boxes with boxes:read token -> 403 (scope enforcement).
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", readTok.Secret, map[string]any{"id": "gamma"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /v1/boxes status = %d, want 403", resp.StatusCode)
	}

	// GET /v1/tokens with non-admin -> 403.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/tokens", readTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v1/tokens status = %d, want 403", resp.StatusCode)
	}

	// GET /v1/tokens with admin -> lists 2 tokens.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/tokens", adminTok.Secret, nil)
	var toks []api.APIToken
	if err := json.NewDecoder(resp.Body).Decode(&toks); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(toks) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(toks))
	}

	// Expired token -> 401.
	expTok, err := s.createToken(api.TokenCreateParams{Name: "expired", Scopes: []string{"boxes:read"}, TTL: "1ms"})
	if err != nil {
		t.Fatal(err)
	}
	// Backdate expiration in DB so the test never flakes on clock granularity.
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := s.store.writeDB.Exec(`UPDATE api_tokens SET expires = ? WHERE id = ?`, past, expTok.Token.ID); err != nil {
		t.Fatal(err)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", expTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired token status = %d, want 401", resp.StatusCode)
	}

	// Delete token -> 200, then using it -> 401.
	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/tokens/"+readTok.Token.ID, adminTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /v1/tokens status = %d, want 200", resp.StatusCode)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes", readTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted token status = %d, want 401", resp.StatusCode)
	}
}

func TestHTTPBoxesExecFilesDiffAndRun(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		files    = map[string]string{"/workspace/hello.txt": "initial\n"}
		lastExec api.ExecParams
		lastRun  api.ExecParams
	)

	claudeStream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-42"}`,
		`{"type":"assistant","session_id":"sess-42","message":{"content":[{"type":"text","text":"Working on it. "},{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","session_id":"sess-42","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"hello.txt"}]}}`,
		`{"type":"result","session_id":"sess-42","result":"All done!","is_error":false,"total_cost_usd":0.012,"usage":{"input_tokens":100,"output_tokens":25,"cache_read_input_tokens":10}}`,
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
			_ = rpc.Decode(params, &p)
			b, _ := s.store.box(p.ID)
			b.State = "asleep"
			return b, nil
		},
		api.BoxWake: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = rpc.Decode(params, &p)
			b, _ := s.store.box(p.ID)
			b.State = "running"
			return b, nil
		},
		api.BoxStatus: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			s.mu.Lock()
			g := s.gitStates[p.ID]
			s.mu.Unlock()
			return guestproto.Status{Git: &g}, nil
		},
		api.BoxRm: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, nil
		},
		api.BoxExec: func(_ context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			lastExec = p
			mu.Unlock()

			// Read file / directory script.
			if len(p.Argv) >= 4 && p.Argv[0] == "sh" && p.Argv[1] == "-c" && strings.Contains(p.Argv[2], "head -c 4194304") {
				target := p.Argv[4]
				mu.Lock()
				content, ok := files[target]
				mu.Unlock()
				if target == "/workspace" {
					_ = out.Stdout([]byte("D\nhello.txt\n"))
					return rpc.ExitCode(0), nil
				}
				if !ok {
					return rpc.ExitCode(44), nil
				}
				_ = out.Stdout([]byte("F\n" + content))
				return rpc.ExitCode(0), nil
			}
			// Git diff script.
			if len(p.Argv) >= 3 && p.Argv[0] == "sh" && strings.Contains(p.Argv[2], "__HUTCH_DIFF__") {
				_ = out.Stdout([]byte("main\n__HUTCH_STATUS__\n M hello.txt\n\n__HUTCH_DIFF__\ndiff --git a/hello.txt b/hello.txt\n"))
				return rpc.ExitCode(0), nil
			}
			// Regular exec.
			_ = out.Stdout([]byte("exec-ok\n"))
			_ = out.Stderr([]byte("warn\n"))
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
				mu.Lock()
				files[target] = buf.String()
				mu.Unlock()
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
			}

			// Headless run stream.
			mu.Lock()
			lastRun = p
			mu.Unlock()
			var in guestproto.Input
			if err := wire.Read(conn, &in); err != nil {
				return err
			}
			// Split across two chunks to test LineScanner buffering.
			mid := len(claudeStream) / 2
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(claudeStream[:mid])})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStderr, Data: []byte("debug stderr\n")})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(claudeStream[mid:])})
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
		},
	})

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// POST /v1/boxes
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", admin.Secret, map[string]any{
		"id":      "dev-1",
		"image":   "base",
		"vcpus":   2,
		"mem_mib": 2048,
	})
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /v1/boxes status = %d: %s", resp.StatusCode, body)
	}
	var created api.Box
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if created.ID != "dev-1" || created.State != "running" {
		t.Fatalf("unexpected created box: %+v", created)
	}

	// GET /v1/boxes/dev-1
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/dev-1", admin.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/boxes/dev-1 status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// GET /v1/boxes/missing -> 404, in the one error shape
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/missing", admin.Secret, nil)
	var apiErr struct{ Error, Code string }
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" || apiErr.Error != `no box "missing"` {
		t.Fatalf("GET /v1/boxes/missing = %d %+v, want 404 not_found", resp.StatusCode, apiErr)
	}

	// POST /v1/boxes/dev-1/exec
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/dev-1/exec", admin.Secret, map[string]any{
		"command": "echo hi",
		"dir":     "/workspace/sub",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/boxes/dev-1/exec status = %d", resp.StatusCode)
	}
	var execRes execHTTPResponse
	if err := json.NewDecoder(resp.Body).Decode(&execRes); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if execRes.ExitCode != 0 || execRes.Stdout != "exec-ok\n" || execRes.Stderr != "warn\n" {
		t.Fatalf("unexpected exec response: %+v", execRes)
	}
	mu.Lock()
	gotArgv := lastExec.Argv
	mu.Unlock()
	if len(gotArgv) < 5 || gotArgv[0] != "sh" || gotArgv[4] != "/workspace/sub" {
		t.Fatalf("expected dir wrapper in exec argv, got %+v", gotArgv)
	}

	// PUT /v1/boxes/dev-1/files
	resp = doHTTPJSON(t, http.MethodPut, ts.URL+"/v1/boxes/dev-1/files", admin.Secret, map[string]any{
		"path":    "notes.txt",
		"content": "hello world",
	})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT /v1/boxes/dev-1/files status = %d: %s", resp.StatusCode, body)
	}
	var writeRes map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&writeRes); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if writeRes["path"] != "/workspace/notes.txt" || int(writeRes["bytes"].(float64)) != len("hello world") {
		t.Fatalf("unexpected write file response: %+v", writeRes)
	}

	// GET /v1/boxes/dev-1/files?path=notes.txt
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/dev-1/files?path=notes.txt", admin.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET file status = %d", resp.StatusCode)
	}
	var fc mcpserver.FileContent
	if err := json.NewDecoder(resp.Body).Decode(&fc); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if fc.IsDir || fc.Content != "hello world" || fc.Path != "/workspace/notes.txt" {
		t.Fatalf("unexpected file content: %+v", fc)
	}

	// GET /v1/boxes/dev-1/files (directory listing)
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/dev-1/files", admin.Secret, nil)
	var dirFC mcpserver.FileContent
	if err := json.NewDecoder(resp.Body).Decode(&dirFC); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !dirFC.IsDir || len(dirFC.Entries) != 1 || dirFC.Entries[0] != "hello.txt" {
		t.Fatalf("unexpected dir listing: %+v", dirFC)
	}

	// POST /v1/boxes/dev-1/run (JSON collected mode)
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/dev-1/run", admin.Secret, map[string]any{
		"prompt": "inspect workspace",
		"agent":  "claude",
	})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /run (json) status = %d: %s", resp.StatusCode, body)
	}
	var runRes runHTTPResponse
	if err := json.NewDecoder(resp.Body).Decode(&runRes); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if runRes.SessionID != "sess-42" || runRes.Text != "All done!" || runRes.ExitCode != 0 || runRes.IsError {
		t.Fatalf("unexpected run response: %+v", runRes)
	}
	if len(runRes.ToolsUsed) != 1 || runRes.ToolsUsed[0] != "Bash" {
		t.Fatalf("unexpected tools_used: %+v", runRes.ToolsUsed)
	}
	if runRes.Usage == nil || runRes.Usage.InputTokens != 100 || runRes.Usage.OutputTokens != 25 {
		t.Fatalf("unexpected usage: %+v", runRes.Usage)
	}
	if runRes.Stderr != "debug stderr\n" {
		t.Fatalf("unexpected stderr: %q", runRes.Stderr)
	}
	mu.Lock()
	runArgv := lastRun.Argv
	mu.Unlock()
	if len(runArgv) == 0 || !strings.Contains(strings.Join(runArgv, " "), "claude") {
		t.Fatalf("unexpected headless run argv: %+v", runArgv)
	}

	// POST /v1/boxes/dev-1/run (SSE streaming mode)
	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/dev-1/run", admin.Secret, map[string]any{
		"prompt": "inspect workspace",
		"agent":  "claude",
		"stream": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /run (sse) status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	var sseEvents []headless.Event
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			var ev headless.Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				t.Fatalf("bad SSE event json %q: %v", line, err)
			}
			sseEvents = append(sseEvents, ev)
		}
	}
	resp.Body.Close()
	if len(sseEvents) < 5 {
		t.Fatalf("expected at least 5 SSE events, got %d: %+v", len(sseEvents), sseEvents)
	}
	if sseEvents[0].Type != headless.EventSession || sseEvents[len(sseEvents)-1].Type != headless.EventExit {
		t.Fatalf("unexpected SSE event sequence: first=%s last=%s", sseEvents[0].Type, sseEvents[len(sseEvents)-1].Type)
	}

	// DELETE /v1/boxes/dev-1 refuses a box with work only in it, unless forced.
	s.mu.Lock()
	s.gitStates["dev-1"] = guestproto.GitStatus{Changes: 1, Unpushed: 2}
	s.mu.Unlock()
	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/boxes/dev-1", admin.Secret, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "2 unpushed commits and 1 uncommitted file") {
		t.Fatalf("DELETE with unpushed work = %d: %s", resp.StatusCode, body)
	}
	if _, err := s.store.box("dev-1"); err != nil {
		t.Fatalf("refused DELETE removed the box: %v", err)
	}
	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/boxes/dev-1?force=true", admin.Secret, nil)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("DELETE /v1/boxes/dev-1 status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
}

func TestHTTPEventsSSE(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "box-a", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "box-b", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// Scoped token: events scope, only allowed to see box-a.
	tok, err := s.createToken(api.TokenCreateParams{
		Name:   "events-a",
		Scopes: []string{"events"},
		Boxes:  []string{"box-a"},
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok.Secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/events status = %d, want 200", resp.StatusCode)
	}

	eventsCh := make(chan api.Event, 32)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev api.Event
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
					eventsCh <- ev
				}
			}
		}
		close(eventsCh)
	}()

	// Wait for initial synced snapshot; must see box-a and NOT box-b.
	var sawBoxA, sawSynced bool
	for !sawSynced {
		select {
		case ev, ok := <-eventsCh:
			if !ok {
				t.Fatal("SSE stream closed before synced")
			}
			if ev.Type == api.EventBox && ev.Box != nil {
				if ev.Box.ID == "box-b" {
					t.Fatalf("token should not receive event for disallowed box-b")
				}
				if ev.Box.ID == "box-a" {
					sawBoxA = true
				}
			}
			if ev.Type == api.EventSynced {
				sawSynced = true
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial SSE snapshot")
		}
	}
	if !sawBoxA {
		t.Fatal("did not receive initial box-a event")
	}

	// Trigger a live update on box-a and verify it arrives.
	if err := s.store.putBox(api.Box{ID: "box-a", Worker: "w1", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev, ok := <-eventsCh:
			if !ok {
				t.Fatal("SSE stream closed before live update")
			}
			if ev.Type == api.EventBox && ev.Box != nil && ev.Box.ID == "box-a" && ev.Box.State == "asleep" {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for live SSE update")
		}
	}
}

func TestHTTPMCPEndpoint(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	claudeLine := `{"type":"result","session_id":"mcp-sess-1","result":"MCP done!","is_error":false}` + "\n"
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1"}, rpc.Mux{}, rpc.Streams{
		api.BoxExecIn: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var in guestproto.Input
			_ = wire.Read(conn, &in)
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte(claudeLine)})
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
		},
	})
	if err := s.store.putBox(api.Box{ID: "mcp-box", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	adminTok, err := s.createToken(api.TokenCreateParams{Name: "mcp-admin"})
	if err != nil {
		t.Fatal(err)
	}
	readOnlyTok, err := s.createToken(api.TokenCreateParams{Name: "mcp-read", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Unauthenticated -> 401.
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/mcp", "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /mcp status = %d, want 401", resp.StatusCode)
	}

	mcpCall := func(token string, payload map[string]any) map[string]any {
		t.Helper()
		r := doHTTPJSON(t, http.MethodPost, ts.URL+"/mcp", token, payload)
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("POST /mcp status = %d: %s", r.StatusCode, b)
		}
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// initialize
	initResp := mcpCall(adminTok.Secret, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	})
	initRes := initResp["result"].(map[string]any)
	if initRes["protocolVersion"] != mcpserver.ProtocolVersion {
		t.Fatalf("unexpected protocolVersion: %+v", initRes)
	}

	// tools/list
	listResp := mcpCall(adminTok.Secret, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) == 0 {
		t.Fatal("expected non-empty MCP tools list")
	}

	// tools/call hutch_list_boxes
	boxesResp := mcpCall(adminTok.Secret, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "hutch_list_boxes",
			"arguments": map[string]any{},
		},
	})
	boxesResult := boxesResp["result"].(map[string]any)
	if isErr, _ := boxesResult["isError"].(bool); isErr {
		t.Fatalf("hutch_list_boxes returned error: %+v", boxesResult)
	}
	content0 := boxesResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(content0, "mcp-box") {
		t.Fatalf("hutch_list_boxes missing mcp-box: %s", content0)
	}

	// tools/call hutch_run_agent with admin token -> succeeds.
	runResp := mcpCall(adminTok.Secret, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "hutch_run_agent",
			"arguments": map[string]any{
				"box":    "mcp-box",
				"prompt": "say hi",
				"agent":  "claude",
			},
		},
	})
	runResult := runResp["result"].(map[string]any)
	if isErr, _ := runResult["isError"].(bool); isErr {
		t.Fatalf("hutch_run_agent returned error: %+v", runResult)
	}
	runText := runResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(runText, "MCP done!") {
		t.Fatalf("hutch_run_agent missing output: %s", runText)
	}

	// tools/call hutch_run_agent with boxes:read token -> isError: true (forbidden).
	deniedResp := mcpCall(readOnlyTok.Secret, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "hutch_run_agent",
			"arguments": map[string]any{
				"box":    "mcp-box",
				"prompt": "say hi",
			},
		},
	})
	deniedResult := deniedResp["result"].(map[string]any)
	if isErr, _ := deniedResult["isError"].(bool); !isErr {
		t.Fatalf("expected isError:true for missing run scope, got: %+v", deniedResult)
	}
}

// TestImageBootGetsUserLayer: a box booted straight from an image gets the
// user layer and its granted logins, as placeholders, like a forked box. The
// API grants all of them; an empty credentials list grants none.
func TestImageBootGetsUserLayer(t *testing.T) {
	s := newTestServer(t)
	var (
		mu    sync.Mutex
		wrote = map[string][]string{}
	)
	homes := newBoxHomes(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec:         homes.exec,
		api.BoxFiles: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.FilesParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			defer mu.Unlock()
			for _, f := range p.Files.Files {
				wrote[p.ID] = append(wrote[p.ID], f.Path+"="+string(f.Data))
			}
			return nil, nil
		},
	}, nil)
	// A gh login, as hutchd's own sign-in leaves it.
	newFakeGitHub(t)
	signIn(t, s, aliceToken)
	ghLogin := homes.hosts

	res, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	r := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", res.Secret, map[string]any{"id": "api-box", "image": "base"})
	r.Body.Close()
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/boxes = %d", r.StatusCode)
	}
	if f := ghLogin("api-box"); !strings.Contains(f, "gho_hutch") || strings.Contains(f, "real") {
		t.Fatalf("API box's gh login = %q, want a placeholder", f)
	}

	// The CLI sends the credentials setting: null grants all, [] none.
	for id, creds := range map[string][]string{"all-box": nil, "none-box": {}} {
		raw, _ := json.Marshal(api.BootParams{ID: id, Image: "base", Credentials: creds})
		if _, err := s.boxBoot(t.Context(), raw, nil); err != nil {
			t.Fatalf("boot %s: %v", id, err)
		}
	}
	if !strings.Contains(ghLogin("all-box"), "gho_hutch") {
		t.Fatal("a box booted with no credentials setting got no gh login")
	}
	mu.Lock()
	n := len(wrote["none-box"])
	mu.Unlock()
	if ghLogin("none-box") != "" || n == 0 {
		t.Fatalf("credentials=[] box: gh login %q, %d files (want config only)", ghLogin("none-box"), n)
	}
}

// TestDefaultTemplate: boxes without an environment fork their machine's default
// template, built once and rebuilt only when what it holds changes. It's no
// one's box: hidden from lists and refused to hand operations.
func TestDefaultTemplate(t *testing.T) {
	s := newTestServer(t)
	var (
		mu                  sync.Mutex
		boots, forks, rms   int
		bootImages, sources []string
		heldAtFork          = map[string]int{} // memory placement held on w1 while each box forked
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			boots++
			bootImages = append(bootImages, p.Image)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			src, _ := s.store.box(p.Source)
			s.mu.Lock()
			held := s.pending["w1"]
			s.mu.Unlock()
			mu.Lock()
			forks++
			sources = append(sources, p.Source)
			heldAtFork[p.ID] = held
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: src.Image, VCPUs: src.VCPUs, MemMiB: src.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			mu.Lock()
			rms++
			mu.Unlock()
			return nil, nil
		},
	}, nil)
	boot := func(p api.BootParams) api.Box {
		t.Helper()
		raw, _ := json.Marshal(p)
		res, err := s.boxBoot(t.Context(), raw, nil)
		if err != nil {
			t.Fatalf("boot %s: %v", p.ID, err)
		}
		return res.(api.Box)
	}
	tid := "hutch-default-w1"

	// A plain boot is just the image, as hutch's own runtime tests use it.
	boot(api.BootParams{ID: "plain", Image: "base", VCPUs: 1, MemMiB: 1024})
	mu.Lock()
	if boots != 1 || forks != 0 {
		t.Fatalf("a plain boot: %d boots, %d forks", boots, forks)
	}
	if _, err := s.store.box(tid); err == nil {
		t.Fatal("a plain boot built the default template")
	}
	boots = 0
	mu.Unlock()

	a, b := boot(api.BootParams{ID: "a", Image: "base", Agents: true}), boot(api.BootParams{ID: "b", Agents: true})
	mu.Lock()
	if boots != 1 || forks != 2 || sources[0] != tid || sources[1] != tid || rms != 0 {
		t.Fatalf("boots %d, forks %d from %v, %d removals: want it built once and forked twice", boots, forks, sources, rms)
	}
	mu.Unlock()
	if tb, err := s.store.box(tid); err != nil || tb.State != "asleep" || tb.Kind != api.BoxDefault || a.VCPUs != tb.VCPUs || b.MemMiB != tb.MemMiB {
		t.Fatalf("template %+v (%v); forks %+v %+v", tb, err, a, b)
	}

	// No one's box: not listed, not removable by hand.
	listed, _ := s.boxList(t.Context(), nil, nil)
	for _, x := range listed.([]api.Box) {
		if x.ID == tid {
			t.Fatal("the default template is listed")
		}
	}
	if _, err := s.boxRm(t.Context(), api.RmParams{ID: tid}); err == nil || !strings.Contains(err.Error(), "default template") {
		t.Fatalf("rm the default template = %v", err)
	}

	// A different size is a fork, resized.
	if c := boot(api.BootParams{ID: "c", VCPUs: 1, MemMiB: 1024, Agents: true}); c.VCPUs != 1 || c.MemMiB != 1024 {
		t.Fatalf("resized fork = %+v", c)
	}
	// It was placed at the size it asked for, not the template's.
	mu.Lock()
	if heldAtFork["c"] != 1024 || heldAtFork["b"] != 4096 {
		t.Fatalf("memory held while forking: c %d MiB, b %d MiB; want 1024 and 4096", heldAtFork["c"], heldAtFork["b"])
	}
	mu.Unlock()

	// What it holds changed (user-setup.sh): rebuilt before the next fork.
	l, v, _ := s.userLayer()
	l.UserSetup = "echo hi\n"
	if _, err := s.putUserLayer(t.Context(), api.UserPutConfigParams{BaseVersion: v, Layer: l, KeepSecrets: true}); err != nil {
		t.Fatal(err)
	}
	boot(api.BootParams{ID: "d", Agents: true})
	mu.Lock()
	if boots != 2 || rms != 1 {
		t.Fatalf("after user-setup.sh changed: %d boots, %d removals; want a rebuild", boots, rms)
	}
	mu.Unlock()

	// Your own image has no template: it boots, and gets the agents installed.
	boot(api.BootParams{ID: "e", Image: "hutch-custom", VCPUs: 2, MemMiB: 2048, Agents: true})
	mu.Lock()
	defer mu.Unlock()
	if boots != 3 || bootImages[len(bootImages)-1] != "hutch-custom" || forks != 4 {
		t.Fatalf("custom image: boots %d %v, forks %d", boots, bootImages, forks)
	}
}

// A token limited to some boxes can't fork another box, or start an environment box
// (which holds the environment's secret files). Audit 2026-12-09 S1/S6.
func TestCreateBoxScopedTokenSources(t *testing.T) {
	s := newTestServer(t)
	mine := &api.APIToken{Scopes: []string{"boxes:write"}, Boxes: []string{"mine"}}
	for _, req := range []createBoxHTTPRequest{
		{ID: "mine", From: "victim"},
		{ID: "mine", Environment: "github.com/me/app"},
	} {
		if _, status, err := s.createBoxFromReq(t.Context(), mine, req); status != http.StatusForbidden {
			t.Fatalf("%+v: status=%d err=%v; want 403", req, status, err)
		}
	}
	// Forking a box the token does reach gets past the check.
	both := &api.APIToken{Scopes: []string{"boxes:write"}, Boxes: []string{"mine", "theirs"}}
	if _, status, _ := s.createBoxFromReq(t.Context(), both, createBoxHTTPRequest{ID: "mine", From: "theirs"}); status == http.StatusForbidden {
		t.Fatal("fork of a reachable box refused")
	}
}

// A box exists only when making it worked: a boot the worker couldn't finish
// stays, failed, for its console; one whose setup failed after is removed; a
// request the worker refused leaves nothing.
func TestBoxCreationFailures(t *testing.T) {
	s := newTestServer(t)
	var (
		mu      sync.Mutex
		removed []string
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			switch p.ID {
			case "no-boot":
				return nil, errors.New("firecracker exited")
			case "bad name":
				return nil, rpc.Errorf(rpc.Invalid, "invalid box id %q", p.ID)
			}
			if p.Image == "nope" {
				return nil, rpc.Errorf(rpc.Invalid, "no image %q on this machine; images here: base", p.Image)
			}
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFiles: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return nil, errors.New("guest went away")
		},
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			removed = append(removed, p.ID)
			mu.Unlock()
			return nil, nil
		},
	}, nil)
	boot := func(id string) error {
		raw, _ := json.Marshal(api.BootParams{ID: id, Image: "base"})
		_, err := s.boxBoot(t.Context(), raw, nil)
		return err
	}

	if err := boot("no-boot"); err == nil {
		t.Fatal("boot no-boot: no error")
	}
	if b, err := s.store.box("no-boot"); err != nil || b.State != api.BoxFailed {
		t.Fatalf("no-boot = %+v, %v; want kept, failed", b, err)
	}

	if err := boot("half-made"); err == nil || !strings.Contains(err.Error(), "guest went away") {
		t.Fatalf("boot half-made: %v", err)
	}
	if _, err := s.store.box("half-made"); err == nil {
		t.Fatal("half-made box kept after its setup failed")
	}
	mu.Lock()
	gone := slices.Contains(removed, "half-made")
	mu.Unlock()
	if !gone {
		t.Fatal("half-made box not removed from its worker")
	}

	if err := boot("bad name"); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("boot 'bad name': %v, want invalid", err)
	}
	if _, err := s.store.box("bad name"); err == nil {
		t.Fatal("a refused box was recorded")
	}

	// An image the machine lacks is refused, naming the images it has, over
	// RPC and over POST /v1/boxes, and leaves no box.
	raw, _ := json.Marshal(api.BootParams{ID: "no-image", Image: "nope"})
	if _, err := s.boxBoot(t.Context(), raw, nil); rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "images here: base") {
		t.Fatalf("boot with a missing image: %v", err)
	}
	_, _, err := s.createBoxFromReq(t.Context(), &api.APIToken{Scopes: []string{"boxes:write"}}, createBoxHTTPRequest{ID: "no-image-http", Image: "nope"})
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "images here: base") {
		t.Fatalf("create with a missing image: %v", err)
	}
	for _, id := range []string{"no-image", "no-image-http"} {
		if _, err := s.store.box(id); err == nil {
			t.Fatalf("%s recorded after its image was refused", id)
		}
	}
}

func TestMCPMachinePlacementAndDrain(t *testing.T) {
	s := newTestServer(t)
	const class = "x86_64-intel/fc-1"
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1", Class: class, CPUs: 8, MemMiB: 8192, Disk: api.Disk{Total: 100 << 30, Free: 50 << 30}}, rpc.Mux{}, nil)
	s.local = "w1"
	for _, id := range []string{"offline", "removed"} {
		if err := s.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.setWorkerGone("removed"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "source", State: api.BoxAsleep, Worker: "w1", Class: class, MemMiB: 1024, VCPUs: 1, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "source")
	if err := s.store.putBox(api.Box{ID: "busy", State: api.BoxRunning, Worker: "w1", MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	reader, err := s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}, Boxes: []string{"source"}})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	call := func(token, name string, args map[string]string, wantError bool) json.RawMessage {
		t.Helper()
		r := doHTTPJSON(t, http.MethodPost, ts.URL+"/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		defer r.Body.Close()
		var reply struct {
			Result *struct {
				IsError           bool
				StructuredContent json.RawMessage
				Content           []struct{ Text string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.Result == nil || reply.Result.IsError != wantError {
			t.Fatalf("%s: %+v", name, reply.Result)
		}
		if wantError && !strings.Contains(reply.Result.Content[0].Text, "forbidden") {
			t.Fatalf("%s: %+v", name, reply.Result.Content)
		}
		return reply.Result.StructuredContent
	}
	id := map[string]string{"id": "w1"}
	list := func() []mcpserver.MachineInfo {
		t.Helper()
		var result struct{ Machines []mcpserver.MachineInfo }
		if err := json.Unmarshal(call(reader.Secret, "hutch_list_machines", map[string]string{}, false), &result); err != nil {
			t.Fatal(err)
		}
		return result.Machines
	}
	call(reader.Secret, "hutch_drain_machine", id, true)
	machines := list()
	if len(machines) != 2 {
		t.Fatalf("machines = %+v", machines)
	}
	var target string
	for _, m := range machines {
		switch m.ID {
		case "offline":
			if m.Online {
				t.Fatal("offline machine reported online")
			}
		case "w1":
			if m.Online && m.Lead && !m.Draining && m.Runtime == "firecracker" && m.CPUs == 8 && m.MemFreeMiB == 6144 && m.DiskFreeBytes == 50<<30 {
				target = m.Name
			}
		default:
			t.Fatalf("unexpected machine: %+v", m)
		}
	}
	if target == "" {
		t.Fatalf("no eligible machine: %+v", machines)
	}
	var fork mcpserver.BoxInfo
	if err := json.Unmarshal(call(admin.Secret, "hutch_fork_box", map[string]string{"box": "source", "name": "forked", "worker": target}, false), &fork); err != nil {
		t.Fatal(err)
	}
	if fork.Worker != "w1" {
		t.Fatalf("fork placed on %q", fork.Worker)
	}
	call(admin.Secret, "hutch_drain_machine", id, false)
	call(reader.Secret, "hutch_undrain_machine", id, true)
	checkDraining := func(want bool) {
		t.Helper()
		for _, m := range list() {
			if m.ID == "w1" && m.Draining == want {
				return
			}
		}
		t.Fatalf("expected w1 draining=%v", want)
	}
	checkDraining(true)
	call(admin.Secret, "hutch_undrain_machine", id, false)
	checkDraining(false)
}

// A finished event goes only to tokens for its box.
func TestFinishedEventScope(t *testing.T) {
	e := api.Event{Type: api.EventFinished, Thread: &api.Thread{Box: "a", N: 1}, Finished: &api.Finished{Verify: api.VerifyPassed, Attempts: 1}}
	if !eventAllowedForToken(e, &api.APIToken{Scopes: []string{"events"}, Boxes: []string{"a"}}) {
		t.Fatal("a token for the box didn't get its finished event")
	}
	if eventAllowedForToken(e, &api.APIToken{Scopes: []string{"events"}, Boxes: []string{"b"}}) {
		t.Fatal("a token for another box got the finished event")
	}
}

// TestDefaultBoxResizeWaitsForRoom: a default-image box asked at a small size
// forks at the template's size, then sleeps and wakes small. If another box
// takes the room in between, the wake queues on its own machine, visibly, and
// finishes when room appears; it never sits in boot unannounced.
func TestDefaultBoxResizeWaitsForRoom(t *testing.T) {
	s := newTestServer(t)
	rival := func() api.Box {
		return api.Box{ID: "rival", Worker: "w1", State: "running", VCPUs: 1, MemMiB: 1536, Created: time.Now()}
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 4, MemMiB: 4096}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxSleep: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			b, _ := s.store.box(p.ID)
			b.State, b.Generation = "asleep", b.Generation+1
			if p.ID == "small" {
				// Another box takes the room while this one is asleep.
				_ = s.store.putBox(rival())
				_ = s.store.putBox(api.Box{ID: "rival2", Worker: "w1", State: "running", VCPUs: 1, MemMiB: 1536, Created: time.Now()})
			}
			return b, nil
		},
	}, nil)
	done := make(chan error, 1)
	go func() {
		raw, _ := json.Marshal(api.BootParams{ID: "small", VCPUs: 1, MemMiB: 1024, Agents: true})
		_, err := s.boxBoot(t.Context(), raw, nil)
		done <- err
	}()
	queued := func() int {
		var n int
		_ = s.store.readDB.QueryRow(`SELECT count(*) FROM events WHERE box_id = 'small' AND kind = 'queued'`).Scan(&n)
		return n
	}
	deadline := time.Now().Add(20 * time.Second)
	for queued() == 0 {
		select {
		case err := <-done:
			t.Fatalf("finished with no room (err %v)", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("no queued event while the box waits for room")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := s.store.deleteBox("rival2", "test"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still waiting after room appeared")
	}
	if b, err := s.store.box("small"); err != nil || b.State != api.BoxRunning || b.MemMiB != 1024 {
		t.Fatalf("small = %+v (%v)", b, err)
	}
}

func TestHTTPPinnedBoxTooLarge(t *testing.T) {
	s := newTestServer(t)
	for _, w := range []api.Worker{
		{ID: "w-big", Name: "big", CPUs: 8, MemMiB: 16384},
		{ID: "w-small", Name: "small", CPUs: 2, MemMiB: 4096},
	} {
		serveWorkerWithStreams(t, s, w.ID, w, rpc.Mux{}, nil)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", admin.Secret, map[string]any{
		"id": "too-big", "image": "base", "vcpus": 1, "mem_mib": 4096, "worker": "small",
	})
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "small: 2 vCPUs") || !strings.Contains(string(body), "for boxes") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

// A resize that cannot wake on its own machine must fail even if a larger,
// currently full machine elsewhere in the fleet could eventually take it.
func TestBoxResizeTooLargeForOwnMachine(t *testing.T) {
	s := newTestServer(t)
	for _, w := range []api.Worker{
		{ID: "w-big", Name: "big", CPUs: 8, MemMiB: 16384},
		{ID: "w-small", Name: "small", CPUs: 2, MemMiB: 4096},
	} {
		serveWorkerWithStreams(t, s, w.ID, w, rpc.Mux{}, nil)
	}
	for _, b := range []api.Box{
		{ID: "busy", Worker: "w-big", State: api.BoxRunning, VCPUs: 1, MemMiB: 14000},
		{ID: "resizing", Worker: "w-small", State: api.BoxRunning, Kind: api.BoxWork, VCPUs: 1, MemMiB: 1024},
	} {
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := s.resize(ctx, api.ResizeParams{ID: "resizing", MemMiB: 4096}, io.Discard, io.Discard)
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "small: 2 vCPUs") {
		t.Fatalf("resize: %v", err)
	}
}

func TestHTTPDoctor(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "vps1", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.WorkerDoctor: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return []api.Check{
				{Name: "backend", Status: "ok", Detail: "Firecracker (KVM)"},
				{Name: "kernel", Status: "warn", Detail: "custom check", Fix: "run test fix"},
			}, nil
		},
	}, nil)

	token := func(scopes ...string) string {
		res, err := s.createToken(api.TokenCreateParams{Name: strings.Join(scopes, ","), Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		return res.Secret
	}
	admin := token("admin")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Unauthenticated requests are 401.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/doctor", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/doctor unauthenticated = %d, want 401", resp.StatusCode)
	}

	// Non-admin tokens are refused with 403.
	for _, scope := range []string{"boxes:read", "boxes:write", "exec", "run", "events", "logins"} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/doctor", token(scope), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /v1/doctor (%s) = %d, want 403", scope, resp.StatusCode)
		}
	}

	want, err := s.doctor(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/doctor", admin, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/doctor = %d, want 200", resp.StatusCode)
	}
	var got api.DoctorResult
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Goroutines <= 0 {
		t.Fatalf("GET /v1/doctor goroutines = %d, want a positive count", got.Goroutines)
	}
	if got.Version != want.Version || len(got.Checks) != len(want.Checks) {
		t.Fatalf("GET /v1/doctor = %+v, want %+v", got, want)
	}
	for i := range want.Checks {
		// The link's round trip is timed afresh by each.
		got.Checks[i].Detail, _, _ = strings.Cut(got.Checks[i].Detail, ", round trip")
		want.Checks[i].Detail, _, _ = strings.Cut(want.Checks[i].Detail, ", round trip")
		if got.Checks[i] != want.Checks[i] {
			t.Fatalf("check[%d] = %+v, want %+v", i, got.Checks[i], want.Checks[i])
		}
	}
}

func TestRemovedMachineEventsAndConfig(t *testing.T) {
	for _, mode := range []string{"drain", "lost", "down"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestServer(t)
			const override = "machine.max_boxes = 3\n"
			for _, id := range []string{"offline", "removed"} {
				if id == "removed" && mode == "drain" {
					serveWorkerWithStreams(t, s, id, api.Worker{Name: id}, rpc.Mux{}, nil)
				} else if err := s.store.ensureWorker(id, id); err != nil {
					t.Fatal(err)
				}
				if _, _, err := s.store.putConfig(machineDoc(id), 0, override); err != nil {
					t.Fatal(err)
				}
			}
			admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(s.HTTPHandler())
			t.Cleanup(ts.Close)

			events := func() func() api.Event {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				t.Cleanup(cancel)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/events", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+admin.Secret)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { resp.Body.Close() })
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("GET /v1/events = %d", resp.StatusCode)
				}
				scanner := bufio.NewScanner(resp.Body)
				return func() api.Event {
					t.Helper()
					for scanner.Scan() {
						if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
							var e api.Event
							if err := json.Unmarshal([]byte(data), &e); err != nil {
								t.Fatal(err)
							}
							return e
						}
					}
					t.Fatalf("reading /v1/events: %v", scanner.Err())
					return api.Event{}
				}
			}
			snapshot := func(next func() api.Event) map[string]api.Worker {
				ws := map[string]api.Worker{}
				for e := next(); e.Type != api.EventSynced; e = next() {
					if e.Worker != nil {
						ws[e.Worker.ID] = *e.Worker
					}
				}
				return ws
			}
			next := events()
			if _, ok := snapshot(next)["removed"]; !ok {
				t.Fatal("machine missing from initial state before removal")
			}
			switch mode {
			case "drain", "lost":
				path := ts.URL + "/v1/workers/removed"
				if mode == "lost" {
					path += "?lost=true"
				}
				r := doHTTPJSON(t, http.MethodDelete, path, admin.Secret, nil)
				defer r.Body.Close()
				if r.StatusCode != http.StatusOK {
					t.Fatalf("DELETE /v1/workers/removed = %d", r.StatusCode)
				}
			case "down":
				if _, err := s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "removed", Lost: true, Down: true}), nil); err != nil {
					t.Fatal(err)
				}
			}

			if ws := snapshot(events()); len(ws) != 1 || ws["offline"].ID != "offline" || ws["offline"].Online {
				t.Errorf("new stream started with %+v, want only the offline machine", ws)
			}
			for e := next(); ; e = next() {
				if e.Type == api.EventWorkerRemoved && e.ID == "removed" {
					break
				}
				if e.Worker != nil && e.Worker.ID == "removed" && e.Worker.Gone {
					t.Error("live stream sent a gone worker instead of worker_removed")
					break
				}
			}
			for _, path := range []string{"/v1/workers", "/v1/config"} {
				r := doHTTPJSON(t, http.MethodGet, ts.URL+path, admin.Secret, nil)
				defer r.Body.Close()
				if r.StatusCode != http.StatusOK {
					t.Fatalf("GET %s = %d", path, r.StatusCode)
				}
				if path == "/v1/workers" {
					var ws []api.Worker
					if err := json.NewDecoder(r.Body).Decode(&ws); err != nil {
						t.Fatal(err)
					}
					if len(ws) != 1 || ws[0].ID != "offline" || ws[0].Online {
						t.Errorf("GET %s = %+v, want only the offline machine", path, ws)
					}
				} else {
					var c api.Configs
					if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
						t.Fatal(err)
					}
					if len(c.On) != 1 || c.On["offline"].Content != override {
						t.Errorf("GET %s overrides = %+v, want only the offline machine's override", path, c.On)
					}
				}
			}
			if _, _, err := s.store.putConfig(machineDoc("removed"), 0, override); rpc.KindOf(err) != rpc.NotFound {
				t.Errorf("writing a late override for a removed machine: %v, want not found", err)
			}
			if doc, err := s.store.config(machineDoc("removed")); err != nil || doc.Version != 0 {
				t.Errorf("removed machine's override is still stored (version %d, err %v)", doc.Version, err)
			}
			// A linked worker's attach may have started just before it was removed.
			left, right := net.Pipe()
			right.Close()
			s.attach(t.Context(), "removed", "removed", left, true)
			if err := s.store.enrollWorker("replacement", "removed", ""); err != nil {
				t.Fatal(err)
			}
			res, err := s.configGet()
			if err != nil {
				t.Fatal(err)
			}
			if doc, ok := res.On["removed"]; !ok || doc.Content != "" || doc.Version != 0 {
				t.Errorf("re-enrolled machine's override = %+v, want a blank override", doc)
			}
		})
	}
}

// hutch cloud sends an agent's session files, up to 32 MiB of them, with the
// terminal it starts. Nobody else may send that much.
func TestTheCLIMaySendMore(t *testing.T) {
	body := `{"path":"` + strings.Repeat("x", maxHTTPJSONBodyBytes) + `"}`
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if _, err := decodeBody[writeFileHTTPRequest](r, false); err == nil {
		t.Fatal("a token may send more than the limit")
	}
	r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if _, err := decodeBody[writeFileHTTPRequest](r.WithContext(context.WithValue(r.Context(), cliCaller{}, &api.APIToken{})), false); err != nil {
		t.Fatal(err)
	}
}

// --boxes alone makes an admin token, which must not be able to make itself one
// without the list.
func TestBoxLimitedAdminCannotLeaveItsBoxes(t *testing.T) {
	s := newTestServer(t)
	res, err := s.createToken(api.TokenCreateParams{Name: "one box", Boxes: []string{"alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	h := s.HTTPHandler()
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/v1/tokens", `{"name":"wider","scopes":["admin"]}`},
		{"GET", "/v1/config", ""},
		{"GET", "/v1/environments/x/secrets", ""},
		{"POST", "/v1/environments/x/apply-config", "{}"},
	} {
		r := httptest.NewRequest(c.method, "http://127.0.0.1"+c.path, strings.NewReader(c.body))
		r.Header.Set("Authorization", "Bearer "+res.Secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
}

func TestReadingABoxDoesNotReachItsPorts(t *testing.T) {
	s := newTestServer(t)
	h := s.HTTPHandler()
	for scope, refused := range map[string]bool{"boxes:read": true, "boxes:write": false} {
		res, err := s.createToken(api.TokenCreateParams{Name: scope, Scopes: []string{scope}})
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"POST /v1/boxes/alpha/ports/80", "GET /v1/boxes/alpha/ports/80/x", "GET /v1/boxes/alpha/ports/80/link"} {
			method, url, _ := strings.Cut(path, " ")
			r := httptest.NewRequest(method, "http://127.0.0.1"+url, nil)
			r.Header.Set("Authorization", "Bearer "+res.Secret)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if (w.Code == http.StatusForbidden) != refused {
				t.Errorf("%s with %s: %d %s", path, scope, w.Code, w.Body)
			}
		}
	}
}

// A token limited to some boxes gets their events and the machines' alone.
func TestBoxLimitedTokenEvents(t *testing.T) {
	s := newTestServer(t)
	tok := &api.APIToken{Scopes: []string{"admin"}, Boxes: []string{"a"}}
	about := func(box string) []api.Event {
		th := &api.Thread{Box: box, N: 1}
		return []api.Event{
			{Type: api.EventBox, Box: &api.Box{ID: box}},
			{Type: api.EventBoxRemoved, ID: box},
			{Type: api.EventThread, Thread: th},
			{Type: api.EventThreadRemoved, ID: box, N: 1},
			{Type: api.EventAlert, Thread: th},
			{Type: api.EventFinished, Thread: th, Finished: &api.Finished{}},
			{Type: api.EventUsage, ID: box},
			{Type: api.EventOperation, Operation: &api.Operation{Box: box}},
		}
	}
	for _, e := range about("a") {
		if !s.eventAllowed(e, tok) {
			t.Errorf("%s of its box refused", e.Type)
		}
	}
	for _, e := range append(about("b"), api.Event{Type: api.EventUpgrade, Upgrade: &api.UpgradeEvent{}}) {
		if s.eventAllowed(e, tok) {
			t.Errorf("%s of what it can't reach allowed", e.Type)
		}
	}
	for _, typ := range []api.EventType{api.EventSynced, api.EventWorker, api.EventWorkerRemoved, api.EventMachineThreshold} {
		if !s.eventAllowed(api.Event{Type: typ}, tok) {
			t.Errorf("%s refused", typ)
		}
	}
}
