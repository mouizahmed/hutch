package server

type builtinProvider struct {
	Label     string
	Hosts     []string // API-key hosts
	KeyURL    string
	KeyEnv    string
	Endpoints map[string]string // base URL by wire protocol
}

// builtinProviders returns a fresh catalog so callers cannot change the built-ins.
func builtinProviders() map[string]builtinProvider {
	return map[string]builtinProvider{
		"anthropic": {
			Label: "Anthropic", Hosts: []string{"api.anthropic.com"},
			KeyURL: "https://console.anthropic.com/settings/keys", KeyEnv: "ANTHROPIC_API_KEY",
			Endpoints: map[string]string{"anthropic": "https://api.anthropic.com"},
		},
		"openai": {
			Label: "OpenAI", Hosts: []string{"api.openai.com"},
			KeyURL: "https://platform.openai.com/api-keys", KeyEnv: "OPENAI_API_KEY",
			Endpoints: map[string]string{"openai": "https://api.openai.com/v1"},
		},
		"google": {
			Label: "Google AI Studio", Hosts: []string{"generativelanguage.googleapis.com"},
			KeyURL: "https://aistudio.google.com/apikey", KeyEnv: "GEMINI_API_KEY",
			Endpoints: map[string]string{"openai": "https://generativelanguage.googleapis.com/v1beta/openai"},
		},
		"openrouter": {
			Label: "OpenRouter", Hosts: []string{"openrouter.ai"},
			KeyURL: "https://openrouter.ai/settings/keys", KeyEnv: "OPENROUTER_API_KEY",
			Endpoints: map[string]string{
				"anthropic": "https://openrouter.ai/api",
				"openai":    "https://openrouter.ai/api/v1",
			},
		},
		"xai": {
			Label: "xAI", Hosts: []string{"api.x.ai"},
			KeyURL: "https://console.x.ai/", KeyEnv: "XAI_API_KEY",
			Endpoints: map[string]string{"openai": "https://api.x.ai/v1"},
		},
		"mistral": {
			Label: "Mistral", Hosts: []string{"api.mistral.ai"},
			KeyURL: "https://console.mistral.ai/api-keys", KeyEnv: "MISTRAL_API_KEY",
			Endpoints: map[string]string{"openai": "https://api.mistral.ai/openai/v1"},
		},
	}
}
