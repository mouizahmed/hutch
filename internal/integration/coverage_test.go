//go:build runtime && linux

package integration

// A new way of making a box must be in the contract's ways, or this fails: it
// reads what /v1, MCP and the CLI offer, and has to know each of them.

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var (
	boxRoutes = map[string][]string{
		"/v1/boxes":           {"template/v1", "image/v1", "image-default/v1", "work/v1", "from-running/v1", "from-asleep/v1", "from-snapshot/v1"},
		"/v1/boxes/batch":     {"batch/v1"},
		"/v1/boxes/{id}/fork": {"fork-running/v1", "fork-asleep/v1", "fork-snapshot/v1"},
		"/v1/run":             {"image-run/v1", "run-from-asleep/v1", "run-from-snapshot/v1"},
	}
	// What a request says the box comes from. Any other field is an option of
	// one of those.
	boxSources = map[string]string{"environment": "template", "image": "image", "from": "from", "work_from": "work", "from_worktree": "work"}
	boxOptions = []string{"id", "name", "branch", "worker", "vcpus", "mem_mib", "disk_bytes", "egress", "domains", "credentials", "profile", "github", "ttl", "thread", "dry_run",
		"command", "argv", "dir", "env", "timeout", "files", "archive", "keep", "count"}
	boxTools = map[string][]string{
		"hutch_create_box":   {"template/mcp", "image/mcp", "image-default/mcp", "work/mcp", "from-running/mcp", "from-asleep/mcp", "from-snapshot/mcp"},
		"hutch_create_boxes": {"batch/mcp"},
		"hutch_fork_box":     {"fork-running/mcp", "fork-asleep/mcp", "fork-snapshot/mcp"},
		"hutch_run_once":     {"image-run/mcp", "run-from-asleep/mcp", "run-from-snapshot/mcp"},
		"hutch_move_to_box":  {"cloud/mcp"},
	}
	boxCommands = map[string][]string{
		"new":   {"template/cli", "image/cli", "image-default/cli", "work/cli", "from-running/cli", "from-asleep/cli", "from-snapshot/cli", "batch/cli"},
		"fork":  {"fork-running/cli", "fork-asleep/cli", "fork-snapshot/cli"},
		"run":   {"image-run/cli", "run-from-asleep/cli", "run-from-snapshot/cli"},
		"cloud": {"cloud/cli"},
	}
	// The flags that say where `hutch new` and `hutch run` start a box from.
	boxFlags = map[string][]string{"new": {"env", "from", "work-from", "from-worktree", "image"}, "run": {"from", "image", "push"}}
)

// otherPosts make no box, or only the environment's own template and doctor
// boxes, which the table leaves out. A new route must be put here or above.
var otherPosts = strings.Fields(`/mcp /v1/session /v1/workers/enroll /v1/workers/{id}/drain /v1/workers/{id}/undrain /v1/workers/{id}/lead /v1/upgrade /v1/tailnet
/v1/environments /v1/environments/{id}/repos /v1/environments/{id}/recipe/restore /v1/environments/{id}/recipe/import /v1/environments/{id}/template-box /v1/environments/{id}/templates/{version}/use
/v1/environments/{id}/template-build /v1/environments/{id}/template-publish /v1/environments/{id}/doctor /v1/environments/{id}/apply-config
/v1/environments/{id}/secrets/file /v1/providers /v1/providers/{provider}/oauth /v1/mcp/found/promote /v1/mcp/oauth/start /v1/mcp/oauth/{id}/complete
/v1/boxes/{id}/wake /v1/boxes/{id}/sleep /v1/boxes/{id}/resize /v1/boxes/{id}/move /v1/boxes/{id}/desktop /v1/boxes/{id}/desktop/install /v1/boxes/{id}/pr /v1/boxes/{id}/repos /v1/boxes/{id}/exec
/v1/boxes/{id}/run /v1/boxes/{id}/runs/{run}/stop /v1/boxes/{id}/threads /v1/boxes/{id}/threads/{n}/send /v1/boxes/{id}/threads/{n}/resume /v1/boxes/{id}/ports/{port}/shares
/v1/boxes/{id}/workspace/mkdir /v1/boxes/{id}/workspace/rename /v1/boxes/{id}/git/apply /v1/boxes/{id}/git/worktrees /v1/boxes/{id}/git/worktrees/remove
/v1/boxes/{id}/git/{op} /v1/operations/{id}/cancel /v1/operations/{id}/give-up /v1/gc /v1/config/validate /v1/github/oauth /v1/github/accounts /v1/github/accounts/{login}/main
/v1/bucket/passphrase/check /v1/credential-profiles /v1/credential-profiles/{name}/default /v1/auth/oauth/{id}/complete /v1/tokens /v1/notify/test /v1/push/devices /v1/webhooks
/v1/webhooks/{id}/test /v1/snapshots`)

var otherTools = strings.Fields(`hutch_list_environments hutch_get_environment hutch_create_environment hutch_update_environment_repos hutch_apply_environment_config
hutch_list_machines hutch_list_models hutch_list_providers hutch_list_mcp_sign_ins hutch_list_mcp_servers hutch_list_profiles hutch_drain_machine
hutch_undrain_machine hutch_list_boxes hutch_get_box hutch_list_operations hutch_get_operation hutch_exec hutch_get_command hutch_run_agent hutch_list_runs hutch_get_run hutch_stop_run
hutch_read_file hutch_write_file hutch_git_diff hutch_wake_box hutch_sleep_box hutch_wait hutch_remove_box hutch_remove_template_version hutch_use_template_version
hutch_read_recipe_file hutch_write_recipe_file hutch_import_recipe hutch_restore_recipe hutch_bring_back
hutch_save_snapshot hutch_list_snapshots hutch_remove_snapshot
hutch_update_environment hutch_remove_environment hutch_environment_secrets hutch_recipe_files hutch_template hutch_resize_box hutch_move_box
hutch_update_box hutch_box_network hutch_box_ports hutch_desktop hutch_terminal hutch_git hutch_add_repo hutch_cancel_operation`)

var otherCommands = strings.Fields(`api attach auth awake command completion config console cp desktop diff doctor env events exec forward github help init local login ls
machine mcp models move network notify operations pr preview profile repo resize rm runs send setup share shell sizes sleep snapshot ssh-config status template terminal ttl user wake web webhook`)

func TestEveryWayIsCovered(t *testing.T) {
	s := newSuite(t)
	covered := map[string]bool{}
	for _, y := range ways() {
		covered[y.name] = true
	}
	classified := func(kind, name string, making map[string][]string, other []string) {
		if making[name] == nil && !slices.Contains(other, name) {
			t.Errorf("%s %s is new: if it makes a box, add a way for it in ways(), then name it in coverage_test.go", kind, name)
		}
		for _, y := range making[name] {
			if !covered[y] {
				t.Errorf("%s %s makes boxes, but ways() has no %s", kind, name, y)
			}
		}
	}

	var doc struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]schema `json:"schemas"`
		} `json:"components"`
	}
	s.must("GET", "/v1/openapi.json", nil, &doc)
	for path, methods := range doc.Paths {
		post, ok := methods["post"]
		if !ok {
			continue
		}
		classified("POST", path, boxRoutes, otherPosts)
		if boxRoutes[path] == nil {
			continue
		}
		var op struct {
			RequestBody struct {
				Content map[string]struct {
					Schema schema `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
		}
		if err := json.Unmarshal(post, &op); err != nil {
			t.Fatal(err)
		}
		body := op.RequestBody.Content["application/json"].Schema
		if name, ok := strings.CutPrefix(body.Ref, "#/components/schemas/"); ok {
			body = doc.Components.Schemas[name]
		}
		if len(body.Properties) == 0 {
			t.Errorf("POST %s: no request fields in the OpenAPI document", path)
		}
		for field := range body.Properties {
			if boxSources[field] == "" && !slices.Contains(boxOptions, field) {
				t.Errorf("POST %s has a new field %q: if it is somewhere a box comes from (a bundle, say), add ways for it; then name it in coverage_test.go", path, field)
			}
		}
	}

	raw, err := s.mcp("tools/list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var tools struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil || len(tools.Tools) == 0 {
		t.Fatalf("tools/list: %v %s", err, raw)
	}
	for _, tool := range tools.Tools {
		classified("MCP tool", tool.Name, boxTools, otherTools)
	}

	complete := func(args ...string) []string {
		out, err := exec.CommandContext(t.Context(), filepath.Join(envList("HUTCH_TEST_FILES")[0], "hutch"), append([]string{"__complete"}, args...)...).Output()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for line := range strings.SplitSeq(string(out), "\n") {
			if name, _, _ := strings.Cut(line, "\t"); name != "" && !strings.HasPrefix(name, ":") {
				names = append(names, name)
			}
		}
		return names
	}
	for _, command := range complete("") {
		classified("command hutch", command, boxCommands, otherCommands)
	}
	for command, flags := range boxFlags {
		for _, flag := range complete(command, "--") {
			flag = strings.TrimPrefix(strings.TrimSuffix(flag, "="), "--")
			if (strings.Contains(flag, "from") || strings.Contains(flag, "snapshot") || flag == "image" || flag == "env") && !slices.Contains(flags, flag) {
				t.Errorf("hutch %s has a new source flag --%s: add ways for it", command, flag)
			}
		}
	}
}

type schema struct {
	Ref        string                     `json:"$ref"`
	Properties map[string]json.RawMessage `json:"properties"`
}
