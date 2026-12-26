//go:build linux

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What a power cut must not undo or halve is on disk in this order. strace says
// so: the test runs itself under it.
func TestSyncOrder(t *testing.T) {
	if root := os.Getenv("HUTCH_SYNC_ROOT"); root != "" {
		w := &Worker{Root: root, fake: &cutRuntime{}}
		mark := func(s string) { os.Open(filepath.Join(root, "mark-"+s)) }
		do := func(name string, f func() error) {
			mark(name)
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		b := &Box{ID: "b", State: Asleep, Generation: 2}
		for _, gen := range []int{1, 2} {
			if err := os.MkdirAll(w.genDir("b", gen), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(w.genDir("b", gen), "mem"), []byte("m"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		do("record", func() error { return w.save(b) })
		if err := w.markUnsynced(w.genDir("b", 2)); err != nil {
			t.Fatal(err)
		}
		do("settle", func() error { w.Settle(); return nil })
		do("rename", func() error { _, err := w.Rename("b", "v", nil, false, nil); return err })
		do("remove", func() error { return w.Remove("v") })
		mark("end")
		return
	}
	skip := t.Skipf
	if os.Getenv("CI") != "" {
		skip = t.Fatalf
	}
	if _, err := exec.LookPath("strace"); err != nil {
		skip("needs strace")
	}
	root := t.TempDir()
	log := filepath.Join(root, "strace")
	cmd := exec.Command("strace", "-f", "-y", "-qq", "-e", "trace=fsync,openat,rename,renameat,renameat2,unlink,unlinkat", "-o", log, os.Args[0], "-test.run=^TestSyncOrder$")
	cmd.Env = append(os.Environ(), "HUTCH_SYNC_ROOT="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(strings.ToLower(string(out)), "ptrace") {
			skip("strace isn't allowed: %s", out)
		}
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	_, calls, _ := strings.Cut(string(data), "/mark-")
	steps := map[string]string{}
	for step := range strings.SplitSeq(calls, "/mark-") {
		name, rest, _ := strings.Cut(step, `"`)
		steps[name] = strings.ReplaceAll(rest, root, "")
	}
	for name, order := range map[string][]string{
		"record": {`fsync\(\d+</boxes/b/box.json.tmp>`, `rename.*box.json.tmp"`, `fsync\(\d+</boxes/b>`},
		"settle": {`fsync\(\d+</boxes/b/snapshots/2/mem>`, `unlink.*/2/unsynced"`, `fsync\(\d+</boxes/b/snapshots/2>`, `unlink.*"1"|unlink.*snapshots/1"`},
		"rename": {`fsync\(\d+</boxes/b/snapshots/2/mem>`, `fsync\(\d+</boxes/b/box.json.renamed.tmp>`, `rename.*"/boxes/v"`, `fsync\(\d+</boxes>`},
		"remove": {`rename.*"/boxes/v"`, `fsync\(\d+</boxes>`, `unlink.*mem"`},
	} {
		if !regexp.MustCompile(`(?s)` + strings.Join(order, ".*")).MatchString(steps[name]) {
			t.Errorf("%s: want %q in this order, got\n%s", name, order, steps[name])
		}
	}
}
