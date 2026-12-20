package server

import (
	"reflect"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestUserLayerStoresFilesApart(t *testing.T) {
	s := newTestServer(t)
	whole := api.UserLayer{
		Files:   map[string][]guestproto.File{"claude": {{Path: "~/.claude/CLAUDE.md", Data: []byte("notes")}}},
		GitName: "Dev",
	}
	if _, err := s.putUserLayer(t.Context(), api.UserPutConfigParams{BaseVersion: 0, Layer: whole, KeepSecrets: true}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.store.layerPart("config")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(meta.content), "CLAUDE.md") {
		t.Fatalf("config still holds the files: %s", meta.content)
	}
	l, _, err := s.userLayer()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(l, whole) {
		t.Fatalf("userLayer = %+v, want %+v", l, whole)
	}
}

func TestUserLayerIgnoresLegacyAdapters(t *testing.T) {
	s := newTestServer(t)
	legacy := []byte(`{"adapters":{"custom.toml":"name = \"custom\"\nstart = \"custom\"\n"},"git_name":"Dev"}`)
	if _, _, err := s.store.putLayerPart("config", 0, legacy); err != nil {
		t.Fatal(err)
	}
	l, _, err := s.userLayer()
	if err != nil {
		t.Fatalf("userLayer with legacy adapters key: %v", err)
	}
	if l.GitName != "Dev" {
		t.Fatalf("GitName = %q, want Dev", l.GitName)
	}
}
