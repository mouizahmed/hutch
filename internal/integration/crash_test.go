//go:build runtime && linux

package integration

// Crash points: hutchd is killed at a chosen step, restarted by systemd, and
// there must then be the finished result or nothing, with the name free. A
// point is the first system call that touches a path, which strace injects
// SIGKILL into, so no product code is needed.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const boxesDir = "/var/lib/hutch/boxes/"

// killAt runs op with hutchd set to die at its first call on path, and says when
// op never got there. strace leaves what hutchd execs alone: traced, runsc fails.
func killAt(t *testing.T, path string, op func() error) error {
	t.Helper()
	pid := remote(t, "systemctl", "show", "--property=MainPID", "--value", "hutchd")
	unit := fmt.Sprintf("hutch-suite-strace-%d", time.Now().UnixNano())
	calls := "openat,mkdirat,renameat,renameat2,unlinkat"
	remote(t, "systemd-run", "--unit", unit, "--collect", "strace", "-f", "-qq", "--detach-on=execve", "-o", "/tmp/"+unit, "-p", pid, "-P", path,
		"-e", "trace="+calls, "-e", "inject="+calls+":signal=SIGKILL")
	// Work under way may reach path, and kill it, as soon as strace is attached.
	remote(t, "sh", "-c", quoteRemote("for i in $(seq 100); do [ -d /proc/"+pid+" ] || exit 0; grep -q '^TracerPid:\\s*[1-9]' /proc/"+pid+"/status && exit 0; sleep 0.1; done; exit 1"))
	err := op()
	// hutchd is gone: systemd starts another, which strace doesn't follow.
	remote(t, "sh", "-c", quoteRemote("systemctl stop "+unit+" 2>/dev/null || true"))
	waitForDaemon(t)
	if now := remote(t, "systemctl", "show", "--property=MainPID", "--value", "hutchd"); now == pid {
		return errorf("the crash point %s was never reached (the operation ended with %v)", path, err)
	}
	// The restarted lead takes in what its machine reports.
	time.Sleep(8 * time.Second)
	return nil
}

func TestCrashPoints(t *testing.T) {
	s := newSuite(t)
	j := s.judge("crash")
	setConfig(t, "user", `agents = ["claude"]`)
	remote(t, "sh", "-c", quoteRemote("command -v strace || DEBIAN_FRONTEND=noninteractive apt-get install -y -qq strace"))
	e := s.environment("crash", map[string]string{
		"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n",
		// Without its caller a command still has a minute, which a long script
		// outlasts.
		"on-create.sh": "case $(hostname) in *-on-create-*) sleep 90;; *) sleep 1;; esac; echo ran >> \"$HOME/oncreate.log\"\n",
	})
	e.secret(".env.local", "KEEP=1\n")
	e.mustPublish("")
	source := "crash-src-" + s.nonce
	cleanupBox(t, source)
	s.must("POST", "/v1/boxes", map[string]any{"id": source, "environment": e.ID}, nil)

	saysCutOff := func(b api.Box) bool {
		return slices.ContainsFunc(b.Warnings, func(w string) bool { return strings.Contains(w, "on-create.sh") })
	}
	// whole is whether the box that is listed is a finished one, or says that
	// its on-create.sh isn't.
	whole := func(box string, onCreate bool) error {
		b, err := s.box(box)
		if err != nil {
			return err
		}
		if b.Creating != "" {
			return errorf("still listed as being created: %q", b.Creating)
		}
		if b.Environment != e.ID || b.Branch != "hutch/"+box {
			return errorf("kept without its environment or branch: environment %q, branch %q", b.Environment, b.Branch)
		}
		script := `cd /workspace; [ "$(git branch --show-current)" = "hutch/` + box + `" ] || echo "on branch $(git branch --show-current)"; [ -e .env.local ] || echo "no secret file"`
		if onCreate && !saysCutOff(b) {
			script += `; [ "$(tail -n 1 "$HOME/oncreate.log")" = ran ] && [ "$(wc -l < "$HOME/oncreate.log")" -ge 2 ] || echo "on-create.sh didn't finish, and no warning says so"`
		}
		out, err := sh(box, script)
		if err == nil && out != "" {
			err = errorf("listed as ready, but: %s", out)
		}
		return err
	}
	listed := func(box string) bool {
		var boxes []api.Box
		mustCall(t, api.BoxList, struct{}{}, &boxes)
		return slices.ContainsFunc(boxes, func(b api.Box) bool { return b.ID == box })
	}
	// finishedOrNothing: what is there is whole, or nothing is and the name can
	// be used.
	finishedOrNothing := func(box string, onCreate bool, again func() error) error {
		if listed(box) {
			return whole(box, onCreate)
		}
		if err := again(); err != nil {
			return errorf("nothing is listed, but the name isn't free: %v", err)
		}
		return whole(box, onCreate)
	}
	making := func(box string, body map[string]any, path string) func() error {
		return func() error {
			body[map[bool]string{true: "name", false: "id"}[strings.HasSuffix(path, "/fork")]] = box
			return s.v1("POST", path, body, nil)
		}
	}
	// killWhen runs op and kills hutchd as soon as reached says so.
	killWhen := func(reached func(), op func() error) {
		done := goDo(op)
		reached()
		remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
		<-done
		waitForDaemon(t)
		time.Sleep(8 * time.Second)
	}
	// boxAt waits for box to be listed with this much of its create left.
	boxAt := func(box string, creating ...string) {
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
			if b, err := s.box(box); err == nil && slices.Contains(creating, b.Creating) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s was never being created (%v)", box, creating)
			}
		}
	}
	for _, c := range []struct{ op, path string }{{"create", "/v1/boxes"}, {"copy", "/v1/boxes/" + source + "/fork"}} {
		for _, p := range []struct{ step, file string }{
			{"dir-made", "/rootfs.ext4"},      // the box's folder is there, nothing in it
			{"not-recorded", "/box.json.tmp"}, // started, and not yet saved
			{"saved", ""},                     // saved by its machine
			{"setting-up", ""},                // the lead's record made, and being set up
			{"on-create", ""},                 // set up, and on-create.sh running
		} {
			if c.op == "copy" && p.step == "on-create" {
				continue // a copy runs no script
			}
			box := fmt.Sprintf("crash-%s-%s-%s", c.op, p.step, s.nonce)
			cleanupBox(t, box)
			body := map[string]any{}
			if c.op == "create" {
				body["environment"] = e.ID
			}
			create := making(box, body, c.path)
			switch p.step {
			case "dir-made", "not-recorded":
				if err := killAt(t, boxesDir+box+p.file, create); err != nil {
					t.Error(err)
					continue
				}
			case "saved":
				killWhen(func() {
					remote(t, "sh", "-c", quoteRemote("for i in $(seq 5000); do [ -e "+boxesDir+box+"/box.json ] && exit 0; sleep 0.01; done; exit 1"))
				}, create)
			case "setting-up":
				killWhen(func() { boxAt(box, api.CreatingSetup, api.CreatingOnCreate, "") }, create)
			case "on-create":
				killWhen(func() { boxAt(box, api.CreatingOnCreate) }, create)
				j.report(t, c.op+"/"+p.step, func() error {
					b, err := s.box(box)
					if err != nil {
						return errorf("a box that was set up is gone: %v", err)
					}
					if b.Creating != "" || !saysCutOff(b) {
						return errorf("creating %q, warnings %q", b.Creating, b.Warnings)
					}
					return whole(box, false)
				}())
				removeBox(t, box)
				continue
			}
			// A box listed as still being set up is neither.
			j.report(t, c.op+"/"+p.step, finishedOrNothing(box, c.op == "create", create))
			removeBox(t, box)
		}
	}

	// Saving a snapshot and deleting it: there's the whole of it, or nothing.
	for _, p := range []struct{ step, file string }{
		{"dir-made", "/rootfs.ext4"},
		{"copied", "/snapshots/1/rootfs.ext4"},
		{"not-recorded", "/box.json.tmp"},
		{"saved", ""},
		{"delete", ""},
	} {
		name := fmt.Sprintf("crash-snapshot-%s-%s", p.step, s.nonce)
		cleanupSnapshot(t, s, name)
		save := func() error {
			return s.v1("POST", "/v1/snapshots", map[string]any{"box": source, "name": name}, nil)
		}
		remove := func() error { return s.v1("DELETE", "/v1/snapshots/"+name, nil, nil) }
		switch p.step {
		case "saved":
			killWhen(func() {
				remote(t, "sh", "-c", quoteRemote("for i in $(seq 5000); do [ -e "+boxesDir+name+"/box.json ] && exit 0; sleep 0.01; done; exit 1"))
			}, save)
		case "delete":
			if err := save(); err != nil {
				t.Fatal(err)
			}
			if err := killAt(t, boxesDir+name, remove); err != nil {
				t.Error(err)
				continue
			}
		default:
			if err := killAt(t, boxesDir+name+p.file, save); err != nil {
				t.Error(err)
				continue
			}
		}
		j.report(t, "snapshot/"+p.step, func() error {
			box := name + "-box"
			cleanupBox(t, box)
			defer removeBox(t, box)
			status, _, err := s.request("GET", "/v1/snapshots/"+name, nil)
			if err != nil {
				return err
			}
			if status == 404 {
				if left, err := s.traces(name); err != nil || left != "" {
					return errorf("it isn't listed, and its machine has %s %v", left, err)
				}
				if err := save(); err != nil {
					return errorf("it isn't listed, and its name isn't free: %v", err)
				}
			}
			if err := s.v1("POST", "/v1/boxes", map[string]any{"id": box, "from": name}, nil); err != nil {
				return errorf("listed, and no box starts from it: %v", err)
			}
			if err := whole(box, false); err != nil {
				return err
			}
			return remove()
		}())
	}

	// Sleeping: with the save's memory written and not its disk; written and the VM still there;
	// and the VM stopped, not yet recorded. Memory must be as it was last left,
	// and the box usable (HUTCH-375).
	sleeper := "crash-sleep-" + s.nonce
	cleanupBox(t, sleeper)
	s.must("POST", "/v1/boxes", map[string]any{"id": sleeper, "environment": e.ID}, nil)
	// The last thing a sleep removes of a VM, and what a sandbox's saves next.
	stopped := "/console.in"
	if os.Getenv("HUTCH_TEST_BACKEND") == "gvisor" {
		stopped = "/box.json.tmp"
	}
	for i, p := range []struct{ step, file string }{{"saving", "/snapshots/.%d.tmp/rootfs.ext4"}, {"committed", "/stopped"}, {"not-recorded", stopped}} {
		mark := fmt.Sprint(i + 1)
		// /dev/shm is memory: only a save of it brings it through a sleep.
		if _, err := sh(sleeper, "echo "+mark+" > /dev/shm/mark"); err != nil {
			t.Fatal(err)
		}
		file := p.file
		if strings.Contains(file, "%d") {
			var record struct{ Generation int }
			if err := json.Unmarshal([]byte(remote(t, "cat", boxesDir+sleeper+"/box.json")), &record); err != nil {
				t.Fatal(err)
			}
			file = fmt.Sprintf(file, record.Generation+1)
		}
		sleep := func() error { return s.v1("POST", "/v1/boxes/"+sleeper+"/sleep", nil, nil) }
		if err := killAt(t, boxesDir+sleeper+file, sleep); err != nil {
			t.Error(err)
			continue
		}
		j.report(t, "sleep/"+p.step, func() error {
			for range 2 {
				if err := s.v1("POST", "/v1/boxes/"+sleeper+"/wake", nil, nil); err != nil {
					return errorf("it doesn't wake: %v", err)
				}
				out, err := sh(sleeper, "cat /dev/shm/mark")
				if err != nil || out != mark {
					return errorf("its memory holds %q, not %q: %v", out, mark, err)
				}
				if err := sleep(); err != nil {
					return errorf("it doesn't sleep again: %v", err)
				}
			}
			return s.v1("POST", "/v1/boxes/"+sleeper+"/wake", nil, nil)
		}())
	}

	// Resizing a sleeping box: killed as its new size is about to be recorded,
	// then done again.
	s.must("POST", "/v1/boxes/"+sleeper+"/sleep", nil, nil)
	resize := func() error { _, err := s.cli("resize", sleeper, "--cpu", "2"); return err }
	if err := killAt(t, boxesDir+sleeper+"/box.json.tmp", resize); err != nil {
		t.Error(err)
	} else {
		j.report(t, "resize/not-recorded", func() error {
			if err := resize(); err != nil {
				return errorf("it can't be resized again: %v", err)
			}
			if err := s.v1("POST", "/v1/boxes/"+sleeper+"/wake", nil, nil); err != nil {
				return errorf("it doesn't wake: %v", err)
			}
			return whole(sleeper, false)
		}())
	}
	removeBox(t, sleeper)

	// Publishing version 2: as its box is saved and about to be tried, as it's about
	// to be renamed, and renamed, before the lead records it.
	for n, p := range []struct{ step, path string }{{"tried", "-template/snapshots/1/rootfs.ext4"}, {"before-rename", "-v2"}, {"renamed", "-v2/box.json.renamed"}} {
		t.Run("publish-"+p.step, func(t *testing.T) {
			defer s.under(t)()
			env := s.environment(fmt.Sprintf("publish%d", n), map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
			env.mustPublish("")
			if _, err := s.cli("template", "build", "--env", env.Slug); err != nil {
				t.Fatal(err)
			}
			version := env.Slug + "-v2"
			publish := func() error { _, err := s.cli("template", "publish", "--env", env.Slug); return err }
			if err := killAt(t, boxesDir+env.Slug+p.path, publish); err != nil {
				t.Fatal(err)
			}
			err := func() error {
				var detail struct {
					Templates []api.Template `json:"templates"`
				}
				s.must("GET", "/v1/environments/"+env.ID, nil, &detail)
				if len(detail.Templates) < 2 {
					if listed(version) {
						return errorf("there is no version 2, but box %s was left", version)
					}
					if err := publish(); err != nil {
						return errorf("nothing was published, and publishing again fails: %v", err)
					}
				}
				box := env.Slug + "-after"
				cleanupBox(t, box)
				return s.v1("POST", "/v1/boxes", map[string]any{"id": box, "environment": env.ID}, nil)
			}()
			if left := remote(t, "ls", boxesDir); err == nil && strings.Contains(left, "-try-") {
				err = errorf("a trial is left: %s", left)
			}
			j.report(t, "publish/"+p.step, err)
		})
	}
	// A version whose save is damaged as it's written: no box can start from it.
	t.Run("publish-broken", func(t *testing.T) {
		defer s.under(t)()
		env := s.environment("broken", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
		env.mustPublish("")
		if _, err := s.cli("template", "build", "--env", env.Slug); err != nil {
			t.Fatal(err)
		}
		saved := boxesDir + env.Slug + "-template/snapshots/1"
		remote(t, "systemd-run", "--collect", "sh", "-c", quoteRemote("until [ -e "+saved+" ]; do :; done; find "+saved+" -type f ! -name rootfs.ext4 -size +4k -exec truncate -s 4096 {} +"))
		out, err := s.cli("template", "publish", "--env", env.Slug)
		t.Logf("publishing a damaged save: %v: %s", err, tail(out))
		j.report(t, "publish/broken", func() error {
			if err == nil || !strings.Contains(out, "doesn't start") {
				return errorf("it was published, or failed for another reason: %v: %s", err, tail(out))
			}
			if left := remote(t, "ls", boxesDir); !strings.Contains(left, env.Slug+"-template") || strings.Contains(left, env.Slug+"-v2") || strings.Contains(left, "-try-") {
				return errorf("its machine has %s", left)
			}
			box := env.Slug + "-after"
			cleanupBox(t, box)
			if err := s.v1("POST", "/v1/boxes", map[string]any{"id": box, "environment": env.ID}, nil); err != nil {
				return errorf("no box starts from the version in use: %v", err)
			}
			if _, err := s.cli("template", "publish", "--env", env.Slug); err != nil {
				return errorf("publishing again fails: %v", err)
			}
			return nil
		}())
	})
	// Deleting: killed once its VM is stopped, as its folder is about to go.
	box := "crash-delete-" + s.nonce
	cleanupBox(t, box)
	create := making(box, map[string]any{"environment": e.ID}, "/v1/boxes")
	if err := create(); err != nil {
		t.Fatal(err)
	}
	remove := func() error { return s.v1("DELETE", "/v1/boxes/"+box+"?force=true", nil, nil) }
	if err := killAt(t, boxesDir+box, remove); err != nil {
		t.Fatal(err)
	}
	err := func() error {
		if listed(box) {
			// Still there is nothing done, if it works and can be removed.
			if err := whole(box, false); err != nil {
				return errorf("a half-deleted box is listed: %v", err)
			}
			if err := remove(); err != nil {
				return errorf("the box can't be removed: %v", err)
			}
		}
		if err := create(); err != nil {
			return errorf("the name isn't free: %v", err)
		}
		return nil
	}()
	j.report(t, "delete/folder-going", err)
	j.finish(t)
}

func goDo(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

func waitFor(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't happen within %s", what, limit)
		}
		time.Sleep(time.Second)
	}
}
