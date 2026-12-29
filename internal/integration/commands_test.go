//go:build runtime && linux

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// count prints 1 to 8, a second apart, leaves a file when it gets there and
// exits 7: what a command that was interrupted anywhere doesn't do.
const count = `for i in 1 2 3 4 5 6 7 8; do echo -n $i; sleep 1; done; touch /tmp/counted-"$1"; exit 7`

type ran struct {
	code   int
	stdout string
	err    error
}

// start runs a command in a box as `hutch exec` does, without waiting for it.
func start(t *testing.T, id string, out io.Writer, script string, args ...string) <-chan ran {
	t.Helper()
	done := make(chan ran, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
		if err != nil {
			done <- ran{err: err}
			return
		}
		defer sess.Close()
		var buf bytes.Buffer
		if out == nil {
			out = &buf
		}
		var errout bytes.Buffer
		code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: id, Argv: append([]string{"bash", "-c", script, "bash"}, args...)}, out, &errout)
		done <- ran{code, buf.String(), err}
	}()
	return done
}

func counted(t *testing.T, what string, r ran) {
	t.Helper()
	if r.err != nil || r.code != 7 || r.stdout != "12345678" {
		t.Errorf("%s: code=%d stdout=%q err=%v, want exit 7 after 12345678", what, r.code, r.stdout, r.err)
	}
}

func detach(t *testing.T, id, script string, args ...string) api.Command {
	t.Helper()
	var c api.Command
	mustCall(t, api.BoxExecDetach, api.DetachParams{ExecParams: api.ExecParams{ID: id, Argv: append([]string{"bash", "-c", script, "bash"}, args...)}}, &c)
	return c
}

func ended(t *testing.T, c api.Command) api.Command {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		var now api.Command
		mustV1(t, "GET", "/v1/boxes/"+c.Box+"/commands/"+c.ID, nil, &now)
		if now.Status != api.CommandRunning {
			return now
		}
		if time.Now().After(deadline) {
			t.Fatalf("command %s still runs: %+v", c.ID, now)
		}
	}
}

// A command belongs to its box, not to a connection (HUTCH-340): a save, a fork
// or a sleep leaves it running, and its caller gets all its output, once and in
// order, and its exit code.
func TestCommands(t *testing.T) {
	disposableRuntime(t)
	id := fmt.Sprintf("commands-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, nil)
	save := func() {
		t.Helper()
		remote(t, "hutchd", "box", "checkpoint", id)
	}
	t.Run("checkpoint", func(t *testing.T) {
		done := start(t, id, nil, count, "checkpoint")
		c := detach(t, id, count, "detached")
		for range 3 {
			time.Sleep(time.Second)
			save()
		}
		counted(t, "attached", <-done)
		if got := ended(t, c); got.Status != api.CommandExited || got.ExitCode != 7 || got.Stdout != "12345678" {
			t.Errorf("detached: %+v", got)
		}
	})

	t.Run("large output", func(t *testing.T) {
		inBox(t, id, "head -c 104857600 /dev/urandom > /tmp/big")
		want := inBox(t, id, "sha256sum /tmp/big | cut -c1-64")
		sum := sha256.New()
		// Paced, so that the saves land while it prints, and not over before the last.
		done := start(t, id, sum, `for i in $(seq 0 99); do dd if=/tmp/big bs=1M skip=$i count=1 status=none; sleep 0.1
until [ $i -lt 99 ] || [ -e /tmp/saved ]; do sleep 0.1; done; done`)
		for range 3 {
			time.Sleep(2 * time.Second)
			save()
		}
		inBox(t, id, "touch /tmp/saved")
		r := <-done
		if got := fmt.Sprintf("%x", sum.Sum(nil)); r.err != nil || r.code != 0 || got != want {
			t.Fatalf("code=%d err=%v sha256 %s, want %s", r.code, r.err, got, want)
		}
	})

	t.Run("fork", func(t *testing.T) {
		copyID := id + "-copy"
		cleanupRuntimeBox(t, copyID)
		done := start(t, id, nil, count, "fork")
		time.Sleep(3 * time.Second)
		save() // as `hutch fork` does of a running box
		mustCall(t, api.BoxFork, api.ForkParams{Source: id, ID: copyID, Credentials: []string{"*"}}, nil)
		counted(t, "original", <-done)
		// In the copy it runs on without a caller.
		if got := inBox(t, copyID, `i=0; until test -e /tmp/counted-fork; do i=$((i+1)); test $i -lt 20 || break; sleep 1; done; test -e /tmp/counted-fork && echo yes || echo no`); got != "yes" {
			t.Error("the command didn't run on in the copy")
		}
	})

	t.Run("sleep and wake", func(t *testing.T) {
		done := start(t, id, nil, count, "sleep")
		c := detach(t, id, count, "sleep-detached")
		time.Sleep(3 * time.Second)
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		time.Sleep(5 * time.Second)
		var asleep api.Command
		mustV1(t, "GET", "/v1/boxes/"+id+"/commands/"+c.ID, nil, &asleep)
		select {
		case r := <-done:
			t.Fatalf("its caller heard from it while the box slept: %+v", r)
		default:
		}
		mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
		counted(t, "attached", <-done)
		if got := ended(t, c); got.Status != api.CommandExited || got.ExitCode != 7 || got.Stdout != "12345678" {
			t.Errorf("detached: asleep %+v, then %+v", asleep, got)
		}
	})

	t.Run("caller goes away", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
			if err != nil {
				return
			}
			defer sess.Close()
			rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: id, Argv: []string{"sleep", "601"}}, io.Discard, io.Discard)
		}()
		time.Sleep(2 * time.Second)
		save()
		time.Sleep(2 * time.Second)
		if inBox(t, id, "pgrep -cf '[s]leep 601'") != "1" {
			t.Fatal("the save ended the command")
		}
		cancel()
		<-gone
		inBox(t, id, "i=0; while pgrep -f '[s]leep 601' >/dev/null; do i=$((i+1)); test $i -lt 50 || exit 1; sleep 0.1; done")
	})

	t.Run("terminal", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var thread api.Thread
		mustV1(t, "POST", "/v1/boxes/"+id+"/threads", api.ThreadParams{Cmd: "bash", Rows: 40, Cols: 120}, &thread)
		sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		conn, err := rpc.OpenStream(ctx, sess, api.BoxAttach, api.AttachParams{ID: id, N: thread.N, Rows: 40, Cols: 120})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(time.Minute))
		var screen strings.Builder
		until := func(want string) {
			t.Helper()
			for !strings.Contains(screen.String(), want) {
				var r guestproto.Response
				if err := wire.Read(conn, &r); err != nil || r.Type == guestproto.RespError {
					t.Fatalf("waiting for %q: %v %s; screen %q", want, err, r.Error, screen.String())
				}
				screen.Write(r.Data)
			}
		}
		typed := func(line string) {
			t.Helper()
			if err := wire.Write(conn, guestproto.Input{Type: guestproto.InputStdin, Data: []byte(line + "\r")}); err != nil {
				t.Fatal(err)
			}
		}
		typed("echo one-$((1+1))")
		until("one-2")
		screen.Reset()
		save()
		// Firecracker ends the connection, and the machine attaches again, which
		// redraws the screen; gVisor's lasts.
		if os.Getenv("HUTCH_TEST_BACKEND") == "firecracker" {
			until("\x1bc")
			until("one-2")
		}
		typed("echo two-$((2+2))")
		until("two-4")
	})

	t.Run("hutchd restart", func(t *testing.T) {
		// The caller's connection is hutchd itself: it hears at once, and the
		// command, which nothing can take up any more, is ended.
		done := start(t, id, nil, "exec sleep 602")
		time.Sleep(2 * time.Second)
		remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
		select {
		case r := <-done:
			if r.err == nil {
				t.Errorf("the caller of a restarted hutchd got %+v", r)
			}
		case <-time.After(30 * time.Second):
			t.Error("the caller of a restarted hutchd still waits")
		}
		daemonReady(t)
		running := func() bool { return inBox(t, id, "pgrep -cf '[s]leep 602' || true") != "0" }
		if !running() {
			t.Error("the command ended with the connection, before anything could take it up")
		}
		for deadline := time.Now().Add(90 * time.Second); running(); time.Sleep(2 * time.Second) {
			if time.Now().After(deadline) {
				t.Fatal("the command nothing can take up still runs")
			}
		}
	})

	t.Run("what it started ends with it", func(t *testing.T) {
		// Agents give the commands they run a session of their own.
		var got struct {
			TimedOut bool `json:"timed_out"`
		}
		mustV1(t, "POST", "/v1/boxes/"+id+"/exec", map[string]any{"command": "( setsid sleep 604 & ); setsid sleep 605 & wait", "timeout": 3}, &got)
		if !got.TimedOut {
			t.Error("the command didn't reach its time limit")
		}
		if n := inBox(t, id, "pgrep -cf '[s]leep 605' || true"); n != "0" {
			t.Error("a command started by the one that was killed still runs")
		}
		if n := inBox(t, id, "pgrep -cf '[s]leep 604' || true"); n != "1" {
			t.Error("a server that had left the command was killed with it")
		}
		inBox(t, id, "pkill -f '[s]leep 604'")
	})

	t.Run("cold boot", func(t *testing.T) {
		c := detach(t, id, "sleep 603")
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		mustV1(t, "POST", "/v1/boxes/"+id+"/resize", map[string]int{"mem_mib": 1100}, nil)
		mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
		if got := ended(t, c); got.Status != api.CommandFailed || !strings.Contains(got.Error, "the command is gone") {
			t.Errorf("after a cold boot: %+v", got)
		}
	})
}
