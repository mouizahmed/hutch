package server

import (
	"cmp"
	"context"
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

func (s *Server) startThread(ctx context.Context, p api.ThreadParams, pick bool) (api.Thread, error) {
	cfg, err := s.boxSettings(p.Box)
	if err != nil {
		return api.Thread{}, err
	}
	if p.Agent == "" && p.Cmd == "" {
		p.Agent = s.defaultAgent(p.Box, cfg)
	}
	p.Autonomy = cmp.Or(p.Autonomy, agents.Autonomy(cfg.String("autonomy")))
	if p.Cmd == "" && p.Resume == "" && !pick {
		p.Model = s.defaultModel(p.Box, p.Agent, p.Provider, p.Model)
	}
	if p.Autonomy, err = agents.ParseAutonomy(p.Autonomy); err != nil {
		return api.Thread{}, rpc.Errorf(rpc.Invalid, "%w", err)
	}
	set := s.adapters()
	b, err := s.store.box(p.Box)
	if err != nil {
		return api.Thread{}, err
	}
	effort := ""
	if p.Cmd == "" {
		if effort, err = s.threadEffort(ctx, s.boxProfile(p.Box), p.Agent, p.Provider, p.Model, p.ReasoningEffort, p.Resume != "" || pick); err != nil {
			return api.Thread{}, err
		}
	}
	dir, err := threadDir(b, p.Dir)
	if err != nil {
		return api.Thread{}, err
	}
	if p.Provider != "" && p.Cmd != "" {
		return api.Thread{}, fmt.Errorf("a command takes no provider: give one or the other")
	}
	launch, err := s.threadProvider(ctx, p.Box, p.Agent, p.Provider, p.Model, effort, set)
	if err != nil {
		return api.Thread{}, err
	}
	var effortFlags []string
	if a := set[p.Agent]; a != nil && p.Cmd == "" {
		launch.model, effortFlags = a.Effort(launch.model, effort)
	}
	var argv []string
	if pick {
		argv, err = set.PickArgv(p.Agent, p.Autonomy)
		argv = append(argv, effortFlags...)
	} else if p.Resume != "" {
		argv, err = set.ResumeArgv(p.Agent, p.Autonomy, p.Resume)
		if len(launch.files) > 0 {
			argv = append(argv, launch.args...)
		}
		argv = append(argv, effortFlags...)
	} else {
		model, flags := launch.model, launch.args
		if launch.interactiveModelInEnv {
			model, flags = "", append(flags, set[p.Agent].ModelEnvFlags...)
		}
		argv, err = set.Argv(p.Agent, p.Cmd, p.Prompt, p.Autonomy, model, slices.Concat(flags, effortFlags)...)
	}
	if err != nil {
		return api.Thread{}, err
	}
	if len(argv) == 0 {
		return api.Thread{}, fmt.Errorf("the %s adapter has an empty start command", p.Agent)
	}
	agent := p.Agent
	if p.Cmd != "" {
		agent = ""
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return api.Thread{}, err
	}
	// Checked before the start: behind an env prefix a missing agent isn't an
	// exec error, only a thread that exits at once.
	if p.Cmd == "" && !s.hasCommand(ctx, w, p.Box, argv[0]) {
		return api.Thread{}, notInstalled(p.Agent, p.Box)
	}
	if err := s.writeFiles(ctx, w, p.Box, p.Files); err != nil {
		return api.Thread{}, fmt.Errorf("session files: %w", err)
	}
	if err := s.writeFiles(ctx, w, p.Box, launch.files); err != nil {
		return api.Thread{}, fmt.Errorf("provider files: %w", err)
	}
	if launch.claudeAgent {
		if err := s.loginClaudeAgent(ctx, w, p.Box, s.boxProfile(p.Box)); err != nil {
			return api.Thread{}, err
		}
	}
	if argv, err = s.withLogin(ctx, w, p.Box, agent, set, launch.env, argv); err != nil {
		return api.Thread{}, err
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
				return api.Thread{}, notInstalled(p.Agent, p.Box)
			}
		}
		return api.Thread{}, err
	}
	if ts == nil || ts.N <= 0 {
		return api.Thread{}, fmt.Errorf("guest returned invalid thread status")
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

// "" for a command; argv carries the agent's own API keys, not another agent's, and then env.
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

func (s *Server) threadRm(ctx context.Context, box string, n int) error {
	b, _, err := s.thread(box, n)
	if err != nil {
		return err
	}
	w, err := s.awake(ctx, box)
	if err != nil {
		return err
	}
	_, _ = s.threadOp(ctx, w, box, guestproto.ThreadOp{Op: guestproto.ThreadRm, N: n})
	s.store.event(box, api.ThreadRm, strconv.Itoa(n))
	s.dropThread(b, n)
	return nil
}

func (s *Server) threadRename(ctx context.Context, box string, n int, title string) error {
	name := strings.TrimSpace(title)
	if name == "" {
		return fmt.Errorf("empty name")
	}
	if _, _, err := s.thread(box, n); err != nil {
		return err
	}
	w, err := s.awake(ctx, box)
	if err != nil {
		return err
	}
	_, err = s.threadOp(ctx, w, box, guestproto.ThreadOp{Op: guestproto.ThreadRename, N: n, Name: name})
	return err
}

// threadResume runs the agent's picker in a thread whose agent exited. With
// p.Restart one still running is restarted on it too, which takes a new thread:
// a box's hutch-guest resumes only an agent that exited.
func (s *Server) threadResume(ctx context.Context, p api.ThreadTarget) (api.Thread, error) {
	b, t, err := s.thread(p.Box, p.N)
	if err != nil {
		return api.Thread{}, err
	}
	if t.Agent == "" {
		return api.Thread{}, rpc.Errorf(rpc.NotAnAgent, "%s/%d runs a command, not an agent", p.Box, p.N)
	}
	set := s.adapters()
	argv, err := set.PickArgv(t.Agent, t.Autonomy)
	if err != nil {
		return api.Thread{}, err
	}
	if a := set[t.Agent]; a != nil {
		effort, err := s.threadEffort(ctx, s.boxProfile(p.Box), t.Agent, "", "", "", true)
		if err != nil {
			return api.Thread{}, err
		}
		_, flags := a.Effort("", effort)
		argv = append(argv, flags...)
	}
	w, err := s.awake(ctx, p.Box)
	if err != nil {
		return api.Thread{}, err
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
			return api.Thread{}, err
		}
		if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{Op: guestproto.ThreadRm, N: p.N}); err != nil {
			return api.Thread{}, fmt.Errorf("%s/%d is open, but %s/%d couldn't be closed: %w", p.Box, nt.N, p.Box, p.N, err)
		}
		s.store.event(p.Box, api.ThreadRm, strconv.Itoa(p.N))
		if b, err := s.store.box(p.Box); err == nil {
			s.dropThread(b, p.N)
		}
		return nt, nil
	}
	if argv, err = s.withLogin(ctx, w, p.Box, t.Agent, set, nil, argv); err != nil {
		return api.Thread{}, err
	}
	if _, err := s.threadOp(ctx, w, p.Box, guestproto.ThreadOp{
		Op:   guestproto.ThreadResume,
		N:    p.N,
		Argv: argv,
		User: "dev",
		Dir:  dir,
	}); err != nil {
		return api.Thread{}, err
	}
	s.store.event(p.Box, api.ThreadResume, strconv.Itoa(p.N))
	return t, nil
}

func (s *Server) threadSend(ctx context.Context, box string, n int, message string) error {
	w, err := s.awake(ctx, box)
	if err != nil {
		return err
	}
	s.resetVerify(box, n) // your message starts a new round
	if _, err := s.threadOp(ctx, w, box, guestproto.ThreadOp{Op: guestproto.ThreadSend, N: n, Message: message}); err != nil {
		if rpc.KindOf(err) == rpc.ThreadExited {
			return rpc.Errorf(rpc.ThreadExited, "the agent in %s/%d exited; open that terminal to resume it", box, n)
		}
		return err
	}
	return nil
}

func notInstalled(agent, box string) error {
	return fmt.Errorf("%s isn't installed in box %s: use an environment template that installs it, or start a shell there", agent, box)
}
