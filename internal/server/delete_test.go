package server

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestDeletePlans(t *testing.T) {
	s, removed := newTemplateRmFixture(t, nil)
	env, err := s.store.addTestEnvironment("recipe-env", "delete-recipe")
	if err != nil {
		t.Fatal(err)
	}
	templateBox := templateBoxID(env)
	var changes atomic.Int64
	var hangs, noRecipe atomic.Bool
	var recipe bytes.Buffer
	tarball := tar.NewWriter(&recipe)
	const contents = "echo unsaved\n"
	if err := tarball.WriteHeader(&tar.Header{Name: "on-create.sh", Mode: 0644, Size: int64(len(contents))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarball.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	serveWorker(t, s, "live", api.Worker{Name: "live"}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxStatus: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			if hangs.Load() {
				return nil, errors.New("the guest doesn't answer")
			}
			return guestproto.Status{Git: &guestproto.GitStatus{Changes: int(changes.Load())}}, nil
		},
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			if p.ID != templateBox || !strings.Contains(strings.Join(p.Argv, " "), "tar -C "+recipeDir) {
				t.Errorf("unexpected recipe probe: %+v", p)
				return rpc.ExitCode(1), nil
			}
			if noRecipe.Load() {
				return rpc.ExitCode(0), nil
			}
			return rpc.ExitCode(0), out.Stdout(recipe.Bytes())
		}),
	})
	if err := s.store.putCreate(intent{id: "create snapshot", kind: intentCreate, target: "saving", worker: "w1"}, true); err != nil {
		t.Fatal(err)
	}
	for _, b := range []api.Box{
		{ID: "work", State: api.BoxRunning, Worker: "live"},
		{ID: "saved", Kind: api.BoxSnapshot, State: api.BoxAsleep, Worker: "w1"},
		{ID: "saving", Kind: api.BoxSnapshot, State: api.BoxRunning, Worker: "w1"},
		{ID: templateBox, Kind: api.BoxTemplate, Environment: env.ID, State: api.BoxRunning, Worker: "live"},
	} {
		b.Created = time.Now().UTC()
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(b.ID, boxMeta{kind: b.Kind, environment: b.Environment}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.store.addTestEnvironment("quiet", "quiet"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.editRecipe(env.ID, "test", func(files map[string][]byte) error {
		files["on-create.sh"] = []byte("echo saved\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	admin, err := s.createToken(api.TokenCreateParams{Name: "delete test", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	httpPlan := func(t *testing.T, path string, status int) api.DeletePlan {
		t.Helper()
		body := wantStatus(t, doHTTPJSON(t, http.MethodDelete, ts.URL+path, admin.Secret, nil), status, path)
		var plan api.DeletePlan
		if err := json.Unmarshal(body, &plan); err != nil || plan.Goes == nil || plan.Lost == nil {
			t.Fatalf("delete plan = %s, %v", body, err)
		}
		var refused struct{ Error, Code string }
		if err := json.Unmarshal(body, &refused); err != nil || status == http.StatusConflict && (refused.Error != plan.Error() || refused.Code != "conflict") {
			t.Fatalf("refusal = %s, %v", body, err)
		}
		return plan
	}
	versionPath := "/v1/environments/" + url.PathEscape(templateRmEnvironment) + "/templates/"
	for _, row := range []struct {
		name, path, mcp, contains string
		args                      map[string]any
		lost, blocked             bool
	}{
		{"box", "/v1/boxes/work", "hutch_remove_box", "its disk, and its backups", map[string]any{"box": "work"}, false, false},
		{"snapshot", "/v1/snapshots/saved", "hutch_remove_snapshot", "saved from desktop", map[string]any{"name": "saved"}, false, false},
		{"snapshot being saved", "/v1/snapshots/saving", "hutch_remove_snapshot", "saving from desktop", map[string]any{"name": "saving"}, false, false},
		{"version", versionPath + "1", "hutch_remove_template_version", "all its builds", map[string]any{"environment": templateRmEnvironment, "version": 1}, false, false},
		{"environment", "/v1/environments/quiet", "hutch_remove_environment", "recipe and revisions, secret files, and history", map[string]any{"environment": "quiet"}, false, false},
		{"version in use", versionPath + "4", "hutch_remove_template_version", "all its builds", map[string]any{"environment": templateRmEnvironment, "version": 4}, false, true},
		{"environment with unsaved work", "/v1/environments/" + url.PathEscape(env.ID), "hutch_remove_environment", "secret files", map[string]any{"environment": env.ID}, true, false},
		{"template box", "/v1/boxes/" + templateBox, "hutch_remove_box", "its disk, and its backups", map[string]any{"box": templateBox}, true, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			want := httpPlan(t, row.path+"?dry_run=true", http.StatusOK)
			if !strings.Contains(strings.Join(want.Goes, " "), row.contains) || (len(want.Lost) > 0) != row.lost || (want.Blocked != "") != row.blocked {
				t.Fatalf("unexpected plan: %+v", want)
			}
			compare := func(plan api.DeletePlan) {
				t.Helper()
				if !reflect.DeepEqual(plan, want) {
					t.Fatalf("plan = %+v, want %+v", plan, want)
				}
			}
			if row.mcp != "" {
				vm := repoVM{t: t, url: ts.URL}
				row.args["dry_run"] = true
				got, failure := vm.mcpCall(admin.Secret, row.mcp, row.args)
				if failure != "" {
					t.Fatal(failure)
				}
				var preview api.DeletePlan
				if err := json.Unmarshal(mustJSON(got), &preview); err != nil {
					t.Fatal(err)
				}
				compare(preview)
				if row.lost || row.blocked {
					delete(row.args, "dry_run")
					_, failure = vm.mcpCall(admin.Secret, row.mcp, row.args)
					var refused api.DeletePlan
					if err := json.Unmarshal([]byte(failure), &refused); err != nil {
						t.Fatalf("MCP did not refuse the delete with a plan: %q", failure)
					}
					compare(refused)
				}
			}
			if row.lost || row.blocked {
				compare(httpPlan(t, row.path, http.StatusConflict))
			}
		})
	}
	noRecipe.Store(true)
	if now := httpPlan(t, "/v1/boxes/"+templateBox+"?dry_run=true", http.StatusOK); len(now.Lost) != 0 {
		t.Fatalf("a template box not built yet: %+v", now)
	}
	changes.Store(1)
	ctx, release, err := s.hold(t.Context(), "work", holdOpen, "being resized", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, done := s.callable(ctx, "work", false)
	defer done()
	now := httpPlan(t, "/v1/boxes/work", http.StatusConflict)
	if len(now.Lost) != 1 || !strings.Contains(now.Lost[0], "1 uncommitted file") {
		t.Fatalf("live write missed: %+v", now)
	}
	if ctx.Err() != nil {
		t.Fatal("a refused delete called off what the box was doing")
	}
	release()
	hangs.Store(true)
	if now := httpPlan(t, "/v1/boxes/work", http.StatusConflict); len(now.Lost) != 1 || !strings.Contains(now.Lost[0], "doesn't answer") {
		t.Fatalf("a box that hangs: %+v", now)
	}
	if _, err := s.store.box("work"); err != nil {
		t.Fatal(err)
	}
	if len(removed()) != 0 {
		t.Fatalf("preview reached worker removal: %v", removed())
	}
	wantStatus(t, doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/boxes/work?force=true", admin.Secret, nil), http.StatusOK, "a forced delete of a box that hangs")
}
