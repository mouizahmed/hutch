//go:build runtime && linux

package integration

// A machine removed while it's in use, and a lead restored from a backup: every box
// is there after it, as it was last. They need two machines and a bucket
// (machines_test.go).

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const olderDB = "/var/tmp/hutch-older.db"

// backUp keeps a copy of the lead's database, taken as soon as kind has begun on box if
// they're given, that claims a term of its own as a restored one does.
func (s *suite) backUp(box, kind string) error {
	_, err := onHost(s.hosts()[0], "rm -f "+olderDB+"; "+python(fmt.Sprintf(`
import sqlite3, time
db, end = sqlite3.connect("/var/lib/hutch/state/hutch.db"), time.time() + 50
while %[1]q and not db.execute("SELECT 1 FROM intents WHERE target = ? AND kind = ?", (%[1]q, %[2]q)).fetchone():
    if time.time() > end: raise SystemExit("it never began")
    time.sleep(0.01)
older = sqlite3.connect(%[3]q)
db.backup(older)
older.execute("UPDATE link SET term = 0")
older.commit()
`, box, kind, olderDB)))
	return err
}

// goBack has the lead killed, and started again on that copy.
func (s *suite) goBack() error {
	_, err := onHost(s.hosts()[0], killHutchd+"; systemctl stop hutchd; rm -f /var/lib/hutch/state/hutch.db*; install -m 600 "+olderDB+" /var/lib/hutch/state/hutch.db; sync; systemctl start hutchd")
	return err
}

// holds is that box can be used and has text as its work.
func holds(box, text string) error {
	out, err := sh(box, "cat ~/work.txt")
	if err == nil && out != text {
		err = errorf("%s holds %q, not %q", box, out, text)
	}
	return err
}

func TestRestoredLead(t *testing.T) {
	lead, second := connectSecond(t)
	s := startSuite(t)
	s.second = os.Getenv("HUTCH_TEST_WORKER")
	j := s.judge("restored")
	setConfig(t, "user", noAgents)
	work := func(id, text string) { inBox(t, id, "echo "+text+" > ~/work.txt && sync") }
	stored := func(id string) {
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		waitFor(t, 5*time.Minute, "the upload of "+id, func() bool { b, err := s.box(id); return err == nil && b.Uploaded == b.Generation })
	}
	box := func(name string) (string, map[string]any) {
		id := name + "-" + s.nonce
		cleanupBox(t, id)
		return id, map[string]any{"id": id, "image": "base", "vcpus": 1, "mem_mib": 1024, "worker": lead.Name}
	}
	move := func(id, to string) {
		if _, err := s.cli("move", id, "--to", to); err != nil {
			t.Fatal(err)
		}
	}
	during := func(id, kind string, do func()) {
		copied := goDo(func() error { return s.backUp(id, kind) })
		time.Sleep(time.Second)
		do()
		if err := <-copied; err != nil {
			t.Fatal(err)
		}
	}
	back := func() {
		if err := s.goBack(); err != nil {
			t.Fatal(err)
		}
		waitForDaemon(t)
	}
	// The box is on machine as text says, and moves on: the bucket has it too.
	kept := func(id, text, machine, other string) error {
		b, err := s.box(id)
		if err != nil {
			return err
		} else if b.Machine != machine {
			return errorf("%s is on %q, not %s", id, b.Machine, machine)
		} else if err := holds(id, text); err != nil {
			return err
		}
		if _, err := s.cli("move", id, "--to", other); err != nil {
			return err
		}
		return holds(id, text)
	}

	unused, params := box("unused")
	s.must("POST", "/v1/boxes", params, nil)
	work(unused, "one")
	stored(unused)
	during(unused, "move", func() { move(unused, second.Name) })
	back()
	j.report(t, "move-ended", kept(unused, "one", second.Name, lead.Name))

	used, params := box("used")
	s.must("POST", "/v1/boxes", params, nil)
	work(used, "one")
	stored(used)
	during(used, "move", func() { move(used, second.Name) })
	work(used, "two")
	back()
	j.report(t, "move-used", kept(used, "two", second.Name, lead.Name))

	made, params := box("made")
	during(made, "create", func() { s.must("POST", "/v1/boxes", params, nil) })
	work(made, "one")
	move(made, second.Name)
	work(made, "two")
	stored(made)
	back()
	j.report(t, "create-moved", kept(made, "two", second.Name, lead.Name))

	// The machine it moved to is lost with the lead's record of the move.
	lost, params := box("lost")
	s.must("POST", "/v1/boxes", params, nil)
	work(lost, "one")
	if err := s.backUp("", ""); err != nil {
		t.Fatal(err)
	}
	move(lost, second.Name)
	work(lost, "two")
	stored(lost)
	if _, err := onHost(s.second, "systemctl stop hutchd"); err != nil {
		t.Fatal(err)
	}
	if err := s.goBack(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the lead's return", func() bool { _, err := s.box(lost); return err == nil })
	j.report(t, "moved-and-lost", holds(lost, "two"))
	if _, err := onHost(s.second, "systemctl start hutchd"); err != nil {
		t.Fatal(err)
	}
	waitForDaemon(t)
	j.report(t, "moved-and-lost/returned", func() error {
		cleanupBox(t, lost+"-returned")
		if err := holds(lost, "two"); err != nil {
			return err
		}
		return holds(lost+"-returned", "two")
	}())
	j.finish(t)
}

// Boxes are copied, made and moved to a machine while it's being removed.
func TestRemoveABusyMachine(t *testing.T) {
	lead, second := connectSecond(t)
	s := startSuite(t)
	s.second = os.Getenv("HUTCH_TEST_WORKER")
	j := s.judge("busy-machine")
	setConfig(t, "user", noAgents)
	defer addSecond(t)
	names := map[string]string{}
	for _, n := range []string{"first", "source", "copy", "new", "arriving"} {
		names[n] = n + "-" + s.nonce
		cleanupBox(t, names[n])
	}
	create := func(n, on string) error {
		return s.v1("POST", "/v1/boxes", map[string]any{"id": names[n], "image": "base", "vcpus": 1, "mem_mib": 1024, "worker": on}, nil)
	}
	for n, on := range map[string]string{"first": second.Name, "source": second.Name, "arriving": lead.Name} {
		if err := create(n, on); err != nil {
			t.Fatal(err)
		}
		inBox(t, names[n], "echo "+n+" > ~/work.txt && head -c 100M /dev/urandom > ~/large && sha256sum ~/large > ~/sum && sync")
	}
	arriving := goDo(func() error { _, err := s.cli("move", names["arriving"], "--to", second.Name); return err })
	waitFor(t, time.Minute, "the move", func() bool { b, err := s.box(names["arriving"]); return err == nil && b.State.Sleeping() })
	created := goDo(func() error { return create("new", second.Name) })
	time.Sleep(time.Second)
	removed := goDo(func() error { out, err := s.cli("machine", "rm", second.Name); t.Log(out); return err })
	time.Sleep(time.Second)
	copied := s.v1("POST", "/v1/boxes/"+names["source"]+"/fork", map[string]any{"name": names["copy"]}, nil)
	j.report(t, "copy", copied)
	j.report(t, "create", <-created)
	// One that hadn't begun to arrive stays where it was.
	t.Logf("the move to it: %v", <-arriving)
	j.report(t, "removed", <-removed)
	for n, id := range names {
		text := map[string]string{"copy": "source"}[n]
		if text == "" {
			text = n
		}
		b, err := s.box(id)
		if err == nil && n == "new" {
			_, err = sh(id, "true")
		} else if err == nil {
			if err = holds(id, text); err == nil {
				_, err = sh(id, "sha256sum -c ~/sum")
			}
		}
		t.Logf("%s: %s on %q", id, b.State, b.Machine)
		j.report(t, "box/"+n, err)
	}
	left, err := onHost(s.second, "ls "+boxesDir)
	if err == nil && left != "" {
		err = errorf("the machine still has %s", left)
	}
	j.report(t, "left", err)
	j.finish(t)
}
