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

func TestVerifyLoop(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		verifyRuns int
		results    []int // verify.sh exit codes, in order
		print      = "fp-1"
		sent       []string
	)
	serveWorker(t, s, "worker", api.Worker{Name: "fixture"}, rpc.Mux{
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			cmd := strings.Join(p.Argv, " ")
			switch {
			case strings.Contains(cmd, "hutch.toml"):
				_ = out.Stdout([]byte("[verify]\nattempts = 2\n"))
			case strings.Contains(cmd, "sha256sum"):
				if p.Dir != "/workspace/.hutch/worktrees/fix" {
					t.Errorf("checked %q, not the thread's worktree", p.Dir)
				}
				_ = out.Stdout([]byte(print + "\n"))
			case strings.Contains(cmd, ".hutch/verify.sh"):
				verifyRuns++
				code := results[0]
				results = results[1:]
				if code != 0 {
					_ = out.Stdout([]byte("--- FAIL: TestThing\n"))
				}
				return rpc.ExitCode(code), nil
			}
			return rpc.ExitCode(0), nil
		},
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			_ = json.Unmarshal(raw, &p)
			if p.Op.Op == "send" {
				sent = append(sent, p.Op.Message)
			}
			return &guestproto.ThreadStatus{N: p.Op.N}, nil
		},
	})
	if err := s.store.putBox(api.Box{ID: "vb", Worker: "worker", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	events, _ := s.events.subscribe()
	alerts := func() (n int) {
		for {
			select {
			case e := <-events:
				if e.Type == api.EventAlert {
					n++
				}
			default:
				return n
			}
		}
	}

	now := time.Now()
	th := api.ThreadState{N: 1, Agent: "claude", Autonomy: "full", State: api.ThreadWaiting, Dir: "/workspace/.hutch/worktrees/fix", Created: now}
	report := func(st api.ThreadState) (int, []api.Thread) {
		s.mu.Lock()
		defer s.mu.Unlock()
		a, v := s.applyThreads("vb", true, []api.ThreadState{st})
		return len(a), v
	}
	// A turn: working, then waiting with a bell, as Claude Code ends one.
	turn := func() (int, []api.Thread) {
		th.State, th.LastOutput = api.ThreadWorking, th.LastOutput.Add(time.Second)
		report(th)
		th.State, th.Bell = api.ThreadWaiting, th.LastOutput.Add(time.Second)
		return report(th)
	}
	report(th) // baseline
	alerts()

	// Quiet between tool calls, without a bell, isn't the end of a turn.
	th.State, th.LastOutput = api.ThreadWorking, now.Add(time.Second)
	report(th)
	th.State = api.ThreadWaiting
	if _, verify := report(th); len(verify) != 0 {
		t.Fatal("verify started on a pause mid-turn")
	}

	// It fails: the output goes back to the agent, and you aren't told.
	results = []int{1, 1, 1}
	for fix := 1; fix <= 2; fix++ {
		n, verify := turn()
		if n != 0 || len(verify) != 1 {
			t.Fatalf("turn %d: alerts=%d verify=%d; want the alert held and verify started", fix, n, len(verify))
		}
		s.runVerify(verify[0])
		if len(sent) != fix || !strings.Contains(sent[fix-1], "fix "+string(rune('0'+fix))+" of 2") || !strings.Contains(sent[fix-1], "--- FAIL: TestThing") {
			t.Fatalf("sent = %q", sent)
		}
		if a := alerts(); a != 0 {
			t.Fatalf("told about a turn still being fixed (%d alerts)", a)
		}
	}
	// Out of attempts: told once, nothing more sent.
	_, verify := turn()
	s.runVerify(verify[0])
	if len(sent) != 2 || alerts() != 1 {
		t.Fatalf("giving up: sent=%d", len(sent))
	}

	// The next round passes: told once.
	results, print = []int{0}, "fp-2"
	_, verify = turn()
	s.runVerify(verify[0])
	if alerts() != 1 || len(sent) != 2 || verifyRuns != 4 {
		t.Fatalf("pass: runs=%d sent=%d", verifyRuns, len(sent))
	}
	// Nothing changed since it passed: no run, and the turn's own alert goes out.
	_, verify = turn()
	s.runVerify(verify[0])
	if verifyRuns != 4 || alerts() != 1 {
		t.Fatalf("unchanged code ran verify again (runs=%d)", verifyRuns)
	}

	// Watched, or asking before acting: no verify, alerts as before.
	th.Viewed = true
	if _, verify := turn(); len(verify) != 0 {
		t.Fatal("verify started on a watched terminal")
	}
	th.Viewed, th.Autonomy = false, "ask"
	if n, verify := turn(); len(verify) != 0 || n != 1 {
		t.Fatalf("ask mode: verify=%d alerts=%d", len(verify), n)
	}

	// While verify.sh runs, the thread reads as busy, not as wanting you.
	s.mu.Lock()
	s.verifies[verifyKey("vb", 1)].running = true
	s.mu.Unlock()
	res, err := s.boxList(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range res.([]api.Box) {
		if b.ID == "vb" && (b.Threads[0].State != api.ThreadVerifying || b.Threads[0].Unread) {
			t.Fatalf("thread = %+v", b.Threads[0])
		}
	}
}
