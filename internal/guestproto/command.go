package guestproto

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

const (
	// inputWindow is how much of a command's input the host keeps until the
	// command takes it, and ackEvery how much output arrives between acks.
	inputWindow = 1 << 20
	ackEvery    = 256 << 10
	// handshakeTimeout bounds the guest's answer to an exec request, and
	// attemptsPerCommand how many in a row may fail before the box counts as lost.
	handshakeTimeout = 10 * time.Second
	attempts         = 90
	// callTimeout bounds every other request to a guest.
	callTimeout = 2 * time.Minute
)

// RunCommand runs e in a box over connections from dial and returns its exit
// code. The command belongs to the box: when a connection drops, as a save or a
// sleep makes it, another takes the command up where the last one stopped, so
// its input and output arrive once and in order. dial blocks while there is
// nothing to connect to and fails once there never will be. A canceled ctx
// kills the command. stdin may be nil.
func RunCommand(ctx context.Context, dial func(context.Context) (net.Conn, error), e Exec, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	id := make([]byte, 16)
	rand.Read(id)
	e.ID, e.Stdin = hex.EncodeToString(id), stdin != nil
	if dl, ok := ctx.Deadline(); ok {
		// Later than the host's own, which reports the timeout.
		e.Timeout = int(time.Until(dl)/time.Second) + 5
	}
	c := &hostCommand{dial: dial, exec: e, stdout: stdout, stderr: stderr}
	c.in.cond = sync.NewCond(&c.in.mu)
	defer c.in.close()
	if stdin != nil {
		go c.in.fill(stdin)
	}
	code, err := c.run(ctx)
	if err != nil && c.sent && ctx.Err() != nil {
		c.cancel(ctx)
		return code, ctx.Err()
	}
	return code, err
}

type hostCommand struct {
	dial           func(context.Context) (net.Conn, error)
	exec           Exec
	stdout, stderr io.Writer
	in             hostStdin
	// sent means the guest may have the command, started that it said so.
	sent, started bool
	got, acked    int64
}

// errLost is a connection that dropped: the command is still the box's.
type errLost struct{ error }

func (c *hostCommand) run(ctx context.Context) (int, error) {
	wait := 10 * time.Millisecond
	for failed := 0; ; {
		conn, err := c.dial(ctx)
		if err != nil {
			return -1, err
		}
		since, before := time.Now(), c.got
		code, ok, err := c.over(ctx, conn)
		conn.Close()
		// A connection that was taken up and got somewhere starts the count again.
		if ok && (c.got > before || time.Since(since) > time.Second) {
			failed, wait = 0, 10*time.Millisecond
		}
		var lost errLost
		if !errors.As(err, &lost) {
			return code, err
		}
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		// Nothing is running yet after a few failures to start it.
		if failed++; failed >= attempts || !c.started && failed >= 3 {
			return -1, fmt.Errorf("lost the connection to the box: %w", lost.error)
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Second)
	}
}

// over carries the command on one connection until it exits or the connection
// drops; ok says the guest took it up.
func (c *hostCommand) over(ctx context.Context, conn net.Conn) (code int, ok bool, err error) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	e := c.exec
	e.Attach, e.Offset = c.started, c.got
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	c.sent = true
	var r Response
	if err := wire.Write(conn, Request{Type: TypeExec, Version: Version, Exec: &e}); err != nil {
		return -1, false, errLost{err}
	}
	if err := wire.Read(conn, &r); err != nil {
		return -1, false, errLost{err}
	}
	if r.Type == RespError {
		// A machine that can't reach the box says so before the guest could: for a
		// command already running, only the guest's "gone" is final.
		if c.started && r.Code != rpc.NotFound {
			return -1, false, errLost{r.Err()}
		}
		return -1, false, r.Err()
	}
	if r.Type != RespOK {
		return -1, false, fmt.Errorf("unexpected response %q", r.Type)
	}
	c.started, c.acked = true, c.got
	conn.SetDeadline(time.Time{})

	var mu sync.Mutex
	send := func(in Input) error {
		mu.Lock()
		defer mu.Unlock()
		return wire.Write(conn, in)
	}
	if e.Stdin {
		c.in.taken(r.Offset)
		done := c.in.send(r.Offset, send)
		defer done()
	}
	for {
		var r Response
		if err := wire.Read(conn, &r); err != nil {
			return -1, true, errLost{err}
		}
		var w io.Writer
		switch r.Type {
		case RespStdout:
			w = c.stdout
		case RespStderr:
			w = c.stderr
		case RespOK:
			c.in.taken(r.Offset)
			continue
		case RespExit:
			send(Input{Type: InputDone})
			return r.ExitCode, true, nil
		case RespError:
			return -1, true, fmt.Errorf("guest: %w", r.Err())
		default:
			return -1, true, fmt.Errorf("unexpected response %q", r.Type)
		}
		if _, err := w.Write(r.Data); err != nil {
			c.cancel(ctx)
			return -1, true, err
		}
		if c.got += int64(len(r.Data)); c.got-c.acked >= ackEvery {
			c.acked = c.got
			send(Input{Type: InputAck, Offset: c.got}) // a dropped connection shows on the next read
		}
	}
}

// cancel kills the command. A box that can't be reached kills it by itself,
// once nothing has taken it up for a while.
func (c *hostCommand) cancel(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	conn, err := c.dial(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	dl, _ := ctx.Deadline()
	conn.SetDeadline(dl)
	e := c.exec
	e.Cancel = true
	if wire.Write(conn, Request{Type: TypeExec, Version: Version, Exec: &e}) == nil {
		var r Response
		wire.Read(conn, &r)
	}
}

// ServeExec answers a caller of exec who sends input, as `hutch exec` with
// something piped to it does: Input frames come in, and Response frames of what
// run writes and how it ended go out.
func ServeExec(ctx context.Context, conn net.Conn, run func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdin, input := io.Pipe()
	defer stdin.Close()
	go func() {
		for {
			var in Input
			if err := wire.Read(conn, &in); err != nil {
				// The caller hung up: cancel first, so the command can't take
				// this for the end of its input and finish.
				cancel()
				input.CloseWithError(err)
				return
			}
			switch in.Type {
			case InputStdin:
				input.Write(in.Data)
			case InputEOF:
				input.Close()
			case InputResize, InputVisibility, InputAck, InputDone: // not a caller's
			}
		}
	}()
	var mu sync.Mutex
	send := func(r Response) error {
		mu.Lock()
		defer mu.Unlock()
		return wire.Write(conn, r)
	}
	stream := func(typ ResponseType) io.Writer {
		return writer(func(b []byte) (int, error) { return len(b), send(Response{Type: typ, Data: b}) })
	}
	code, err := run(ctx, stdin, stream(RespStdout), stream(RespStderr))
	if err != nil {
		return err
	}
	return send(Response{Type: RespExit, ExitCode: code})
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }

// hostStdin is the input the command hasn't taken yet: chunks, the first of
// which starts at offset base, size bytes in all.
type hostStdin struct {
	mu          sync.Mutex
	cond        *sync.Cond
	chunks      [][]byte
	base, size  int64
	eof, closed bool
}

func (s *hostStdin) fill(r io.Reader) {
	for {
		buf := make([]byte, 32<<10)
		n, err := r.Read(buf)
		s.mu.Lock()
		for s.size >= inputWindow && !s.closed {
			s.cond.Wait()
		}
		if n > 0 {
			s.chunks, s.size = append(s.chunks, buf[:n]), s.size+int64(n)
		}
		s.eof = err != nil
		s.cond.Broadcast()
		done := s.eof || s.closed
		s.mu.Unlock()
		if done {
			return
		}
	}
}

func (s *hostStdin) taken(offset int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.chunks) > 0 && s.base+int64(len(s.chunks[0])) <= offset {
		s.base, s.size = s.base+int64(len(s.chunks[0])), s.size-int64(len(s.chunks[0]))
		s.chunks = s.chunks[1:]
		s.cond.Broadcast()
	}
}

// at is the input from offset, at most a chunk of it, or nil when none has
// arrived. s.mu is held.
func (s *hostStdin) at(offset int64) []byte {
	at := s.base
	for _, c := range s.chunks {
		if offset < at+int64(len(c)) {
			return c[offset-at:]
		}
		at += int64(len(c))
	}
	return nil
}

func (s *hostStdin) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cond.Broadcast()
}

// send writes the input from offset on, until the func it returns is called.
func (s *hostStdin) send(offset int64, write func(Input) error) (stop func()) {
	stopped := false
	go func() {
		for {
			s.mu.Lock()
			for !stopped && !s.closed && !s.eof && offset >= s.base+s.size {
				s.cond.Wait()
			}
			if stopped || s.closed {
				s.mu.Unlock()
				return
			}
			chunk := s.at(offset) // never written again, so safe to send unlocked
			eof := chunk == nil
			s.mu.Unlock()
			in := Input{Type: InputStdin, Data: chunk, Offset: offset}
			if eof {
				in = Input{Type: InputEOF, Offset: offset}
			}
			if write(in) != nil || eof {
				return
			}
			offset += int64(len(chunk))
		}
	}()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		stopped = true
		s.cond.Broadcast()
	}
}
