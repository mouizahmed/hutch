//go:build linux

package guest

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

const boxIDFile = "/var/lib/hutch-guest/box-id"

// restore readies a box that was just started or restored. copied says it is a
// copy of another box.
func restore(r guestproto.Restore) (copied bool, err error) {
	prev, _ := os.ReadFile(boxIDFile)
	copied = len(prev) > 0 && r.BoxID != "" && strings.TrimSpace(string(prev)) != r.BoxID
	return copied, identify(r, prev)
}

func identify(r guestproto.Restore, prev []byte) error {
	// A box saved before ssh sessions read the machine's environment.
	if _, err := os.Stat("/usr/sbin/sshd"); err == nil {
		if err := sshEnvPAM(sshdPAMPath, sshPathConf); err != nil {
			log.Printf("ssh environment: %v", err)
		}
	}
	if err := setClock(r.UnixNano); err != nil {
		return fmt.Errorf("set clock: %w", err)
	}
	if len(r.Seed) > 0 {
		if err := os.WriteFile("/dev/urandom", r.Seed, 0); err != nil {
			return fmt.Errorf("seed RNG: %w", err)
		}
	}
	if r.Hostname != "" {
		was, _ := os.Hostname()
		if err := setHostname(r.Hostname); err != nil {
			return fmt.Errorf("set hostname: %w", err)
		}
		if was != r.Hostname {
			restartSelkies()
			if hasDesktop() {
				go renameDesktop(was, r.Hostname)
			}
		}
	}

	if r.BoxID == "" || strings.TrimSpace(string(prev)) == r.BoxID {
		return nil
	}
	if err := newMachineID(); err != nil {
		return fmt.Errorf("machine-id: %w", err)
	}
	if err := newSSHHostKeys(); err != nil {
		return fmt.Errorf("ssh host keys: %w", err)
	}
	if err := os.MkdirAll("/var/lib/hutch-guest", 0o755); err != nil {
		return err
	}
	return os.WriteFile(boxIDFile, []byte(r.BoxID+"\n"), 0o644)
}

// setClock only moves the clock forward: a restored guest is always behind.
func setClock(unixNano int64) error {
	if unixNano <= time.Now().UnixNano() {
		return nil
	}
	tv := syscall.NsecToTimeval(unixNano)
	return syscall.Settimeofday(&tv)
}

func setHostname(name string) error {
	if err := syscall.Sethostname([]byte(name)); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/hostname", []byte(name+"\n"), 0o644); err != nil {
		return err
	}
	hosts := fmt.Sprintf("127.0.0.1 localhost\n127.0.1.1 %s\n", name)
	return os.WriteFile("/etc/hosts", []byte(hosts), 0o644)
}

func newMachineID() error {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	return os.WriteFile("/etc/machine-id", []byte(hex.EncodeToString(b)+"\n"), 0o444)
}

// newSSHHostKeys gives the box its own host keys; an image without sshd needs none.
func newSSHHostKeys() error {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		return nil
	}
	old, _ := filepath.Glob("/etc/ssh/ssh_host_*")
	for _, f := range old {
		os.Remove(f)
	}
	// Made under temporary names and renamed, ed25519 last: sshd starts once it exists.
	for _, t := range []string{"ecdsa", "ed25519"} {
		key := "/etc/ssh/ssh_host_" + t + "_key"
		os.Remove(key + ".tmp")
		os.Remove(key + ".tmp.pub")
		if out, err := exec.Command("ssh-keygen", "-q", "-t", t, "-N", "", "-f", key+".tmp").CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if err := os.Rename(key+".tmp.pub", key+".pub"); err != nil {
			return err
		}
		if err := os.Rename(key+".tmp", key); err != nil {
			return err
		}
	}
	// A running sshd reloads its host keys on SIGHUP.
	if b, err := os.ReadFile("/run/sshd.pid"); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			syscall.Kill(pid, syscall.SIGHUP)
		}
	}
	return nil
}
