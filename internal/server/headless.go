package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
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
	if set, err := s.adapters(); err != nil || set[agent] == nil || set[agent].Model == "" {
		return ""
	}
	prof, err := s.resolveProfile(s.boxProfile(box))
	if err != nil {
		return ""
	}
	return s.profileModel(prof, agent)
}

// defaultAgent is the agent a box's credential profile runs when none is named.
func (s *Server) defaultAgent(box string) string {
	prof, err := s.resolveProfile(s.boxProfile(box))
	if err != nil {
		return "claude"
	}
	return s.profileDefaultAgent(prof)
}

func (s *Server) runHeadless(ctx context.Context, p api.RunParams, emit func(headless.Event) error) error {
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		return rpc.Errorf(rpc.Invalid, "box id is required")
	}
	if strings.TrimSpace(p.Prompt) == "" {
		return rpc.Errorf(rpc.Invalid, "prompt is required")
	}
	if p.Agent == "" {
		p.Agent = s.defaultAgent(p.ID)
	}
	if p.SessionID == "" {
		p.Model = s.defaultModel(p.ID, p.Agent, p.Provider, p.Model)
	}
	var err error
	if p.Autonomy, err = agents.ParseAutonomy(p.Autonomy); err != nil {
		return rpc.Errorf(rpc.Invalid, "%w", err)
	}

	set, err := s.adapters()
	if err != nil {
		return err
	}
	b, err := s.store.box(p.ID)
	if err != nil {
		return err
	}
	dir, err := threadDir(b, p.Dir)
	if err != nil {
		return err
	}
	launch, err := s.threadProvider(ctx, p.ID, p.Agent, p.Provider, p.Model, set)
	if err != nil {
		return err
	}
	argv, err := s.headlessArgv(p, set, launch)
	if err != nil {
		return err
	}
	format := set.HeadlessFormat(p.Agent)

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

	wc, err := rpc.OpenStream(ctx, w.sess, api.BoxExecIn, api.ExecParams{
		ID:   p.ID,
		Argv: argv,
		User: "dev",
	})
	if err != nil {
		return err
	}
	defer wc.Close()

	stop := context.AfterFunc(ctx, func() { _ = wc.Close() })
	defer stop()

	if err := wire.Write(wc, guestproto.Input{Type: guestproto.InputEOF}); err != nil {
		return err
	}

	scanner := headless.NewLineScanner(format)
	emitAll := func(events []headless.Event) error {
		for _, ev := range events {
			if err := emit(ev); err != nil {
				return err
			}
		}
		return nil
	}

	for {
		var r guestproto.Response
		if err := wire.Read(wc, &r); err != nil {
			if errors.Is(err, io.EOF) {
				if err := emitAll(scanner.Flush()); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		switch r.Type {
		case guestproto.RespStdout:
			if err := emitAll(scanner.Write(r.Data)); err != nil {
				return err
			}
		case guestproto.RespStderr:
			if len(r.Data) > 0 {
				if err := emit(headless.Event{Type: headless.EventStderr, Text: string(r.Data)}); err != nil {
					return err
				}
			}
		case guestproto.RespExit:
			if err := emitAll(scanner.Flush()); err != nil {
				return err
			}
			code := r.ExitCode
			return emit(headless.Event{
				Type:     headless.EventExit,
				ExitCode: &code,
				IsError:  code != 0,
			})
		case guestproto.RespError:
			if err := emitAll(scanner.Flush()); err != nil {
				return err
			}
			_ = emit(headless.Event{
				Type:    headless.EventError,
				Text:    r.Error,
				IsError: true,
			})
			return errors.New(r.Error)
		}
	}
}

func (s *Server) boxRunStream(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.RunParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	return s.runHeadless(ctx, p, func(ev headless.Event) error {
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
	argv, err := set.HeadlessArgv(p.Agent, p.Prompt, p.Autonomy, launch.model, p.SessionID, args...)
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
