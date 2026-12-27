package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// runOnceWorker boots boxes, takes the pushed tar, and answers the command with
// its argv and dir on stdout and exit code 3, or with block, only when the call
// ends.
type runOnceWorker struct {
	mu      sync.Mutex
	booted  []string
	removed []string
	pushed  map[string]string
	block   bool
	running chan struct{}
}

func (wk *runOnceWorker) serve(t *testing.T, s *Server) {
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1", CPUs: 8, MemMiB: 16384, Disk: api.Disk{Total: 100 << 30, Free: 80 << 30}}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			wk.mu.Lock()
			wk.booted = append(wk.booted, p.ID)
			wk.mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			wk.mu.Lock()
			wk.removed = append(wk.removed, p.ID)
			wk.mu.Unlock()
			return nil, nil
		},
		api.BoxExec: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			if wk.block && slices.Contains(p.Argv, "sleep 600") {
				close(wk.running)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			// The agents' installs into the image work: a failed one waits to try again.
			if slices.Contains(p.Argv, githubScript) || slices.Contains(p.Argv, "-eo") {
				return rpc.ExitCode(0), nil
			}
			_ = out.Stdout([]byte(strings.Join(p.Argv, " ")))
			_ = out.Stderr([]byte("warn"))
			return rpc.ExitCode(3), nil
		},
	}, rpc.Streams{
		api.BoxExecIn: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var data []byte
			for {
				var in guestproto.Input
				if err := wire.Read(conn, &in); err != nil {
					return err
				}
				if in.Type == guestproto.InputEOF {
					break
				}
				data = append(data, in.Data...)
			}
			tr := tar.NewReader(bytes.NewReader(data))
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				b, _ := io.ReadAll(tr)
				wk.mu.Lock()
				wk.pushed[h.Name] = string(b)
				wk.mu.Unlock()
			}
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
		},
	})
}

func runOnceServer(t *testing.T, wk *runOnceWorker) (*Server, string, string) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	wk.serve(t, s)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	return s, ts.URL, admin.Secret
}

func gzTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, content)
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// POST /v1/run makes a box, unpacks the archive and writes the files into
// /workspace, runs the command there, answers with its result and removes the box.
func TestRunOnceRunsAndRemovesTheBox(t *testing.T) {
	wk := &runOnceWorker{pushed: map[string]string{}}
	s, url, token := runOnceServer(t, wk)
	resp := doHTTPJSON(t, http.MethodPost, url+"/v1/run", token, map[string]any{
		"argv":    []string{"make", "test"},
		"dir":     "src",
		"image":   "custom",
		"vcpus":   2,
		"mem_mib": 2048,
		"archive": gzTar(t, map[string]string{"run.sh": "#!/bin/sh\n"}),
		"files":   map[string]string{"Makefile": "test:\n", "/workspace/src/a.txt": "a"},
	})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	res := readBody[runOnceHTTPResponse](t, resp)
	if res.ExitCode != 3 || res.Stderr != "warn" || res.Kept || res.Box == "" {
		t.Fatalf("result %+v", res)
	}
	// The command runs in /workspace/src: params puts a cd in front of it.
	if !strings.Contains(res.Stdout, "/workspace/src") || !strings.HasSuffix(res.Stdout, "make test") {
		t.Errorf("stdout %q", res.Stdout)
	}
	wk.mu.Lock()
	defer wk.mu.Unlock()
	want := map[string]string{"run.sh": "#!/bin/sh\n", "Makefile": "test:\n", "src/a.txt": "a"}
	if len(wk.pushed) != len(want) {
		t.Errorf("pushed %v", wk.pushed)
	}
	for k, v := range want {
		if wk.pushed[k] != v {
			t.Errorf("pushed[%s] = %q, want %q", k, wk.pushed[k], v)
		}
	}
	if !slices.Equal(wk.removed, []string{res.Box}) {
		t.Errorf("removed %v, want [%s]", wk.removed, res.Box)
	}
	if _, err := s.store.box(res.Box); err == nil {
		t.Errorf("%s is still in the store", res.Box)
	}
}

// keep leaves the box, with no expiry.
func TestRunOnceKeep(t *testing.T) {
	wk := &runOnceWorker{pushed: map[string]string{}}
	s, url, token := runOnceServer(t, wk)
	res := readBody[runOnceHTTPResponse](t, doHTTPJSON(t, http.MethodPost, url+"/v1/run", token, map[string]any{
		"command": "true", "image": "custom", "vcpus": 2, "mem_mib": 2048, "keep": true,
	}))
	if !res.Kept {
		t.Fatalf("result %+v", res)
	}
	b, err := s.store.box(res.Box)
	if err != nil {
		t.Fatalf("kept box is gone: %v", err)
	}
	if b.Expires != nil {
		t.Errorf("kept box expires at %v", b.Expires)
	}
	if len(wk.removed) != 0 {
		t.Errorf("removed %v", wk.removed)
	}
}

// A caller that goes away mid-run still has its box removed.
func TestRunOnceDisconnectRemovesTheBox(t *testing.T) {
	wk := &runOnceWorker{pushed: map[string]string{}, block: true, running: make(chan struct{})}
	s, url, token := runOnceServer(t, wk)
	ctx, cancel := context.WithCancel(context.Background())
	body, _ := json.Marshal(map[string]any{"command": "sleep 600", "image": "custom", "vcpus": 2, "mem_mib": 2048})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/run", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-wk.running:
	case <-time.After(10 * time.Second):
		t.Fatal("the command never started")
	}
	cancel()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		wk.mu.Lock()
		n := len(wk.removed)
		wk.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the box was not removed after the caller went away")
		}
	}
	// The lead forgets the box once the machine has answered.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		boxes, err := s.store.boxes()
		if err != nil {
			t.Fatal(err)
		}
		if len(boxes) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("boxes left: %v", boxes)
		}
	}
}

func TestRunOnceRefusesBadInput(t *testing.T) {
	wk := &runOnceWorker{pushed: map[string]string{}}
	_, url, token := runOnceServer(t, wk)
	for name, body := range map[string]map[string]any{
		"no command":     {"image": "custom"},
		"escaping file":  {"command": "true", "files": map[string]string{"../x": "x"}},
		"escaping dir":   {"command": "true", "dir": "../etc"},
		"not an archive": {"command": "true", "archive": []byte("nope, not a tar at all, just some text that is long enough")},
		"long timeout":   {"command": "true", "timeout": 99999},
	} {
		resp := doHTTPJSON(t, http.MethodPost, url+"/v1/run", token, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, resp.StatusCode)
		}
	}
	if len(wk.booted) != 0 {
		t.Errorf("booted %v for bad requests", wk.booted)
	}
}

// The SDK's RunOnce, with ArchiveDir's tar of a folder.
func TestRunOnceSDK(t *testing.T) {
	wk := &runOnceWorker{pushed: map[string]string{}}
	_, url, token := runOnceServer(t, wk)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive, err := apiclient.ArchiveDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := apiclient.New(url, token).RunOnce(context.Background(), apiclient.RunOnceRequest{
		Argv: []string{"python3", "main.py"}, Archive: archive, Image: "custom", VCPUs: 2, MemMiB: 2048,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || !strings.HasSuffix(res.Stdout, "python3 main.py") {
		t.Fatalf("result %+v", res)
	}
	wk.mu.Lock()
	defer wk.mu.Unlock()
	if wk.pushed["main.py"] != "print(1)\n" || len(wk.removed) != 1 {
		t.Errorf("pushed %v, removed %v", wk.pushed, wk.removed)
	}
}

func TestRunOnceReservesItsBoxNameDuringCreate(t *testing.T) {
	s := newTestServer(t)
	tok := &api.APIToken{ID: "admin", Scopes: []string{"admin"}}
	entered := make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 4096}, rpc.Mux{
		api.BoxBoot: rpc.Typed(func(ctx context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			select {
			case entered <- p.ID:
			case <-ctx.Done():
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}),
	}, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/run", strings.NewReader(`{"command":"true","image":"ubuntu","vcpus":1,"mem_mib":1024}`))
		s.httpRunOnce(httptest.NewRecorder(), req, tok)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case id := <-entered:
		dupCtx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		body := mustJSON(createBoxHTTPRequest{ID: id, Image: "ubuntu", VCPUs: 1, MemMiB: 1024})
		w := httptest.NewRecorder()
		s.httpCreateBox(w, httptest.NewRequestWithContext(dupCtx, http.MethodPost, "/v1/boxes", bytes.NewReader(body)), tok)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already being created") {
			t.Fatalf("duplicate of /v1/run box = %d %s, want a create conflict", w.Code, w.Body)
		}
	case <-done:
		t.Fatal("/v1/run finished before reaching the worker")
	case <-time.After(5 * time.Second):
		t.Fatal("/v1/run did not reach the worker")
	}
}
