// Package setupprompt renders the prompt that has an agent write an environment's
// recipe in its template box.
package setupprompt

import (
	"bytes"
	_ "embed"
	"text/template"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

//go:embed setup.md
var text string

// Render fills the prompt in for an environment.
func Render(e api.Environment) (string, error) {
	var b bytes.Buffer
	err := template.Must(template.New("setup").Parse(text)).Execute(&b, map[string]any{
		"Slug": e.Slug, "Repos": e.Repos, "Root": e.RootRepo(), "Dir": guestproto.RecipeDir, "Node": "24", "DefaultRef": api.DefaultImageRef, "Arch": "x86_64 or arm64"})
	return b.String(), err
}
