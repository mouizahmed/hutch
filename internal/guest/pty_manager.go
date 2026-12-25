//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

const (
	defaultScrollbackBytes = 512 << 10 // 512 KiB per thread
	defaultPTYRows         = 50
	defaultPTYCols         = 200
)

// defaultPTYManager owns all persistent PTY threads inside hutch-guest,
// replacing tmux with direct PTY ownership, scrollback replay, multi-client
// fan-out, and real-time lifecycle/bell/title tracking.
var defaultPTYManager = newPTYManager(guestproto.ThreadsPath)

type ptyManager struct {
	mu        sync.Mutex
	last      int
	threads   map[int]*managedThread
	statePath string
}

func newPTYManager(statePath string) *ptyManager {
	return &ptyManager{
		threads:   map[int]*managedThread{},
		statePath: statePath,
	}
}

type managedThread struct {
	mu         sync.Mutex
	n          int
	agent      string
	autonomy   agents.Autonomy
	prompt     string
	name       string
	dir        string
	created    int64
	keep       bool
	dead       bool
	exitCode   int
	lastOutput int64
	lastInput  int64
	bell       bool
	bellAt     int64
	resizedAt  int64
	title      string

	tty     *os.File
	cmd     *exec.Cmd
	rows    int
	cols    int
	scroll  ringBuffer
	scanner termScanner
	clients map[*attachClient]struct{}
	gen     uint64
}

type attachClient struct {
	ch         chan []byte
	exitCh     chan int
	closeOnce  sync.Once
	visibility string
}

func (c *attachClient) notifyExit(code int) {
	c.closeOnce.Do(func() {
		select {
		case c.exitCh <- code:
		default:
		}
		close(c.exitCh)
	})
}

// ringBuffer is a fixed-capacity circular byte buffer for terminal scrollback.
type ringBuffer struct {
	buf  []byte
	cap  int
	head int
	size int
}

func newRingBuffer(capacity int) ringBuffer {
	return ringBuffer{buf: make([]byte, capacity), cap: capacity}
}

func (r *ringBuffer) write(p []byte) {
	if r.cap <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= r.cap {
		copy(r.buf, p[len(p)-r.cap:])
		r.head = 0
		r.size = r.cap
		return
	}
	end := (r.head + r.size) % r.cap
	first := min(len(p), r.cap-end)
	copy(r.buf[end:end+first], p[:first])
	if rem := len(p) - first; rem > 0 {
		copy(r.buf[:rem], p[first:])
	}
	if r.size+len(p) > r.cap {
		overflow := r.size + len(p) - r.cap
		r.head = (r.head + overflow) % r.cap
		r.size = r.cap
	} else {
		r.size += len(p)
	}
}

func (r *ringBuffer) bytes() []byte {
	if r.size == 0 {
		return nil
	}
	out := make([]byte, r.size)
	first := min(r.size, r.cap-r.head)
	copy(out[:first], r.buf[r.head:r.head+first])
	if rem := r.size - first; rem > 0 {
		copy(out[first:], r.buf[:rem])
	}
	return out
}

// termScanner incrementally extracts OSC 0/2 window titles and distinguishes
// real BEL (\x07) alerts from OSC string terminators.
type termScanner struct {
	state scanState
	buf   []byte // an OSC's text
}

type scanState uint8

const (
	inText    scanState = iota
	inEscape            // after ESC
	inCSI               // after ESC [
	inString            // in an OSC, or another string that ends the same way
	stringEnd           // after ESC in a string
)

// shown is what a terminal's output did that someone would notice. Moving the
// cursor, colours and modes aren't: an idle Codex sends those each minute
// (HUTCH-369).
type shown struct {
	text, bell, hasTitle bool
	title                string
}

func (s *termScanner) feed(p []byte) (seen shown) {
	for _, b := range p {
		switch s.state {
		case inText:
			switch {
			case b == 0x1b:
				s.state = inEscape
			case b == 0x07:
				seen.bell = true
			case b > ' ' && b != 0x7f:
				seen.text = true
			}
		case inEscape:
			switch {
			case b == '[':
				s.state = inCSI
			case b == ']':
				s.state, s.buf = inString, s.buf[:0]
			case b == 'P' || b == 'X' || b == '^' || b == '_':
				s.state, s.buf = inString, append(s.buf[:0], b) // no title: its first byte isn't a digit
			case b < 0x20 || b > 0x2f: // else more of the same sequence follows
				s.state = inText
			}
		case inCSI:
			if b >= 0x40 && b <= 0x7e {
				s.state = inText
			}
		case inString:
			switch b {
			case 0x07:
				s.end(&seen)
			case 0x1b:
				s.state = stringEnd
			default:
				if len(s.buf) < 512 {
					s.buf = append(s.buf, b)
				}
			}
		case stringEnd:
			if b == '\\' {
				s.end(&seen)
			}
			s.state = inText
		}
	}
	return seen
}

func (s *termScanner) end(seen *shown) {
	if t, ok := parseOSCTitle(s.buf); ok {
		seen.title, seen.hasTitle = t, true
	}
	s.state = inText
}

func parseOSCTitle(buf []byte) (string, bool) {
	s := string(buf)
	code, rest, ok := strings.Cut(s, ";")
	if !ok {
		return "", false
	}
	if code == "0" || code == "2" {
		return strings.TrimSpace(rest), true
	}
	return "", false
}

func (m *ptyManager) handleOp(op guestproto.ThreadOp) (*guestproto.ThreadStatus, error) {
	switch op.Op {
	case guestproto.ThreadNew:
		return m.newThread(op)
	case guestproto.ThreadRm:
		m.removeThread(op.N)
		return nil, nil
	case guestproto.ThreadRename:
		return m.renameThread(op.N, op.Name)
	case guestproto.ThreadResume:
		return m.resumeThread(op)
	case guestproto.ThreadSend:
		return nil, m.sendThread(op.N, op.Message)
	default:
		return nil, fmt.Errorf("unknown thread op %q", op.Op)
	}
}

func (m *ptyManager) newThread(op guestproto.ThreadOp) (*guestproto.ThreadStatus, error) {
	if len(op.Argv) == 0 {
		return nil, errors.New("thread new requires argv")
	}
	rows, cols := op.Rows, op.Cols
	if rows <= 0 {
		rows = defaultPTYRows
	}
	if cols <= 0 {
		cols = defaultPTYCols
	}
	created := op.Created
	if created == 0 {
		created = time.Now().UTC().Unix()
	}

	m.mu.Lock()
	m.last++
	n := m.last
	t := &managedThread{
		n:        n,
		agent:    op.Agent,
		autonomy: op.Autonomy,
		prompt:   op.Prompt,
		name:     op.Name,
		dir:      op.Dir,
		created:  created,
		keep:     op.Keep || op.Agent != "",
		scroll:   newRingBuffer(defaultScrollbackBytes),
		clients:  map[*attachClient]struct{}{},
	}
	m.threads[n] = t
	m.mu.Unlock()

	if err := m.startProcess(t, op.Argv, op.User, op.Dir, op.Env, rows, cols); err != nil {
		m.mu.Lock()
		delete(m.threads, n)
		m.mu.Unlock()
		return nil, err
	}
	m.persist()
	ts := t.status()
	return &ts, nil
}

func (m *ptyManager) startProcess(t *managedThread, argv []string, userName, dir string, extraEnv []string, rows, cols int) error {
	var u *user.User
	var err error
	if os.Geteuid() == 0 {
		if userName == "" {
			userName = "dev"
		}
		if u, err = user.Lookup(userName); err != nil {
			return err
		}
	} else if u, err = user.Current(); err != nil {
		u = nil // not root, as in tests: run in the guest's own environment
	}
	cmd := proc{argv: argv, user: u, dir: dir, term: "xterm-256color", env: extraEnv}.cmd(context.Background())

	tty, err := startTerminal(cmd, u, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return err
	}

	now := time.Now().Unix()
	t.mu.Lock()
	t.gen++
	gen := t.gen
	t.tty = tty
	t.cmd = cmd
	t.rows = rows
	t.cols = cols
	t.dead = false
	t.exitCode = 0
	t.lastOutput = now
	t.bell = false
	t.mu.Unlock()

	readDone := make(chan struct{})
	go m.readLoop(t, tty, gen, readDone)
	go m.waitLoop(t, cmd, tty, gen, readDone)
	return nil
}

func (m *ptyManager) readLoop(t *managedThread, tty *os.File, gen uint64, readDone chan struct{}) {
	defer close(readDone)
	buf := make([]byte, 32<<10)
	for {
		n, err := tty.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			now := time.Now().Unix()
			t.mu.Lock()
			if t.gen == gen {
				t.scroll.write(chunk)
				seen := t.scanner.feed(chunk)
				retitled := seen.hasTitle && seen.title != t.title
				if seen.text || seen.bell || retitled {
					t.lastOutput = now
				}
				if seen.bell {
					t.bell = true
					t.bellAt = now
				} else if t.bell && t.lastOutput > t.bellAt {
					t.bell = false
				}
				if retitled {
					t.title = seen.title
				}
				for c := range t.clients {
					select {
					case c.ch <- chunk:
					default:
					}
				}
			}
			t.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (m *ptyManager) waitLoop(t *managedThread, cmd *exec.Cmd, tty *os.File, gen uint64, readDone chan struct{}) {
	err := cmd.Wait()
	select {
	case <-readDone:
	case <-time.After(time.Second):
		tty.Close()
		<-readDone
	}
	tty.Close()

	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
	}

	var drop bool
	var clients []*attachClient
	t.mu.Lock()
	if t.gen == gen {
		t.dead = true
		t.exitCode = code
		t.tty = nil
		t.cmd = nil
		drop = !t.keep
		for c := range t.clients {
			clients = append(clients, c)
		}
	}
	t.mu.Unlock()

	for _, c := range clients {
		c.notifyExit(code)
	}
	if drop {
		m.mu.Lock()
		if m.threads[t.n] == t {
			delete(m.threads, t.n)
		}
		m.mu.Unlock()
		m.persist()
	}
}

func (m *ptyManager) get(n int) *managedThread {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		return m.threads[n]
	}
	// n == 0 selects the lowest-numbered thread (preferring live ones).
	var best *managedThread
	for _, t := range m.threads {
		t.mu.Lock()
		dead := t.dead
		t.mu.Unlock()
		if best == nil {
			best = t
			continue
		}
		best.mu.Lock()
		bestDead := best.dead
		best.mu.Unlock()
		if bestDead && !dead || (bestDead == dead && t.n < best.n) {
			best = t
		}
	}
	return best
}

func (m *ptyManager) removeThread(n int) {
	m.mu.Lock()
	t := m.threads[n]
	delete(m.threads, n)
	m.mu.Unlock()
	if t == nil {
		return
	}
	t.mu.Lock()
	cmd, tty := t.cmd, t.tty
	t.dead = true
	t.gen++
	t.cmd, t.tty = nil, nil
	var clients []*attachClient
	for c := range t.clients {
		clients = append(clients, c)
	}
	t.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if tty != nil {
		tty.Close()
	}
	for _, c := range clients {
		c.notifyExit(0)
	}
	m.persist()
}

func (m *ptyManager) renameThread(n int, name string) (*guestproto.ThreadStatus, error) {
	t := m.get(n)
	if t == nil {
		return nil, rpc.Errorf(rpc.NotFound, "no thread %d", n)
	}
	t.mu.Lock()
	t.name = name
	t.mu.Unlock()
	m.persist()
	ts := t.status()
	return &ts, nil
}

func (m *ptyManager) resumeThread(op guestproto.ThreadOp) (*guestproto.ThreadStatus, error) {
	if len(op.Argv) == 0 {
		return nil, errors.New("thread resume requires argv")
	}
	t := m.get(op.N)
	if t == nil {
		return nil, rpc.Errorf(rpc.NotFound, "no thread %d", op.N)
	}
	t.mu.Lock()
	if !t.dead {
		t.mu.Unlock()
		return nil, fmt.Errorf("thread %d is still running", op.N)
	}
	// Where the thread started (a worktree, say) wins over the box's default.
	dir := t.dir
	if dir == "" {
		dir = op.Dir
	}
	t.scroll = newRingBuffer(defaultScrollbackBytes)
	t.mu.Unlock()

	rows, cols := op.Rows, op.Cols
	if rows <= 0 {
		rows = defaultPTYRows
	}
	if cols <= 0 {
		cols = defaultPTYCols
	}
	if err := m.startProcess(t, op.Argv, op.User, dir, op.Env, rows, cols); err != nil {
		return nil, err
	}
	m.persist()
	ts := t.status()
	return &ts, nil
}

func (m *ptyManager) sendThread(n int, message string) error {
	t := m.get(n)
	if t == nil {
		return rpc.Errorf(rpc.NotFound, "no thread %d", n)
	}
	t.mu.Lock()
	if t.dead || t.tty == nil {
		t.mu.Unlock()
		return rpc.Errorf(rpc.ThreadExited, "thread %d exited", n)
	}
	tty := t.tty
	t.lastInput = time.Now().Unix()
	t.mu.Unlock()

	// Bracketed paste so multi-line or fast text isn't split into premature submits,
	// followed by Enter after a short pause (matching agent TUI paste expectations).
	payload := "\x1b[200~" + message + "\x1b[201~"
	if _, err := tty.Write([]byte(payload)); err != nil {
		return err
	}
	time.Sleep(150 * time.Millisecond)
	_, err := tty.Write([]byte("\r"))
	return err
}

func (m *ptyManager) attach(conn net.Conn, a guestproto.Attach) error {
	t := m.get(a.N)
	if t == nil {
		return rpc.Errorf(rpc.NotFound, "no thread %d", a.N)
	}

	client := &attachClient{
		ch:     make(chan []byte, 256),
		exitCh: make(chan int, 1),
	}

	t.mu.Lock()
	replay := t.scroll.bytes()
	dead := t.dead
	exitCode := t.exitCode
	tty := t.tty
	if !dead {
		t.clients[client] = struct{}{}
		if a.Rows > 0 && a.Cols > 0 && tty != nil &&
			(a.Rows != t.rows || a.Cols != t.cols) {
			_ = pty.Setsize(tty, &pty.Winsize{Rows: uint16(a.Rows), Cols: uint16(a.Cols)})
			t.rows, t.cols = a.Rows, a.Cols
			t.resizedAt = time.Now().Unix()
		}
	}
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		delete(t.clients, client)
		t.mu.Unlock()
	}()

	r := &responder{conn: conn}
	if err := r.send(guestproto.Response{Type: guestproto.RespOK}); err != nil {
		return nil
	}
	const replayChunk = 32 << 10
	sendReplay := func(buf []byte) error {
		for len(buf) > 0 {
			n := min(len(buf), replayChunk)
			if err := r.send(guestproto.Response{Type: guestproto.RespStdout, Data: buf[:n]}); err != nil {
				return err
			}
			buf = buf[n:]
		}
		return nil
	}
	if dead {
		if len(replay) > 0 {
			_ = sendReplay(replay)
		}
		_ = r.send(guestproto.Response{Type: guestproto.RespExit, ExitCode: exitCode})
		return nil
	}

	writeDone := make(chan struct{})
	stopWrite := make(chan struct{})
	go func() {
		defer close(writeDone)
		if len(replay) > 0 {
			if err := sendReplay(replay); err != nil {
				conn.Close()
				return
			}
		}
		for {
			select {
			case data := <-client.ch:
				if err := r.send(guestproto.Response{Type: guestproto.RespStdout, Data: data}); err != nil {
					conn.Close()
					return
				}
			case code := <-client.exitCh:
				// Drain any buffered output written right before exit.
				for {
					select {
					case data := <-client.ch:
						_ = r.send(guestproto.Response{Type: guestproto.RespStdout, Data: data})
					default:
						_ = r.send(guestproto.Response{Type: guestproto.RespExit, ExitCode: code})
						conn.SetReadDeadline(time.Now())
						return
					}
				}
			case <-stopWrite:
				return
			}
		}
	}()

	for {
		var in guestproto.Input
		if err := wire.Read(conn, &in); err != nil {
			break
		}
		switch in.Type {
		case guestproto.InputStdin:
			t.mu.Lock()
			curTTY := t.tty
			if len(in.Data) > 0 {
				t.lastInput = time.Now().Unix()
			}
			t.mu.Unlock()
			if curTTY != nil && len(in.Data) > 0 {
				_, _ = curTTY.Write(in.Data)
			}
		case guestproto.InputResize:
			t.mu.Lock()
			curTTY := t.tty
			if curTTY != nil && in.Rows > 0 && in.Cols > 0 &&
				(in.Rows != t.rows || in.Cols != t.cols) {
				_ = pty.Setsize(curTTY, &pty.Winsize{Rows: uint16(in.Rows), Cols: uint16(in.Cols)})
				t.rows, t.cols = in.Rows, in.Cols
				t.resizedAt = time.Now().Unix()
			}
			t.mu.Unlock()
		case guestproto.InputVisibility:
			t.mu.Lock()
			client.visibility = in.Visibility
			t.mu.Unlock()
		case guestproto.InputEOF: // a terminal has none; detaching is closing the stream
		case guestproto.InputAck, guestproto.InputDone: // a command's
		}
	}
	close(stopWrite)
	<-writeDone
	return nil
}

func (t *managedThread) status() guestproto.ThreadStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	viewed := false
	for c := range t.clients {
		if c.visibility == "" {
			viewed = true
			break
		}
	}
	return guestproto.ThreadStatus{
		N:          t.n,
		Dead:       t.dead,
		LastOutput: t.lastOutput,
		LastInput:  t.lastInput,
		Bell:       t.bell && t.bellAt > 0 && t.bellAt >= t.lastOutput,
		BellAt:     t.bellAt,
		Redraw:     t.resizedAt > 0 && t.lastOutput <= t.resizedAt+1,
		Viewed:     viewed,
		Agent:      t.agent,
		Autonomy:   t.autonomy,
		Prompt:     t.prompt,
		Name:       t.name,
		Created:    t.created,
		Title:      t.title,
		Dir:        t.dir,
	}
}

func (m *ptyManager) snapshot() (threads []guestproto.ThreadStatus, clients int) {
	m.mu.Lock()
	list := make([]*managedThread, 0, len(m.threads))
	for _, t := range m.threads {
		list = append(list, t)
	}
	m.mu.Unlock()

	slices.SortFunc(list, func(a, b *managedThread) int { return a.n - b.n })
	for _, t := range list {
		t.mu.Lock()
		clients += len(t.clients)
		t.mu.Unlock()
		threads = append(threads, t.status())
	}
	return threads, clients
}

func (m *ptyManager) persist() {
	if m.statePath == "" {
		return
	}
	m.mu.Lock()
	s := savedThreads{Last: m.last}
	list := make([]*managedThread, 0, len(m.threads))
	for _, t := range m.threads {
		list = append(list, t)
	}
	m.mu.Unlock()
	slices.SortFunc(list, func(a, b *managedThread) int { return a.n - b.n })
	for _, t := range list {
		ts := t.status()
		if ts.Agent != "" {
			s.Threads = append(s.Threads, ts)
		}
	}
	saveThreadsTo(m.statePath, s)
}

func (m *ptyManager) restoreFromDisk() {
	if m.statePath == "" {
		return
	}
	s, ok := loadSavedThreads(m.statePath)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.Last > m.last {
		m.last = s.Last
	}
	for _, ts := range s.Threads {
		if ts.N <= 0 {
			continue
		}
		if ts.N > m.last {
			m.last = ts.N
		}
		if _, exists := m.threads[ts.N]; exists {
			continue
		}
		m.threads[ts.N] = &managedThread{
			n:        ts.N,
			agent:    ts.Agent,
			autonomy: ts.Autonomy,
			prompt:   ts.Prompt,
			name:     ts.Name,
			dir:      ts.Dir,
			created:  ts.Created,
			keep:     true,
			dead:     true,
			scroll:   newRingBuffer(defaultScrollbackBytes),
			clients:  map[*attachClient]struct{}{},
		}
	}
}
