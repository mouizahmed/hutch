package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestSplitGatewaySecretsRemoteAndPlainHTTP(t *testing.T) {
	var fields []string
	for _, src := range agents.Builtin()["claude"].Config {
		if src.File == "~/.claude/settings.json" {
			fields = src.Gateway
		}
	}

	// 1. Remote HTTPS gateway splits real tokens out of config into sealed merge file.
	remote := guestproto.File{
		Path: "~/.claude/settings.json",
		Data: []byte(`{"model":"opus","env":{"ANTHROPIC_BASE_URL":"https://openrouter.ai/api/v1","ANTHROPIC_AUTH_TOKEN":"sk-or-v1-realtoken1234567890","ANTHROPIC_CUSTOM_HEADERS":"X-Custom: secret_header_token_1234567890"}}`),
	}
	plain, secret, note, err := splitGatewaySecrets(remote, fields)
	if err != nil || note != "" {
		t.Fatalf("splitGatewaySecrets remote: note=%q err=%v", note, err)
	}
	if strings.Contains(string(plain.Data), "realtoken") || strings.Contains(string(plain.Data), "secret_header_token") {
		t.Fatalf("remote gateway secret leaked into plaintext config: %s", plain.Data)
	}
	if !strings.Contains(string(plain.Data), "https://openrouter.ai/api/v1") || !strings.Contains(string(plain.Data), `"opus"`) {
		t.Fatalf("non-secret gateway fields lost: %s", plain.Data)
	}
	if secret == nil || !secret.Merge || !strings.Contains(string(secret.Data), "realtoken") || !strings.Contains(string(secret.Data), "secret_header_token") {
		t.Fatalf("gateway secrets not preserved in merge file: %+v", secret)
	}

	// 2. Plain HTTP remote gateway is dropped with warning (HTTPS proxy cannot protect it).
	insecure := guestproto.File{
		Path: "~/.claude/settings.json",
		Data: []byte(`{"model":"opus","env":{"ANTHROPIC_BASE_URL":"http://gw.example.com/v1","ANTHROPIC_AUTH_TOKEN":"sk-or-v1-realtoken1234567890"}}`),
	}
	plain2, secret2, note2, err := splitGatewaySecrets(insecure, fields)
	if err != nil || note2 == "" || secret2 != nil {
		t.Fatalf("expected drop+warning for plain http gateway: secret=%+v note=%q err=%v", secret2, note2, err)
	}
	if strings.Contains(string(plain2.Data), "ANTHROPIC") || !strings.Contains(string(plain2.Data), `"opus"`) {
		t.Fatalf("plain http gateway not dropped cleanly: %s", plain2.Data)
	}

	// 3. userSyncDiff tracks gateway secret rotations without leaking values.
	gwFiles := []guestproto.File{*secret}
	st := api.UserState{Credentials: []api.Credentials{{Part: "claude/gateway", Digest: api.SecretsDigest(gwFiles)}}}
	if diff := userSyncDiff(st, collected{gatewaySecrets: map[string][]guestproto.File{"claude": gwFiles}}); len(diff) != 0 {
		t.Fatalf("unchanged gateway secrets reported as changed: %v", diff)
	}
	rot := []guestproto.File{{Path: secret.Path, Merge: true, Data: []byte(`{"env":{"ANTHROPIC_AUTH_TOKEN":"sk-or-v1-rotated1234567890"}}`)}}
	if diff := userSyncDiff(st, collected{gatewaySecrets: map[string][]guestproto.File{"claude": rot}}); len(diff) != 1 || diff[0] != "~ gateway credentials for claude" {
		t.Fatalf("gateway rotation diff mismatch: %v", diff)
	}
}

func TestDetectLocalCredentialsRotatingGuardrail(t *testing.T) {
	home := t.TempDir()
	// Create rotating OAuth files that must NEVER be imported.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":"rt"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"refresh_token":"rt"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-api03-test-key",
		"OPENAI_API_KEY":    "sk-proj-test-key",
	}
	found, warnings := detectLocalCredentials(home, func(k string) string { return env[k] }, func() string { return "gho_local_cli_token" })
	if len(found) != 3 {
		t.Fatalf("expected 3 non-rotating local credentials, got %+v", found)
	}
	if len(warnings) != 2 {
		t.Fatalf("expected 2 rotating OAuth guardrail warnings, got %+v", warnings)
	}
	for _, w := range warnings {
		if !strings.Contains(w, "rotating OAuth") {
			t.Fatalf("unexpected warning: %q", w)
		}
	}
}

func TestReadRawSecretCtrlCAndEditing(t *testing.T) {
	if _, err := readRawSecret(strings.NewReader("sk-abc\x03")); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("Ctrl-C did not cancel: %v", err)
	}
	if _, err := readRawSecret(strings.NewReader("\x04")); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("Ctrl-D on empty did not cancel: %v", err)
	}
	got, err := readRawSecret(strings.NewReader("bad\x15sk-ant-123x\x7f\r"))
	if err != nil || got != "sk-ant-123" {
		t.Fatalf("editing failed: got %q, %v", got, err)
	}
}

func TestAttachStatusBarRendering(t *testing.T) {
	st := attachStatus{label: "misty-owl/1", worker: "homelab", branch: "hutch/misty-owl"}
	wide := st.renderBar(100)
	if len(wide) != 100 || !strings.Contains(wide, "misty-owl/1") || !strings.Contains(wide, "@ homelab") || !strings.Contains(wide, "hutch/misty-owl") || !strings.Contains(wide, "Ctrl-] detach") {
		t.Fatalf("unexpected wide bar (%d): %q", len(wide), wide)
	}
	narrow := st.renderBar(45)
	if len(narrow) != 45 || !strings.Contains(narrow, "misty-owl/1") || !strings.Contains(narrow, "Ctrl-] detach") {
		t.Fatalf("unexpected narrow bar (%d): %q", len(narrow), narrow)
	}
}

func TestSplitDetachKey(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		prefix string
		want   bool
	}{
		{"raw", "abc\x1ddef", "abc", true},
		{"kitty_csiu", "hi\x1b[93;5u", "hi", true},
		{"kitty_press_event", "\x1b[93;5:1u", "", true},
		{"kitty_capslock", "\x1b[93;69u", "", true},
		{"kitty_base_layout", "\x1b[43::93;5u", "", true},
		{"kitty_release_ignored", "\x1b[93;5:3u", "\x1b[93;5:3u", false},
		{"xterm_modifyOtherKeys", "x\x1b[27;5;93~y", "x", true},
		{"plain_bracket", "]", "]", false},
		{"ctrl_c_csiu", "\x1b[99;5u", "\x1b[99;5u", false},
		{"ctrl_alt_bracket", "\x1b[93;7u", "\x1b[93;7u", false},
	}
	for _, tc := range cases {
		prefix, got := splitDetachKey([]byte(tc.in))
		if got != tc.want || string(prefix) != tc.prefix {
			t.Errorf("%s: splitDetachKey(%q) = (%q, %v), want (%q, %v)", tc.name, tc.in, prefix, got, tc.prefix, tc.want)
		}
	}
}

func TestTrackAltScreen(t *testing.T) {
	if !trackAltScreen([]byte("foo\x1b[?1049hbar"), false) {
		t.Fatal("expected alt screen enter")
	}
	if trackAltScreen([]byte("\x1b[?1049h...\x1b[?1049l"), false) {
		t.Fatal("expected alt screen leave when leave follows enter")
	}
	if !trackAltScreen([]byte("plain text"), true) {
		t.Fatal("expected current alt screen state preserved")
	}
}
