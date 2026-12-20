package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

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
	return s.startThread(ctx, p, false)
}

// startThread opens a thread, on the agent's conversation picker with pick.
func (s *Server) startThread(ctx context.Context, p api.ThreadParams, pick bool) (any, error) {
	// The API's POST /v1/boxes/{id}/threads can name no agent; the CLI and
	// box creation name one already.
	if p.Agent == "" && p.Cmd == "" {
		p.Agent = s.defaultAgent(p.Box)
	}
	if p.Cmd == "" && p.Resume == "" && !pick {
		p.Model = s.defaultModel(p.Box, p.Agent, p.Provider, p.Model)
	}
	var err error
	if p.Autonomy, err = agents.ParseAutonomy(p.Autonomy); err != nil {
		return nil, rpc.Errorf(rpc.Invalid, "%w", err)
	}
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	b, err := s.store.box(p.Box)
	if err != nil {
		return nil, err
	}
	dir, err := threadDir(b, p.Dir)
	if err != nil {
		return nil, err
	}
	if p.Provider != "" && p.Cmd != "" {
		return nil, fmt.Errorf("--provider cannot be combined with --cmd")
	}
	launch, err := s.threadProvider(ctx, p.Box, p.Agent, p.Provider, p.Model, set)
	if err != nil {
		return nil, err
	}
	var argv []string
	if pick {
		argv, err = set.PickArgv(p.Agent, p.Autonomy)
	} else if p.Resume != "" {
		argv, err = set.ResumeArgv(p.Agent, p.Autonomy, p.Resume)
		if len(launch.files) > 0 {
			argv = append(argv, launch.args...)
		}
	} else {
		model, flags := launch.model, launch.args
		if launch.interactiveModelInEnv {
			model, flags = "", append(flags, set[p.Agent].ModelEnvFlags...)
		}
		argv, err = set.Argv(p.Agent, p.Cmd, p.Prompt, p.Autonomy, model, flags...)
	}
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("the %s adapter has an empty start command", p.Agent)
	}
	agent := p.Agent
	if p.Cmd != "" {
		agent = ""
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return nil, err
	}
	// Checked before the start: behind an env prefix a missing agent isn't an
	// exec error, only a thread that exits at once.
	if p.Cmd == "" && !s.hasCommand(ctx, w, p.Box, argv[0]) {
		return nil, notInstalled(p.Agent, p.Box)
	}
	if err := s.writeFiles(ctx, w, p.Box, p.Files); err != nil {
		return nil, fmt.Errorf("session files: %w", err)
	}
	if err := s.writeFiles(ctx, w, p.Box, launch.files); err != nil {
		return nil, fmt.Errorf("provider files: %w", err)
	}
	if launch.claudeAgent {
		if err := s.loginClaudeAgent(ctx, w, p.Box, s.boxProfile(p.Box)); err != nil {
			return nil, err
		}
	}
	if argv, err = s.withLogin(ctx, w, p.Box, agent, set, launch.env, argv); err != nil {
		return nil, err
	}
	prompt := agents.Title(p.Agent, p.Cmd, p.Prompt)
	if p.Resume != "" {
		prompt = p.Agent + " session from your laptop"
	}
	created := time.Now().UTC().Truncate(time.Second)
	ts, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{
		Op:       guestproto.ThreadNew,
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
				return nil, notInstalled(p.Agent, p.Box)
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

// withLogin readies a box's login for agent, "" for a command, and returns argv
// with the environment that gives the agent its own API keys, not another
// agent's, and then env.
func (s *Server) withLogin(ctx context.Context, w *workerConn, box, agent string, set agents.Set, env, argv []string) ([]string, error) {
	s.readyAgent(ctx, w, box, agent)
	var unset []string
	if agent != "" {
		creds, err := s.store.boxCredentials(box)
		if err != nil {
			return nil, err
		}
		if _, unset, err = s.providerEnv(creds, set[agent]); err != nil {
			return nil, err
		}
		if argv, err = s.standaloneOpenCode(creds, set[agent], argv); err != nil {
			return nil, err
		}
	}
	if len(env) == 0 && len(unset) == 0 {
		return argv, nil
	}
	pre := []string{"env"}
	for _, n := range unset {
		pre = append(pre, "-u", n)
	}
	// The provider's variables come after: a custom provider still wins.
	return slices.Concat(pre, env, argv), nil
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
	return b, api.Thread{}, rpc.Errorf(rpc.NotFound, "no thread %s/%d", box, n)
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
	_, _ = s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: guestproto.ThreadRm, N: p.N})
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
	_, err = s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: guestproto.ThreadRename, N: p.N, Name: name})
	return nil, err
}

// threadResume runs the agent's picker in a thread whose agent exited. With
// p.Restart one still running is restarted on it too, which takes a new thread:
// a box's hutch-guest resumes only an agent that exited.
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
		return nil, rpc.Errorf(rpc.NotAnAgent, "%s/%d runs a command, not an agent", p.Box, p.N)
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
	if p.Restart && t.State != api.ThreadExited {
		nt, err := s.startThread(ctx, api.ThreadParams{Box: p.Box, Agent: t.Agent, Autonomy: t.Autonomy, Prompt: t.Title, Dir: dir}, true)
		if err != nil {
			return nil, err
		}
		if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: guestproto.ThreadRm, N: p.N}); err != nil {
			return nil, fmt.Errorf("%s/%d is open, but %s/%d couldn't be closed: %w", p.Box, nt.(api.Thread).N, p.Box, p.N, err)
		}
		s.store.event(p.Box, api.ThreadRm, strconv.Itoa(p.N))
		if b, err := s.store.box(p.Box); err == nil {
			s.dropThread(b, p.N)
		}
		return nt, nil
	}
	if argv, err = s.withLogin(ctx, w, p.Box, t.Agent, set, nil, argv); err != nil {
		return nil, err
	}
	if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{
		Op:   guestproto.ThreadResume,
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
	if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: guestproto.ThreadSend, N: p.N, Message: p.Message}); err != nil {
		if rpc.KindOf(err) == rpc.ThreadExited {
			return nil, rpc.Errorf(rpc.ThreadExited, "the agent in %s/%d exited; open it to resume (hutch attach %s/%d)", p.Box, p.N, p.Box, p.N)
		}
		return nil, err
	}
	return nil, nil
}

func notInstalled(agent, box string) error {
	return fmt.Errorf("%s isn't installed in box %s: use a project template that installs it, or start a shell with hutch terminal %s --cmd bash", agent, box, box)
}
