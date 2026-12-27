package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch_wait follows a box through the events hub: it sees the box change, and
// a removed box ends the wait.
func TestMCPWatch(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1"}, rpc.Mux{}, rpc.Streams{})
	box := api.Box{ID: "wb", Worker: "w1", State: api.BoxRunning, Created: time.Now(),
		Threads: []api.Thread{{Box: "wb", N: 1, Agent: "claude", State: api.ThreadWorking}}}
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	// The hub lists what workers report; this test reports for them.
	s.events.update([]api.Box{box}, nil)
	b := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"admin"}}}

	got := make(chan []mcpserver.ThreadInfo, 1)
	go func() {
		err := b.Watch(context.Background(), "wb", func(_ mcpserver.BoxInfo, threads []mcpserver.ThreadInfo) bool {
			if len(threads) == 1 && threads[0].State == string(api.ThreadWaiting) {
				got <- threads
				return true
			}
			return false
		})
		if err != nil {
			t.Error(err)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	box.Threads = []api.Thread{{Box: "wb", N: 1, Agent: "claude", State: api.ThreadWaiting}}
	s.events.update([]api.Box{box}, nil)
	select {
	case threads := <-got:
		if threads[0].N != 1 || threads[0].Agent != "claude" {
			t.Fatalf("got %+v", threads)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait didn't see the thread stop working")
	}

	done := make(chan error, 1)
	go func() {
		done <- b.Watch(context.Background(), "wb", func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool { return false })
	}()
	time.Sleep(50 * time.Millisecond)
	s.events.update(nil, nil)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a removed box ended the wait without an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait didn't end when its box was removed")
	}

	scoped := &api.APIToken{Scopes: []string{"boxes:read"}, Boxes: []string{"other"}}
	if _, err := mcpTool(t, s, scoped, "hutch_wait", map[string]any{"box": "wb", "timeout_seconds": 1}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("a token for another box watched this one: %v", err)
	}
	if _, err := mcpTool(t, s, scoped, "hutch_git_diff", map[string]any{"box": "wb"}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("a token for another box read this one's diff: %v", err)
	}
	if _, err := mcpTool(t, s, scoped, "hutch_fork_box", map[string]any{"box": "wb"}); err == nil {
		t.Fatal("a read-only token forked a box")
	}
}

// hutch_wait until finished: a finished event wakes the wait with how the
// verify went, a wait that starts after the event still sees it, even when the
// agent goes busy for a moment after its turn, and a message sent to the
// thread clears it.
func TestMCPWatchFinished(t *testing.T) {
	cfg := Config{Dir: t.TempDir()}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1"}, rpc.Mux{}, rpc.Streams{})
	th := api.Thread{Box: "fb", N: 1, Agent: "claude", State: api.ThreadWaiting}
	box := api.Box{ID: "fb", Worker: "w1", State: api.BoxRunning, Created: time.Now(), Threads: []api.Thread{th}}
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setThreads("fb", box.Threads); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshEvents(); err != nil {
		t.Fatal(err)
	}
	b := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"admin"}}}
	finished := func(_ mcpserver.BoxInfo, threads []mcpserver.ThreadInfo) bool {
		return len(threads) == 1 && threads[0].Finished != nil
	}

	got := make(chan error, 1)
	var seen *mcpserver.FinishedInfo
	go func() {
		got <- b.Watch(context.Background(), "fb", func(bi mcpserver.BoxInfo, threads []mcpserver.ThreadInfo) bool {
			if finished(bi, threads) {
				seen = threads[0].Finished
				return true
			}
			return false
		})
	}()
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	s.verifies = map[string]*verifyRun{verifyKey("fb", 1): {active: true, fails: 1}}
	s.mu.Unlock()
	s.endRound(th, api.VerifyPassed, true, nil)
	select {
	case err := <-got:
		if err != nil || seen == nil || *seen != (mcpserver.FinishedInfo{Verify: api.VerifyPassed, Attempts: 2}) {
			t.Fatalf("err=%v finished=%+v", err, seen)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait didn't see the task finish")
	}

	// Started after the event: met at once.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := b.Watch(ctx, "fb", finished); err != nil {
		t.Fatalf("a wait after the finish: %v", err)
	}

	// A new daemon reads the stored finish before any worker report or event.
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b.s = restarted
	ctxRestart, cancelRestart := context.WithTimeout(context.Background(), time.Second)
	defer cancelRestart()
	if err := b.Watch(ctxRestart, "fb", func(bi mcpserver.BoxInfo, threads []mcpserver.ThreadInfo) bool {
		return finished(bi, threads) && *threads[0].Finished == *seen
	}); err != nil {
		t.Fatalf("a wait after daemon restart: %v", err)
	}
	b.s = s

	// Busy for a moment after its turn, as Codex is: still finished.
	s.mu.Lock()
	s.applyThreads("fb", true, []api.ThreadState{{N: 1, Agent: "claude", State: api.ThreadWorking}})
	s.mu.Unlock()
	if _, ok := s.lastFinish("fb", 1); !ok {
		t.Fatal("going busy after the turn cleared its finish")
	}

	// A message starts a new task: a new wait waits for the next finish.
	s.resetVerify("fb", 1)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	if err := b.Watch(ctx2, "fb", finished); err == nil {
		t.Fatal("a thread sent a new message still read as finished")
	}
}

func TestStoredFinishCleared(t *testing.T) {
	for _, reason := range []string{"message", "viewed working", "thread removed", "box removed"} {
		t.Run(reason, func(t *testing.T) {
			cfg := Config{Dir: t.TempDir()}
			s, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.store.ensureWorker("w", "fixture"); err != nil {
				t.Fatal(err)
			}
			if err := s.store.putBox(api.Box{ID: "fb", Worker: "w", Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.noteFinish("fb", 1, api.Finished{Verify: api.VerifyPassed, Attempts: 2})
			s.noteFinish("fb", 2, api.Finished{Verify: api.VerifyPending, Attempts: 1})
			s.mu.Unlock()
			switch reason {
			case "message":
				s.resetVerify("fb", 1)
			case "viewed working", "thread removed":
				threads := []api.ThreadState{{N: 2, State: api.ThreadWaiting}}
				if reason == "viewed working" {
					threads = append(threads, api.ThreadState{N: 1, State: api.ThreadWorking, Viewed: true})
				}
				s.mu.Lock()
				s.applyThreads("fb", true, threads)
				s.mu.Unlock()
			case "box removed":
				if err := s.store.deleteBox("fb", "test"); err != nil {
					t.Fatal(err)
				}
			}
			restarted, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if f, ok := restarted.lastFinish("fb", 1); ok {
				t.Fatalf("cleared finish returned after restart: %+v", f)
			}
			_, kept := restarted.lastFinish("fb", 2)
			if kept != (reason != "box removed") {
				t.Fatalf("other thread finish kept=%v", kept)
			}
		})
	}
}
