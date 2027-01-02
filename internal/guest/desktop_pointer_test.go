//go:build linux

package guest

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// fakeX says when a window is on its screen, and when it's gone with its connection.
func fakeX(t *testing.T) (socket string, said chan string) {
	said, socket = make(chan string, 100), filepath.Join(t.TempDir(), "X1")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	serve := func(c net.Conn) {
		defer c.Close()
		_, _ = io.ReadFull(c, make([]byte, 12))
		setup := make([]byte, 8+32+40+8+24)
		setup[0], setup[6] = 1, byte(len(setup)/4-2)
		setup[8+32+40], setup[8+32+40+2] = 32, 1 // a depth of 32, with one visual
		_, _ = c.Write(setup)
		mapped := false
		for head := make([]byte, 4); ; {
			if _, err := io.ReadFull(c, head); err != nil {
				break
			}
			body := make([]byte, 4*int(le.Uint16(head[2:]))-4)
			_, _ = io.ReadFull(c, body)
			const saver = 140
			switch head[0] {
			case 16, 38, 98, saver:
				event, reply := make([]byte, 32), make([]byte, 32)
				event[0], reply[0] = 34, 1
				if bytes.Contains(body, []byte("SAVER")) {
					reply[9] = saver
				}
				if head[0] == saver {
					out, _ := onDisplay("xprintidle")
					idle, _ := parseIdle(out)
					le.PutUint32(reply[16:], uint32(idle.Milliseconds()))
				}
				_, _ = c.Write(append(event, reply...))
			case 8:
				if !mapped {
					said <- "shown"
				}
				mapped = true
			}
		}
		said <- "gone"
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return socket, said
}

func TestThePointerShowsWhileAgentsAct(t *testing.T) {
	dir, input := fakeDesktop(t)
	socket, said := fakeX(t)
	go showPointer(dir, socket, 3*time.Second)
	expect := func(want string, from, within time.Duration) {
		t.Helper()
		start := time.Now()
		got := "nothing"
		select {
		case got = <-said:
		case <-time.After(within):
		}
		if took := time.Since(start); got != want || took < from {
			t.Fatalf("the pointer: %s after %s, want %s from %s", got, took, want, from)
		}
	}
	a, b := newAgent(t, dir), newAgent(t, dir)

	a.call("computer", click)
	expect("nothing", 0, time.Second) // nobody watches
	viewers.Add(1)
	defer viewers.Add(-1)
	expect("shown", 0, 2*time.Second)

	// It stays for the other agent's sake, through a long action, and not for a look.
	a.in.Close()
	b.send("slow", click)
	expect("nothing", 0, 5*time.Second)
	b.send("computer", `{}`) // ends the slow one
	b.answer(b.sent - 1)
	b.answer(b.sent)
	expect("gone", 2*time.Second, 5*time.Second)
	b.call("computer", `{}`)
	expect("nothing", 0, time.Second)

	b.call("computer", click)
	expect("shown", 0, 2*time.Second)
	time.Sleep(500 * time.Millisecond)
	touch(t, input, 0)
	expect("gone", 0, 2*time.Second)
	touch(t, input, personQuiet)
	expect("nothing", 0, time.Second)
}
