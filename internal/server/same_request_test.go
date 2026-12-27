package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// The same request, unnamed, gets the same names, branch and size over /v1, the
// CLI's call and MCP.
func TestSameRequestSameBox(t *testing.T) {
	v := newRepoVM(t, "app")
	v.environment("app", map[string]string{".": "app"})
	v.template("app", map[string]any{})
	if _, _, err := v.s.store.putConfig("user", 0, "[limits]\nawake_boxes = 100\n"); err != nil {
		t.Fatal(err)
	}

	decode := func(res any) (b api.Box) {
		t.Helper()
		raw, err := json.Marshal(res)
		if err == nil {
			err = json.Unmarshal(raw, &b)
		}
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cli := func(method string, params any) api.Box {
		t.Helper()
		raw, _ := json.Marshal(params)
		res, err := v.s.apiMux()[method](t.Context(), raw, nil)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return decode(res)
	}
	v1 := func(path string, body any) api.Box {
		t.Helper()
		var b api.Box
		if err := json.Unmarshal(v.call(http.MethodPost, path, body, http.StatusCreated), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	mcp := func(tool string, args map[string]any) api.Box {
		t.Helper()
		res, failed := v.mcpCall(v.token, tool, args)
		if failed != "" {
			t.Fatalf("%s: %s", tool, failed)
		}
		return decode(res)
	}

	fresh := regexp.MustCompile(`^[a-z]+-[a-z]+$`)
	made := map[string]api.Box{
		"/v1": v1("/v1/boxes", map[string]any{"environment": "app"}),
		"CLI": cli(api.BoxFork, api.ForkParams{Environment: "app"}),
		"MCP": mcp("hutch_create_box", map[string]any{"environment": "app"}),
	}
	for from, b := range made {
		if !fresh.MatchString(b.ID) || b.Branch != "hutch/"+b.ID {
			t.Errorf("%s: an unnamed box is %q on %q, want a name like quiet-fox on hutch/<name>", from, b.ID, b.Branch)
		}
	}
	src := made["/v1"].ID
	copyName := regexp.MustCompile("^" + src + `-fork-[0-9a-f]{4}$`)
	seen := map[string]bool{}
	for from, b := range map[string]api.Box{
		// The console's fork sends no name and no branch, twice over.
		"console":       v1("/v1/boxes/"+src+"/fork", map[string]any{}),
		"console again": v1("/v1/boxes/"+src+"/fork", map[string]any{}),
		"/v1 from":      v1("/v1/boxes", map[string]any{"from": src}),
		"CLI":           cli(api.BoxFork, api.ForkParams{Source: src}),
		"MCP":           mcp("hutch_fork_box", map[string]any{"box": src}),
	} {
		if !copyName.MatchString(b.ID) || b.Branch != "hutch/"+b.ID || seen[b.ID] {
			t.Errorf("%s: an unnamed copy is %q on %q, want %s-fork-xxxx on hutch/<name>", from, b.ID, b.Branch, src)
		}
		seen[b.ID] = true
	}
	ops, err := v.s.listOps(true, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Box == "" && (op.Kind == api.OpFork || op.Kind == api.OpBoot) {
			t.Errorf("operation %s doesn't record the box it made", op.ID)
		}
	}

	sizes := map[string]api.Box{
		"/v1": v1("/v1/boxes", map[string]any{"image": "alpine"}),
		"CLI": cli(api.BoxBoot, api.BootParams{Image: "alpine", Agents: true}),
		"MCP": mcp("hutch_create_box", map[string]any{"image": "alpine"}),
	}
	for from, b := range sizes {
		if !fresh.MatchString(b.ID) || b.VCPUs != 4 || b.MemMiB != 8192 {
			t.Errorf("%s: an unnamed image box is %q, %d vCPU, %d MiB, want your size settings", from, b.ID, b.VCPUs, b.MemMiB)
		}
	}

	// Several at once are named as one is.
	for _, c := range []struct {
		body map[string]any
		want *regexp.Regexp
	}{
		{map[string]any{"environment": "app", "count": 2}, fresh},
		{map[string]any{"from": src, "count": 2}, copyName},
	} {
		var batch api.BoxBatch
		if err := json.Unmarshal(v.call(http.MethodPost, "/v1/boxes/batch", c.body, http.StatusOK), &batch); err != nil {
			t.Fatal(err)
		}
		for _, one := range batch.Boxes {
			if one.Error != "" || !c.want.MatchString(one.Name) {
				t.Errorf("a batch of %v made %q: %s", c.body, one.Name, one.Error)
			}
		}
	}

	// Waking a box that's awake succeeds everywhere.
	v.call(http.MethodPost, "/v1/boxes/"+src+"/wake", nil, http.StatusOK)
	cli(api.BoxWake, api.IDParams{ID: src})
	mcp("hutch_wake_box", map[string]any{"box": src})
	for _, tool := range []string{"hutch_get_box", "hutch_sleep_box", "hutch_remove_box"} {
		if _, failed := v.mcpCall(v.token, tool, map[string]any{"box": src}); failed != "" {
			t.Errorf("%s doesn't take box: %s", tool, failed)
		}
	}
}

// A default-image box keeps the default template's size, and so starts from its
// memory, until you set one.
func TestDefaultImageSize(t *testing.T) {
	s := newTestServer(t)
	for _, c := range []struct {
		settings           string
		vcpus, memMiB      int
		shownCPU, shownMiB int
	}{
		{"version = 1\n", 0, 0, 2, 4096},
		{"version = 1\n[size]\nmemory = \"6G\"\n", 0, 6144, 2, 6144},
		{"version = 1\n[size]\ncpu = 3\nmemory = \"6G\"\n", 3, 6144, 3, 6144},
	} {
		doc, err := s.store.config("user")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.store.putConfig("user", doc.Version, c.settings); err != nil {
			t.Fatal(err)
		}
		n := &newBox{row: fromDefaultImage}
		if err := s.applySettings(n); err != nil {
			t.Fatal(err)
		}
		shown, err := s.imageBoxSize(api.DefaultImage)
		if err != nil {
			t.Fatal(err)
		}
		if n.VCPUs != c.vcpus || n.MemMiB != c.memMiB || shown != (api.BoxSize{CPU: c.shownCPU, MemMiB: c.shownMiB}) {
			t.Errorf("%q: asks for %d vCPU, %d MiB and shows %+v", c.settings, n.VCPUs, n.MemMiB, shown)
		}
	}
}
