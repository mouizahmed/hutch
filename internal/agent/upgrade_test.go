package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func makeTestBundle(t *testing.T, contents map[string]string) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range contents {
		h := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	return p, sum
}

func TestInstallUpgradeBundleCheckpointFirst(t *testing.T) {
	root := t.TempDir()
	binPath := filepath.Join(t.TempDir(), "hutchd")
	if err := os.WriteFile(binPath, []byte("old-hutchd"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundlePath, sum := makeTestBundle(t, map[string]string{
		"hutchd":         "new-hutchd",
		"hutch-guest":    "new-guest",
		"vmlinux-x86_64": "new-kernel",
		"terminfo.tar":   "new-terminfo",
	})

	// Failure in checkpoint must abort before replacing the binary or layers.
	hooks := &UpgradeHooks{
		BinaryPath:  binPath,
		HasKVM:      func() bool { return true },
		RebuildBase: func(context.Context, string) error { return nil },
	}
	_, err := InstallUpgradeBundle(t.Context(), root, bundlePath, sum, "v0.3.0", func(context.Context) error {
		return errors.New("checkpoint boom")
	}, hooks)
	if err == nil {
		t.Fatal("expected checkpoint error")
	}
	if got, _ := os.ReadFile(binPath); string(got) != "old-hutchd" {
		t.Fatalf("binary modified despite checkpoint failure: %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "layer", "hutch-guest")); !os.IsNotExist(err) {
		t.Fatalf("hutch-guest written despite checkpoint failure: %v", err)
	}

	// On success, checkpoint runs before binary replacement, and RebuildBase runs
	// when hutch-guest changes.
	var order []string
	hooks.RebuildBase = func(_ context.Context, bin string) error {
		if bin != binPath {
			t.Fatalf("RebuildBase bin = %q, want %q", bin, binPath)
		}
		order = append(order, "rebuild")
		return nil
	}
	guestChanged, err := InstallUpgradeBundle(t.Context(), root, bundlePath, sum, "v0.3.0", func(context.Context) error {
		if got, _ := os.ReadFile(binPath); string(got) != "old-hutchd" {
			t.Fatalf("binary already replaced before checkpoint: %q", got)
		}
		order = append(order, "checkpoint")
		return nil
	}, hooks)
	if err != nil {
		t.Fatalf("InstallUpgradeBundle: %v", err)
	}
	if !guestChanged {
		t.Fatal("expected guestChanged=true")
	}
	if len(order) != 2 || order[0] != "checkpoint" || order[1] != "rebuild" {
		t.Fatalf("order = %v, want [checkpoint rebuild]", order)
	}
	if got, _ := os.ReadFile(binPath); string(got) != "new-hutchd" {
		t.Fatalf("binary = %q, want new-hutchd", got)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "kernel", "vmlinux")); string(got) != "new-kernel" {
		t.Fatalf("kernel = %q, want new-kernel", got)
	}
}
