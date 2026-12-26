package boxgit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/boxgit"
	"github.com/mouizahmed/hutch/internal/boxgit/boxgittest"
)

// Looking at a repository neither rewrites its index nor waits for its lock.
func TestReadsOnlyRead(t *testing.T) {
	for name, read := range map[string]func(context.Context, boxgit.Run) (any, error){
		"status": func(ctx context.Context, run boxgit.Run) (any, error) {
			return boxgit.GetStatus(ctx, run)
		},
		"diff of a touched file": func(ctx context.Context, run boxgit.Run) (any, error) {
			return boxgit.GetDiff(ctx, run, boxgit.File{Path: "same.txt", Kind: boxgit.Unstaged}, 0)
		},
		"branch diff": func(ctx context.Context, run boxgit.Run) (any, error) {
			return boxgit.BranchDiff(ctx, run, "main", 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := boxgittest.Repo(t)
			run := func(ctx context.Context, argv, env []string) ([]byte, []byte, int, error) {
				c := exec.CommandContext(ctx, argv[0], argv[1:]...)
				c.Dir, c.Env = dir, append(os.Environ(), env...)
				var out, errOut bytes.Buffer
				c.Stdout, c.Stderr = &out, &errOut
				err := c.Run()
				if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
					return out.Bytes(), errOut.Bytes(), exit.ExitCode(), nil
				}
				return out.Bytes(), errOut.Bytes(), 0, err
			}
			out := boxgittest.OnlyReads(t, dir, func() (string, error) {
				v, err := read(t.Context(), run)
				return fmt.Sprintf("%+v", v), err
			})
			if strings.Contains(out, "same.txt") {
				t.Errorf("a file that was only touched shows: %s", out)
			}
		})
	}
}
