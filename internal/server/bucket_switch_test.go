package server

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/wire"
)

func changeTo(t *testing.T, s *Server, to *bucket.FakeS3) error {
	t.Helper()
	return s.setBucket(t.Context(), api.BucketSetParams{Bucket: to.Config, Passphrase: setupPassphrase, Replace: true})
}

// backedUpBox puts a box on the lead that the bucket has a backup of.
func backedUpBox(t *testing.T, s *Server, id, worker string, kind api.BoxKind) {
	t.Helper()
	b := api.Box{ID: id, Worker: worker, State: api.BoxAsleep, Generation: 2, Uploaded: 2, Created: time.Now()}
	if err := s.store.putBox(b); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta(id, boxMeta{kind: kind, uid: "u-" + id}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.exec(`UPDATE boxes SET uploaded = 2 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// onlineWorker has the lead take w for connected.
func onlineWorker(t *testing.T, s *Server, id string) {
	t.Helper()
	if err := s.store.ensureWorker(id, id); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.workers[id] = &workerConn{id: id}
	if id == "w-lead" {
		s.local = id
	}
	s.mu.Unlock()
}

// stoppable is two fake buckets that answer nothing after their stop'th request
// between them, once armed.
func stoppable(t *testing.T) (old, next *bucket.FakeS3, arm func(stop int)) {
	var mu sync.Mutex
	left := -1
	cut := func(w http.ResponseWriter, _ *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if left == 0 {
			http.Error(w, "cut off", http.StatusForbidden)
			return true
		}
		left--
		return false
	}
	return servedBucket(t, cut), servedBucket(t, cut), func(stop int) {
		mu.Lock()
		left = stop
		mu.Unlock()
	}
}

// wantSwitched starts the machine again, as the switch has hutchd do, and checks
// what it starts with: a database that remembers nothing of the old bucket.
func wantSwitched(t *testing.T, s *Server, to *bucket.FakeS3) *Server {
	t.Helper()
	s = startIn(t, s.cfg.Dir)
	name := ""
	if v := s.vault.Load(); v != nil {
		name = v.cfg.Name
		if id, err := s.store.bucketID(); err != nil || id != v.cfg.ID {
			t.Fatalf("the database is about bucket %q, %v; bucket.json says %q", id, err, v.cfg.ID)
		}
	}
	if to == nil && name != "" || to != nil && name != to.Config.Name {
		t.Fatalf("the machine started with bucket %q", name)
	}
	var uploaded, anchors int
	if err := s.store.readDB.QueryRow(`SELECT (SELECT count(*) FROM boxes WHERE uploaded > 0), (SELECT count(*) FROM box_anchor)`).Scan(&uploaded, &anchors); err != nil || uploaded+anchors != 0 {
		t.Fatalf("%d boxes still count as uploaded and %d backups are remembered, %v", uploaded, anchors, err)
	}
	return s
}

func newBuckets(t *testing.T, names ...string) []*bucket.FakeS3 {
	var out []*bucket.FakeS3
	for _, name := range names {
		f := servedBucket(t, nil)
		f.Config.Name = name
		out = append(out, f)
	}
	return out
}

func switchingLead(t *testing.T, on *bucket.FakeS3) *Server {
	t.Helper()
	s := startIn(t, t.TempDir())
	if err := setUpBucket(t, s, on.Config, setupPassphrase); err != nil {
		t.Fatal(err)
	}
	onlineWorker(t, s, "w-lead")
	backedUpBox(t, s, "a", "w-lead", api.BoxWork)
	if _, err := s.store.exec(`INSERT INTO box_anchor (prefix, owner, gen) VALUES ('environments/p/boxes/u-a', '', 2)`); err != nil {
		t.Fatal(err)
	}
	return s
}

// A change stopped after any request leaves the machine on the old bucket, with
// changes going on, and a retry finishes it.
func TestChangeCutOffAtEveryStep(t *testing.T) {
	for stop := 0; ; stop++ {
		old, next, arm := stoppable(t)
		next.Config.Name = "next"
		s := switchingLead(t, old)
		arm(stop)
		err := changeTo(t, s, next)
		arm(-1)
		if err == nil {
			// Only what may fail was left: the record in the old bucket.
			wantSwitched(t, s, next)
			wantRestorable(t, next)
			if stop < 10 {
				t.Fatalf("the change succeeded with only %d requests", stop)
			}
			return
		}
		if closed, _ := s.gate.state(); closed || s.switched.Load() != nil || !s.gate.beginHandover() {
			t.Fatalf("stopped at request %d (%v), the machine stayed paused", stop, err)
		}
		s = startIn(t, s.cfg.Dir)
		onlineWorker(t, s, "w-lead")
		if v := s.vault.Load(); v == nil || v.cfg.Name != old.Config.Name {
			t.Fatalf("stopped at request %d, the machine left the old bucket", stop)
		}
		wantRestorable(t, old)
		if err := changeTo(t, s, next); err != nil {
			t.Fatalf("retry after a stop at request %d: %v", stop, err)
		}
		wantSwitched(t, s, next)
		wantRestorable(t, next)
	}
}

// The steps that are this machine's own: writing or removing bucket.json, and a
// crash right after it.
func TestSwitchStoppedAtBucketJSON(t *testing.T) {
	b := newBuckets(t, "old", "next")
	old, next := b[0], b[1]
	s := switchingLead(t, old)
	path := filepath.Join(s.cfg.Dir, "bucket.json")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"change":     func() error { return changeTo(t, s, next) },
		"disconnect": func() error { return s.disconnectBucket(t.Context()) },
	} {
		if err := try(); err == nil {
			t.Fatalf("%s succeeded without its write", name)
		}
		if closed, _ := s.gate.state(); closed || s.switched.Load() != nil {
			t.Fatalf("a failed %s left the machine paused", name)
		}
		if _, err := old.Get(t.Context(), api.RetiredKey); err == nil {
			t.Fatalf("a failed %s left the old bucket saying it was left", name)
		}
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBucketDown(time.Now(), true); err != nil {
		t.Fatal(err)
	}
	if err := changeTo(t, s, next); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// Until the restart this process still has the old bucket, and leaves bucket.json alone.
	for name, again := range map[string]func() error{
		"key": func() error { return s.bucketKey(t.Context(), api.BucketKeyParams{AccessKey: "a", SecretKey: "b"}) },
		"passphrase": func() error {
			return s.setPassphrase(t.Context(), api.BucketPassphraseParams{Passphrase: changedPassphrase})
		},
		"disconnect": func() error { return s.disconnectBucket(t.Context()) },
	} {
		if err := again(); err == nil || !strings.Contains(err.Error(), "restarting") {
			t.Errorf("%s before the restart = %v", name, err)
		}
	}
	if got := s.bucketGet(t.Context()); got.Name != next.Config.Name || !got.Restarting {
		t.Errorf("before the restart: name %q, restarting %v", got.Name, got.Restarting)
	}
	wantLeft(t, s, old, next.Config.Name)
	// Until the restart, a machine's upload to the old bucket still counts, so
	// that the box is named as only there afterwards.
	was := s.vault.Load().cfg.ID
	report := api.Box{Uploaded: 2, Bucket: was}
	if s.fromWorker(&report); report.Uploaded != 2 {
		t.Error("a report before the restart dropped the upload to the old bucket")
	}
	// A restore from the new bucket, before the restart, is already about it.
	nb, err := bucket.New(next.Config)
	if err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if _, err := restoreFromBucket(t.Context(), restored, next.Config, setupPassphrase, "", nb); err != nil {
		t.Fatal(err)
	}
	r := startIn(t, restored)
	var uploaded, anchors int
	if err := r.store.readDB.QueryRow(`SELECT (SELECT count(*) FROM boxes WHERE uploaded > 0), (SELECT count(*) FROM box_anchor)`).Scan(&uploaded, &anchors); err != nil || uploaded+anchors != 0 || r.bucketID() != s.switched.Load().ID {
		t.Errorf("restored from the new bucket: %d uploaded, %d remembered, bucket %q: %v", uploaded, anchors, r.bucketID(), err)
	}
	s = wantSwitched(t, s, next)
	onlineWorker(t, s, "w-lead")
	if since, told, err := s.store.bucketDown(); err != nil || !since.IsZero() || told {
		t.Errorf("the old bucket is still recorded as down since %v, %v", since, err)
	}

	// How many boxes only the old bucket has.
	info := s.bucketGet(t.Context())
	if info.Restarting {
		t.Error("restarted, and still waiting for it")
	}
	if info.KeepOld != 1 || !strings.Contains(info.Warning, "Keep the old bucket") {
		t.Errorf("keep_old %d, warning %q", info.KeepOld, info.Warning)
	}
	s.mu.Lock()
	clear(s.workers) // doctor pings them, and this one has no session
	s.mu.Unlock()
	doctor, err := s.doctor(t.Context(), "")
	if err != nil || !strings.Contains(string(mustJSON(doctor)), "Keep the old bucket") {
		t.Errorf("doctor doesn't say to keep the old bucket: %v", err)
	}
	if _, err := s.store.exec(`UPDATE boxes SET uploaded = generation`); err != nil {
		t.Fatal(err)
	}
	if info := s.bucketGet(t.Context()); info.KeepOld != 0 || strings.Contains(info.Warning, "old bucket") {
		t.Errorf("after the upload: keep_old %d, warning %q", info.KeepOld, info.Warning)
	}

	// Disconnected, nothing counts as uploaded, also for a bucket without an ID.
	onlineWorker(t, s, "w-lead")
	v := s.vault.Load()
	v.cfg.ID = ""
	if _, err := s.store.exec(`UPDATE bucket SET uid = ''`); err != nil {
		t.Fatal(err)
	}
	if err := s.disconnectBucket(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantLeft(t, s, next, "")
	if got := s.bucketGet(t.Context()); got.Configured || !got.Restarting {
		t.Errorf("disconnected, before the restart: configured %v, restarting %v", got.Configured, got.Restarting)
	}
	s = wantSwitched(t, s, nil)
	said := api.Box{Uploaded: 3}
	s.fromWorker(&said)
	if said.Uploaded != 0 {
		t.Error("a machine's upload counts with no bucket")
	}
	if err := setUpBucket(t, s, newBuckets(t, "third")[0].Config, setupPassphrase); err != nil {
		t.Fatalf("a bucket added after a disconnect: %v", err)
	}
}

// wantLeft checks that the bucket left says when, and for which.
func wantLeft(t *testing.T, s *Server, left *bucket.FakeS3, forBucket string) {
	t.Helper()
	data, err := (&durable.Store{Bucket: left}).GetObject(t.Context(), s.master.ServerKey(), api.RetiredKey)
	var got api.RetiredBucket
	if err == nil {
		err = json.Unmarshal(data, &got)
	}
	if err != nil || got.Bucket != forBucket || time.Since(got.At) > time.Minute {
		t.Errorf("the bucket left says %+v, %v; want %q", got, err, forBucket)
	}
}

func TestSwitchRefused(t *testing.T) {
	lost := func(kind api.BoxKind) func(*testing.T, *Server) {
		return func(t *testing.T, s *Server) {
			if err := s.store.enrollWorker("w-gone", "gone", ""); err != nil {
				t.Fatal(err)
			}
			if err := s.store.setWorkerGone("w-gone"); err != nil {
				t.Fatal(err)
			}
			backedUpBox(t, s, "only", "w-gone", kind)
		}
	}
	ok := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		kind, what string
		disconnect bool // only a disconnect minds
		start      func(*testing.T, *Server)
	}{
		"offline machine": {kind: "machine", what: "far", start: func(t *testing.T, s *Server) { ok(t, s.store.enrollWorker("w-far", "far", "")) }},
		"operation": {kind: "operation", what: "op-1", start: func(t *testing.T, s *Server) {
			ok(t, s.store.putOp(api.Operation{ID: "op-1", Kind: api.OpGC, State: api.OperationRunning, Started: time.Now()}))
		}},
		"move": {kind: "move", what: "a", start: func(_ *testing.T, s *Server) {
			s.movesMu.Lock()
			s.moves["a"] = &movingBox{}
			s.movesMu.Unlock()
		}},
		"clean-up": {kind: "cleanup", what: "bucket clean-up", start: func(t *testing.T, s *Server) {
			s.gcMu.Lock()
			t.Cleanup(s.gcMu.Unlock)
		}},
		"intent": {kind: "pending", what: "new", start: func(t *testing.T, s *Server) {
			ok(t, s.store.putIntent(intent{id: "create new", kind: intentCreate, target: "new", worker: "w-lead"}))
		}},
		"lost box":      {kind: "box", what: "only", start: lost(api.BoxWork)},
		"lost snapshot": {kind: "snapshot", what: "only", start: lost(api.BoxSnapshot)},
		"lost version": {kind: "template_version", what: "demo v1", start: func(t *testing.T, s *Server) {
			lost(api.BoxVersion)(t, s)
			env, err := s.store.addTestEnvironment("github.com/acme/demo", "demo")
			ok(t, err)
			_, err = s.store.exec(`INSERT INTO templates (environment_id, version, box_id, vcpus, mem_mib, created) VALUES (?, 1, 'only', 1, 1, ?)`, env.ID, time.Now())
			ok(t, err)
		}},
		"second machine": {kind: "machine", what: "w-far", disconnect: true, start: func(t *testing.T, s *Server) { onlineWorker(t, s, "w-far") }},
		"join token": {kind: "join_token", what: "join token", disconnect: true, start: func(t *testing.T, s *Server) {
			ok(t, s.store.addToken("secret", time.Now().Add(time.Hour), ""))
		}},
	} {
		// There before the request, and begun after the first check.
		for _, late := range []bool{false, true} {
			for _, disconnect := range []bool{false, true} {
				if tc.disconnect && !disconnect {
					continue
				}
				t.Run(strings.Join([]string{name, map[bool]string{true: "late"}[late], map[bool]string{true: "disconnect", false: "change"}[disconnect]}, " "), func(t *testing.T) {
					old := newBuckets(t, "old")[0]
					var once sync.Once
					var begin func()
					next := servedBucket(t, func(http.ResponseWriter, *http.Request) bool {
						once.Do(begin)
						return false
					})
					next.Config.Name = "next"
					s := switchingLead(t, old)
					begin = func() {}
					switch {
					case !late:
						tc.start(t, s)
					case !disconnect:
						// The new bucket is set up between the two checks.
						begin = func() { tc.start(t, s) }
					default:
						// A disconnect has nothing between them but the pause.
						if !s.gate.enter() {
							t.Fatal("paused")
						}
						go func() {
							for {
								if closed, _ := s.gate.state(); closed {
									break
								}
								time.Sleep(time.Millisecond)
							}
							tc.start(t, s)
							s.gate.leave()
						}()
					}
					method, body := "DELETE", ""
					if !disconnect {
						method, body = "PUT", string(mustJSON(api.BucketSetParams{Bucket: next.Config, Passphrase: setupPassphrase, Replace: true}))
					}
					var got struct {
						Error    string
						Blockers []api.BucketBlocker
					}
					ok(t, json.Unmarshal(adminAPI(t, s)(method, "/v1/bucket", body, http.StatusConflict), &got))
					var found bool
					for _, x := range got.Blockers {
						found = found || x.Kind == tc.kind && x.Name == tc.what && x.Reason != ""
					}
					if !found || !strings.Contains(got.Error, tc.what) {
						t.Errorf("blockers %+v (%s), want the %s %s", got.Blockers, got.Error, tc.kind, tc.what)
					}
					if closed, _ := s.gate.state(); closed || s.switched.Load() != nil {
						t.Error("a refusal left the machine paused")
					}
					if _, err := os.Stat(filepath.Join(s.cfg.Dir, "bucket.json")); err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
}

func TestSwitchDuringAHandover(t *testing.T) {
	b := newBuckets(t, "old", "next")
	s := switchingLead(t, b[0])
	s.gate.beginHandover()
	if err := changeTo(t, s, b[1]); err == nil || !strings.Contains(err.Error(), "handed") {
		t.Fatalf("a change during a handover = %v", err)
	}
	s.gate.endHandover()
	if err := s.setBucket(t.Context(), api.BucketSetParams{Bucket: b[1].Config, Passphrase: setupPassphrase}); err == nil {
		t.Fatal("a second bucket without replace")
	}
	if err := changeTo(t, s, b[0]); err == nil || !strings.Contains(err.Error(), "already uses") {
		t.Fatalf("a change to the same bucket = %v", err)
	}
}

// What only a lost machine's bucket has can be deleted also when the bucket
// doesn't answer, and then the bucket can be left.
func TestLostThingsDeletedWithADeadBucket(t *testing.T) {
	var mu sync.Mutex
	dead := false
	old := servedBucket(t, func(w http.ResponseWriter, _ *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if dead {
			http.Error(w, "revoked", http.StatusForbidden)
		}
		return dead
	})
	next := newBuckets(t, "next")[0]
	s := switchingLead(t, old)
	if err := s.store.enrollWorker("w-gone", "gone", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setWorkerGone("w-gone"); err != nil {
		t.Fatal(err)
	}
	backedUpBox(t, s, "box1", "w-gone", api.BoxWork)
	backedUpBox(t, s, "snap1", "w-gone", api.BoxSnapshot)
	mu.Lock()
	dead = true
	mu.Unlock()
	v1 := adminAPI(t, s)
	v1("DELETE", "/v1/boxes/box1?force=true", "", http.StatusOK)
	v1("DELETE", "/v1/snapshots/snap1?force=true", "", http.StatusOK)
	// The lost machine's removals and the purges are left, and don't stand in the way.
	if left, err := s.store.intents(intentRemove, intentPurge); err != nil || len(left) == 0 {
		t.Fatalf("nothing is left to delete: %v", err)
	}
	if err := changeTo(t, s, next); err != nil {
		t.Fatal(err)
	}
	s = wantSwitched(t, s, next)
	if left, err := s.store.intents(intentPurge); err != nil || len(left) != 0 {
		t.Errorf("purges of the old bucket's objects are left: %v %v", left, err)
	}
}

func TestEnrollWaitsForASwitch(t *testing.T) {
	s := switchingLead(t, newBuckets(t, "old")[0])
	l, err := s.store.ensureLink("127.0.0.1")
	if err != nil || l == nil {
		t.Fatal(err)
	}
	if err := s.store.addToken("secret", time.Now().Add(time.Hour), "host"); err != nil {
		t.Fatal(err)
	}
	enroll := func(name string) link.EnrollResponse {
		s.enrolledAt = time.Time{}
		here, there := net.Pipe()
		defer here.Close()
		go s.enroll(there)
		var resp link.EnrollResponse
		if err := wire.Write(here, link.EnrollRequest{Name: name, Secret: "secret"}); err != nil {
			t.Fatal(err)
		}
		if err := wire.Read(here, &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	s.gate.setClosed(true)
	if got := enroll("far"); !strings.Contains(got.Error, "try again") {
		t.Fatalf("enrolled while changes were paused: %+v", got)
	}
	s.gate.setClosed(false)
	// A token whose machine isn't added stays unused.
	if err := s.store.join("secret", "w-1", "w-lead"); err == nil {
		t.Fatal("two machines of one name")
	}
	if err := s.store.join("secret", "w-1", "far"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.join("secret", "w-2", "other"); err == nil {
		t.Fatal("a token was used twice")
	}
}
