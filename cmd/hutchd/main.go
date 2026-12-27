//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mouizahmed/hutch/internal/agent"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/image"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/server"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/worker"
)

const usage = `usage: hutchd [--root DIR] [--firecracker VERSION] [--socket PATH] <command>

commands:
  box boot <id> [--image NAME] [--cpu N] [--memory SIZE] cold boot a new box from an image
  box fork <src> <id>                                    new box from a sleeping box
  box sleep | wake | archive | rm <id>
  box checkpoint <id> | --running                       checkpoint without stopping boxes
  box ls
  box exec <id> [--user NAME] -- <command> [args...]
  box console <id>                                       print the serial console log
  box status <id>                                        print what hutch-guest reports (threads, sessions, ports)
  image build [--pin REF@DIGEST]... <name> [<dir>]       build an image from the Dockerfile in a directory (none: the default image)
  run [--name NAME]                                      run the machine: boxes, their state, and the API
  fence [<why>]                                          stop this machine acting on its own: restart hutchd with its boxes asleep
  reset --yes                                           delete local boxes and setup state (stop hutchd first)
  join --lead HOST:PORT --token TOKEN --name NAME        join another machine's lead as a worker (hutch machine add runs it)
  api                                                    bridge stdio to the API (what ssh <machine> hutchd api runs)
  restore                                                recover the state from a bucket: {"bucket": ..., "passphrase": ...} on stdin
  version
`

func main() {
	root := flag.String("root", "/var/lib/hutch", "data directory (XFS with reflink)")
	fcVersion := flag.String("firecracker", "v1.17.0", "Firecracker version under <root>/firecracker/")
	socket := flag.String("socket", client.Socket, "the API's Unix socket")
	flag.Usage = func() { fmt.Fprint(flag.CommandLine.Output(), usage) }
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		os.Exit(2)
	}
	if args[0] == "version" {
		fmt.Println("hutchd", version.String())
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		// Drained first, with the machine still running; a second signal stops at
		// once.
		if drain := drainOnStop.Load(); drain != nil {
			drained := make(chan struct{})
			go func() {
				(*drain)()
				close(drained)
			}()
			select {
			case <-drained:
			case <-sig:
				log.Printf("stopping at once")
				os.Exit(1)
			}
		}
		cancel()
	}()
	if err := dispatch(ctx, *root, *fcVersion, *socket, args); err != nil {
		fmt.Fprintln(os.Stderr, "hutchd:", err)
		os.Exit(1)
	}
}

// drainOnStop is what hutchd waits for on the first SIGINT or SIGTERM before
// stopping: login refreshes, and a lead's running operations.
var drainOnStop atomic.Pointer[func()]

// drainGrace is how long a stopping lead waits for running operations before it cancels them.
const drainGrace = 5 * time.Minute

func dispatch(ctx context.Context, root, fcVersion, socket string, args []string) error {
	// Whatever made the directory, every start closes it before writing there.
	if err := server.CloseRoot(root); err != nil {
		return err
	}
	switch args[0] {
	case "api":
		return client.Bridge(socket)
	case "run":
		return run(ctx, root, fcVersion, socket, args)
	case "join":
		return join(ctx, root, args)
	case "fence":
		return fence(root, args)
	case "reset":
		return reset(root, socket, args[1:])
	case "restore":
		var p api.ServerInitParams
		if err := json.NewDecoder(os.Stdin).Decode(&p); err != nil {
			return fmt.Errorf("restore: read the bucket and passphrase: %w", err)
		}
		at, err := server.Restore(ctx, filepath.Join(root, "state"), p.Bucket, p.Passphrase, p.Address)
		if err != nil {
			return err
		}
		// A worker promoted to lead: its enrollment goes aside.
		if p.Address != "" {
			if ld := filepath.Join(root, "link"); link.Dir(ld).Enrolled() {
				aside := filepath.Join(root, "state", "worker-link")
				os.RemoveAll(aside)
				if err := disk.Rename(ld, aside); err != nil {
					return err
				}
			}
			if err := disk.Remove(filepath.Join(root, "fenced")); err != nil {
				return err
			}
		}
		fmt.Printf("restored the backup from %s\n", at.Local().Format(time.DateTime))
		return nil
	}
	if len(args) >= 2 && args[0] == "image" && args[1] == "build" {
		return buildImage(ctx, root, args[2:])
	}
	if len(args) < 2 || args[0] != "box" {
		flag.Usage()
		os.Exit(2)
	}
	w, err := worker.New(root, fcVersion)
	if err != nil {
		return err
	}
	defer w.Settle()
	cmd, rest := args[1], args[2:]
	start := time.Now()
	done := func(b *worker.Box, err error) error {
		if err != nil {
			return err
		}
		fmt.Printf("%s %s in %s", b.ID, b.State, time.Since(start).Round(time.Millisecond))
		if ip := b.ReachIP(); ip != "" {
			fmt.Printf(" (reach %s)", ip)
		}
		fmt.Println()
		return nil
	}

	switch cmd {
	case "boot":
		fs := flag.NewFlagSet("boot", flag.ExitOnError)
		image := fs.String("image", "base", "image name")
		cpus := fs.Int("cpu", 2, "vCPUs")
		memory := fs.String("memory", "2G", "memory, like 8G")
		id, err := oneArg(fs, rest, "box boot <id>")
		if err != nil {
			return err
		}
		mem, err := config.ParseSize(*memory)
		if err != nil {
			return fmt.Errorf("--memory: %w", err)
		}
		return done(w.Boot(ctx, id, *image, *cpus, int(mem>>20), 0, worker.Idle{}, nil, nil, false))
	case "fork":
		if len(rest) != 2 {
			return fmt.Errorf("usage: hutchd box fork <src> <id>")
		}
		return done(w.Fork(ctx, rest[0], rest[1], worker.Idle{}, nil, nil, false, false))
	case "sleep":
		id, err := oneArg(flag.NewFlagSet("sleep", flag.ExitOnError), rest, "box sleep <id>")
		if err != nil {
			return err
		}
		return done(w.Sleep(ctx, id))
	case "wake":
		id, err := oneArg(flag.NewFlagSet("wake", flag.ExitOnError), rest, "box wake <id>")
		if err != nil {
			return err
		}
		return done(w.Wake(ctx, id))
	case "checkpoint":
		if len(rest) != 1 {
			return fmt.Errorf("usage: hutchd box checkpoint <id> | --running")
		}
		if rest[0] != "--running" {
			return done(w.Checkpoint(ctx, rest[0]))
		}
		return w.CheckpointRunning(ctx)
	case "archive":
		id, err := oneArg(flag.NewFlagSet("archive", flag.ExitOnError), rest, "box archive <id>")
		if err != nil {
			return err
		}
		return done(w.Archive(id))
	case "rm":
		id, err := oneArg(flag.NewFlagSet("rm", flag.ExitOnError), rest, "box rm <id>")
		if err != nil {
			return err
		}
		return w.Remove(id)
	case "ls":
		boxes, err := w.List()
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "BOX\tSTATE\tSIZE\tREACH\tGEN\tCLASS")
		for _, b := range boxes {
			state := b.State
			if state == worker.Running && !w.Alive(b) {
				state = api.BoxCrashed
			}
			fmt.Fprintf(tw, "%s\t%s\t%d vCPU, %d MiB\t%s\t%d\t%s\n", b.ID, state, b.VCPUs, b.MemMiB, b.ReachIP(), b.Generation, b.Class)
		}
		return tw.Flush()
	case "exec":
		fs := flag.NewFlagSet("exec", flag.ExitOnError)
		user := fs.String("user", "dev", "user to run as")
		if len(rest) < 2 {
			return fmt.Errorf("usage: hutchd box exec <id> [--user NAME] -- <command> [args...]")
		}
		fs.Parse(rest[1:])
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: hutchd box exec <id> [--user NAME] -- <command> [args...]")
		}
		code, err := w.Exec(ctx, rest[0], guestproto.Exec{Argv: fs.Args(), User: *user}, os.Stdout, os.Stderr)
		if err != nil {
			return err
		}
		os.Exit(code)
	case "status":
		id, err := oneArg(flag.NewFlagSet("status", flag.ExitOnError), rest, "box status <id>")
		if err != nil {
			return err
		}
		st, err := w.GuestStatus(ctx, id)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	case "console":
		id, err := oneArg(flag.NewFlagSet("console", flag.ExitOnError), rest, "box console <id>")
		if err != nil {
			return err
		}
		f, err := os.Open(w.ConsolePath(id))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(os.Stdout, f)
		return err
	default:
		flag.Usage()
		os.Exit(2)
	}
	return nil
}

func oneArg(fs *flag.FlagSet, args []string, use string) (string, error) {
	// Accept flags after the positional argument too: `box boot web --memory 4G`.
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		args = append(args[1:], args[0])
	}
	fs.Parse(args)
	if fs.NArg() != 1 {
		return "", fmt.Errorf("usage: hutchd %s", use)
	}
	return fs.Arg(0), nil
}

func buildImage(ctx context.Context, root string, args []string) error {
	var pins []string
	for len(args) > 1 && args[0] == "--pin" {
		pins, args = append(pins, args[1]), args[2:]
	}
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: hutchd image build [--pin ref@sha256:…]... <name> [<context-dir>]")
	}
	b := &image.Builder{Root: root, CacheBytes: 20 << 30}
	var info image.Info
	var err error
	if len(args) == 1 {
		info, err = b.BuildDefault(ctx, os.Stdout)
	} else {
		files := map[string][]byte{}
		err = filepath.WalkDir(args[1], func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			rel, _ := filepath.Rel(args[1], p)
			files[rel], err = os.ReadFile(p)
			return err
		})
		if err == nil {
			info, err = b.Build(ctx, args[0], files, image.Options{Pins: pins}, os.Stdout)
		}
	}
	if err != nil {
		return err
	}
	fmt.Printf("built %s from %v\n", info.Name, info.Sources)
	return nil
}

// run is the machine's one daemon: the server's state and scheduling, and the
// worker that runs the boxes, joined in memory.
func run(ctx context.Context, root, fcVersion, socket string, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	host, _ := os.Hostname()
	// The name setup gave it, the SSH host it was set up as; a worker that became
	// the lead keeps the name it was added with.
	for _, f := range []string{"name", filepath.Join("worker-link", "name")} {
		if b, err := os.ReadFile(filepath.Join(root, "state", f)); err == nil && strings.TrimSpace(string(b)) != "" {
			host = strings.TrimSpace(string(b))
		}
	}
	name := fs.String("name", host, "this machine's name")
	httpListen := fs.String("http-listen", "", "HTTP/JSON API and MCP listen address (overrides api.listen)")
	previewListen := fs.String("preview-listen", "", "isolated HTTP preview proxy listen address (overrides api.preview_listen)")
	fs.Parse(args[1:])
	id, err := workerID(root)
	if err != nil {
		return err
	}
	w, err := worker.New(root, fcVersion)
	if err != nil {
		return err
	}
	dir := filepath.Dir(socket)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	// The directory may have been there already, open to everyone.
	if socket == client.Socket {
		if err := os.Chmod(dir, 0o750); err != nil {
			return err
		}
	}
	if g, err := user.LookupGroup("hutch"); err == nil {
		gid, _ := strconv.Atoi(g.Gid)
		if err := os.Chown(dir, 0, gid); err != nil {
			return err
		}
	}
	fenced, ferr := os.ReadFile(filepath.Join(root, "fenced"))
	why := strings.TrimSpace(string(fenced))
	if ld := link.Dir(filepath.Join(root, "link")); ld.Enrolled() {
		log.Printf("hutchd %s on %s, data in %s: a worker of another machine's lead", version.String(), ld.Name(), root)
		a := agent.Start(ctx, w, ld.Name(), ld)
		a.Restart = restart
		drain := a.Drain
		drainOnStop.Store(&drain)
		if ferr == nil {
			log.Printf("fenced: %s; it dials no lead until hutch machine add", why)
			if err := a.Fence(ctx, why); err != nil {
				log.Printf("fenced: %v", err)
			}
			return a.ServeCLI(ctx, socket, ld)
		}
		go func() {
			if err := a.ServeCLI(ctx, socket, ld); err != nil {
				log.Printf("cli: %v", err)
			}
		}()
		a.Link(ctx, ld)
		return nil
	}
	// A fenced lead: another machine leads in its place. Its state goes aside,
	// never deleted, and its boxes sleep until it's added as a worker.
	if ferr == nil {
		log.Printf("hutchd %s on %s: fenced: %s; its boxes stay asleep until hutch machine add makes it a worker", version.String(), *name, why)
		if err := server.SetAside(filepath.Join(root, "state")); err != nil {
			return err
		}
		a := agent.Start(ctx, w, *name, "")
		if err := a.Fence(ctx, why); err != nil {
			log.Printf("fenced: %v", err)
		}
		return a.ServeCLI(ctx, socket, "")
	}
	s, err := server.New(server.Config{Dir: filepath.Join(root, "state"), Local: id, Socket: socket, HTTPListen: *httpListen, PreviewListen: *previewListen, Restart: restart,
		Fence: func(why string) { writeFenced(root, why); restart() }})
	if err != nil {
		return err
	}
	// The lead's own worker runs here too, so it keeps running until the drain ends.
	drain := func() { s.Drain(drainGrace) }
	drainOnStop.Store(&drain)
	// Recovered before the lead says hello: the pipe between them is never
	// reopened, so a hello that times out leaves this machine offline.
	local := agent.Start(ctx, w, *name, "")
	drainBoth := func() { s.Drain(drainGrace); local.Drain() }
	drainOnStop.Store(&drainBoth)
	a, b := net.Pipe()
	go func() {
		if err := local.Serve(ctx, a); err != nil && ctx.Err() == nil {
			log.Printf("worker: %v", err)
		}
	}()
	go s.AttachWorker(ctx, id, *name, b)
	log.Printf("hutchd %s on %s, data in %s", version.String(), *name, root)
	return s.Run(ctx)
}

// join enrolls this machine as a worker of another machine's lead. A machine
// that keeps its own state can't join: it leads.
func join(ctx context.Context, root string, args []string) error {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	lead := fs.String("lead", "", "the lead's link address, host:port")
	token := fs.String("token", "", "a token from hutch machine add")
	name := fs.String("name", "", "this machine's name")
	fs.Parse(args[1:])
	if *lead == "" || *token == "" || *name == "" {
		return errors.New("usage: hutchd join --lead HOST:PORT --token TOKEN --name NAME")
	}
	if _, err := os.Stat(filepath.Join(root, "state", "hutch.db")); err == nil {
		return fmt.Errorf("this machine has its own Hutch state in %s; it can't join another", filepath.Join(root, "state"))
	}
	// A machine added again replaces its old enrollment once the new one succeeds.
	dir := filepath.Join(root, "link")
	os.RemoveAll(dir + ".new")
	id, err := link.Enroll(ctx, link.Dir(dir+".new"), *lead, *token, *name)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := disk.Rename(dir+".new", dir); err != nil {
		return err
	}
	if err := disk.Write(filepath.Join(root, "worker-id"), []byte(id+"\n"), 0o600); err != nil {
		return err
	}
	// The lead it joins decides about its boxes from now on.
	if err := disk.Remove(filepath.Join(root, "fenced")); err != nil {
		return err
	}
	fmt.Printf("joined %s as %s\n", *lead, id)
	return nil
}

// workerID is this machine's worker ID, made on first start.
func workerID(root string) (string, error) {
	path := filepath.Join(root, "worker-id")
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 6)
	rand.Read(b)
	id := "w-" + hex.EncodeToString(b)
	return id, disk.Write(path, []byte(id+"\n"), 0o600)
}

// fence stops this machine acting on its own, as another takes its boxes: it
// records why, kills the running hutchd (SIGKILL works on a paused one too; the
// boxes' VMs live on), and starts it again fenced, which puts every box to sleep.
func fence(root string, args []string) error {
	why := "another machine took over its boxes"
	if len(args) > 1 {
		why = strings.Join(args[1:], " ")
	}
	if err := writeFenced(root, why); err != nil {
		return err
	}
	exec.Command("systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", "hutchd").Run()
	if out, err := exec.Command("systemctl", "restart", "hutchd").CombinedOutput(); err != nil {
		return fmt.Errorf("restart hutchd: %w: %s", err, out)
	}
	fmt.Println("fenced:", why)
	return nil
}

func writeFenced(root, why string) error {
	return disk.Write(filepath.Join(root, "fenced"), []byte(why+"\n"), 0o600)
}

// restart restarts hutchd from within it: systemd stops this process, and the
// boxes' VMs live on.
func restart() {
	if out, err := exec.Command("systemctl", "--no-block", "restart", "hutchd").CombinedOutput(); err != nil {
		log.Printf("restart hutchd: %v: %s", err, out)
	}
}
