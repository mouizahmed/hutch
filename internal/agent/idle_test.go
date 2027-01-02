//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/worker"
)

// Typing in a waiting agent's terminal echoes, and that echo isn't the agent
// working; output once you've stopped typing is.
func TestTypingIsNotWorking(t *testing.T) {
	m := newMonitor(nil, nil)
	now := time.Unix(1_800_000_000, 0)
	a := &boxActivity{since: now.Add(-time.Minute)}
	state := func(output, input time.Time) api.ThreadStatus {
		st := guestproto.Status{Threads: []guestproto.ThreadStatus{{N: 1, Agent: "claude", LastOutput: output.Unix(), LastInput: input.Unix()}}}
		return m.threadStates(a, st, now)[0].State
	}
	if s := state(now.Add(-time.Second), now.Add(-time.Second)); s != api.ThreadWaiting {
		t.Errorf("echo of typing: %s, want waiting", s)
	}
	if s := state(now.Add(-time.Second), now.Add(-10*time.Second)); s != api.ThreadWorking {
		t.Errorf("output after typing stopped: %s, want working", s)
	}
	if s := state(now.Add(-time.Second), time.Unix(0, 0)); s != api.ThreadWorking {
		t.Errorf("output with no typing: %s, want working", s)
	}
}

func runningBox(t *testing.T, pid int, active time.Duration, status ...guestproto.Status) (*worker.Worker, *worker.Box) {
	t.Helper()
	// Short: a socket's path has a limit.
	root, err := os.MkdirTemp("", "hi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	w := &worker.Worker{Root: root}
	b := &worker.Box{ID: "b", State: worker.Running, PID: pid, VCPUs: 1, Started: time.Now().Add(-2 * time.Hour).UnixNano(),
		Idle: worker.Idle{Timeout: 3 * time.Minute, CPUThreshold: 1}}
	record, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(root, "jail", "firecracker", worker.JailID(b.ID), "root", "v.sock")
	last := time.Now().Add(-active)
	if err := errors.Join(os.MkdirAll(filepath.Join(root, "boxes", b.ID), 0o755), os.MkdirAll(filepath.Dir(sock), 0o755),
		os.WriteFile(filepath.Join(root, "boxes", b.ID, "box.json"), record, 0o644),
		os.WriteFile(filepath.Join(root, "boxes", b.ID, "activity"), nil, 0o600),
		os.Chtimes(filepath.Join(root, "boxes", b.ID, "activity"), last, last)); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var req guestproto.Request
				if _, err := guestproto.ReadLine(c); err != nil {
					return
				}
				io.WriteString(c, "OK 1\n")
				if wire.Read(c, &req) != nil {
					return
				}
				st := guestproto.Status{}
				if len(status) > 0 {
					st, status = status[0], status[min(1, len(status)-1):]
				}
				wire.Write(c, guestproto.Response{Type: guestproto.RespStatus, Status: &st})
			}()
		}
	}()
	return w, b
}

func TestIdleTimeSurvivesARestart(t *testing.T) {
	w, b := runningBox(t, 0, time.Hour)
	m := newMonitor(w, &uploader{})
	if _, idle := m.checkBox(t.Context(), b); idle {
		t.Fatal("slept at the first check, before it can tell whether the box is busy")
	}
	m.seen[b.ID].sleepAfter = time.Now()
	if _, idle := m.checkBox(t.Context(), b); !idle {
		t.Fatal("a box idle for an hour is awake after its first checks")
	}
}

func TestAnOpenDesktopIsActivityOnlyWhenUsed(t *testing.T) {
	untouched, used := time.Hour, time.Second
	for _, c := range []struct {
		name             string
		port             int            // forwarded, 0 for none
		input            *time.Duration // since the last, nil without a desktop
		sleeps, attached bool
		inUse            bool
	}{
		{"an untouched desktop", guestproto.DesktopPort, &untouched, true, false, true},
		{"a desktop in use", guestproto.DesktopPort, &used, false, true, true},
		{"input with no viewer, an agent's", 0, &used, false, false, true},
		{"another port of a box with a desktop", 3000, &untouched, false, true, false},
		{"port 6080 of a box without one", guestproto.DesktopPort, nil, false, true, false},
	} {
		w, b := runningBox(t, 0, time.Hour, guestproto.Status{InputIdle: c.input})
		m := newMonitor(w, &uploader{})
		m.activity(b, time.Now()).sleepAfter = time.Time{}
		if c.port != 0 {
			m.dial(dialKey(b.ID, c.port), 1)
		}
		r, idle := m.checkBox(t.Context(), b)
		if idle != c.sleeps {
			t.Errorf("%s: sleeps %t, want %t", c.name, idle, c.sleeps)
		}
		if r.DesktopInUse != c.inUse {
			t.Errorf("%s: desktop in use %t, want %t", c.name, r.DesktopInUse, c.inUse)
		}
		if got := m.seen[b.ID].attached; got != c.attached {
			t.Errorf("%s: attached %t, want %t", c.name, got, c.attached)
		}
	}
}

func TestTheDesktopsOwnCPUIsNotActivity(t *testing.T) {
	for _, c := range []struct {
		name          string
		program       string
		before, after time.Duration // what the desktop says it has used
		sleeps        bool
	}{
		{"only the desktop is busy", "while :; do :; done", 0, time.Hour, true},
		{"a program is busy beside it", "while :; do :; done", time.Hour, time.Hour, false},
		{"a restarted desktop", "exec sleep 60", time.Hour, 0, true},
	} {
		cmd := exec.Command("sh", "-c", c.program)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		w, b := runningBox(t, cmd.Process.Pid, time.Hour, guestproto.Status{DesktopCPU: c.before}, guestproto.Status{DesktopCPU: c.after})
		m := newMonitor(w, &uploader{})
		m.checkBox(t.Context(), b)
		m.seen[b.ID].sleepAfter = time.Now()
		time.Sleep(time.Second)
		if _, idle := m.checkBox(t.Context(), b); idle != c.sleeps {
			t.Errorf("%s: sleeps %t, want %t", c.name, idle, c.sleeps)
		}
	}
}

// A box being put to sleep, say, runs and says nothing: not that it has no threads.
func TestABoxThatDoesntAnswerIsReportedAsThat(t *testing.T) {
	w, b := runningBox(t, 0, time.Hour)
	m := newMonitor(w, &uploader{})
	if r, _ := m.checkBox(t.Context(), b); r.NoAnswer {
		t.Error("a box that answered is reported as one that didn't")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, idle := m.checkBox(ctx, b); !r.NoAnswer || idle {
		t.Errorf("no answer: %t, idle: %t", r.NoAnswer, idle)
	}
}

// Busy without any output, which only its CPU use shows.
func TestBusyBoxStaysAwakeAfterARestart(t *testing.T) {
	cmd := exec.Command("sh", "-c", "while :; do :; done")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	w, b := runningBox(t, cmd.Process.Pid, time.Hour)
	m := newMonitor(w, &uploader{})
	m.checkBox(t.Context(), b)
	m.seen[b.ID].sleepAfter = time.Now()
	time.Sleep(time.Second)
	if _, idle := m.checkBox(t.Context(), b); idle {
		t.Fatal("slept a box that uses its CPU")
	}
	if fi, err := os.Stat(m.activityPath(b.ID)); err != nil || time.Since(fi.ModTime()) > time.Minute {
		t.Fatalf("its activity wasn't saved: %v, %v", fi.ModTime(), err)
	}
}

func TestSavedActivity(t *testing.T) {
	const ago = 10 * time.Minute
	for _, c := range []struct {
		name  string
		saved time.Duration // before now
		since time.Duration // the box's start, before now
		want  time.Duration
	}{
		// What came after the last save isn't known: as late as it can have been.
		{"saved before the restart", ago, time.Hour, ago - activityStep},
		{"saved just now", time.Second, time.Hour, 0},
		{"from before the box's last start", ago, time.Minute, 0},
		{"from a clock since set back", -ago, time.Hour, 0},
	} {
		w, b := runningBox(t, 0, c.saved)
		now := time.Now()
		b.Started = now.Add(-c.since).UnixNano()
		a := newMonitor(w, &uploader{}).activity(b, now)
		if got := now.Sub(a.lastActive); got < c.want-time.Second || got > c.want+time.Second {
			t.Errorf("%s: active %v ago, want %v", c.name, got, c.want)
		}
	}

	// It's written once a minute at most, however long the box is active.
	w, b := runningBox(t, 0, 0)
	m := newMonitor(w, &uploader{})
	start := time.Now()
	a, writes, last := m.activity(b, start), 0, time.Time{}
	for i := range 600 {
		a.lastActive = start.Add(time.Duration(i) * time.Second)
		m.saveActivity(b, a)
		fi, err := os.Stat(m.activityPath(b.ID))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.ModTime().Equal(last) {
			writes, last = writes+1, fi.ModTime()
		}
		if behind := a.lastActive.Sub(last); behind > activityStep {
			t.Fatalf("saved activity is %v behind", behind)
		}
	}
	if writes > 11 {
		t.Errorf("%d writes in ten minutes", writes)
	}
}

// A machine carries a quiet connection to a box's guest without taking it for use of the box.
func TestQuietGuestConnections(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		w, b := runningBox(t, 0, time.Hour)
		m := newMonitor(w, &uploader{})
		m.activity(b, time.Now()).sleepAfter = time.Time{}
		ours, theirs := net.Pipe()
		go streamHandlers(w, m)[api.BoxGuest](t.Context(), json.RawMessage(fmt.Sprintf(`{"id":"b","quiet":%t}`, quiet)), theirs)
		if err := wire.Write(ours, guestproto.Request{Type: guestproto.TypeStatus}); err != nil {
			t.Fatal(err)
		}
		var r guestproto.Response
		if err := wire.Read(ours, &r); err != nil {
			t.Fatal(err)
		}
		if _, idle := m.checkBox(t.Context(), b); idle != quiet {
			t.Errorf("quiet %t: sleeps %t", quiet, idle)
		}
		ours.Close()
	}
}
