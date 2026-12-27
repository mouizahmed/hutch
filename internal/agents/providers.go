package agents

import (
	"maps"
	"slices"
)

// BuiltinProvider describes a provider's API key and protocol endpoints.
type BuiltinProvider struct {
	Label     string
	Hosts     []string // API-key hosts
	KeyURL    string
	KeyEnv    string
	Endpoints map[string]string // base URL by wire protocol
	ExactHost bool              // the key never goes to a subdomain of Hosts
}

var builtinProviders = map[string]BuiltinProvider{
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
	"deepseek": {
		Label: "DeepSeek", Hosts: []string{"api.deepseek.com"},
		KeyURL: "https://platform.deepseek.com/api_keys", KeyEnv: "DEEPSEEK_API_KEY",
		// No Responses API, which Codex needs, so no OpenAI endpoint.
		Endpoints: map[string]string{"anthropic": "https://api.deepseek.com/anthropic"},
	},
	"opencode-go": {
		// Only Go's path: the same key on /inference/ spends the pay-as-you-go balance.
		Label: "OpenCode Go", Hosts: []string{"opencode.ai/inference/go/"}, ExactHost: true,
		KeyURL: "https://opencode.ai/console", KeyEnv: "OPENCODE_API_KEY",
		Endpoints: map[string]string{
			"anthropic": "https://opencode.ai/inference/go/anthropic",
			"openai":    "https://opencode.ai/inference/go/openai/v1",
		},
	},
	"vercel": {
		Label: "Vercel AI Gateway", Hosts: []string{"ai-gateway.vercel.sh"},
		KeyURL: "https://vercel.com/d?to=%2F%5Bteam%5D%2F%7E%2Fai-gateway%2Fapi-keys", KeyEnv: "AI_GATEWAY_API_KEY",
		Endpoints: map[string]string{
			"anthropic": "https://ai-gateway.vercel.sh",
			"openai":    "https://ai-gateway.vercel.sh/v1",
		},
	},
}

// BuiltinProviders returns an independent copy of the catalog keyed by provider ID.
func BuiltinProviders() map[string]BuiltinProvider {
	catalog := make(map[string]BuiltinProvider, len(builtinProviders))
	for id, provider := range builtinProviders {
		provider.Hosts = slices.Clone(provider.Hosts)
		provider.Endpoints = maps.Clone(provider.Endpoints)
		catalog[id] = provider
	}
	return catalog
}
