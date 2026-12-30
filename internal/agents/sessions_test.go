package agents

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionHandoff(t *testing.T) {
	home := t.TempDir()
	write := func(rel, data string, age time.Duration) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte(data), 0o600)
		at := time.Now().Add(-age)
		os.Chtimes(p, at, at)
	}
	write(".claude/projects/-home-me-app/old.jsonl", "{}\n", time.Hour)
	write(".claude/projects/-home-me-app/new.jsonl", "{}\n", time.Minute)
	write(".claude/projects/-home-me-app/new/subagents/a.jsonl", "{}\n", time.Minute)
	write(".claude/projects/-home-me-app-2/newest.jsonl", "{}\n", 0)
	write(".codex/sessions/2026/10/27/rollout-1-main.jsonl", `{"type":"session_meta","payload":{"id":"main","cwd":"/home/me/app"}}`+"\n", time.Minute)
	write(".pi/agent/sessions/--home-me-app--/2026-12-10T13-32-10-515Z_old.jsonl", "{}\n", time.Hour)
	write(".pi/agent/sessions/--home-me-app--/2026-12-10T13-34-32-916Z_01a26029-a9d3.jsonl", "{}\n", time.Minute)
	write(".pi/agent/sessions/--home-me-app-2--/2026-12-10T13-40-00-000Z_sibling.jsonl", "{}\n", 0)
	write(".codex/sessions/2026/10/27/rollout-2-sub.jsonl", `{"type":"session_meta","payload":{"id":"sub","cwd":"/home/me/app","parent_thread_id":"main"}}`+"\n", 0)

	s := Builtin()
	c, _ := LatestSession(s["claude"], home, "/home/me/app")
	if c == nil || c.ID != "new" || len(c.Files) != 2 {
		t.Fatalf("claude: %+v", c)
	}
	x, _ := LatestSession(s["codex"], home, "/home/me/app")
	if x == nil || x.ID != "main" {
		t.Fatalf("codex: %+v", x)
	}
	p, _ := LatestSession(s["pi"], home, "/home/me/app")
	if p == nil || p.ID != "01a26029-a9d3" || len(p.Files) != 1 {
		t.Fatalf("pi: %+v", p)
	}
	if rel, _ := Relocate("pi", filepath.ToSlash(p.Files[0]), nil, "/home/me/app", "/workspace"); rel != ".pi/agent/sessions/--workspace--/2026-12-10T13-34-32-916Z_01a26029-a9d3.jsonl" {
		t.Errorf("pi rel %s", rel)
	}

	data := []byte(`{"cwd":"/home/me/app","file":"/home/me/app/main.go","other":"/home/me/app-2/x"}`)
	rel, out := Relocate("claude", ".claude/projects/-home-me-app/new.jsonl", data, "/home/me/app", "/home/me/app/.hutch/worktrees/b")
	if rel != ".claude/projects/-home-me-app--hutch-worktrees-b/new.jsonl" {
		t.Errorf("rel %s", rel)
	}
	want := `{"cwd":"/home/me/app/.hutch/worktrees/b","file":"/home/me/app/.hutch/worktrees/b/main.go","other":"/home/me/app-2/x"}`
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
}

// A box names the files its sessions come back as, on your computer.
func TestABoxWritesOnlySessionsOfItsCheckout(t *testing.T) {
	set := Builtin()
	for rel, want := range map[string]bool{
		".claude/projects/-workspace/a.jsonl":              true,
		".claude/projects/-workspace/a/tool-results/b.txt": true,
		".claude/projects/-home-me-app/memory/MEMORY.md":   true,
		".claude/projects/-workspace-sub/a.jsonl":          true,
		".claude/projects/-home-me-other/a.jsonl":          false,
		".claude/projects/-workspace-sub/memory/MEMORY.md": false,
		".claude/projects/-workspace":                      false,
		".claude/projects/-workspace/../../settings.json":  false,
		".claude/settings.json":                            false,
		".ssh/authorized_keys":                             false,
		".bashrc":                                          false,
		"/.claude/projects/-workspace/a.jsonl":             false,
	} {
		if got := set["claude"].FromBox(rel, "/home/me/app"); got != want {
			t.Errorf("claude %s = %v", rel, got)
		}
	}
	for rel, want := range map[string]bool{".codex/sessions/2026/1/2/r.jsonl": true, ".codex/config.toml": false, ".codex/sessions/2026/x.sh": false} {
		if got := set["codex"].FromBox(rel, "/workspace"); got != want {
			t.Errorf("codex %s = %v", rel, got)
		}
	}
	for rel, want := range map[string]bool{
		".pi/agent/sessions/--workspace--/a.jsonl":     true,
		".pi/agent/sessions/--workspace-sub--/a.jsonl": true,
		".pi/agent/sessions/--home-x--/a.jsonl":        false,
		".pi/agent/settings.json":                      false,
	} {
		if got := set["pi"].FromBox(rel, "/workspace"); got != want {
			t.Errorf("pi %s = %v", rel, got)
		}
	}
}
