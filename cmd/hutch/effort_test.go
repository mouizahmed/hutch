//go:build linux

package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestReasoningEffortFlags(t *testing.T) {
	asked := testMachine(t)
	launched := func() []string {
		var argv []string
		for _, c := range asked() {
			if p, ok := c.(api.ThreadOpParams); ok {
				argv = p.Op.Argv
			}
		}
		return argv
	}

	// Refused before there's a box.
	_, err := runHutch(t, "new", "--image", "ubuntu", "--name", "no", "--agent", "opencode", "--reasoning-effort", "high")
	if err == nil || !strings.Contains(err.Error(), "name the model") || len(asked()) != 0 {
		t.Fatalf("new: %v, asked %+v", err, asked())
	}

	if _, err := runHutch(t, "auth", "profile", "set", "default", "--reasoning-effort", "codex=persistent"); err != nil {
		t.Fatal(err)
	}
	if out, err := runHutch(t, "auth", "profile", "list"); err != nil || !strings.Contains(out, "codex=persistent") {
		t.Fatalf("profile list = %q, %v", out, err)
	}
	for _, c := range []struct {
		flags []string
		box   string
		want  string
	}{
		{nil, "saved", "model_reasoning_effort=persistent"},
		{[]string{"--reasoning-effort", "low"}, "flagged", "model_reasoning_effort=low"},
	} {
		if _, err := runHutch(t, append([]string{"new", "--image", "ubuntu", "--name", c.box, "--agent", "codex"}, c.flags...)...); err != nil {
			t.Fatal(err)
		}
		if argv := launched(); !slices.Contains(argv, c.want) {
			t.Errorf("new %v launched %q", c.flags, argv)
		}
	}
	if _, err := runHutch(t, "terminal", "flagged", "--agent", "codex", "--reasoning-effort", "persistent"); err != nil {
		t.Fatal(err)
	}
	if argv := launched(); !slices.Contains(argv, "model_reasoning_effort=persistent") {
		t.Errorf("terminal launched %q", argv)
	}
	if _, err := runHutch(t, "run", "flagged", "hi", "--agent", "opencode", "--reasoning-effort", "high"); err == nil || !strings.Contains(err.Error(), "name the model") {
		t.Errorf("run: %v", err)
	}
	if _, err := runHutch(t, "terminal", "flagged", "--cmd", "bash", "--reasoning-effort", "low"); err == nil {
		t.Error("--cmd took a reasoning effort")
	}
}
