package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The upgrade hint shows only when this computer's OpenCode is 1 (HUTCH-210).
func TestOpenCodeUpgrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the OpenCode script runs under sh")
	}
	for _, c := range []struct {
		version string
		hint    bool
	}{{"1.19.6", true}, {"2.5.1", false}} {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\necho "+c.version+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		got := openCodeUpgrade(t.TempDir())
		if strings.Contains(got, "opencode.ai/v2/install") != c.hint {
			t.Errorf("OpenCode %s: hint %q", c.version, got)
		}
	}
}
