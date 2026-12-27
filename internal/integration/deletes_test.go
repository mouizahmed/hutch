//go:build runtime && linux

package integration

// A delete is answered with a machine or the bucket away, and everything of it
// goes once they're back, though the lead was killed right after its answer.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

// remains is what a host has of boxes: folders, network namespaces, VMs and mounts.
const remains = `cd /var/lib/hutch/boxes
echo "folders=$(find . -mindepth 1 -maxdepth 1 -type d | tr "\n" ,) namespaces=$(ip netns list | wc -l)" \
"running=$(ps -eo args= | grep -oE "^[^ ]*(firecracker|runsc)[^ ]*" | tr "\n" ,)" "mounted=$(grep -oE " /var/lib/hutch/(boxes|jail)/[^ ]*" /proc/mounts | tr "\n" ,)"`

func TestDeletesFinish(t *testing.T) {
	_, second := connectSecond(t)
	s := startSuite(t)
	host := os.Getenv("HUTCH_TEST_WORKER")
	s.second = host
	j := s.judge("deletes")
	setConfig(t, "user", noAgents)
	var cfg bucket.Config
	if err := json.Unmarshal([]byte(os.Getenv("HUTCH_TEST_BUCKET")), &cfg); err != nil {
		t.Fatal(err)
	}
	stored, err := bucket.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// state is what the machines and the bucket have, and whether that is of no
	// box that runs, nor of any of gone.
	state := func(gone ...string) (all string, objects int, clean bool) {
		clean = true
		for _, h := range s.hosts() {
			got, err := onHost(h, remains)
			all += got + "\n"
			clean = clean && err == nil && strings.HasSuffix(got, " namespaces=0 running= mounted=") &&
				!slices.ContainsFunc(gone, func(id string) bool { return strings.Contains(got, id+",") })
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		list, err := stored.List(ctx, "projects/")
		if err != nil {
			return all + err.Error(), 0, false
		}
		return fmt.Sprintf("%sobjects=%d", all, len(list)), len(list), clean
	}
	e := s.environment("deletes", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	onSecond := func(name string) string {
		t.Helper()
		id := name + "-" + s.nonce
		cleanupBox(t, id)
		s.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID, "worker": second.Name}, nil)
		return id
	}
	uploaded := func(ids ...string) {
		t.Helper()
		waitFor(t, 5*time.Minute, "the uploads", func() bool {
			return !slices.ContainsFunc(ids, func(id string) bool {
				b, err := s.box(id)
				return err != nil || b.Uploaded != b.Generation
			})
		})
	}
	// publish makes a version that both machines have, in the bucket too.
	version := 0
	publish := func() {
		t.Helper()
		e.mustPublish("")
		version++
		uploaded(fmt.Sprintf("%s-v%d", e.Slug, version))
		removeBox(t, onSecond("copier"))
	}
	hutchd := func(host, verb string) {
		t.Helper()
		if _, err := onHost(host, "systemctl "+verb+" hutchd"); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	t.Cleanup(func() {
		remote(t, "docker", "start", "rustfs")
		hutchd(host, "start")
	})
	for _, away := range []struct {
		name            string
		machine, bucket bool
		kill            bool
	}{
		{name: "machine-off", machine: true},
		{name: "bucket-stopped", bucket: true},
		{name: "lead-killed", machine: true, bucket: true, kill: true},
	} {
		var objects int
		waitFor(t, 2*time.Minute, "nothing running", func() bool {
			_, n, clean := state()
			objects = n
			return clean
		})
		running, asleep := onSecond("running"), onSecond("asleep")
		mustCall(t, api.BoxSleep, api.IDParams{ID: asleep}, nil)
		publish()
		uploaded(running, asleep)
		full, _, _ := state()
		if away.machine {
			hutchd(host, "stop")
		}
		if away.bucket {
			remote(t, "docker", "stop", "-t", "1", "rustfs")
		}
		var said []string
		gone := []string{running, asleep, fmt.Sprintf("%s-v%d", e.Slug, version-1)}
		for _, path := range []string{"/v1/boxes/" + running, "/v1/boxes/" + asleep, fmt.Sprintf("/v1/environments/%s/templates/%d", e.ID, version-1)} {
			var r struct{ Pending string }
			s.must("DELETE", path+"?force=true", nil, &r)
			said = append(said, r.Pending)
		}
		if away.kill {
			remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
			// The second machine stays off, so waitForDaemon would never end.
			waitFor(t, time.Minute, "the lead's return", func() bool { return s.v1("GET", "/v1/boxes", nil, nil) == nil })
		}
		listed := func() error {
			var boxes []api.Box
			mustCall(t, api.BoxList, struct{}{}, &boxes)
			for _, b := range boxes {
				if slices.ContainsFunc(gone, func(id string) bool { return strings.HasPrefix(b.ID, id) }) {
					return errorf("%s is listed after its delete was answered", b.ID)
				}
			}
			return nil
		}
		err := listed()
		for _, p := range said {
			if err == nil && (away.machine && !strings.Contains(p, "second is offline") || away.bucket && !strings.Contains(p, "the bucket still has")) {
				err = errorf("the answers say %q", said)
			}
		}
		j.report(t, away.name+"/answered", err)
		if away.bucket {
			remote(t, "docker", "start", "rustfs")
		}
		if away.machine {
			hutchd(host, "start")
		}
		back := time.Now()
		after, left, clean := state(gone...)
		for (!clean || left != objects) && time.Since(back) < 2*time.Minute {
			time.Sleep(2 * time.Second)
			after, left, clean = state(gone...)
		}
		t.Logf("%s, %s after it was back:\nfull: %s\nafter: %s", away.name, time.Since(back).Round(time.Second), full, after)
		if err = listed(); err == nil && (!clean || left != objects) {
			err = errorf("two minutes after everything was back, with %d objects before:\n%s", objects, after)
		}
		j.report(t, away.name+"/freed", err)
	}

	// An environment that's busy, with a version on the second machine, which is off.
	_, before, _ := state()
	busy := s.environment("away", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	busy.mustPublish("")
	uploaded(busy.Slug + "-v1")
	cleanupBox(t, "far-"+busy.Slug)
	s.must("POST", "/v1/boxes", map[string]any{"id": "far-" + busy.Slug, "environment": busy.ID, "worker": second.Name}, nil)
	removeBox(t, "far-"+busy.Slug)
	hutchd(host, "stop")
	working := s.work(busy, "build")
	time.Sleep(5 * time.Second)
	var r struct{ Pending string }
	err = s.v1("DELETE", "/v1/environments/"+busy.ID+"?force=true", nil, &r)
	t.Logf("deleted: %v, pending %q; the build: %v", err, r.Pending, <-working)
	if err == nil && !strings.Contains(r.Pending, "second is offline") {
		err = errorf("the answer says %q", r.Pending)
	}
	j.report(t, "environment/answered", err)
	hutchd(host, "start")
	if err = s.finishDelete(busy, true); err == nil {
		waitFor(t, 2*time.Minute, "the bucket as it was", func() bool { _, n, _ := state(); return n == before })
	}
	j.report(t, "environment/freed", err)
	j.finish(t)
}

// A lead whose database is from during two creates, as after a restore, loses the
// machine they were on: the box that was finished, and is in the bucket, comes back.
// It takes the second machine away, so it runs last.
func TestLostMachineOfCutOffCreates(t *testing.T) {
	_, second := connectSecond(t)
	host := os.Getenv("HUTCH_TEST_WORKER")
	s := startSuite(t)
	j := s.judge("lost")
	setConfig(t, "user", noAgents)
	e := s.environment("lost", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	e.mustPublish("")
	ended, half := "ended-"+s.nonce, "half-"+s.nonce
	for _, id := range []string{ended, half} {
		cleanupBox(t, id)
		s.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID, "worker": second.Name}, nil)
	}
	inBox(t, ended, "echo work > /workspace/work.txt && sync")
	mustCall(t, api.BoxSleep, api.IDParams{ID: ended}, nil)
	waitFor(t, 5*time.Minute, "the upload", func() bool { b, err := s.box(ended); return err == nil && b.Uploaded == b.Generation })
	if _, err := onHost(host, "systemctl stop hutchd"); err != nil {
		t.Fatal(err)
	}
	remote(t, "systemctl", "stop", "hutchd")
	remote(t, "sh", "-c", quoteRemote(python(fmt.Sprintf(`
import json, sqlite3
db = sqlite3.connect("/var/lib/hutch/state/hutch.db")
for box in (%q, %q):
    worker, created, env, uid = db.execute("SELECT worker_id, created, environment_id, uid FROM boxes JOIN box_meta ON box_id = id WHERE id = ?", (box,)).fetchone()
    db.execute("INSERT INTO intents (id, kind, target, worker_id, payload, created) VALUES (?, 'create', ?, ?, ?, ?)", ("create " + box, box, worker, json.dumps({"Environment": env, "UID": uid}), created))
db.commit()
`, ended, half))))
	remote(t, "systemctl", "start", "hutchd")
	remove := func() error { return s.v1("DELETE", "/v1/environments/"+e.ID+"?force=true", nil, nil) }
	refused := func(why string) error {
		if err := remove(); err == nil || !strings.Contains(err.Error(), why) {
			return errorf("the delete of its environment: %v", err)
		}
		return nil
	}
	waitFor(t, time.Minute, "the lead's return", func() bool { return s.v1("GET", "/v1/boxes", nil, nil) == nil })
	j.report(t, "machine-away", refused("--lost"))
	if _, err := s.cli("machine", "rm", second.Name, "--lost"); err != nil {
		t.Fatal(err)
	}
	j.report(t, "half-made", func() error {
		if b, err := s.box(half); err == nil {
			return errorf("it's there: %+v", b)
		}
		return nil
	}())
	j.report(t, "ended", func() error {
		if err := refused("remove its boxes first: " + ended); err != nil {
			return err
		}
		out, err := sh(ended, "cat /workspace/work.txt")
		if err == nil && out != "work" {
			err = errorf("it holds %q", out)
		}
		return err
	}())
	removeBox(t, ended)
	j.report(t, "environment", remove())
	j.finish(t)
}
