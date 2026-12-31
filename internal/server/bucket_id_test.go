package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// What a machine says it uploaded counts only for the bucket in use: a report
// or an answer that's late, or from before it heard of the change, says nothing.
func TestUploadToAnotherBucketCountsForNothing(t *testing.T) {
	l := newOrderLead(t)
	l.s.vault.Store(&vault{bucket: bucket.NewMem(), cfg: bucket.Config{ID: "now"}})
	if err := l.s.store.putBox(api.Box{ID: "x", Worker: "a", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := l.s.store.putMeta("x", boxMeta{environment: "p", uid: "b-x"}); err != nil {
		t.Fatal(err)
	}
	box := said("x", api.BoxAsleep, 3, 10)
	box.Uploaded, box.Bucket = 3, "then"
	for name, send := range map[string]func(string, api.Box){"report": l.report, "answer": l.answer} {
		send("a", box)
		if got, err := l.s.store.box("x"); err != nil || got.Uploaded != 0 {
			t.Errorf("%s of an upload to another bucket: uploaded %d, %v", name, got.Uploaded, err)
		}
		box.Rev++
	}
	time.Sleep(100 * time.Millisecond) // a report records backups in the background
	if _, gen, ok, _ := l.s.store.anchor(l.s.boxStore("p", "b-x", "").Prefix); ok {
		t.Errorf("an upload to another bucket is remembered as backup %d", gen)
	}
	box.Bucket, box.Rev = "now", box.Rev+1
	l.report("a", box)
	if got, err := l.s.store.box("x"); err != nil || got.Uploaded != 3 {
		t.Errorf("uploaded %d, %v; want 3", got.Uploaded, err)
	}
}

// A lead restored from the bucket, or promoted (with an address), keeps its ID
// and so what it remembers of it.
func TestRestoreKeepsWhatItRemembersOfTheBucket(t *testing.T) {
	for _, address := range []string{"", "10.0.0.2"} {
		t.Run("address "+address, func(t *testing.T) {
			fake := servedBucket(t, nil)
			s := startIn(t, t.TempDir())
			if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
				t.Fatal(err)
			}
			id := s.bucketID()
			if have, err := s.store.bucketID(); err != nil || id == "" || have != id {
				t.Fatalf("bucket.json says %q, the database %q, %v", id, have, err)
			}
			if err := s.store.ensureWorker("w1", "w1"); err != nil {
				t.Fatal(err)
			}
			store := storedBox(t, s, fake.Mem, "x", "w1", 2)
			if _, err := s.store.raiseAnchor(store.Prefix, "", 2); err != nil {
				t.Fatal(err)
			}
			if err := s.backup(t.Context()); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			// A computer's saved details say nothing of the ID, or an old one.
			cfg := fake.Config
			cfg.ID = "stale"
			if _, err := Restore(t.Context(), dir, cfg, setupPassphrase, address); err != nil {
				t.Fatal(err)
			}
			restored := startIn(t, dir)
			if got := restored.bucketID(); got != id {
				t.Fatalf("the restored lead's bucket is %q, want %q", got, id)
			}
			if b, err := restored.store.box("x"); err != nil || b.Uploaded != 2 {
				t.Fatalf("the restored lead has %d uploaded, %v", b.Uploaded, err)
			}
			// Someone with the bucket's key deletes the newest backup of it.
			if err := fake.Delete(t.Context(), durable.ManifestName(store.Prefix, "", 2)); err != nil {
				t.Fatal(err)
			}
			m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
			if err := (&durable.Store{Bucket: fake.Mem}).PutManifest(t.Context(), restored.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 1), m); err != nil {
				t.Fatal(err)
			}
			if _, gen, err := restored.latestBackup(t.Context(), store); !errors.Is(err, errRolledBack) {
				t.Fatalf("an older backup is offered: %d, %v", gen, err)
			}
		})
	}
}

// A start whose database is about another bucket than bucket.json's, or about
// one when there is none (a setup cut off), forgets what it remembered of it.
func TestStartForgetsAnotherBucket(t *testing.T) {
	for _, now := range []string{"other", ""} {
		t.Run("to "+now, func(t *testing.T) {
			dir := t.TempDir()
			s := startIn(t, dir)
			s.local = "w1"
			if err := s.store.setBucketID("first"); err != nil {
				t.Fatal(err)
			}
			if now != "" {
				if err := writeBucket(dir, bucket.Config{Region: "test", Name: "b", Endpoint: "http://127.0.0.1:1", AccessKey: "a", SecretKey: "s", ID: now}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.store.ensureWorker("w1", "w1"); err != nil {
				t.Fatal(err)
			}
			store := storedBox(t, s, bucket.NewMem(), "x", "w1", 2)
			if _, err := s.store.raiseAnchor(store.Prefix, "", 2); err != nil {
				t.Fatal(err)
			}
			s.store.gcEnded(nil)
			mirror := s.mirrorDir("gone")
			if err := os.MkdirAll(mirror, 0o700); err != nil {
				t.Fatal(err)
			}
			// One purge with nothing left to do here, and one of a box this
			// machine still has to remove, which it could upload first.
			done := intent{id: "done", kind: intentPurge, target: "gone", intentData: intentData{Environment: "gone", Prefix: s.environmentPrefix("gone")}}
			waiting := s.purgeOf("y", s.boxStore("p", "b-y", ""))
			waiting.id = "waiting"
			removal := intent{id: "removal", kind: intentRemove, target: "y", worker: "w1", intentData: intentData{Environment: "p", UID: "b-y"}}
			for _, in := range []intent{done, waiting, removal} {
				if err := s.store.putIntent(in); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.store.close(); err != nil {
				t.Fatal(err)
			}

			started, err := New(Config{Dir: dir, Local: "w1"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { started.store.close() })
			if id, err := started.store.bucketID(); err != nil || id != now {
				t.Errorf("the database is about %q, %v; want %q", id, err, now)
			}
			if _, gen, ok, _ := started.store.anchor(store.Prefix); ok {
				t.Errorf("backup %d of the other bucket is remembered", gen)
			}
			if b, err := started.store.box("x"); err != nil || b.Uploaded != 0 {
				t.Errorf("uploaded %d, %v; want 0", b.Uploaded, err)
			}
			if r, err := started.store.lastGC(); err != nil || !r.finished.IsZero() {
				t.Errorf("a clean-up of the other bucket is remembered: %v, %v", r.finished, err)
			}
			left, err := started.store.intents()
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, in := range left {
				ids = append(ids, in.id)
			}
			slices.Sort(ids)
			if !slices.Equal(ids, []string{"removal", "waiting"}) {
				t.Errorf("intents left: %v", ids)
			}
			if _, err := os.Stat(mirror); !os.IsNotExist(err) {
				t.Errorf("the deleted environment's mirror is still here: %v", err)
			}
		})
	}
}

// A template version is uploaded by the machine recorded for it alone. Once
// that one is gone, one with its disk and memory takes its place.
func TestVersionCopies(t *testing.T) {
	s := newTestServer(t)
	for _, w := range []string{"had", "disk", "full"} {
		if err := s.store.ensureWorker(w, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.putBox(api.Box{ID: "v", Worker: "had", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("v", boxMeta{environment: "p", uid: "b-v", kind: api.BoxVersion}); err != nil {
		t.Fatal(err)
	}
	for w, state := range map[string]api.BoxState{"disk": api.BoxArchived, "full": api.BoxAsleep} {
		reported := []api.Box{{ID: "v", State: state}}
		if err := errors.Join(s.store.syncWorkerBoxes(w, nil, []string{"v"}), s.store.diskOnlyCopies(w, reported)); err != nil {
			t.Fatal(err)
		}
	}
	copies := func(worker string) []string {
		t.Helper()
		raw, err := s.workerSettings(context.Background(), &workerConn{id: worker, environments: map[string]bool{}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(raw)
		var p api.WorkerSettingsParams
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		return p.Copies
	}
	if got := copies("full"); !slices.Equal(got, []string{"v"}) || len(copies("had")) != 0 {
		t.Fatalf("copies of full %v, of had %v", got, copies("had"))
	}
	if to, err := s.store.adoptVersions(); err != nil || len(to) != 0 {
		t.Fatalf("%v took the version of a machine that isn't gone, %v", to, err)
	}
	if err := s.store.setWorkerGone("had"); err != nil {
		t.Fatal(err)
	}
	if to, err := s.store.adoptVersions(); err != nil || !slices.Equal(to, []string{"full"}) {
		t.Fatalf("%v took the version, want full, %v", to, err)
	}
	if b, err := s.store.box("v"); err != nil || b.Worker != "full" {
		t.Fatalf("the version is on %q, %v", b.Worker, err)
	}
	if got := copies("full"); len(got) != 0 {
		t.Errorf("the machine that took it still leaves it to others: %v", got)
	}
	if got := copies("disk"); !slices.Equal(got, []string{"v"}) {
		t.Errorf("copies of disk %v", got)
	}
}
