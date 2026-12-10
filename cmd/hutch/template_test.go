package main

import (
	"os"
	"path/filepath"
	"testing"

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
