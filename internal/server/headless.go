package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// defaultModel is model, or when it's empty and no custom provider is named, the
// model the box's credential profile gives agent. A custom provider's models
// are named its own way, so a provider run keeps the agent's own default; an
// adapter that can't choose a model ignores the setting rather than fail.
func (s *Server) defaultModel(box, agent, provider, model string) string {
	if model != "" || provider != "" {
		return model
	}
	if set := s.adapters(); set[agent] == nil || set[agent].Model == "" {
		return ""
	}
	prof, err := s.resolveProfile(s.boxProfile(box))
	if err != nil {
		return ""
	}
	return s.profileModel(prof, agent)
}

func (s *Server) defaultAgent(box string, cfg *config.Config) string {
	if a := cfg.String("default_agent"); a != "" {
		return a
	}
	prof, err := s.resolveProfile(s.boxProfile(box))
	if err != nil {
		return "claude"
	}
	return s.profileDefaultAgent(prof)
}

// prepareRun is p with the defaults it leaves out filled in, or why it's refused.
func (s *Server) prepareRun(ctx context.Context, p api.RunParams) (api.RunParams, error) {
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		return p, rpc.Errorf(rpc.Invalid, "box id is required")
	}
	if strings.TrimSpace(p.Prompt) == "" {
		return p, rpc.Errorf(rpc.Invalid, "prompt is required")
	}
	cfg, err := s.boxSettings(p.ID)
	if err != nil {
		return p, err
	}
	if p.Agent == "" {
		p.Agent = s.defaultAgent(p.ID, cfg)
	}
	p.Autonomy = cmp.Or(p.Autonomy, agents.Autonomy(cfg.String("autonomy")))
	if p.SessionID == "" {
		p.Model = s.defaultModel(p.ID, p.Agent, p.Provider, p.Model)
	}
	if p.Autonomy, err = agents.ParseAutonomy(p.Autonomy); err != nil {
		return p, rpc.Errorf(rpc.Invalid, "%w", err)
	}
	if p.ReasoningEffort, err = s.threadEffort(ctx, s.boxProfile(p.ID), p.Agent, p.Provider, p.Model, p.ReasoningEffort, p.SessionID != ""); err != nil {
		return p, err
	}
	p.Attachments, err = s.attachedFiles(ctx, p.ID, p.Attachments)
	return p, err
}

const attachedScript = `for p; do
  [ -e "$p" ] || { echo "$p is not in the box"; exit 1; }
  [ -f "$p" ] && [ -r "$p" ] || { echo "$p is not a file the agent can read"; exit 1; }
done`

// attachedFiles is paths in full, or why an agent can't be given one.
func (s *Server) attachedFiles(ctx context.Context, box string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > api.MaxAttachments {
		return nil, rpc.Errorf(rpc.Invalid, "%d attachments: a prompt takes at most %d", len(paths), api.MaxAttachments)
	}
	full := make([]string, len(paths))
	for i, p := range paths {
		full[i] = resolveBoxPath(p)
	}
	res, err := s.execInBox(ctx, box, execHTTPRequest{Argv: append([]string{"sh", "-c", attachedScript, "_"}, full...), User: "dev"})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, rpc.Errorf(rpc.Invalid, "attachment %s", strings.TrimSpace(res.Stdout+res.Stderr))
	}
	return full, nil
}

// agentPrompt is a run's prompt as its agent gets it.
func agentPrompt(p api.RunParams) string {
	if len(p.Attachments) == 0 {
		return p.Prompt
	}
	return p.Prompt + "\n\nRead these attached files:\n- " + strings.Join(p.Attachments, "\n- ")
}

func (s *Server) runHeadless(ctx context.Context, p api.RunParams, emit func(headless.Event) error) error {
	p, err := s.prepareRun(ctx, p)
	if err != nil {
		return err
	}
	set := s.adapters()
	b, err := s.store.box(p.ID)
	if err != nil {
		return err
	}
	dir, err := threadDir(b, p.Dir)
	if err != nil {
		return err
	}
	launch, err := s.threadProvider(ctx, p.ID, p.Agent, p.Provider, p.Model, p.ReasoningEffort, set)
	if err != nil {
		return err
	}
	argv, err := s.headlessArgv(p, set, launch)
	if err != nil {
		return err
	}
	format := set.HeadlessFormat(p.Agent)

	stderr := writerFunc(func(b []byte) (int, error) {
		return len(b), emit(headless.Event{Type: headless.EventStderr, Text: string(b)})
	})
	if err := s.settled(ctx, p.ID, stderr); err != nil {
		return err
	}
	w, err := s.awake(ctx, p.ID)
	if err != nil {
		return err
	}

	if err := s.writeFiles(ctx, w, p.ID, launch.files); err != nil {
		return fmt.Errorf("provider files: %w", err)
	}
	s.readyAgent(ctx, w, p.ID, p.Agent)
	if launch.claudeAgent {
		if err := s.loginClaudeAgent(ctx, w, p.ID, s.boxProfile(p.ID)); err != nil {
			return err
		}
	}

	if dir != "" {
		argv = append([]string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "_", dir}, argv...)
	}

	scanner := headless.NewLineScanner(format)
	// The two streams arrive one at a time, so nothing here is concurrent.
	emitAll := func(events []headless.Event) error {
		for _, ev := range events {
			if err := emit(ev); err != nil {
				return err
			}
		}
		return nil
	}
	code, err := s.exec(ctx, w, api.ExecParams{ID: p.ID, Argv: argv, User: "dev"}, strings.NewReader(""),
		writerFunc(func(b []byte) (int, error) { return len(b), emitAll(scanner.Write(b)) }),
		stderr)
	if ferr := emitAll(scanner.Flush()); err == nil {
		err = ferr
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = emit(headless.Event{Type: headless.EventError, Text: err.Error(), IsError: true})
		return err
	}
	return emit(headless.Event{Type: headless.EventExit, ExitCode: &code, IsError: code != 0})
}

func (s *Server) boxRunStream(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.RunParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	return s.runKept(ctx, p, func(ev headless.Event) error {
		return wire.Write(conn, ev)
	})
}

// headlessArgv is a headless run's command: the agent's headless command, with a
// custom provider's arguments and environment when the run names one, and
// without other agents' API-key variables, as a thread's.
func (s *Server) headlessArgv(p api.RunParams, set agents.Set, launch providerLaunch) ([]string, error) {
	creds, err := s.store.boxCredentials(p.ID)
	if err != nil {
		return nil, err
	}
	args := launch.args
	if launch.interactiveModelInEnv {
		args = append(slices.Clone(args), set[p.Agent].ModelEnvFlags...)
	}
	args, err = s.standaloneOpenCode(creds, set[p.Agent], args)
	if err != nil {
		return nil, err
	}
	model := launch.model
	if a := set[p.Agent]; a != nil {
		var flags []string
		model, flags = a.Effort(model, p.ReasoningEffort)
		args = append(slices.Clone(args), flags...)
	}
	argv, err := set.HeadlessArgv(p.Agent, agentPrompt(p), p.Autonomy, model, p.SessionID, args...)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("the %s adapter has an empty headless command", p.Agent)
	}
	_, unset, err := s.providerEnv(creds, set[p.Agent])
	if err != nil {
		return nil, err
	}
	if len(launch.env) == 0 && len(unset) == 0 {
		return argv, nil
	}
	pre := []string{"env"}
	for _, n := range unset {
		pre = append(pre, "-u", n)
	}
	// The provider's variables come after: a custom provider still wins.
	return append(append(pre, launch.env...), argv...), nil
}
