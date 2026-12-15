package main

import (
	"testing"

	"github.com/mouizahmed/hutch/internal/config"
)

func TestThreadParamsDefaultModel(t *testing.T) {
	usr, err := config.Parse(config.User, "user", []byte("default_agent = \"codex\"\n[models]\ncodex = \"gpt-6.1-sol\"\nclaude = \"opus\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	proj, err := config.Parse(config.Project, "project", []byte("[models]\nclaude = \"sonnet\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.New(usr, proj)
	for _, tc := range []struct {
		name      string
		a         agentFlags
		wantAgent string
		wantModel string
	}{
		{"default agent and its model", agentFlags{}, "codex", "gpt-6.1-sol"},
		{"the project's model wins", agentFlags{agent: "claude"}, "claude", "sonnet"},
		{"an explicit model wins", agentFlags{agent: "codex", model: "gpt-5"}, "codex", "gpt-5"},
		{"a custom provider keeps the agent's own default", agentFlags{agent: "codex", provider: "openrouter"}, "codex", ""},
		{"a command has no model", agentFlags{cmd: "bash"}, "", ""},
	} {
		p := threadParams(cfg, "b1", tc.a, nil)
		if p.Agent != tc.wantAgent || p.Model != tc.wantModel {
			t.Errorf("%s: agent %q model %q, want %q %q", tc.name, p.Agent, p.Model, tc.wantAgent, tc.wantModel)
		}
	}
}
