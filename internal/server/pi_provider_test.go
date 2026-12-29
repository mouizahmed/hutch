package server

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestPiProviderLaunch(t *testing.T) {
	for _, tt := range []struct{ protocol, api, model string }{
		{"openai", "openai-completions", "openai/gpt-4o-mini"},
		{"anthropic", "anthropic-messages", "claude-sonnet-5-5"},
		{"openai", "openai-completions", "qwen/qwen3-coder:exacto"},
	} {
		launch, err := piProviderLaunch("gateway", tt.model, "", &authRecord{Protocol: tt.protocol, BaseURL: "https://gateway.example/v1"}, "placeholder")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"--provider", "hutch-gateway", "--model", tt.model}; !slices.Equal(launch.args, want) {
			t.Fatalf("launch args = %q, want %q", launch.args, want)
		}
		if len(launch.files) != 1 {
			t.Fatalf("expected one provider file, got %d", len(launch.files))
		}
		file := launch.files[0]
		if file.Path != "~/.pi/agent/models.json" || !file.Merge || file.Mode != 0o600 {
			t.Fatalf("provider file = %+v", file)
		}
		var patch map[string]any
		if err := json.Unmarshal(file.Data, &patch); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"providers": map[string]any{"hutch-gateway": map[string]any{
			"baseUrl": "https://gateway.example/v1",
			"api":     tt.api,
			"apiKey":  "placeholder",
			"models":  []any{map[string]any{"id": tt.model}},
		}}}
		if !reflect.DeepEqual(patch, want) {
			t.Fatalf("provider patch = %s", file.Data)
		}
	}
}
