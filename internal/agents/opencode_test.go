package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sampleOpenCodeExport is a session as OpenCode 2.5's
// GET /api/experimental/session/{id}/export returns it.
const sampleOpenCodeExport = `{"data":{"info":{"id":"ses_sample1","projectID":"a621bf5c72a8","agent":"build","model":{"id":"claude-sonnet-4-5","providerID":"anthropic"},"cost":0.0015,"tokens":{"input":15132,"output":16,"reasoning":7,"cache":{"read":768,"write":0}},"outcome":"succeeded","time":{"created":1796809922599,"updated":1796809923392},"title":"Fix main","location":{"directory":"/home/me/app"}},"messages":[` +
	`{"id":"msg_1","time":{"created":1796809922643},"text":"fix /home/me/app/main.go, not /home/me/app-2/x","files":[],"agents":[],"type":"user"},` +
	`{"id":"msg_2","time":{"created":1796809922661,"completed":1796809923392},"type":"assistant","agent":"build","model":{"id":"claude-sonnet-4-5","providerID":"anthropic"},"content":[{"type":"text","text":"Done."}],"finish":"stop"},` +
	`{"id":"msg_3","time":{"created":1796809923396},"type":"idle","outcome":"succeeded"}]}}`

func TestOpenCodeImport(t *testing.T) {
	id, body, err := OpenCodeImport([]byte(sampleOpenCodeExport+"\n"), "/home/me/app", "/home/me/app/.hutch/worktrees/b")
	if err != nil || id != "ses_sample1" {
		t.Fatalf("OpenCodeImport = %q, %v", id, err)
	}
	var in struct {
		Info     struct{ ID string }
		Messages []struct{ Text string }
		Location struct{ Directory string }
	}
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	if in.Info.ID != id || in.Location.Directory != "/home/me/app/.hutch/worktrees/b" || len(in.Messages) != 3 ||
		in.Messages[0].Text != "fix /home/me/app/.hutch/worktrees/b/main.go, not /home/me/app-2/x" {
		t.Fatalf("import body %s", body)
	}
	if _, _, err := OpenCodeImport([]byte(`{"data":{}}`), "/a", "/b"); err == nil {
		t.Fatal("an export with no session imported")
	}
}

func TestParseOpenCodeSessions(t *testing.T) {
	ss, err := ParseOpenCodeSessions([]byte(`{"data":[{"id":"ses_b","time":{"created":1,"updated":1796810739171},"location":{"directory":"/home/me/app"}},{"id":"ses_a","time":{"updated":1796809923392}}],"cursor":{}}`))
	if err != nil || len(ss) != 2 || ss[0].ID != "ses_b" || ss[0].Modified.UnixMilli() != 1796810739171 {
		t.Fatalf("ParseOpenCodeSessions = %+v, %v", ss, err)
	}
}

// With OpenCode installed, a session goes in under a new directory and comes
// back out: found as the directory's latest, exported, and imported again over
// itself (as hutch local does to a session hutch cloud took).
func TestOpenCodeScriptRoundTrip(t *testing.T) {
	if bin, err := exec.LookPath("opencode"); err == nil {
		t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	} else if home, _ := os.UserHomeDir(); home != "" {
		if _, err := os.Stat(filepath.Join(home, ".opencode/bin/opencode")); err != nil {
			t.Skip("opencode is not installed")
		}
		t.Setenv("PATH", filepath.Join(home, ".opencode/bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	home := t.TempDir()
	for k, v := range map[string]string{"XDG_DATA_HOME": ".local/share", "XDG_CONFIG_HOME": ".config", "XDG_STATE_HOME": ".local/state", "XDG_CACHE_HOME": ".cache"} {
		t.Setenv(k, filepath.Join(home, v))
	}
	dir := filepath.Join(home, "app")
	os.MkdirAll(dir, 0o755)
	id, body, err := OpenCodeImport([]byte(sampleOpenCodeExport), "/home/me/app", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunOpenCode(home, bytes.NewReader(body), "import", id); err != nil {
		t.Fatal(err)
	}
	s, err := LatestSession(Builtin()["opencode"], home, dir)
	if err != nil || s == nil || s.ID != id {
		t.Fatalf("LatestSession = %+v, %v", s, err)
	}
	out, err := RunOpenCode(home, nil, "export", id)
	if err != nil || bytes.Count(bytes.TrimSpace(out), []byte("\n")) != 0 {
		t.Fatalf("export = %s, %v", out, err)
	}
	if !strings.Contains(string(out), dir+"/main.go") {
		t.Fatalf("export lost the moved paths: %s", out)
	}
	// Again over itself: the import replaces the session of that id.
	if _, body, err = OpenCodeImport(out, dir, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := RunOpenCode(home, bytes.NewReader(body), "import", id); err != nil {
		t.Fatalf("re-import: %v", err)
	}
}
