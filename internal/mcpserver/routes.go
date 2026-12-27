package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
)

// RouteTool is a tool that calls a /v1 route, which does the checks and the work.
type RouteTool struct {
	Name, Description string
	// Routes are its calls, each "METHOD /v1/path" with arguments as {names}. With
	// more than one and no pick, the operation argument names the one.
	Routes     map[string]string
	properties map[string]any
	pick       func(args map[string]any) string
}

func prop(kind string, description ...string) map[string]any {
	p := map[string]any{"type": kind}
	if len(description) > 0 {
		p["description"] = description[0]
	}
	return p
}

var (
	str     = prop("string")
	integer = prop("integer")
	boolean = prop("boolean")
	strList = map[string]any{"type": "array", "items": str}
	envRef  = prop("string", "Environment slug, ID or repository.")
)

// RouteTools are the tools that are /v1 routes.
func RouteTools() []RouteTool {
	const git = "/v1/boxes/{box}/git/"
	gitRoutes := map[string]string{
		"status": "GET " + git + "status", "diff": "GET " + git + "diff", "log": "GET " + git + "log",
		"show": "GET " + git + "commits/{commit}", "branches": "GET " + git + "branches", "pr": "GET " + git + "pr",
		"stashes": "GET " + git + "stashes", "stash-show": "GET " + git + "stashes/{index}",
		"worktrees": "GET " + git + "worktrees", "worktree-add": "POST " + git + "worktrees",
		"worktree-remove": "POST " + git + "worktrees/remove", "open-pr": "POST /v1/boxes/{box}/pr",
	}
	for _, op := range strings.Fields("fetch pull push stage unstage discard resolve commit amend undo-commit cherry-pick revert update continue abort branch switch checkout-remote delete-branch rename-branch stash stash-pop stash-apply stash-drop") {
		gitRoutes[op] = "POST " + git + op
	}
	const env = "/v1/environments/{environment}"
	const thread = "/v1/boxes/{box}/threads"
	return []RouteTool{
		{
			Name:        "hutch_update_environment",
			Description: "Change an environment's settings; only the fields passed change. Requires admin scope.",
			Routes:      map[string]string{"": "PATCH " + env},
			properties: map[string]any{"environment": envRef, "name": str, "slug": str, "isolated": boolean,
				"profile": prop("string", "Credential profile; empty for the default."), "github": prop("string", "GitHub account; empty for none.")},
		},
		{
			Name:        "hutch_remove_environment",
			Description: "Remove an environment, its templates and recipe. Refused while it has boxes or snapshots, and without force when recipe changes would be lost. Use dry_run to see what deletion takes with it. Requires admin scope.",
			Routes:      map[string]string{"": "DELETE " + env},
			properties:  map[string]any{"environment": envRef, "dry_run": deleteDryRun, "force": boolean},
		},
		{
			Name:        "hutch_environment_secrets",
			Description: "An environment's secret files: list their paths, set one (text or data_base64) or delete one. Contents are never returned. Requires admin scope.",
			Routes:      map[string]string{"list": "GET " + env + "/secrets", "set": "POST " + env + "/secrets/file", "delete": "DELETE " + env + "/secrets/file"},
			properties: map[string]any{"environment": envRef, "path": prop("string", "Path under /workspace."),
				"text": str, "data_base64": str, "mode": prop("integer", "Permission bits; default 0600 (384).")},
		},
		{
			Name:        "hutch_recipe_files",
			Description: "List an environment's recipe files, or delete one. Requires admin scope.",
			Routes:      map[string]string{"list": "GET " + env + "/recipe", "delete": "DELETE " + env + "/recipe/file"},
			properties:  map[string]any{"environment": envRef, "path": str},
		},
		{
			Name: "hutch_template",
			Description: "Work on an environment's template: box opens its template box, build builds the recipe in it, publish makes it the version new boxes start from, doctor checks the recipe builds. " +
				"Returns an operation; follow it with hutch_get_operation. doctor requires admin scope.",
			Routes: map[string]string{"box": "POST " + env + "/template-box", "build": "POST " + env + "/template-build",
				"publish": "POST " + env + "/template-publish", "doctor": "POST " + env + "/doctor"},
			properties: map[string]any{"environment": envRef, "ref": str, "refs": map[string]any{"type": "object", "additionalProperties": str, "description": "Ref by repository path."},
				"vcpus": integer, "mem_mib": integer, "disk_gb": integer, "image": str, "twice": prop("boolean", "doctor: build twice and compare.")},
		},
		{
			Name:        "hutch_resize_box",
			Description: "Change a box's size. Returns an operation.",
			Routes:      map[string]string{"": "POST /v1/boxes/{box}/resize"},
			properties:  map[string]any{"box": str, "vcpus": integer, "mem_mib": integer, "disk_bytes": prop("integer", "Disks only grow.")},
		},
		{
			Name:        "hutch_move_box",
			Description: "Move a box to another machine. Returns an operation.",
			Routes:      map[string]string{"": "POST /v1/boxes/{box}/move"},
			properties:  map[string]any{"box": str, "to": prop("string", "Machine name; omit to let Hutch choose.")},
		},
		{
			Name:        "hutch_box_network",
			Description: "Read a box's network limits, or change those passed. Loosening them needs admin scope.",
			Routes:      map[string]string{"get": "GET /v1/boxes/{box}/network", "set": "PATCH /v1/boxes/{box}/network"},
			properties: map[string]any{"box": str, "egress": map[string]any{"type": "string", "enum": []string{"open", "allowlist", "deny"}},
				"domains": strList, "inbound": prop("string", "Port previews: proxy or locked.")},
			pick: func(args map[string]any) string {
				if args["egress"] != nil || args["domains"] != nil || args["inbound"] != nil {
					return "set"
				}
				return "get"
			},
		},
		{
			Name:        "hutch_box_ports",
			Description: "A box's status, with its listening ports; with port, a preview link to it.",
			Routes:      map[string]string{"status": "GET /v1/boxes/{box}/status", "link": "GET /v1/boxes/{box}/ports/{port}/link"},
			properties:  map[string]any{"box": str, "port": integer},
			pick: func(args map[string]any) string {
				if args["port"] != nil {
					return "link"
				}
				return "status"
			},
		},
		{
			Name:        "hutch_terminal",
			Description: "A box's terminals (threads): list, start an agent or cmd, send a message to an agent, resume an exited one, rename or close.",
			Routes: map[string]string{"list": "GET " + thread, "start": "POST " + thread, "send": "POST " + thread + "/{thread}/send",
				"resume": "POST " + thread + "/{thread}/resume", "rename": "PATCH " + thread + "/{thread}", "close": "DELETE " + thread + "/{thread}"},
			properties: map[string]any{"box": str, "thread": prop("integer", "Terminal number."), "agent": str, "cmd": str, "prompt": str,
				"model": str, "provider": str, "autonomy": str, "dir": str, "message": str, "title": str},
		},
		{
			Name: "hutch_git",
			Description: "Git in a box, and its pull request. Reads: status, diff, log, show, branches, stashes, stash-show, worktrees, pr. " +
				"The rest change the checkout or push, and require exec scope; push is never forced. open-pr pushes the branch and opens a pull request.",
			Routes: gitRoutes,
			properties: map[string]any{"box": str,
				"repo": prop("string", "Repository folder under /workspace."), "worktree": prop("string", "Worktree folder under /workspace."),
				"paths": strList, "all": prop("boolean", "Every path, instead of paths."), "path": prop("string", "One file, or the worktree to remove."),
				"mode": prop("string", "diff: unstaged (default), staged, untracked or all; all takes no path, the others need one."),
				"ref":  str, "limit": integer, "skip": integer, "index": prop("integer", "Stash number."),
				"message": str, "branch": str, "to": prop("string", "rename-branch: new name."), "commit": prop("string", "Commit hash."),
				"strategy": prop("string", "update: merge or rebase."), "side": prop("string", "resolve: ours or theirs."), "force": boolean,
				"create": boolean, "from": str, "base": str, "title": str, "body": str, "draft": boolean},
		},
		{
			Name:        "hutch_cancel_operation",
			Description: "Cancel a running operation. With give_up, only one still waiting for room to create its box.",
			Routes:      map[string]string{"cancel": "POST /v1/operations/{id}/cancel", "give_up": "POST /v1/operations/{id}/give-up"},
			properties:  map[string]any{"id": str, "give_up": boolean},
			pick: func(args map[string]any) string {
				give := args["give_up"] == true
				delete(args, "give_up")
				if give {
					return "give_up"
				}
				return "cancel"
			},
		},
	}
}

// byOperation is whether the operation argument names t's route.
func (t RouteTool) byOperation() bool { return t.pick == nil && len(t.Routes) > 1 }

func (t RouteTool) definition() toolDefinition {
	properties := maps.Clone(t.properties)
	// Every {name} of every route has to be given.
	var required []string
	for i, route := range slices.Sorted(maps.Values(t.Routes)) {
		names := pathArgs(route)
		if i == 0 {
			required = names
		}
		required = slices.DeleteFunc(required, func(n string) bool { return !slices.Contains(names, n) })
	}
	if t.byOperation() {
		properties["operation"] = map[string]any{"type": "string", "enum": slices.Sorted(maps.Keys(t.Routes))}
		required = append(required, "operation")
	}
	return toolDefinition{Name: t.Name, Description: t.Description, InputSchema: map[string]any{
		"type": "object", "properties": properties, "required": required, "additionalProperties": false,
	}}
}

func pathArgs(route string) []string {
	var names []string
	for _, part := range strings.Split(route, "/") {
		if strings.HasPrefix(part, "{") {
			names = append(names, strings.Trim(part, "{}"))
		}
	}
	return names
}

// request is the HTTP request args ask of t.
func (t RouteTool) request(raw json.RawMessage) (method, target string, body []byte, err error) {
	var args map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&args); err != nil {
		return "", "", nil, err
	}
	known := slices.Collect(maps.Keys(t.properties))
	if t.byOperation() {
		known = append(known, "operation")
	}
	slices.Sort(known)
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if !slices.Contains(known, name) {
			return "", "", nil, api.UnknownField("", name, known)
		}
	}
	op := ""
	if t.byOperation() {
		op, _ = args["operation"].(string)
		delete(args, "operation")
		if t.Routes[op] == "" {
			return "", "", nil, fmt.Errorf("operation is one of %s", strings.Join(slices.Sorted(maps.Keys(t.Routes)), ", "))
		}
	}
	if t.pick != nil {
		op = t.pick(args)
	}
	method, path, _ := strings.Cut(t.Routes[op], " ")
	for _, name := range pathArgs(path) {
		value := fmt.Sprint(args[name])
		if args[name] == nil || value == "" {
			return "", "", nil, errors.New(name + " is required")
		}
		delete(args, name)
		path = strings.Replace(path, "{"+name+"}", url.PathEscape(value), 1)
	}
	query := url.Values{}
	for name, key := range map[string]string{"repo": "repo", "worktree": "wt"} {
		if v, ok := args[name]; ok {
			query.Set(key, fmt.Sprint(v))
			delete(args, name)
		}
	}
	if method == "GET" || method == "DELETE" {
		for name, v := range args {
			query.Set(name, fmt.Sprint(v))
		}
	} else if body, err = json.Marshal(args); err != nil {
		return "", "", nil, err
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return method, path, body, nil
}

func (s *Server) toolRoute(ctx context.Context, t RouteTool, raw json.RawMessage) (*toolCallResult, *rpcError) {
	method, target, body, err := t.request(raw)
	if err != nil {
		return nil, invalidParams("invalid tool arguments: " + err.Error())
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	status, reply, err := s.backend.Route(ctx, method, target, body)
	if err != nil {
		return toolErrorResult(err), nil
	}
	var v any
	_ = json.Unmarshal(reply, &v)
	object, isObject := v.(map[string]any)
	if status >= 300 {
		if object["lost"] != nil {
			return toolJSONResult(json.RawMessage(reply), object, true), nil
		}
		if msg, ok := object["error"].(string); ok {
			return toolErrorResult(errors.New(msg)), nil
		}
		return toolErrorResult(fmt.Errorf("%s: status %d", t.Name, status)), nil
	}
	if !isObject {
		object = map[string]any{"result": v}
	}
	return toolJSONResult(json.RawMessage(reply), object, false), nil
}
