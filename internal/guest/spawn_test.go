//go:build linux

package guest

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A stopped run ends the commands its agent started in sessions of their own,
// and leaves what was already let go of.
func TestCancelEndsWhatTheCommandStarted(t *testing.T) {
	dir := t.TempDir()
	script := `setsid sh -c 'echo $$ > shell; sleep 300 & echo $! > nested; wait' &
( setsid sh -c 'echo $$ > server; exec sleep 300' & )
wait`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := proc{argv: []string{"/bin/sh", "-c", script}, dir: dir, group: true}.cmd(ctx)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := func(name string) (pid int) {
		t.Helper()
		for range 500 {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			if pid, _ = strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 {
				return pid
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s never started", name)
		return 0
	}
	shell, nested, server := pid("shell"), pid("nested"), pid("server")
	t.Cleanup(func() {
		for _, p := range []int{shell, nested, server} {
			syscall.Kill(p, syscall.SIGKILL)
		}
	})
	cancel()
	cmd.Wait()

	runs := func(pid int) bool {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		return err == nil && !strings.Contains(string(b), ") Z ")
	}
	for name, p := range map[string]int{"the command": shell, "its child": nested} {
		for i := 0; runs(p); i++ {
			if i == 200 {
				t.Fatalf("%s still runs after the cancel", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !runs(server) {
		t.Error("a server that had left the run was killed with it")
	}
}
