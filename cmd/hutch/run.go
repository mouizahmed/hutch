package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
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
		detach   bool
		attach   []string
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
			var err error
			if p.Attachments, err = attachFiles(ctx, sess, p.ID, attach); err != nil {
				return err
			}
			if detach {
				var r api.Run
				p.ID = ""
				if err := v1Do(ctx, sess, http.MethodPost, v1Path("boxes", args[0], "run")+"?wake=1", api.DetachedRun{RunParams: p, Detach: true}, &r); err != nil {
					return err
				}
				fmt.Println(r.ID)
				fmt.Fprintf(os.Stderr, "follow it: hutch runs %s %s\n", r.Box, r.ID)
				return nil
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
	cmd.Flags().StringVar(&resume, "resume", "", "resume an existing headless agent session ID (hutch runs lists them)")
	cmd.Flags().StringArrayVar(&attach, "attach", nil, "copy this file into the box for the agent to read with the prompt, like a screenshot (repeatable, at most 10, 32 MiB each)")
	cmd.MarkFlagsMutuallyExclusive("attach", "push")
	cmd.Flags().BoolVar(&detach, "detach", false, "print the run's ID and don't wait for it")
	cmd.MarkFlagsMutuallyExclusive("detach", "push")
	cmd.Flags().StringVar(&dir, "dir", "", "subdirectory inside /workspace to run in (with --push, of the copied folder)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit newline-delimited JSON of each headless event on stdout")
	cmd.MarkFlagsMutuallyExclusive("detach", "json")

	return cmd
}

// attachFiles copies files into box, each to a folder of its own outside the
// repository, and returns their paths there.
func attachFiles(ctx context.Context, sess *yamux.Session, box string, files []string) ([]string, error) {
	if len(files) > api.MaxAttachments {
		return nil, fmt.Errorf("--attach: a prompt takes at most %d files", api.MaxAttachments)
	}
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("--attach: %s is not a file", f)
		}
		if st.Size() > api.MaxUploadBytes {
			return nil, fmt.Errorf("--attach: %s is over %d MiB", f, api.MaxUploadBytes>>20)
		}
	}
	var paths []string
	for _, f := range files {
		to := path.Join(boxHome, ".hutch/attachments", rand.Text(), filepath.Base(f))
		if err := copyIn(ctx, sess, f, box, to); err != nil {
			return nil, err
		}
		paths = append(paths, to)
	}
	return paths, nil
}

func runsCommand() *cobra.Command {
	var stop, asJSON bool
	cmd := &cobra.Command{
		Use:   "runs <box> [run]",
		Short: "List a box's agent runs, or show, follow or stop one",
		Long: `List the prompts sent to a box's agents with hutch run, the console, the API or
MCP, newest first: the last 100, whether the box is awake or not. With a run's
ID, print what the agent said and did, following it while it runs; Ctrl-C stops
following it. Continue one with hutch run <box> "<prompt>" --resume <session>.`,
		GroupID: "boxes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if len(args) == 1 {
				if stop {
					return errors.New("--stop needs a run: hutch runs <box> <run> --stop")
				}
				var runs []api.Run
				if err := v1Do(ctx, sess, http.MethodGet, v1Path("boxes", args[0], "runs"), nil, &runs); err != nil {
					return err
				}
				if asJSON {
					return printJSON(runs)
				}
				if len(runs) == 0 {
					fmt.Println("No agent runs in " + args[0] + ".")
					return nil
				}
				return writeTable("RUN\tAGENT\tSTATE\tSTARTED\tSESSION\tPROMPT", func(tw io.Writer) {
					for _, r := range runs {
						prompt := ansi.Truncate(strings.Join(strings.Fields(termSafe(r.Prompt)), " "), 60, "…")
						fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Agent, r.State, ago(r.Started), termSafe(r.SessionID), prompt)
					}
				})
			}
			path := v1Path("boxes", args[0], "runs", args[1])
			var r api.Run
			if stop {
				if err := v1Do(ctx, sess, http.MethodPost, path+"/stop", nil, &r); err != nil {
					return err
				}
				fmt.Println(r.ID, r.State)
				return nil
			}
			if asJSON {
				if err := v1Do(ctx, sess, http.MethodGet, path, nil, &r); err != nil {
					return err
				}
				return printJSON(r)
			}
			return showRun(ctx, sess, path, os.Stdout, os.Stderr)
		}),
	}
	cmd.Flags().BoolVar(&stop, "stop", false, "stop the run and the commands it's running")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON; one run has its events")
	return cmd
}

// showRun prints a run's events, and the new ones until it ends.
func showRun(ctx context.Context, sess *yamux.Session, path string, stdout, stderr io.Writer) error {
	formatter := newHeadlessFormatter(stdout, stderr, false)
	for shown, first := 0, true; ; first = false {
		var r api.Run
		if err := v1Do(ctx, sess, http.MethodGet, path, nil, &r); err != nil {
			return err
		}
		if first {
			fmt.Fprintf(stderr, "> %s\n", termSafe(r.Prompt))
			for _, f := range r.Attachments {
				fmt.Fprintf(stderr, "> attached %s\n", termSafe(f))
			}
		}
		for ; shown < len(r.Events); shown++ {
			if err := formatter.WriteEvent(r.Events[shown]); err != nil {
				return err
			}
		}
		if r.State != api.RunRunning {
			if r.Truncated {
				fmt.Fprintln(stderr, "(some of it was too long to keep)")
			}
			if r.State != api.RunDone {
				fmt.Fprintln(stderr, "hutch:", strings.TrimSuffix(r.State+": "+termSafe(r.Error), ": "))
			}
			return nil
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil
		}
	}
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
