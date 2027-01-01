//go:build linux

package guest

import (
	"fmt"
	"os"
	"strings"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

const (
	sshdPAMPath = "/etc/pam.d/sshd"
	// sshPathConf sets PATH for sshd sessions with pam_env, which sshd applies
	// over its default: ~/.local/bin first, as userPath does for processes Hutch
	// starts, so a bare claude or codex resolves in `ssh box cmd` too. @{HOME} is
	// each user's own, so root's PATH only gains /root/.local/bin.
	sshPathConf = "/etc/security/hutch-pam-env.conf"
	sshPathLine = "PATH DEFAULT=@{HOME}/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n"
)

// sshEnvPAM makes sshd sessions, login or not, read guestproto.EnvPath and
// DesktopEnvPath themselves, so changes reach new ones without a second copy. The
// lines are optional, so a missing file never blocks a login. pam_env drops a
// value from its first '#' on; the values there have none.
func sshEnvPAM(path, pathConf string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(pathConf, []byte(sshPathLine), 0o644); err != nil {
		return fmt.Errorf("%s: %w", pathConf, err)
	}
	var keep []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if !strings.Contains(l, "envfile=/etc/hutch/") && !strings.HasPrefix(l, "# Hutch: ") {
			keep = append(keep, l)
		}
	}
	keep = append(keep, "# Hutch: the keys proxy's environment, PATH and the desktop's for ssh sessions.",
		"session optional pam_env.so envfile="+guestproto.EnvPath+" conffile="+pathConf,
		"session optional pam_env.so envfile="+guestproto.DesktopEnvPath)
	if err := os.WriteFile(path, []byte(strings.Join(keep, "\n")+"\n"), 0o644); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
