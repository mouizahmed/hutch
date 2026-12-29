package agents

import (
	"bytes"
	"encoding/json"
	"errors"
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

// sampleOpenCode1Export is a session as OpenCode 1.19's opencode export prints it.
const sampleOpenCode1Export = `{
  "info": {"id":"ses_v1sample","slug":"tidy-river","projectID":"1e92e9d3ca92","directory":"/home/me/app","path":"","title":"v1 sample","agent":"build","version":"1.19.6","cost":0,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1796899778865,"updated":1796899780090}},
  "messages": [{"info":{"role":"user","time":{"created":1796899780073},"agent":"build","model":{"providerID":"opencode","modelID":"big-pickle"},"id":"msg_1","sessionID":"ses_v1sample"},
    "parts":[{"type":"text","text":"edit /home/me/app/README.md, not /home/me/app-2/x","id":"prt_1","sessionID":"ses_v1sample","messageID":"msg_1"}]}]
}`

func TestOpenCodeImport(t *testing.T) {
	to := "/home/me/app/.hutch/worktrees/b"
	id, dir, body, err := OpenCodeImport([]byte(sampleOpenCodeExport+"\n"), "/home/me/app", to, 2)
	if err != nil || id != "ses_sample1" || dir != to {
		t.Fatalf("OpenCode 2: %q %q %v", id, dir, err)
	}
	var in2 struct {
		Info     struct{ ID string }
		Messages []struct{ Text string }
		Location struct{ Directory string }
	}
	if err := json.Unmarshal(body, &in2); err != nil {
		t.Fatal(err)
	}
	if in2.Info.ID != id || in2.Location.Directory != to || len(in2.Messages) != 3 ||
		in2.Messages[0].Text != "fix "+to+"/main.go, not /home/me/app-2/x" {
		t.Fatalf("OpenCode 2 import body %s", body)
	}

	id, dir, body, err = OpenCodeImport([]byte(sampleOpenCode1Export), "/home/me/app", to, 1)
	if err != nil || id != "ses_v1sample" || dir != to {
		t.Fatalf("OpenCode 1: %q %q %v", id, dir, err)
	}
	var in1 struct {
		Info     struct{ Directory string }
		Messages []struct{ Parts []struct{ Text string } }
	}
	if err := json.Unmarshal(body, &in1); err != nil || in1.Info.Directory != to ||
		in1.Messages[0].Parts[0].Text != "edit "+to+"/README.md, not /home/me/app-2/x" {
		t.Fatalf("OpenCode 1 import body %s (%v)", body, err)
	}

	for _, c := range []struct {
		export string
		dest   int
	}{{sampleOpenCodeExport, 1}, {sampleOpenCode1Export, 2}} {
		if _, _, _, err := OpenCodeImport([]byte(c.export), "/a", "/b", c.dest); !errors.Is(err, ErrOpenCodeVersions) {
			t.Errorf("into OpenCode %d: %v, want ErrOpenCodeVersions", c.dest, err)
		}
	}
	if _, _, _, err := OpenCodeImport([]byte(`{"data":{}}`), "/a", "/b", 2); err == nil {
		t.Fatal("an export with no session imported")
	}
}

func TestParseOpenCodeSessions(t *testing.T) {
	v2, err := ParseOpenCodeSessions([]byte(`{"data":[{"id":"ses_b","time":{"created":1,"updated":1796810739171},"location":{"directory":"/home/me/app"}},{"id":"ses_a","time":{"updated":1796809923392}}],"cursor":{}}`))
	if err != nil || len(v2) != 2 || v2[0].ID != "ses_b" || v2[0].Dir != "/home/me/app" || v2[0].Modified.UnixMilli() != 1796810739171 {
		t.Fatalf("OpenCode 2 list = %+v, %v", v2, err)
	}
	v1, err := ParseOpenCodeSessions([]byte("[\n  {\"id\": \"ses_c\", \"title\": \"probe\", \"updated\": 1796899699382, \"created\": 1796899699382, \"projectId\": \"1e92\", \"directory\": \"/workspace/docs\"}\n]\n"))
	if err != nil || len(v1) != 1 || v1[0].ID != "ses_c" || v1[0].Dir != "/workspace/docs" || v1[0].Modified.UnixMilli() != 1796899699382 {
		t.Fatalf("OpenCode 1 list = %+v, %v", v1, err)
	}
	if none, err := ParseOpenCodeSessions(nil); err != nil || none != nil {
		t.Fatalf("empty list = %+v, %v", none, err)
	}
	exports, err := SplitOpenCodeExports([]byte(sampleOpenCode1Export + "\n" + sampleOpenCodeExport + "\n"))
	if err != nil || len(exports) != 2 {
		t.Fatalf("SplitOpenCodeExports = %d, %v", len(exports), err)
	}
}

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
	v, err := RunOpenCode(home, nil, "version")
	if err != nil {
		t.Fatal(err)
	}
	sample := map[int]string{1: sampleOpenCode1Export, 2: sampleOpenCodeExport}[OpenCodeVersion(v)]
	id, _, body, err := OpenCodeImport([]byte(sample), "/home/me/app", dir, OpenCodeVersion(v))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunOpenCode(home, bytes.NewReader(body), "import", id, dir); err != nil {
		t.Fatal(err)
	}
	s, err := LatestSession(Builtin()["opencode"], home, dir)
	if err != nil || s == nil || s.ID != id {
		t.Fatalf("LatestSession = %+v, %v", s, err)
	}
	out, err := RunOpenCode(home, nil, "export", id)
	exports, serr := SplitOpenCodeExports(out)
	if err != nil || serr != nil || len(exports) != 1 {
		t.Fatalf("export = %s, %v %v", out, err, serr)
	}
	if !strings.Contains(string(out), dir+"/") {
		t.Fatalf("export lost the moved paths: %s", out)
	}
	if _, _, body, err = OpenCodeImport(exports[0], dir, dir, OpenCodeVersion(v)); err != nil {
		t.Fatal(err)
	}
	if _, err := RunOpenCode(home, bytes.NewReader(body), "import", id, dir); err != nil {
		t.Fatalf("re-import: %v", err)
	}
}

// OpenCode lists Go's models only when it sees a key, which also lists
// pay-as-you-go models that no login here can run. Each model's levels are its
// variants.
func TestOpenCodeListsGoModels(t *testing.T) {
	bin := t.TempDir()
	fake := "#!/bin/sh\nif [ \"$1\" = api ]; then echo '{\"data\":[{\"providerID\":\"anthropic\",\"id\":\"a\",\"variants\":[{\"id\":\"low\"},{\"id\":\"persistent\"}]}]}'; exit; fi\necho anthropic/a\nif [ -n \"$OPENCODE_API_KEY\" ] && [ \"$2\" = --standalone ]; then echo opencode/paid; echo opencode-go/kimi-k3; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	cmd := exec.Command("bash", "-o", "pipefail", "-c", Builtin()["opencode"].ListModels)
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil || string(out) != "anthropic/a\tlow,persistent\nopencode-go/kimi-k3\n" {
		t.Fatalf("list = %q, %v", out, err)
	}
}
