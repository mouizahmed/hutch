package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A machine says what it has of a box in answers to the lead's calls and in its
// reports, which arrive in any order: the lead keeps the latest (HUTCH-241).

// orderLead is a lead with machines a and b, whose answers and reports a test
// delivers as it likes.
type orderLead struct {
	t *testing.T
	s *Server
}

func newOrderLead(t *testing.T) orderLead {
	s := newTestServer(t)
	for _, w := range []string{"a", "b"} {
		if err := s.store.ensureWorker(w, w); err != nil {
			t.Fatal(err)
		}
	}
	return orderLead{t, s}
}

func said(id string, state api.BoxState, gen int, rev int64) api.Box {
	return api.Box{ID: id, State: state, Generation: gen, Rev: rev, Created: time.Now()}
}

// answer is worker's answer to a call that returns b.
func (l orderLead) answer(worker string, b api.Box) {
	l.t.Helper()
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	lead, err := yamux.Client(left, cfg)
	if err != nil {
		l.t.Fatal(err)
	}
	machine, err := yamux.Server(right, cfg)
	if err != nil {
		l.t.Fatal(err)
	}
	defer lead.Close()
	defer machine.Close()
	go rpc.Serve(context.Background(), machine, rpc.Mux{api.BoxSleep: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
		return b, nil
	}}, nil)
	got, err := l.s.callForBox(l.t.Context(), &workerConn{id: worker, sess: lead}, api.BoxSleep, api.IDParams{ID: b.ID})
	if err != nil {
		l.t.Fatal(err)
	}
	if got.Rev != 0 {
		l.t.Fatalf("the answer shows the box's number %d", got.Rev)
	}
}

func (l orderLead) report(worker string, b api.Box) {
	l.t.Helper()
	raw, _ := json.Marshal(api.Report{Boxes: []api.BoxReport{{Box: b}}})
	if _, err := l.s.workerMux(worker)[api.WorkerReport](l.t.Context(), raw, nil); err != nil {
		l.t.Error(err)
	}
}

func (l orderLead) want(id, worker string, state api.BoxState) {
	l.t.Helper()
	b, err := l.s.store.box(id)
	if err != nil || b.Worker != worker || b.State != state {
		l.t.Fatalf("%s: %s on %q, %v; want %s on %q", id, b.State, b.Worker, err, state, worker)
	}
}

func (l orderLead) gone(id string) {
	l.t.Helper()
	if b, err := l.s.store.box(id); rpc.KindOf(err) != rpc.NotFound {
		l.t.Fatalf("%s is back: %+v, %v", id, b, err)
	}
}

func TestLateReports(t *testing.T) {
	const running, asleep, archived = api.BoxRunning, api.BoxAsleep, api.BoxArchived
	t.Run("running after a sleep", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", running, 1, 10))
		l.answer("a", said("x", asleep, 2, 20))
		l.report("a", said("x", running, 1, 10))
		l.want("x", "a", asleep)
		// What the report checked before and wrote after the answer.
		l.report("a", said("x", running, 2, 15))
		l.want("x", "a", asleep)
	})
	t.Run("asleep after a wake", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", asleep, 2, 10))
		l.answer("a", said("x", running, 2, 20))
		l.report("a", said("x", asleep, 2, 10))
		l.want("x", "a", running)
	})
	t.Run("newer and unchanged reports are taken", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", running, 1, 10))
		b := said("x", running, 1, 10)
		b.Uploaded = 1
		l.report("a", b)
		if got, _ := l.s.store.box("x"); got.Uploaded != 1 {
			t.Fatalf("an unchanged box's report was dropped: %+v", got)
		}
		// Slept by its own machine, as when idle or by hutchd box sleep.
		l.report("a", said("x", asleep, 2, 20))
		l.want("x", "a", asleep)
	})
	t.Run("after a resize or a failed wake", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", asleep, 2, 10))
		l.answer("a", said("x", archived, 3, 20))
		l.report("a", said("x", asleep, 2, 10))
		l.want("x", "a", archived)
		// A wake that failed cold booting says so in a later report.
		l.report("a", said("x", archived, 3, 30))
		l.report("a", said("x", archived, 3, 20))
		if rev := l.rev("x"); rev != 30 {
			t.Fatalf("rev = %d, want 30", rev)
		}
	})
	t.Run("lead restart", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", asleep, 2, 20))
		dir := l.s.cfg.Dir
		l.s.store.close()
		s, err := New(Config{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.keyProxy.Shutdown(); s.store.close() })
		l.s = s
		l.report("a", said("x", running, 2, 10))
		l.want("x", "a", asleep)
	})
	t.Run("machine restart", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", running, 1, 20))
		// Its hello may be older than an answer the lead has had since.
		if err := l.s.store.syncWorkerBoxes("a", []api.Box{said("x", asleep, 1, 10)}, nil); err != nil {
			t.Fatal(err)
		}
		l.want("x", "a", running)
		if err := l.s.store.syncWorkerBoxes("a", []api.Box{said("x", asleep, 2, 30)}, nil); err != nil {
			t.Fatal(err)
		}
		l.want("x", "a", asleep)
	})
	t.Run("moved", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", asleep, 2, 50))
		// Restored on b, whose numbers are its own.
		l.answer("b", said("x", running, 2, 10))
		l.report("a", said("x", asleep, 2, 60))
		l.want("x", "b", running)
		// And back: a's report from before the move is older than its restore.
		l.answer("a", said("x", running, 2, 70))
		l.report("a", said("x", asleep, 2, 60))
		l.want("x", "a", running)
	})
	t.Run("marked asleep with its machine lost", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", running, 1, 10))
		if err := l.s.store.setBoxAsleep("x"); err != nil {
			t.Fatal(err)
		}
		l.want("x", "a", asleep)
		if rev := l.rev("x"); rev != 10 {
			t.Fatalf("rev = %d, want 10", rev)
		}
	})
	t.Run("removed, and made again under the same name", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("x", running, 1, 10))
		if err := l.s.store.deleteBox("x", "removed"); err != nil {
			t.Fatal(err)
		}
		l.report("a", said("x", running, 1, 10))
		l.gone("x")
		l.answer("a", said("x", asleep, 1, 30))
		l.report("a", said("x", running, 1, 10))
		l.want("x", "a", asleep)
	})
	t.Run("renamed to -returned", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("b", said("x", running, 3, 10))
		l.answer("a", said("x-returned", asleep, 3, 20))
		l.report("a", said("x-returned", running, 3, 15))
		l.report("a", said("x", running, 2, 15))
		l.want("x-returned", "a", asleep)
		l.want("x", "b", running)
	})
	// A template build's box is renamed to its version.
	t.Run("renamed", func(t *testing.T) {
		l := newOrderLead(t)
		l.answer("a", said("build", asleep, 2, 10))
		l.answer("a", said("v1", asleep, 2, 20))
		if err := l.s.store.deleteBox("build", "snapshotted as v1"); err != nil {
			t.Fatal(err)
		}
		l.report("a", said("build", asleep, 2, 10))
		l.gone("build")
	})
}

func (l orderLead) rev(id string) (rev int64) {
	l.t.Helper()
	if err := l.s.store.readDB.QueryRow(`SELECT rev FROM boxes WHERE id = ?`, id).Scan(&rev); err != nil {
		l.t.Fatal(err)
	}
	return rev
}

// A sleep's answer lands while an older report is being handled, or a removal
// does: the report's write decides for itself.
func TestReportRacingChange(t *testing.T) {
	l := newOrderLead(t)
	for i := range 2000 {
		rev := int64(3*i + 1)
		l.answer2("x", api.BoxRunning, rev)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); l.report("a", said("x", api.BoxRunning, 1, rev)) }()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i%200) * time.Microsecond)
			if i%2 == 0 {
				l.answer2("x", api.BoxAsleep, rev+1)
			} else if err := l.s.store.deleteBox("x", "removed"); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if i%2 == 0 {
			l.want("x", "a", api.BoxAsleep)
		} else {
			l.gone("x")
		}
	}
}

// answer2 records an answer without a connection, for a loop.
func (l orderLead) answer2(id string, state api.BoxState, rev int64) {
	l.t.Helper()
	b := said(id, state, 1, rev)
	b.Worker = "a"
	if err := l.s.store.putBox(b); err != nil {
		l.t.Error(err)
	}
	// As callForBox does: a box made again under a removed one's name is known by it.
	l.s.store.event(id, api.BoxSleep, string(state))
}

// A report that says nothing new changes no row but the machine's last-seen
// time, and so is no reason for a backup (HUTCH-381).
func TestReportWithNothingNew(t *testing.T) {
	l := newOrderLead(t)
	changes := func() int64 {
		t.Helper()
		n, err := l.s.store.changes()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	b := said("x", api.BoxRunning, 1, 10)
	l.answer("a", b)
	report := func() {
		t.Helper()
		raw, _ := json.Marshal(api.Report{Boxes: []api.BoxReport{{Box: b, Threads: []api.ThreadState{{N: 1, State: api.ThreadWorking}}, Git: &guestproto.GitStatus{Branch: "main"}}}})
		if _, err := l.s.workerMux("a")[api.WorkerReport](t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	report()
	before := changes()
	for range 3 {
		report()
	}
	if after := changes(); after != before {
		t.Fatalf("3 reports with nothing new changed %d rows", after-before)
	}
	b.Rev, b.Uploaded = 11, 1
	report()
	if got, _ := l.s.store.box("x"); got.Uploaded != 1 || changes() == before {
		t.Fatalf("a report with something new was dropped: %+v", got)
	}
}

// Requests don't wait for a backup, nor it for them (HUTCH-381).
func TestBackupHasItsOwnConnection(t *testing.T) {
	st := newOrderLead(t).s.store
	tx, err := st.writeDB.Begin() // the store's only connection
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "copy.db")
	if err := st.copyTo(ctx, path); err != nil {
		t.Fatal(err)
	}
	backup, err := openStore(path, st.userKey)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.close()
	if ws, err := backup.workers(); err != nil || len(ws) != 2 {
		t.Fatalf("the copy holds %d machines, want 2: %v", len(ws), err)
	}
}

// A report of a copy from before it had a branch of its own doesn't undo it.
func TestLateReportOfACopysBranch(t *testing.T) {
	l := newOrderLead(t)
	l.answer("a", said("x", api.BoxRunning, 1, 10))
	if err := l.s.store.setBoxGit("x", "hutch/x", "main"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ creating, seen, want string }{
		{api.CreatingSetup, "hutch/source", "hutch/x"},
		{"", "fix", "fix"},
	} {
		b := said("x", api.BoxRunning, 1, 10)
		b.Creating = c.creating
		raw, _ := json.Marshal(api.Report{Boxes: []api.BoxReport{{Box: b, Git: &guestproto.GitStatus{Branch: c.seen}}}})
		if _, err := l.s.workerMux("a")[api.WorkerReport](t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
		if got, err := l.s.store.box("x"); err != nil || got.Branch != c.want {
			t.Fatalf("seen on %q while %q: branch %q, %v; want %q", c.seen, c.creating, got.Branch, err, c.want)
		}
	}
}
