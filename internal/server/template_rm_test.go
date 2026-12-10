package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestTemplateRm(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	const proj = "github.com/acme/demo"

	var mu sync.Mutex
	var removed []string
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true}, rpc.Mux{
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			removed = append(removed, p.ID)
			mu.Unlock()
			return nil, nil
		},
	})

	if _, err := s.store.addProject(proj, "demo"); err != nil {
		t.Fatal(err)
	}
	box := func(id string, m boxMeta) {
		t.Helper()
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: "asleep", Class: "small", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		m.project = proj
		if err := s.store.putMeta(id, m); err != nil {
			t.Fatal(err)
		}
	}
	for v := 1; v <= 4; v++ {
		id := "demo-v" + string(rune('0'+v))
		box(id, boxMeta{kind: api.BoxVersion, version: v})
		if err := s.store.addTemplate(api.Template{Project: proj, Version: v, Commit: "c" + string(rune('0'+v)), Box: id, Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	// v1 also has a build for another class.
	box("demo-v1-large", boxMeta{kind: api.BoxVersion, version: 1})
	if err := s.store.addTemplateBuild(proj, 1, "large", "demo-v1-large"); err != nil {
		t.Fatal(err)
	}
	// A box forked from v2, and one forked from v3's commit before versions were recorded.
	box("box-from-v2", boxMeta{kind: api.BoxWork, version: 2})
	box("box-from-c3", boxMeta{kind: api.BoxWork, commit: "c3"})

	rm := func(p api.TemplateRmParams) error {
		p.Project = proj
		raw, _ := json.Marshal(p)
		_, err := s.templateRm(ctx, raw, nil)
		return err
	}
	versions := func() []int {
		ts, err := s.store.templates(proj)
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, v := range ts {
			out = append(out, v.Version)
		}
		return out
	}

	// The newest version is refused, even with --force.
	err := rm(api.TemplateRmParams{Version: 4, Force: true})
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "newest") {
		t.Fatalf("rm newest = %v, want a conflict naming the newest", err)
	}

	// A version a box was forked from is refused without --force, naming the box.
	err = rm(api.TemplateRmParams{Version: 2})
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "box-from-v2") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("rm in-use v2 = %v, want a conflict naming box-from-v2 and --force", err)
	}
	err = rm(api.TemplateRmParams{Version: 3})
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "box-from-c3") {
		t.Fatalf("rm v3 whose commit a box uses = %v, want a conflict naming box-from-c3", err)
	}

	// An unknown version is not found.
	if err := rm(api.TemplateRmParams{Version: 9}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("rm v9 = %v, want not found", err)
	}
	if got := versions(); !slices.Equal(got, []int{4, 3, 2, 1}) {
		t.Fatalf("versions after refusals = %v", got)
	}

	// An unused old version goes: each class's build, its own box, its record.
	if err := rm(api.TemplateRmParams{Version: 1}); err != nil {
		t.Fatalf("rm v1: %v", err)
	}
	if got := versions(); !slices.Equal(got, []int{4, 3, 2}) {
		t.Fatalf("versions after rm v1 = %v", got)
	}
	mu.Lock()
	got := slices.Clone(removed)
	mu.Unlock()
	if !slices.Equal(got, []string{"demo-v1-large", "demo-v1"}) {
		t.Fatalf("boxes removed on the worker = %v, want [demo-v1-large demo-v1]", got)
	}
	for _, id := range got {
		if _, err := s.store.box(id); err == nil {
			t.Fatalf("%s is still in the store", id)
		}
	}

	// --force removes a version in use; the box forked from it stays.
	if err := rm(api.TemplateRmParams{Version: 2, Force: true}); err != nil {
		t.Fatalf("rm --force v2: %v", err)
	}
	if got := versions(); !slices.Equal(got, []int{4, 3}) {
		t.Fatalf("versions after rm --force v2 = %v", got)
	}
	if _, err := s.store.box("box-from-v2"); err != nil {
		t.Fatalf("box-from-v2 went with v2: %v", err)
	}
}
