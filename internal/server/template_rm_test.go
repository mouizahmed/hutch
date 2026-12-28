package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const templateRmEnvironment = "github.com/acme/demo"

func newTemplateRmFixture(t *testing.T, removeErr func(string) error) (*Server, func() []string) {
	t.Helper()
	s := newTestServer(t)
	const environment = templateRmEnvironment

	var mu sync.Mutex
	var removed []string
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "desktop", Online: true}, rpc.Mux{
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			defer mu.Unlock()
			if removeErr != nil {
				if err := removeErr(p.ID); err != nil {
					return nil, err
				}
			}
			removed = append(removed, p.ID)
			return nil, nil
		},
	})

	if _, err := s.store.addTestEnvironment(environment, "demo"); err != nil {
		t.Fatal(err)
	}
	box := func(id string, m boxMeta) {
		t.Helper()
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: "asleep", Class: "small", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		m.environment = environment
		if err := s.store.putMeta(id, m); err != nil {
			t.Fatal(err)
		}
	}
	for v := 1; v <= 4; v++ {
		id := "demo-v" + string(rune('0'+v))
		box(id, boxMeta{kind: api.BoxVersion, version: v})
		if err := s.store.addTemplate(api.Template{Environment: environment, Version: v, Commits: map[string]string{api.RootPath: "c" + string(rune('0'+v))}, Box: id, Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	// v1 also has a build for another class.
	box("demo-v1-large", boxMeta{kind: api.BoxVersion, version: 1})
	if err := s.store.addTemplateBuild(environment, 1, "large", "demo-v1-large"); err != nil {
		t.Fatal(err)
	}
	// A box forked from v2, and one forked from v3.
	box("box-from-v2", boxMeta{kind: api.BoxWork, version: 2})
	box("box-from-v3", boxMeta{kind: api.BoxWork, version: 3})

	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(removed)
	}
}

func TestTemplateRm(t *testing.T) {
	s, removed := newTemplateRmFixture(t, nil)
	rm := func(p api.TemplateRmParams) error {
		p.Environment = templateRmEnvironment
		_, err := s.removeTemplateVersion(t.Context(), p)
		return err
	}
	versions := func() []int {
		ts, err := s.store.templates(templateRmEnvironment)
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
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("rm the version in use = %v, want a conflict naming it", err)
	}

	// A version a box was forked from is refused without --force, naming the box.
	err = rm(api.TemplateRmParams{Version: 2})
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "box-from-v2") {
		t.Fatalf("rm in-use v2 = %v, want a conflict naming box-from-v2", err)
	}
	err = rm(api.TemplateRmParams{Version: 3})
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "box-from-v3") {
		t.Fatalf("rm in-use v3 = %v, want a conflict naming box-from-v3", err)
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
	got := removed()
	slices.Sort(got)
	if !slices.Equal(got, []string{"demo-v1", "demo-v1-large"}) {
		t.Fatalf("boxes removed on the worker = %v, want [demo-v1 demo-v1-large]", got)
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

func TestHTTPRemoveTemplateVersion(t *testing.T) {
	failOriginal := true
	s, removed := newTemplateRmFixture(t, func(id string) error {
		if id == "demo-v1" && failOriginal {
			failOriginal = false
			return errors.New("worker could not remove original build")
		}
		return nil
	})
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	token := func(name, scope string, boxes ...string) string {
		t.Helper()
		result, err := s.createToken(api.TokenCreateParams{Name: name, Scopes: []string{scope}, Boxes: boxes})
		if err != nil {
			t.Fatal(err)
		}
		return result.Secret
	}
	reader := token("reader", "boxes:read")
	writer := token("writer", "boxes:write")
	restricted := token("restricted", "boxes:write", "demo-v1")
	force := "?force=true"
	environment := templateRmEnvironment
	path := ts.URL + "/v1/environments/" + url.PathEscape(environment) + "/templates/"
	remove := func(token, target string, status int) []byte {
		t.Helper()
		return wantStatus(t, doHTTPJSON(t, http.MethodDelete, path+target, token, nil), status, target)
	}

	remove("", "1", http.StatusUnauthorized)
	remove(reader, "1", http.StatusForbidden)
	remove(restricted, "1", http.StatusForbidden)
	remove(writer, "banana", http.StatusBadRequest)
	remove(writer, "0", http.StatusBadRequest)
	remove(writer, "2?force=maybe", http.StatusBadRequest)
	remove(writer, "9", http.StatusNotFound)
	latest := remove(writer, "4"+force, http.StatusConflict)
	if !strings.Contains(string(latest), "in use") {
		t.Fatalf("latest conflict = %s", latest)
	}
	inUse := remove(writer, "v2?force=false", http.StatusConflict)
	if !strings.Contains(string(inUse), "box-from-v2") {
		t.Fatalf("in-use conflict = %s", inUse)
	}
	if got := removed(); len(got) != 0 {
		t.Fatalf("refused removals reached the worker: %v", got)
	}

	// Deleted at once, saying what its machine couldn't free, which is tried again.
	body := remove(writer, "v1", http.StatusOK)
	var result deletedHTTPResponse
	if err := json.Unmarshal(body, &result); err != nil || !result.Deleted || !strings.Contains(result.Pending, "desktop hasn't removed its copy of demo-v1 ") {
		t.Fatalf("remove response = %s", body)
	}
	if got := removed(); !slices.Equal(got, []string{"demo-v1-large"}) {
		t.Fatalf("removed on the machine: %v", got)
	}
	remove(writer, "v1", http.StatusNotFound)
	s.finishRemovals(t.Context())
	if got := removed(); !slices.Equal(got, []string{"demo-v1-large", "demo-v1"}) || len(intentsLeft(t, s)) != 0 {
		t.Fatalf("removed on the machine: %v, left %+v", got, intentsLeft(t, s))
	}
	remove(writer, "2"+force, http.StatusOK)
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/"+url.PathEscape(environment), reader, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("environment detail: %s", wantStatus(t, resp, http.StatusOK, "environment detail"))
	}
	detail := readBody[httpEnvironmentDetailResp](t, resp)
	if len(detail.Templates) != 2 || detail.Templates[0].Version != 4 || detail.Templates[1].Version != 3 {
		t.Fatalf("templates after deletion = %+v", detail.Templates)
	}
	if _, err := s.store.box("box-from-v2"); err != nil {
		t.Fatalf("forced removal deleted the dependent box: %v", err)
	}

	mcpRemove := func(token string, force bool, wantError string) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name": "hutch_remove_template_version",
				"arguments": api.TemplateRmParams{
					Environment: templateRmEnvironment, Version: 3, Force: force,
				},
			},
		}
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/mcp", token, payload)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("MCP HTTP status: %s", wantStatus(t, resp, http.StatusOK, "MCP delete"))
		}
		result := readBody[struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}](t, resp).Result
		if len(result.Content) != 1 || result.IsError != (wantError != "") ||
			!strings.Contains(result.Content[0].Text, wantError) {
			t.Fatalf("MCP remove response = %+v, expected error %q", result, wantError)
		}
	}
	mcpRemove(reader, true, "forbidden")
	mcpRemove(restricted, true, "box allowlist")
	for _, path := range []string{"", "/demo/template-box", "/demo/template-build", "/demo/template-publish", "/demo/templates/3/use"} {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/environments"+path, restricted, map[string]any{})
		if msg := string(wantStatus(t, resp, http.StatusForbidden, "POST environments"+path)); !strings.Contains(msg, "box allowlist") {
			t.Errorf("POST environments%s with a box allowlist: %s", path, msg)
		}
	}
	mcpRemove(writer, false, "box-from-v3")
	mcpRemove(writer, true, "")
	remove(writer, "3", http.StatusNotFound)
}
