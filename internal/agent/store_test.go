//go:build linux

package agent

import (
	"slices"
	"testing"

	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/worker"
)

// A default template is uploaded only when a box made from it is, and first.
func TestTemplateIsUploadedForTheBoxesThatShareIt(t *testing.T) {
	const ns = durable.SharedPrefix + "b-t"
	box := func(id, environment, shared string, generation int) *worker.Box {
		return &worker.Box{ID: id, Generation: generation, Store: &worker.Store{Environment: environment, Shared: shared}}
	}
	template := box("template", ns, "", 1)
	for _, c := range []struct {
		name  string
		boxes []*worker.Box
		want  []string
	}{
		{"alone", []*worker.Box{template}, nil},
		{"box not saved yet", []*worker.Box{template, box("a", "box:a", ns, 0)}, nil},
		{"box saved", []*worker.Box{box("a", "box:a", ns, 1), template}, []string{"template", "a"}},
		{"another's box", []*worker.Box{template, box("b", "box:b", "", 1)}, []string{"b"}},
	} {
		var got []string
		for _, b := range due(c.boxes) {
			got = append(got, b.ID)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
