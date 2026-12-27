package server

import (
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An environment's box names and users' box names never meet.
func TestReservedBoxNames(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app-v2", "web-2-template"} {
		if err := s.store.putBox(api.Box{ID: name, Worker: "w1", State: api.BoxAsleep}); err != nil {
			t.Fatal(err)
		}
	}
	for _, slug := range []string{"app", "web-2"} {
		if _, err := s.newEnvironment(api.EnvironmentParams{Slug: slug}); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove that box") {
			t.Errorf("slug %s: %v", slug, err)
		}
	}
	// A slug Hutch makes up passes over both.
	if _, err := s.store.addEnvironment(api.Environment{Slug: "web"}, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ base, want string }{{"web", "web-3"}, {"app", "app-2"}} {
		e, err := s.store.addEnvironment(api.Environment{Slug: c.base}, false)
		if err != nil || e.Slug != c.want {
			t.Errorf("slug from %s = %q, %v; want %s", c.base, e.Slug, err, c.want)
		}
	}
	for _, name := range []string{"web-template", "web-resolve", "web-v1", "web-v12-refresh", "web-v1-0a1b2c", "web-v1-0a1b2c-build"} {
		if err := s.checkBoxName(name); rpc.KindOf(err) != rpc.Conflict {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"web", "web-v", "web-vnext", "web-templates", "other-v2", strings.Repeat("a", 63)} {
		if err := s.checkBoxName(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.checkBoxName(strings.Repeat("a", 64)); rpc.KindOf(err) != rpc.Invalid {
		t.Errorf("a 64 byte name: %v", err)
	}
}
