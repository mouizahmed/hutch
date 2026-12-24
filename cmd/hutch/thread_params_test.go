package main

import (
	"testing"

	"github.com/mouizahmed/hutch/internal/config"
)

// The CLI sends what the flags and an environment's default_agent ask for; hutchd
// fills in the box's credential profile's default agent and model.
func TestThreadParamsDefaults(t *testing.T) {
	usr, err := config.Parse(config.User, "user", []byte("default_agent = \"codex\"\n[models]\ncodex = \"gpt-6.1-sol\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	environment, err := config.Parse(config.Environment, "environment", []byte("default_agent = \"claude\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		cfg       *config.Config
		a         agentFlags
		wantAgent string
		wantModel string
	}{
		{"the profile decides", config.New(usr), agentFlags{}, "", ""},
		{"the environment's default agent", config.New(usr, environment), agentFlags{}, "claude", ""},
		{"an explicit agent and model win", config.New(usr, environment), agentFlags{agent: "codex", model: "gpt-5"}, "codex", "gpt-5"},
		{"a command has no agent", config.New(usr, environment), agentFlags{cmd: "bash"}, "", ""},
	} {
		p := threadParams(tc.cfg, "b1", tc.a, nil)
		if p.Agent != tc.wantAgent || p.Model != tc.wantModel {
			t.Errorf("%s: agent %q model %q, want %q %q", tc.name, p.Agent, p.Model, tc.wantAgent, tc.wantModel)
		}
	}
}
