//go:build linux

package guest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestMergeFileDeleteJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "claude.json")
	orig := `{"hasCompletedOnboarding":true,"mcpServers":{"inbox":{"url":"https://inbox.example"},"old.srv":{"url":"https://old.example"}}}`
	if err := os.WriteFile(p, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	deletes := [][]string{{"mcpServers", "old.srv"}, {"mcpServers", "missing"}, {"no", "such", "path"}}
	out, err := mergeFile(p, []byte(`{"mcpServers":{"added":{"url":"https://added.example"}}}`), deletes)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["hasCompletedOnboarding"] != true {
		t.Fatalf("unrelated key lost: %+v", doc)
	}
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["old.srv"]; ok {
		t.Fatalf("deleted server still present: %+v", servers)
	}
	if _, ok := servers["inbox"]; !ok {
		t.Fatalf("box-added server wiped: %+v", servers)
	}
	if _, ok := servers["added"]; !ok {
		t.Fatalf("patched server missing: %+v", servers)
	}

	// Empty patch still applies deletes and preserves everything else.
	out, err = mergeFile(p, []byte(`{}`), [][]string{{"mcpServers", "added"}})
	if err != nil {
		t.Fatal(err)
	}
	doc = nil
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	servers = doc["mcpServers"].(map[string]any)
	if _, ok := servers["added"]; ok {
		t.Fatalf("added server not deleted: %+v", servers)
	}
	if _, ok := servers["inbox"]; !ok {
		t.Fatalf("inbox server lost on empty patch: %+v", servers)
	}
}

func TestMergeFileDeleteTOML(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	orig := "[tui]\nnotifications = true\n\n[mcp_servers.inbox]\nurl = \"https://inbox.example\"\n\n[mcp_servers.old]\nurl = \"https://old.example\"\n"
	if err := os.WriteFile(p, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	deletes := [][]string{{"mcp_servers", "old"}, {"mcp_servers", "missing"}}
	out, err := mergeFile(p, nil, deletes)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if _, err := toml.Decode(string(out), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["tui"] == nil {
		t.Fatalf("unrelated table lost: %+v", doc)
	}
	servers := doc["mcp_servers"].(map[string]any)
	if _, ok := servers["old"]; ok {
		t.Fatalf("deleted server still present: %+v", servers)
	}
	if _, ok := servers["inbox"]; !ok {
		t.Fatalf("box-added server wiped: %+v", servers)
	}
}
