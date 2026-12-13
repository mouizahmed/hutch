package server

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiProviderMergesModels(t *testing.T) {
	for _, command := range []string{"node", "flock"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s is required to run the Pi guest launcher", command)
		}
	}
	for _, tt := range []struct{ protocol, api, model string }{
		{"openai", "openai-completions", "openai/gpt-4o-mini"},
		{"anthropic", "anthropic-messages", "claude-sonnet-4-6"},
	} {
		t.Run(tt.protocol, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "models.json")
			original := `{"providers":{"local":{"baseUrl":"https://local.example"},"` + tt.protocol + `":{"models":[{"id":"existing"},{"id":"` + tt.model + `","maxTokens":4096,"baseUrl":"https://old.example"}]}}}`
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			launch := providerLaunch{pi: &piProvider{name: "gateway", protocol: tt.protocol, baseURL: "https://gateway.example/v1", placeholder: "placeholder"}}
			fakePi := filepath.Join(dir, "pi")
			if err := os.WriteFile(fakePi, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			argv := launch.wrap([]string{fakePi, "--model", launch.model(tt.model)}, tt.model, false)
			run := func() (string, error) {
				cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
				cmd.Env = append(os.Environ(), "PI_CODING_AGENT_DIR="+dir)
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			out, err := run()
			if err != nil || !strings.Contains(out, "--model\n"+tt.protocol+"/"+tt.model+"\n") {
				t.Fatalf("launch output = %q, err = %v", out, err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				Providers map[string]struct {
					BaseURL string `json:"baseUrl"`
					APIKey  string `json:"apiKey"`
					Models  []struct {
						ID        string `json:"id"`
						API       string `json:"api"`
						BaseURL   string `json:"baseUrl"`
						MaxTokens int    `json:"maxTokens"`
					} `json:"models"`
				} `json:"providers"`
			}
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			p := cfg.Providers[tt.protocol]
			if p.BaseURL != "https://gateway.example/v1" || p.APIKey != "placeholder" || cfg.Providers["local"].BaseURL != "https://local.example" ||
				len(p.Models) != 2 || p.Models[0].ID != "existing" || p.Models[1].ID != tt.model || p.Models[1].API != tt.api || p.Models[1].BaseURL != p.BaseURL || p.Models[1].MaxTokens != 4096 {
				t.Fatalf("merged config: %s", data)
			}
			firstView := filepath.Join(dir, ".hutch-providers", "gateway", "models.json")
			launch.pi.name = "another-gateway"
			launch.pi.baseURL = "https://another.example/v1"
			argv = launch.wrap([]string{fakePi, "--model", launch.model(tt.model)}, tt.model, false)
			if out, err := run(); err != nil {
				t.Fatalf("second provider launch output = %q, err = %v", out, err)
			}
			if view, err := os.ReadFile(firstView); err != nil || string(view) != string(data) {
				t.Fatalf("first provider view changed: %s, %v", view, err)
			}
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := run(); err == nil || strings.Contains(out, "--model\n") {
				t.Fatalf("invalid JSON should fail before launch: %q, %v", out, err)
			}
		})
	}
}
