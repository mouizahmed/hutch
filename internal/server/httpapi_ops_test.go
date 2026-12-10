package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

// localBoxExec runs a box command on this machine with /workspace mapped to root,
// so the workspace scripts are tested as the box would run them.
type localBoxExec struct {
	root string
	path string // PATH override, for a box without GNU find
}

func (l *localBoxExec) cmd(ctx context.Context, argv []string) *exec.Cmd {
	args := make([]string, len(argv))
	for i, a := range argv {
		args[i] = strings.ReplaceAll(a, "/workspace", l.root)
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	if l.path != "" {
		c.Env = append(os.Environ(), "PATH="+l.path)
	}
	return c
}

func exitOf(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}

func (l *localBoxExec) mux() (rpc.Mux, rpc.Streams) {
	mux := rpc.Mux{
		api.BoxExec: func(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			var stdout, stderr bytes.Buffer
			c := l.cmd(ctx, p.Argv)
			c.Stdout, c.Stderr = &stdout, &stderr
			code, err := exitOf(c.Run())
			if err != nil {
				return nil, err
			}
			_ = out.Stdout(stdout.Bytes())
			_ = out.Stderr(stderr.Bytes())
			return rpc.ExitCode(code), nil
		},
	}
	streams := rpc.Streams{
		api.BoxExecIn: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			var in bytes.Buffer
			for {
				var msg guestproto.Input
				if err := wire.Read(conn, &msg); err != nil {
					return err
				}
				if msg.Type == guestproto.InputStdin {
					in.Write(msg.Data)
				}
				if msg.Type == guestproto.InputEOF {
					break
				}
			}
			var stdout, stderr bytes.Buffer
			c := l.cmd(ctx, p.Argv)
			c.Stdin, c.Stdout, c.Stderr = &in, &stdout, &stderr
			code, err := exitOf(c.Run())
			if err != nil {
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespError, Error: err.Error()})
			}
			if stdout.Len() > 0 {
				_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: stdout.Bytes()})
			}
			if stderr.Len() > 0 {
				_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStderr, Data: stderr.Bytes()})
			}
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: code})
		},
	}
	return mux, streams
}

func decodeBody[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func wantStatus(t *testing.T, resp *http.Response, want int, what string) []byte {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s: status %d, want %d: %s", what, resp.StatusCode, want, body)
	}
	return body
}

func TestHTTPWorkspaceFiles(t *testing.T) {
	for _, mode := range []string{"gnu-find", "no-find-printf"} {
		t.Run(mode, func(t *testing.T) { testWorkspaceFiles(t, mode == "no-find-printf") })
	}
}

func testWorkspaceFiles(t *testing.T, noFind bool) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "ws")
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755))
	must(os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi\n"), 0o640))
	must(os.WriteFile(filepath.Join(root, "bin.dat"), []byte("a\x00b"), 0o644))
	must(os.WriteFile(filepath.Join(root, "-dash name.txt"), []byte("dash\n"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("nope"), 0o644))
	must(os.Symlink(outside, filepath.Join(root, "escape")))
	must(os.Symlink("hello.txt", filepath.Join(root, "link.txt")))

	local := &localBoxExec{root: root}
	if noFind {
		// A box whose find has no -printf (busybox): the shell loop lists instead.
		bin := t.TempDir()
		must(os.WriteFile(filepath.Join(bin, "find"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
		local.path = bin + ":" + os.Getenv("PATH")
	}
	mux, streams := local.mux()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)
	must(s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}))
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	must(err)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	base := ts.URL + "/v1/boxes/b1/workspace"
	do := func(method, path string, body any) *http.Response {
		return doHTTPJSON(t, method, base+path, admin.Secret, body)
	}

	// Listing: folders first, symlinks report what they point at.
	l := decodeBody[workspaceListing](t, do(http.MethodGet, "/list", nil))
	var names []string
	types := map[string]string{}
	for _, e := range l.Entries {
		names = append(names, e.Name)
		types[e.Name] = e.Type + "/" + e.Target
	}
	if got := strings.Join(names, ","); got != "escape,sub,-dash name.txt,bin.dat,hello.txt,link.txt" {
		t.Fatalf("listing order = %s", got)
	}
	if types["escape"] != "symlink/dir" || types["link.txt"] != "symlink/file" || types["sub"] != "dir/" {
		t.Fatalf("listing types = %v", types)
	}
	sub := decodeBody[workspaceListing](t, do(http.MethodGet, "/list?path=sub", nil))
	if len(sub.Entries) != 1 || sub.Entries[0].Path != "sub/deep" {
		t.Fatalf("sub listing = %+v", sub)
	}

	// Escapes are refused, by path and through symlinks.
	wantStatus(t, do(http.MethodGet, "/list?path=../", nil), http.StatusBadRequest, "list ..")
	wantStatus(t, do(http.MethodGet, "/list?path=/etc", nil), http.StatusBadRequest, "list absolute")
	wantStatus(t, do(http.MethodGet, "/list?path=escape", nil), http.StatusBadRequest, "list through symlink")
	wantStatus(t, do(http.MethodGet, "/file?path=escape/secret", nil), http.StatusBadRequest, "read through symlink")
	wantStatus(t, do(http.MethodGet, "/download?path=escape/secret", nil), http.StatusBadRequest, "download through symlink")
	wantStatus(t, do(http.MethodPut, "/file", map[string]any{"path": "escape/x", "content": "x"}), http.StatusBadRequest, "write through symlink")
	wantStatus(t, do(http.MethodPost, "/mkdir", map[string]any{"path": "escape/new"}), http.StatusBadRequest, "mkdir through symlink")
	if _, err := os.Stat(filepath.Join(outside, "x")); err == nil {
		t.Fatal("a write escaped the workspace")
	}

	// Reads: text with a revision, binary flagged, an inside symlink followed.
	f := decodeBody[workspaceFile](t, do(http.MethodGet, "/file?path=hello.txt", nil))
	if f.Content != "hi\n" || f.Revision != revision([]byte("hi\n")) || f.Mode != "640" || f.Binary {
		t.Fatalf("read hello.txt = %+v", f)
	}
	if f := decodeBody[workspaceFile](t, do(http.MethodGet, "/file?path=link.txt", nil)); f.Content != "hi\n" {
		t.Fatalf("read link.txt = %+v", f)
	}
	if f := decodeBody[workspaceFile](t, do(http.MethodGet, "/file?path=bin.dat", nil)); !f.Binary || f.Content != "" || f.Size != 3 {
		t.Fatalf("read bin.dat = %+v", f)
	}
	if f := decodeBody[workspaceFile](t, do(http.MethodGet, "/file?path=-dash%20name.txt", nil)); f.Content != "dash\n" {
		t.Fatalf("read dash name = %+v", f)
	}
	wantStatus(t, do(http.MethodGet, "/file?path=missing.txt", nil), http.StatusNotFound, "read missing")
	wantStatus(t, do(http.MethodGet, "/file?path=sub", nil), http.StatusBadRequest, "read a folder")

	// Stat: the revision a read gives, without the content; what the editor polls.
	if st := decodeBody[workspaceStat](t, do(http.MethodGet, "/stat?path=hello.txt", nil)); st.Revision != f.Revision || st.Size != 3 || st.TooLarge {
		t.Fatalf("stat hello.txt = %+v", st)
	}
	must(os.WriteFile(filepath.Join(root, "agent.txt"), []byte("one\n"), 0o644))
	before := decodeBody[workspaceStat](t, do(http.MethodGet, "/stat?path=agent.txt", nil))
	must(os.WriteFile(filepath.Join(root, "agent.txt"), []byte("two\n"), 0o644))
	after := decodeBody[workspaceStat](t, do(http.MethodGet, "/stat?path=agent.txt", nil))
	if before.Revision != revision([]byte("one\n")) || after.Revision != revision([]byte("two\n")) {
		t.Fatalf("stat across an edit = %+v, %+v", before, after)
	}
	must(os.WriteFile(filepath.Join(root, "big.txt"), bytes.Repeat([]byte("x"), maxEditorFileBytes+1), 0o644))
	if st := decodeBody[workspaceStat](t, do(http.MethodGet, "/stat?path=big.txt", nil)); !st.TooLarge || st.Revision != "" || st.Size != maxEditorFileBytes+1 {
		t.Fatalf("stat big.txt = %+v", st)
	}
	must(os.Remove(filepath.Join(root, "agent.txt")))
	must(os.Remove(filepath.Join(root, "big.txt")))
	wantStatus(t, do(http.MethodGet, "/stat?path=agent.txt", nil), http.StatusNotFound, "stat deleted")
	wantStatus(t, do(http.MethodGet, "/stat?path=sub", nil), http.StatusBadRequest, "stat a folder")
	wantStatus(t, do(http.MethodGet, "/stat?path=escape/secret", nil), http.StatusBadRequest, "stat through symlink")
	wantStatus(t, do(http.MethodGet, "/stat?path=../x", nil), http.StatusBadRequest, "stat ..")

	// Saves check the revision the edit started from.
	stale := do(http.MethodPut, "/file", map[string]any{"path": "hello.txt", "content": "mine\n", "base_revision": revision([]byte("old"))})
	conflict := decodeBody[map[string]any](t, stale)
	if stale.StatusCode != http.StatusConflict || conflict["code"] != "conflict" || conflict["current_revision"] != f.Revision {
		t.Fatalf("stale save = %d %v", stale.StatusCode, conflict)
	}
	saved := decodeBody[map[string]any](t, do(http.MethodPut, "/file", map[string]any{"path": "hello.txt", "content": "mine\n", "base_revision": f.Revision}))
	if saved["revision"] != revision([]byte("mine\n")) {
		t.Fatalf("save = %v", saved)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "hello.txt")); string(b) != "mine\n" {
		t.Fatalf("hello.txt = %q", b)
	}
	if st, _ := os.Stat(filepath.Join(root, "hello.txt")); st.Mode().Perm() != 0o640 {
		t.Fatalf("save changed the mode to %v", st.Mode().Perm())
	}
	wantStatus(t, do(http.MethodPut, "/file", map[string]any{"path": "hello.txt", "content": "x"}), http.StatusConflict, "create over an existing file")
	wantStatus(t, do(http.MethodPut, "/file", map[string]any{"path": "link.txt", "content": "x", "overwrite": true}), http.StatusBadRequest, "save over a symlink")
	wantStatus(t, do(http.MethodPut, "/file", map[string]any{"path": "hello.txt", "content": "forced\n", "overwrite": true}), http.StatusOK, "overwrite")
	wantStatus(t, do(http.MethodPut, "/file", map[string]any{"path": "new/dir/a.txt", "content": "a"}), http.StatusOK, "create in new folders")
	if b, _ := os.ReadFile(filepath.Join(root, "new", "dir", "a.txt")); string(b) != "a" {
		t.Fatalf("new/dir/a.txt = %q", b)
	}

	// Folders, renames and deletes.
	wantStatus(t, do(http.MethodPost, "/mkdir", map[string]any{"path": "d2"}), http.StatusOK, "mkdir")
	wantStatus(t, do(http.MethodPost, "/mkdir", map[string]any{"path": "d2"}), http.StatusConflict, "mkdir existing")
	wantStatus(t, do(http.MethodPost, "/rename", map[string]any{"from": "hello.txt", "to": "d2/hello.txt"}), http.StatusOK, "rename")
	wantStatus(t, do(http.MethodPost, "/rename", map[string]any{"from": "bin.dat", "to": "d2/hello.txt"}), http.StatusConflict, "rename onto existing")
	wantStatus(t, do(http.MethodPost, "/rename", map[string]any{"from": "bin.dat", "to": "../bin.dat"}), http.StatusBadRequest, "rename out")
	wantStatus(t, do(http.MethodDelete, "/file?path=d2/hello.txt&base_revision="+revision([]byte("old")), nil), http.StatusConflict, "delete stale")
	wantStatus(t, do(http.MethodDelete, "/file?path=d2/hello.txt&base_revision="+revision([]byte("forced\n")), nil), http.StatusOK, "delete")
	wantStatus(t, do(http.MethodDelete, "/file?path=sub", nil), http.StatusBadRequest, "delete folder without recursive")
	wantStatus(t, do(http.MethodDelete, "/file?path=sub&recursive=1", nil), http.StatusOK, "delete folder")
	wantStatus(t, do(http.MethodDelete, "/file?path=escape", nil), http.StatusOK, "delete the symlink itself")
	if _, err := os.Stat(filepath.Join(outside, "secret")); err != nil {
		t.Fatal("deleting a symlink removed its target")
	}
	wantStatus(t, do(http.MethodDelete, "/file?path=.", nil), http.StatusBadRequest, "delete the root")

	// Downloads are opaque attachments.
	resp := do(http.MethodGet, "/download?path=bin.dat", nil)
	body := wantStatus(t, resp, http.StatusOK, "download")
	if string(body) != "a\x00b" || resp.Header.Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download = %q %v", body, resp.Header)
	}

	// A read-only token can read but not write.
	ro, err := s.createToken(api.TokenCreateParams{Name: "ro", Scopes: []string{"boxes:read"}})
	must(err)
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/list", ro.Secret, nil), http.StatusOK, "ro list")
	wantStatus(t, doHTTPJSON(t, http.MethodPut, base+"/file", ro.Secret, map[string]any{"path": "x", "content": "x"}), http.StatusForbidden, "ro write")
}

// A file with every byte value goes in raw through each upload route, and the
// MCP tool with base64, and comes back byte for byte from the download route.
func TestHTTPBinaryUpload(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	mux, streams := (&localBoxExec{root: root}).mux()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	put := func(path string, body []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, ts.URL+"/v1/boxes/b1/"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+admin.Secret)
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	download := func(name string) []byte {
		t.Helper()
		return wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/b1/workspace/download?path="+name, admin.Secret, nil), http.StatusOK, "download "+name)
	}

	wantStatus(t, put("workspace/file?path=sub/ws.bin", all), http.StatusOK, "raw upload to the workspace route")
	wantStatus(t, put("files?path=files.bin", all), http.StatusOK, "raw upload to the files route")
	for _, name := range []string{"sub/ws.bin", "files.bin"} {
		if got := download(name); !bytes.Equal(got, all) {
			t.Fatalf("%s came back as % x, want every byte value", name, got)
		}
	}

	// The MCP tool takes the same bytes as base64.
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/mcp", admin.Secret, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "hutch_write_file", "arguments": map[string]any{"box": "b1", "path": "mcp.bin", "encoding": "base64", "content": base64.StdEncoding.EncodeToString(all)},
	}})
	if body := wantStatus(t, resp, http.StatusOK, "mcp write"); !strings.Contains(string(body), `"bytes":256`) {
		t.Fatalf("mcp write = %s", body)
	}
	if got := download("mcp.bin"); !bytes.Equal(got, all) {
		t.Fatalf("mcp.bin came back as % x, want every byte value", got)
	}

	// The workspace route still refuses to replace a file unless told to.
	wantStatus(t, put("workspace/file?path=files.bin", []byte("x")), http.StatusConflict, "raw upload over an existing file")
	wantStatus(t, put("workspace/file?path=files.bin&overwrite=1", []byte("x")), http.StatusOK, "raw upload with overwrite")
	if got := download("files.bin"); string(got) != "x" {
		t.Fatalf("files.bin = %q after overwrite", got)
	}

	// An upload over the limit is refused, and nothing is written.
	big := make([]byte, maxUploadBytes+1)
	wantStatus(t, put("workspace/file?path=big-ws.bin", big), http.StatusRequestEntityTooLarge, "oversized upload, workspace route")
	wantStatus(t, put("files?path=big-files.bin", big), http.StatusRequestEntityTooLarge, "oversized upload, files route")
	for _, name := range []string{"big-ws.bin", "big-files.bin"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			t.Fatalf("%s was written", name)
		}
	}
}

func TestWorkspacePath(t *testing.T) {
	for in, want := range map[string]string{"": "/workspace", ".": "/workspace", "a/b": "/workspace/a/b", "a/../b": "/workspace/b", "./a/": "/workspace/a"} {
		if got, _, err := workspacePath(in); err != nil || got != want {
			t.Errorf("workspacePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"..", "../x", "a/../../x", "/etc", "a\x00b"} {
		if _, _, err := workspacePath(in); err == nil {
			t.Errorf("workspacePath(%q) accepted", in)
		}
	}
}

func TestHTTPBoxOperations(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu       sync.Mutex
		ops      []guestproto.ThreadOp
		execs    []api.ExecParams
		resized  api.ResizeParams
		execCode = 0
	)
	mux := rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			ops = append(ops, p.Op)
			mu.Unlock()
			return &guestproto.ThreadStatus{N: 1}, nil
		},
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = rpc.Decode(raw, &p)
			mu.Lock()
			execs = append(execs, p)
			code := execCode
			mu.Unlock()
			if code != 0 {
				_ = out.Stderr([]byte("the box has uncommitted changes\n"))
				return rpc.ExitCode(code), nil
			}
			_ = out.Stdout([]byte("Creating pull request\nhttps://github.com/o/r/pull/7\n"))
			return rpc.ExitCode(0), nil
		},
		api.BoxResize: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ResizeParams
			_ = rpc.Decode(raw, &p)
			mu.Lock()
			resized = p
			mu.Unlock()
			b, _ := s.store.box(p.ID)
			b.VCPUs, b.MemMiB = p.VCPUs, p.MemMiB
			return b, nil
		},
	}
	streams := rpc.Streams{
		api.BoxSerial: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			for {
				var in guestproto.Input
				if err := wire.Read(conn, &in); err != nil {
					return nil
				}
				if in.Type == guestproto.InputStdin {
					_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: append([]byte("serial:"), in.Data...)})
				}
			}
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, mux, streams)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Base: "main", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxGit("b1", "hutch/b1", "main"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "zz", Worker: "w1", State: "asleep", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	execTok, err := s.createToken(api.TokenCreateParams{Name: "exec", Scopes: []string{"boxes:read", "exec"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	post := func(path string, body any) *http.Response {
		return doHTTPJSON(t, http.MethodPost, ts.URL+path, admin.Secret, body)
	}

	// Typing into a terminal.
	wantStatus(t, post("/v1/boxes/b1/threads/2/send", map[string]any{"message": "run the tests"}), http.StatusOK, "send")
	wantStatus(t, post("/v1/boxes/b1/threads/0/send", map[string]any{"message": "x"}), http.StatusBadRequest, "send to terminal 0")
	wantStatus(t, post("/v1/boxes/b1/threads/2/send", map[string]any{"message": "  "}), http.StatusBadRequest, "send nothing")
	mu.Lock()
	if len(ops) != 1 || ops[0].Op != "send" || ops[0].N != 2 || ops[0].Message != "run the tests" {
		t.Fatalf("thread ops = %+v", ops)
	}
	mu.Unlock()

	// Resuming an exited agent, as the console does before attaching to one.
	if err := s.store.setThreads("b1", []api.Thread{
		{Box: "b1", N: 2, Agent: "claude", State: api.ThreadExited},
		{Box: "b1", N: 3, Title: "bash"},
	}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, post("/v1/boxes/b1/threads/2/resume", nil), http.StatusOK, "resume")
	wantStatus(t, post("/v1/boxes/b1/threads/3/resume", nil), http.StatusConflict, "resume a shell")
	wantStatus(t, post("/v1/boxes/b1/threads/0/resume", nil), http.StatusBadRequest, "resume terminal 0")
	mu.Lock()
	if len(ops) != 2 || ops[1].Op != "resume" || ops[1].N != 2 || len(ops[1].Argv) == 0 {
		t.Fatalf("thread ops = %+v", ops)
	}
	ops = ops[:1]
	mu.Unlock()

	// Opening a pull request: hutch pr's checks and gh flags, run in /workspace.
	prResp := post("/v1/boxes/b1/pr", map[string]any{})
	if prResp.StatusCode != http.StatusOK {
		t.Fatalf("pr: %s", wantStatus(t, prResp, http.StatusOK, "pr"))
	}
	pr := decodeBody[prHTTPResponse](t, prResp)
	if pr.URL != "https://github.com/o/r/pull/7" {
		t.Fatalf("pr = %+v", pr)
	}
	wantStatus(t, post("/v1/boxes/b1/pr", map[string]any{"title": "Fix it", "body": "Details", "draft": true, "base": "dev"}), http.StatusOK, "pr with title")
	mu.Lock()
	first, second := strings.Join(execs[0].Argv, "|"), strings.Join(execs[1].Argv, "|")
	execCode = 3
	mu.Unlock()
	if !strings.Contains(first, "cd \"$1\"") || !strings.Contains(first, "|/workspace|bash|-c|") || !strings.HasSuffix(first, "|bash|main|--fill") {
		t.Fatalf("pr argv = %s", first)
	}
	if !strings.HasSuffix(second, "|bash|dev|--title|Fix it|--body|Details|--draft") {
		t.Fatalf("pr argv with title = %s", second)
	}
	failed := post("/v1/boxes/b1/pr", map[string]any{})
	if body := wantStatus(t, failed, http.StatusUnprocessableEntity, "pr refused"); !strings.Contains(string(body), "uncommitted") {
		t.Fatalf("pr failure body = %s", body)
	}
	wantStatus(t, post("/v1/boxes/zz/pr", map[string]any{}), http.StatusBadRequest, "pr without a repository")
	wantStatus(t, post("/v1/boxes/b1/pr", map[string]any{"base": "--force"}), http.StatusBadRequest, "pr base as a flag")
	wantStatus(t, post("/v1/boxes/b1/pr", map[string]any{"body": "details only"}), http.StatusBadRequest, "pr body without a title")
	mu.Lock()
	execCode = 0 // commands succeed again: a new box runs some to get its user layer
	mu.Unlock()

	// Resize an asleep box: no wake, just the new size.
	rs := post("/v1/boxes/zz/resize", map[string]any{"vcpus": 4, "mem_mib": 4096})
	done := decodeBody[map[string]any](t, rs)
	if rs.StatusCode != http.StatusOK || resized.VCPUs != 4 || resized.MemMiB != 4096 {
		t.Fatalf("resize = %d %v %+v", rs.StatusCode, done, resized)
	}
	// A console (cookie) resize of an asleep box needs no wake=1: it never wakes it.
	rb, err := json.Marshal(map[string]any{"vcpus": 2})
	if err != nil {
		t.Fatal(err)
	}
	creq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/boxes/zz/resize", bytes.NewReader(rb))
	if err != nil {
		t.Fatal(err)
	}
	creq.Header.Set("Content-Type", "application/json")
	creq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: admin.Secret})
	cresp, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, cresp, http.StatusOK, "cookie resize of an asleep box")
	if b, err := s.store.box("zz"); err != nil || b.State != api.BoxAsleep {
		t.Fatalf("box after cookie resize = %+v, %v; want asleep", b, err)
	}
	wantStatus(t, post("/v1/boxes/zz/resize", map[string]any{}), http.StatusBadRequest, "resize to nothing")
	wantStatus(t, post("/v1/boxes/zz/resize", map[string]any{"vcpus": 512}), http.StatusBadRequest, "resize larger than any machine")
	wantStatus(t, post("/v1/boxes/missing/move", map[string]any{}), http.StatusNotFound, "move a missing box")

	// Creating a box with a terminal in it, and the dry-run plan.
	wantStatus(t, post("/v1/boxes", map[string]any{"image": "base", "dry_run": true}), http.StatusBadRequest, "dry run without a project")
	wantStatus(t, post("/v1/boxes", map[string]any{"image": "base", "thread": map[string]any{"cmd": "bash", "agent": "claude"}}), http.StatusBadRequest, "cmd with agent")
	created := post("/v1/boxes", map[string]any{"id": "nb", "image": "base", "thread": map[string]any{"cmd": "htop"}})
	cb := decodeBody[createBoxHTTPResponse](t, created)
	if created.StatusCode != http.StatusCreated || cb.ID != "nb" || cb.Thread == nil || cb.ThreadError != "" || len(cb.Threads) != 1 {
		t.Fatalf("create with thread = %d %+v", created.StatusCode, cb)
	}
	mu.Lock()
	if last := ops[len(ops)-1]; last.Op != "new" || !strings.Contains(strings.Join(last.Argv, " "), "htop") {
		t.Fatalf("thread start = %+v", last)
	}
	mu.Unlock()

	// The serial console: admin only, never wakes, relays both ways.
	sdk := apiclient.New(ts.URL, admin.Secret)
	serialURL := strings.Replace(sdk.AttachURL("b1", apiclient.AttachOptions{}), "/attach", "/serial", 1)
	hdr := http.Header{"Authorization": {"Bearer " + execTok.Secret}}
	if _, err := ws.Dial(t.Context(), serialURL, hdr); err == nil {
		t.Fatal("serial console opened without admin")
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/boxes/zz/serial", admin.Secret, nil), http.StatusConflict, "serial on an asleep box")
	hdr = http.Header{"Authorization": {"Bearer " + admin.Secret}}
	wsc, err := ws.Dial(t.Context(), serialURL, hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer wsc.Close()
	if op, msg, err := wsc.ReadMessage(); err != nil || op != ws.OpText || !strings.Contains(string(msg), `"serial":true`) {
		t.Fatalf("serial ready = %d %q %v", op, msg, err)
	}
	if err := wsc.WriteBinary([]byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	if op, msg, err := wsc.ReadMessage(); err != nil || op != ws.OpBinary || string(msg) != "serial:ls\r" {
		t.Fatalf("serial echo = %d %q %v", op, msg, err)
	}
}
