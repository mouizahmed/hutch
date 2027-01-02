package server

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

type args = map[string]any

// call is one interface's way to an operation: "METHOD /v1/path", an RPC method
// of the CLI's, or an MCP tool. {box}, {env} and the like stand for the
// interface's own subject.
type call struct {
	to   string
	with args
}

// overTunnel is a CLI command that calls the /v1 route itself, over its own connection.
var overTunnel = call{to: "tunnel"}

// opRow is one operation on a box, environment, snapshot, template version or
// long operation.
type opRow struct {
	op           string
	v1, cli, mcp call
	why          string   // why an interface is missing, or isn't compared
	routes       []string // further /v1 routes of the same operation
	given        string   // what each interface gets of its own: "box", "asleep", "terminal", "snapshot", "env", "versions", "command", "run" or "operation"
	vars         map[string]string
	wrong        []map[string]string // vars of requests that must be refused alike
	fails        string              // the request itself is refused, with this
	reads        []string            // the answer's fields that must be alike
	name         string              // what the name of a new box looks like
	holds        string              // what is left has to include this
}

const (
	freshName = `^[a-z]+-[a-z]+$`
	copyName  = `^\*-fork-[0-9a-f]{4}$`
)

var operations = func() []opRow {
	const (
		box = "/v1/boxes/{box}"
		env = "/v1/environments/{env}"
	)
	get := func(path string) call { return call{to: "GET " + path} }
	post := func(path string, with args) call { return call{to: "POST " + path, with: with} }
	onBox := func(to string) call { return call{to, args{"box": "{box}"}} }
	byID := func(method string) call { return call{method, args{"id": "{box}"}} }
	onEnv := func(tool string, with args) call {
		out := args{"environment": "{env}"}
		maps.Copy(out, with)
		return call{tool, out}
	}
	noBox := []map[string]string{{"box": "no-such"}}
	noEnv := []map[string]string{{"env": "no-such"}}
	const create = "/v1/boxes"
	return []opRow{
		{op: "list boxes", v1: get(create), cli: call{to: api.BoxList}, mcp: call{to: "hutch_list_boxes"}, given: "box", reads: []string{"state", "branch", "vcpus", "mem_mib"}},
		{op: "get a box", v1: get(box), mcp: onBox("hutch_get_box"), why: "the CLI reads one box out of the list", given: "box", reads: []string{"state", "branch", "vcpus", "mem_mib"}, wrong: noBox},
		{op: "create a box", v1: post(create, args{"environment": "{of}"}), cli: call{api.BoxFork, args{"environment": "{of}"}}, mcp: call{"hutch_create_box", args{"environment": "{of}"}},
			vars: map[string]string{"of": "app"}, wrong: []map[string]string{{"of": "no-such"}}, name: freshName, holds: `"branch":"hutch/new"`},
		{op: "create a box from an image", v1: post(create, args{"image": "alpine", "ttl": "{ttl}"}), cli: call{api.BoxBoot, args{"image": "alpine", "agents": true, "ttl": "{ttl}"}},
			mcp: call{"hutch_create_box", args{"image": "alpine", "ttl": "{ttl}"}}, vars: map[string]string{"ttl": ""}, wrong: []map[string]string{{"ttl": "soon"}}, name: freshName, holds: `"vcpus":4,"mem_mib":8192`},
		{op: "create a box from the default image", v1: post(create, args{}), cli: call{api.BoxBoot, args{"image": api.DefaultImage, "agents": true}}, mcp: call{"hutch_create_box", args{}}, name: freshName},
		{op: "plan a box", v1: post(create, args{"environment": "{of}", "dry_run": true}), cli: overTunnel, mcp: call{"hutch_create_box", args{"environment": "{of}", "dry_run": true}},
			vars: map[string]string{"of": "app"}, wrong: []map[string]string{{"of": "no-such"}}, reads: []string{"template", "vcpus", "mem_mib", "egress", "credentials", "machine"}},
		{op: "create several boxes", v1: post(create+"/batch", args{"environment": "app", "count": "{count}"}), cli: call{api.BoxNewBatch, args{"count": "{count}", "fork": args{"environment": "app"}}},
			mcp: call{"hutch_create_boxes", args{"environment": "app", "count": "{count}"}}, vars: map[string]string{"count": "#2"}, wrong: []map[string]string{{"count": "#21"}}, name: freshName},
		// The console's fork sends no name and no branch.
		{op: "fork a box", v1: post(box+"/fork", args{}), cli: call{api.BoxFork, args{"source": "{box}"}}, mcp: onBox("hutch_fork_box"), given: "box", wrong: noBox, name: copyName, holds: `"branch":"hutch/new"`},
		{op: "copy a box as it is created", v1: post(create, args{"from": "{box}"}), cli: call{api.BoxFork, args{"source": "{box}"}}, mcp: call{"hutch_create_box", args{"from": "{box}"}}, given: "box", wrong: noBox, name: copyName},
		{op: "start from a box's Git work", v1: post(create, args{"work_from": "{box}"}), cli: call{api.BoxFork, args{"work_from": "{box}"}}, mcp: call{"hutch_create_box", args{"work_from": "{box}"}}, given: "box", wrong: noBox, name: freshName},
		{op: "start from a snapshot", v1: post(create, args{"from": "{snap}"}), cli: call{api.BoxFork, args{"source": "{snap}"}}, mcp: call{"hutch_fork_box", args{"box": "{snap}"}}, given: "snapshot", wrong: []map[string]string{{"snap": "no-such"}}},
		{op: "run once", v1: post("/v1/run", args{"argv": []string{"true"}, "keep": true, "egress": "{egress}"}), mcp: call{"hutch_run_once", args{"argv": []string{"true"}, "keep": true, "egress": "{egress}"}},
			why: "hutch run is a create, an exec and a delete, each compared here", vars: map[string]string{"egress": "deny"}, wrong: []map[string]string{{"egress": "sometimes"}}},
		{op: "sleep a box", v1: post(box+"/sleep", nil), cli: byID(api.BoxSleep), mcp: onBox("hutch_sleep_box"), given: "box", wrong: noBox, holds: `"state":"asleep"`},
		{op: "wake a sleeping box", v1: post(box+"/wake", nil), cli: byID(api.BoxWake), mcp: onBox("hutch_wake_box"), given: "asleep", wrong: noBox, holds: `"state":"running"`},
		{op: "wake an awake box", v1: post(box+"/wake", nil), cli: byID(api.BoxWake), mcp: onBox("hutch_wake_box"), given: "box", holds: `"state":"running"`},
		{op: "delete a box", v1: call{to: "DELETE " + box}, cli: overTunnel, mcp: onBox("hutch_remove_box"), given: "box", wrong: noBox},
		{op: "resize a box", v1: post(box+"/resize", args{"vcpus": "{cpus}"}), cli: overTunnel, mcp: call{"hutch_resize_box", args{"box": "{box}", "vcpus": "{cpus}"}},
			given: "box", vars: map[string]string{"cpus": "#2"}, wrong: []map[string]string{{"box": "no-such"}, {"cpus": "#999"}}},
		{op: "move a box", v1: post(box+"/move", args{}), cli: overTunnel, mcp: onBox("hutch_move_box"), given: "box", wrong: noBox, fails: "there is no other machine to move"},
		{op: "run a command", v1: post(box+"/exec", args{"argv": []string{"true"}}), cli: call{api.BoxExec, args{"id": "{box}", "argv": []string{"true"}}}, mcp: call{"hutch_exec", args{"box": "{box}", "argv": []string{"true"}}},
			given: "box", wrong: noBox},
		{op: "start a detached command", v1: post(box+"/exec", args{"argv": []string{"true"}, "detach": true}), cli: call{api.BoxExecDetach, args{"id": "{box}", "argv": []string{"true"}}},
			mcp: call{"hutch_exec", args{"box": "{box}", "argv": []string{"true"}, "detach": true}}, given: "box", wrong: noBox},
		{op: "read a detached command", v1: get(box + "/commands/{cid}"), cli: overTunnel, mcp: call{"hutch_get_command", args{"box": "{box}", "id": "{cid}"}},
			given: "command", reads: []string{"status", "exit_code"}, wrong: []map[string]string{{"cid": "no-such"}}},
		{op: "run an agent headlessly", v1: post(box+"/run", args{"prompt": "hi"}), cli: call{api.BoxRun, args{"id": "{box}", "prompt": "hi"}}, mcp: call{"hutch_run_agent", args{"box": "{box}", "prompt": "hi"}},
			why: "the fake machine runs no agent, so only the refusals are compared", wrong: noBox},
		{op: "attach too many files to a prompt", v1: post(box+"/run", args{"prompt": "hi", "attachments": make([]string, 11)}), cli: call{api.BoxRun, args{"id": "{box}", "prompt": "hi", "attachments": make([]string, 11)}},
			mcp: call{"hutch_run_agent", args{"box": "{box}", "prompt": "hi", "attachments": make([]string, 11)}}, given: "box", fails: "at most 10"},
		{op: "list agent runs", v1: get(box + "/runs"), cli: overTunnel, mcp: onBox("hutch_list_runs"), given: "box", wrong: noBox},
		{op: "read an agent run", v1: get(box + "/runs/{run}"), cli: overTunnel, mcp: call{"hutch_get_run", args{"box": "{box}", "id": "{run}"}},
			given: "run", reads: []string{"state", "prompt"}, wrong: []map[string]string{{"run": "no-such"}}},
		{op: "stop an agent run", v1: post(box+"/runs/{run}/stop", nil), cli: overTunnel, mcp: call{"hutch_stop_run", args{"box": "{box}", "id": "{run}"}},
			given: "run", reads: []string{"state"}, wrong: []map[string]string{{"run": "no-such"}}},
		{op: "read a file", v1: get(box + "/files?path=/workspace/README"), mcp: call{"hutch_read_file", args{"box": "{box}", "path": "/workspace/README"}}, why: "hutch cp copies with tar over exec", given: "box", wrong: noBox},
		{op: "write a file", v1: call{"PUT " + box + "/files?path=/workspace/new", args{"content": "x"}}, mcp: call{"hutch_write_file", args{"box": "{box}", "path": "/workspace/new", "content": "x"}},
			why: "hutch cp copies with tar over exec", given: "box", wrong: noBox},
		{op: "change when a box is deleted", v1: call{"PATCH " + box, args{"ttl": "{ttl}"}}, cli: overTunnel, mcp: call{"hutch_update_box", args{"box": "{box}", "ttl": "{ttl}"}},
			given: "box", vars: map[string]string{"ttl": "2d"}, wrong: []map[string]string{{"ttl": "soon"}, {"box": "no-such"}}},
		{op: "keep a box awake", v1: call{"PATCH " + box, args{"keep_awake": "{for}"}}, cli: overTunnel, mcp: call{"hutch_update_box", args{"box": "{box}", "keep_awake": "{for}"}},
			given: "box", vars: map[string]string{"for": "on"}, wrong: []map[string]string{{"for": "soon"}, {"box": "no-such"}}, holds: `"keep_awake"`},
		{op: "read a box's network", v1: get(box + "/network"), cli: overTunnel, mcp: onBox("hutch_box_network"), given: "box", reads: []string{"egress", "domains", "inbound"}, wrong: noBox},
		{op: "change a box's network", v1: call{"PATCH " + box + "/network", args{"egress": "{egress}"}}, cli: overTunnel, mcp: call{"hutch_box_network", args{"box": "{box}", "egress": "{egress}"}},
			given: "box", vars: map[string]string{"egress": "deny"}, wrong: []map[string]string{{"egress": "sometimes"}, {"box": "no-such"}}, holds: `"deny"`},
		{op: "a box's status", v1: get(box + "/status"), cli: byID(api.BoxStatus), mcp: onBox("hutch_box_ports"), given: "box", wrong: noBox},
		{op: "a port's preview link", v1: get(box + "/ports/{port}/link"), cli: overTunnel, mcp: call{"hutch_box_ports", args{"box": "{box}", "port": "{port}"}}, given: "box", vars: map[string]string{"port": "#80"}, wrong: noBox},
		{op: "a desktop's link", v1: get(box + "/desktop/link"), cli: overTunnel, mcp: call{"hutch_box_ports", args{"box": "{box}", "desktop": true}}, given: "box", wrong: noBox, fails: "has no desktop"},
		{op: "add a desktop", v1: post(box+"/desktop/install", nil), cli: overTunnel, mcp: call{"hutch_box_ports", args{"box": "{box}", "add_desktop": true}}, given: "box", wrong: noBox},
		{op: "use a desktop", v1: post(box+"/desktop", args{"tool": "apps"}), mcp: call{"hutch_desktop", args{"box": "{box}", "tool": "apps"}}, why: "nobody clicks by coordinates at a prompt", given: "box", wrong: noBox, fails: "has no desktop"},
		{op: "see a desktop", v1: get(box + "/desktop/screenshot"), cli: overTunnel, mcp: call{"hutch_desktop", args{"box": "{box}", "screenshot": true}}, given: "box", wrong: noBox, fails: "has no desktop"},
		{op: "list terminals", v1: get(box + "/threads"), mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "list"}}, why: "hutch ls reads them out of the list of boxes", given: "terminal", wrong: noBox},
		{op: "start a terminal", v1: post(box+"/threads", args{"agent": "{agent}"}), cli: overTunnel, mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "start", "agent": "{agent}"}},
			given: "box", vars: map[string]string{"agent": "claude"}, wrong: []map[string]string{{"agent": "no-such"}, {"box": "no-such"}}},
		{op: "send to a terminal", v1: post(box+"/threads/1/send", args{"message": "hi"}), cli: overTunnel,
			mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "send", "thread": 1, "message": "hi"}}, given: "terminal", wrong: noBox},
		{op: "resume a terminal", v1: post(box+"/threads/1/resume", args{}), cli: overTunnel, mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "resume", "thread": 1}},
			given: "terminal", wrong: noBox},
		{op: "rename a terminal", v1: call{"PATCH " + box + "/threads/1", args{"title": "t"}}, cli: overTunnel,
			mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "rename", "thread": 1, "title": "t"}}, given: "terminal", wrong: noBox},
		{op: "close a terminal", v1: call{to: "DELETE " + box + "/threads/1"}, cli: overTunnel, mcp: call{"hutch_terminal", args{"box": "{box}", "operation": "close", "thread": 1}},
			given: "terminal", wrong: noBox},
		{op: "a box's boot log", v1: get(box + "/console"), cli: byID(api.BoxConsole), why: "a VM's boot log is for whoever runs the machine, not an agent"},
		{op: "switch a box's profile", v1: call{to: "PUT " + box + "/profile"}, cli: overTunnel, why: "MCP lists profiles but cannot change them"},
		{op: "choose a box's GitHub account", v1: call{to: "PATCH " + box}, cli: overTunnel, why: "which of your accounts a box gets is your decision, not an agent's"},
		{op: "share a port", v1: call{to: "POST " + box + "/ports/{port}/shares"}, cli: overTunnel, why: "handing a port to outside people is your decision, not an agent's",
			routes: []string{"GET " + box + "/shares", "DELETE " + box + "/shares/{share}"}},
		{op: "Git in a box", v1: get(box + "/git/status"), mcp: call{"hutch_git", args{"box": "{box}", "operation": "status"}}, why: "hutch diff and hutch pr run Git over exec", given: "box", wrong: noBox},
		{op: "add a repository to a box", v1: post(box+"/repos", args{"repo": "github.com/acme/lib", "path": "{path}"}), cli: overTunnel,
			mcp: call{"hutch_add_repo", args{"box": "{box}", "repo": "github.com/acme/lib", "path": "{path}"}}, given: "box",
			vars: map[string]string{"path": "lib"}, wrong: []map[string]string{{"box": "no-such"}}},
		{op: "see a box's changes", mcp: onBox("hutch_git_diff"), why: "one summary of what the Git routes above give", given: "box"},
		{op: "Git for the console's views", v1: get(box + "/git/blob"), why: "they draw the console's diff and file views",
			routes: []string{"GET " + box + "/git/blame", "GET " + box + "/git/text", "GET " + box + "/git/compare", "POST " + box + "/git/apply", "GET " + box + "/git/pr-draft", "GET " + box + "/git/stashes/{n}"}},
		{op: "the console's file browser", v1: get(box + "/workspace/list"), why: "a shell or hutch_exec does this elsewhere",
			routes: []string{"GET " + box + "/workspace/file", "GET " + box + "/workspace/stat", "GET " + box + "/workspace/download", "PUT " + box + "/workspace/file", "DELETE " + box + "/workspace/file", "POST " + box + "/workspace/mkdir", "POST " + box + "/workspace/rename"}},
		{op: "streams to a box", v1: get(box + "/attach"), cli: call{to: api.BoxAttach}, why: "terminals and ports are streams, which a tool call isn't",
			routes: []string{"GET " + box + "/serial", "/v1/boxes/{box}/ports/{port}", "/v1/boxes/{box}/ports/{port}/{rest...}"}},

		{op: "save a snapshot", v1: post("/v1/snapshots", args{"box": "{box}", "name": "{new}"}), cli: overTunnel, mcp: call{"hutch_save_snapshot", args{"box": "{box}", "name": "{new}"}},
			given: "box", wrong: []map[string]string{{"box": "no-such"}, {"new": "Bad Name"}}},
		{op: "list snapshots", v1: get("/v1/snapshots"), cli: overTunnel, mcp: call{to: "hutch_list_snapshots"}, given: "snapshot", reads: []string{"box", "environment", "size"}},
		{op: "get a snapshot", v1: get("/v1/snapshots/{snap}"), mcp: call{to: "hutch_list_snapshots"}, why: "the CLI reads one out of the list", given: "snapshot", reads: []string{"box", "environment", "size"}},
		{op: "delete a snapshot", v1: call{to: "DELETE /v1/snapshots/{snap}"}, cli: overTunnel, mcp: call{"hutch_remove_snapshot", args{"name": "{snap}"}}, given: "snapshot", wrong: []map[string]string{{"snap": "no-such"}}},

		{op: "list environments", v1: get("/v1/environments"), cli: overTunnel, mcp: call{to: "hutch_list_environments"}, given: "env", reads: []string{"slug", "name", "isolated", "config_version"}},
		{op: "get an environment", v1: get(env), cli: overTunnel, mcp: onEnv("hutch_get_environment", nil), given: "env", wrong: noEnv},
		{op: "create an environment", v1: post("/v1/environments", args{"slug": "{new}", "name": "{new}"}), cli: overTunnel, mcp: call{"hutch_create_environment", args{"slug": "{new}", "name": "{new}"}},
			wrong: []map[string]string{{"new": "app"}, {"new": "Bad Slug"}}},
		{op: "change an environment", v1: call{"PATCH " + env, args{"isolated": true}}, cli: overTunnel, mcp: onEnv("hutch_update_environment", args{"isolated": true}), given: "env", wrong: noEnv},
		{op: "set an environment's profile", v1: call{"PATCH " + env, args{"profile": "{profile}"}}, cli: overTunnel,
			mcp: onEnv("hutch_update_environment", args{"profile": "{profile}"}), given: "env", vars: map[string]string{"profile": "work"}, wrong: []map[string]string{{"profile": "no-such"}}},
		{op: "set an environment's GitHub account", v1: call{"PATCH " + env, args{"github": "{account}"}}, cli: overTunnel,
			mcp: onEnv("hutch_update_environment", args{"github": "{account}"}), given: "env", vars: map[string]string{"account": ""}, wrong: []map[string]string{{"account": "no-such"}}},
		{op: "delete an environment", v1: call{to: "DELETE " + env}, cli: overTunnel, mcp: onEnv("hutch_remove_environment", nil), given: "env", wrong: noEnv},
		{op: "replace an environment's repositories", v1: call{"PUT " + env + "/repos", args{"repos": []args{{"repo": "github.com/acme/app"}}}}, why: "the CLI adds and removes them one at a time",
			mcp: onEnv("hutch_update_environment_repos", args{"repos": []args{{"repo": "github.com/acme/app"}}}), given: "env", wrong: noEnv},
		{op: "add a repository", v1: post(env+"/repos", args{"repo": "github.com/acme/app"}), cli: overTunnel, mcp: onEnv("hutch_update_environment_repos", args{"add": args{"repo": "github.com/acme/app"}}), given: "env", wrong: noEnv},
		{op: "remove a repository", v1: call{to: "DELETE " + env + "/repos?path=no-such"}, cli: overTunnel, mcp: onEnv("hutch_update_environment_repos", args{"remove": "no-such"}), given: "env", fails: "no-such"},
		{op: "apply an environment's config", v1: post(env+"/apply-config", args{}), cli: overTunnel, mcp: onEnv("hutch_apply_environment_config", nil), given: "env", wrong: noEnv},
		{op: "list secret files", v1: get(env + "/secrets"), cli: overTunnel, mcp: onEnv("hutch_environment_secrets", args{"operation": "list"}), given: "env", wrong: noEnv},
		{op: "set a secret file", v1: post(env+"/secrets/file", args{"path": "{path}", "text": "A=1"}), cli: overTunnel, mcp: onEnv("hutch_environment_secrets", args{"operation": "set", "path": "{path}", "text": "A=1"}),
			given: "env", vars: map[string]string{"path": ".env"}, wrong: []map[string]string{{"path": "../x"}}, holds: ".env"},
		{op: "delete a secret file", v1: call{to: "DELETE " + env + "/secrets/file?path=kept"}, cli: overTunnel, mcp: onEnv("hutch_environment_secrets", args{"operation": "delete", "path": "kept"}), given: "env", wrong: noEnv},
		{op: "replace every secret file", v1: call{to: "PUT " + env + "/secrets"}, why: "the CLI and MCP set and delete them one at a time"},
		{op: "list the GitHub accounts of an environment", v1: get(env + "/github"), why: "it fills the console's picker"},
		{op: "list recipe files", v1: get(env + "/recipe"), cli: overTunnel, mcp: onEnv("hutch_recipe_files", args{"operation": "list"}), given: "env", wrong: noEnv},
		{op: "read a recipe file", v1: get(env + "/recipe/file?path=on-create.sh"), cli: overTunnel, mcp: onEnv("hutch_read_recipe_file", args{"path": "on-create.sh"}), given: "env", reads: []string{"text", "sha"}, wrong: noEnv},
		{op: "write a recipe file", v1: call{"PUT " + env + "/recipe/file", args{"path": "{path}", "text": "x = 1\n"}}, cli: overTunnel, mcp: onEnv("hutch_write_recipe_file", args{"path": "{path}", "text": "x = 1\n"}),
			given: "env", vars: map[string]string{"path": "verify.sh"}, wrong: []map[string]string{{"path": "../x"}}, holds: "verify.sh"},
		{op: "delete a recipe file", v1: call{to: "DELETE " + env + "/recipe/file?path=on-create.sh"}, cli: overTunnel, mcp: onEnv("hutch_recipe_files", args{"operation": "delete", "path": "on-create.sh"}), given: "env", wrong: noEnv},
		{op: "list recipe revisions", v1: get(env + "/recipe/revisions"), cli: overTunnel, mcp: onEnv("hutch_restore_recipe", nil), given: "env", wrong: noEnv},
		{op: "restore a recipe revision", v1: post(env+"/recipe/restore", args{"revision": "{revision}"}), cli: overTunnel, mcp: onEnv("hutch_restore_recipe", args{"revision": "{revision}"}),
			given: "env", vars: map[string]string{"revision": "#1"}, wrong: []map[string]string{{"revision": "#99"}}},
		{op: "import a recipe", v1: post(env+"/recipe/import", args{"template_box": true}), cli: overTunnel, mcp: onEnv("hutch_import_recipe", args{"template_box": true}), given: "env", wrong: noEnv},
		{op: "start a template box", v1: post(env+"/template-box", args{}), cli: overTunnel, mcp: onEnv("hutch_template", args{"operation": "box"}), given: "env", wrong: noEnv},
		{op: "build a template", v1: post(env+"/template-build", args{}), cli: overTunnel, mcp: onEnv("hutch_template", args{"operation": "build"}), given: "env", wrong: noEnv},
		{op: "publish a template", v1: post(env+"/template-publish", args{}), cli: overTunnel, mcp: onEnv("hutch_template", args{"operation": "publish"}), given: "env", wrong: noEnv},
		{op: "check a recipe builds", v1: post(env+"/doctor", args{}), cli: overTunnel, mcp: onEnv("hutch_template", args{"operation": "doctor"}), given: "env", wrong: noEnv},
		{op: "use a template version", v1: post(env+"/templates/{version}/use", args{}), cli: overTunnel, mcp: onEnv("hutch_use_template_version", args{"version": "{version}"}),
			given: "versions", vars: map[string]string{"version": "#1"}, wrong: []map[string]string{{"version": "#99"}}},
		{op: "remove a template version", v1: call{to: "DELETE " + env + "/templates/{version}"}, cli: overTunnel, mcp: onEnv("hutch_remove_template_version", args{"version": "{version}"}),
			given: "versions", vars: map[string]string{"version": "#1"}, wrong: []map[string]string{{"version": "#99"}, {"version": "#2"}}},

		{op: "list operations", v1: get("/v1/operations"), cli: overTunnel, mcp: call{to: "hutch_list_operations"}},
		{op: "read an operation", v1: get("/v1/operations/{op}"), cli: overTunnel, mcp: call{"hutch_get_operation", args{"id": "{op}"}}, given: "operation", reads: []string{"kind", "box", "state"}, wrong: []map[string]string{{"op": "no-such"}}},
		{op: "cancel an operation", v1: post("/v1/operations/{op}/cancel", nil), cli: overTunnel, mcp: call{"hutch_cancel_operation", args{"id": "{op}"}}, given: "operation", wrong: []map[string]string{{"op": "no-such"}}},
		{op: "give up a queued create", v1: post("/v1/operations/{op}/give-up", nil), cli: overTunnel, mcp: call{"hutch_cancel_operation", args{"id": "{op}", "give_up": true}},
			given: "operation", wrong: []map[string]string{{"op": "no-such"}}},
	}
}()

// notOnBoxes are the MCP tools that act on no box, environment, snapshot,
// template version or operation.
var notOnBoxes = []string{"hutch_wait", "hutch_list_machines", "hutch_drain_machine", "hutch_undrain_machine", "hutch_list_models",
	"hutch_list_providers", "hutch_list_profiles", "hutch_list_mcp_sign_ins", "hutch_list_mcp_servers"}

var onBoxes = regexp.MustCompile(`/v1/(boxes|environments|snapshots|templates|operations|run)($|/)`)

// routeOf is a row's "METHOD /v1/path" as the mux has it.
func routeOf(to string) string {
	to, _, _ = strings.Cut(to, "?")
	return strings.NewReplacer("{box}", "{id}", "{env}", "{id}", "{snap}", "{name}", "{op}", "{id}").Replace(to)
}

// Every operation in an interface is a row of the table, and a row says why
// wherever an interface lacks it: /v1 routes, the CLI's methods and MCP's tools.
func TestEveryOperationIsInTheTable(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	routes := registeredRoutes(t)
	routeTools := map[string]map[string]string{}
	for _, tool := range mcpserver.RouteTools() {
		routeTools[tool.Name] = tool.Routes
	}
	mux := s.apiRoutes()
	served := func(route string) string {
		method, path, ok := strings.Cut(route, " ")
		if !ok {
			return route
		}
		_, pattern := mux.Handler(httptest.NewRequest(method, pathName.ReplaceAllString(path, "1"), nil))
		return pattern
	}
	listed, tools, withTool, withCLI := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, row := range operations {
		of := slices.Clone(row.routes)
		if row.v1.to != "" {
			of = append(of, row.v1.to)
		}
		if tool := row.mcp.to; tool != "" {
			tools[tool] = true
			// A tool that is several routes covers each of them.
			if tool == "hutch_git" {
				for _, route := range routeTools[tool] {
					listed[served(route)], withTool[served(route)] = true, true
				}
			}
		}
		for _, route := range of {
			r := served(routeOf(route))
			if !routes[r] {
				t.Errorf("%s: %s isn't a route", row.op, r)
			}
			listed[r] = true
			if row.mcp.to != "" {
				withTool[r] = true
			}
			if row.cli.to != "" {
				withCLI[r] = true
			}
		}
		if (row.v1.to == "" || row.cli.to == "" || row.mcp.to == "") && row.why == "" {
			t.Errorf("%s: an interface is missing, with no why", row.op)
		}
	}
	for route := range routes {
		if onBoxes.MatchString(route) && !listed[route] {
			t.Errorf("%s is new: add its operation to the table, with the CLI's and MCP's way or why there is none", route)
		}
	}
	list, _ := mcpserver.New(nil, "").HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var reply struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if err := json.Unmarshal(list, &reply); err != nil {
		t.Fatal(err)
	}
	for _, tool := range reply.Result.Tools {
		if !tools[tool.Name] && !slices.Contains(notOnBoxes, tool.Name) {
			t.Errorf("the tool %s isn't in the table", tool.Name)
		}
		delete(tools, tool.Name)
	}
	for tool := range tools {
		t.Errorf("the table names the tool %s, which there isn't", tool)
	}

	// The routes without a tool are the ones docs/api-and-mcp.md lists, with why.
	docs, err := os.ReadFile("../../docs/api-and-mcp.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(docs), "### Routes without a tool")
	if !found {
		t.Fatal("docs/api-and-mcp.md has no list of routes without a tool")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	left := map[string]bool{}
	for _, row := range regexp.MustCompile(`(?m)^\| (`+"`"+`.*?) \| (.*) \|$`).FindAllStringSubmatch(section, -1) {
		for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(row[1], -1) {
			left[m[1]] = strings.TrimSpace(row[2]) != ""
		}
	}
	for route := range routes {
		if onBoxes.MatchString(route) && !withTool[route] && !left[route] {
			t.Errorf("%s has no tool: add it to \"Routes without a tool\" in docs/api-and-mcp.md with why", route)
		}
		if withTool[route] && left[route] {
			t.Errorf("%s has a tool and is listed as having none", route)
		}
	}
	for route := range left {
		if !routes[route] {
			t.Errorf("docs/api-and-mcp.md lists %s, which isn't a route", route)
		}
	}
}

type parity struct {
	*repoVM
	t *testing.T
}

// send makes c as an interface does, answering what it got and the refusal, if any.
func (p parity) send(iface string, c call) (answer any, refused string) {
	p.t.Helper()
	switch {
	case iface == "mcp":
		out, failed := p.mcpCall(p.token, c.to, c.with)
		if id, ok := out["operation"].(string); ok && failed == "" {
			op, _, err := p.s.findOp(id)
			if err != nil {
				p.t.Fatal(err)
			}
			<-op.done
			if _, err := op.outcome(); err != nil {
				return nil, err.Error()
			}
		}
		// A refused delete answers with its plan.
		var plan api.DeletePlan
		if json.Unmarshal([]byte(failed), &plan) == nil && plan.Goes != nil {
			failed = plan.Error()
		}
		return out, failed
	case strings.Contains(c.to, " "):
		method, path, _ := strings.Cut(c.to, " ")
		var body io.Reader
		if c.with != nil {
			body = strings.NewReader(string(mustJSON(c.with)))
		}
		client, url := http.DefaultClient, p.url
		if iface == "cli" {
			client, url = p.tunnel(), "http://localhost"
		}
		r, err := http.NewRequestWithContext(p.t.Context(), method, url+path, body)
		if err != nil {
			p.t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+p.token)
		resp, err := client.Do(r)
		if err != nil {
			p.t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			p.t.Fatal(err)
		}
		if json.Unmarshal(raw, &answer) != nil {
			answer = string(raw)
		}
		if resp.StatusCode < 300 {
			return answer, ""
		}
		object, _ := answer.(map[string]any)
		if said, ok := object["error"].(string); ok && said != "" {
			return nil, said
		}
		return nil, strings.TrimSpace(string(raw))
	default:
		var res any
		var err error
		if stream := p.s.apiStreams()[c.to]; stream != nil && p.s.apiMux()[c.to] == nil {
			client, server := net.Pipe()
			defer client.Close()
			go func() { _, _ = io.Copy(io.Discard, client) }()
			err = stream(p.t.Context(), mustJSON(c.with), server)
		} else {
			res, err = p.s.apiMux()[c.to](p.t.Context(), mustJSON(c.with), nil)
		}
		if err != nil {
			return nil, err.Error()
		}
		if raw, ok := res.(json.RawMessage); ok {
			res = raw
		}
		_ = json.Unmarshal(mustJSON(res), &answer)
		return answer, ""
	}
}

// tunnel is the CLI's /v1 client, over its connection to the lead.
func (p parity) tunnel() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() { _ = p.s.v1Stream(context.WithoutCancel(ctx), nil, server) }()
		var ready rpc.Frame
		return client, wire.ReadMax(client, &ready, wire.MaxRPCFrame)
	}}}
}

// filled is c with vars in place of its {names}; a value "#n" is the number n.
func filled(c call, vars map[string]string) call {
	replace := func(s string) string {
		for k, v := range vars {
			s = strings.ReplaceAll(s, "{"+k+"}", v)
		}
		return s
	}
	// A path takes a number as it is.
	c.to = strings.ReplaceAll(replace(c.to), "#", "")
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case string:
			s := replace(v)
			if n, ok := strings.CutPrefix(s, "#"); ok {
				i, _ := strconv.Atoi(n)
				return i
			}
			return s
		case args:
			out := args{}
			for k, x := range v {
				if x = walk(x); x != "" {
					out[k] = x
				}
			}
			return out
		}
		return v
	}
	if c.with != nil {
		c.with = walk(c.with).(args)
	}
	return c
}

// give makes what row's request is about, the same for each interface, and
// returns the vars that name it.
func (p parity) give(row opRow, tag string) map[string]string {
	p.t.Helper()
	// None of them can be part of an id, which is hex.
	vars := map[string]string{"box": "box-" + tag + "x", "env": "env-" + tag + "x", "snap": "snap-" + tag + "x", "new": "new-" + tag + "x"}
	maps.Copy(vars, row.vars)
	box := func() {
		p.call(http.MethodPost, "/v1/boxes", args{"id": vars["box"], "environment": "app"}, http.StatusCreated)
	}
	switch row.given {
	case "box":
		box()
	case "asleep":
		box()
		p.call(http.MethodPost, "/v1/boxes/"+vars["box"]+"/sleep", nil, http.StatusOK)
	case "terminal":
		box()
		p.call(http.MethodPost, "/v1/boxes/"+vars["box"]+"/threads", args{"agent": "claude"}, http.StatusCreated)
	case "snapshot":
		box()
		p.call(http.MethodPost, "/v1/snapshots", args{"box": vars["box"], "name": vars["snap"]}, http.StatusCreated)
	case "env", "versions":
		p.call(http.MethodPost, "/v1/environments", args{"slug": vars["env"], "name": vars["env"], "recipe": args{"on-create.sh": "true\n"}}, http.StatusCreated)
		p.call(http.MethodPost, "/v1/environments/"+vars["env"]+"/secrets/file", args{"path": "kept", "text": "1"}, http.StatusOK)
		if row.given == "versions" {
			p.template(vars["env"], args{})
			p.template(vars["env"], args{})
		}
	case "run":
		box()
		vars["run"] = "run_" + vars["box"]
		if err := p.s.store.addRun(api.Run{ID: vars["run"], Box: vars["box"], Conversation: vars["run"], State: api.RunDone, Started: time.Now(), Prompt: "hi"}); err != nil {
			p.t.Fatal(err)
		}
	case "command":
		box()
		var started struct{ ID string }
		if err := json.Unmarshal(p.call(http.MethodPost, "/v1/boxes/"+vars["box"]+"/exec", args{"argv": []string{"true"}, "detach": true}, http.StatusAccepted), &started); err != nil {
			p.t.Fatal(err)
		}
		vars["cid"] = started.ID
		for {
			var c api.Command
			if err := json.Unmarshal(p.call(http.MethodGet, "/v1/boxes/"+vars["box"]+"/commands/"+started.ID, nil, http.StatusOK), &c); err != nil {
				p.t.Fatal(err)
			}
			if c.Status != api.CommandRunning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	case "operation":
		box()
		op, err := p.s.startOp(api.OpResize, vars["box"], func(ctx context.Context, _ *rpc.Out) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if err != nil {
			p.t.Fatal(err)
		}
		p.t.Cleanup(op.cancel)
		vars["op"] = op.info.ID
	}
	return vars
}

var (
	volatile = regexp.MustCompile(`\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)|\b(env|op|c|b)[-_][0-9a-f]{8,}\b|\b[0-9a-f]{12,}\b`)
	forkName = regexp.MustCompile(`-fork-[0-9a-f]{4}`)
)

// names lists what there is, by name.
func (p parity) names() (boxes, environments []string) {
	p.t.Helper()
	all, err := p.s.store.boxes()
	if err != nil {
		p.t.Fatal(err)
	}
	for _, b := range all {
		boxes = append(boxes, b.ID)
	}
	envs, err := p.s.store.environments()
	if err != nil {
		p.t.Fatal(err)
	}
	for _, id := range envs {
		e, err := p.s.lookupEnvironment(id)
		if err != nil {
			p.t.Fatal(err)
		}
		environments = append(environments, e.Slug)
	}
	return boxes, environments
}

// left is what there is of an interface's own subjects and of what its request
// made, with its names taken out, and the names of the boxes it made.
func (p parity) left(vars map[string]string, boxes, environments []string) (string, []string) {
	p.t.Helper()
	nowBoxes, nowEnvironments := p.names()
	var made []string
	var out []string
	replace := strings.NewReplacer(vars["box"], "*box", vars["env"], "*env", vars["snap"], "*snap", vars["new"], "*new")
	for _, id := range nowBoxes {
		fresh := !slices.Contains(boxes, id)
		if !fresh && id != vars["box"] && id != vars["snap"] {
			continue
		}
		b, err := p.s.store.box(id)
		if err != nil {
			p.t.Fatal(err)
		}
		// The machine's default template is built by whichever box first needs it.
		if b.Kind == api.BoxDefault {
			continue
		}
		creds, err := p.s.store.boxCredentials(id)
		if err != nil {
			p.t.Fatal(err)
		}
		egress, domains, inbound := p.s.store.boxNetwork(id)
		p.mu.Lock()
		worker := []any{p.idles[id], p.egress[id], p.started[id], p.wrote[id]}
		p.mu.Unlock()
		b.Rev, b.Generation, b.Uploaded = 0, 0, 0
		record := string(mustJSON(args{"box": b, "logins": creds, "egress": egress, "domains": domains, "inbound": inbound, "machine": worker}))
		record = replace.Replace(record)
		if fresh && id != vars["new"] {
			made = append(made, strings.ReplaceAll(id, vars["box"], "*"))
			record = strings.ReplaceAll(record, replace.Replace(id), "new")
		}
		out = append(out, record)
	}
	for _, slug := range nowEnvironments {
		if slug != vars["env"] && slices.Contains(environments, slug) {
			continue
		}
		record := ""
		for _, path := range []string{"", "/recipe", "/secrets"} {
			record += string(p.call(http.MethodGet, "/v1/environments/"+slug+path, nil, http.StatusOK))
		}
		out = append(out, replace.Replace(record))
	}
	slices.Sort(out)
	whole := volatile.ReplaceAllString(strings.Join(out, "\n"), "~")
	return forkName.ReplaceAllString(whole, "-fork-~"), made
}

// find is the object in answer that names subject, else answer's own object.
func find(answer any, subject string) map[string]any {
	switch a := answer.(type) {
	case map[string]any:
		if a["id"] == subject || a["name"] == subject || a["slug"] == subject {
			return a
		}
		for _, k := range slices.Sorted(maps.Keys(a)) {
			if got := find(a[k], subject); got != nil {
				return got
			}
		}
	case []any:
		for _, one := range a {
			if got := find(one, subject); got != nil {
				return got
			}
		}
	}
	return nil
}

// Each operation leaves the same, and refuses the same wrong request with the
// same words, over /v1, the CLI's call and MCP.
func TestEveryInterfaceDoesTheSame(t *testing.T) {
	v := newRepoVM(t, "app")
	v.environment("app", map[string]string{".": "app"})
	v.template("app", args{})
	if _, _, err := v.s.store.putConfig("user", 0, "[limits]\nawake_boxes = 1000\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.s.createProfile(t.Context(), api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.s.ops.running.Wait)

	for n, row := range operations {
		// Without a subject or anything to refuse, the row only says where it is.
		if row.given == "" && row.vars == nil && row.wrong == nil && row.name == "" && row.why != "" {
			continue
		}
		t.Run(row.op, func(t *testing.T) {
			p := parity{repoVM: v, t: t}
			defer func(outer *testing.T) { v.t = outer }(v.t)
			v.t = t
			// The fake machine has room for a row's boxes, not for every row's.
			before, _ := p.names()
			t.Cleanup(func() {
				now, _ := p.names()
				for _, id := range now {
					if !slices.Contains(before, id) {
						if err := v.s.removeBox(context.Background(), id); err != nil {
							t.Error(err)
						}
						// A later box may be given the same name.
						v.mu.Lock()
						delete(v.wrote, id)
						delete(v.started, id)
						v.mu.Unlock()
					}
				}
			})
			type got struct{ left, refused, answer string }
			var first got
			var from string
			wrong := map[int]string{}
			for _, iface := range []struct {
				name, tag string
				c         call
			}{{"v1", "v", row.v1}, {"cli", "c", row.cli}, {"mcp", "m", row.mcp}} {
				c := iface.c
				if c.to == "" {
					continue
				}
				if c.to == overTunnel.to {
					c = row.v1
				}
				vars := p.give(row, iface.tag+strconv.Itoa(n))
				normal := strings.NewReplacer(vars["box"], "*box", vars["env"], "*env", vars["snap"], "*snap", vars["new"], "*new")
				for i, bad := range row.wrong {
					with := maps.Clone(vars)
					maps.Copy(with, bad)
					_, refused := p.send(iface.name, filled(c, with))
					refused = volatile.ReplaceAllString(normal.Replace(refused), "~")
					if refused == "" {
						t.Errorf("%s took the wrong request %v", iface.name, bad)
					} else if was, ok := wrong[i]; !ok {
						wrong[i] = refused
					} else if was != refused {
						t.Errorf("%v is refused\n  by %s with %q\n  by %s with %q", bad, from, was, iface.name, refused)
					}
				}
				if strings.Contains(row.why, "only the refusals") {
					if from == "" {
						from = iface.name
					}
					continue
				}
				boxes, environments := p.names()
				answer, refused := p.send(iface.name, filled(c, vars))
				switch {
				case row.fails == "" && refused != "":
					// Some requests can't be served by the fake machine; they're
					// still refused alike.
				case row.fails != "" && !strings.Contains(refused, row.fails):
					t.Errorf("%s: %q, want a refusal with %q", iface.name, refused, row.fails)
				}
				if said := string(mustJSON(answer)); strings.Contains(said, `"creating":`) {
					t.Errorf("%s: the answer says the box is still being made: %s", iface.name, said)
				}
				this := got{refused: volatile.ReplaceAllString(normal.Replace(refused), "~")}
				var made []string
				this.left, made = p.left(vars, boxes, environments)
				for _, name := range made {
					if row.name != "" && !regexp.MustCompile(row.name).MatchString(name) {
						t.Errorf("%s: a new box is called %q, want %s", iface.name, name, row.name)
					}
				}
				if row.name != "" && len(made) == 0 {
					t.Errorf("%s: made no box: %s", iface.name, refused)
				}
				if row.holds != "" && !strings.Contains(this.left, row.holds) {
					t.Errorf("%s: what is left has no %s: %s %s", iface.name, row.holds, this.left, refused)
				}
				if row.reads != nil && refused == "" {
					object := find(answer, vars["box"])
					for _, subject := range []string{vars["snap"], vars["env"]} {
						if object == nil {
							object = find(answer, subject)
						}
					}
					if object == nil {
						object, _ = answer.(map[string]any)
					}
					var fields []any
					for _, field := range row.reads {
						fields = append(fields, object[field])
					}
					this.answer = volatile.ReplaceAllString(normal.Replace(string(mustJSON(fields))), "~")
				}
				if from == "" {
					first, from = this, iface.name
					continue
				}
				if this.refused != first.refused {
					t.Errorf("the same request\n  over %s: %q\n  over %s: %q", from, first.refused, iface.name, this.refused)
				}
				if this.left != first.left {
					t.Errorf("what is left differs\n over %s:\n%s\n over %s:\n%s", from, first.left, iface.name, this.left)
				}
				if this.answer != first.answer {
					t.Errorf("the answers differ: %s %s, %s %s", from, first.answer, iface.name, this.answer)
				}
			}
		})
	}
}

// console is, for each route that takes a body, where the console declares what
// it sends there and which of the route's fields it leaves out. A declaration is
// a file of web/src and what leads to the braces that list the fields. Without
// one, the console builds the body with no type, or doesn't send it.
var console = map[string][2]string{
	"post /v1/boxes":                                     {"lib/api.ts|interface CreateBoxRequest", "disk_bytes dry_run"},
	"post /v1/boxes/{id}/fork":                           {"lib/api.ts|forkBox(|body:", "egress domains credentials"},
	"patch /v1/boxes/{id}":                               {"lib/api.ts|patchBox(|body:", ""},
	"patch /v1/boxes/{id}/network":                       {"lib/api.ts|patchNetwork(|body:", ""},
	"post /v1/boxes/{id}/repos":                          {"lib/api.ts|addBoxRepo(|body:", ""},
	"post /v1/boxes/{id}/exec":                           {"lib/api.ts|interface ExecBody", "argv stdin detach"},
	"post /v1/boxes/{id}/desktop":                        {},
	"post /v1/boxes/{id}/threads":                        {"lib/api.ts|createThread(|body:", "autonomy box environment files model profile provider reasoning_effort resume"},
	"post /v1/boxes/{id}/run":                            {"lib/api.ts|startRun(|body:", "stream detach"},
	"patch /v1/boxes/{id}/threads/{n}":                   {"lib/api.ts|renameThread(|JSON.stringify(", ""},
	"put /v1/boxes/{id}/profile":                         {"lib/api.ts|setBoxProfile(|JSON.stringify(", ""},
	"post /v1/boxes/{id}/ports/{port}/shares":            {"lib/api.ts|createShare(|JSON.stringify(", ""},
	"post /v1/boxes/{id}/resize":                         {"components/BoxOps.tsx|onSubmit: (body:", ""},
	"post /v1/boxes/{id}/move":                           {"components/BoxOps.tsx|onSubmit: (body:|onSubmit: (body:", ""},
	"post /v1/boxes/{id}/git/apply":                      {"lib/api.ts|gitApply(|body:", ""},
	"post /v1/boxes/{id}/git/{op}":                       {"lib/api.ts|interface GitActionBody", ""},
	"post /v1/boxes/{id}/git/worktrees":                  {"lib/api.ts|addGitWorktree(|body:", ""},
	"post /v1/boxes/{id}/git/worktrees/remove":           {"lib/api.ts|removeGitWorktree(|body:", ""},
	"post /v1/boxes/{id}/workspace/mkdir":                {"lib/api.ts|mkdirWorkspace(|JSON.stringify(", "from to"},
	"post /v1/boxes/{id}/workspace/rename":               {"lib/api.ts|renameWorkspace(|JSON.stringify(", "path"},
	"put /v1/boxes/{id}/workspace/file":                  {"lib/api.ts|writeWorkspaceFile(|body:", ""},
	"post /v1/run":                                       {"lib/api.ts|runOnce(body:", "archive argv credentials dir disk_bytes domains egress env files from github keep mem_mib profile timeout vcpus worker"},
	"post /v1/snapshots":                                 {"lib/api.ts|saveSnapshot(|JSON.stringify(", ""},
	"post /v1/environments":                              {"lib/api.ts|interface CreateEnvironment", ""},
	"patch /v1/environments/{id}":                        {"lib/api.ts|updateEnvironment(|body:", ""},
	"post /v1/environments/{id}/repos":                   {"lib/api.ts|interface EnvironmentRepo ", ""},
	"post /v1/environments/{id}/secrets/file":            {"lib/api.ts|upsertEnvironmentSecret(|...body }:", ""},
	"post /v1/environments/{id}/apply-config":            {"lib/api.ts|applyEnvironmentConfig(|JSON.stringify(boxes ?", ""},
	"post /v1/environments/{id}/recipe/import":           {"lib/api.ts|type RecipeImportSource =;lib/api.ts|type RecipeImportSource =|;lib/api.ts|importRecipe(|opts:", "contents"},
	"put /v1/environments/{id}/recipe/file":              {"lib/api.ts|saveEnvironmentRecipeFile(|body:", ""},
	"post /v1/environments/{id}/recipe/restore":          {"lib/api.ts|restoreRecipe(|JSON.stringify(", ""},
	"put /v1/environments/{id}/repos":                    {"lib/api.ts|setEnvironmentRepos(|JSON.stringify(", ""},
	"post /v1/environments/{id}/templates/{version}/use": {"lib/api.ts|useTemplateVersion(|JSON.stringify(", ""},
	"post /v1/boxes/batch":                               {},
	"post /v1/boxes/{id}/pr":                             {},
	"post /v1/boxes/{id}/threads/{n}/send":               {},
	"put /v1/boxes/{id}/files":                           {},
	"put /v1/environments/{id}/secrets":                  {},
	"post /v1/environments/{id}/doctor":                  {},
	"post /v1/environments/{id}/template-box":            {},
	"post /v1/environments/{id}/template-build":          {},
	"post /v1/environments/{id}/template-publish":        {},
}

var (
	tsComment = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
	tsNested  = regexp.MustCompile(`\{[^{}]*\}|<[^<>]*>|\([^()]*\)`)
	tsField   = regexp.MustCompile(`(?:^|[;,\n])\s*(\w+)\??\s*(?:[:;,\n]|$)`)
)

// tsFields are the names in the braces that source leads to.
func tsFields(t *testing.T, source string) (fields []string) {
	t.Helper()
	file, markers, _ := strings.Cut(source, "|")
	raw, err := os.ReadFile("../../web/src/" + file)
	if err != nil {
		t.Fatal(err)
	}
	rest := tsComment.ReplaceAllString(string(raw), "")
	for marker := range strings.SplitSeq(markers, "|") {
		i := strings.Index(rest, marker)
		if i < 0 {
			t.Fatalf("%s has no %q: say where the console declares this body now", file, marker)
		}
		rest = rest[i+len(marker):]
		// An empty marker steps past the braces just found.
		if marker == "" {
			rest = rest[strings.Index(rest, "}")+1:]
		}
	}
	start := strings.Index(rest, "{")
	for depth, i := 0, start; ; i++ {
		switch rest[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				inner := rest[start+1 : i]
				for tsNested.MatchString(inner) {
					inner = tsNested.ReplaceAllString(inner, "")
				}
				// One field to a part, so that two on a line are both seen.
				for _, part := range strings.FieldsFunc(inner, func(r rune) bool { return r == ';' || r == ',' || r == '\n' }) {
					if m := tsField.FindStringSubmatch(part); m != nil {
						fields = append(fields, m[1])
					}
				}
				return fields
			}
		}
	}
}

// What the console sends is what /v1 takes: a field renamed or missing on
// either side fails here.
func TestConsoleSendsWhatV1Takes(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	type schema struct {
		Ref        string `json:"$ref"`
		Properties map[string]any
	}
	var spec struct {
		Paths map[string]map[string]struct {
			RequestBody struct {
				Content map[string]struct{ Schema schema }
			}
		}
		Components struct{ Schemas map[string]schema }
	}
	w := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/v1/openapi.json", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for path, methods := range spec.Paths {
		for method, op := range methods {
			body := op.RequestBody.Content["application/json"].Schema
			if body.Ref != "" {
				body = spec.Components.Schemas[body.Ref[strings.LastIndex(body.Ref, "/")+1:]]
			}
			route := method + " " + path
			if body.Properties == nil || !onBoxes.MatchString(path) {
				continue
			}
			declared, ok := console[route]
			if !ok {
				t.Errorf("%s takes a body: say in console where it's declared", route)
				continue
			}
			seen++
			if declared[0] == "" {
				continue
			}
			takes := body.Properties
			var sent []string
			for source := range strings.SplitSeq(declared[0], ";") {
				sent = append(sent, tsFields(t, source)...)
			}
			for _, field := range sent {
				// The route has the environment in its path, not in the body.
				if _, ok := takes[field]; !ok && !(field == "environment" && strings.Contains(path, "/environments/")) {
					t.Errorf("%s: the console sends %q, which it doesn't take", route, field)
				}
			}
			unsent := strings.Fields(declared[1])
			for field := range takes {
				if !slices.Contains(sent, field) && !slices.Contains(unsent, field) {
					t.Errorf("%s takes %q, which the console doesn't declare", route, field)
				}
			}
			for _, field := range unsent {
				if _, ok := takes[field]; !ok || slices.Contains(sent, field) {
					t.Errorf("%s: %q is listed as not sent, and is sent or isn't taken", route, field)
				}
			}
		}
	}
	if seen != len(console) {
		t.Errorf("the spec has %d of the %d routes the console is checked on", seen, len(console))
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
