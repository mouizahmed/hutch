//go:build linux

package guest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/wire"
)

// cut ends a connection once it has read, or written, so many bytes: what is
// still buffered is lost, as a save's reset of vsock loses it.
type cut struct {
	net.Conn
	read, write int
}

func (c *cut) Read(p []byte) (int, error) {
	if c.read == 0 {
		c.Conn.Close()
		return 0, io.ErrUnexpectedEOF
	}
	if c.read > 0 && len(p) > c.read {
		p = p[:c.read]
	}
	n, err := c.Conn.Read(p)
	c.read -= n
	return n, err
}

func (c *cut) Write(p []byte) (int, error) {
	if c.write == 0 {
		c.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	if c.write > 0 && len(p) > c.write {
		n, _ := c.Conn.Write(p[:c.write])
		c.write = 0
		c.Conn.Close()
		return n, io.ErrClosedPipe
	}
	n, err := c.Conn.Write(p)
	c.write -= n
	return n, err
}

// guestDial serves run as a box's commands and dials it. The nth connection is
// cut after hostReads[n] bytes of the guest's, or guestReads[n] of the host's;
// past their ends, and for -1, never.
func guestDial(t *testing.T, run commandRun, hostReads, guestReads []int) (func(context.Context) (net.Conn, error), *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	at := func(s []int, i int) int {
		if i < len(s) {
			return s[i]
		}
		return -1
	}
	var served, dialed atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			c := &cut{Conn: conn, read: at(guestReads, int(served.Add(1))-1), write: -1}
			go func() {
				defer c.Close()
				var req guestproto.Request
				if wire.Read(c, &req) != nil {
					return
				}
				r := &responder{conn: c}
				if err := serveCommand(context.Background(), c, r, *req.Exec, run); err != nil {
					r.fail(err)
				}
			}()
		}
	}()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", ln.Addr().String())
		if err != nil {
			return nil, err
		}
		return &cut{Conn: conn, read: at(hostReads, int(dialed.Add(1))-1), write: -1}, nil
	}, &dialed
}

func script(lines int, started *atomic.Int32) commandRun {
	return func(_ context.Context, _ io.Reader, stdout, stderr io.Writer) (int, error) {
		started.Add(1)
		for i := range lines {
			fmt.Fprintf(stdout, "line %d\n", i)
			if i%100 == 0 {
				fmt.Fprintf(stderr, "err %d\n", i)
			}
		}
		return 7, nil
	}
}

func want(lines int) (stdout, stderr string) {
	var o, e strings.Builder
	for i := range lines {
		fmt.Fprintf(&o, "line %d\n", i)
		if i%100 == 0 {
			fmt.Fprintf(&e, "err %d\n", i)
		}
	}
	return o.String(), e.String()
}

func unique(name string) string { return name + fmt.Sprint(time.Now().UnixNano()) }

func TestCommandSurvivesLostConnections(t *testing.T) {
	// A frame of 1000 lines' output is about 60 bytes; the exit's is under 40.
	whole := 0
	{
		var started atomic.Int32
		dial, _ := guestDial(t, script(3, &started), nil, nil)
		conn, err := dial(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		wire.Write(conn, guestproto.Request{Type: guestproto.TypeExec, Exec: &guestproto.Exec{ID: unique("measure")}})
		for {
			var r guestproto.Response
			if err := wire.Read(conn, &r); err != nil {
				t.Fatal(err)
			}
			if r.Type == guestproto.RespExit {
				break
			}
			var b bytes.Buffer
			wire.Write(&b, r)
			whole += b.Len()
		}
		wire.Write(conn, guestproto.Input{Type: guestproto.InputDone})
		conn.Close()
	}
	for _, tc := range []struct {
		name      string
		lines     int
		host      []int
		guest     []int
		atLeast   int32
		sameStart bool
	}{
		{name: "before the request arrives", lines: 3, guest: []int{2}, atLeast: 2},
		{name: "before the start is answered", lines: 3, host: []int{3}, atLeast: 2},
		{name: "twice before it starts", lines: 3, host: []int{0}, guest: []int{-1, 0}, atLeast: 3},
		{name: "mid-output", lines: 5000, host: []int{2000, 7001, 30}, atLeast: 4},
		{name: "between the last output and the exit", lines: 3, host: []int{whole}, atLeast: 2},
		{name: "large output", lines: 1_000_000, host: []int{1 << 20, 3<<20 + 17, 100, 5 << 20, 1<<20 + 1}, atLeast: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var started atomic.Int32
			dial, dialed := guestDial(t, script(tc.lines, &started), tc.host, tc.guest)
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			code, err := guestproto.RunCommand(ctx, dial, guestproto.Exec{}, nil, &stdout, &stderr)
			if err != nil || code != 7 {
				t.Fatalf("code %d, %v", code, err)
			}
			o, e := want(tc.lines)
			if sha256.Sum256(stdout.Bytes()) != sha256.Sum256([]byte(o)) || stderr.String() != e {
				t.Fatalf("output differs: %d and %d bytes, want %d and %d", stdout.Len(), stderr.Len(), len(o), len(e))
			}
			if n := started.Load(); n != 1 {
				t.Fatalf("started %d times", n)
			}
			if n := dialed.Load(); n < tc.atLeast {
				t.Fatalf("dialed %d times, want at least %d: the cuts didn't happen", n, tc.atLeast)
			}
		})
	}
}

func TestCommandInputSurvivesLostConnections(t *testing.T) {
	echo := func(_ context.Context, stdin io.Reader, stdout, _ io.Writer) (int, error) {
		_, err := io.Copy(stdout, stdin)
		return 0, err
	}
	in := make([]byte, 16<<20)
	for i := range in {
		in[i] = byte(i * 7 >> 3)
	}
	dial, dialed := guestDial(t, echo, []int{1 << 20, -1, 3 << 20}, []int{-1, 2<<20 + 5, -1, 4 << 20, 1000})
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	code, err := guestproto.RunCommand(ctx, dial, guestproto.Exec{}, bytes.NewReader(in), &out, io.Discard)
	if err != nil || code != 0 || !bytes.Equal(out.Bytes(), in) {
		t.Fatalf("code %d, %v, %d bytes of %d", code, err, out.Len(), len(in))
	}
	if dialed.Load() < 5 {
		t.Fatalf("dialed %d times: the cuts didn't happen", dialed.Load())
	}
}

func sleeper(canceled chan struct{}) commandRun {
	return func(ctx context.Context, _ io.Reader, stdout, _ io.Writer) (int, error) {
		io.WriteString(stdout, "up")
		<-ctx.Done()
		close(canceled)
		return 137, nil
	}
}

type notify chan struct{}

func (n notify) Write(p []byte) (int, error) {
	n <- struct{}{}
	return len(p), nil
}

func TestCommandEndsWhenItsCallerGoes(t *testing.T) {
	for _, limit := range []bool{false, true} {
		canceled, up := make(chan struct{}), make(notify, 1)
		dial, _ := guestDial(t, sleeper(canceled), nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := guestproto.Exec{}
		if limit {
			e.Timeout = 1
		}
		done := make(chan error, 1)
		go func() {
			_, err := guestproto.RunCommand(ctx, dial, e, nil, up, io.Discard)
			done <- err
		}()
		<-up
		if !limit {
			cancel()
		}
		select {
		case <-canceled:
		case <-time.After(5 * time.Second):
			t.Fatalf("limit %v: the command still runs", limit)
		}
		<-done
	}
}

func TestCommandOutlivesItsConnection(t *testing.T) {
	release, ended := make(chan struct{}), make(chan error, 1)
	dial, _ := guestDial(t, func(ctx context.Context, _ io.Reader, stdout, _ io.Writer) (int, error) {
		<-release
		for range 4 * outputWindow / 4096 {
			stdout.Write(make([]byte, 4096))
		}
		ended <- ctx.Err()
		return 0, nil
	}, nil, nil)
	conn, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wire.Write(conn, guestproto.Request{Type: guestproto.TypeExec, Exec: &guestproto.Exec{ID: unique("copied")}})
	var r guestproto.Response
	if err := wire.Read(conn, &r); err != nil || r.Type != guestproto.RespOK {
		t.Fatal(r, err)
	}
	conn.Close()
	restoredCommands(true)
	close(release)
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal("canceled:", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for a host that will never come")
	}
}

func TestAttachToAGoneCommand(t *testing.T) {
	dial, _ := guestDial(t, nil, nil, nil)
	conn, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wire.Write(conn, guestproto.Request{Type: guestproto.TypeExec, Exec: &guestproto.Exec{ID: "nope", Attach: true}})
	var r guestproto.Response
	if err := wire.Read(conn, &r); err != nil || r.Type != guestproto.RespError || r.Code != "not_found" {
		t.Fatalf("%+v, %v", r, err)
	}
}

// A command that leaves something running in the background ends when it exits,
// though that keeps writing to its output, and loses none of its own output to a
// host that is slow to take it.
func TestOutputEndsWithTheCommand(t *testing.T) {
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	own := strings.Repeat("a line of its own\n", 2000)
	if _, err := outW.WriteString(own); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer outW.Close()
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				outW.WriteString("server log\n")
			}
		}
	}()
	var exited atomic.Bool
	exited.Store(true)
	var got bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	started := time.Now()
	slow := writer(func(b []byte) (int, error) { time.Sleep(150 * time.Millisecond); return got.Write(b) })
	go stream(&wg, outR, slow, &exited)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the command's output never ended")
	}
	if !strings.HasPrefix(got.String(), own) {
		t.Fatalf("after %s: %d bytes, without all %d of the command's own", time.Since(started), got.Len(), len(own))
	}
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }

// What only looks at the box isn't use of it, and its CPU isn't either.
func TestQuietCommands(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		e := guestproto.Exec{Argv: []string{"sh", "-c", "echo on; read x; i=0; while [ $i -lt 200000 ]; do i=$((i+1)); done"}, Quiet: quiet}
		u, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		e.User = u.Username
		dial, _ := guestDial(t, func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
			return execute(ctx, e, stdin, stdout, stderr)
		}, nil, nil)
		stdin, in := io.Pipe()
		out, stdout := io.Pipe()
		waiting, cpu := waitingCommands(), quietCPU.Load()
		done := make(chan error, 1)
		go func() {
			code, err := guestproto.RunCommand(t.Context(), dial, e, stdin, stdout, io.Discard)
			if err == nil && code != 0 {
				err = fmt.Errorf("exit %d", code)
			}
			done <- err
		}()
		if _, err := io.ReadFull(out, make([]byte, 3)); err != nil {
			t.Fatal(err)
		}
		if counted := waitingCommands() > waiting; counted == quiet {
			t.Errorf("quiet %t: it's counted as use of the box: %t", quiet, counted)
		}
		in.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if counted := quietCPU.Load() > cpu; counted != quiet {
			t.Errorf("quiet %t: its CPU is the desktop's: %t", quiet, counted)
		}
	}
}
