package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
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

func TestVerifyCI(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.ciPoll = time.Millisecond
	var (
		mu     sync.Mutex
		head   = "sha1"
		pr     = true
		checks []string // bucket per poll; the last repeats
		polls  int
		sent   []string
		onPoll func()
	)
	serveWorker(t, s, "worker", api.Worker{Name: "fixture"}, rpc.Mux{
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			cmd := strings.Join(p.Argv, " ")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(cmd, "hutch.toml"):
				_ = out.Stdout([]byte("[verify]\nattempts = 2\n"))
			case strings.Contains(cmd, "sha256sum"):
				return rpc.ExitCode(3), nil // no verify.sh
			case strings.HasPrefix(cmd, "gh pr view"):
				if !pr {
					_ = out.Stderr([]byte("no pull requests found for branch \"fix\"\n"))
					return rpc.ExitCode(1), nil
				}
				_ = out.Stdout([]byte(`{"number":7,"state":"OPEN","url":"https://github.com/o/r/pull/7","headRefOid":"` + head + `"}`))
			case strings.HasPrefix(cmd, "gh pr checks 7"):
				polls++
				if onPoll != nil {
					mu.Unlock()
					onPoll()
					mu.Lock()
				}
				b := checks[0]
				if len(checks) > 1 {
					checks = checks[1:]
				}
				_ = out.Stdout([]byte(`[{"name":"test","workflow":"ci","bucket":"` + b + `","link":"https://github.com/o/r/actions/runs/1/job/42"}]`))
				if b != "pass" {
					return rpc.ExitCode(8), nil
				}
			case strings.HasPrefix(cmd, "gh run view --job 42 --log-failed"):
				_ = out.Stdout([]byte("test\tRun go test\t--- FAIL: TestCI\n"))
			default:
				t.Errorf("unexpected exec %q", cmd)
			}
			return rpc.ExitCode(0), nil
		},
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			_ = json.Unmarshal(raw, &p)
			if p.Op.Op == "send" {
				mu.Lock()
				sent = append(sent, p.Op.Message)
				mu.Unlock()
			}
			return &guestproto.ThreadStatus{N: p.Op.N}, nil
		},
	})
	if err := s.store.putBox(api.Box{ID: "cb", Worker: "worker", State: "running", Created: time.Now()}); err != nil {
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
	th := api.ThreadState{N: 1, Agent: "claude", Autonomy: "full", State: api.ThreadWaiting, Dir: "/workspace", Created: time.Now()}
	report := func(st api.ThreadState) []api.Thread {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, v := s.applyThreads("cb", true, []api.ThreadState{st})
		return v
	}
	round := func() {
		t.Helper()
		th.State, th.LastOutput = api.ThreadWorking, th.LastOutput.Add(time.Second)
		report(th)
		th.State, th.Bell = api.ThreadWaiting, th.LastOutput.Add(time.Second)
		v := report(th)
		if len(v) != 1 {
			t.Fatalf("no round started")
		}
		s.runVerify(v[0])
	}
	set := func(h string, c ...string) {
		mu.Lock()
		head, checks, polls = h, c, 0
		mu.Unlock()
	}
	report(th)
	alerts()

	// A failing check: its log goes to the agent once the checks finish, and you aren't told.
	set("sha1", "pending", "pending", "fail")
	round()
	if len(sent) != 1 || !strings.Contains(sent[0], "pull/7") || !strings.Contains(sent[0], "fix 1 of 2") ||
		!strings.Contains(sent[0], "--- FAIL: TestCI") || !strings.Contains(sent[0], "ci / test") || polls != 3 {
		t.Fatalf("polls=%d sent=%q", polls, sent)
	}
	if a := alerts(); a != 0 {
		t.Fatalf("told about a turn still being fixed (%d alerts)", a)
	}
	// The agent's fix turns it green: told once.
	set("sha2", "pending", "pass")
	round()
	if len(sent) != 1 || alerts() != 1 {
		t.Fatalf("green: sent=%d", len(sent))
	}
	// Nothing new since those checks passed: no wait, and the turn's own alert goes out.
	set("sha2", "fail")
	round()
	if polls != 0 || alerts() != 1 || len(sent) != 1 {
		t.Fatalf("passed checks read again (polls=%d)", polls)
	}

	// Fails and isn't pushed: the agent is told to push, then you're told once when attempts run out.
	set("sha3", "fail")
	round()
	round()
	if len(sent) != 3 || !strings.Contains(sent[2], "still sha3") || !strings.Contains(sent[2], "fix 2 of 2") {
		t.Fatalf("sent = %q", sent)
	}
	if a := alerts(); a != 0 {
		t.Fatalf("alerts = %d", a)
	}
	round()
	if len(sent) != 3 || alerts() != 1 {
		t.Fatalf("giving up: sent=%d", len(sent))
	}

	// A message you send while it waits ends the round without a verdict.
	set("sha4", "pending")
	mu.Lock()
	onPoll = func() {
		if polls == 2 {
			s.resetVerify("cb", 1)
		}
	}
	mu.Unlock()
	round()
	mu.Lock()
	onPoll = nil
	mu.Unlock()
	if polls != 2 || alerts() != 0 || len(sent) != 3 {
		t.Fatalf("stop: polls=%d", polls)
	}
	s.mu.Lock()
	running := s.verifies[verifyKey("cb", 1)].running
	s.mu.Unlock()
	if running {
		t.Fatal("still verifying after the round ended")
	}

	// No pull request: nothing to wait for; the turn's own alert goes out.
	mu.Lock()
	pr = false
	mu.Unlock()
	round()
	if alerts() != 1 || len(sent) != 3 {
		t.Fatal("no pull request")
	}
}

func TestCILog(t *testing.T) {
	// As gh run view --log-failed writes it: a byte order mark on a step's
	// first line, and colors as ^[ when its output isn't a terminal.
	in := "test\tchangelog\t\ufeff2026-12-11T06:02:09.7000000Z ^[[36;1mtest -f CHANGELOG.md^[[0m\n" +
		"test\tUNKNOWN STEP\t2026-12-11T06:02:09.8000000Z \x1b[31m--- FAIL: TestCI\x1b[0m\n" +
		"test\tUNKNOWN STEP\t2026-12-11T06:02:09.8236148Z ##[error]Process completed with exit code 1.\n" +
		"test\tUNKNOWN STEP\t2026-12-11T06:02:09.9018997Z Post job cleanup.\n"
	if got, want := ciLog(in), "test -f CHANGELOG.md\n--- FAIL: TestCI\n##[error]Process completed with exit code 1."; got != want {
		t.Fatalf("ciLog = %q, want %q", got, want)
	}
}
