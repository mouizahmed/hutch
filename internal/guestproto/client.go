package guestproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/wire"
)

// Client talks to hutch-guest through Firecracker's vsock Unix socket, or over TCP
// with a token: in gVisor boxes, which have no vsock, and for every box's ports.
type Client struct {
	UDSPath string
	Addr    string
	Token   string
	// Saved, when set, is the file the box's machine rewrites to end the
	// connections this client opens: at a save or a stop, or at a stop only for
	// those a save leaves open.
	Saved string
	// Check, when set, is asked after each try to connect, and after a request
	// fails: it errors once what answers may not be the box this client is for.
	Check func() error
}

// errUnanswered is a connect that got no answer. A restored gVisor box can have
// a source port it never answers again, so only another connection gets through
var errUnanswered = errors.New("the box didn't answer")

// errHandshake is a connection that ended before the guest took it. Firecracker
// gives a guest 2 seconds to, which one still loading its memory can need more of.
var errHandshake = errors.New("guest handshake")

// Dial opens a raw connection to hutch-guest. It retries for a second when there
// is nothing to connect to, and for callTimeout when the box is there but doesn't
// answer; no request has been sent yet, so a retry is always safe.
func (c *Client) Dial(ctx context.Context) (net.Conn, error) {
	start := time.Now()
	// Longer each time, for a box that answers but slowly.
	wait := time.Second
	for {
		at := savedAt(c.Saved)
		conn, err := c.dialOnce(ctx, wait)
		// Before anything is sent: the address may have led to another box.
		if c.Check != nil {
			if cerr := c.Check(); cerr != nil {
				if conn != nil {
					conn.Close()
				}
				return nil, cerr
			}
		}
		if err == nil {
			if c.Saved != "" {
				conn = watch(conn, c.Saved, at)
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		limit := time.Second
		switch {
		case errors.Is(err, errUnanswered):
			limit, wait = callTimeout, 2*wait
		case errors.Is(err, errHandshake):
			limit = callTimeout
		}
		if time.Since(start) > limit {
			return conn, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *Client) dialOnce(ctx context.Context, wait time.Duration) (net.Conn, error) {
	// No keepalives: a box frozen for a full disk answers none for hours, and its
	// machine ends the connections to one that stops.
	d := net.Dialer{KeepAlive: -1, Timeout: wait}
	network, addr, hello := "unix", c.UDSPath, fmt.Sprintf("CONNECT %d\n", Port)
	if c.Addr != "" {
		network, addr, hello = "tcp", c.Addr, "TOKEN "+c.Token+"\n"
	}
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			err = fmt.Errorf("%w: %w", errUnanswered, err)
		}
		return nil, err
	}
	// DialContext covers connecting the socket. The guest may still stop
	// responding before sending its handshake reply.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	// A save during the handshake would leave it unanswered for good.
	dl := time.Now().Add(handshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	conn.SetDeadline(dl)
	if _, err := io.WriteString(conn, hello); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: %w", errHandshake, err)
	}
	line, err := ReadLine(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: %w", errHandshake, err)
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, fmt.Errorf("guest handshake: %q", line)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	return conn, nil
}

// why is what to say of a request that failed with err: a box that is gone, not
// the connection to it that broke.
func (c *Client) why(err error) error {
	if c.Check != nil {
		if cerr := c.Check(); cerr != nil {
			return cerr
		}
	}
	return err
}

// ReadLine reads byte by byte so nothing after the handshake line is consumed.
func ReadLine(r io.Reader) (string, error) {
	var b strings.Builder
	var c [1]byte
	for b.Len() < 256 {
		if _, err := r.Read(c[:]); err != nil {
			return "", err
		}
		if c[0] == '\n' {
			return b.String(), nil
		}
		b.WriteByte(c[0])
	}
	return "", errors.New("handshake line too long")
}

// call sends one request and reads its answers. A save ends the connection it
// runs over: a request that changes nothing when made twice is made again.
func (c *Client) call(ctx context.Context, req Request, handle func(Response) (done bool, err error)) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
	}
	for tries := 1; ; tries++ {
		conn, err := c.Dial(ctx)
		if err != nil {
			return err
		}
		err = exchange(ctx, conn, req, handle)
		lost := Lost(conn)
		conn.Close()
		switch {
		case err == nil || ctx.Err() != nil:
			return err
		case !lost || tries == attempts:
			return c.why(err)
		case req.Type == TypeThread:
			return c.why(errors.New("the box was saved during the call, which ended the connection to it; try again"))
		}
	}
}

func exchange(ctx context.Context, conn net.Conn, req Request, handle func(Response) (bool, error)) error {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	req.Version = Version
	if err := wire.Write(conn, req); err != nil {
		return err
	}
	for {
		var resp Response
		if err := ReadReply(conn, &resp); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if resp.Type == RespError {
			return fmt.Errorf("guest: %w", resp.Err())
		}
		done, err := handle(resp)
		if err != nil || done {
			return err
		}
	}
}

func (c *Client) Hello(ctx context.Context) (Response, error) {
	var hello Response
	err := c.call(ctx, Request{Type: TypeHello}, func(r Response) (bool, error) {
		hello = r
		return true, nil
	})
	return hello, err
}

func (c *Client) Restore(ctx context.Context, r Restore) error {
	return c.call(ctx, Request{Type: TypeRestore, Restore: &r}, func(Response) (bool, error) {
		return true, nil
	})
}

// Exec runs a command in the box, taking it up again when its connection drops.
func (c *Client) Exec(ctx context.Context, e Exec, stdout, stderr io.Writer) (int, error) {
	return RunCommand(ctx, c.Dial, e, nil, stdout, stderr)
}

func (c *Client) Status(ctx context.Context, p StatusParams) (Status, error) {
	var st Status
	req := Request{Type: TypeStatus, Status: &p}
	err := c.call(ctx, req, func(r Response) (bool, error) {
		if r.Status != nil {
			st = *r.Status
			st.clean()
		}
		return true, nil
	})
	return st, err
}

func (c *Client) Thread(ctx context.Context, op ThreadOp) (*ThreadStatus, error) {
	var ts *ThreadStatus
	err := c.call(ctx, Request{Type: TypeThread, Thread: &op}, func(r Response) (bool, error) {
		if r.Thread != nil {
			cp := *r.Thread
			cp.clean()
			ts = &cp
		}
		return true, nil
	})
	return ts, err
}

func (c *Client) Files(ctx context.Context, f Files) error {
	return c.call(ctx, Request{Type: TypeFiles, Files: &f}, func(Response) (bool, error) {
		return true, nil
	})
}

func (c *Client) DialPort(ctx context.Context, port int) (net.Conn, error) {
	conn, err := c.Dial(ctx)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(dl); err != nil {
			conn.Close()
			return nil, err
		}
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	if err := wire.Write(conn, Request{Type: TypeDial, Version: Version, Dial: &Dial{Port: port}}); err != nil {
		stop()
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, c.why(err)
	}
	var r Response
	if err := ReadReply(conn, &r); err != nil {
		stop()
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, c.why(err)
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	if r.Type == RespError {
		conn.Close()
		return nil, r.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
