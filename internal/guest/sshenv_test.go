//go:build linux

package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHEnvPAM(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sshd")
	conf := filepath.Join(dir, "conf")
	if err := os.WriteFile(p, []byte("session required pam_env.so\n@include common-session"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := sshEnvPAM(p, conf); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	got := string(b)
	for _, file := range []string{"/etc/hutch/env", "/etc/hutch/desktop"} {
		if n := strings.Count(got, "envfile="+file); n != 1 {
			t.Fatalf("want one line for %s, got %d:\n%s", file, n, got)
		}
	}
	if !strings.Contains(got, "@include common-session\n# Hutch") || !strings.Contains(got, "session optional pam_env.so envfile=/etc/hutch/env conffile="+conf+"\n") {
		t.Fatalf("unexpected file:\n%s", got)
	}
}

func TestSSHEnvPAMNoSSHD(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sshd")
	conf := p + ".conf"
	if err := sshEnvPAM(p, conf); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("created %s", p)
	}
}

func TestSSHEnvPAMUnwritable(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sshd")
	conf := filepath.Join(dir, "conf")
	if err := os.WriteFile(p, []byte("session required pam_env.so\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes read-only files")
	}
	if err := sshEnvPAM(p, conf); err == nil {
		t.Fatal("want an error for an unwritable file")
	}
}

func TestSSHEnvPAMUnreadable(t *testing.T) {
	if err := sshEnvPAM(t.TempDir(), filepath.Join(t.TempDir(), "c")); err == nil {
		t.Fatal("want an error when the path is a directory")
	}
}

func TestSSHEnvPAMUpgradesOldLine(t *testing.T) {
	dir := t.TempDir()
	p, conf := filepath.Join(dir, "sshd"), filepath.Join(dir, "conf")
	old := "session required pam_env.so\n# Hutch: the keys proxy's environment for ssh sessions.\nsession optional pam_env.so envfile=/etc/hutch/env\n"
	if err := os.WriteFile(p, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sshEnvPAM(p, conf); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if n := strings.Count(string(b), "envfile=/etc/hutch/env"); n != 1 || !strings.Contains(string(b), "conffile="+conf) {
		t.Fatalf("old line not replaced:\n%s", b)
	}
	c, _ := os.ReadFile(conf)
	if !strings.HasPrefix(string(c), "PATH DEFAULT=@{HOME}/.local/bin:") {
		t.Fatalf("conf: %s", c)
	}
}

func TestSSHEnvPAMConfUnwritable(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sshd")
	os.WriteFile(p, []byte("session required pam_env.so\n"), 0o644)
	if err := sshEnvPAM(p, filepath.Join(dir, "no", "conf")); err == nil {
		t.Fatal("want an error when the PATH conf can't be written")
	}
}
