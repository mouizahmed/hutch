package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

var openCommandServer = connectContext

func withServer(f func(ctx context.Context, sess *yamux.Session, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		sess, err := openCommandServer(cmd.Context())
		if err != nil {
			return err
		}
		defer sess.Close()
		err = f(cmd.Context(), sess, args)
		if leadDown && err != nil && strings.Contains(err.Error(), "unknown method") {
			return errors.New("this needs the lead, which is unreachable")
		}
		return err
	}
}

func writeTable(header string, write func(io.Writer)) error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if header != "" {
		fmt.Fprintln(tw, header)
	}
	write(tw)
	return tw.Flush()
}

func gitSummary(b api.Box) string {
	var parts []string
	if b.Branch != "" && b.Branch != "hutch/"+b.ID {
		parts = append(parts, "↳ "+b.Branch)
	}
	if b.Unpushed > 0 {
		parts = append(parts, plural(fmt.Sprint(b.Unpushed), "unpushed commit"))
	}
	if b.Changes > 0 {
		parts = append(parts, "uncommitted changes")
	}
	return strings.Join(parts, " · ")
}

func threadAgent(t api.Thread) string {
	if t.Agent == "" {
		return "cmd"
	}
	return t.Agent
}

func threadState(b api.Box, t api.Thread) string {
	if b.State != api.BoxRunning {
		return string(api.BoxAsleep)
	}
	if t.Unread && !api.ThreadBusy(t.State) {
		return string(t.State) + ", unread"
	}
	return string(t.State)
}

func listBoxes(ctx context.Context, sess *yamux.Session) ([]api.Box, error) {
	var boxes []api.Box
	return boxes, rpc.Call(ctx, sess, api.BoxList, struct{}{}, &boxes)
}

type copyFlags struct {
	name, branch, on, ttl, profile string
	size                           sizeFlags
}

func (f *copyFlags) register(c *cobra.Command) {
	c.Flags().StringVar(&f.name, "name", "", "the new box's name (default: a copy has its source's plus -fork- and four hex digits; others are generated, like quiet-fox)")
	c.Flags().StringVar(&f.branch, "branch", "", "a copy's branch in an environment (default: hutch/ and its name)")
	c.Flags().StringVar(&f.on, "on", "", "the machine to make it on (hutch machine lists them), where it queues while that machine is full; a copy is made only where its source is")
	c.Flags().StringVar(&f.ttl, "ttl", "", "remove the new box after this long, running or asleep, with its backups (like 1h or 2d); a copy never takes its source's")
	c.Flags().StringVar(&f.profile, "profile", "", "credential profile of the new box's logins, default agent and model (default: a copy's source's, else the environment's, else the default profile)")
	f.size.register(c, "vCPUs (default: a copy's source's; with --image, your size.cpu, else the default template's or 4)", "memory, like 8G (default: a copy's source's; with --image, your size.memory, else the default template's or 8G)")
}

func (f *copyFlags) of(source string, memMiB int) api.ForkParams {
	return api.ForkParams{Source: source, ID: f.name, Branch: f.branch, VCPUs: f.size.cpu, MemMiB: memMiB, Worker: f.on, TTL: f.ttl, Profile: f.profile}
}

type sizeFlags struct {
	cpu    int
	memory string
}

func (f *sizeFlags) register(c *cobra.Command, cpu, memory string) {
	c.Flags().IntVar(&f.cpu, "cpu", 0, cpu)
	c.Flags().StringVar(&f.memory, "memory", "", memory)
}

// memMiB is --memory in MiB, 0 when it wasn't given.
func (f *sizeFlags) memMiB() (int, error) {
	if f.memory == "" {
		return 0, nil
	}
	n, err := config.ParseSize(f.memory)
	if err != nil {
		return 0, fmt.Errorf("--memory: %w", err)
	}
	return int(n >> 20), nil
}

func boxCommands() []*cobra.Command {
	var from, workFrom, fromWorktree, image, envRef, github string
	var made copyFlags
	var dryRun, newDetach bool
	var count int
	var agent agentFlags
	newCmd := &cobra.Command{
		Use:   `new ["<prompt>"]`,
		Short: "Create a box and start an agent in it",
		Long: `Create a box and start an agent in it.

With --count, make several boxes from one source, each with its own name and
branch and the same prompt. They are made one at a time as one operation
(hutch operations says how many are done). One that fails leaves the others, and
Ctrl-C does what it does for one box.

With --work-from, start from the running source box's environment template. The new
box gets the source's checked-out branch, commits, staged and unstaged changes,
and untracked files that Git doesn't ignore. The source stays running and its
checkout is unchanged.`,
		GroupID: "boxes",
		Args:    cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			memMiB, err := made.size.memMiB()
			if err != nil {
				return err
			}
			name, profile, branch, cpus := made.name, made.profile, made.branch, made.size.cpu
			repo, err := config.FindRepo(".")
			if err != nil {
				return err
			}
			var environment api.Environment
			if envRef != "" {
				if environment, err = environmentFor(ctx, sess, envRef); err != nil {
					return err
				}
				// Another repository's checkout has no say in this environment's box.
				if repo != nil && !strings.EqualFold(repo.ID, environment.RootRepo()) {
					repo = nil
				}
			}
			ref := environment.ID
			if ref == "" && repo != nil && image == "" && from == "" {
				ref = repo.ID
			}
			asked, err := offerGrants(ctx, sess, ref)
			if err != nil {
				return err
			}
			if agent.cmd == "" {
				p := threadParams(cmp.Or(workFrom, from), agent, args)
				p.Profile, p.Environment = profile, ref
				if err := rpc.Call(ctx, sess, api.CheckProvider, p, nil); err != nil {
					return err
				}
			}
			ensureGitIdentity(ctx, sess)
			start := time.Now()
			var b api.Box
			if branch != "" && from == "" {
				return fmt.Errorf("--branch needs --from")
			}
			if fromWorktree != "" && workFrom == "" {
				return fmt.Errorf("--from-worktree needs --work-from")
			}
			if dryRun && (image != "" || from != "" || (repo == nil && workFrom == "" && envRef == "")) {
				return fmt.Errorf("--dry-run needs an environment checkout or --work-from and cannot be used with --from or --image")
			}
			if dryRun && count != 1 {
				return errors.New("--dry-run plans one box: leave out --count")
			}
			many := func(p api.BoxBatchParams) error {
				thread := threadParams("", agent, args)
				p.Count, p.Name, p.Thread = count, made.name, &thread
				if newDetach {
					return startBoxes(ctx, sess, p)
				}
				return newBoxes(ctx, sess, p, asked)
			}
			if image == "" && from == "" && workFrom == "" && repo == nil && envRef == "" {
				image = api.DefaultImage
			}
			if image == "" && from == "" && (cpus != 0 || memMiB != 0) {
				return errors.New("--cpu and --memory don't apply to a box of an environment, which is the size its template was built with: set size.cpu and size.memory in its hutch.toml and rebuild, or hutch resize the box once it's made")
			}
			if image != "" {
				p := api.BootParams{ID: name, Image: image, VCPUs: cpus, MemMiB: memMiB, Worker: made.on, Profile: profile, GitHub: github, Agents: true, TTL: made.ttl}
				if count != 1 || newDetach {
					return many(api.BoxBatchParams{Boot: &p})
				}
				if err := callOperation(ctx, sess, api.BoxBoot, p, &b, os.Stdout, os.Stderr); err != nil {
					// A box that failed to boot is kept, so its console can be read.
					var bs []api.Box
					made := createdName(ctx, sess, name, err)
					if rpc.Call(ctx, sess, api.BoxList, struct{}{}, &bs) == nil && slices.ContainsFunc(bs, func(x api.Box) bool { return x.ID == made }) {
						return fmt.Errorf("%w\n  hutch console %s", err, made)
					}
					return err
				}
			} else if from == "" {
				p := api.ForkParams{WorkFrom: workFrom, FromWorktree: fromWorktree, ID: name, Profile: profile, GitHub: github, Worker: made.on, TTL: made.ttl}
				if workFrom == "" && repo != nil {
					p.Environment, p.Path = repo.ID, laptopPath(repo.Root)
				}
				if envRef != "" {
					p.Environment = environment.ID
				}
				if dryRun {
					return printPlan(ctx, sess, p, agent, asked)
				}
				if count != 1 || newDetach {
					return many(api.BoxBatchParams{Fork: &p})
				}
				if err := callOperation(ctx, sess, api.BoxFork, p, &b, os.Stdout, os.Stderr); err != nil {
					return err
				}
			} else {
				p := made.of(from, memMiB)
				p.GitHub = github
				if count != 1 || newDetach {
					return many(api.BoxBatchParams{Fork: &p})
				}
				if err := callOperation(ctx, sess, api.BoxFork, p, &b, io.Discard, io.Discard); err != nil {
					return err
				}
				// Nothing of the copy was shown as it was made.
				printWarnings(b.Warnings)
			}
			// Asked about before it was made, unless its environment wasn't known.
			if !asked {
				printWithheld(b.Environment, b.Withheld)
			}
			t, err := startThread(ctx, sess, b.ID, agent, args)
			if err != nil {
				return fmt.Errorf("box %s was made, but its agent didn't start: %w\n  start it, with the same prompt and agent flags: hutch terminal %s", b.ID, err, b.ID)
			}
			fmt.Printf("%s/%d %s started in %s\n", b.ID, t.N, t.Agent, time.Since(start).Round(time.Millisecond))
			fmt.Printf("  hutch attach %s/%d\n", b.ID, t.N)
			return nil
		}),
	}
	agent.register(newCmd)
	made.register(newCmd)
	newCmd.Flags().StringVar(&from, "from", "", "box to copy, running or asleep, as hutch fork does, or snapshot to start from (default: this environment's template; outside an environment, the base image)")
	newCmd.Flags().StringVar(&workFrom, "work-from", "", "running environment box whose branch and uncommitted Git work the new box starts with")
	newCmd.Flags().StringVar(&fromWorktree, "from-worktree", "", "with --work-from, take the work from that box's worktree with this branch checked out")
	newCmd.Flags().StringVar(&image, "image", "", "cold boot from this image on the machine instead of forking")
	newCmd.Flags().StringVar(&envRef, "env", "", "environment to create the box in, ID or slug (default: this checkout's)")
	newCmd.MarkFlagsMutuallyExclusive("from", "work-from", "image", "env")
	newCmd.Flags().StringVar(&github, "github", "", "GitHub account of a box without an environment, or none (default: the main one); a box of an environment uses its environment's, and a copy its source's")
	newCmd.Flags().IntVar(&count, "count", 1, "make this many boxes, at most 20; with --name x they are x-1, x-2 and so on")
	newCmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would happen (template, logins, network) and start nothing")
	newCmd.Flags().BoolVar(&newDetach, "detach", false, detachHelp)
	newCmd.MarkFlagsMutuallyExclusive("detach", "dry-run")

	var forked copyFlags
	var forkJSON, forkDetach bool
	forkCmd := &cobra.Command{
		Use:   "fork <box or snapshot>",
		Short: "Copy a box: its disk, and its memory if it is running",
		Long: `Copy a box into a new one. A running box is checkpointed and forked with its
memory as it is now, and runs on; a sleeping box is copied as it was saved.
The copy is named --name (default: the box's name, cut to fit 63 characters,
-fork-, and four hex digits);
in an environment it starts a new branch, --branch (default: hutch/ and the copy's
name). The copy is made on the machine the box is on. A snapshot is copied the same
way: the new box has what the snapshot's box held when it was saved, with the
environment's secret files as they are now.`,
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			memMiB, err := forked.size.memMiB()
			if err != nil {
				return err
			}
			if forkDetach {
				p := forked.of(args[0], memMiB)
				return startBoxes(ctx, sess, api.BoxBatchParams{Count: 1, Name: p.ID, Fork: &p})
			}
			start := time.Now()
			var b api.Box
			if err := callOperation(ctx, sess, api.BoxFork, forked.of(args[0], memMiB), &b, io.Discard, io.Discard); err != nil {
				return err
			}
			if forkJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(b)
			}
			printWarnings(b.Warnings)
			fmt.Printf("%s %s, forked from %s in %s\n", b.ID, b.State, args[0], time.Since(start).Round(time.Millisecond))
			return nil
		}),
	}
	forked.register(forkCmd)
	forkCmd.Flags().BoolVar(&forkJSON, "json", false, "print as JSON")
	forkCmd.Flags().BoolVar(&forkDetach, "detach", false, detachHelp)
	forkCmd.MarkFlagsMutuallyExclusive("detach", "json")

	var lsJSON bool
	ls := &cobra.Command{
		Use:     "ls",
		Short:   "List boxes",
		GroupID: "boxes",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			boxes, err := listBoxes(ctx, sess)
			if err != nil {
				return err
			}
			if lsJSON {
				out := make([]api.Box, 0, len(boxes))
				for _, b := range boxes {
					if b.Kind != api.BoxVersion {
						out = append(out, b)
					}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			machines := slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Machine != "" })
			col := func(s string) string {
				if machines {
					return s + "\t"
				}
				return ""
			}
			expiring := slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Expires != nil })
			kept := slices.ContainsFunc(boxes, func(b api.Box) bool { return b.KeepAwake != "" })
			// Which profile each box takes matters once they differ.
			profiles := map[string]bool{}
			for _, b := range boxes {
				if b.Kind != api.BoxVersion && b.Profile != "" {
					profiles[b.Profile] = true
				}
			}
			prof := func(s string) string {
				if len(profiles) > 1 {
					return s + "\t"
				}
				return ""
			}
			header := "BOX / TERMINAL\tAGENT\tSTATE\t" + col("MACHINE") + prof("PROFILE") + "SIZE\tCREATED"
			if expiring {
				header += "\tEXPIRES"
			}
			if kept {
				header += "\tKEPT AWAKE"
			}
			return writeTable(header, func(tw io.Writer) {
				for _, b := range boxes {
					if b.Kind == api.BoxVersion {
						continue
					}
					name := b.ID
					if g := gitSummary(b); g != "" {
						name += "  " + g
					}
					if len(b.Warnings) > 0 {
						name += "  problem"
					}
					expires := ""
					if expiring {
						expires = "\t" + until(b.Expires)
					}
					if kept {
						expires += "\t" + awakeShort(b.KeepAwake)
					}
					fmt.Fprintf(tw, "%s\t\t%s\t%s%s%d vCPU, %s\t%s%s\n", name, boxState(b), col(b.Machine), prof(cmp.Or(b.Profile, "-")), b.VCPUs, mib(b.MemMiB), ago(b.Created), expires)
					for _, t := range b.Threads {
						fmt.Fprintf(tw, "  %d  %s\t%s\t%s\t%s\t%s\n", t.N, t.Title, threadAgent(t), threadState(b, t), col("")+prof(""), ago(t.Created))
					}
				}
			})
		}),
	}
	ls.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	var (
		user    string
		timeout time.Duration
		envs    []string
		detach  bool
	)
	execCmd := &cobra.Command{
		Use:     "exec <box> -- <command> [args...]",
		Short:   "Run one command in a box; output and exit code",
		Long:    "Run one command in a box and print its output and exit code. Input piped to hutch exec reaches the command's stdin.\n\n--timeout kills the command's process group when it expires and exits 124. --env sets a variable for the command only; KEY alone takes the value from your own environment, so a secret stays off the command line. Env and stdin are never stored or logged.\n\n--detach starts the command and prints its ID at once; read it with hutch command. The server keeps detached commands in memory, so a restart loses them.",
		GroupID: "boxes",
		Args:    cobra.MinimumNArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			p := api.ExecParams{ID: args[0], Argv: args[1:], User: user}
			for _, e := range envs {
				if !strings.Contains(e, "=") {
					v, ok := os.LookupEnv(e)
					if !ok {
						return fmt.Errorf("--env %s: not set in your environment", e)
					}
					e += "=" + v
				}
				p.Env = append(p.Env, e)
			}
			piped := !term.IsTerminal(int(os.Stdin.Fd()))
			if detach {
				d := api.DetachParams{ExecParams: p, TimeoutSec: int(math.Ceil(timeout.Seconds()))}
				if piped {
					var err error
					if d.Stdin, err = io.ReadAll(os.Stdin); err != nil {
						return err
					}
				}
				var c api.Command
				if err := rpc.Call(ctx, sess, api.BoxExecDetach, d, &c); err != nil {
					return err
				}
				fmt.Println(c.ID)
				return nil
			}
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			var code int
			var err error
			if !piped {
				code, err = rpc.Exec(ctx, sess, api.BoxExec, p, os.Stdout, os.Stderr)
			} else {
				code, err = execWithInput(ctx, sess, p, os.Stdin, os.Stdout, os.Stderr)
			}
			if err != nil {
				if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					fmt.Fprintf(os.Stderr, "hutch: timed out after %s; the command was killed\n", timeout)
					return exitError(124)
				}
				return err
			}
			if code != 0 {
				return exitError(code)
			}
			return nil
		}),
	}
	execCmd.Flags().StringVar(&user, "user", "dev", "user to run as")
	execCmd.Flags().DurationVar(&timeout, "timeout", 0, "kill the command after this long, such as 30s or 5m; 0 is no limit")
	execCmd.Flags().StringArrayVarP(&envs, "env", "e", nil, "set KEY=VALUE for the command; KEY alone takes it from your environment (repeatable)")
	execCmd.Flags().BoolVar(&detach, "detach", false, "start the command, print its ID and return; read it with hutch command")

	var commandJSON bool
	commandCmd := &cobra.Command{
		Use:     "command <box> <id>",
		Short:   "Show a detached command's status and output",
		Long:    "Show the status of a command started with hutch exec --detach, and its output. Each stream keeps its first 1 MiB; the command stays readable after it ends, until the server restarts or newer commands push it out (the newest 256 are kept).",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var c api.Command
			if err := v1Do(ctx, sess, http.MethodGet, v1Path("boxes", args[0], "commands", args[1]), nil, &c); err != nil {
				return err
			}
			if commandJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(c)
			}
			os.Stdout.WriteString(c.Stdout)
			os.Stderr.WriteString(c.Stderr)
			status := c.Status
			switch c.Status {
			case api.CommandExited:
				status += fmt.Sprintf(" with code %d", c.ExitCode)
			case api.CommandFailed:
				status += ": " + c.Error
			}
			if c.Truncated {
				status += " (output truncated)"
			}
			fmt.Fprintln(os.Stderr, "hutch:", status)
			return nil
		}),
	}
	commandCmd.Flags().BoolVar(&commandJSON, "json", false, "print as JSON")

	cp := &cobra.Command{
		Use:   "cp <local> <box>:<path>",
		Short: "Copy a file into a box, or out of it",
		Long: `Copy one file between this machine and a box, byte for byte, so binaries and archives work. Give the box side as <box>:<path>: as the destination to upload (hutch cp ./data.tar.gz misty-owl:data/) or as the source to download (hutch cp misty-owl:out.bin ./out.bin).

A relative box path is under /workspace. A destination that is a folder, or ends in /, gets the file's own name. Uploading creates missing folders and replaces the file if it exists. The copy streams, with no size limit.`,
		GroupID: "boxes",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			srcBox, srcPath, srcRemote := splitBoxPath(args[0])
			dstBox, dstPath, dstRemote := splitBoxPath(args[1])
			if srcRemote == dstRemote {
				return errors.New("one side must be <box>:<path>, the other a local path")
			}
			if dstRemote {
				return copyIn(ctx, sess, args[0], dstBox, dstPath)
			}
			if st, err := os.Stat(args[1]); err == nil && st.IsDir() {
				args[1] = filepath.Join(args[1], path.Base(srcPath))
			}
			out, err := os.Create(args[1])
			if err != nil {
				return err
			}
			script := `p=$1; case $p in /*) ;; *) p=/workspace/$p;; esac
cat -- "$p"`
			err = runCopy(ctx, sess, api.ExecParams{ID: srcBox, User: "dev", Argv: []string{"sh", "-c", script, "sh", srcPath}}, strings.NewReader(""), out)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(args[1])
			}
			return err
		}),
	}

	var follow, interactive bool
	console := &cobra.Command{
		Use:     "console <box>",
		Short:   "Show a box's serial console (works when the guest is broken)",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if interactive {
				return serialConsole(ctx, sess, args[0])
			}
			_, err := rpc.Exec(ctx, sess, api.BoxConsole, api.ConsoleParams{ID: args[0], Follow: follow}, os.Stdout, os.Stderr)
			if ctx.Err() != nil {
				return nil
			}
			return err
		}),
	}
	console.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new output")
	console.Flags().BoolVarP(&interactive, "interactive", "i", false, "type into the console of a running box (root shell)")
	console.MarkFlagsMutuallyExclusive("follow", "interactive")

	state := func(use, short, method string) *cobra.Command {
		return &cobra.Command{
			Use:     use + " <box>",
			Short:   short,
			GroupID: "boxes",
			Args:    cobra.ExactArgs(1),
			RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
				start := time.Now()
				var b api.Box
				if err := rpc.CallOutput(ctx, sess, method, api.IDParams{ID: args[0]}, &b, os.Stderr, os.Stderr); err != nil {
					return err
				}
				fmt.Printf("%s %s in %s\n", b.ID, b.State, time.Since(start).Round(time.Millisecond))
				return nil
			}),
		}
	}

	var force bool
	rm := &cobra.Command{
		Use:     "rm <box>",
		Short:   "Delete a box and its backups",
		Long:    "Delete a box and its backups. Confirm loss of work that exists only in the box,\nor pass --force. With --force, a sleep, wake or save under way is cut short.",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			r, err := v1Delete(ctx, sess, "/v1/boxes/"+url.PathEscape(args[0]), force, false, "--force")
			if err != nil {
				return err
			}
			fmt.Println(args[0], "removed")
			sayPending(r)
			return nil
		}),
	}
	rm.Flags().BoolVarP(&force, "force", "f", false, "remove it even with work that exists only in the box")

	return []*cobra.Command{
		newCmd, forkCmd, ls, execCmd, commandCmd, cp, console,
		state("sleep", "Save a box and stop its VM", api.BoxSleep),
		state("wake", "Restore a sleeping box", api.BoxWake),
		rm,
	}
}

func sayPending(r api.RmResult) {
	if r.Pending != "" {
		fmt.Fprintln(os.Stderr, "Still to be freed:", r.Pending)
	}
}

func mib(m int) string {
	if m%1024 == 0 {
		return fmt.Sprintf("%d GB", m/1024)
	}
	return fmt.Sprintf("%d MiB", m)
}

type agentFlags struct {
	agent, cmd, model, effort, provider string
}

func (a *agentFlags) register(c *cobra.Command) {
	c.Flags().StringVar(&a.agent, "agent", "", "agent to run: "+strings.Join(agents.Builtin().Names(), ", ")+" (default: the environment's default_agent, else the credential profile's)")
	c.Flags().StringVar(&a.cmd, "cmd", "", "run any terminal command instead of an agent")
	c.Flags().StringVar(&a.model, "model", "", "the agent's model, like opus or gpt-6.1-sol (default: the credential profile's for the agent, else the agent's own)")
	c.Flags().StringVar(&a.effort, "reasoning-effort", "", "how hard the model thinks, as hutch models lists its levels (default: the credential profile's for the agent, else the agent's own)")
	c.Flags().StringVar(&a.provider, "provider", "", "built-in or custom provider (see hutch auth status)")
	c.MarkFlagsMutuallyExclusive("agent", "cmd")
	c.MarkFlagsMutuallyExclusive("model", "cmd")
	c.MarkFlagsMutuallyExclusive("reasoning-effort", "cmd")
	c.MarkFlagsMutuallyExclusive("provider", "cmd")
}

// threadParams is a thread as the flags ask for it; hutchd fills in the rest.
func threadParams(box string, a agentFlags, args []string) api.ThreadParams {
	p := api.ThreadParams{Box: box, Agent: a.agent, Cmd: a.cmd, Model: a.model, ReasoningEffort: a.effort, Provider: a.provider}
	if len(args) > 0 {
		p.Prompt = args[0]
	}
	return p
}

func startThread(ctx context.Context, sess *yamux.Session, box string, a agentFlags, args []string) (api.Thread, error) {
	return newThread(ctx, sess, threadParams(box, a, args))
}

func newThread(ctx context.Context, sess *yamux.Session, p api.ThreadParams) (api.Thread, error) {
	var t api.Thread
	return t, v1Do(ctx, sess, http.MethodPost, v1Path("boxes", p.Box, "threads"), p, &t)
}

func threadPath(box string, n int, parts ...string) string {
	return v1Path(append([]string{"boxes", box, "threads", strconv.Itoa(n)}, parts...)...)
}

func parseTarget(s string) (box string, n int, err error) {
	box, num, ok := strings.Cut(s, "/")
	if !ok {
		return box, 0, nil
	}
	n, err = strconv.Atoi(num)
	if err != nil || n < 1 {
		return "", 0, fmt.Errorf("invalid terminal %q: want <box>/<number>", s)
	}
	return box, n, nil
}

func threadCommands() []*cobra.Command {
	var agent agentFlags
	thread := &cobra.Command{
		Use:     `terminal <box> ["<prompt>"]`,
		Aliases: []string{"thread"},
		Short:   "Start another terminal in a box: an agent, a shell (--cmd bash), or a command",
		GroupID: "boxes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if args[0] == "template" {
				return templateThread(ctx, sess, agent, args[1:])
			}
			t, err := startThread(ctx, sess, args[0], agent, args[1:])
			if err != nil {
				return err
			}
			fmt.Printf("%s/%d %s started\n  hutch attach %s/%d\n", t.Box, t.N, threadAgent(t), t.Box, t.N)
			return nil
		}),
	}
	agent.register(thread)
	thread.AddCommand(threadSubcommands()...)

	send := &cobra.Command{
		Use:     `send <box>/<terminal> "<message>"`,
		Short:   "Type a message into an agent's terminal",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			box, n, err := parseTarget(args[0])
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("which terminal? use %s/<number>", box)
			}
			return v1Do(ctx, sess, http.MethodPost, threadPath(box, n, "send"), map[string]string{"message": args[1]}, nil)
		}),
	}
	return []*cobra.Command{thread, send}
}

func threadSubcommands() []*cobra.Command {
	target := func(use, short string, run func(ctx context.Context, sess *yamux.Session, box string, n int, args []string) error) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.MinimumNArgs(1),
			RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
				box, n, err := parseTarget(args[0])
				if err != nil {
					return err
				}
				if n == 0 {
					return fmt.Errorf("which terminal? use %s/<number>", box)
				}
				return run(ctx, sess, box, n, args[1:])
			}),
		}
	}
	rm := target("rm <box>/<terminal>", "Close a terminal, and what runs in it", func(ctx context.Context, sess *yamux.Session, box string, n int, _ []string) error {
		return v1Do(ctx, sess, http.MethodDelete, threadPath(box, n), nil, nil)
	})
	rename := target(`rename <box>/<terminal> "<name>"`, "Give a terminal your own name, over the title its program sets", func(ctx context.Context, sess *yamux.Session, box string, n int, args []string) error {
		if len(args) != 1 {
			return errors.New("give one title")
		}
		return v1Do(ctx, sess, http.MethodPatch, threadPath(box, n), map[string]string{"title": args[0]}, nil)
	})
	return []*cobra.Command{rm, rename}
}

// The server names the machine only when there is more than one, so a single machine gets no location.
func boxSummary(b api.Box) string {
	line := fmt.Sprintf("%s  %s, %d vCPU, %s", b.ID, boxState(b), b.VCPUs, mib(b.MemMiB))
	if b.Machine != "" {
		line += ", on " + b.Machine
	}
	if b.Profile != "" {
		line += ", profile " + b.Profile
	}
	if b.GitHub != "" {
		line += ", GitHub " + b.GitHub
	}
	return line
}

func statusCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status <box>",
		Short: "Show a box, its branch, and its terminals",
		Long: `Show a box, its branch, its model usage and its terminals.

--json prints the box as the API has it. Its "usage" lists, per login, what the
box's model requests through the keys proxy came to since the machine started:
"requests", "errors", "input_tokens", "output_tokens" and "last_used".`,
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			b, err := findBox(ctx, sess, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(b)
			}
			fmt.Println(boxSummary(b))
			if b.Expires != nil {
				fmt.Println("deleted " + deletedWhen(b.Expires))
			}
			if b.KeepAwake != "" {
				fmt.Println("kept awake " + awakeWhen(b.KeepAwake))
			}
			if b.AsleepWhy != "" {
				fmt.Println(b.AsleepWhy)
			}
			for _, w := range b.Warnings {
				fmt.Printf("warning: %s\n", w)
			}
			if b.Base != "" {
				fmt.Printf("branch %s (compared with %s)", b.Branch, b.Base)
				if b.Unpushed > 0 || b.Changes > 0 {
					fmt.Printf(": %s, only in the box", plural(fmt.Sprint(b.Unpushed), "commit")+" not pushed, "+plural(fmt.Sprint(b.Changes), "uncommitted file"))
				}
				fmt.Println()
			}
			for _, u := range b.Usage {
				fmt.Printf("usage %s: %s, %d in / %d out tokens\n", u.Login, plural(fmt.Sprint(u.Requests), "request"), u.InputTokens, u.OutputTokens)
			}
			if len(b.Threads) == 0 {
				return nil
			}
			fmt.Println()
			return writeTable("THREAD\tAGENT\tSTATE", func(tw io.Writer) {
				for _, t := range b.Threads {
					fmt.Fprintf(tw, "%d  %s\t%s\t%s\n", t.N, t.Title, threadAgent(t), threadState(b, t))
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func deletedWhen(t *time.Time) string {
	return fmt.Sprintf("%s (%s)", until(t), t.Local().Format("2006-01-02 15:04"))
}

func ttlCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "ttl <box> [<duration>|off]",
		Short: "Show when a box will be deleted, or change or remove that time",
		Long: `Show when a box will be deleted, or change or remove that time.

A duration like 8h or 2d counts from now: the box is then removed, running or
asleep, with its backups and any work not pushed. off removes the time, so the
box stays until you delete it. A sleeping box isn't woken. Once the old time has
passed the box is being deleted, and the change is refused.`,
		GroupID: "boxes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var b api.Box
			if len(args) == 1 {
				found, err := findBox(ctx, sess, args[0])
				if err != nil {
					return err
				}
				b = found
			} else {
				ttl := args[1]
				if ttl == "off" {
					ttl = ""
				}
				if err := v1Do(ctx, sess, http.MethodPatch, v1Path("boxes", args[0]), map[string]string{"ttl": ttl}, &b); err != nil {
					return err
				}
			}
			if b.Expires == nil {
				fmt.Printf("%s has no deletion time: it stays until you delete it.\n", b.ID)
			} else {
				fmt.Printf("%s is deleted %s.\n", b.ID, deletedWhen(b.Expires))
			}
			return nil
		}),
	}
}

func awakeWhen(v string) string {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "until you turn it off"
	}
	return fmt.Sprintf("until %s (%s)", t.Local().Format("2006-01-02 15:04"), until(&t))
}

func awakeShort(v string) string {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return v
	}
	return until(&t)
}

func awakeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "awake <box> [<duration>|on|off]",
		Short: "Show, or change, how long a box is kept awake",
		Long: `Keep a box awake though nothing uses it, or show until when it is.

A box sleeps once it has been idle for idle_timeout, which pauses quiet work
like a dev server or a scheduled job. A duration like 4h counts from now and on
lasts until you turn it off; limits.box_max_awake doesn't apply meanwhile. When
the time ends, or with off, the box sleeps after its usual idle time. A sleeping
box is woken.

A box kept awake holds its memory. If its machine runs short, it's the last to
be put to sleep, and stays kept awake when it wakes. hutch sleep turns it off,
and a copy of the box isn't kept awake.`,
		GroupID: "boxes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var b api.Box
			if len(args) == 1 {
				found, err := findBox(ctx, sess, args[0])
				if err != nil {
					return err
				}
				b = found
			} else {
				v := args[1]
				if v == "off" {
					v = ""
				}
				if err := v1Do(ctx, sess, http.MethodPatch, v1Path("boxes", args[0])+"?wake=1", map[string]string{"keep_awake": v}, &b); err != nil {
					return err
				}
			}
			if b.KeepAwake == "" {
				fmt.Printf("%s isn't kept awake: it sleeps when idle.\n", b.ID)
			} else {
				fmt.Printf("%s is kept awake %s.\n", b.ID, awakeWhen(b.KeepAwake))
			}
			return nil
		}),
	}
}

func moveCommand() *cobra.Command {
	var to string
	var detach bool
	cmd := &cobra.Command{
		Use:     "move <box>",
		Short:   "Move a box to another machine (warm when it can, else cold)",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if detach {
				return v1Start(ctx, sess, v1Path("boxes", args[0], "move"), map[string]string{"to": to})
			}
			var done struct {
				Result api.MoveResult `json:"result"`
			}
			if err := v1Operation(ctx, sess, v1Path("boxes", args[0], "move"), map[string]string{"to": to}, &done, os.Stdout); err != nil {
				return err
			}
			switch r := done.Result; r.Kind {
			case "warm":
				fmt.Printf("Warm move from %s to %s: everything kept running, agents mid-conversation.\n", r.From, r.To)
			default:
				fmt.Printf("Cold move from %s to %s (another machine class): files kept, processes restarted; Enter on an agent's terminal reopens its conversations.\n", r.From, r.To)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&to, "to", "", "machine to move to (default: the scheduler's choice)")
	cmd.Flags().BoolVar(&detach, "detach", false, detachHelp)
	return cmd
}

func resizeCommand() *cobra.Command {
	var size sizeFlags
	var disk string
	var detach bool
	cmd := &cobra.Command{
		Use:   "resize <box>",
		Short: "Change one box's CPUs, memory, or disk (a cold boot; processes restart)",
		Long: `Change one box's size. It applies with a cold boot: running processes restart,
and each agent's thread waits at its exit, a key from its conversation picker. CPU and memory can go up or down; the
disk only grows. If the box no longer fits its worker, it moves to one that fits.`,
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			memMiB, err := size.memMiB()
			if err != nil {
				return err
			}
			change := map[string]int64{"vcpus": int64(size.cpu), "mem_mib": int64(memMiB)}
			if disk != "" {
				n, err := config.ParseSize(disk)
				if err != nil {
					return fmt.Errorf("--disk: %w", err)
				}
				change["disk_bytes"] = n
			}
			if size.cpu == 0 && memMiB == 0 && change["disk_bytes"] == 0 {
				return fmt.Errorf("give --cpu, --memory, or --disk")
			}
			return withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
				if detach {
					return v1Start(ctx, sess, v1Path("boxes", args[0], "resize"), change)
				}
				return v1Operation(ctx, sess, v1Path("boxes", args[0], "resize"), change, nil, os.Stdout)
			})(cmd, args)
		},
	}
	size.register(cmd, "vCPUs", "memory, like 16G")
	cmd.Flags().StringVar(&disk, "disk", "", "disk, like 100G (only grows)")
	cmd.Flags().BoolVar(&detach, "detach", false, detachHelp)
	return cmd
}

func printWarnings(warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
}

func newBoxes(ctx context.Context, sess *yamux.Session, p api.BoxBatchParams, asked bool) error {
	start := time.Now()
	var res api.BoxBatch
	if err := callOperation(ctx, sess, api.BoxNewBatch, p, &res, os.Stdout, os.Stderr); err != nil {
		return err
	}
	made, failed := 0, 0
	for _, one := range res.Boxes {
		if one.Error != "" {
			failed++
			fmt.Fprintf(os.Stderr, "%s: %s\n", one.Name, one.Error)
			continue
		}
		made++
		printWarnings(one.Box.Warnings)
		if !asked {
			printWithheld(one.Box.Environment, one.Box.Withheld)
			asked = true
		}
		if t := one.Thread; t != nil {
			fmt.Printf("%s/%d %s started\n  hutch attach %s/%d\n", one.Name, t.N, threadAgent(*t), one.Name, t.N)
		} else {
			failed++
			fmt.Fprintf(os.Stderr, "%s: box created, but its terminal failed: %s\n", one.Name, one.ThreadError)
		}
	}
	fmt.Printf("%d of %d boxes made in %s\n", made, len(res.Boxes), time.Since(start).Round(time.Millisecond))
	if failed > 0 {
		return exitError(1)
	}
	return nil
}

func printPlan(ctx context.Context, sess *yamux.Session, p api.ForkParams, agent agentFlags, asked bool) error {
	var plan struct {
		api.Plan
		ReasoningEffort string `json:"reasoning_effort"`
	}
	ask := map[string]any{"dry_run": true, "id": p.ID, "environment": p.Environment, "work_from": p.WorkFrom, "from_worktree": p.FromWorktree, "worker": p.Worker, "profile": p.Profile, "github": p.GitHub,
		"thread": map[string]string{"agent": agent.agent, "cmd": agent.cmd, "model": agent.model, "reasoning_effort": agent.effort, "provider": agent.provider}}
	if err := v1Do(ctx, sess, http.MethodPost, "/v1/boxes", ask, &plan); err != nil {
		return err
	}
	where := plan.Worker
	if where == "" {
		where = "-"
	}
	agentName := agent.agent
	if agentName == "" && agent.cmd == "" {
		agentName = plan.DefaultAgent
	}
	if agent.cmd != "" {
		agentName = "command: " + agent.cmd
	}
	egress, domains := string(plan.Egress), plan.Domains
	logins := cmp.Or(strings.Join(plan.Logins, ", "), "none")
	if plan.Isolated {
		logins = "none (isolated)"
	}
	if keys.EgressMode(egress) == keys.EgressAllowlist {
		egress += " (" + strings.Join(domains, ", ") + ")"
	}
	allow := strings.Join(plan.Allow, ", ")
	if allow == "" {
		allow = "none"
	}
	rows := [][2]string{
		{"Machine", where},
		{"Why", plan.Why},
		{"Start", "warm, from the template version (" + plan.Class + ")"},
		{"Template", plan.Template},
		{"Size", plan.Size},
		{"Agent", agentName},
		{"Autonomy", string(plan.Autonomy)},
		{"Logins", logins},
		{"Profile", cmp.Or(plan.Profile, "none")},
		{"GitHub", cmp.Or(plan.GitHub, "none")},
		{"Egress", egress},
		{"Private targets", allow},
	}
	if plan.ReasoningEffort != "" {
		rows = append(rows, [2]string{"Reasoning effort", plan.ReasoningEffort})
	}
	if plan.Inbound == api.InboundLocked {
		rows = append(rows, [2]string{"Inbound", string(plan.Inbound)})
	}
	if p.WorkFrom != "" {
		from := p.WorkFrom
		if p.FromWorktree != "" {
			from += ", worktree " + p.FromWorktree
		}
		rows = append(rows, [2]string{"Git work from", from})
	}
	writeTable("", func(tw io.Writer) {
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%s\n", r[0], r[1])
		}
	})
	if !asked {
		printWithheld(p.Environment, plan.Withheld)
	}
	for _, w := range plan.Warnings {
		fmt.Printf("warning: %s\n", w)
	}
	fmt.Println("Nothing was started (--dry-run).")
	return nil
}

// splitBoxPath splits <box>:<path>; ok is false for a local path, one with a
// slash before its first colon or, on Windows, a drive letter.
func splitBoxPath(arg string) (box, path string, ok bool) {
	i := strings.Index(arg, ":")
	if i <= 0 || strings.ContainsAny(arg[:i], `/\`) || (i == 1 && runtime.GOOS == "windows") {
		return "", arg, false
	}
	return arg[:i], arg[i+1:], true
}

func copyIn(ctx context.Context, sess *yamux.Session, local, box, dst string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return fmt.Errorf("%s is not a file", local)
	}
	// $2 is the name a folder destination gets.
	script := `p=$1; case $p in /*) ;; *) p=/workspace/$p;; esac
if [ -d "$p" ] || [ "${p%/}" != "$p" ]; then p=${p%/}/$2; fi
mkdir -p -- "$(dirname -- "$p")" && cat > "$p"`
	return runCopy(ctx, sess, api.ExecParams{ID: box, User: "dev", Argv: []string{"sh", "-c", script, "sh", dst, filepath.Base(local)}}, f, io.Discard)
}

func runCopy(ctx context.Context, sess *yamux.Session, p api.ExecParams, in io.Reader, stdout io.Writer) error {
	code, err := execWithInput(ctx, sess, p, in, stdout, os.Stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError(code)
	}
	return nil
}

// The stream speaks hutch-guest's frames end to end.
func execWithInput(ctx context.Context, sess *yamux.Session, p api.ExecParams, in io.Reader, stdout, stderr io.Writer) (int, error) {
	conn, err := rpc.OpenStream(ctx, sess, api.BoxExecIn, p)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 && wire.Write(conn, guestproto.Input{Type: guestproto.InputStdin, Data: buf[:n]}) != nil {
				return
			}
			if err != nil {
				wire.Write(conn, guestproto.Input{Type: guestproto.InputEOF})
				return
			}
		}
	}()
	for {
		var r guestproto.Response
		if err := wire.Read(conn, &r); err != nil {
			return 0, err
		}
		switch r.Type {
		case guestproto.RespStdout:
			stdout.Write(r.Data)
		case guestproto.RespStderr:
			stderr.Write(r.Data)
		case guestproto.RespExit:
			return r.ExitCode, nil
		case guestproto.RespError:
			return 0, errors.New(r.Error)
		}
	}
}

func boxState(b api.Box) string {
	if b.Creating != "" {
		return "creating"
	}
	return string(b.State)
}
