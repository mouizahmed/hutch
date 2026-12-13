package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/setupprompt"
)

// The file hutch init leaves in .hutch/ is the prompt the server writes into the
// template box it boots: both are setupprompt.Render of the project's slug.
func TestWriteSetupPromptMatchesServerRender(t *testing.T) {
	dir := t.TempDir()
	if err := writeSetupPrompt(dir, "demo"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "SETUP_PROMPT.md"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := setupprompt.Render("demo", false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("init's file differs from the rendered prompt:\n%s", got)
	}
}

func TestProjectIDForTakesSlugOrID(t *testing.T) {
	ps := []api.Project{{ID: "github.com/acme/app", Slug: "app"}, {ID: "app", Slug: "app-2"}}
	for ref, want := range map[string]string{
		"app":                 "app", // an ID wins over another project's slug
		"app-2":               "app",
		"github.com/acme/app": "github.com/acme/app",
		"nope":                "nope",
	} {
		if got := projectIDFor(ps, ref); got != want {
			t.Errorf("projectIDFor(%q) = %q, want %q", ref, got, want)
		}
	}
	if got := projectIDFor(ps[:1], "app"); got != "github.com/acme/app" {
		t.Errorf("slug: got %q", got)
	}
}
