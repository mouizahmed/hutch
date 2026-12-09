//go:build linux

package guest

import (
	"bytes"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/wire"
)

func TestRingBufferWrap(t *testing.T) {
	r := newRingBuffer(8)
	r.write([]byte("abcd"))
	if got := string(r.bytes()); got != "abcd" {
		t.Fatalf("got %q want abcd", got)
	}
	r.write([]byte("efghij"))
	if got := string(r.bytes()); got != "cdefghij" {
		t.Fatalf("got %q want cdefghij", got)
	}
	r.write([]byte("0123456789"))
	if got := string(r.bytes()); got != "23456789" {
		t.Fatalf("got %q want 23456789", got)
	}
}

func TestTermScannerBellAndOSCTitle(t *testing.T) {
	var sc termScanner
	// OSC 0 title terminated by BEL must set title and NOT trigger standalone bell.
	bell, title, hasTitle := sc.feed([]byte("\x1b]0;Claude Code\x07hello"))
	if bell || !hasTitle || title != "Claude Code" {
		t.Fatalf("osc title: bell=%v hasTitle=%v title=%q", bell, hasTitle, title)
	}
	// Standalone BEL triggers bell.
	bell, _, hasTitle = sc.feed([]byte("done\x07"))
	if !bell || hasTitle {
		t.Fatalf("standalone bell: bell=%v hasTitle=%v", bell, hasTitle)
	}
	// OSC 2 terminated by ST (ESC \).
	bell, title, hasTitle = sc.feed([]byte("\x1b]2;Working...\x1b\\"))
	if bell || !hasTitle || title != "Working..." {
		t.Fatalf("osc ST title: bell=%v hasTitle=%v title=%q", bell, hasTitle, title)
	}
}

func TestNativePTYManagerLifecycleAttachSendResumePersist(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "threads.json")
	m := newPTYManager(statePath)

	// 1. Start a persistent agent-style thread that echoes input and exits when input contains "bye".
	ts, err := m.handleOp(guestproto.ThreadOp{
		Op:       "new",
		Argv:     []string{"sh", "-c", `printf '\033]0;Test Agent\007READY\n'; while IFS= read -r line; do echo "GOT:$line"; case "$line" in *bye*) exit 0;; esac; done`},
		Agent:    "claude",
		Autonomy: "full",
		Prompt:   "hello world",
		Keep:     true,
		Rows:     24,
		Cols:     80,
	})
	if err != nil {
		t.Fatalf("newThread: %v", err)
	}
	if ts.N != 1 || ts.Agent != "claude" || ts.Dead {
		t.Fatalf("unexpected thread status: %+v", ts)
	}

	// Wait briefly for READY output to enter scrollback.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, _ := m.snapshot()
		if len(list) == 1 && list[0].Title == "Test Agent" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 2. Attach a client: must receive RespOK, scrollback replay ("READY"), and live output.
	c1, c2 := net.Pipe()
	attachDone := make(chan error, 1)
	go func() {
		attachDone <- m.attach(c2, guestproto.Attach{N: 1, Rows: 24, Cols: 80})
		c2.Close()
	}()

	var first guestproto.Response
	if err := wire.Read(c1, &first); err != nil || first.Type != guestproto.RespOK {
		t.Fatalf("expected RespOK, got %+v, %v", first, err)
	}

	// Verify visibility tracking: initially viewed by its 1 client.
	list, clients := m.snapshot()
	if clients != 1 || len(list) != 1 || !list[0].Viewed {
		t.Fatalf("unexpected viewer state: clients=%d list=%+v", clients, list)
	}
	// A client in an unfocused window still counts, but doesn't view it.
	if err := wire.Write(c1, guestproto.Input{Type: guestproto.InputVisibility, Visibility: guestproto.HiddenAway}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l, _ := m.snapshot(); !l[0].Viewed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if l, c := m.snapshot(); l[0].Viewed || c != 1 {
		t.Fatalf("expected an unviewed thread with 1 client after HiddenAway, got viewed=%v clients=%d", l[0].Viewed, c)
	}

	// 3. Send input via thread send op ("bye") -> should echo and exit cleanly with RespExit.
	if _, err := m.handleOp(guestproto.ThreadOp{Op: "send", N: 1, Message: "bye"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	var out bytes.Buffer
	var gotExit bool
	c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var resp guestproto.Response
		if err := wire.Read(c1, &resp); err != nil {
			t.Fatalf("read after send: %v (output so far: %q)", err, out.String())
		}
		if resp.Type == guestproto.RespStdout {
			out.Write(resp.Data)
		}
		if resp.Type == guestproto.RespExit {
			gotExit = true
			if resp.ExitCode != 0 {
				t.Fatalf("expected exit code 0, got %d", resp.ExitCode)
			}
			break
		}
	}
	c1.Close()
	<-attachDone
	if !gotExit || !strings.Contains(out.String(), "READY") || !strings.Contains(out.String(), "bye") {
		t.Fatalf("missing expected output/exit: gotExit=%v out=%q", gotExit, out.String())
	}

	// 4. Thread stays kept as dead (agent thread), can be renamed and resumed!
	renamed, err := m.handleOp(guestproto.ThreadOp{Op: "rename", N: 1, Name: "custom title"})
	if err != nil || renamed.Name != "custom title" || !renamed.Dead {
		t.Fatalf("rename: %+v, %v", renamed, err)
	}
	resumed, err := m.handleOp(guestproto.ThreadOp{Op: "resume", N: 1, Argv: []string{"sh", "-c", "sleep 5"}})
	if err != nil || resumed.Dead || resumed.Name != "custom title" {
		t.Fatalf("resume: %+v, %v", resumed, err)
	}

	// 5. Cold-boot restore recovers persisted agent thread as dead with preserved last index.
	m2 := newPTYManager(statePath)
	m2.restoreFromDisk()
	restored, _ := m2.snapshot()
	if len(restored) != 1 || restored[0].N != 1 || !restored[0].Dead || restored[0].Name != "custom title" {
		t.Fatalf("restoreFromDisk: %+v", restored)
	}

	// Cleanup running thread.
	if _, err := m.handleOp(guestproto.ThreadOp{Op: "rm", N: 1}); err != nil {
		t.Fatalf("rm: %v", err)
	}
	if after, _ := m.snapshot(); len(after) != 0 {
		t.Fatalf("expected 0 threads after rm, got %+v", after)
	}
}
