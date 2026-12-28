//go:build runtime && linux

package integration

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// TestSnapshots saves a box running, asleep, and asleep with only its disk, changes
// it, and deletes it. Boxes from each have what it held then, and the environment's
// secret files as they are now. The disk-only box is copied directly too.
func TestSnapshots(t *testing.T) {
	s := newSuite(t)
	j := s.judge("snapshots")
	setConfig(t, "user", noAgents)
	e := s.environment("saved", map[string]string{"hutch.toml": oneRepoSize})
	e.secret(".env.local", "old\n")
	e.secret("gone.key", "old\n")
	e.mustPublish("")
	image := remote(t, "sh", "-c", quoteRemote("ls /var/lib/hutch/images | grep '^"+e.Slug+"-'"))

	const holds = `echo "$(cat "$HOME/work") $(cat /dev/shm/work 2>/dev/null) $(awk '/MemTotal/{print ($2>1200000)}' /proc/meminfo)"`
	boxes := map[string]map[string]any{
		"environment": {"environment": e.ID},
		"none":        {"image": image, "vcpus": 1, "mem_mib": 1024},
	}
	for kind, body := range boxes {
		src := "saved-src-" + kind + "-" + s.nonce
		cleanupBox(t, src)
		body["id"] = src
		s.must("POST", "/v1/boxes", body, nil)
		write := func(what string) { inBox(t, src, `echo "$1" > "$HOME/work"; echo "$1" > /dev/shm/work`, what) }
		save := func(how string) string {
			name := "saved-" + how + "-" + kind + "-" + s.nonce
			cleanupSnapshot(t, s, name)
			s.must("POST", "/v1/snapshots", map[string]any{"box": src, "name": name}, nil)
			return name
		}
		want := map[string]string{}
		write("running")
		want[save("running")] = "running running 0"
		write("asleep")
		s.must("POST", "/v1/boxes/"+src+"/sleep", nil, nil)
		want[save("asleep")] = "asleep asleep 0"
		s.must("POST", "/v1/boxes/"+src+"/resize", map[string]any{"mem_mib": 1536}, nil)
		want[save("disk")] = "asleep 1"

		// Upload completion updates the source record independently of the fork.
		if os.Getenv("HUTCH_TEST_BUCKET") != "" {
			waitFor(t, 5*time.Minute, "the upload of "+src, func() bool {
				b, err := s.box(src)
				return err == nil && b.Uploaded == b.Generation
			})
		}
		record := remote(t, "cat", boxesDir+src+"/box.json")
		copied := "saved-copy-" + kind + "-" + s.nonce
		cleanupBox(t, copied)
		err := s.v1("POST", "/v1/boxes/"+src+"/fork", map[string]any{"name": copied}, nil)
		if err == nil {
			var got string
			if got, err = sh(copied, holds); err == nil && strings.Join(strings.Fields(got), " ") != "asleep 1" {
				err = errorf("a copy of a box with only its disk holds %q", got)
			}
			if now := remote(t, "cat", boxesDir+src+"/box.json"); err == nil && now != record {
				err = errorf("copying the box changed it from %s to %s", record, now)
			}
		}
		j.report(t, kind+"/copy-of-disk", err)

		if kind == "environment" {
			e.secret(".env.local", "new\n")
			s.must("DELETE", "/v1/environments/"+e.ID+"/secrets/file?path=gone.key", nil, nil)
		}
		write("later")
		removeBox(t, src)
		n := 0
		for name, held := range want {
			n++
			box := fmt.Sprintf("saved-box%d-%s-%s", n, kind, s.nonce)
			cleanupBox(t, box)
			j.report(t, kind+"/"+strings.Split(name, "-")[1], func() error {
				if err := s.v1("POST", "/v1/boxes", map[string]any{"id": box, "from": name}, nil); err != nil {
					return err
				}
				got, err := sh(box, holds)
				if err != nil || strings.Join(strings.Fields(got), " ") != held {
					return errorf("a box from it holds %q, not %q: %v", got, held, err)
				}
				if kind != "environment" {
					return nil
				}
				got, err = sh(box, `cd /workspace; echo "$(cat .env.local) $(ls gone.key 2>/dev/null) $(git branch --show-current)"`)
				if err != nil || strings.Join(strings.Fields(got), " ") != "new hutch/"+box {
					return errorf("its secret files and branch are %q: %v", got, err)
				}
				return nil
			}())
			removeBox(t, box)
			j.report(t, kind+"/"+strings.Split(name, "-")[1]+"-deleted", func() error {
				if err := s.v1("DELETE", "/v1/snapshots/"+name, nil, nil); err != nil {
					return err
				}
				if left, err := s.traces(name); err != nil || left != "" {
					return errorf("deleting it left %s %v", left, err)
				}
				return nil
			}())
		}
		var all []api.Snapshot
		s.must("GET", "/v1/snapshots", nil, &all)
		if len(all) != 0 {
			t.Errorf("snapshots are left: %+v", all)
		}
	}
	j.finish(t)
}
