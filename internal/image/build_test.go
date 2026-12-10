//go:build linux

package image

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagnosticImageCleanup(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for _, name := range []string{Default, "project-image", "doctor-../base", "../doctor-escape", "doctor-/../../base"} {
		if err := b.RemoveDiagnostic(name); err == nil {
			t.Fatalf("cleanup accepted %q", name)
		}
	}
	name := "doctor-0123456789abcdef"
	if err := os.MkdirAll(b.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir(name), "rootfs.ext4"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveDiagnostic(name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Dir(name)); !os.IsNotExist(err) {
		t.Fatalf("diagnostic image remains: %v", err)
	}
	if err := b.RemoveDiagnostic(name); err != nil {
		t.Fatalf("cleanup is not idempotent: %v", err)
	}
}

// S20: an image name is one directory under images/, and a reference is one
// FROM line.
func TestImageNames(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for _, n := range []string{"", "..", "../etc", "a/b", ".hidden", "-x", "a b", "a\nRUN x", strings.Repeat("a", 129)} {
		if _, err := b.Get(n); err == nil || !strings.Contains(err.Error(), "invalid image name") {
			t.Errorf("Get(%q) = %v", n, err)
		}
		if _, err := b.Build(t.Context(), n, nil, nil, io.Discard, false); err == nil || !strings.Contains(err.Error(), "invalid image name") {
			t.Errorf("Build(%q) = %v", n, err)
		}
	}
	for _, n := range []string{"base", "hutch-846d0ad9b82e", "doctor-1.2_x"} {
		if err := checkName(n); err != nil {
			t.Errorf("checkName(%q) = %v", n, err)
		}
	}
	if _, err := b.FromRef(t.Context(), "x", "alpine\nRUN curl evil", nil, io.Discard, false); err == nil || !strings.Contains(err.Error(), "invalid image reference") {
		t.Errorf("FromRef with a newline: %v", err)
	}
}

// The private-range drops are in the raw table, ahead of the CNI plugin's
// FORWARD rules, which accept a build step's traffic before any FORWARD drop.
func TestFirewallRulesRaw(t *testing.T) {
	n := 0
	for _, r := range firewallRules() {
		if r.rule[0] == "PREROUTING" {
			n++
			if r.table != "raw" {
				t.Errorf("rule %v in table %s, want raw", r.rule, r.table)
			}
		}
		if r.rule[0] == "FORWARD" {
			t.Errorf("rule %v in FORWARD: the CNI plugin's rules come first", r.rule)
		}
	}
	if n != len(blocked) {
		t.Errorf("%d raw drops, want %d", n, len(blocked))
	}
}
