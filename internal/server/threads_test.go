package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestThreadMissingAgent(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// The guest starts every thread, as it does when an env prefix hides the
	// missing agent from exec: only the check before the start catches it.
	var threadOps []guestproto.ThreadOp
	serveWorker(t, s, "worker", api.Worker{Name: "fixture"}, rpc.Mux{
		api.BoxExec: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			if strings.Contains(strings.Join(p.Argv, " "), "command -v codex") {
				return rpc.ExitCode(1), nil
			}
			return rpc.ExitCode(0), nil
		},
		api.BoxThreadOp: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			threadOps = append(threadOps, p.Op)
			return &guestproto.ThreadStatus{N: 1}, nil
		},
	})
	if err := s.store.putBox(api.Box{ID: "bare", Worker: "worker", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(api.ThreadParams{Box: "bare", Agent: "codex", Prompt: "hello"})
	if _, err := s.threadNew(t.Context(), p, nil); err == nil || !strings.Contains(err.Error(), "codex isn't installed in box bare") {
		t.Fatalf("missing agent: %v", err)
	}
	if len(threadOps) != 0 {
		t.Fatalf("a missing agent's thread was started: %+v", threadOps)
	}
	threadOps = nil
	p, _ = json.Marshal(api.ThreadParams{Box: "bare", Cmd: "bash", Rows: 40, Cols: 120})
	if _, err := s.threadNew(t.Context(), p, nil); err != nil {
		t.Fatal("a shell in a bare box:", err)
	}
	if len(threadOps) != 1 || threadOps[0].Op != "new" || threadOps[0].Rows != 40 || threadOps[0].Cols != 120 {
		t.Fatalf("expected single BoxThreadOp new with 40x120: %+v", threadOps)
	}
}

func TestNativeThreadsV4UsesBoxThreadOp(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var ops []guestproto.ThreadOp
	var execCalls []api.ExecParams
	serveWorker(t, s, "worker", api.Worker{Name: "fixture"}, rpc.Mux{
		api.BoxGuestVersion: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return 4, nil
		},
		api.BoxExec: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			execCalls = append(execCalls, p)
			return rpc.ExitCode(0), nil
		},
		api.BoxThreadOp: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			ops = append(ops, p.Op)
			n := p.Op.N
			if n == 0 {
				n = 1
			}
			return &guestproto.ThreadStatus{N: n, Agent: p.Op.Agent, Name: p.Op.Name}, nil
		},
	})
	if err := s.store.putBox(api.Box{ID: "b4", Worker: "worker", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	pNew, _ := json.Marshal(api.ThreadParams{Box: "b4", Agent: "claude", Prompt: "test native"})
	res, err := s.threadNew(t.Context(), pNew, nil)
	if err != nil {
		t.Fatalf("threadNew: %v", err)
	}
	th := res.(api.Thread)
	if th.N != 1 || th.Agent != "claude" {
		t.Fatalf("unexpected thread: %+v", th)
	}
	if err := s.store.setThreads("b4", []api.Thread{th}); err != nil {
		t.Fatal(err)
	}

	pRen, _ := json.Marshal(api.ThreadTarget{Box: "b4", N: 1, Title: "renamed"})
	if _, err := s.threadRename(t.Context(), pRen, nil); err != nil {
		t.Fatalf("threadRename: %v", err)
	}
	pSend, _ := json.Marshal(api.SendParams{Box: "b4", N: 1, Message: "hi"})
	if _, err := s.threadSend(t.Context(), pSend, nil); err != nil {
		t.Fatalf("threadSend: %v", err)
	}
	pRes, _ := json.Marshal(api.ThreadTarget{Box: "b4", N: 1})
	if _, err := s.threadResume(t.Context(), pRes, nil); err != nil {
		t.Fatalf("threadResume: %v", err)
	}
	if _, err := s.threadRm(t.Context(), pRes, nil); err != nil {
		t.Fatalf("threadRm: %v", err)
	}

	wantOps := []guestproto.ThreadOpKind{guestproto.ThreadNew, guestproto.ThreadRename, guestproto.ThreadSend, guestproto.ThreadResume, guestproto.ThreadRm}
	if len(ops) != len(wantOps) {
		t.Fatalf("got %d ops (%+v), want %v", len(ops), ops, wantOps)
	}
	for i, w := range wantOps {
		if ops[i].Op != w {
			t.Fatalf("op[%d]=%q want %q", i, ops[i].Op, w)
		}
	}
	// Only the agent binary existence check (`command -v claude`) may use BoxExec; zero tmux calls.
	for _, ex := range execCalls {
		if strings.Contains(strings.Join(ex.Argv, " "), "tmux") {
			t.Fatalf("unexpected tmux exec on v4 guest: %+v", ex)
		}
	}
}
