//go:build runtime && linux

package integration

// Moves and restores need a second machine and a bucket, which CI's runners
// don't have. Set up by hand: a lead with a bucket in a RustFS container named
// rustfs on it, one worker added to it, and HUTCH_TEST_MACHINES=2.

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestMachines(t *testing.T) {
	if os.Getenv("HUTCH_TEST_MACHINES") != "2" || os.Getenv("HUTCH_TEST_DISPOSABLE") != "1" {
		t.Skip("requires two disposable machines and a bucket")
	}
	var workers []api.Worker
	mustCall(t, api.WorkerList, struct{}{}, &workers)
	workers = slices.DeleteFunc(workers, func(w api.Worker) bool { return w.Gone })
	var boxes []api.Box
	mustCall(t, api.BoxList, struct{}{}, &boxes)
	i := slices.IndexFunc(workers, func(w api.Worker) bool { return !w.Lead })
	if len(workers) != 2 || i < 0 || len(boxes) != 0 {
		t.Fatalf("needs a lead with one worker and no boxes: %d machines, %d boxes", len(workers), len(boxes))
	}
	second := workers[i]
	s := startSuite(t)
	j := s.judge("machines")
	loginLayer(t)
	setConfig(t, "user", `agents = ["claude"]`)
	setConfig(t, "machine", "machine.overcommit = 4.0")
	w := s.publishedEnvironment("machines")

	wanted := []string{"template/v1", "fork-running/v1", "fork-asleep/v1", "bare-fork-running/v1", "bare-fork-asleep/v1"}
	var moved []made
	for n, y := range append(ways(), networkOnly()...) {
		if !slices.Contains(wanted, y.name) {
			continue
		}
		m, err := w.makeBox(y, n)
		if err != nil {
			j.report(t, y.name+"/create@made", err)
			continue
		}
		// Moved on the machine it was made on, the lead.
		_, err = s.cli("move", m.id, "--to", second.Name)
		j.report(t, y.name+"/move@move", err)
		if err != nil {
			removeBox(t, m.id)
			continue
		}
		mustCall(t, api.BoxWake, api.IDParams{ID: m.id}, nil)
		for prop, err := range w.check(m, "move") {
			j.report(t, y.name+"/"+prop+"@move", err)
		}
		mustCall(t, api.BoxSleep, api.IDParams{ID: m.id}, nil)
		moved = append(moved, m)
	}

	// HUTCH-324: a box woken, or deleted, while its move waits for the upload,
	// which a paused bucket holds up.
	bucket := func(verb string) { remote(t, "docker", verb, "rustfs") }
	during := func(name string, act func(id string) error, after func(id string) error) {
		id := name + "-" + s.nonce
		cleanupBox(t, id)
		s.must("POST", "/v1/boxes", map[string]any{"id": id, "image": w.image, "vcpus": 1, "mem_mib": 1024}, nil)
		inBox(t, id, "head -c 200M /dev/urandom > /workspace/large && sync")
		bucket("pause")
		paused := true
		defer func() {
			if paused {
				bucket("unpause")
			}
		}()
		done := goDo(func() error { _, err := s.cli("move", id, "--to", second.Name); return err })
		waitFor(t, 2*time.Minute, "the move to sleep "+id, func() bool {
			b, err := s.box(id)
			return err == nil && b.State.Sleeping()
		})
		acted := goDo(func() error { return act(id) })
		// A safe server may make the command wait for the move.
		var actErr error
		select {
		case actErr = <-acted:
		case <-time.After(20 * time.Second):
		}
		bucket("unpause")
		paused = false
		moveErr := <-done
		select {
		case err := <-acted:
			actErr = err
		default:
		}
		t.Logf("%s: the move ended with %v, the command with %v", name, moveErr, actErr)
		var err error
		if actErr == nil {
			err = after(id)
		}
		j.report(t, name+"/safe@move", err)
		removeBox(t, id)
	}
	during("wake-during-move", func(id string) error {
		_, err := sh(id, "echo new-work > /workspace/new && sync")
		return err
	}, func(id string) error {
		out, err := sh(id, "cat /workspace/new")
		if err == nil && out != "new-work" {
			err = errorf("work done during the move is %q", out)
		}
		return err
	})
	during("delete-during-move", func(id string) error {
		return s.v1("DELETE", "/v1/boxes/"+id+"?force=true", nil, nil)
	}, func(id string) error {
		time.Sleep(10 * time.Second)
		if b, err := s.box(id); err == nil {
			return errorf("the deleted box is back, %s on %s", b.State, b.Machine)
		}
		return nil
	})

	// Last, since it takes the second machine away: its boxes come back on the
	// lead from the bucket.
	waitFor(t, 5*time.Minute, "the moved boxes' uploads", func() bool {
		return !slices.ContainsFunc(moved, func(m made) bool {
			b, err := s.box(m.id)
			return err != nil || b.Uploaded != b.Generation
		})
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "ssh", second.SSH, "sudo", "systemctl", "stop", "hutchd").CombinedOutput(); err != nil {
		t.Fatalf("stop the second machine: %v: %s", err, out)
	}
	if _, err := s.cli("machine", "rm", second.Name, "--lost"); err != nil {
		t.Fatal(err)
	}
	for _, m := range moved {
		waitFor(t, 5*time.Minute, "restore of "+m.id, func() bool {
			b, err := s.box(m.id)
			return err == nil && b.Worker != second.ID
		})
		_, err := sh(m.id, "true")
		j.report(t, m.way+"/restore@restore", err)
		if err == nil {
			for prop, err := range w.check(m, "restore") {
				j.report(t, m.way+"/"+prop+"@restore", err)
			}
		}
		removeBox(t, m.id)
	}
	j.finish(t)
}
