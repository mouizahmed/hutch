package userlayer

import (
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestGatewaySecret(t *testing.T) {
	for _, c := range []struct {
		field, value string
		want         bool
	}{
		// Token and key fields are secrets however short or odd the value.
		{"env.ANTHROPIC_AUTH_TOKEN", "sk-short", true},
		{"env.ANTHROPIC_API_KEY", "abc", true},
		{"env.ANTHROPIC_AUTH_TOKEN", "", false},
		{"env.ANTHROPIC_BASE_URL", "https://gw.example.com", false},
		{"env.CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY", "1", false},
		// Custom headers: by the header's name, or a key-like value.
		{"env.ANTHROPIC_CUSTOM_HEADERS", "X-Feature: on", false},
		{"env.ANTHROPIC_CUSTOM_HEADERS", "X-Feature: on\nAuthorization: Bearer abc", true},
		{"env.ANTHROPIC_CUSTOM_HEADERS", "X-Org-Key: k1", true},
		{"env.ANTHROPIC_CUSTOM_HEADERS", "X-Thing: org_secretvalue1234567890", true},
	} {
		if got := GatewaySecret(c.field, c.value); got != c.want {
			t.Errorf("GatewaySecret(%q, %q) = %v", c.field, c.value, got)
		}
	}
}

func TestSecret(t *testing.T) {
	for name, want := range map[string]bool{
		"AWS_BEARER_TOKEN_BEDROCK": true, "OPENAI_API_KEY": true, "CLIENT_SECRET": true, "DB_PASSWORD": true, "GITHUB_PAT": true, "DB_CREDENTIALS": true, "SMTP_PASSWD": true,
		"X-Api-Key": true, "Authorization": true, "X-Custom-Auth": true, "env.SESSION_COOKIE": true,
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS": false, "MAX_THINKING_TOKENS": false, "AWS_REGION": false, "KEYBOARD": false, "X-Portkey-Config": false,
	} {
		if Secret(name, "some-value") != want {
			t.Errorf("Secret(%q) = %v", name, !want)
		}
	}
	// Numbers, booleans and blanks are settings whatever the name.
	for _, v := range []string{"3600000", "true", "  "} {
		if Secret("CLAUDE_CODE_API_KEY_HELPER_TTL_MS", v) {
			t.Errorf("Secret(_, %q) = true", v)
		}
	}
}

// A short gateway token is still split out, not left in the file boxes get.
func TestSplitGatewaySecretsShortToken(t *testing.T) {
	fields := []string{"env.ANTHROPIC_BASE_URL", "env.ANTHROPIC_AUTH_TOKEN", "env.ANTHROPIC_CUSTOM_HEADERS"}
	f := guestproto.File{Path: "~/.claude/settings.json", Data: []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com","ANTHROPIC_AUTH_TOKEN":"gw-tiny","ANTHROPIC_CUSTOM_HEADERS":"X-Api-Key: k1"}}`)}
	plain, secret, note, err := SplitGatewaySecrets(f, fields)
	if err != nil || note != "" || secret == nil {
		t.Fatalf("secret=%v note=%q err=%v", secret, note, err)
	}
	if strings.Contains(string(plain.Data), "gw-tiny") || strings.Contains(string(plain.Data), "k1") || !strings.Contains(string(plain.Data), "gw.example.com") {
		t.Fatalf("plain = %s", plain.Data)
	}
	if !strings.Contains(string(secret.Data), "gw-tiny") || !strings.Contains(string(secret.Data), "X-Api-Key: k1") {
		t.Fatalf("secret = %s", secret.Data)
	}
}

func TestDropEnvSecrets(t *testing.T) {
	gateway := []string{"env.ANTHROPIC_BASE_URL", "env.ANTHROPIC_AUTH_TOKEN"}
	f := guestproto.File{Path: "~/.claude/settings.json", Data: []byte(`{"model":"opus","env":{"ANTHROPIC_AUTH_TOKEN":"gw-tok","AWS_BEARER_TOKEN_BEDROCK":"bedrock-real","GITHUB_TOKEN":"ghp_real","CLAUDE_CODE_MAX_OUTPUT_TOKENS":"8000"}}`)}
	out, note, err := DropEnvSecrets(f, gateway)
	if err != nil {
		t.Fatal(err)
	}
	body := string(out.Data)
	if strings.Contains(body, "bedrock-real") || strings.Contains(body, "ghp_real") {
		t.Fatalf("env secret kept: %s", body)
	}
	// Gateway fields are left for SplitGatewaySecrets to seal; settings stay.
	if !strings.Contains(body, "gw-tok") || !strings.Contains(body, "8000") || !strings.Contains(body, "opus") {
		t.Fatalf("too much dropped: %s", body)
	}
	if !strings.Contains(note, "env.AWS_BEARER_TOKEN_BEDROCK, env.GITHUB_TOKEN") {
		t.Fatalf("note = %q", note)
	}
	if _, note, _ := DropEnvSecrets(guestproto.File{Path: f.Path, Data: []byte(`{"env":{"MAX_THINKING_TOKENS":"1","CLAUDE_CODE_API_KEY_HELPER_TTL_MS":"3600000","DISABLE_KEY_X":"true","ANTHROPIC_MODEL":"claude-sonnet-4-5-20250929"}}`)}, gateway); note != "" {
		t.Fatalf("dropped a setting: %q", note)
	}
}
