package server

import (
	"encoding/binary"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/budget"
)

// What a create, a save, a wake and a copy cost the lead's database. Commits and
// bytes are read off its WAL; strace says what was synced, so the test runs
// itself under it.
func TestCostBudgets(t *testing.T) {
	if os.Getenv("HUTCH_BUDGET_CHILD") != "" {
		v := newRepoVM(t)
		call := adminAPI(t, v.s)
		for _, op := range []struct {
			name, path, body string
			status           int
		}{
			{"create", "/v1/boxes", `{"id":"a"}`, http.StatusCreated},
			{"save", "/v1/boxes/a/sleep", "", http.StatusOK},
			{"wake", "/v1/boxes/a/wake", "", http.StatusOK},
			{"copy", "/v1/boxes/a/fork", `{"name":"b"}`, http.StatusCreated},
		} {
			// An empty WAL then holds only this operation's writes.
			if _, err := v.s.store.writeDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				t.Fatal(err)
			}
			os.Open(filepath.Join(v.s.cfg.Dir, "mark-"+op.name))
			call("POST", op.path, op.body, op.status)
			v.s.ops.running.Wait()
			v.s.selectionPushes.Wait()
			os.Open(filepath.Join(v.s.cfg.Dir, "mark-end"))
			wal, err := os.ReadFile(v.s.store.path + "-wal")
			if err != nil {
				t.Fatal(err)
			}
			commits := 0
			// After the WAL's header, a header and a page each; the one that
			// commits gives the database's size.
			for at := 32; at < len(wal); at += 24 + int(binary.BigEndian.Uint32(wal[8:])) {
				if binary.BigEndian.Uint32(wal[at+4:]) != 0 {
					commits++
				}
			}
			budget.Check(t, op.name+"_commits", commits)
			budget.Check(t, op.name+"_db_bytes", len(wal))
		}
		return
	}
	skip := t.Skipf
	if os.Getenv("CI") != "" {
		skip = t.Fatalf
	}
	if _, err := exec.LookPath("strace"); err != nil {
		skip("needs strace")
	}
	log := filepath.Join(t.TempDir(), "strace")
	cmd := exec.Command("strace", "-f", "-y", "-qq", "-e", "trace=fsync,fdatasync,openat", "-o", log, os.Args[0], "-test.run=^TestCostBudgets$", "-test.v")
	cmd.Env = append(os.Environ(), "HUTCH_BUDGET_CHILD=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		if strings.Contains(strings.ToLower(string(out)), "ptrace") {
			skip("strace isn't allowed")
		}
		// Over a budget there; the syncs are still counted.
		t.Error(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	syncs, at, dir := map[string]int{}, "end", ""
	for line := range strings.Lines(string(data)) {
		if before, mark, ok := strings.Cut(line, "/mark-"); ok {
			_, dir, _ = strings.Cut(before, `"`)
			at, _, _ = strings.Cut(mark, `"`)
		} else if at != "end" && strings.Contains(line, "sync(") && strings.Contains(line, "<"+dir+"/") {
			syncs[at]++
		}
	}
	for _, op := range []string{"create", "save", "wake", "copy"} {
		budget.Check(t, op+"_syncs", syncs[op])
	}
}
