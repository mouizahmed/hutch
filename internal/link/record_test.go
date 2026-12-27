package link

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/pki"
)

// Only records signed with the link CA count: one from a machine with just the
// bucket's credentials, however high its term, is never followed.
func TestFollowSignedRecordsOnly(t *testing.T) {
	ctx := t.Context()
	ca, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	b := bucket.NewMem()
	d := Dir(t.TempDir())
	for name, data := range map[string]string{"ca.pem": string(ca.PEM), "lead": "old.example:7443\n", "term": "2\n"} {
		if err := os.WriteFile(filepath.Join(string(d), name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := PutRecord(ctx, b, ca, Record{Term: 2, Address: "old.example:7443", WorkerID: "w-old"}, false); err != nil {
		t.Fatal(err)
	}
	if err := PutRecord(ctx, b, ca, Record{Term: 2, Address: "x:1", WorkerID: "w-x"}, false); err == nil {
		t.Fatal("a second record of one term was written")
	}
	if err := PutRecord(ctx, b, other, Record{Term: 9, Address: "evil.example:7443", WorkerID: "w-evil"}, false); err != nil {
		t.Fatal(err)
	}
	forged, _ := json.Marshal(Record{Term: 8, Address: "evil.example:7443", WorkerID: "w-evil", Sig: []byte("x")})
	b.Put(ctx, RecordKey(8), forged, false)
	r, ok, err := HighestRecord(ctx, b, ca.Cert)
	if err != nil || !ok || r.Term != 2 {
		t.Fatalf("highest record: %+v %v %v, want term 2", r, ok, err)
	}

	if err := PutRecord(ctx, b, ca, Record{Term: 3, Address: "new.example:7443", WorkerID: "w-new"}, false); err != nil {
		t.Fatal(err)
	}
	if moved, err := follow(ctx, d, b); err != nil || !moved || d.Lead() != "new.example:7443" {
		t.Fatalf("follow: %v %v, lead %s", moved, err, d.Lead())
	}
	// A record below the term this worker has seen is never followed.
	os.WriteFile(filepath.Join(string(d), "term"), []byte("4\n"), 0o600)
	os.WriteFile(filepath.Join(string(d), "lead"), []byte("now.example:7443\n"), 0o600)
	if moved, err := follow(ctx, d, b); err != nil || moved {
		t.Fatalf("followed a term below the worker's: %v %v", moved, err)
	}
	if err := CheckTerm(d, 1); err == nil {
		t.Fatal("a lower term was accepted")
	}
}

// A machine said to be down that wrote its heartbeat within three of its
// intervals isn't; one silent longer, or that never wrote one, may be. The age
// is by the bucket's clock, whatever this computer's says.
func TestStillAlive(t *testing.T) {
	ctx := t.Context()
	// The bucket's clock runs an hour behind this computer's.
	clock := time.Now().Add(-time.Hour)
	b := bucket.NewMem()
	b.Now = func() time.Time { return clock }
	if err := StillAlive(ctx, b, "w-a", "a"); err != nil {
		t.Fatalf("no heartbeat: %v", err)
	}
	if err := PutAlive(ctx, b, "w-a", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(10 * time.Second)
	if err := StillAlive(ctx, b, "w-a", "a"); err == nil || !strings.Contains(err.Error(), "10s ago") {
		t.Fatalf("a heartbeat 10s old by the bucket: %v", err)
	}
	clock = clock.Add(81 * time.Second)
	if err := StillAlive(ctx, b, "w-a", "a"); err != nil {
		t.Fatalf("a heartbeat 91s old by the bucket: %v", err)
	}
	if objs, _ := b.List(ctx, "alive/"); len(objs) != 1 {
		t.Fatalf("probes left in the bucket: %v", objs)
	}
}

// A bucket that gives no time for a heartbeat can't show a machine is down.
func TestStillAliveWithoutTimes(t *testing.T) {
	ctx := t.Context()
	b := bucket.NewMem()
	b.Now = func() time.Time { return time.Time{} }
	if err := PutAlive(ctx, b, "w-a", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := StillAlive(ctx, b, "w-a", "a"); err == nil || !strings.Contains(err.Error(), "can't be told down") {
		t.Fatalf("a heartbeat with no time: %v", err)
	}
}

type countingBucket struct {
	bucket.Bucket
	gets    []string
	missing map[string]bool
}

func (c *countingBucket) Get(ctx context.Context, key string) ([]byte, error) {
	c.gets = append(c.gets, key)
	if c.missing[key] {
		return nil, bucket.ErrNotFound
	}
	return c.Bucket.Get(ctx, key)
}

func TestHighestRecordDescendingAndSkipsNotFound(t *testing.T) {
	ctx := t.Context()
	ca, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	for term := int64(1); term <= 5; term++ {
		if err := PutRecord(ctx, mem, ca, Record{Term: term, Address: "a:1", WorkerID: "w"}, false); err != nil {
			t.Fatal(err)
		}
	}
	// Term 6 disappeared concurrently between List and Get.
	if err := PutRecord(ctx, mem, ca, Record{Term: 6, Address: "gone:1", WorkerID: "w"}, false); err != nil {
		t.Fatal(err)
	}
	cb := &countingBucket{Bucket: mem, missing: map[string]bool{RecordKey(6): true}}
	r, ok, err := HighestRecord(ctx, cb, ca.Cert)
	if err != nil || !ok || r.Term != 5 {
		t.Fatalf("HighestRecord: %+v %v %v, want term 5", r, ok, err)
	}
	// Should have only fetched term 6 (ErrNotFound) and term 5 (valid), stopping immediately.
	if len(cb.gets) != 2 || cb.gets[0] != RecordKey(6) || cb.gets[1] != RecordKey(5) {
		t.Fatalf("Get order = %v, want [%s %s]", cb.gets, RecordKey(6), RecordKey(5))
	}
}

func TestStillAliveRejectsCorruptOrInvalidInterval(t *testing.T) {
	ctx := t.Context()
	b := bucket.NewMem()
	if err := b.Put(ctx, AliveKey("bad-json"), []byte("{not json"), false); err != nil {
		t.Fatal(err)
	}
	if err := StillAlive(ctx, b, "bad-json", "bad-json"); err == nil {
		t.Fatal("StillAlive returned nil for corrupt JSON heartbeat")
	}
	if err := PutAlive(ctx, b, "zero-int", 0); err != nil {
		t.Fatal(err)
	}
	if err := StillAlive(ctx, b, "zero-int", "zero-int"); err == nil {
		t.Fatal("StillAlive returned nil for zero interval heartbeat")
	}
	if err := PutAlive(ctx, b, "neg-int", -time.Second); err != nil {
		t.Fatal(err)
	}
	if err := StillAlive(ctx, b, "neg-int", "neg-int"); err == nil {
		t.Fatal("StillAlive returned nil for negative interval heartbeat")
	}
}

func TestDialable(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": false, "LOCALHOST.": false, "box.localhost": false, "127.0.0.1": false, "127.1.2.3": false,
		"::1": false, "[::1]": false, "0.0.0.0": false, "::": false, "": false,
		"100.90.31.22": true, "homelab": true, "homelab.tailnet.ts.net": true, "fd7a:115c:a1e0::1": true,
	} {
		if got := Dialable(host); got != want {
			t.Errorf("Dialable(%q) = %v, want %v", host, got, want)
		}
	}
}

type hung struct{ bucket.Bucket }

func (hung) List(ctx context.Context, _ string) ([]bucket.Object, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A worker dials its lead again though the bucket doesn't answer.
func TestFollowGivesUpOnABucketThatHangs(t *testing.T) {
	defer func(was time.Duration) { followLimit = was }(followLimit)
	followLimit = 50 * time.Millisecond
	ca, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	d := Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(d), "ca.pem"), ca.PEM, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if moved, err := follow(ctx, d, hung{bucket.NewMem()}); moved || err == nil || ctx.Err() != nil {
		t.Fatalf("followed: %v, %v; the caller's time is up: %v", moved, err, ctx.Err())
	}
}
