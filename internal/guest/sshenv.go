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

// sshEnvPAM makes sshd sessions read guestproto.EnvPath itself, as login and
// non-interactive sessions both run the PAM session stack and pam_env exports what
// it reads to the session's process. Reading the one file at each session start
// means the keys proxy's changes reach new sessions without a second copy. The
// line is optional so a missing file never blocks a login. A box without sshd's PAM
// config is left alone. The same line sets PATH from pathConf. pam_env drops a value from its first '#' on; the values
// the machine writes (placeholders, proxy and base URLs) have none.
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
	line := "session optional pam_env.so envfile=" + guestproto.EnvPath + " conffile=" + pathConf
	var keep []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		// An earlier Hutch's line, without conffile, is replaced.
		if t := strings.TrimSpace(l); t == line {
			return nil
		} else if strings.Contains(t, "envfile="+guestproto.EnvPath) || strings.HasPrefix(t, "# Hutch: the keys proxy") {
			continue
		}
		keep = append(keep, l)
	}
	keep = append(keep, "# Hutch: the keys proxy's environment and PATH for ssh sessions.", line)
	if err := os.WriteFile(path, []byte(strings.Join(keep, "\n")+"\n"), 0o644); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
