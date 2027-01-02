package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type ToolContent struct {
	Type     string `json:"type" doc:"text or image"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty" doc:"The picture, in base64"`
	MimeType string `json:"mimeType,omitempty" doc:"image/png or image/jpeg"`
}

type toolCallResult struct {
	Content           []ToolContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func toolDefinitions() []toolDefinition {
	machineID := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string", "description": "Machine ID from hutch_list_machines."},
		},
		"required":             []string{"id"},
		"additionalProperties": false,
	}
	recipeRepo := map[string]any{"type": "string", "description": "Repository, such as github.com/owner/repo."}
	recipePath := map[string]any{"type": "string", "description": "on-create.sh, verify.sh, services, Dockerfile, hutch.toml, or a file the Dockerfile copies."}
	environment := map[string]any{"type": "string", "description": "Environment slug, ID or repository."}
	repoEntry := map[string]any{"type": "object", "properties": map[string]any{
		"repo": recipeRepo,
		"path": map[string]any{"type": "string", "description": "Directory under /workspace; \".\" is /workspace itself. A lone repository may leave it out."},
		"ref":  map[string]any{"type": "string", "description": "Branch, tag or commit. Omit for the default branch."},
	}, "required": []string{"repo"}, "additionalProperties": false}
	repoList := map[string]any{"type": "array", "items": repoEntry}
	text := map[string]any{"type": "string"}
	object := func(properties map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	tools := withCreateBoxes([]toolDefinition{
		{
			Name:        "hutch_list_environments",
			Description: "List environments: what boxes are created in. Each has its repositories (none for a blank one), whether it is isolated, config_version, template_stale and outdated_boxes.",
			InputSchema: object(map[string]any{}),
		},
		{
			Name:        "hutch_get_environment",
			Description: "Get an environment: its repositories, template versions, what made the latest one stale, its active boxes and those with older config.",
			InputSchema: object(map[string]any{"environment": environment}, "environment"),
		},
		{
			Name:        "hutch_create_environment",
			Description: "Create an environment with no, one or several repositories. With mode template_box or publish it also starts an operation that builds; follow it with hutch_get_operation.",
			InputSchema: object(map[string]any{
				"name": text, "slug": map[string]any{"type": "string", "description": "Handle that names its boxes; made from the name or repository without one."},
				"repos":    repoList,
				"recipe":   map[string]any{"type": "object", "additionalProperties": text, "description": "Its recipe files, path to content."},
				"isolated": map[string]any{"type": "boolean", "description": "For untrusted code: its boxes get no logins or accounts and reach nothing unless its hutch.toml says so."},
				"profile":  map[string]any{"type": "string", "description": "Credential profile its boxes take."},
				"github":   map[string]any{"type": "string", "description": "GitHub account its boxes use. Omit for the main one. It has to see every repository; a refusal names an account that can."},
				"mode":     map[string]any{"type": "string", "enum": []string{"register", "template_box", "publish"}, "description": "register (default) only creates it."},
			}),
		},
		{
			Name:        "hutch_update_environment_repos",
			Description: "Change an environment's repositories. Pass exactly one of repos (all of them, replacing what it has), add, or remove. Rebuild its template for boxes to have the change. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment": environment, "repos": repoList, "add": repoEntry,
				"remove": map[string]any{"type": "string", "description": "The path of the repository to remove."},
			}, "environment"),
		},
		{
			Name:        "hutch_apply_environment_config",
			Description: "Bring running boxes up to their environment's secrets, logins and network. Without boxes, every one with older config. needs_rebuild lists what only a rebuilt template has. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment": environment,
				"boxes":       map[string]any{"type": "array", "items": text},
			}, "environment"),
		},
		{
			Name:        "hutch_list_machines",
			Description: "List machines and their capacity. Use an online, non-draining machine's name as the worker for hutch_fork_box.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_list_models",
			Description: "List models grouped by provider, retaining lists by login, which agents can run each and the reasoning_efforts each takes it at (none means unknown), for the model, reasoning_effort and provider of hutch_create_box's thread or hutch_run_agent. source says where a list came from: the agent's own list, the provider's, or the adapter's models when neither was available (note says why).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"profile": map[string]any{"type": "string", "description": "Credential profile; omit for the default profile."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_list_providers",
			Description: "List providers (including custom HTTP APIs), credential status, and compatible agents for a credential profile. Never returns keys. Requires admin scope.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"profile": map[string]any{"type": "string", "description": "Credential profile; omit for the default profile."}}, "additionalProperties": false},
		},
		{
			Name:        "hutch_list_mcp_sign_ins",
			Description: "List host-side MCP server OAuth sign-ins for a credential profile. Never returns tokens. Requires admin scope.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"profile": map[string]any{"type": "string", "description": "Credential profile; omit for the default profile."}}, "additionalProperties": false},
		},
		{
			Name:        "hutch_list_mcp_servers",
			Description: "List shared MCP servers configured for a credential profile. Never returns secret values. Requires admin scope.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"profile": map[string]any{"type": "string", "description": "Credential profile; omit for the default profile."}, "environment": map[string]any{"type": "string", "description": "Optional environment filter."}}, "additionalProperties": false},
		},
		{
			Name:        "hutch_list_profiles",
			Description: "List the credential profiles a sandbox can take, for the profile of hutch_create_box, hutch_run_once and hutch_fork_box: each one's name, whether it's the default, and the agent, models and reasoning efforts it runs when none is named.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
		{
			Name:        "hutch_drain_machine",
			Description: "Stop placing new boxes on a machine. Requires admin scope.",
			InputSchema: machineID,
		},
		{
			Name:        "hutch_undrain_machine",
			Description: "Allow new boxes on a machine again. Requires admin scope.",
			InputSchema: machineID,
		},
		{
			Name:        "hutch_list_boxes",
			Description: "List all Hutch sandboxes.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_get_box",
			Description: "Get details for a specific Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_list_operations",
			Description: "List the long operations hutchd is running (a box move or resize, a template build): they carry on if their caller goes away. By default the running ones; with all, the ended ones still kept too. Pass environment for the history of its template: setups, builds, publishes and doctor runs. Read one with hutch_get_operation.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"all":         map[string]any{"type": "boolean", "description": "Include the ended ones still kept."},
					"environment": map[string]any{"type": "string", "description": "Only this environment's template work: its ID or slug."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_get_operation",
			Description: "Read a long operation: its state (running, done, failed, canceled, or interrupted when hutchd stopped before it finished), its error, and its result once done.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "string", "description": "Operation ID, from hutch_list_operations or a call that did not wait."},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_create_box",
			Description: "Create a new Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Optional sandbox ID. Omit for one like quiet-fox, or for a copy <source>-fork-xxxx.",
					},
					"environment": map[string]any{
						"type":        "string",
						"description": "Environment slug, ID or repository to create the sandbox in: it may have no, one or several repositories.",
					},
					"image": map[string]any{
						"type":        "string",
						"description": "Optional base image name, for a box outside an environment.",
					},
					"branch": map[string]any{
						"type":        "string",
						"description": "Optional git branch name.",
					},
					"worker": map[string]any{
						"type":        "string",
						"description": "Optional target worker name.",
					},
					"vcpus": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional vCPU count. With image or from only: a box of an environment has its template's size, and is refused one.",
					},
					"mem_mib": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional memory allocation in MiB. With image or from only: a box of an environment has its template's size, and is refused one.",
					},
					"disk_bytes": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional disk size in bytes, with image only.",
					},
					"wait": waitArg,
					"idempotency_key": map[string]any{
						"type":        "string",
						"maxLength":   255,
						"description": "Optional key that makes a retry safe: repeating the call with the same key and arguments within 24 hours returns the first call's sandbox instead of making another; the same key with different arguments is an error.",
					},
					"from": map[string]any{
						"type":        "string",
						"description": "Optional box ID to copy into the new box, as hutch_fork_box does: what it holds now, with its network, logins and size unless asked otherwise. branch then names the copy's branch. Or a snapshot's name, to start from what its box held when it was saved.",
					},
					"work_from": map[string]any{
						"type":        "string",
						"description": "Optional running environment box ID. Use its environment template and copy its current branch, commits, and uncommitted Git work.",
					},
					"from_worktree": map[string]any{
						"type":        "string",
						"description": "With work_from, copy the work of that box's worktree with this branch checked out, instead of /workspace's.",
					},
					"egress": map[string]any{
						"type":        "string",
						"enum":        []string{"open", "allowlist", "deny"},
						"description": "Optional network egress policy for the box.",
					},
					"domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Domains the box may reach when egress is allowlist.",
					},
					"credentials": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Logins the box is granted, like [\"gh\"]. Omit to grant none for non-admin tokens; explicit grants (including *) require logins scope. Admins and direct CLI default to all (a fork keeps its source's); [] grants none, so with egress deny the box reaches nothing, which is what to use for untrusted code. A fork can't be granted a login its source lacks.",
					},
					"profile": map[string]any{
						"type":        "string",
						"description": "Credential profile the box's logins, API keys, providers, default agent and model come from, as hutch_list_profiles names them. Omit for a fork source's, else the environment's, else the default profile. A box takes one profile's logins, never a mix.",
					},
					"thread": map[string]any{
						"type":        "object",
						"description": "Optional terminal to start once the box exists: an agent or a command (cmd cannot be combined with the others).",
						"properties": map[string]any{
							"agent":            map[string]any{"type": "string", "description": "Agent to run, such as claude or codex. Defaults to the credential profile's default agent."},
							"prompt":           map[string]any{"type": "string", "description": "Prompt to start the agent with."},
							"cmd":              map[string]any{"type": "string", "description": "Command to run instead of an agent."},
							"model":            map[string]any{"type": "string", "description": "Optional model for the agent."},
							"reasoning_effort": map[string]any{"type": "string", "description": "Optional level for how hard the model thinks, as hutch_list_models lists them for the model."},
							"provider":         map[string]any{"type": "string", "description": "Optional custom provider for the agent. The box is granted it, which requires logins scope."},
						},
						"additionalProperties": false,
					},
					"dry_run": map[string]any{
						"type":        "boolean",
						"description": "Return the placement plan for an environment box and create nothing.",
					},
					"ttl": map[string]any{
						"type":        "string",
						"description": "Optional lifetime, like 1h or 2d. The lead removes the box, running or asleep, with its backups, when it passes.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_exec",
			Description: "Execute a command inside a Hutch sandbox. It is killed after timeout seconds (default 300, at most 3600) and the result says timed_out. With detach it returns a command id at once; read it with hutch_get_command.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Target sandbox ID.",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command to run via sh -lc when argv is empty.",
					},
					"argv": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Explicit command argument vector.",
					},
					"dir": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the sandbox.",
					},
					"user": map[string]any{
						"type":        "string",
						"description": "Optional user to execute the command as.",
					},
					"env": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Environment variables for the command. Never stored or logged.",
					},
					"stdin": map[string]any{
						"type":        "string",
						"description": "Input for the command. Never stored or logged.",
					},
					"timeout": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     3600,
						"description": "Seconds before the command's process group is killed. Default 300.",
					},
					"detach": map[string]any{
						"type":        "boolean",
						"description": "Return a command id at once instead of waiting; read it with hutch_get_command.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_run_once",
			Description: "Run a command in a new, throwaway Hutch sandbox: create it, write files into /workspace, run the command there, return its output and exit code, and remove the sandbox (unless keep). For running tests, builds or untrusted code in a clean machine in one call. The command is killed after timeout seconds (default 300, at most 3600).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command to run via sh -lc when argv is empty.",
					},
					"argv": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Explicit command argument vector.",
					},
					"files": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Text files to write before the command runs, by path under /workspace (like \"src/main.py\") to content.",
					},
					"dir": map[string]any{
						"type":        "string",
						"description": "Folder under /workspace to run in. Default /workspace.",
					},
					"env": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Environment variables for the command. Never stored or logged.",
					},
					"timeout": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     3600,
						"description": "Seconds before the command's process group is killed. Default 300.",
					},
					"from": map[string]any{
						"type":        "string",
						"description": "Box to copy, running or asleep, or snapshot to start from, instead of the base image.",
					},
					"image": map[string]any{
						"type":        "string",
						"description": "Image to boot instead of the base image.",
					},
					"keep": map[string]any{
						"type":        "boolean",
						"description": "Leave the sandbox when the command ends; the result names it.",
					},
					"egress": map[string]any{
						"type":        "string",
						"enum":        []string{"open", "allowlist", "deny"},
						"description": "Optional network egress policy for the sandbox.",
					},
					"domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Domains the sandbox may reach when egress is allowlist.",
					},
					"credentials": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Logins the box is granted, like [\"gh\"]. Omit to grant none for non-admin tokens; explicit grants (including *) require logins scope. Admins and direct CLI default to all (a fork keeps its source's); [] grants none, so with egress deny the box reaches nothing, which is what to use for untrusted code. A fork can't be granted a login its source lacks.",
					},
					"profile": map[string]any{
						"type":        "string",
						"description": "Credential profile the box's logins, API keys, providers, default agent and model come from, as hutch_list_profiles names them. Omit for a fork source's, else the environment's, else the default profile. A box takes one profile's logins, never a mix.",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_get_command",
			Description: "Read a detached command: its status (running, exited, timed_out, failed), exit code and output. Each stream keeps its first 1 MiB (truncated says when more was dropped). Commands are kept in memory, so they are gone when hutchd restarts.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{"type": "string", "description": "Sandbox ID the command runs in."},
					"id":  map[string]any{"type": "string", "description": "Command id from hutch_exec with detach."},
				},
				"required":             []string{"box", "id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_run_agent",
			Description: "Run a coding agent headlessly inside a Hutch sandbox. The run is kept: hutch_list_runs lists a sandbox's.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Target sandbox ID.",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Prompt for the coding agent.",
					},
					"agent": map[string]any{
						"type":        "string",
						"description": "Optional agent harness name.",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model identifier.",
					},
					"reasoning_effort": map[string]any{
						"type":        "string",
						"description": "Optional level for how hard the model thinks, as hutch_list_models lists them for the model.",
					},
					"provider": map[string]any{
						"type":        "string",
						"description": "Optional custom provider name. One the box isn't granted yet requires logins scope.",
					},
					"autonomy": map[string]any{
						"type":        "string",
						"description": "full or ask. Left out, the user's autonomy setting and the environment's decide.",
					},
					"session_id": map[string]any{
						"type":        "string",
						"description": "Optional session ID to resume, from an earlier run's result or hutch_list_runs.",
					},
					"dir": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the sandbox.",
					},
					"attachments": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"maxItems":    api.MaxAttachments,
						"description": "Paths of files already in the sandbox, like a screenshot, for the agent to read with the prompt. Write them there with hutch_write_file.",
					},
					"detach": map[string]any{
						"type":        "boolean",
						"description": "Return the run at once instead of waiting; read it with hutch_get_run.",
					},
				},
				"required":             []string{"box", "prompt"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_list_runs",
			Description: "List a sandbox's headless agent runs, newest first, however they were started: each one's prompt, agent, state (running, done, failed, stopped) and session_id, which hutch_run_agent takes to continue it. The newest 100 are kept. The sandbox may be asleep.",
			InputSchema: object(map[string]any{"box": map[string]any{"type": "string", "description": "Sandbox ID."}}, "box"),
		},
		{
			Name:        "hutch_get_run",
			Description: "Read a headless agent run: its state, and what the agent has answered so far.",
			InputSchema: object(map[string]any{
				"box": map[string]any{"type": "string", "description": "Sandbox ID the run is in."},
				"id":  map[string]any{"type": "string", "description": "Run ID, from hutch_list_runs or hutch_run_agent with detach."},
			}, "box", "id"),
		},
		{
			Name:        "hutch_stop_run",
			Description: "Stop a headless agent run and the commands it is running. One that has ended stays as it is.",
			InputSchema: object(map[string]any{
				"box": map[string]any{"type": "string", "description": "Sandbox ID the run is in."},
				"id":  map[string]any{"type": "string", "description": "Run ID."},
			}, "box", "id"),
		},
		{
			Name:        "hutch_read_file",
			Description: "Read a file or list a directory inside a Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Target sandbox ID.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory path inside the sandbox.",
					},
				},
				"required":             []string{"box", "path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_write_file",
			Description: "Write content to a file inside a Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Target sandbox ID.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Destination file path inside the sandbox.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "File contents to write: text, or base64 when encoding is \"base64\".",
					},
					"encoding": map[string]any{
						"type":        "string",
						"enum":        []string{"utf8", "base64"},
						"description": "How content is encoded. Default utf8; use base64 to write binary files.",
					},
				},
				"required":             []string{"box", "path", "content"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_git_diff",
			Description: "Get git branch, status, and diff for a Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Target sandbox ID.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_wake_box",
			Description: "Wake a sleeping Hutch sandbox.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_sleep_box",
			Description: "Put a running Hutch sandbox to sleep.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_fork_box",
			Description: "Fork a Hutch sandbox: a new sandbox with a copy of its disk and, if it is running, its memory as they are now.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID to fork, or a snapshot's name.",
					},
					"name": map[string]any{
						"type":        "string",
						"description": "Optional ID for the new sandbox. Omit for <source>-fork-xxxx.",
					},
					"branch": map[string]any{
						"type":        "string",
						"description": "Optional git branch for the new sandbox to work on.",
					},
					"vcpus": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional vCPU count. Omit to keep the source's.",
					},
					"mem_mib": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional memory in MiB. Omit to keep the source's.",
					},
					"egress": map[string]any{
						"type":        "string",
						"enum":        []string{"open", "allowlist", "deny"},
						"description": "Optional network egress policy. Omit to keep the source's; a looser one needs an admin token.",
					},
					"domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Domains the sandbox may reach when egress is allowlist.",
					},
					"ttl": map[string]any{
						"type":        "string",
						"description": "Optional lifetime for the new sandbox, like 1h or 2d. The lead removes it, running or asleep, with its backups, when it passes. A fork never takes its source's.",
					},
					"credentials": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Logins the fork is granted. Omit to grant none for non-admin tokens, or keep the source's for admins and direct CLI. Explicit grants require logins scope. A fork can't be granted a login its source lacks, and can't have fewer than its source (its memory or disk may hold them): to run untrusted code with no logins, fork a box that was made with credentials [].",
					},
					"profile": map[string]any{
						"type":        "string",
						"description": "Credential profile the fork's logins come from. Omit to keep its source's.",
					},
					"wait": waitArg,
					"idempotency_key": map[string]any{
						"type":        "string",
						"maxLength":   255,
						"description": "Optional key that makes a retry safe: repeating the call with the same key and arguments within 24 hours returns the first fork instead of making another; the same key with different arguments is an error.",
					},
					"worker": map[string]any{
						"type":        "string",
						"description": "Optional target worker name.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name: "hutch_wait",
			Description: "Wait until a Hutch sandbox or one of its threads reaches a state: idle (an agent stopped working), " +
				"finished (an agent's task ended: its turn ended, after the verify loop settled, or it exited), exited, asleep or awake. " +
				"Returns the sandbox and its threads, each finished thread with how its verify went (passed, failed, pending or none) and the attempts. " +
				"A thread's last finish survives a hutchd restart and is cleared when a new task starts. " +
				"met is false and timed_out true if the timeout passed first.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID.",
					},
					"thread": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional thread number; without it, idle, finished and exited mean every agent thread.",
					},
					"until": map[string]any{
						"type":        "string",
						"enum":        []string{UntilIdle, UntilFinished, UntilExited, UntilAsleep, UntilAwake},
						"description": "State to wait for (default idle).",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     maxWaitSeconds,
						"description": "How long to wait (default 300).",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_remove_box",
			Description: "Remove a Hutch sandbox. A sandbox with uncommitted files or unpushed commits is refused unless force is true. pending in the result says what of it is still to be freed. Use dry_run to see what deletion takes with it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dry_run": deleteDryRun,
					"box": map[string]any{
						"type":        "string",
						"description": "Sandbox ID.",
					},
					"force": map[string]any{
						"type":        "boolean",
						"description": "Remove it even if it has uncommitted files or unpushed commits, which are lost.",
					},
				},
				"required":             []string{"box"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_use_template_version",
			Description: "Start an environment's new boxes from a kept template version; the next publish takes over. Builds nothing and changes no box. The answer says when the version was built from another recipe, and which revision.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"environment":    map[string]any{"type": "string", "description": "Environment ID, slug or repository."},
					"version":        map[string]any{"type": "integer", "minimum": 1, "description": "Template version number."},
					"restore_recipe": map[string]any{"type": "boolean", "description": "Also restore the recipe revision the version was built from."},
				},
				"required":             []string{"environment", "version"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_save_snapshot",
			Description: "Save a Hutch sandbox as a snapshot: a copy of its disk and, if it is running, its memory as they are now, kept under a name until it's removed, after the sandbox changes or is gone too. The sandbox runs on. Start sandboxes from it with from in hutch_create_box, or with hutch_fork_box.",
			InputSchema: object(map[string]any{
				"box":             map[string]any{"type": "string", "description": "Sandbox ID to save."},
				"name":            map[string]any{"type": "string", "description": "The snapshot's name, which no sandbox or other snapshot has."},
				"idempotency_key": map[string]any{"type": "string", "maxLength": 255, "description": "Optional key that makes a retry safe, as hutch_fork_box's."},
				"wait":            waitArg,
			}, "box", "name"),
		},
		{
			Name:        "hutch_list_snapshots",
			Description: "List snapshots: each one's name, the sandbox and environment it was saved from, when, its size, and whether it's in the bucket, where it outlives its machine.",
			InputSchema: object(map[string]any{
				"box":         map[string]any{"type": "string", "description": "Only those saved from this sandbox."},
				"environment": map[string]any{"type": "string", "description": "Only those of this environment: its ID, slug or repository."},
			}),
		},
		{
			Name:        "hutch_remove_snapshot",
			Description: "Remove a snapshot, on its machine and in the bucket. Sandboxes started from it stay. pending in the result says what of it is still to be freed. Use dry_run to see what deletion takes with it.",
			InputSchema: object(map[string]any{
				"name":    map[string]any{"type": "string", "description": "The snapshot's name."},
				"dry_run": deleteDryRun,
			}, "name"),
		},
		{
			Name:        "hutch_remove_template_version",
			Description: "Remove an environment's template version. The version in use is protected. The tool refuses a version used by boxes unless force is true. Use dry_run to see what deletion takes with it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dry_run":     deleteDryRun,
					"environment": map[string]any{"type": "string", "description": "Environment ID, slug or repository."},
					"version":     map[string]any{"type": "integer", "minimum": 1, "description": "Template version number."},
					"force": map[string]any{
						"type":        "boolean",
						"description": "Remove a version in use. Moving or handing off boxes based on it later may fail.",
					},
				},
				"required":             []string{"environment", "version"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "hutch_read_recipe_file",
			Description: "Read a file of an environment's recipe, such as on-create.sh, the setup script. An empty sha means the file isn't there. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment": environment,
				"path":        recipePath,
				"revision":    map[string]any{"type": "integer", "minimum": 1, "description": "An older revision to read. Omit for the newest."},
			}, "environment", "path"),
		},
		{
			Name:        "hutch_write_recipe_file",
			Description: "Save a file of an environment's recipe, as a new revision. Read it first and pass its sha; a file changed since is refused. The next template build uses it; existing boxes don't change. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment": environment,
				"path":        recipePath,
				"text":        map[string]any{"type": "string", "description": "The whole file."},
				"sha":         map[string]any{"type": "string", "description": "The sha hutch_read_recipe_file returned. Omit for a new file."},
			}, "environment", "path", "text"),
		},
		{
			Name:        "hutch_import_recipe",
			Description: "Copy recipe files into an environment's recipe, as a new revision: from the .hutch/ folder of a GitHub repository, or from the environment's template box, where its setup agent writes. Pass exactly one of repo and template_box. Whole files are added or replaced, never merged. Preview first to see which are new or changed. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment":  environment,
				"repo":         recipeRepo,
				"ref":          map[string]any{"type": "string", "description": "The branch, tag or commit to read the repository at. Omit for its default branch."},
				"template_box": map[string]any{"type": "boolean"},
				"paths":        map[string]any{"type": "array", "items": text, "description": "The files to copy. Omit for all of them."},
				"preview":      map[string]any{"type": "boolean", "description": "Say what would be copied and save nothing."},
			}, "environment"),
		},
		{
			Name:        "hutch_restore_recipe",
			Description: "Use an older revision of an environment's recipe again, as a new revision. Without revision, list them instead. Requires admin scope.",
			InputSchema: object(map[string]any{
				"environment": environment,
				"revision":    map[string]any{"type": "integer", "minimum": 1},
			}, "environment"),
		},
	})
	for _, t := range RouteTools() {
		if t.Description != "" {
			tools = append(tools, t.definition())
		}
	}
	return tools
}

func (s *Server) handleToolCall(ctx context.Context, rawParams json.RawMessage) (*toolCallResult, *rpcError) {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "missing params for tools/call"}
	}
	var params toolCallParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "invalid tools/call params: " + err.Error()}
	}
	if strings.TrimSpace(params.Name) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "missing tool name"}
	}

	args := params.Arguments
	if len(bytes.TrimSpace(args)) == 0 || bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		args = json.RawMessage(`{}`)
	}

	switch params.Name {
	case "hutch_list_profiles":
		return s.toolListProfiles(ctx, args)
	case "hutch_git_diff":
		return s.toolGitDiff(ctx, args)
	case "hutch_wait":
		return s.toolWait(ctx, args)
	default:
		for _, t := range RouteTools() {
			if t.Name == params.Name {
				return s.toolRoute(ctx, t, args)
			}
		}
		return nil, &rpcError{Code: errCodeMethodNotFound, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
	}
}

func decodeToolArgs(raw json.RawMessage, dst any) *rpcError {
	if err := api.DecodeStrict(raw, dst); err != nil {
		return &rpcError{Code: errCodeInvalidParams, Message: "invalid tool arguments: " + err.Error()}
	}
	return nil
}

func toolJSONResult(textPayload any, structured any, isError bool) *toolCallResult {
	b, err := json.Marshal(textPayload)
	if err != nil {
		return toolErrorResult(fmt.Errorf("marshal tool result: %w", err))
	}
	return &toolCallResult{
		Content: []ToolContent{
			{Type: "text", Text: string(b)},
		},
		StructuredContent: structured,
		IsError:           isError,
	}
}

var deleteDryRun = map[string]any{"type": "boolean", "description": "Preview deletion without deleting anything."}

func toolErrorResult(err error) *toolCallResult {
	return &toolCallResult{
		Content: []ToolContent{
			{Type: "text", Text: err.Error()},
		},
		IsError: true,
	}
}

func (s *Server) ensureBackend() *toolCallResult {
	if s.backend == nil {
		return toolErrorResult(fmt.Errorf("mcp backend is not configured"))
	}
	return nil
}

func (s *Server) toolListProfiles(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	if rpcErr := decodeToolArgs(raw, &struct{}{}); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	profiles, err := s.backend.ListProfiles(ctx)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(profiles, map[string]any{"profiles": profiles}, false), nil
}

var waitArg = map[string]any{"type": "boolean", "default": true, "description": "False returns the operation's ID as soon as the work has begun; follow it with hutch_get_operation, whose result is what this call would have returned."}

func withCreateBoxes(tools []toolDefinition) []toolDefinition {
	i := slices.IndexFunc(tools, func(t toolDefinition) bool { return t.Name == "hutch_create_box" })
	schema := maps.Clone(tools[i].InputSchema)
	props := maps.Clone(schema["properties"].(map[string]any))
	delete(props, "dry_run")
	props["count"] = map[string]any{"type": "integer", "minimum": 1, "maximum": api.MaxBoxBatch, "description": "How many sandboxes to create."}
	props["id"] = map[string]any{"type": "string", "description": "Optional name prefix: the sandboxes are id-1, id-2 and so on."}
	schema["properties"], schema["required"] = props, []string{"count"}
	return slices.Insert(tools, i+1, toolDefinition{
		Name:        "hutch_create_boxes",
		Description: "Create several Hutch sandboxes from one source, each with its own name, branch and, with thread, the same prompt. They are made one at a time as one operation (hutch_list_operations says how many are done). The result lists every sandbox in order, with its error if it failed; the others stay.",
		InputSchema: schema,
	})
}

func (s *Server) toolGitDiff(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box string `json:"box"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if refused := s.reach(ctx, args.Box); refused != nil {
		return refused, nil
	}
	diff, err := s.backend.GitDiff(ctx, args.Box)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(diff, diff, false), nil
}

// reach refuses a tool with no route of its own what GET /v1/boxes/{box}
// refuses the caller.
func (s *Server) reach(ctx context.Context, box string) *toolCallResult {
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes
	}
	status, reply, err := s.backend.Route(ctx, http.MethodGet, "/v1/boxes/"+url.PathEscape(box), nil, nil)
	if err != nil {
		return toolErrorResult(err)
	}
	if status >= 300 {
		return routeError("box "+box, status, reply)
	}
	return nil
}

func invalidParams(message string) *rpcError {
	return &rpcError{Code: errCodeInvalidParams, Message: message}
}

const (
	defaultWaitSeconds = 300
	maxWaitSeconds     = 3600
)

func (s *Server) toolWait(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req WaitRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(req.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if req.Thread < 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "thread must be positive"}
	}
	switch req.Until {
	case "":
		req.Until = UntilIdle
	case UntilIdle, UntilFinished, UntilExited, UntilAsleep, UntilAwake:
	default:
		return nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("until must be %s, %s, %s, %s or %s", UntilIdle, UntilFinished, UntilExited, UntilAsleep, UntilAwake)}
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > maxWaitSeconds {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("timeout_seconds must be between 1 and %d", maxWaitSeconds)}
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = defaultWaitSeconds
	}
	if refused := s.reach(ctx, req.Box); refused != nil {
		return refused, nil
	}
	wctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()
	res := WaitResult{Until: req.Until}
	err := s.backend.Watch(wctx, req.Box, func(box BoxInfo, threads []ThreadInfo) bool {
		res.Box, res.Threads = box, threads
		res.Met = req.met(box, threads)
		return res.Met
	})
	switch {
	case err == nil:
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		res.TimedOut = true
	default:
		return toolErrorResult(err), nil
	}
	if res.Threads == nil {
		res.Threads = []ThreadInfo{}
	}
	return toolJSONResult(res, res, false), nil
}

// met says whether the box and its threads are what r waits for. A thread
// that isn't listed (yet) hasn't reached anything.
func (r WaitRequest) met(box BoxInfo, threads []ThreadInfo) bool {
	switch r.Until {
	case UntilAsleep:
		return box.State == "asleep" || box.State == "archived"
	case UntilAwake:
		return box.State == "running" && box.Creating != "setup"
	}
	done := func(t ThreadInfo) bool {
		switch r.Until {
		case UntilExited:
			return t.State == ThreadExited
		case UntilFinished:
			return t.Finished != nil
		}
		return t.State != ThreadWorking && t.State != ThreadVerifying
	}
	if r.Thread > 0 {
		for _, t := range threads {
			if t.N == r.Thread {
				return done(t)
			}
		}
		return false
	}
	for _, t := range threads {
		if t.Agent != "" && !done(t) {
			return false
		}
	}
	return true
}
