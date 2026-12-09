package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// boxRun runs argv in a box as dev and returns its stdout.
func (s *Server) boxRun(ctx context.Context, w *workerConn, box string, argv ...string) (string, int, error) {
	var stdout, stderr bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{ID: box, Argv: argv}, &stdout, &stderr)
	if err != nil {
		return "", code, err
	}
	if code != 0 && stderr.Len() > 0 {
		return stdout.String(), code, fmt.Errorf("%s: %s", argv[0], strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), code, nil
}

func (s *Server) threadOp(ctx context.Context, w *workerConn, box string, op guestproto.ThreadOp) (*guestproto.ThreadStatus, error) {
	var ts *guestproto.ThreadStatus
	err := rpc.Call(ctx, w.sess, api.BoxThreadOp, api.ThreadOpParams{ID: box, Op: op}, &ts)
	return ts, err
}

func (s *Server) threadNew(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ThreadParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if p.Agent == "" && p.Cmd == "" {
		p.Agent = "claude"
	}
	if p.Autonomy == "" {
		p.Autonomy = "full"
	}
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	var argv []string
	if p.Resume != "" {
		argv, err = set.ResumeArgv(p.Agent, p.Autonomy, p.Resume)
	} else {
		argv, err = set.Argv(p.Agent, p.Cmd, p.Prompt, p.Autonomy, p.Model)
	}
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("the %s adapter has an empty start command", p.Agent)
	}
	b, err := s.store.box(p.Box)
	if err != nil {
		return nil, err
	}
	dir, err := threadDir(b, p.Dir)
	if err != nil {
		return nil, err
	}
	var providerEnv []string
	if p.Provider != "" {
		if p.Cmd != "" {
			return nil, fmt.Errorf("--provider cannot be combined with --cmd")
		}
		providerEnv, err = s.threadProviderEnv(ctx, p.Box, p.Agent, p.Provider, set)
		if err != nil {
			return nil, err
		}
	}
	agent := p.Agent
	if p.Cmd != "" {
		agent = ""
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	if err := s.writeFiles(ctx, w, p.Box, p.Files); err != nil {
		return nil, fmt.Errorf("session files: %w", err)
	}
	if len(providerEnv) > 0 {
		argv = append(append([]string{"env"}, providerEnv...), argv...)
	}
	prompt := agents.Title(p.Agent, p.Cmd, p.Prompt)
	if p.Resume != "" {
		prompt = p.Agent + " session from your laptop"
	}
	created := time.Now().UTC().Truncate(time.Second)
	ts, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{
		Op:       "new",
		Argv:     argv,
		User:     "dev",
		Dir:      dir,
		Agent:    agent,
		Autonomy: p.Autonomy,
		Prompt:   prompt,
		Created:  created.Unix(),
		Keep:     agent != "",
		Rows:     p.Rows,
		Cols:     p.Cols,
	})
	if err != nil {
		if p.Cmd == "" {
			msg := err.Error()
			if strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory") {
				return nil, fmt.Errorf("%s isn't installed in box %s: use a project template that installs it, or start a shell with hutch terminal %s --cmd bash", p.Agent, p.Box, p.Box)
			}
		}
		return nil, err
	}
	if ts == nil || ts.N <= 0 {
		return nil, fmt.Errorf("guest returned invalid thread status")
	}
	n := ts.N
	th := api.Thread{Box: p.Box, N: n, Agent: agent, Autonomy: p.Autonomy, Title: prompt, Created: created, Dir: dir}
	// Cache the new thread immediately so attach/rename/rm work before the next poll.
	if cur, cerr := s.store.box(p.Box); cerr == nil {
		updated := make([]api.Thread, 0, len(cur.Threads)+1)
		for _, existing := range cur.Threads {
			if existing.N != n {
				updated = append(updated, existing)
			}
		}
		updated = append(updated, th)
		_ = s.store.setThreads(p.Box, updated)
		s.changed()
	}
	s.store.event(p.Box, api.ThreadNew, fmt.Sprintf("%d %s", n, prompt))
	return th, nil
}

// thread is a box's thread as it last reported it.
func (s *Server) thread(box string, n int) (api.Box, api.Thread, error) {
	b, err := s.store.box(box)
	if err != nil {
		return b, api.Thread{}, err
	}
	for _, t := range b.Threads {
		if t.N == n {
			return b, t, nil
		}
	}
	return b, api.Thread{}, fmt.Errorf("no thread %s/%d", box, n)
}

// dropThread takes a thread out of its box's cached list at once, before the next
// report confirms it.
func (s *Server) dropThread(b api.Box, n int) {
	var keep []api.Thread
	for _, t := range b.Threads {
		if t.N != n {
			keep = append(keep, t)
		}
	}
	s.store.setThreads(b.ID, keep)
}

func (s *Server) threadRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ThreadTarget
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	b, _, err := s.thread(p.Box, p.N)
	if err != nil {
		return nil, err
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	_, _ = s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: "rm", N: p.N})
	s.store.event(p.Box, api.ThreadRm, strconv.Itoa(p.N))
	s.dropThread(b, p.N)
	return nil, nil
}

func (s *Server) threadRename(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ThreadTarget
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(p.Title)
	if name == "" {
		return nil, fmt.Errorf("empty name")
	}
	if _, _, err := s.thread(p.Box, p.N); err != nil {
		return nil, err
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	_, err = s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: "rename", N: p.N, Name: name})
	return nil, err
}

// threadResume runs the agent's picker in a thread whose agent exited.
func (s *Server) threadResume(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ThreadTarget
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	b, t, err := s.thread(p.Box, p.N)
	if err != nil {
		return nil, err
	}
	if t.Agent == "" {
		return nil, fmt.Errorf("%s/%d runs a command, not an agent", p.Box, p.N)
	}
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	argv, err := set.PickArgv(t.Agent, t.Autonomy)
	if err != nil {
		return nil, err
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	// Where it started when the box reports that (a worktree, say); the box's
	// path otherwise. The guest prefers its own record of it either way.
	dir, err := threadDir(b, t.Dir)
	if err != nil {
		dir, _ = threadDir(b, "")
	}
	if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{
		Op:   "resume",
		N:    p.N,
		Argv: argv,
		User: "dev",
		Dir:  dir,
	}); err != nil {
		return nil, err
	}
	s.store.event(p.Box, api.ThreadResume, strconv.Itoa(p.N))
	return t, nil
}

func (s *Server) threadSend(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.SendParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	s.resetVerify(p.Box, p.N) // your message starts a new round
	if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: "send", N: p.N, Message: p.Message}); err != nil {
		if strings.Contains(err.Error(), "exited") {
			return nil, fmt.Errorf("the agent in %s/%d exited; open it to resume (hutch attach %s/%d)", p.Box, p.N, p.Box, p.N)
		}
		return nil, err
	}
	return nil, nil
}
