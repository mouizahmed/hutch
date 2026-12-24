// Package setupprompt renders the prompt that walks an agent through writing a
// environment's .hutch/ recipe. hutch init writes it to the checkout and the server
// writes it into the template box it boots for the console.
package setupprompt

import (
	"bytes"
	_ "embed"
	"text/template"

	"github.com/mouizahmed/hutch/internal/api"
)

//go:embed setup.md
var text string

// Path is where the prompt lives, relative to the repository root.
const Path = ".hutch/SETUP_PROMPT.md"

// Render fills the prompt in for the environment with this slug. inBox is for an
// agent running inside the template box, which works there directly instead of
// through hutch exec.
func Render(slug string, inBox bool) (string, error) {
	var b bytes.Buffer
	err := template.Must(template.New("setup").Parse(text)).Execute(&b, map[string]any{
		"InBox": inBox, "Slug": slug, "TemplateBox": slug + "-template", "Node": "24", "DefaultRef": api.DefaultImageRef, "Arch": "x86_64 or arm64"})
	return b.String(), err
}
