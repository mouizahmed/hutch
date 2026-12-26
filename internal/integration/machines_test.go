//go:build runtime && linux

package integration

// Moves and restores need a second machine and a bucket, which CI's runners
// don't have. Run on a fresh lead with a RustFS container named rustfs on it,
// with HUTCH_TEST_WORKER the SSH target, from the lead, of a second machine,
// HUTCH_TEST_ADDRESS the address that one dials the lead at, and
// HUTCH_TEST_BUCKET the bucket as JSON. The test connects both.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

// connectSecond connects the bucket and the second machine to the lead.
func connectSecond(t *testing.T) (lead, second api.Worker) {
	t.Helper()
	host := os.Getenv("HUTCH_TEST_WORKER")
	if host == "" || os.Getenv("HUTCH_TEST_DISPOSABLE") != "1" {
		t.Skip("requires a second disposable machine and a bucket")
	}
	if err := emptyAtStart(); err != nil {
		t.Fatal(err)
	}
	var init api.ServerInitParams
	init.Passphrase = "suite-recovery-passphrase"
	var cfg bucket.Config
	if err := json.Unmarshal([]byte(os.Getenv("HUTCH_TEST_BUCKET")), &cfg); err != nil {
		t.Fatalf("HUTCH_TEST_BUCKET: %v", err)
	}
	init.Bucket = cfg
	// The bucket and the second machine stay: a lead keeps them, so this
	// machine is only good for tests that use them.
	setConfig(t, "machine", "machine.address = \""+os.Getenv("HUTCH_TEST_ADDRESS")+"\"")
	restartDaemon(t)
	var have api.BucketInfo
	mustCall(t, api.BucketGet, struct{}{}, &have)
	if have.Name == "" {
		mustCall(t, api.ServerInit, init, nil)
	}
	return addSecond(t)
}

// addSecond adds the second machine to the lead unless it's there.
func addSecond(t *testing.T) (lead, second api.Worker) {
	t.Helper()
	present := func(w api.Worker) bool { return w.Name == "second" && !w.Gone }
	var connected []api.Worker
	mustCall(t, api.WorkerList, struct{}{}, &connected)
	if !slices.ContainsFunc(connected, present) {
		files := os.Getenv("HUTCH_TEST_FILES")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, filepath.Join(files, "hutch"), "machine", "add", os.Getenv("HUTCH_TEST_WORKER"), "--name", "second", "--yes",
			"--hutchd", filepath.Join(files, "hutchd"), "--images", files).CombinedOutput()
		if err != nil {
			t.Fatalf("add the second machine: %v: %s", err, out)
		}
	}
	var workers []api.Worker
	mustCall(t, api.WorkerList, struct{}{}, &workers)
	i := slices.IndexFunc(workers, present)
	if i < 0 {
		t.Fatalf("the second machine isn't there: %+v", workers)
	}
	return workers[slices.IndexFunc(workers, func(w api.Worker) bool { return w.Lead })], workers[i]
}

func TestMachines(t *testing.T) {
	onLead, second := connectSecond(t)
	host, lead := os.Getenv("HUTCH_TEST_WORKER"), onLead.Name
	s := startSuite(t)
	j := s.judge("machines")
	loginLayer(t)
	setConfig(t, "user", noAgents)
	// Everything is made on the lead; the second machine takes it by a move.
	placing := func(on bool) {
		s.must("POST", "/v1/workers/"+second.ID+"/"+map[bool]string{true: "undrain", false: "drain"}[on], nil, nil)
	}
	placing(false)
	t.Cleanup(func() {
		_ = s.v1("POST", "/v1/workers/"+second.ID+"/undrain", nil, nil)
	})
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
		placing(true)
		_, err = s.cli("move", m.id, "--to", second.Name)
		j.report(t, y.name+"/move@move", err)
		if err != nil {
			removeBox(t, m.id)
			continue
		}
		// A box that was awake is woken by its move.
		s.must("POST", "/v1/boxes/"+m.id+"/wake", nil, nil)
		for prop, err := range w.check(m, "move") {
			j.report(t, y.name+"/"+prop+"@move", err)
		}
		mustCall(t, api.BoxSleep, api.IDParams{ID: m.id}, nil)
		placing(false)
		moved = append(moved, m)
	}

	// HUTCH-324: a box woken, or deleted, while its move waits for the upload,
	// which a paused bucket holds up.
	placing(true)
	bucket := func(verb string) { remote(t, "docker", verb, "rustfs") }
	during := func(name string, act func(id string) error, after func(id string) error) {
		id := name + "-" + s.nonce
		cleanupBox(t, id)
		s.must("POST", "/v1/boxes", map[string]any{"id": id, "image": w.image, "vcpus": 1, "mem_mib": 1024, "worker": lead}, nil)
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
		var moveErr, err error
		select {
		case moveErr = <-done:
		case <-time.After(2 * time.Minute):
			err = errorf("the move still runs 2 minutes after the command and the bucket's return")
			var operations []api.Operation
			s.must("GET", "/v1/operations", nil, &operations)
			for _, o := range operations {
				if o.Box == id {
					s.must("POST", "/v1/operations/"+o.ID+"/cancel", nil, nil)
				}
			}
			moveErr = <-done
		}
		select {
		case err := <-acted:
			actErr = err
		default:
		}
		t.Logf("%s: the move ended with %v, the command with %v", name, moveErr, actErr)
		if err == nil && actErr == nil {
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

	// A move paired with every operation, on one box, both ways round.
	s.second = host
	placing(true)
	o := s.overlapping("moving")
	o.home, o.worker = lead, second.Name
	var pairs []pairing
	for _, p := range pairings(append(slices.Clone(overlapOps), moveOp)) {
		if p.ops[0].name == "move" || p.ops[1].name == "move" {
			pairs = append(pairs, p)
		}
	}
	oj := s.judge("overlap-moves")
	o.judgePairs(oj, shardOf(t, oj, pairs, func(p pairing) string { return p.name }), 1)
	oj.finish(t)
	s.second = ""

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
	if out, err := exec.CommandContext(ctx, "ssh", host, "sudo", "systemctl", "stop", "hutchd").CombinedOutput(); err != nil {
		t.Fatalf("stop the second machine: %v: %s", err, out)
	}
	if _, err := s.cli("machine", "rm", second.Name, "--lost"); err != nil {
		t.Fatal(err)
	}
	for _, m := range moved {
		// The lead restores a lost machine's box when it is next used.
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
