package server

import (
	"encoding/json"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

func piProviderLaunch(name, model, effort string, rec *authRecord, placeholder string) (providerLaunch, error) {
	provider := "hutch-" + name
	api := "openai-completions"
	if rec.Protocol == "anthropic" {
		api = "anthropic-messages"
	}
	entry := map[string]any{"id": model}
	if effort != "" {
		// Pi takes a model it knows nothing about as one that doesn't reason.
		entry["reasoning"] = true
		if effort != "off" {
			entry["thinkingLevelMap"] = map[string]string{effort: effort}
		}
	}
	// Pi adds a provider for each custom ID under providers. A built-in ID
	// would override the endpoint for ordinary Pi launches too.
	data, err := json.Marshal(map[string]any{
		"providers": map[string]any{
			provider: map[string]any{
				"baseUrl": rec.BaseURL,
				"api":     api,
				"apiKey":  placeholder,
				"models":  []any{entry},
			},
		},
	})
	if err != nil {
		return providerLaunch{}, err
	}
	return providerLaunch{
		args:  []string{"--provider", provider, "--model", model},
		files: []guestproto.File{{Path: "~/.pi/agent/models.json", Mode: 0o600, Data: data, Merge: true}},
	}, nil
}
