package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/dirtar"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// pushOpts is hutch run --push: the folder to copy in and the box to make.
type pushOpts struct {
	dir     string // local folder copied into /workspace
	workdir string // the command's folder under /workspace
	name    string
	from    string
	image   string
	on      string
	cpus    int
	memMiB  int
	keep    bool
	profile string
}

// pushCleanupTimeout bounds removing the box once the run is over or cancelled.
const pushCleanupTimeout = 2 * time.Minute

// runPushed creates a box, copies o.dir into its /workspace, runs argv there with
// its output streamed to stdout and stderr, and removes the box unless o.keep,
// on Ctrl-C too. A command that exits non-zero is an exitError with its code.
func runPushed(ctx context.Context, sess *yamux.Session, o pushOpts, argv []string, stdout, stderr io.Writer) (err error) {
	root, err := filepath.Abs(o.dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(root); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("--push %s: not a folder", o.dir)
	}
	files, err := dirtar.Files(root)
	if err != nil {
		return fmt.Errorf("--push %s: %w", o.dir, err)
	}
	workdir := "/workspace"
	if w := strings.Trim(o.workdir, "/"); w != "" {
		workdir = path.Join(workdir, w)
	}
	name := o.name
	if name == "" {
		if name, err = newBoxName(ctx, sess); err != nil {
			return err
		}
	}
	cfg, err := loadConfigIn(ctx, sess, o.on, root)
	if err != nil {
		return err
	}
	if err := cfg.Unsupported(); err != nil {
		return err
	}

	// From here the box may exist, so it is removed however the run ends. The
	// removal gets its own context: Ctrl-C has cancelled ctx.
	created := false
	defer func() {
		if o.keep && created {
			fmt.Fprintf(stderr, "hutch: kept %s\n", name)
			return
		}
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushCleanupTimeout)
		defer cancel()
		rmErr := rpc.Call(rmCtx, sess, api.BoxRm, api.RmParams{ID: name, Force: true}, nil)
		switch {
		case rmErr == nil:
		case !created && rpc.KindOf(rmErr) == rpc.NotFound:
			// It was never made.
		default:
			fmt.Fprintf(stderr, "hutch: removing %s: %v\n  hutch rm --force %s\n", name, rmErr, name)
			if err == nil {
				err = rmErr
			}
		}
	}()

	idle := api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")}
	allow, egress, domains := cfg.List("network.allow"), keys.EgressMode(cfg.String("network.egress")), cfg.List("network.domains")
	if err := checkAllow(allow); err != nil {
		return err
	}
	start := time.Now()
	var b api.Box
	if o.from != "" {
		err = callOperationOrCancel(ctx, sess, api.BoxFork, api.ForkParams{Source: o.from, ID: name, Idle: idle, Credentials: cfg.List("credentials"), Profile: o.profile,
			Allow: allow, Egress: egress, Domains: domains, Worker: o.on}, &b, stderr, stderr)
	} else {
		image, cpus, mem := o.image, o.cpus, o.memMiB
		if image == "" {
			image = api.DefaultImage
		}
		if image != api.DefaultImage {
			if cpus == 0 {
				cpus = int(cfg.Int("size.cpu"))
			}
			if mem == 0 {
				mem = int(cfg.Size("size.memory") >> 20)
			}
		}
		err = callOperationOrCancel(ctx, sess, api.BoxBoot, api.BootParams{ID: name, Image: image, VCPUs: cpus, MemMiB: mem, DiskBytes: cfg.Size("disk.size"),
			Idle: idle, Allow: allow, Egress: egress, Domains: domains, Worker: o.on,
			Credentials: append([]string{}, cfg.List("credentials")...), Profile: o.profile, Agents: true}, &b, stderr, stderr)
	}
	if err != nil {
		return err
	}
	created = true
	fmt.Fprintf(stderr, "hutch: %s started in %s; copying %s\n", name, time.Since(start).Round(time.Millisecond), plural(fmt.Sprint(len(files)), "file"))

	if err := pushFiles(ctx, sess, name, root, files); err != nil {
		return interrupted(ctx, err)
	}
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: name, Argv: argv, User: "dev", Dir: workdir}, stdout, stderr)
	if err != nil {
		return interrupted(ctx, err)
	}
	if code != 0 {
		return exitError(code)
	}
	return nil
}

// interrupted is err, or exit status 130 when Ctrl-C caused it.
func interrupted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return exitError(130)
	}
	return err
}

// pushFiles streams a tar of files under root into the box's /workspace.
func pushFiles(ctx context.Context, sess *yamux.Session, box, root string, files []string) error {
	pr, pw := io.Pipe()
	tarErr := make(chan error, 1)
	go func() {
		err := dirtar.Write(pw, root, files)
		pw.CloseWithError(err)
		tarErr <- err
	}()
	var errOut strings.Builder
	code, err := execWithInput(ctx, sess, api.ExecParams{ID: box, User: "dev", Argv: []string{"sh", "-c", `mkdir -p /workspace && exec tar -xf - -C /workspace`}}, pr, io.Discard, &errOut)
	pr.CloseWithError(errors.New("copy ended"))
	terr := <-tarErr
	switch {
	case err != nil:
		return fmt.Errorf("copying %s into %s: %w", root, box, err)
	case terr != nil:
		return fmt.Errorf("copying %s: %w", root, terr)
	case code != 0:
		return fmt.Errorf("copying %s into %s: tar exited %d: %s", root, box, code, strings.TrimSpace(errOut.String()))
	}
	return nil
}
