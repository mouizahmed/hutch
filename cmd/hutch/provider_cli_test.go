package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"strings"
	"testing"
)

func TestProviderLoginNames(t *testing.T) {
	for _, tc := range []struct{ name, provider, agent string }{
		{"anthropic", "anthropic", ""}, {"openai", "openai", ""}, {"google", "google", ""}, {"gh", "gh", ""},
		{"claude", "anthropic", "claude"}, {"codex", "openai", "codex"}, {"opencode", "openai", "opencode"}, {"agy", "google", "agy"},
	} {
		p, a, err := loginProvider(tc.name)
		if err != nil || p != tc.provider || a != tc.agent {
			t.Fatalf("%s: %s %s %v", tc.name, p, a, err)
		}
	}
	if _, _, err := loginProvider("pi"); err == nil {
		t.Fatal("pi is not a sign-in")
	}
}

func TestProviderCommands(t *testing.T) {
	root := newRoot()
	for _, path := range [][]string{{"auth", "set"}, {"auth", "status"}, {"auth", "use"}, {"auth", "rm"}, {"auth", "provider", "add"}, {"auth", "provider", "rm"}, {"auth", "provider", "ls"}, {"auth", "profile", "set"}, {"login"}} {
		cmd, _, err := root.Find(path)
		if err != nil || cmd.Name() != path[len(path)-1] {
			t.Fatalf("%v: %v", path, err)
		}
		if cmd.Args == nil {
			t.Fatalf("%v has no argument validation", path)
		}
	}
	for _, name := range []string{"new", "run"} {
		cmd, _, err := root.Find([]string{name})
		if err != nil {
			t.Fatal(err)
		}
		if f := cmd.Flags().Lookup("provider"); f == nil || !strings.Contains(f.Usage, "built-in") {
			t.Fatalf("%s provider help", name)
		}
	}
}

func TestProviderCommandRPC(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		method string
		input  string
		want   api.ProviderRPCParams
	}{
		{"set", []string{"auth", "set", "anthropic", "--profile", "work", "--api-key-stdin"}, api.ProviderKeyPut, "fixture-secret", api.ProviderRPCParams{Name: "anthropic", Profile: "work", APIKey: "fixture-secret"}},
		{"add", []string{"auth", "provider", "add", "gateway", "--profile", "work", "--base-url", "https://example.com", "--protocol", "openai", "--api-key-stdin"}, api.ProviderAdd, "fixture-secret", api.ProviderRPCParams{Name: "gateway", Profile: "work", APIKey: "fixture-secret", BaseURL: "https://example.com", Protocol: "openai"}},
		{"list", []string{"auth", "provider", "ls", "--profile", "work", "--json"}, api.ProviderList, "", api.ProviderRPCParams{Profile: "work"}},
		{"status", []string{"auth", "status", "--profile", "work", "--json"}, api.ProviderList, "", api.ProviderRPCParams{Profile: "work"}},
		{"models", []string{"models", "--profile", "work"}, api.ModelsList, "", api.ProviderRPCParams{Profile: "work"}},
		{"remove provider", []string{"auth", "provider", "rm", "gateway", "--profile", "work"}, api.ProviderRm, "", api.ProviderRPCParams{Name: "gateway", Profile: "work"}},
		{"remove key", []string{"auth", "rm", "anthropic", "--api-key", "--profile", "work"}, api.ProviderKeyRm, "", api.ProviderRPCParams{Name: "anthropic", Profile: "work"}},
		{"remove sign-in", []string{"auth", "rm", "openai", "--account", "user@example.com", "--profile", "work"}, api.ProviderSignInRm, "", api.ProviderRPCParams{Name: "openai", Profile: "work", Account: "user@example.com"}},
		{"use sign-in", []string{"auth", "use", "openai", "user@example.com", "--profile", "work"}, api.ProviderSignInUse, "", api.ProviderRPCParams{Name: "openai", Profile: "work", Account: "user@example.com"}},
		{"default provider", []string{"auth", "profile", "set", "work", "--provider", "pi=gateway"}, api.AgentProvider, "", api.ProviderRPCParams{Name: "pi", Provider: "gateway", Profile: "work"}},
		{"default credential", []string{"auth", "profile", "set", "work", "--provider", "claude=anthropic:sign-in"}, api.AgentProvider, "", api.ProviderRPCParams{Name: "claude", Provider: "anthropic", Profile: "work", Credential: "sign-in"}},
		{"status route", []string{"auth", "status", "--profile", "work"}, api.ProviderList, "", api.ProviderRPCParams{Profile: "work"}},
		{"login alias", []string{"login", "claude", "--profile", "work"}, api.ProviderOAuth, "", api.ProviderRPCParams{Name: "anthropic", Agent: "claude", Profile: "work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got api.ProviderRPCParams
			mux := rpc.Mux{tc.method: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
				if err := json.Unmarshal(raw, &got); err != nil {
					return nil, err
				}
				switch tc.method {
				case api.ProviderList:
					return api.ProvidersResult{Profile: "work", Providers: []api.Provider{{Name: "gateway", Custom: true}},
						Agents: []api.AgentCredential{{Name: "claude", Provider: "gateway", Credential: "key", Protocol: "anthropic"}}}, nil
				case api.ModelsList:
					return api.ModelsResult{Providers: []api.ModelProvider{{Name: "gateway", Models: []api.Model{{ID: "example"}}}}}, nil
				case api.ProviderAdd, api.ProviderKeyPut:
					return api.Provider{Name: tc.want.Name, Protocol: "openai", BaseURL: "https://example.com"}, nil
				case api.ProviderOAuth:
					return nil, rpc.Errorf(rpc.Invalid, "fixture login stopped")
				default:
					return api.AuthUseResult{Profile: "work"}, nil
				}
			}, api.UserGet: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return api.UserState{Layer: api.UserLayer{GitName: "fixture"}}, nil
			}}
			oldConnect := openCommandServer
			openCommandServer = func(context.Context) (*yamux.Session, error) { return operationsPeer(t, mux), nil }
			defer func() { openCommandServer = oldConnect }()
			in, err := os.CreateTemp(t.TempDir(), "stdin")
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			if _, err = in.WriteString(tc.input); err != nil {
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
			if tc.method == api.ProviderOAuth {
				if err == nil || !strings.Contains(err.Error(), "fixture login stopped") {
					t.Fatalf("login: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("parameters: got %+v want %+v", got, tc.want)
			}
			if _, err = out.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			output, err := io.ReadAll(out)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(output), "fixture-secret") {
				t.Fatal("output exposed API key")
			}
			if tc.name == "status route" && !strings.Contains(string(output), "gateway · API key · Anthropic protocol") {
				t.Fatal("auth status omitted the default credential or protocol")
			}
			if tc.method == api.ModelsList && (!strings.Contains(string(output), "gateway") || !strings.Contains(string(output), "example")) {
				t.Fatal("models did not show provider grouping")
			}
		})
	}
}
