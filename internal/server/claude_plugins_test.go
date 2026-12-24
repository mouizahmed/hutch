package server

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestClaudePluginUserScope(t *testing.T) {
	plugins, err := claudePluginInstalls([]byte(`{"version":2,"plugins":{
		"user@fixture":[{"scope":"environment"},{"scope":"user"}],
		"local@fixture":[{"scope":"local"}],
		"environment@fixture":[{"scope":"environment"}],
		"old@fixture":{"version":"1.0.0"}
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"old@fixture", "user@fixture"}; !slices.Equal(plugins, want) {
		t.Errorf("user plugins = %q, want %q", plugins, want)
	}
}

func TestClaudePluginsChangeTemplateKey(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "test.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	defer st.db.Close()
	s := &Server{store: st}
	before, err := s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}
	layer := api.UserLayer{Files: map[string][]guestproto.File{
		"claude": {{Path: claudePluginRegistry, Data: []byte(`{"version":2,"plugins":{"user@fixture":[{"scope":"user"}]}}`)}},
	}}
	if _, err := s.putUserLayer(t.Context(), api.UserPutConfigParams{Layer: layer, KeepSecrets: true}); err != nil {
		t.Fatal(err)
	}
	after, err := s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("changed Claude plugin records left the old template current")
	}
}
