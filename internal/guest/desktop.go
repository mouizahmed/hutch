//go:build linux

package guest

import (
	"fmt"
	"log"
	"os"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

const desktopRuntimeDir = "/run/user/1000"

// Xvfb's screen can't grow past its first size, so it starts at the largest a
// viewer may ask for, and shrinks before anything is drawn on it.
const (
	desktopX = `rm -f /tmp/.X1-lock /tmp/.X11-unix/X1
exec Xvfb :1 -screen 0 3840x2160x24 -dpi 96 -nolisten tcp -noreset -s 0 -dpms`
	desktopBus = `rm -f $XDG_RUNTIME_DIR/bus
exec dbus-daemon --session --address=unix:path=$XDG_RUNTIME_DIR/bus --nofork --nopidfile`
	// Asked, as a socket left on the disk by a cold boot has no server.
	desktopWait = `until xset q >/dev/null 2>&1 && [ -S $XDG_RUNTIME_DIR/bus ]; do sleep 0.1; done
`
	desktopXFCE = desktopWait + `if xrandr | grep -q 'current 3840 x 2160'; then
  xrandr --newmode 1280x800 0 1280 0 0 0 800 0 0 0
  xrandr --addmode screen 1280x800
  xrandr --output screen --mode 1280x800
fi
exec startxfce4`
)

// desktopServices are those of the desktop in an image that has one
// (agents.Desktop), none in another.
func desktopServices() []*service {
	if _, err := os.Stat(guestproto.DesktopEnvPath); err != nil {
		return nil
	}
	for dir, mode := range map[string]os.FileMode{desktopRuntimeDir: 0o700, "/tmp/.X11-unix": os.ModeSticky | 0o777} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("desktop: %v", err)
		}
		os.Chmod(dir, mode)
	}
	os.Chown(desktopRuntimeDir, 1000, 1000)
	var out []*service
	for _, s := range []struct{ name, script string }{
		{"x", desktopX},
		{"bus", desktopBus},
		{"xfce", desktopXFCE},
		{"selkies", desktopWait + fmt.Sprintf(`exec selkies --addr=127.0.0.1 --port=%d --enable-https=false --enable-basic-auth=false \
  --audio-enabled=false --wayland=false --video-bitrate=20000`, guestproto.DesktopPort)},
	} {
		out = append(out, &service{name: "desktop: " + s.name, argv: []string{"/bin/sh", "-c", s.script}, uid: 1000,
			env: []string{"XDG_RUNTIME_DIR=" + desktopRuntimeDir}, log: "/var/log/hutch/desktop-" + s.name + ".log"})
	}
	return out
}
