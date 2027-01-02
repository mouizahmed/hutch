//go:build linux

package agent

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/worker"
)

// A box idle for an hour, with a 3 minute idle timeout: keep-awake holds it,
// and its idle time counts from the end of that.
func TestKeptAwakeBoxDoesntSleep(t *testing.T) {
	for _, c := range []struct {
		name   string
		until  time.Duration // from now
		sleeps bool
	}{
		{"never kept awake", -365 * 24 * time.Hour, true},
		{"until turned off", time.Until(api.KeptUntilOff), false},
		{"for another hour", time.Hour, false},
		{"ended a minute ago", -time.Minute, false},
		{"ended longer ago than its idle timeout", -4 * time.Minute, true},
	} {
		w, b := runningBox(t, 0, time.Hour)
		if err := w.SetAwakeUntil(b.ID, time.Now().Add(c.until)); err != nil {
			t.Fatal(err)
		}
		// As a hutchd that started since reads it.
		boxes, err := w.List()
		if err != nil {
			t.Fatal(err)
		}
		m := newMonitor(w, &uploader{})
		m.activity(boxes[0], time.Now()).sleepAfter = time.Time{}
		if _, idle := m.checkBox(t.Context(), boxes[0]); idle != c.sleeps {
			t.Errorf("%s: sleeps %t, want %t", c.name, idle, c.sleeps)
		}
	}
}

// A kept-awake box is put to sleep only when there's no other. The VMs here
// can't be saved, so each attempt is logged and the box stays.
func TestKeptAwakeBoxSleepsLast(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	attempt := regexp.MustCompile(`memory: sleep (\w+):`)
	for _, c := range []struct {
		boxes []string
		want  string
	}{
		{[]string{"kept", "idle", "busy"}, "idle busy"},
		{[]string{"kept", "idle"}, "idle kept"},
		{[]string{"kept"}, "kept"},
	} {
		w := &worker.Worker{Root: t.TempDir()}
		m := newMonitor(w, &uploader{})
		m.settings.Store(&api.WorkerSettingsParams{Overcommit: 2})
		var boxes []*worker.Box
		for _, id := range c.boxes {
			vm := exec.Command("sh", "-c", "sleep 60; :", "vm", "--id", id)
			if err := vm.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { vm.Process.Kill(); vm.Wait() })
			b := &worker.Box{ID: id, State: worker.Running, PID: vm.Process.Pid}
			if id == "kept" {
				b.AwakeUntil = time.Now().Add(time.Hour)
			}
			record, _ := json.Marshal(b)
			os.MkdirAll(filepath.Join(w.Root, "boxes", id), 0o755)
			if err := os.WriteFile(filepath.Join(w.Root, "boxes", id, "box.json"), record, 0o600); err != nil {
				t.Fatal(err)
			}
			// Linux shows a program's arguments a moment after it has started.
			for !w.Alive(b) {
				time.Sleep(time.Millisecond)
			}
			m.seen[id] = &boxActivity{lastActive: time.Now().Add(-time.Hour), working: id == "busy"}
			boxes = append(boxes, b)
		}
		out.Reset()
		m.relieve(t.Context(), boxes, &api.Report{})
		var tried []string
		for _, a := range attempt.FindAllStringSubmatch(out.String(), -1) {
			tried = append(tried, a[1])
		}
		if got := strings.Join(tried, " "); got != c.want {
			t.Errorf("%v: tried to sleep %q, want %q\n%s", c.boxes, got, c.want, out.String())
		}
	}
}
