package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

func TestDoctorWarnsWhenBoxIsBehindBucket(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir(), Local: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	const worker = "w1"
	if err := s.store.ensureWorker(worker, worker); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("lead", "lead"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, worker, owner, bucketOwner string
		generation, uploaded           int
		bucketGeneration               int
	}{
		{"rolled-back", worker, "1.1", "1.1", 2, 2, 4},
		{"waiting-for-upload", worker, "1.1", "1.1", 4, 2, 3},
		{"just-moved", worker, "1.2", "1.1", 2, 2, 4},
		{"on-lead", "lead", "", "", 2, 2, 4},
	} {
		b := api.Box{ID: tc.id, Worker: tc.worker, State: api.BoxAsleep, Generation: tc.generation,
			Uploaded: tc.uploaded, VCPUs: 2, MemMiB: 4096, Created: time.Now()}
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		uid := "b-" + b.ID
		if err := s.store.putMeta(b.ID, boxMeta{kind: api.BoxWork, uid: uid}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setOwner(b.ID, tc.owner); err != nil {
			t.Fatal(err)
		}
		st := s.boxStore("", uid, tc.bucketOwner)
		if b.Worker == "lead" {
			if err := s.recordBackup(ctx, st, tc.owner, tc.uploaded); err != nil {
				t.Fatal(err)
			}
			m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
			if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, s.master.EnvironmentKey(st.Environment),
				durable.ManifestName(st.Prefix, tc.bucketOwner, tc.bucketGeneration), m); err != nil {
				t.Fatal(err)
			}
		} else if err := s.recordBackup(ctx, st, tc.bucketOwner, tc.bucketGeneration); err != nil {
			t.Fatal(err)
		}
	}

	warnings := func() []api.Check {
		t.Helper()
		res, err := s.doctor(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		var out []api.Check
		for _, c := range res.Checks {
			if c.Area == "boxes" && c.Status == "warn" {
				out = append(out, c)
			}
		}
		return out
	}
	got := warnings()
	if len(got) != 1 || !strings.Contains(got[0].Detail, "on-lead, rolled-back") ||
		!strings.Contains(got[0].Detail, "backed up") || !strings.Contains(got[0].Detail, "earlier state") ||
		strings.Contains(got[0].Detail, "waiting-for-upload") || strings.Contains(got[0].Detail, "just-moved") ||
		!strings.Contains(got[0].Fix, "hutch fork <box>") {
		t.Errorf("box warnings = %+v, want only a backup warning for on-lead and rolled-back with a fork fix", got)
	}
	s.vault.Store(&vault{bucket: listedBucket{Bucket: mem, onList: func() {
		// Saved while doctor asks the bucket: not gone back.
		if err := s.store.putBox(api.Box{ID: "on-lead", Worker: "lead", State: api.BoxAsleep, Generation: 4, Uploaded: 4, VCPUs: 2, MemMiB: 4096, Created: time.Now()}); err != nil {
			t.Error(err)
		}
	}}})
	if got := warnings(); len(got) != 1 || strings.Contains(got[0].Detail, "on-lead") || !strings.Contains(got[0].Detail, "rolled-back") {
		t.Errorf("box warnings after a save meanwhile = %+v, want only rolled-back", got)
	}
	s.vault.Store(nil)
	if got := warnings(); len(got) != 0 {
		t.Errorf("box warnings without a bucket = %+v, want none", got)
	}
}

// listedBucket runs onList before each listing.
type listedBucket struct {
	bucket.Bucket
	onList func()
}

func (b listedBucket) List(ctx context.Context, prefix string) ([]bucket.Object, error) {
	if prefix != "probe/" { // the bucket check, which comes before the boxes are read
		b.onList()
	}
	return b.Bucket.List(ctx, prefix)
}

func TestBackupWarning(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, tt := range []struct {
		name              string
		changes, backedUp int64
		at                time.Time
		want              string
	}{
		{"unchanged", 3, 3, time.Time{}, ""},
		// Right after hutchd starts, the first backup isn't due yet.
		{"just started", 3, 0, time.Time{}, ""},
		{"never backed up", 3, 0, time.Time{}, "no successful backup"},
		{"recent", 3, 2, now.Add(-time.Minute), ""},
		{"stale", 3, 2, now.Add(-10 * time.Minute), "changes since the last backup"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started := now.Add(-time.Hour)
			if tt.name == "just started" {
				started = now.Add(-time.Minute)
			}
			got := backupWarning(tt.changes, tt.backedUp, tt.at, started, now, 5*time.Minute)
			if tt.want == "" && got != "" || tt.want != "" && !strings.Contains(got, tt.want) {
				t.Fatalf("got %q; want %q", got, tt.want)
			}
		})
	}
}

func TestHelloRefusesOlderClients(t *testing.T) {
	for _, protocol := range []int{api.Protocol - 1, api.Protocol, api.Protocol + 1} {
		params, err := json.Marshal(api.Handshake{Protocol: protocol, Version: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := (&Server{}).hello(t.Context(), params, nil)
		if protocol < api.Protocol {
			if err == nil || !strings.Contains(err.Error(), "upgrade hutch on this computer") {
				t.Fatalf("old protocol %d accepted: %v", protocol, err)
			}
			continue
		}
		if err != nil || result.(api.Handshake).Protocol != api.Protocol {
			t.Fatalf("compatible protocol %d refused: %v", protocol, err)
		}
	}
}
