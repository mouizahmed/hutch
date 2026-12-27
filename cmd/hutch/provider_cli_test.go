package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"strings"
	"testing"
)

func TestProviderCommands(t *testing.T) {
	providers := api.ProvidersResult{Profile: "work", Providers: []api.Provider{
		{Name: "gateway", Custom: true, Protocol: "openai", BaseURL: "https://example.com", Hosts: []string{"example.com"}},
		{Name: "stripe", Custom: true, Protocol: "http", BaseURL: "https://api.stripe.com", Hosts: []string{"api.stripe.com"}, KeyEnv: "STRIPE_API_KEY"},
	},
		Agents: []api.AgentCredential{{Name: "claude", Provider: "gateway", Credential: "key", Protocol: "anthropic"}}}
	models := api.ModelsResult{Providers: []api.ModelProvider{{Name: "gateway", Models: []api.Model{{ID: "example"}}}}}
	used := api.AuthUseResult{Profile: "work"}
	const secret = "fixture-secret"
	for _, tc := range []struct {
		name   string
		args   []string
		want   string // the request
		body   any
		answer any
	}{
		{"set", []string{"auth", "set", "anthropic", "--profile", "work", "--api-key-stdin"}, "PUT /v1/providers/anthropic/key", api.ProviderKeyParams{Profile: "work", APIKey: secret}, api.Provider{Name: "anthropic"}},
		{"add", []string{"auth", "provider", "add", "gateway", "--profile", "work", "--base-url", "https://example.com", "--protocol", "openai", "--api-key-stdin"}, "POST /v1/providers",
			api.ProviderAddParams{Name: "gateway", Profile: "work", APIKey: secret, BaseURL: "https://example.com", Protocol: "openai"}, api.Provider{Name: "gateway"}},
		{"add http", []string{"auth", "provider", "add", "stripe", "--profile", "work", "--base-url", "https://api.stripe.com", "--protocol", "http", "--header", "X-Stripe-Key", "--env", "MY_STRIPE_KEY", "--api-key-stdin"}, "POST /v1/providers",
			api.ProviderAddParams{Name: "stripe", Profile: "work", APIKey: secret, BaseURL: "https://api.stripe.com", Protocol: "http", Header: "X-Stripe-Key", Env: "MY_STRIPE_KEY"}, api.Provider{Name: "stripe", Protocol: "http"}},
		{"list", []string{"auth", "provider", "ls", "--profile", "work", "--json"}, "GET /v1/providers?profile=work", nil, providers},
		{"list table", []string{"auth", "provider", "ls", "--profile", "work"}, "GET /v1/providers?profile=work", nil, providers},
		{"status", []string{"auth", "status", "--profile", "work", "--json"}, "GET /v1/providers?profile=work", nil, providers},
		{"status table", []string{"auth", "status", "--profile", "work"}, "GET /v1/providers?profile=work", nil, providers},
		{"models", []string{"models", "--profile", "work"}, "GET /v1/models?profile=work", nil, models},
		{"remove provider", []string{"auth", "provider", "rm", "gateway", "--profile", "work"}, "DELETE /v1/providers/gateway?profile=work", nil, used},
		{"remove key", []string{"auth", "rm", "anthropic", "--api-key", "--profile", "work"}, "DELETE /v1/providers/anthropic/key?hint=&profile=work", nil, used},
		{"remove sign-in", []string{"auth", "rm", "openai", "--account", "user@example.com", "--profile", "work"}, "DELETE /v1/providers/openai/sign-ins?account=user%40example.com&profile=work", nil, used},
		{"use sign-in", []string{"auth", "use", "openai", "user@example.com", "--profile", "work"}, "PUT /v1/providers/openai/sign-ins/active", api.ProviderSignInParams{Profile: "work", Account: "user@example.com"}, used},
		{"default provider", []string{"auth", "profile", "set", "work", "--provider", "pi=gateway"}, "PUT /v1/agents/pi/provider", api.AgentProviderParams{Provider: "gateway", Profile: "work"}, used},
		{"default credential", []string{"auth", "profile", "set", "work", "--provider", "claude=anthropic:sign-in"}, "PUT /v1/agents/claude/provider", api.AgentProviderParams{Provider: "anthropic", Profile: "work", Credential: "sign-in"}, used},
		{"login", []string{"login", "claude", "--profile", "work"}, "POST /v1/providers/anthropic/oauth", api.ProviderOAuthParams{Agent: "claude", Profile: "work"},
			func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "fixture login stopped", http.StatusBadRequest)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked, body string
			method, path, _ := strings.Cut(tc.want, " ")
			path, _, _ = strings.Cut(path, "?")
			mux := rpc.Mux{api.UserGet: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return api.UserState{Layer: api.UserLayer{GitName: "fixture"}}, nil
			}}
			streams := v1Stream(t, answers{method + " " + path: func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				asked, body = r.Method+" "+r.URL.String(), string(raw)
				if h, ok := tc.answer.(func(http.ResponseWriter, *http.Request)); ok {
					h(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(tc.answer)
			}})
			oldConnect := openCommandServer
			openCommandServer = func(context.Context) (*yamux.Session, error) { return testPeer(t, mux, streams), nil }
			defer func() { openCommandServer = oldConnect }()
			in, err := os.CreateTemp(t.TempDir(), "stdin")
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			if _, err = in.WriteString(secret); err != nil {
				t.Fatal(err)
			}
			if _, err = in.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			out, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			oldIn, oldOut := os.Stdin, os.Stdout
			os.Stdin, os.Stdout = in, out
			defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
			cmd := newRoot()
			cmd.SetArgs(tc.args)
			err = cmd.Execute()
			if tc.name == "login" {
				if err == nil || !strings.Contains(err.Error(), "fixture login stopped") {
					t.Fatalf("login: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			want := ""
			if tc.body != nil {
				raw, _ := json.Marshal(tc.body)
				want = string(raw)
			}
			if asked != tc.want || body != want {
				t.Fatalf("asked %s %s, want %s %s", asked, body, tc.want, want)
			}
			if _, err = out.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			output, err := io.ReadAll(out)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(output), secret) {
				t.Fatal("output exposed API key")
			}
			if tc.name == "status table" && !strings.Contains(string(output), "gateway · API key · Anthropic protocol") {
				t.Fatal("auth status omitted the default credential or protocol")
			}
			if tc.name == "list table" && (!strings.Contains(string(output), "STRIPE_API_KEY") || !strings.Contains(string(output), "http")) {
				t.Fatalf("auth provider ls omitted http provider env: %s", output)
			}
			if tc.name == "models" && (!strings.Contains(string(output), "gateway") || !strings.Contains(string(output), "example")) {
				t.Fatal("models did not show provider grouping")
			}
		})
	}
}
