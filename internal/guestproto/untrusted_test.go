package guestproto

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/wire"
)

// hostileGuest answers each connection with answer, after the request.
func hostileGuest(t *testing.T, answer func(conn net.Conn)) *Client {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var req Request
				if _, err := ReadLine(conn); err != nil {
					return
				}
				io.WriteString(conn, "OK 1\n")
				if wire.Read(conn, &req) == nil {
					answer(conn)
				}
			}()
		}
	}()
	return &Client{Addr: ln.Addr().String(), Token: "tok"}
}

func TestStatusFromAGuestIsBounded(t *testing.T) {
	long := strings.Repeat("a", 1<<15)
	st := Status{Threads: make([]ThreadStatus, 1000), Ports: make([]ListenPort, 10000), Git: &GitStatus{Branch: "main\x1b]0;x\a\n" + long}}
	st.Threads[0] = ThreadStatus{Title: "a\x1b[2Jb\r\nc\u009bd", Name: long, Created: 1 << 60, LastOutput: -1 << 60, BellAt: 1 << 62}
	c := hostileGuest(t, func(conn net.Conn) { wire.Write(conn, Response{Type: RespStatus, Status: &st}) })
	got, err := c.Status(t.Context(), StatusParams{})
	if err != nil {
		t.Fatal(err)
	}
	th := got.Threads[0]
	if len(got.Threads) != maxThreads || len(got.Ports) != maxPorts || len(th.Name) != maxText || len(got.Git.Branch) != maxText {
		t.Fatalf("%d threads, %d ports, a name of %d and a branch of %d bytes were kept", len(got.Threads), len(got.Ports), len(th.Name), len(got.Git.Branch))
	}
	if th.Title != "a[2Jbcd" || strings.ContainsAny(got.Git.Branch, "\x1b\a\n") {
		t.Fatalf("control characters were kept: %q", th.Title)
	}
	// The machine sends all of its boxes' threads in one report: one time that
	// can't be encoded would stop it for every box.
	for _, sec := range []int64{th.Created, th.LastOutput, th.BellAt} {
		if _, err := json.Marshal(time.Unix(sec, 0)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnOversizedAnswerFromAGuestIsRefused(t *testing.T) {
	c := hostileGuest(t, func(conn net.Conn) {
		wire.Write(conn, Response{Type: RespStatus, Status: &Status{Threads: make([]ThreadStatus, 40000)}})
	})
	if _, err := c.Status(t.Context(), StatusParams{}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
}

func TestAGuestCannotMisplaceACommandsInput(t *testing.T) {
	for name, offsets := range map[string][]int64{"before the start": {-1}, "before what is kept": {0, 1 << 40, 0}} {
		t.Run(name, func(t *testing.T) {
			c := hostileGuest(t, func(conn net.Conn) {
				for _, o := range offsets {
					wire.Write(conn, Response{Type: RespOK, Offset: o})
				}
				time.Sleep(100 * time.Millisecond)
				wire.Write(conn, Response{Type: RespExit})
				io.Copy(io.Discard, conn)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			code, err := RunCommand(ctx, c.Dial, Exec{Argv: []string{"cat"}}, strings.NewReader(strings.Repeat("x", 1<<19)), io.Discard, io.Discard)
			if err != nil || code != 0 {
				t.Fatal(code, err)
			}
		})
	}
}

func TestAGuestsErrorCannotDriveATerminal(t *testing.T) {
	if got := (Response{Error: "no\x1b]52;c;aGk=\a such\u009b file"}).Err().Error(); got != "no]52;c;aGk= such file" {
		t.Fatalf("%q", got)
	}
}
