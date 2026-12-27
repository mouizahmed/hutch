//go:build linux

package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/worker"
)

// A default template is uploaded only when a box made from it is, and first.
func TestTemplateIsUploadedForTheBoxesThatShareIt(t *testing.T) {
	const ns = durable.SharedPrefix + "b-t"
	box := func(id, environment, shared string, generation int) *worker.Box {
		return &worker.Box{ID: id, Generation: generation, Store: &worker.Store{Environment: environment, Prefix: environment + "/" + id, Shared: shared}}
	}
	template := box("template", ns, "", 1)
	now := time.Now()
	tried := func(b *worker.Box, ago time.Duration, tries int) map[string]failure {
		return map[string]failure{b.Store.Prefix: {now.Add(-ago), tries}}
	}
	a, other := box("a", "box:a", ns, 1), box("b", "box:b", "", 1)
	saved, saving := box("s", "env_a", "", 1), box("t", "env_a", "", 1)
	saved.Snapshot, saving.Snapshot, saving.Creating = true, true, true
	for _, c := range []struct {
		name   string
		boxes  []*worker.Box
		failed map[string]failure
		want   []string
	}{
		{"alone", []*worker.Box{template}, nil, nil},
		{"box not saved yet", []*worker.Box{template, box("a", "box:a", ns, 0)}, nil, nil},
		{"box saved", []*worker.Box{a, template}, nil, []string{"template", "a"}},
		{"another's box", []*worker.Box{template, other}, nil, []string{"b"}},
		{"template failed just now", []*worker.Box{a, other, template}, tried(template, time.Second, 1), []string{"b"}},
		{"template failed a while ago", []*worker.Box{a, other, template}, tried(template, 2*time.Minute, 1), []string{"template", "a", "b"}},
		{"template keeps failing", []*worker.Box{a, other, template}, tried(template, time.Second, templateTries), []string{"a", "b"}},
		{"another template of the name failed", []*worker.Box{a, other, template}, tried(box("template", durable.SharedPrefix+"b-old", "", 1), time.Second, templateTries), []string{"template", "a", "b"}},
		{"a snapshot, and one being saved", []*worker.Box{saved, saving}, nil, []string{"s"}},
		{"box failed just now", []*worker.Box{a, other, template}, tried(a, time.Second, 1), []string{"template", "b"}},
	} {
		var got []string
		for _, b := range due(c.boxes, c.failed, now) {
			got = append(got, b.ID)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
