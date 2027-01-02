//go:build runtime && linux

package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/webui"
)

// waitWindow waits for a window whose title or class holds $1.
const waitWindow = `window() {
  for i in $(seq 100); do xwininfo -root -tree | grep -iF -- "$1" && return; sleep 0.2; done
  echo "no window $1:" >&2; xwininfo -root -tree >&2; tail -n 20 /var/log/hutch/desktop-*.log >&2; return 1
}
screen() {
  for i in $(seq 75); do xrandr | grep -qF "current $1" && return; sleep 0.2; done
  echo "the screen isn't $1:" >&2; xrandr >&2; return 1
}
named() {
  for i in $(seq 75); do curl -fsS localhost:6080/manifest.json 2>/dev/null | grep -qF "\"name\":\"$1 · Hutch\"" && return; sleep 0.2; done
  echo "the page isn't named $1:" >&2; curl -sS localhost:6080/manifest.json >&2; return 1
}
`

// driveDesktop types a line into Mousepad and saves it, as an agent would, through
// the server each agent's config names, started with as little as Codex gives one.
func driveDesktop(t *testing.T, id string) {
	t.Helper()
	inBox(t, id, `before=$(pgrep -x cua-driver || true)
grep -qs hutch-desktop-mcp ~/.claude.json
for f in .codex/config.toml .config/opencode/opencode.json .pi/agent/mcp.json .gemini/config/mcp_config.json; do grep -q hutch-desktop-mcp ~/$f; done
for a in claude codex; do test -s ~/.$a/skills/desktop/SKILL.md; done
export $(cat /etc/hutch/desktop)
node -e "$1"
test "$(pgrep -x cua-driver || true)" = "$before"`, `
const { spawn } = require("child_process"), fs = require("fs")
const file = "/tmp/drive-" + process.pid + ".txt", sleep = (ms) => new Promise((ok) => setTimeout(ok, ms))
const until = async (what, f) => {
  for (let i = 0; i < 100; i++) { const got = await f(); if (got) return got; await sleep(100) }
  throw new Error("no " + what)
}
const main = async () => {
  fs.writeFileSync(file, "one\n")
  const app = spawn("mousepad", ["--disable-server", file], { stdio: "ignore" })
  const server = spawn("hutch-desktop-mcp", { stdio: ["pipe", "pipe", "inherit"], env: { HOME: process.env.HOME, PATH: process.env.PATH } })
  const gone = new Promise((ok) => server.on("exit", ok)), waiting = {}
  require("readline").createInterface({ input: server.stdout }).on("line", (l) => { const r = JSON.parse(l); waiting[r.id]?.(r) })
  let n = 0
  const call = (method, params) => new Promise((ok, fail) => {
    waiting[++n] = (r) => r.error || r.result.isError ? fail(new Error(JSON.stringify(r))) : ok(r.result)
    server.stdin.write(JSON.stringify({ jsonrpc: "2.0", id: n, method, params }) + "\n")
  })
  const tool = async (name, args) => (await call("tools/call", { name, arguments: args })).content.map((c) => c.text ?? c.type).join("\n")
  await call("initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "suite", version: "0" } })
  server.stdin.write('{"jsonrpc":"2.0","method":"notifications/initialized"}\n')
  const tools = (await call("tools/list", {})).tools.map((t) => t.name).sort().join()
  if (tools !== "apps,computer") throw new Error("its tools are " + tools)
  await until("window", async () => (await tool("apps", {})).includes(file))
  await tool("apps", { select: app.pid })
  const seen = await until("text in the window", async () => { const s = await tool("computer", {}); return /text "one/.test(s) && /\nimage/.test(s) && s })
  await tool("computer", { view: +seen.match(/view (\d+)/)[1], actions: [{ click: { point: [300, 200] } }, { insert: "two" }, { shortcut: "save" }] })
  await until("saved line", () => /^one\ntwo\n?$/.test(fs.readFileSync(file, "utf8")))
  server.stdin.end()
  await gone
  app.kill()
}
main().then(() => process.exit(0), (e) => { console.error(e, fs.readFileSync(file, "utf8")); process.exit(1) })`)
}

type desktopLook struct {
	Session string `json:"session"`
	Content []struct {
		Type, Text, Data, MimeType string
	} `json:"content"`
	IsError bool `json:"is_error"`
}

func (l desktopLook) text() (out string) {
	for _, c := range l.Content {
		out += c.Text + "\n"
	}
	return out
}

func (s *suite) desktop(id, tool string, args any, session string) (int, desktopLook, string) {
	s.t.Helper()
	status, reply, err := s.request("POST", "/v1/boxes/"+id+"/desktop", map[string]any{"tool": tool, "arguments": args, "session": session})
	var l desktopLook
	if err == nil {
		err = json.Unmarshal(reply, &l)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return status, l, string(reply)
}

var viewNumber = regexp.MustCompile(`Current view (\d+)`)

// openOutside starts Mousepad on a new file and selects it, through /v1 alone.
func (s *suite) openOutside(id, file string) {
	s.t.Helper()
	s.must("PUT", "/v1/boxes/"+id+"/files", map[string]any{"path": file, "content": "one\n"}, nil)
	s.must("POST", "/v1/boxes/"+id+"/exec", map[string]any{"command": "DISPLAY=:1 setsid mousepad --disable-server " + file + " >/dev/null 2>&1 &"}, nil)
	s.selectOutside(id, file)
}

func (s *suite) selectOutside(id, file string) {
	s.t.Helper()
	pid := regexp.MustCompile(`"pid":(\d+),"title":"[^"]*` + regexp.QuoteMeta(file))
	for range 50 {
		_, l, _ := s.desktop(id, "apps", map[string]any{}, "")
		if m := pid.FindStringSubmatch(l.text()); m != nil {
			n, _ := strconv.Atoi(m[1])
			if status, l, body := s.desktop(id, "apps", map[string]any{"select": n}, ""); status != 200 || l.IsError {
				s.t.Fatalf("select %d: %d %s", n, status, body)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatal("no window for " + file)
}

func (s *suite) look(id string) (session string, view int) {
	s.t.Helper()
	for range 20 {
		status, l, body := s.desktop(id, "computer", map[string]any{}, "")
		if status != 200 || l.IsError {
			s.t.Fatalf("look: %d %.2000s", status, body)
		}
		m := viewNumber.FindStringSubmatch(l.text())
		last := l.Content[len(l.Content)-1]
		if m != nil && last.MimeType == "image/png" && strings.Contains(l.text(), `text "one`) {
			n, _ := strconv.Atoi(m[1])
			return l.Session, n
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatal("no text in the window")
	return "", 0
}

func typing(view int, text string) map[string]any {
	return map[string]any{"view": view, "actions": []any{map[string]any{"click": map[string]any{"point": []int{300, 200}}}, map[string]any{"insert": text}, map[string]any{"shortcut": "save"}}}
}

func (s *suite) holds(id, file, want string) {
	s.t.Helper()
	var f struct{ Content string }
	for range 50 {
		s.must("GET", "/v1/boxes/"+id+"/files?path="+file, nil, &f)
		if strings.TrimSuffix(f.Content, "\n") == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.t.Errorf("%s holds %q, want %q", file, f.Content, want)
}

func (s *suite) driveOutside(id string) {
	s.t.Helper()
	const file = "/tmp/outside.txt"
	s.openOutside(id, file)
	session, view := s.look(id)
	// An agent in the box uses the desktop meanwhile, over a driver of its own.
	driveDesktop(s.t, id)
	if status, l, body := s.desktop(id, "computer", typing(view, "two"), session); status != 200 || l.IsError {
		s.t.Fatalf("typing: %d %.2000s", status, body)
	}
	s.holds(id, file, "one\ntwo")
	refused := func(why, session string, view int) {
		s.t.Helper()
		if status, l, body := s.desktop(id, "computer", typing(view, "stale"), session); status != 409 && status != 503 && !l.IsError {
			s.t.Errorf("%s: %d %.2000s", why, status, body)
		}
		time.Sleep(500 * time.Millisecond)
		s.holds(id, file, "one\ntwo")
	}
	refused("a view acted on already", session, view)
	for why, lose := range map[string]func(){
		"the driver died": func() { inBox(s.t, id, "pkill -x cua-driver") },
		"the box woke": func() {
			s.must("POST", "/v1/boxes/"+id+"/sleep", nil, nil)
			s.must("POST", "/v1/boxes/"+id+"/wake", nil, nil)
		},
		"hutchd restarted": func() {
			remote(s.t, "systemctl", "restart", "hutchd")
			daemonReady(s.t)
		},
	} {
		session, view := s.look(id)
		lose()
		refused(why, session, view)
		s.openOutside(id, "/tmp/other.txt")
		if now, again := s.look(id); now == session {
			s.t.Errorf("%s, and the session is still %s", why, now)
		} else {
			s.t.Logf("%s: view %d of %s, then view %d of %s", why, view, session, again, now)
		}
		refused(why+", and another looked", session, view)
		inBox(s.t, id, "pkill -f '[o]ther.txt'")
		s.selectOutside(id, file)
	}
}

// stuckDialog opens a dialog in the way that leaves it without keys.
func (s *suite) stuckDialog(id string) {
	s.t.Helper()
	const file = "/tmp/dialog.txt"
	s.openOutside(id, file)
	session, _ := s.look(id)
	for _, step := range []map[string]any{{"menu": []string{"File", "Save As..."}}, {"insert": "x"}} {
		_, l, _ := s.desktop(id, "computer", map[string]any{}, session)
		m := viewNumber.FindStringSubmatch(l.text())
		if m == nil {
			s.t.Fatalf("no view: %.1000s", l.text())
		}
		view, _ := strconv.Atoi(m[1])
		_, l, _ = s.desktop(id, "computer", map[string]any{"view": view, "actions": []any{step}}, session)
		if _, typed := step["insert"]; typed && !strings.Contains(l.text(), "Click its Cancel button by point") {
			s.t.Errorf("typing in the dialog: %.1000s", l.text())
		}
	}
	inBox(s.t, id, "pkill -f '[d]ialog.txt'")
}

// personFirst has xdotool as the person: to X, it types as the viewer does.
func (s *suite) personFirst(id string) {
	s.t.Helper()
	const file = "/tmp/person.txt"
	s.openOutside(id, file)
	session, view := s.look(id)
	inBox(s.t, id, `xdotool mousemove 20 20`)
	last := time.Now()
	if status, l, body := s.desktop(id, "computer", typing(view, "two"), session); status != 200 || !l.IsError || !strings.Contains(l.text(), "someone is using this desktop") {
		s.t.Errorf("typing while a person does: %d %.1000s", status, body)
	}
	session, view = s.look(id)
	s.holds(id, file, "one")
	time.Sleep(time.Until(last.Add(5 * time.Second)))
	if status, l, body := s.desktop(id, "computer", typing(view, "three"), session); status != 200 || l.IsError {
		s.t.Errorf("typing once they stopped: %d %.1000s", status, body)
	}
	s.holds(id, file, "one\nthree")
	inBox(s.t, id, "pkill -f '[p]erson.txt'")
}

// A box of an environment with desktop = true has the desktop running, with what
// people and agents start in it on it, and it goes where the box goes.
func TestDesktop(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", noAgents)
	e := s.environment("desktop", map[string]string{
		// The default image has the browser the suite's own only has a stub of.
		"Dockerfile":   "FROM ghcr.io/mouizahmed/hutch-default\n",
		"hutch.toml":   "desktop = true\nidle_timeout = \"1m\"\n[size]\ncpu = 2\nmemory = \"2G\"\n[disk]\nsize = \"12G\"\n",
		"services":     "exec sleep 987654\n",
		"on-create.sh": "until xset q >/dev/null 2>&1; do sleep 0.2; done\n",
		// A window a build leaves open isn't in every box.
		"verify.sh": "setsid mousepad >/dev/null 2>&1 &\n" + waitWindow + "window Mousepad\n",
	})
	e.mustPublish("")
	id := "desktop-" + s.nonce
	cleanupBox(t, id)
	s.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID}, nil)
	inBox(t, id, waitWindow+"named "+id+fmt.Sprintf(`
for f in favicon.ico icon-512.png; do curl -fsS localhost:6080/$f | sha256sum | grep -q %x; done`, sha256.Sum256(webui.Icon())))

	inBox(t, id, waitWindow+`window xfce4-panel
screen '1280 x 960'
pgrep -f 'sleep 987654' >/dev/null
if pgrep mousepad; then echo "the build's window is here" >&2; exit 1; fi
xset q | grep -q 'timeout:  0'
xprop -root _NET_NUMBER_OF_DESKTOPS | grep -q '= 1$'
test "$AGENT_BROWSER_HEADED" = true
# Selkies, on loopback only.
grep -q '0100007F:17C0 00000000:0000 0A' /proc/net/tcp`)
	t.Log("the desktop runs in a new box")

	inBox(t, id, `echo one >/tmp/first.txt; DISPLAY=:1 setsid mousepad --disable-server /tmp/first.txt >/dev/null 2>&1 &`)
	s.bareTitle(id, "/tmp/first.txt")
	// The window manager put in its place comes back once if it crashes.
	inBox(t, id, `pkill -KILL -x xfwm4
sleep 5
wm=$(pgrep -x xfwm4)
sleep 10
test "$(pgrep -x xfwm4)" = "$wm"`)
	inBox(t, id, "pkill -f '[f]irst.txt'")

	inBox(t, id, waitWindow+`export AGENT_BROWSER_HEADED=false AGENT_BROWSER_SESSION=viewer
agent-browser set viewport 1600 900
agent-browser open http://localhost:6080/
screen '1600 x 900'
agent-browser set viewport 1024 768
screen '1024 x 768'
agent-browser set viewport 800 2400
screen '800 x 2400'
test "$(agent-browser get title)" = "`+id+` · Hutch"
agent-browser close`)
	t.Log("the screen follows the viewer")
	driveDesktop(t, id)
	t.Log("an agent can use it, at the viewer's size")
	s.driveOutside(id)
	s.stuckDialog(id)
	t.Log("so can a caller outside, over /v1 alone")

	input := func() time.Duration {
		t.Helper()
		var st guestproto.Status
		mustCall(t, api.BoxStatus, api.IDParams{ID: id}, &st)
		if st.InputIdle == nil {
			t.Fatal("the box doesn't say when its desktop was last used")
		}
		return *st.InputIdle
	}
	var st guestproto.Status
	mustCall(t, api.BoxStatus, api.IDParams{ID: id}, &st)
	if st.DesktopCPU <= 0 {
		t.Error("the box doesn't say what CPU its desktop has used")
	}
	time.Sleep(3 * time.Second)
	if d := input(); d < 2*time.Second {
		t.Errorf("an untouched desktop was used %s ago", d)
	}
	inBox(t, id, `xdotool mousemove 10 10`)
	if d := input(); d >= 2*time.Second {
		t.Errorf("the pointer just moved, and the desktop was used %s ago", d)
	}

	s.personFirst(id)
	t.Log("an agent waits for a person")

	time.Sleep(2 * time.Second)
	inBox(t, id, `printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"apps","arguments":{}}}' | hutch-desktop-mcp`)
	if d := input(); d >= 2*time.Second {
		t.Errorf("an agent just used the desktop, and it was used %s ago", d)
	}

	inBox(t, id, waitWindow+`printf '<title>%s</title>' suite-agent >/tmp/agent.html
printf '<title>%s</title>' suite-link >/tmp/link.html
agent-browser open file:///tmp/agent.html
window suite-agent
agent-browser close
xdg-open /tmp/link.html >/dev/null 2>&1
window suite-link
exo-open --launch WebBrowser file:///tmp/agent.html >/dev/null 2>&1
window suite-agent
pkill chrome`)
	t.Log("the agents' browser and links open on it")

	const opened = waitWindow + `window Mousepad >/dev/null; pgrep mousepad`
	inBox(t, id, `setsid mousepad >/dev/null 2>&1 &`)
	pid := inBox(t, id, opened)
	mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
	mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
	if got := inBox(t, id, opened); got != pid {
		t.Errorf("after a wake the window's process is %s, was %s", got, pid)
	}
	driveDesktop(t, id)
	// The focus is on the lower of the two.
	inBox(t, id, waitWindow+`export $(cat /etc/hutch/desktop)
for f in low high; do
  echo one >/tmp/$f.txt
  setsid mousepad --disable-server /tmp/$f.txt >/dev/null 2>&1 &
  window /tmp/$f.txt >/dev/null
  sleep 1
done
xdotool search --onlyvisible --name /tmp/low.txt windowmove 40 60
xdotool search --onlyvisible --name /tmp/high.txt windowmove 600 300
xdotool search --onlyvisible --name /tmp/low.txt windowfocus`)
	const windows = `export $(cat /etc/hutch/desktop)
while pgrep -f '[h]utch-rename' >/dev/null; do sleep 0.2; done
sleep 1
xprop -root _NET_ACTIVE_WINDOW _NET_CLIENT_LIST_STACKING
for f in low high; do xdotool search --onlyvisible --name /tmp/$f.txt getwindowgeometry; done`
	before := inBox(t, id, windows)
	time.Sleep(3 * time.Second)
	fork := id + "-fork"
	cleanupBox(t, fork)
	s.must("POST", "/v1/boxes", map[string]any{"id": fork, "from": id}, nil)
	if got := inBox(t, fork, windows); got != before {
		t.Errorf("in a fork the windows are:\n%s\nand were:\n%s", got, before)
	}
	var forked guestproto.Status
	mustCall(t, api.BoxStatus, api.IDParams{ID: fork}, &forked)
	if forked.InputIdle == nil || *forked.InputIdle < 3*time.Second {
		t.Errorf("nobody used the fork, and its desktop was used %v ago", forked.InputIdle)
	}
	s.bareTitle(fork, "/tmp/low.txt")
	inBox(t, fork, `echo one >/tmp/new.txt; DISPLAY=:1 setsid mousepad --disable-server /tmp/new.txt >/dev/null 2>&1 &`)
	s.bareTitle(fork, "/tmp/new.txt")
	inBox(t, fork, `pkill -f '/tmp/(low|high|new)[.]txt'
while pgrep -f '/tmp/(low|high|new)[.]txt' >/dev/null; do sleep 0.2; done`)
	if got := inBox(t, fork, opened); got != pid {
		t.Errorf("in a fork the window's process is %s, was %s", got, pid)
	}
	inBox(t, fork, waitWindow+"named "+fork)
	driveDesktop(t, fork)
	t.Log("a window is there after a wake, and in a fork")

	inBox(t, fork, waitWindow+`pkill Xvfb; sleep 1
window xfce4-panel`)
	mustCall(t, api.BoxSleep, api.IDParams{ID: fork}, nil)
	remote(t, "hutchd", "box", "archive", fork)
	mustCall(t, api.BoxWake, api.IDParams{ID: fork}, nil)
	inBox(t, fork, waitWindow+`window xfce4-panel
screen '1280 x 960'
named `+fork)
	driveDesktop(t, fork)
	t.Log("it's back after its X server dies, and after a cold boot")
	s.screenshots(fork)
	s.stuckDesktop(fork)
	s.watched(fork)
}

// bareTitle checks that a window's title bar looks as it does when the window names
// no computer, which is all xfwm4 tells of the title it draws.
func (s *suite) bareTitle(id, file string) {
	s.t.Helper()
	var w, x, y, width int
	out := inBox(s.t, id, waitWindow+`export $(cat /etc/hutch/desktop)
while pgrep -f '[h]utch-rename' >/dev/null; do sleep 0.2; done
window `+file+` >/dev/null
sleep 1
w=$(xdotool search --onlyvisible --name `+file+`)
xdotool windowraise $w
sleep 1
echo $w
xwininfo -id $w | awk '/Absolute upper-left X|Absolute upper-left Y|Width/ { print $NF }'`)
	if _, err := fmt.Sscan(out, &w, &x, &y, &width); err != nil {
		s.t.Fatalf("where %s is: %q, %v", file, out, err)
	}
	bar := func() (pixels []color.Color) {
		s.t.Helper()
		status, shot, err := s.request("GET", "/v1/boxes/"+id+"/desktop/screenshot", nil)
		if err != nil || status != 200 {
			s.t.Fatalf("screenshot: %d %.300s, %v", status, shot, err)
		}
		img, err := png.Decode(bytes.NewReader(shot))
		if err != nil {
			s.t.Fatal(err)
		}
		for py := y - 20; py < y-4; py++ {
			for px := x; px < x+width; px++ {
				pixels = append(pixels, img.At(px, py))
			}
		}
		return pixels
	}
	titled := bar()
	inBox(s.t, id, fmt.Sprintf("DISPLAY=:1 xprop -id %d -remove WM_CLIENT_MACHINE; sleep 1", w))
	if !slices.Equal(titled, bar()) {
		s.t.Errorf("the title of %s in %s names a computer", file, id)
	}
	inBox(s.t, id, fmt.Sprintf(`DISPLAY=:1 xprop -id %d -f WM_CLIENT_MACHINE 8s -set WM_CLIENT_MACHINE "$(hostname)"`, w))
}

func (s *suite) screenshots(id string) {
	s.t.Helper()
	for _, c := range []struct{ screen, query, size string }{
		{"1280x960", "", "1280x960"}, {"3840x2160", "", "3840x2160"}, {"3840x2160", "&max_size=1280", "1280x720"}, {"1280x960", "&max_size=640", "640x480"},
	} {
		inBox(s.t, id, "xrandr --fb "+c.screen)
		remote(s.t, "curl", "-fsS", "-o", "/tmp/shot.png", "-H", quoteRemote("Authorization: Bearer "+s.token), quoteRemote("http://127.0.0.1:7420/v1/boxes/"+id+"/desktop/screenshot?x=1"+c.query))
		if got := remote(s.t, "python3", "-c", quoteRemote(`import struct;d=open("/tmp/shot.png","rb").read();assert d[:8]==b"\x89PNG\r\n\x1a\n";print("%dx%d"%struct.unpack(">II",d[16:24]))`)); strings.TrimSpace(got) != c.size {
			s.t.Errorf("a screen of %s, asked with %q, is a picture of %s", c.screen, c.query, got)
		}
	}
	file := filepath.Join(s.t.TempDir(), "screen.png")
	if out, err := s.cli("desktop", id, "--screenshot", file); err != nil {
		s.t.Error(out, err)
	}
	if data, err := os.ReadFile(file); err != nil || http.DetectContentType(data) != "image/png" {
		s.t.Errorf("hutch desktop --screenshot saved %d bytes, %v", len(data), err)
	}
	s.openOutside(id, "/tmp/mcp.txt")
	for _, args := range []map[string]any{{"box": id, "screenshot": true}, {"box": id, "tool": "computer", "arguments": map[string]any{}}} {
		raw, err := s.mcp("tools/call", map[string]any{"name": "hutch_desktop", "arguments": args})
		if err != nil || !strings.Contains(string(raw), `"mimeType":"image/png"`) {
			s.t.Errorf("hutch mcp, %v: %.500s, %v", args, raw, err)
		}
	}
}

// A program or a driver that stops answering holds a call up no longer than its limit.
func (s *suite) stuckDesktop(id string) {
	s.t.Helper()
	s.openOutside(id, "/tmp/stuck.txt")
	session, view := s.look(id)
	inBox(s.t, id, "pkill -STOP -f '[s]tuck.txt'")
	start := time.Now()
	if status, l, body := s.desktop(id, "computer", typing(view, "x"), session); status != 200 || !l.IsError || time.Since(start) > 30*time.Second {
		s.t.Errorf("a frozen program: %d %.1000s after %s", status, body, time.Since(start))
	}
	inBox(s.t, id, "pkill -CONT -f '[s]tuck.txt'; pkill -STOP -x cua-driver")
	start = time.Now()
	if status, _, body := s.desktop(id, "computer", map[string]any{}, ""); status != 503 || time.Since(start) > 75*time.Second {
		s.t.Errorf("a stopped driver: %d %.1000s after %s", status, body, time.Since(start))
	}
	s.selectOutside(id, "/tmp/stuck.txt")
	s.look(id)
}

// A page that asks for the screen every 3 seconds doesn't keep the box awake, nor wake it.
func (s *suite) watched(id string) {
	s.t.Helper()
	start := time.Now()
	for shots := 0; ; shots++ {
		status, reply, err := s.request("GET", "/v1/boxes/"+id+"/desktop/screenshot", nil)
		switch {
		case err == nil && status == 409 && strings.Contains(string(reply), "box_asleep"):
			s.t.Logf("asleep after %s and %d screenshots", time.Since(start).Round(time.Second), shots)
			if shots == 0 {
				s.t.Error("it slept before it was watched")
			}
			time.Sleep(5 * time.Second)
			if b, err := s.box(id); err != nil || !b.State.Sleeping() {
				s.t.Errorf("the screenshot woke it: %s, %v", b.State, err)
			}
			return
		case err != nil || status != 200:
			s.t.Fatalf("screenshot: %d %.300s, %v", status, reply, err)
		case time.Since(start) > 3*time.Minute:
			s.t.Fatalf("still awake after %d screenshots in %s, with idle_timeout = 1m", shots, time.Since(start))
		}
		time.Sleep(3 * time.Second)
	}
}

func TestAddDesktop(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", noAgents)
	add := func(id string) error { return s.v1("POST", "/v1/boxes/"+id+"/desktop/install", nil, nil) }
	cut := func(id string, by func()) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- add(id) }()
		inBox(t, id, `for i in $(seq 250); do ! pgrep -af '[d]pkg .*--unpack' >/dev/null || exit 0; sleep 0.1; done; exit 1`)
		by()
		if err := <-done; err == nil {
			t.Errorf("%s: it was cut off, and says it's done", id)
		}
		var b api.Box
		s.must("GET", "/v1/boxes/"+id, nil, &b)
		if b.Desktop {
			t.Errorf("%s has a desktop, halfway", id)
		}
	}
	for name, by := range map[string]func(id string){
		"restart": func(string) {
			remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
			daemonReady(t)
		},
		"cold": func(id string) {
			mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
			remote(t, "hutchd", "box", "archive", id)
			mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer s.under(t)()
			id := "add-" + name + "-" + s.nonce
			cleanupBox(t, id)
			s.must("POST", "/v1/boxes", map[string]any{"id": id, "image": "base", "vcpus": 2, "mem_mib": 2048}, nil)
			const run, running = `setsid sleep 7654321 >/dev/null 2>&1 & sleep 0.5; `, `pgrep -nf '[s]leep 7654321'`
			pid := inBox(t, id, run+running)
			cut(id, func() { by(id) })
			if name == "restart" {
				inBox(t, id, "sudo flock -w 25 /run/hutch/desktop-install.lock apt-get check")
			} else {
				pid = inBox(t, id, `test -z "${DISPLAY:-}"; `+run+running)
			}
			if err := add(id); err != nil {
				t.Fatal(err)
			}
			works := waitWindow + `for i in $(seq 75); do pgrep xfce4-panel >/dev/null && break; sleep 0.2; done
pgrep xfce4-panel >/dev/null
xset q >/dev/null
test "$DISPLAY" = :1
sudo apt-get check
named `
			inBox(t, id, works+id)
			driveDesktop(t, id)
			s.must("POST", "/v1/boxes/"+id+"/sleep", nil, nil)
			s.must("POST", "/v1/boxes/"+id+"/wake", nil, nil)
			if got := inBox(t, id, works+id+"\n"+running); !strings.HasSuffix(got, "\n"+pid) {
				t.Errorf("what ran before the install was %s, and now:\n%s", pid, got)
			}
			fork := id + "-fork"
			cleanupBox(t, fork)
			s.must("POST", "/v1/boxes", map[string]any{"id": fork, "from": id}, nil)
			inBox(t, fork, works+fork)
			mustCall(t, api.BoxSleep, api.IDParams{ID: fork}, nil)
			remote(t, "hutchd", "box", "archive", fork)
			mustCall(t, api.BoxWake, api.IDParams{ID: fork}, nil)
			inBox(t, fork, works+fork)
			for _, b := range []string{id, fork} {
				var box api.Box
				if s.must("GET", "/v1/boxes/"+b, nil, &box); !box.Desktop {
					t.Errorf("%s has no desktop to open", b)
				}
			}
		})
	}
}

// An image without apt-get can't have a desktop, and the build says so.
func TestDesktopNeedsApt(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", noAgents)
	e := s.environment("noapt", map[string]string{"hutch.toml": "desktop = true\n[size]\ncpu = 1\nmemory = \"1G\"\n", "Dockerfile": "FROM alpine:3.22\n"})
	if out, err := e.publish(""); err == nil || !strings.Contains(fmt.Sprint(err, out), "needs an image with apt-get") {
		t.Errorf("got %v, want the reason:\n%s", err, tail(out))
	}
}
