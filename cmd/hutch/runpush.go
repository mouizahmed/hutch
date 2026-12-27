package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/dirtar"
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
	size    sizeFlags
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
	memMiB, err := o.size.memMiB()
	if err != nil {
		return err
	}
	name := o.name

	// From here the box may exist, so it is removed however the run ends. The
	// removal gets its own context: Ctrl-C has cancelled ctx.
	created := false
	defer func() {
		if !created && rpc.KindOf(err) == rpc.Conflict {
			return // the name is another box's
		}
		if name == "" {
			return // nothing was made
		}
		if o.keep && created {
			fmt.Fprintf(stderr, "hutch: kept %s\n", name)
			return
		}
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushCleanupTimeout)
		defer cancel()
		rmErr := v1Do(rmCtx, sess, http.MethodDelete, v1Path("boxes", name)+"?force=true", nil, nil)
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

	start := time.Now()
	var b api.Box
	if o.from != "" {
		err = callOperationOrCancel(ctx, sess, api.BoxFork, api.ForkParams{Source: o.from, ID: name, VCPUs: o.size.cpu, MemMiB: memMiB, Profile: o.profile, Worker: o.on}, &b, stderr, stderr)
	} else {
		err = callOperationOrCancel(ctx, sess, api.BoxBoot, api.BootParams{ID: name, Image: cmp.Or(o.image, api.DefaultImage), VCPUs: o.size.cpu, MemMiB: memMiB,
			Worker: o.on, Profile: o.profile, Agents: true}, &b, stderr, stderr)
	}
	if err != nil {
		name = createdName(ctx, sess, name, err)
		return err
	}
	name, created = b.ID, true
	printWithheld(b.Environment, b.Withheld)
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
