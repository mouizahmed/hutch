package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Detached commands are kept in hutchd's memory, so they are gone when it
// restarts. Each output stream keeps its first commandOutputBytes; the rest is
// dropped and Truncated says so. The newest commandsKept commands are kept
// (finished ones go first), and at most commandsRunning run at once.
const (
	commandOutputBytes = 1 << 20
	commandsKept       = 256
	commandsRunning    = 64
)

type command struct {
	mu             sync.Mutex
	c              api.Command
	stdout, stderr []byte
}

type commandTable struct {
	mu     sync.Mutex
	m      map[string]*command
	order  []string // oldest first
	active map[*api.RunningCommand]struct{}
}

func (s *Server) trackCommand(p api.ExecParams, id string) func() {
	executable := "(unknown)"
	if len(p.Argv) > 0 {
		executable = path.Base(p.Argv[0])
	}
	c := &api.RunningCommand{Box: p.ID, Executable: executable, ID: id}
	s.cmds.mu.Lock()
	if s.cmds.active == nil {
		s.cmds.active = make(map[*api.RunningCommand]struct{})
	}
	s.cmds.active[c] = struct{}{}
	s.cmds.mu.Unlock()
	return func() {
		s.cmds.mu.Lock()
		delete(s.cmds.active, c)
		s.cmds.mu.Unlock()
	}
}

func (s *Server) httpUpgradeCommands(w http.ResponseWriter, _ *http.Request, tok *api.APIToken) {
	commands := []api.RunningCommand{}
	s.cmds.mu.Lock()
	for c := range s.cmds.active {
		if tok.AllowsBox(c.Box) {
			commands = append(commands, *c)
		}
	}
	s.cmds.mu.Unlock()
	slices.SortFunc(commands, func(a, b api.RunningCommand) int {
		return cmp.Or(cmp.Compare(a.Box, b.Box), cmp.Compare(a.Executable, b.Executable), cmp.Compare(a.ID, b.ID))
	})
	writeJSON(w, http.StatusOK, commands)
}

// snapshot is the command as it is now.
func (c *command) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.c.Status == api.CommandRunning
}

func (c *command) snapshot() api.Command {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.c
	out.Stdout, out.Stderr = string(c.stdout), string(c.stderr)
	return out
}

// output is a writer onto one of the command's output streams.
type commandOutput struct {
	c      *command
	stderr bool
}

func (o commandOutput) Write(b []byte) (int, error) {
	o.c.mu.Lock()
	defer o.c.mu.Unlock()
	buf := &o.c.stdout
	if o.stderr {
		buf = &o.c.stderr
	}
	n := len(b)
	if room := commandOutputBytes - len(*buf); n > room {
		o.c.c.Truncated = true
		b = b[:room]
	}
	*buf = append(*buf, b...)
	return n, nil
}

func (t *commandTable) add(box string) (*command, error) {
	id := make([]byte, 8)
	rand.Read(id)
	c := &command{c: api.Command{ID: "cmd_" + hex.EncodeToString(id), Box: box, Status: api.CommandRunning, Started: time.Now().UTC()}}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]*command{}
	}
	running := 0
	for _, o := range t.m {
		if o.running() {
			running++
		}
	}
	if running >= commandsRunning {
		return nil, rpc.Errorf(rpc.Conflict, "%d detached commands are already running", commandsRunning)
	}
	for i := 0; len(t.m) >= commandsKept && i < len(t.order); i++ {
		if !t.m[t.order[i]].running() {
			delete(t.m, t.order[i])
			t.order = append(t.order[:i], t.order[i+1:]...)
			i--
		}
	}
	t.m[c.c.ID] = c
	t.order = append(t.order, c.c.ID)
	return c, nil
}

// startCommand runs p in its box without waiting for it: the returned command
// is running, and getCommand reads it later. A timeout of 0 is none.
func (s *Server) startCommand(ctx context.Context, p api.ExecParams, stdin []byte, timeoutSec int) (api.Command, error) {
	if _, err := s.awake(ctx, p.ID); err != nil {
		return api.Command{}, err
	}
	c, err := s.cmds.add(p.ID)
	if err != nil {
		return api.Command{}, err
	}
	untrack := s.trackCommand(p, c.c.ID)
	go func() {
		code, timedOut, err := s.runExec(context.Background(), p, stdin, time.Duration(timeoutSec)*time.Second,
			commandOutput{c: c}, commandOutput{c: c, stderr: true})
		untrack()
		now := time.Now().UTC()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.c.Finished = &now
		switch {
		case err != nil:
			c.c.Status, c.c.Error = api.CommandFailed, err.Error()
		case timedOut:
			c.c.Status, c.c.ExitCode = api.CommandTimedOut, code
		default:
			c.c.Status, c.c.ExitCode = api.CommandExited, code
		}
	}()
	return c.snapshot(), nil
}

// startCommandHTTP is startCommand for an HTTP or MCP request.
func (s *Server) startCommandHTTP(ctx context.Context, id string, req execHTTPRequest) (api.Command, error) {
	p, err := req.params(id)
	if err != nil {
		return api.Command{}, err
	}
	return s.startCommand(ctx, p, []byte(req.Stdin), req.Timeout)
}

func (s *Server) getCommand(box, id string) (api.Command, error) {
	s.cmds.mu.Lock()
	c := s.cmds.m[id]
	s.cmds.mu.Unlock()
	if c == nil || c.c.Box != box {
		return api.Command{}, rpc.Errorf(rpc.NotFound, "no command %q in box %q", id, box)
	}
	return c.snapshot(), nil
}

func (s *Server) boxExecDetach(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.DetachParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if len(p.Argv) == 0 {
		return nil, rpc.Errorf(rpc.Invalid, "a command is required")
	}
	return s.startCommand(ctx, p.ExecParams, p.Stdin, p.TimeoutSec)
}

func (s *Server) boxCommand(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.CommandParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.getCommand(p.Box, p.ID)
}
