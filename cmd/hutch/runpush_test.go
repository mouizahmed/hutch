package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/guesttest"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// pushServer is a hutchd that keeps boxes in a map, takes the pushed tar and
// answers a command with exitCode, or, with block, only when the call ends.
type pushServer struct {
	mu       sync.Mutex
	boxes    map[string]bool
	pushed   []string
	ran      api.ExecParams
	exitCode int
	block    bool
	running  chan struct{}
}

func (p *pushServer) mux() (rpc.Mux, rpc.Streams) {
	return rpc.Mux{
		api.BoxList:   func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return []api.Box{}, nil },
		api.ConfigGet: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return api.Configs{}, nil },
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var b api.BootParams
			if err := rpc.Decode(raw, &b); err != nil {
				return nil, err
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.boxes[b.ID] {
				return nil, rpc.Errorf(rpc.Conflict, "box %q already exists", b.ID)
			}
			p.boxes[b.ID] = true
			return api.Box{ID: b.ID, State: api.BoxRunning}, nil
		},
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var r api.RmParams
			if err := rpc.Decode(raw, &r); err != nil {
				return nil, err
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if !p.boxes[r.ID] {
				return nil, rpc.Errorf(rpc.NotFound, "no box %s", r.ID)
			}
			delete(p.boxes, r.ID)
			return nil, nil
		},
		api.BoxExec: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var e api.ExecParams
			if err := rpc.Decode(raw, &e); err != nil {
				return nil, err
			}
			p.mu.Lock()
			p.ran = e
			p.mu.Unlock()
			_ = out.Stdout([]byte("ok\n"))
			if p.block {
				close(p.running)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return rpc.ExitCode(p.exitCode), nil
		},
	}, rpc.Streams{
		api.BoxExecIn: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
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
				p.mu.Lock()
				p.pushed = append(p.pushed, h.Name)
				p.mu.Unlock()
			}
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
		},
	}
}

func pushSession(t *testing.T, p *pushServer) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(io.Discard, "", 0)
	srv, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	client, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	mux, streams := p.mux()
	go rpc.Serve(context.Background(), srv, mux, guesttest.Streams(mux, streams))
	return client
}

func pushRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for name, content := range map[string]string{".gitignore": "build/\n", "Makefile": "test:\n\tfalse\n", "build/out.bin": "x"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// hutch run --push . -- make test copies the checkout without what .gitignore
// leaves out, runs the command in /workspace, exits with its status and leaves
// no box behind.
func TestRunPushRunsAndRemovesTheBox(t *testing.T) {
	dir := pushRepo(t)
	p := &pushServer{boxes: map[string]bool{}, exitCode: 2}
	sess := pushSession(t, p)
	var stdout, stderr bytes.Buffer
	err := runPushed(context.Background(), sess, pushOpts{dir: dir, name: "tmp-box"}, []string{"make", "test"}, &stdout, &stderr)
	var code exitError
	if !errors.As(err, &code) || code != 2 {
		t.Fatalf("err = %v, want exit status 2 (stderr %q)", err, stderr.String())
	}
	if stdout.String() != "ok\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	slices.Sort(p.pushed)
	if !slices.Equal(p.pushed, []string{".gitignore", "Makefile"}) {
		t.Errorf("pushed %v", p.pushed)
	}
	if !slices.Equal(p.ran.Argv, []string{"make", "test"}) || p.ran.Dir != "/workspace" || p.ran.ID != "tmp-box" {
		t.Errorf("ran %+v", p.ran)
	}
	if len(p.boxes) != 0 {
		t.Errorf("boxes left: %v", p.boxes)
	}

	// --keep leaves it.
	p.exitCode = 0
	if err := runPushed(context.Background(), sess, pushOpts{dir: dir, name: "kept", keep: true}, []string{"true"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !p.boxes["kept"] {
		t.Errorf("--keep removed the box")
	}
}

// A box that has the name already isn't this run's to remove.
func TestRunPushLeavesABoxOfItsName(t *testing.T) {
	dir := pushRepo(t)
	p := &pushServer{boxes: map[string]bool{"mine": true}}
	err := runPushed(context.Background(), pushSession(t, p), pushOpts{dir: dir, name: "mine"}, []string{"true"}, io.Discard, io.Discard)
	if rpc.KindOf(err) != rpc.Conflict {
		t.Errorf("err = %v, want it refused", err)
	}
	if !p.boxes["mine"] {
		t.Error("the box that had the name was removed")
	}
}

// Ctrl-C while the command runs stops it and still removes the box.
func TestRunPushCtrlCRemovesTheBox(t *testing.T) {
	dir := pushRepo(t)
	p := &pushServer{boxes: map[string]bool{}, block: true, running: make(chan struct{})}
	sess := pushSession(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runPushed(ctx, sess, pushOpts{dir: dir, name: "tmp-box"}, []string{"sleep", "600"}, io.Discard, io.Discard)
	}()
	select {
	case <-p.running:
	case <-time.After(10 * time.Second):
		t.Fatal("the command never started")
	}
	cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("hutch run --push didn't return after Ctrl-C")
	}
	var code exitError
	if !errors.As(err, &code) || code != 130 {
		t.Fatalf("err = %v, want exit status 130", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.boxes) != 0 {
		t.Errorf("boxes left after Ctrl-C: %v", p.boxes)
	}
}
