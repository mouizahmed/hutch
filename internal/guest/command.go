package guest

import (
	"bytes"
	"context"
	"io"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// A command belongs to the box, not to the connection it was started over: a
// save resets every vsock connection, and a sleep or a restarted machine drops
// them too. It runs until it exits, its limit passes, the host cancels it, or
// no host takes it up for orphanTicks. The host names it, takes it up again
// with the offset of the output it has, and acks what it can let go of.
//
// Time is counted in ticks rather than read off a clock, which jumps over the
// time a box was saved or asleep.
const (
	// outputWindow is how much unacked output is kept; past it the command waits.
	outputWindow = 4 << 20
	orphanTicks  = 60
)

type commandRun func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error)

var commands = struct {
	sync.Mutex
	m map[string]*command
}{m: map[string]*command{}}

type command struct {
	mu     sync.Mutex
	cond   *sync.Cond
	cancel context.CancelFunc

	// Output not yet acked, from offset start to total.
	chunks       []chunk
	start, total int64
	exit         *guestproto.Response // set once it has ended

	// conn is the host that has it now, nil between hosts.
	conn net.Conn
	r    *responder
	// noCaller: this box is a copy, so no host will ever take it up.
	noCaller, canceled bool
	idle, left         int

	// Input the host sent and the command hasn't taken: received is how far it
	// goes, taken how far the command read.
	input           []byte
	received, taken int64
	eof             bool
}

// chunk is output from one stream, from offset at.
type chunk struct {
	at   int64
	typ  guestproto.ResponseType
	data []byte
}

// chunkSize is how much consecutive output of a stream one frame carries.
const chunkSize = 32 << 10

// serveCommand starts the command e names, or takes it up again, over conn.
func serveCommand(ctx context.Context, conn net.Conn, r *responder, e guestproto.Exec, run commandRun) error {
	commands.Lock()
	c := commands.m[e.ID]
	if e.Cancel {
		commands.Unlock()
		if c != nil {
			c.drop(e.ID)
		}
		return r.send(guestproto.Response{Type: guestproto.RespOK})
	}
	if c == nil {
		if e.Attach || e.Offset != 0 {
			commands.Unlock()
			return rpc.Errorf(rpc.NotFound, "the command is gone: the box restarted from its disk, or went back to an earlier save")
		}
		ctx, cancel := context.WithCancel(ctx)
		c = &command{cancel: cancel, left: e.Timeout}
		c.cond = sync.NewCond(&c.mu)
		commands.m[e.ID] = c
		go c.run(ctx, e, run)
		go c.tick(ctx, e.ID)
	}
	commands.Unlock()

	c.mu.Lock()
	if e.Offset < c.start || e.Offset > c.total {
		c.mu.Unlock()
		return rpc.Errorf(rpc.NotFound, "the command is gone: the box went back to an earlier save")
	}
	if c.conn != nil {
		c.conn.Close()
	}
	c.conn, c.r, c.idle = conn, r, 0
	// Sent under the lock, so it goes before anything the command takes next.
	err := r.send(guestproto.Response{Type: guestproto.RespOK, Offset: c.received})
	c.cond.Broadcast()
	c.mu.Unlock()
	if err != nil {
		c.release(conn)
		return nil
	}

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		c.send(conn, r, e.Offset)
	}()
	for {
		var in guestproto.Input
		if err := wire.Read(conn, &in); err != nil {
			break
		}
		c.mu.Lock()
		switch in.Type {
		case guestproto.InputStdin:
			if in.Offset == c.received && !c.eof {
				c.input = append(c.input, in.Data...)
				c.received += int64(len(in.Data))
			}
		case guestproto.InputEOF:
			c.eof = c.eof || in.Offset == c.received
		case guestproto.InputAck:
			c.ack(in.Offset)
		case guestproto.InputDone:
			c.mu.Unlock()
			c.drop(e.ID)
			c.mu.Lock()
		case guestproto.InputResize, guestproto.InputVisibility: // exec has no terminal
		}
		c.cond.Broadcast()
		c.mu.Unlock()
	}
	c.release(conn)
	<-sent
	return nil
}

func (c *command) run(ctx context.Context, e guestproto.Exec, run commandRun) {
	var stdin io.Reader
	if e.Stdin {
		stdin = commandInput{c}
	}
	code, err := run(ctx, stdin, commandStream{c, guestproto.RespStdout}, commandStream{c, guestproto.RespStderr})
	exit := guestproto.Response{Type: guestproto.RespExit, ExitCode: code}
	if err != nil {
		exit = guestproto.Response{Type: guestproto.RespError, Error: err.Error(), Code: rpc.KindOf(err)}
	}
	c.mu.Lock()
	c.exit = &exit
	c.cond.Broadcast()
	c.mu.Unlock()
}

// tick counts the command's time without a host and against its limit.
func (c *command) tick(ctx context.Context, id string) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		c.mu.Lock()
		if c.conn == nil && !c.noCaller {
			c.idle++
		}
		if c.left > 0 {
			if c.left--; c.left == 0 {
				c.cancel()
			}
		}
		// Ended with nobody to tell, or left by its host.
		over := c.idle >= orphanTicks || c.noCaller && c.exit != nil
		gone := c.canceled
		c.mu.Unlock()
		if over {
			c.drop(id)
		}
		if over || gone {
			return
		}
	}
}

// drop kills the command if it runs, and forgets it.
func (c *command) drop(id string) {
	commands.Lock()
	delete(commands.m, id)
	commands.Unlock()
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.canceled, c.chunks = true, nil
	c.cond.Broadcast()
}

// release lets go of conn, unless another has taken its place.
func (c *command) release(conn net.Conn) {
	conn.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == conn {
		c.conn, c.r = nil, nil
	}
	c.cond.Broadcast()
}

// ack forgets the output up to offset. c.mu is held.
func (c *command) ack(offset int64) {
	for len(c.chunks) > 0 && c.start+int64(len(c.chunks[0].data)) <= offset {
		c.start += int64(len(c.chunks[0].data))
		c.chunks = c.chunks[1:]
	}
}

// send writes conn the output from offset on, and how the command ended.
func (c *command) send(conn net.Conn, r *responder, offset int64) {
	taken := int64(-1)
	for {
		c.mu.Lock()
		for c.conn == conn && offset >= c.total && c.exit == nil && taken == c.taken {
			c.cond.Wait()
		}
		// A command that was dropped, or left to a copy, has no output to give.
		if c.conn != conn || c.canceled || c.noCaller {
			c.mu.Unlock()
			return
		}
		var out guestproto.Response
		last := false
		switch {
		case taken != c.taken:
			taken = c.taken
			out = guestproto.Response{Type: guestproto.RespOK, Offset: taken}
		case offset < c.total:
			i := sort.Search(len(c.chunks), func(i int) bool { return c.chunks[i].at > offset }) - 1
			k := c.chunks[i]
			out = guestproto.Response{Type: k.typ, Data: k.data[offset-k.at:]}
			offset += int64(len(out.Data))
		default:
			out, last = *c.exit, true
		}
		c.mu.Unlock()
		if r.send(out) != nil {
			conn.Close()
			return
		}
		if last {
			return
		}
	}
}

// commandStream is where one of the command's output streams goes.
type commandStream struct {
	c   *command
	typ guestproto.ResponseType
}

func (s commandStream) Write(b []byte) (int, error) {
	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.total-c.start >= outputWindow && !c.noCaller && !c.canceled {
		c.cond.Wait()
	}
	if !c.noCaller && !c.canceled {
		// Appending never changes the bytes a frame being sent refers to.
		if n := len(c.chunks); n > 0 && c.chunks[n-1].typ == s.typ && len(c.chunks[n-1].data)+len(b) <= chunkSize {
			c.chunks[n-1].data = append(c.chunks[n-1].data, b...)
		} else {
			c.chunks = append(c.chunks, chunk{c.total, s.typ, bytes.Clone(b)})
		}
		c.total += int64(len(b))
		c.cond.Broadcast()
	}
	return len(b), nil
}

type commandInput struct{ c *command }

func (i commandInput) Read(p []byte) (int, error) {
	c := i.c
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.input) == 0 && !c.eof && !c.canceled && !c.noCaller {
		c.cond.Wait()
	}
	if len(c.input) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.input)
	c.input = c.input[n:]
	c.taken += int64(n)
	c.cond.Broadcast()
	return n, nil
}

// restoredCommands runs on every restore. A woken box keeps its commands for
// their hosts to take up, with the whole wait again. In a copy of a box they run
// on as programs without a caller, still within their limits.
func restoredCommands(copied bool) {
	commands.Lock()
	defer commands.Unlock()
	for _, c := range commands.m {
		c.mu.Lock()
		c.idle = 0
		if copied {
			c.noCaller, c.chunks, c.input = true, nil, nil
		}
		c.cond.Broadcast()
		c.mu.Unlock()
	}
}

// waitingCommands counts the running commands a host is still expected to read.
func waitingCommands() (n int) {
	commands.Lock()
	defer commands.Unlock()
	for _, c := range commands.m {
		c.mu.Lock()
		if c.exit == nil && !c.noCaller {
			n++
		}
		c.mu.Unlock()
	}
	return n
}
