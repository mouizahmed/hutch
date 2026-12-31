package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

// Only what's saved and in the bucket counts as backed up; boxes being made and
// Hutch's own boxes aren't counted, and a version needs all its builds there.
func TestBackupCounts(t *testing.T) {
	s := newTestServer(t)
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	if _, err := s.store.exec(`INSERT INTO workers (id, name, created, last_seen) VALUES ('w', 'w', ?, ?)`, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	put := func(id string, kind api.BoxKind, gen, uploaded int) {
		t.Helper()
		if err := s.store.putBox(api.Box{ID: id, Worker: "w", State: api.BoxAsleep, Generation: gen, Uploaded: uploaded}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(id, boxMeta{kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	put("saved", api.BoxWork, 3, 3)
	put("behind", api.BoxWork, 3, 2)
	put("never-saved", api.BoxWork, 0, 0)
	put("being-made", api.BoxWork, 1, 1)
	put("snap", api.BoxSnapshot, 1, 1)
	put("snap-new", api.BoxSnapshot, 1, 0)
	put("tmpl", api.BoxTemplate, 1, 0)
	put("base", api.BoxDefault, 1, 0)
	put("v1", api.BoxVersion, 1, 1)
	put("v2", api.BoxVersion, 1, 1)
	put("v2-arm", api.BoxVersion, 1, 0)
	if err := s.store.putIntent(intent{id: "c", kind: intentCreate, target: "being-made", worker: "w"}); err != nil {
		t.Fatal(err)
	}
	environment, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	for version, box := range []string{"v1", "v2"} {
		if _, err := s.store.exec(`INSERT INTO templates (environment_id, version, box_id, vcpus, mem_mib, created) VALUES (?, ?, ?, 1, 1, ?)`, environment.ID, version+1, box, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := addTemplateBuild(s.store.writeDB, environment.ID, 2, "arm", "v2-arm"); err != nil {
		t.Fatal(err)
	}

	got := s.bucketGet(t.Context()).Backups
	want := api.Backups{
		Boxes:            api.BackupCount{Total: 3, BackedUp: 1},
		Snapshots:        api.BackupCount{Total: 2, BackedUp: 1},
		TemplateVersions: api.BackupCount{Total: 2, BackedUp: 1},
	}
	if got == nil || *got != want {
		t.Fatalf("backups = %+v, want %+v", got, want)
	}
	// Doctor says it, and a box that's behind isn't a warning.
	res, err := s.doctor(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.Checks, func(c api.Check) bool { return c.Name == "backed up" })
	if i < 0 || res.Checks[i].Status != "ok" || res.Checks[i].Detail != "boxes 1 of 3, snapshots 1 of 2, template versions 1 of 2" {
		t.Fatalf("doctor checks = %+v", res.Checks)
	}
	put("behind", api.BoxWork, 3, 3)
	put("v2-arm", api.BoxVersion, 1, 1)
	want.Boxes.BackedUp, want.TemplateVersions.BackedUp = 2, 2
	if got := s.bucketGet(t.Context()).Backups; got == nil || *got != want {
		t.Fatalf("after uploads = %+v, want %+v", got, want)
	}
}

// refusing is a bucket whose key was revoked.
type refusing struct{ bucket.Bucket }

func (refusing) Put(context.Context, string, []byte, bool) error { return errors.New("access denied") }

// A bucket that takes no write for backup.warn_after is said once, to the command
// and to subscribed devices, a restart included, and once more when it works.
func TestBackupAlerts(t *testing.T) {
	dir, out := t.TempDir(), filepath.Join(t.TempDir(), "notified")
	mem := bucket.NewMem()
	var client *http.Client
	var s *Server
	var push *fakePushService
	start := func() {
		t.Helper()
		if s != nil {
			s.keyProxy.Shutdown()
			s.store.close()
		}
		var err error
		if s, err = New(Config{Dir: dir}); err != nil {
			t.Fatal(err)
		}
		if push != nil {
			s.pushClient = client
		}
		s.vault.Store(&vault{bucket: mem})
	}
	start()
	t.Cleanup(func() {
		s.keyProxy.Shutdown()
		s.store.close()
	})
	if _, _, err := s.store.putConfig("user", 0, "version = 1\nnotify.command = 'echo \"$HUTCH_EVENT|$HUTCH_BOX|$HUTCH_MESSAGE\" >> "+out+"'\n"); err != nil {
		t.Fatal(err)
	}
	push = newFakePushService(t, s)
	client = s.pushClient
	phone, endpoint := push.device("/phone")
	if _, err := s.pushSubscribe(phone.sub(endpoint, "phone")); err != nil {
		t.Fatal(err)
	}
	said := func() []string {
		data, _ := os.ReadFile(out)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	quiet := func() {
		t.Helper()
		time.Sleep(200 * time.Millisecond)
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("notified: %q", said())
		}
	}
	tick := func(b bucket.Bucket) {
		s.vault.Store(&vault{bucket: b})
		s.leadTick(t.Context())
	}
	longAgo := time.Now().Add(-time.Hour)

	// A failure that passes before warn_after says nothing, either way.
	tick(mem)
	tick(refusing{mem})
	tick(mem)
	quiet()

	// Down, then restarted before it was said: it still counts from the last write.
	tick(mem)
	tick(refusing{mem})
	since, _, err := s.store.bucketDown()
	if err != nil || since.IsZero() {
		t.Fatalf("down since = %v, %v", since, err)
	}
	if err := s.store.setBucketDown(longAgo, false); err != nil {
		t.Fatal(err)
	}
	start()
	tick(refusing{mem})
	eventually(t, "the alert", func() bool { return len(push.received("/phone")) == 1 })
	eventually(t, "the command", func() bool { _, err := os.Stat(out); return err == nil })
	if got := said(); len(got) != 1 || !strings.HasPrefix(got[0], "backup-failing||The backup bucket hasn't taken a write for 1h") {
		t.Fatalf("command got %q", got)
	}
	m := push.received("/phone")[0]
	if m.Title != "Backups are failing" || m.URL != "/machines?tab=backups" || strings.Contains(m.Body, "access denied") {
		t.Fatalf("push = %+v", m)
	}

	// Neither another tick nor a restart says it again.
	tick(refusing{mem})
	start()
	tick(refusing{mem})
	time.Sleep(200 * time.Millisecond)
	if got := said(); len(got) != 1 || len(push.received("/phone")) != 1 {
		t.Fatalf("said again: %q, %v", got, push.received("/phone"))
	}

	tick(mem)
	eventually(t, "the second alert", func() bool { return len(push.received("/phone")) == 2 && len(said()) == 2 })
	if got := said()[1]; !strings.HasPrefix(got, "backup-restored||The backup bucket takes writes again") {
		t.Fatalf("command got %q", got)
	}
	tick(mem)
	time.Sleep(200 * time.Millisecond)
	if len(said()) != 2 {
		t.Fatalf("said again: %q", said())
	}
}

// A heartbeat cut short by hutchd stopping isn't the bucket failing.
func TestStoppingIsNotABucketFailure(t *testing.T) {
	s := newTestServer(t)
	s.vault.Store(&vault{bucket: refusing{bucket.NewMem()}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.leadTick(ctx)
	if since, _, err := s.store.bucketDown(); err != nil || !since.IsZero() {
		t.Fatalf("down since = %v, %v", since, err)
	}
}
