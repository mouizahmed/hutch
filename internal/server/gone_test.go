package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
)

// The automatic saves of a box can't be listed or picked from, and what named
// them is refused as unknown, so nothing quietly gets something else.
func TestRemovedRoutesAndFields(t *testing.T) {
	e := newCopyEnv(t)
	e.source(t, "src", "", keys.EgressDeny)
	for _, route := range []struct{ method, path string }{
		{"GET", "/v1/snapshots"},
		{"POST", "/v1/snapshots/src@0/fork"},
		{"POST", "/v1/snapshots/src@0/restore"},
		{"POST", "/v1/boxes/src/snapshot"},
		{"POST", "/v1/environments/app/template-snapshot"},
	} {
		res := doHTTPJSON(t, route.method, e.url+route.path, e.admin.Secret, nil)
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", route.method, route.path, res.StatusCode)
		}
	}
	for _, req := range []struct {
		path, field string
		body        map[string]any
	}{
		{"/v1/boxes", `"from_state"`, map[string]any{"from": "src", "from_state": "now"}},
		{"/v1/boxes", `"from_box"`, map[string]any{"from_box": "src"}},
		{"/v1/boxes/src/fork", `"from"`, map[string]any{"from": "now"}},
		{"/v1/environments", "build_snapshot", map[string]any{"slug": "x", "mode": "build_snapshot"}},
	} {
		if code, got := e.post(t, e.admin.Secret, req.path, req.body); code != http.StatusBadRequest || !strings.Contains(got, strings.Trim(req.field, `"`)) {
			t.Errorf("POST %s %v = %d %s, want 400 naming %s", req.path, req.body, code, got, req.field)
		}
	}
	srv := mcpserver.New(&tokenMCPBackend{s: e.s, tok: &e.admin.Token}, "test")
	for _, call := range []string{
		`{"name":"hutch_create_box","arguments":{"from":"src","from_state":"now"}}`,
		`{"name":"hutch_create_box","arguments":{"from_box":"src"}}`,
		`{"name":"hutch_fork_box","arguments":{"box":"src","from_state":"now"}}`,
	} {
		reply, _ := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+call+`}`))
		if !strings.Contains(string(reply), "unknown") {
			t.Errorf("%s = %s, want refused as unknown", call, reply)
		}
	}
	if boxes, err := e.s.store.boxes(); err != nil || len(boxes) != 1 {
		t.Errorf("boxes = %d, %v; want only the source", len(boxes), err)
	}
}
