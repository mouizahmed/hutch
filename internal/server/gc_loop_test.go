package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// cleanupBucket counts cleanups by the listing of everything each begins with.
type cleanupBucket struct {
	*bucket.Mem
	sweeps int
	fail   error
	delay  time.Duration // for each chunk deleted
}

func (b *cleanupBucket) List(ctx context.Context, prefix string) ([]bucket.Object, error) {
	if prefix == "" {
		b.sweeps++
		if b.fail != nil {
			return nil, b.fail
		}
	}
	return b.Mem.List(ctx, prefix)
}

func (b *cleanupBucket) DeleteIfMatch(ctx context.Context, key, etag string) error {
	if strings.HasPrefix(key, "chunks/") {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.delay):
		}
	}
	return b.Mem.DeleteIfMatch(ctx, key, etag)
}

// restarted runs loop as a machine in dir would whose hutchd starts over every
// uptime, and returns how the last cleanup is recorded.
func restarted(t *testing.T, dir string, b bucket.Bucket, uptime time.Duration, starts int, loop func(*Server, context.Context)) gcRecord {
	t.Helper()
	var last gcRecord
	for range starts {
		s, err := New(Config{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		s.vault.Store(&vault{bucket: b})
		ctx, stop := context.WithTimeout(t.Context(), uptime)
		loop(s, ctx)
		stop()
		if last, err = s.store.lastGC(); err != nil {
			t.Fatal(err)
		}
		s.keyProxy.Shutdown()
		s.store.db.Close()
		close(s.events.kick) // ends s.publish, which the bubble would wait for
	}
	return last
}

func TestCleanupRunsDailyAcrossRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &cleanupBucket{Mem: bucket.NewMem()}
		last := restarted(t, t.TempDir(), b, time.Hour, 72, (*Server).gcLoop)
		if b.sweeps != 3 || last.finished.IsZero() {
			t.Fatalf("%d cleanups in three days of hourly restarts, last finished %v", b.sweeps, last.finished)
		}
	})
}

func TestCleanupCutByRestartsFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &cleanupBucket{Mem: bucket.NewMem(), delay: 20 * time.Minute}
		for i := range 200 {
			if err := b.Put(t.Context(), fmt.Sprintf("chunks/%03d", i), []byte("x"), true); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(25 * time.Hour)
		dir := t.TempDir()
		if last := restarted(t, dir, b, time.Hour, 1, (*Server).gcLoop); !last.finished.IsZero() || last.error != "" {
			t.Fatalf("a cut run was recorded: %+v", last)
		}
		last := restarted(t, dir, b, time.Hour, 5, (*Server).gcLoop)
		left, err := b.List(t.Context(), "chunks/")
		if err != nil || len(left) != 0 || last.finished.IsZero() {
			t.Fatalf("%d chunks left, finished %v, %v", len(left), last.finished, err)
		}
	})
}

func TestFailedCleanupIsTriedHourly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &cleanupBucket{Mem: bucket.NewMem(), fail: errors.New("bucket is down")}
		last := restarted(t, t.TempDir(), b, 3*time.Hour, 1, (*Server).gcLoop)
		if b.sweeps != 3 || !last.finished.IsZero() || !strings.Contains(last.error, "bucket is down") {
			t.Fatalf("%d tries in three hours: %+v", b.sweeps, last)
		}
	})
}

// A backup.interval longer than the machine stays up still backs up.
func TestLongBackupIntervalSurvivesRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := bucket.NewMem()
		restarted(t, t.TempDir(), mem, 30*time.Minute, 1, func(s *Server, ctx context.Context) {
			if _, _, err := s.store.putConfig("machine", 0, "[backup]\ninterval = \"1h\"\n"); err != nil {
				t.Fatal(err)
			}
			s.backupLoop(ctx)
		})
		if objs, err := mem.List(t.Context(), "server/backups/"); err != nil || len(objs) == 0 {
			t.Fatalf("no backup: %v", err)
		}
	})
}

func TestArchivingSurvivesRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		archived, dir := 0, t.TempDir()
		restarted(t, dir, bucket.NewMem(), time.Minute, 1, func(s *Server, _ context.Context) {
			if err := s.store.ensureWorker("w", "w"); err != nil {
				t.Fatal(err)
			}
			if err := s.store.putBox(api.Box{ID: "b", Worker: "w", State: api.BoxAsleep, Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
		})
		time.Sleep(31 * 24 * time.Hour)
		restarted(t, dir, bucket.NewMem(), 30*time.Minute, 1, func(s *Server, ctx context.Context) {
			left, right := net.Pipe()
			lead, _ := yamux.Client(left, nil)
			worker, _ := yamux.Server(right, nil)
			defer worker.Close()
			defer lead.Close()
			go rpc.Serve(ctx, worker, rpc.Mux{api.BoxArchive: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				archived++
				return api.Box{ID: "b", State: api.BoxAsleep}, nil
			}}, nil)
			s.workers["w"] = &workerConn{id: "w", sess: lead}
			s.archiveLoop(ctx)
		})
		if archived != 1 {
			t.Fatalf("archived %d times", archived)
		}
	})
}

func TestCleanupWarning(t *testing.T) {
	s := newTestServer(t)
	now := time.Now()
	if w := s.cleanupWarning(now.Add(2 * 24 * time.Hour)); w != "" {
		t.Fatalf("a young lead: %q", w)
	}
	if w := s.cleanupWarning(now.Add(4 * 24 * time.Hour)); !strings.Contains(w, "none has finished") {
		t.Fatalf("never cleaned: %q", w)
	}
	s.store.gcEnded(nil)
	if w := s.cleanupWarning(now.Add(2 * 24 * time.Hour)); w != "" {
		t.Fatalf("recently cleaned: %q", w)
	}
	s.store.gcEnded(errors.New("access denied"))
	if w := s.cleanupWarning(now.Add(4 * 24 * time.Hour)); !strings.Contains(w, "last one finished") || !strings.Contains(w, "access denied") {
		t.Fatalf("overdue after a failure: %q", w)
	}
}

func TestOldEventsArePrunedAtAStart(t *testing.T) {
	s := newTestServer(t)
	if _, err := s.store.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO events (ts, box_id, kind, message) SELECT CURRENT_TIMESTAMP, '', 'k', '' FROM n`, maxEvents+10); err != nil {
		t.Fatal(err)
	}
	again, err := openStore(s.store.path, s.store.userKey)
	if err != nil {
		t.Fatal(err)
	}
	defer again.db.Close()
	var n int
	if err := again.db.QueryRow(`SELECT count(*) FROM events`).Scan(&n); err != nil || n != maxEvents {
		t.Fatal(n, err)
	}
}
