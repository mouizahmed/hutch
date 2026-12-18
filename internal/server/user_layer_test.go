package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestUserLayerStoresFilesApart(t *testing.T) {
	s := newTestServer(t)
	adapter := "name = \"custom\"\nstart = \"custom {prompt}\"\n"
	whole := api.UserLayer{
		Adapters: map[string]string{"custom.toml": adapter},
		Files:    map[string][]guestproto.File{"claude": {{Path: "~/.claude/CLAUDE.md", Data: []byte("notes")}}},
		GitName:  "Dev",
	}
	// A layer stored whole, as before userFilesPart.
	data, err := json.Marshal(whole)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putLayerPart("config", 0, data); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second split changes nothing
		if err := s.splitUserLayer(); err != nil {
			t.Fatal(err)
		}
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
	if set, err := s.adapters(); err != nil || set["custom"] == nil {
		t.Fatalf("adapters = %v, %v", set, err)
	}
	// A write keeps the files apart too, and reads back whole.
	whole.GitName = "Other"
	if _, err := s.putUserLayer(t.Context(), api.UserPutConfigParams{BaseVersion: -1, Layer: whole, KeepSecrets: true}); err != nil {
		t.Fatal(err)
	}
	if l, _, err = s.userLayer(); err != nil || !reflect.DeepEqual(l, whole) {
		t.Fatalf("after write: %+v, %v", l, err)
	}
}
