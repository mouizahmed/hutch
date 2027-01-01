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
	fork := id + "-fork"
	cleanupBox(t, fork)
	s.must("POST", "/v1/boxes", map[string]any{"id": fork, "from": id}, nil)
	if got := inBox(t, fork, opened); got != pid {
		t.Errorf("in a fork the window's process is %s, was %s", got, pid)
	}
	inBox(t, fork, waitWindow+"named "+fork)
	t.Log("a window is there after a wake, and in a fork")

	inBox(t, fork, waitWindow+`pkill Xvfb; sleep 1
window xfce4-panel`)
	mustCall(t, api.BoxSleep, api.IDParams{ID: fork}, nil)
	remote(t, "hutchd", "box", "archive", fork)
	mustCall(t, api.BoxWake, api.IDParams{ID: fork}, nil)
	inBox(t, fork, waitWindow+`window xfce4-panel
screen '1280 x 800'
named `+fork)
	t.Log("it's back after its X server dies, and after a cold boot")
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
