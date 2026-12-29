package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func headlessRunCommand() *cobra.Command {
	var (
		agent    string
		model    string
		effort   string
		provider string
		autonomy string
		resume   string
		dir      string
		jsonOut  bool
	)

	var push pushOpts
	cmd := &cobra.Command{
		Use:   `run <box> "<prompt>" | run --push <dir> [flags] -- <command> [args...]`,
		Short: "Run a coding agent headlessly in a box, or a command in a throwaway box",
		Long: `Run a coding agent headlessly in a box and stream structured output.

With --push, run a command in a new box instead: create the box, copy <dir> into
/workspace (in a Git checkout, only the files .gitignore keeps; elsewhere all but
.git), run the command there with its output streamed, exit with its exit code,
and remove the box. --keep leaves the box. Ctrl-C stops the command and removes
the box too.

  hutch run --push . -- make test`,
		GroupID: "boxes",
		Args: func(cmd *cobra.Command, args []string) error {
			if push.dir != "" {
				if len(args) == 0 {
					return errors.New("--push needs a command: hutch run --push <dir> -- <command> [args...]")
				}
				return nil
			}
			return cobra.ExactArgs(2)(cmd, args)
		},
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if push.dir != "" {
				push.workdir = dir
				return runPushed(ctx, sess, push, args, os.Stdout, os.Stderr)
			}
			p := api.RunParams{
				ID:     args[0],
				Prompt: args[1],
				Agent:  agent,
				Model:  model,

				ReasoningEffort: effort,
				Provider:        provider,
				Autonomy:        agents.Autonomy(autonomy),
				SessionID:       resume,
				Dir:             dir,
			}
			return executeHeadlessRun(ctx, sess, p, os.Stdout, os.Stderr, jsonOut)
		}),
	}

	cmd.Flags().StringVar(&push.dir, "push", "", "run the command after -- in a new box with this folder copied into /workspace, then remove the box")
	cmd.Flags().StringVar(&push.name, "name", "", "with --push: the box's name (default: generated)")
	cmd.Flags().StringVar(&push.from, "from", "", "with --push: box to copy, running or asleep, or snapshot to start from (default: the base image)")
	cmd.Flags().StringVar(&push.image, "image", "", "with --push: cold boot from this image on the machine instead")
	push.size.register(cmd, "with --push and --image or --from: vCPUs (default: the source's; with --image, as for hutch new)", "with --push and --image or --from: memory, like 8G (default: the source's; with --image, as for hutch new)")
	cmd.Flags().StringVar(&push.on, "on", "", "with --push: the machine to start the box on")
	cmd.Flags().BoolVar(&push.keep, "keep", false, "with --push: leave the box when the command ends")
	cmd.Flags().StringVar(&push.profile, "profile", "", "with --push: credential profile the box's logins come from (default: the default profile)")
	cmd.MarkFlagsMutuallyExclusive("from", "image")
	cmd.Flags().StringVar(&agent, "agent", "", "agent to run: "+strings.Join(agents.Builtin().Names(), ", ")+" (default: the environment's default_agent, else the credential profile's)")
	cmd.Flags().StringVar(&model, "model", "", "the agent's model (default: the box's credential profile's for the agent, else the agent's own)")
	cmd.Flags().StringVar(&effort, "reasoning-effort", "", "how hard the model thinks, as hutch models lists its levels (default: the box's credential profile's for the agent, else the agent's own)")
	cmd.Flags().StringVar(&provider, "provider", "", "built-in or custom provider (see hutch auth status)")
	cmd.Flags().StringVar(&autonomy, "autonomy", "", "agent autonomy mode: full or ask (default: your autonomy setting and the environment's)")
	cmd.Flags().StringVar(&resume, "resume", "", "resume an existing headless agent session ID")
	cmd.Flags().StringVar(&dir, "dir", "", "subdirectory inside /workspace to run in (with --push, of the copied folder)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit newline-delimited JSON of each headless event on stdout")

	return cmd
}

func executeHeadlessRun(ctx context.Context, sess *yamux.Session, p api.RunParams, stdout, stderr io.Writer, jsonOut bool) error {
	conn, err := rpc.OpenStream(ctx, sess, api.BoxRun, p)
	if err != nil {
		return err
	}
	defer conn.Close()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	formatter := newHeadlessFormatter(stdout, stderr, jsonOut)
	for {
		var frame struct {
			headless.Event
			Error string `json:"error"`
		}
		if err := wire.Read(conn, &frame); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if string(frame.Type) == rpc.FrameError && frame.Error != "" && frame.Text == "" {
			return errors.New(frame.Error)
		}
		if err := formatter.WriteEvent(frame.Event); err != nil {
			return err
		}
	}

	if formatter.hasExit && formatter.exitCode != 0 {
		return exitError(formatter.exitCode)
	}
	return nil
}

type headlessFormatter struct {
	stdout      io.Writer
	stderr      io.Writer
	jsonOut     bool
	printedText bool
	sessionID   string
	exitCode    int
	hasExit     bool
}

func newHeadlessFormatter(stdout, stderr io.Writer, jsonOut bool) *headlessFormatter {
	return &headlessFormatter{
		stdout:  stdout,
		stderr:  stderr,
		jsonOut: jsonOut,
	}
}

func (f *headlessFormatter) WriteEvent(ev headless.Event) error {
	if ev.SessionID != "" {
		f.sessionID = ev.SessionID
	}
	if ev.Type == headless.EventExit && ev.ExitCode != nil {
		f.exitCode = *ev.ExitCode
		f.hasExit = true
	}

	if f.jsonOut {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(f.stdout, "%s\n", b)
		return err
	}

	// What an agent prints is the box's: escape sequences in it (clipboard
	// writes, fake links, retitling) must not reach this terminal.
	ev.Text, ev.ToolName, ev.SessionID = termSafe(ev.Text), termSafe(ev.ToolName), termSafe(ev.SessionID)
	switch ev.Type {
	case headless.EventSession:
		if ev.SessionID != "" {
			_, err := fmt.Fprintf(f.stderr, "[session %s]\n", ev.SessionID)
			return err
		}
	case headless.EventText:
		if ev.Text != "" {
			f.printedText = true
			if strings.HasSuffix(ev.Text, "\n") {
				_, err := io.WriteString(f.stdout, ev.Text)
				return err
			}
			_, err := fmt.Fprintln(f.stdout, ev.Text)
			return err
		}
	case headless.EventToolUse:
		if ev.ToolName != "" {
			_, err := fmt.Fprintf(f.stderr, "[tool] %s\n", ev.ToolName)
			return err
		}
	case headless.EventStderr:
		if ev.Text != "" {
			if strings.HasSuffix(ev.Text, "\n") {
				_, err := io.WriteString(f.stderr, ev.Text)
				return err
			}
			_, err := fmt.Fprintln(f.stderr, ev.Text)
			return err
		}
	case headless.EventError:
		if ev.Text != "" {
			_, err := fmt.Fprintf(f.stderr, "error: %s\n", strings.TrimSuffix(ev.Text, "\n"))
			return err
		}
	case headless.EventResult:
		if ev.Text != "" && !f.printedText {
			f.printedText = true
			if strings.HasSuffix(ev.Text, "\n") {
				if _, err := io.WriteString(f.stdout, ev.Text); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprintln(f.stdout, ev.Text); err != nil {
					return err
				}
			}
		}
		var parts []string
		sid := ev.SessionID
		if sid == "" {
			sid = f.sessionID
		}
		if sid != "" {
			parts = append(parts, "session="+sid)
		}
		if ev.Usage != nil {
			if ev.Usage.InputTokens > 0 || ev.Usage.OutputTokens > 0 {
				parts = append(parts, fmt.Sprintf("tokens=%d/%d", ev.Usage.InputTokens, ev.Usage.OutputTokens))
			}
			if ev.Usage.CostUSD > 0 {
				parts = append(parts, fmt.Sprintf("cost=$%.4f", ev.Usage.CostUSD))
			}
		}
		if len(parts) > 0 {
			_, err := fmt.Fprintf(f.stderr, "[done] %s\n", strings.Join(parts, " "))
			return err
		}
	case headless.EventThinking, headless.EventToolResult, headless.EventExit:
		// Nothing to do for these.
	}
	return nil
}

// Box-made text must not drive the terminal it's printed on.
func termSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}
