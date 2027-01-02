//go:build linux

package guest

import (
	"fmt"
	"log"
	"os"
	"syscall"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

const DesktopRuntimeDir = "/run/user/1000"

// Selkies' Xvfb, unlike the distribution's, can grow its screen and says what was
// drawn, so a still one costs nothing to stream.
const (
	// Tall enough for the buttons of GTK's file dialog.
	desktopX = `rm -f /tmp/.X1-lock /tmp/.X11-unix/X1
exec /opt/selkies/libexec/selkies/Xvfb :1 -screen 0 1280x960x24 -dpi 96 -nolisten tcp -noreset -s 0 -dpms`
	desktopBus = `rm -f $XDG_RUNTIME_DIR/bus
exec dbus-daemon --session --address=unix:path=$XDG_RUNTIME_DIR/bus --nofork --nopidfile`
	// Asked, as a socket left on the disk by a cold boot has no server.
	desktopWait = `until xset q >/dev/null 2>&1 && [ -S $XDG_RUNTIME_DIR/bus ]; do sleep 0.1; done
`
	// X counts its own start as input, which isn't a person's (see desktopMCP).
	desktopXFCE = desktopWait + `echo 9223372036854775807 >$XDG_RUNTIME_DIR/hutch-agent-input
exec startxfce4`
)

func desktopServices() []*service {
	if !hasDesktop() {
		return nil
	}
	for dir, mode := range map[string]os.FileMode{DesktopRuntimeDir: 0o700, "/tmp/.X11-unix": os.ModeSticky | 0o777} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("desktop: %v", err)
		}
		os.Chmod(dir, mode)
	}
	os.Chown(DesktopRuntimeDir, 1000, 1000)
	var out []*service
	for _, s := range []struct{ name, script string }{
		{"x", desktopX},
		{"bus", desktopBus},
		{"xfce", desktopXFCE},
		{"selkies", desktopWait + fmt.Sprintf(`exec selkies --addr=127.0.0.1 --port=%d --enable-https=false --enable-basic-auth=false \
  --audio-enabled=false --wayland=false --video-bitrate=20000 --ui-title="$(hostname) · Hutch" \
  --ui-icon=/etc/hutch/icon.png --ui-unfocused-image=/etc/hutch/icon.png --ui-show-logo=false`, guestproto.DesktopPort)},
	} {
		out = append(out, &service{name: "desktop: " + s.name, argv: []string{"/bin/sh", "-c", s.script}, uid: 1000,
			env: []string{"XDG_RUNTIME_DIR=" + DesktopRuntimeDir}, log: "/var/log/hutch/desktop-" + s.name + ".log"})
	}
	return out
}

// Selkies reads the box's name only as it starts, and init starts it again.
func restartSelkies() {
	for _, s := range initServices() {
		if s.Name == "desktop: selkies" && s.PID > 0 {
			syscall.Kill(-s.PID, syscall.SIGTERM)
		}
	}
}
