//go:build linux

package agents

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/creack/pty"
)

// claudeBellHooks is the command of each hook Claude Code's seeds give it, by
// event.
func claudeBellHooks(t *testing.T) map[string]string {
	t.Helper()
	var managed map[string]any
	for _, s := range Builtin()["claude"].Seed {
		switch s.File {
		case "/etc/claude-code/managed-settings.json":
			managed = s.Merge
		case "~/.claude.json":
			// Claude Code's own idle bell would ring a second time per turn.
			if got := s.Merge["preferredNotifChannel"]; got != "notifications_disabled" {
				t.Errorf("preferredNotifChannel = %v, want notifications_disabled", got)
			}
		}
	}
	if managed == nil {
		t.Fatal("no managed-settings seed for claude")
	}
	// As the box gets it: JSON.
	data, err := json.Marshal(managed)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for event, groups := range settings.Hooks {
		if len(groups) != 1 || len(groups[0].Hooks) != 1 || groups[0].Hooks[0].Type != "command" {
			t.Fatalf("%s: %+v", event, groups)
		}
		out[event] = groups[0].Hooks[0].Command
	}
	if m := settings.Hooks["Notification"]; len(m) == 1 && m[0].Matcher != "permission_prompt" {
		t.Errorf("Notification matcher %q, want permission_prompt", m[0].Matcher)
	}
	return out
}

// Claude Code doesn't ring its idle bell on its first start in a box, so its
// seeded Stop and permission-prompt hooks ring it: on the terminal of the
// process that runs them (Claude Code), since hooks have no terminal of their own.
func TestClaudeBellHooksRingTheTerminal(t *testing.T) {
	hooks := claudeBellHooks(t)
	if hooks["Stop"] == "" || hooks["Notification"] == "" {
		t.Fatalf("hooks: %v", hooks)
	}
	for event, command := range hooks {
		t.Run(event, func(t *testing.T) {
			ptmx, tty, err := pty.Open()
			if err != nil {
				t.Skip("no pty:", err)
			}
			defer ptmx.Close()
			// sh stands in for Claude Code: the hook is its child, as Claude
			// Code runs hooks, and its output is the terminal. The hook's own
			// output is a pipe, as Claude Code gives it; a redirect instead
			// would, in dash, point the parent's own output elsewhere meanwhile.
			cmd := exec.Command("sh", "-c", `sh -c "$HOOK" </dev/null 2>&1 | cat >/dev/null; sleep 3`)
			cmd.Env = append(os.Environ(), "HOOK="+command)
			cmd.Stdout = tty
			start := time.Now()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			tty.Close()
			defer cmd.Process.Kill()
			buf := make([]byte, 16)
			_ = ptmx.SetReadDeadline(time.Now().Add(5 * time.Second))
			n, err := ptmx.Read(buf)
			if err != nil || !bytes.Equal(buf[:n], []byte{'\a'}) {
				t.Fatalf("read %q, %v: want a bell", buf[:n], err)
			}
			// A second after the turn ends, once Claude Code drew its last frame.
			if took := time.Since(start); took < 900*time.Millisecond {
				t.Errorf("rang after %s, want about a second", took)
			}
		})
	}
}

// A headless run's output is a pipe of JSON: the hooks leave it alone.
func TestClaudeBellHooksSkipAPipe(t *testing.T) {
	for event, command := range claudeBellHooks(t) {
		t.Run(event, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", `sh -c "$HOOK" </dev/null 2>&1 | cat >/dev/null; sleep 2`)
			cmd.Env = append(os.Environ(), "HOOK="+command)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(out)
			_ = cmd.Wait()
			if len(got) != 0 {
				t.Errorf("wrote %q to a pipe", got)
			}
		})
	}
}
