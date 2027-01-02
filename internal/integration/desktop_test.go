//go:build runtime && linux

package integration

import (
	"crypto/sha256"
	"fmt"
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
	inBox(t, id, `grep -qs hutch-desktop-mcp ~/.claude.json
for f in .codex/config.toml .config/opencode/opencode.json .pi/agent/mcp.json .gemini/config/mcp_config.json; do grep -q hutch-desktop-mcp ~/$f; done
for a in claude codex; do test -s ~/.$a/skills/desktop/SKILL.md; done
export $(cat /etc/hutch/desktop)
node -e "$1"
! pgrep -x cua-driver`, `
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

// A box of an environment with desktop = true has the desktop running, with what
// people and agents start in it on it, and it goes where the box goes.
func TestDesktop(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", noAgents)
	e := s.environment("desktop", map[string]string{
		// The default image has the browser the suite's own only has a stub of.
		"Dockerfile":   "FROM ghcr.io/mouizahmed/hutch-default\nRUN apt-get update && apt-get install -y --no-install-recommends x11-utils xdotool\n",
		"hutch.toml":   "desktop = true\n[size]\ncpu = 2\nmemory = \"2G\"\n[disk]\nsize = \"12G\"\n",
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
screen '1280 x 800'
pgrep -f 'sleep 987654' >/dev/null
if pgrep mousepad; then echo "the build's window is here" >&2; exit 1; fi
xset q | grep -q 'timeout:  0'
xprop -root _NET_NUMBER_OF_DESKTOPS | grep -q '= 1$'
test "$AGENT_BROWSER_HEADED" = true
# Selkies, on loopback only.
grep -q '0100007F:17C0 00000000:0000 0A' /proc/net/tcp`)
	t.Log("the desktop runs in a new box")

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
	fork := id + "-fork"
	cleanupBox(t, fork)
	s.must("POST", "/v1/boxes", map[string]any{"id": fork, "from": id}, nil)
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
screen '1280 x 800'
named `+fork)
	driveDesktop(t, fork)
	t.Log("it's back after its X server dies, and after a cold boot")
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
