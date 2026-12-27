package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content           []toolContent `json:"content"`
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
			Description: "List models grouped by provider, retaining lists by login, and which agents can run each, for the model and provider of hutch_create_box's thread or hutch_run_agent. source says where a list came from: the agent's own list, the provider's, or the adapter's models when neither was available (note says why).",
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
			Description: "List the credential profiles a sandbox can take, for the profile of hutch_create_box, hutch_run_once and hutch_fork_box: each one's name, whether it's the default, and the agent and models it runs when none is named.",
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
					"id": map[string]any{"type": "string", "description": "Operation ID from hutch_list_operations."},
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
							"agent":    map[string]any{"type": "string", "description": "Agent to run, such as claude or codex. Defaults to the credential profile's default agent."},
							"prompt":   map[string]any{"type": "string", "description": "Prompt to start the agent with."},
							"cmd":      map[string]any{"type": "string", "description": "Command to run instead of an agent."},
							"model":    map[string]any{"type": "string", "description": "Optional model for the agent."},
							"provider": map[string]any{"type": "string", "description": "Optional custom provider for the agent. The box is granted it, which requires logins scope."},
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
			Description: "Run a coding agent headlessly inside a Hutch sandbox.",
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
						"description": "Optional session ID to resume.",
					},
					"dir": map[string]any{
						"type":        "string",
						"description": "Optional working directory inside the sandbox.",
					},
				},
				"required":             []string{"box", "prompt"},
				"additionalProperties": false,
			},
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
		tools = append(tools, t.definition())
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
	case "hutch_list_machines":
		return s.toolListMachines(ctx, args)
	case "hutch_list_models":
		return s.toolListModels(ctx, args)
	case "hutch_list_providers":
		return s.toolListProviders(ctx, args)
	case "hutch_list_mcp_sign_ins":
		return s.toolListMCPSignIns(ctx, args)
	case "hutch_list_mcp_servers":
		return s.toolListMCPServers(ctx, args)
	case "hutch_list_profiles":
		return s.toolListProfiles(ctx, args)
	case "hutch_drain_machine", "hutch_undrain_machine":
		return s.toolSetMachineDraining(ctx, args, params.Name == "hutch_drain_machine")
	case "hutch_list_boxes":
		return s.toolListBoxes(ctx, args)
	case "hutch_get_box":
		return s.toolGetBox(ctx, args)
	case "hutch_list_operations":
		return s.toolListOperations(ctx, args)
	case "hutch_get_operation":
		return s.toolGetOperation(ctx, args)
	case "hutch_create_box":
		return s.toolCreateBox(ctx, args)
	case "hutch_create_boxes":
		return s.toolCreateBoxes(ctx, args)
	case "hutch_exec":
		return s.toolExec(ctx, args)
	case "hutch_run_once":
		return s.toolRunOnce(ctx, args)
	case "hutch_get_command":
		return s.toolGetCommand(ctx, args)
	case "hutch_run_agent":
		return s.toolRunAgent(ctx, args)
	case "hutch_read_file":
		return s.toolReadFile(ctx, args)
	case "hutch_write_file":
		return s.toolWriteFile(ctx, args)
	case "hutch_git_diff":
		return s.toolGitDiff(ctx, args)
	case "hutch_wake_box":
		return s.toolWakeBox(ctx, args)
	case "hutch_sleep_box":
		return s.toolSleepBox(ctx, args)
	case "hutch_remove_box":
		return s.toolRemoveBox(ctx, args)
	case "hutch_use_template_version":
		return s.toolUseTemplateVersion(ctx, args)
	case "hutch_save_snapshot":
		return s.toolSaveSnapshot(ctx, args)
	case "hutch_list_snapshots":
		return s.toolListSnapshots(ctx, args)
	case "hutch_remove_snapshot":
		return s.toolRemoveSnapshot(ctx, args)
	case "hutch_remove_template_version":
		return s.toolRemoveTemplateVersion(ctx, args)
	case "hutch_list_environments":
		return s.toolListEnvironments(ctx, args)
	case "hutch_get_environment":
		return s.toolGetEnvironment(ctx, args)
	case "hutch_create_environment":
		return s.toolCreateEnvironment(ctx, args)
	case "hutch_update_environment_repos":
		return s.toolUpdateEnvironmentRepos(ctx, args)
	case "hutch_apply_environment_config":
		return s.toolApplyEnvironmentConfig(ctx, args)
	case "hutch_read_recipe_file":
		return s.toolReadRecipeFile(ctx, args)
	case "hutch_write_recipe_file":
		return s.toolWriteRecipeFile(ctx, args)
	case "hutch_import_recipe":
		return s.toolImportRecipe(ctx, args)
	case "hutch_restore_recipe":
		return s.toolRestoreRecipe(ctx, args)
	case "hutch_fork_box":
		return s.toolForkBox(ctx, args)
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
		Content: []toolContent{
			{Type: "text", Text: string(b)},
		},
		StructuredContent: structured,
		IsError:           isError,
	}
}

var deleteDryRun = map[string]any{"type": "boolean", "description": "Preview deletion without deleting anything."}

func deleteToolError(err error) *toolCallResult {
	var plan *api.DeletePlan
	if errors.As(err, &plan) {
		return toolJSONResult(plan, plan, true)
	}
	return toolErrorResult(err)
}

func toolErrorResult(err error) *toolCallResult {
	return &toolCallResult{
		Content: []toolContent{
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

func (s *Server) toolListMachines(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	if rpcErr := decodeToolArgs(raw, &struct{}{}); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	machines, err := s.backend.ListMachines(ctx)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(machines, map[string]any{"machines": machines}, false), nil
}

func (s *Server) toolListModels(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Profile string `json:"profile"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.ListModels(ctx, args.Profile)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

func (s *Server) toolListProviders(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Profile string `json:"profile"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.ListProviders(ctx, args.Profile)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

func (s *Server) toolListMCPSignIns(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Profile string `json:"profile"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.ListProviders(ctx, args.Profile)
	if err != nil {
		return toolErrorResult(err), nil
	}
	rawJSON, err := json.Marshal(res)
	if err != nil {
		return toolErrorResult(err), nil
	}
	var parsed struct {
		Profile    string `json:"profile"`
		MCPSignIns []any  `json:"mcp_sign_ins"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		return toolErrorResult(err), nil
	}
	if parsed.MCPSignIns == nil {
		parsed.MCPSignIns = []any{}
	}
	out := map[string]any{"profile": parsed.Profile, "sign_ins": parsed.MCPSignIns}
	return toolJSONResult(out, out, false), nil
}

func (s *Server) toolListMCPServers(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Profile     string `json:"profile"`
		Environment string `json:"environment"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.ListMCPServers(ctx, args.Profile, args.Environment)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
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

func (s *Server) toolSetMachineDraining(ctx context.Context, raw json.RawMessage, draining bool) (*toolCallResult, *rpcError) {
	var args struct {
		ID string `json:"id"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.ID) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "id is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if err := s.backend.SetMachineDraining(ctx, args.ID, draining); err != nil {
		return toolErrorResult(err), nil
	}
	result := map[string]any{"id": args.ID, "draining": draining}
	return toolJSONResult(result, result, false), nil
}

func (s *Server) toolListBoxes(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct{}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	boxes, err := s.backend.ListBoxes(ctx)
	if err != nil {
		return toolErrorResult(err), nil
	}
	if boxes == nil {
		boxes = []BoxInfo{}
	}
	return toolJSONResult(boxes, map[string]any{"boxes": boxes}, false), nil
}

func (s *Server) toolGetBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box string `json:"box"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	box, err := s.backend.GetBox(ctx, args.Box)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(box, box, false), nil
}

func (s *Server) toolListOperations(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		All         bool   `json:"all"`
		Environment string `json:"environment"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	ops, err := s.backend.ListOperations(ctx, args.All, args.Environment)
	if err != nil {
		return toolErrorResult(err), nil
	}
	if ops == nil {
		ops = []OperationInfo{}
	}
	return toolJSONResult(ops, map[string]any{"operations": ops}, false), nil
}

func (s *Server) toolGetOperation(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		ID string `json:"id"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.ID) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "id is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	op, err := s.backend.GetOperation(ctx, args.ID)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(op, op, false), nil
}

func (s *Server) toolCreateBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req CreateBoxRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if req.VCPUs < 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "vcpus must be positive"}
	}
	if req.MemMiB < 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "mem_mib must be positive"}
	}
	if req.DiskBytes < 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "disk_bytes must be positive"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	box, err := s.backend.CreateBox(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(box, box, false), nil
}

func (s *Server) toolCreateBoxes(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req CreateBoxesRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.CreateBoxes(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

// withCreateBoxes adds hutch_create_boxes, which takes hutch_create_box's
// arguments, but for dry_run, and a count.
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

func (s *Server) toolExec(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req ExecRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(req.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if strings.TrimSpace(req.Command) == "" && len(req.Argv) == 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "either command or argv is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if req.Detach {
		cmd, err := s.backend.StartCommand(ctx, req)
		if err != nil {
			return toolErrorResult(err), nil
		}
		return toolJSONResult(cmd, cmd, false), nil
	}
	res, err := s.backend.Exec(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

func (s *Server) toolRunOnce(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req RunOnceRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(req.Command) == "" && len(req.Argv) == 0 {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "either command or argv is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.RunOnce(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

func (s *Server) toolGetCommand(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box string `json:"box"`
		ID  string `json:"id"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" || strings.TrimSpace(args.ID) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box and id are required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	cmd, err := s.backend.GetCommand(ctx, args.Box, args.ID)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(cmd, cmd, false), nil
}

func (s *Server) toolRunAgent(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req RunAgentRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(req.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "prompt is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.RunAgent(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, res.IsError), nil
}

func (s *Server) toolReadFile(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box  string `json:"box"`
		Path string `json:"path"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if strings.TrimSpace(args.Path) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "path is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	fc, err := s.backend.ReadFile(ctx, args.Box, args.Path)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(fc, fc, false), nil
}

func (s *Server) toolWriteFile(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box      string  `json:"box"`
		Path     string  `json:"path"`
		Content  *string `json:"content"`
		Encoding string  `json:"encoding"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if strings.TrimSpace(args.Path) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "path is required"}
	}
	if args.Content == nil {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "content is required"}
	}
	content := *args.Content
	switch args.Encoding {
	case "", "utf8":
	case "base64":
		data, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, &rpcError{Code: errCodeInvalidParams, Message: "content is not valid base64: " + err.Error()}
		}
		content = string(data)
	default:
		return nil, &rpcError{Code: errCodeInvalidParams, Message: `encoding must be "utf8" or "base64"`}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if err := s.backend.WriteFile(ctx, args.Box, args.Path, content); err != nil {
		return toolErrorResult(err), nil
	}
	out := map[string]any{
		"ok":    true,
		"box":   args.Box,
		"path":  args.Path,
		"bytes": len(content),
	}
	return toolJSONResult(out, out, false), nil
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
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	diff, err := s.backend.GitDiff(ctx, args.Box)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(diff, diff, false), nil
}

func (s *Server) toolWakeBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box string `json:"box"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	box, err := s.backend.WakeBox(ctx, args.Box)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(box, box, false), nil
}

func (s *Server) toolSleepBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box string `json:"box"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	box, err := s.backend.SleepBox(ctx, args.Box)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(box, box, false), nil
}

func (s *Server) toolRemoveBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box    string `json:"box"`
		Force  bool   `json:"force"`
		DryRun bool   `json:"dry_run"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if args.DryRun {
		return s.call(func() (any, error) {
			return s.backend.PreviewDelete(ctx, "box", args.Box, 0)
		})
	}
	pending, err := s.backend.RemoveBox(ctx, args.Box, args.Force)
	if err != nil {
		return deleteToolError(err), nil
	}
	out := map[string]any{
		"ok": true,
		"id": args.Box,
	}
	if pending != "" {
		out["pending"] = pending
	}
	return toolJSONResult(out, out, false), nil
}

func (s *Server) toolUseTemplateVersion(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment   string `json:"environment"`
		Version       int    `json:"version"`
		RestoreRecipe bool   `json:"restore_recipe"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	args.Environment = strings.TrimSpace(args.Environment)
	if args.Environment == "" || args.Version <= 0 {
		return nil, invalidParams("environment and a positive version number are required")
	}
	return s.call(func() (any, error) {
		return s.backend.UseTemplateVersion(ctx, args.Environment, args.Version, args.RestoreRecipe)
	})
}

func (s *Server) toolSaveSnapshot(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args SaveSnapshotRequest
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Box) == "" || strings.TrimSpace(args.Name) == "" {
		return nil, invalidParams("box and name are required")
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.SaveSnapshot(ctx, args)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, res, false), nil
}

func (s *Server) toolListSnapshots(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Box         string `json:"box"`
		Environment string `json:"environment"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	res, err := s.backend.ListSnapshots(ctx, args.Box, args.Environment)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(res, map[string]any{"snapshots": res}, false), nil
}

func (s *Server) toolRemoveSnapshot(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Name   string `json:"name"`
		DryRun bool   `json:"dry_run"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(args.Name) == "" {
		return nil, invalidParams("name is required")
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if args.DryRun {
		return s.call(func() (any, error) {
			return s.backend.PreviewDelete(ctx, "snapshot", args.Name, 0)
		})
	}
	pending, err := s.backend.RemoveSnapshot(ctx, args.Name)
	if err != nil {
		return deleteToolError(err), nil
	}
	out := map[string]any{"ok": true, "name": args.Name}
	if pending != "" {
		out["pending"] = pending
	}
	return toolJSONResult(out, out, false), nil
}

func (s *Server) toolRemoveTemplateVersion(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment string `json:"environment"`
		Version     int    `json:"version"`
		Force       bool   `json:"force"`
		DryRun      bool   `json:"dry_run"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	args.Environment = strings.TrimSpace(args.Environment)
	if args.Environment == "" || args.Version <= 0 {
		return nil, invalidParams("environment and a positive version number are required")
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	if args.DryRun {
		return s.call(func() (any, error) {
			return s.backend.PreviewDelete(ctx, "template version", args.Environment, args.Version)
		})
	}
	pending, err := s.backend.RemoveTemplateVersion(ctx, args.Environment, args.Version, args.Force)
	if err != nil {
		return deleteToolError(err), nil
	}
	out := map[string]any{"ok": true, "environment": args.Environment, "version": args.Version}
	if pending != "" {
		out["pending"] = pending
	}
	return toolJSONResult(out, out, false), nil
}

// call answers a tool with what the backend returns.
func (s *Server) call(f func() (any, error)) (*toolCallResult, *rpcError) {
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	out, err := f()
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(out, out, false), nil
}

func invalidParams(message string) *rpcError {
	return &rpcError{Code: errCodeInvalidParams, Message: message}
}

func (s *Server) toolListEnvironments(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	if rpcErr := decodeToolArgs(raw, &struct{}{}); rpcErr != nil {
		return nil, rpcErr
	}
	return s.call(func() (any, error) {
		environments, err := s.backend.ListEnvironments(ctx)
		return map[string]any{"environments": environments}, err
	})
}

func (s *Server) toolGetEnvironment(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment string `json:"environment"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if args.Environment == "" {
		return nil, invalidParams("environment is required")
	}
	return s.call(func() (any, error) { return s.backend.GetEnvironment(ctx, args.Environment) })
}

func (s *Server) toolCreateEnvironment(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req CreateEnvironmentRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	return s.call(func() (any, error) { return s.backend.CreateEnvironment(ctx, req) })
}

func (s *Server) toolUpdateEnvironmentRepos(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req UpdateEnvironmentReposRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	given := 0
	for _, has := range []bool{req.Repos != nil, req.Add != nil, req.Remove != ""} {
		if has {
			given++
		}
	}
	if req.Environment == "" || given != 1 {
		return nil, invalidParams("environment and exactly one of repos, add or remove are required")
	}
	return s.call(func() (any, error) { return s.backend.UpdateEnvironmentRepos(ctx, req) })
}

func (s *Server) toolApplyEnvironmentConfig(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment string   `json:"environment"`
		Boxes       []string `json:"boxes"`
	}
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, rpcErr
	}
	if args.Environment == "" {
		return nil, invalidParams("environment is required")
	}
	return s.call(func() (any, error) { return s.backend.ApplyEnvironmentConfig(ctx, args.Environment, args.Boxes) })
}

func (s *Server) toolReadRecipeFile(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment string `json:"environment"`
		Path        string `json:"path"`
		Revision    int    `json:"revision"`
	}
	if err := decodeToolArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Environment == "" || args.Path == "" {
		return nil, invalidParams("environment and path are required")
	}
	return s.call(func() (any, error) { return s.backend.ReadRecipeFile(ctx, args.Environment, args.Path, args.Revision) })
}

func (s *Server) toolWriteRecipeFile(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req WriteRecipeFileRequest
	if err := decodeToolArgs(raw, &req); err != nil {
		return nil, err
	}
	if req.Environment == "" || req.Path == "" {
		return nil, invalidParams("environment and path are required")
	}
	return s.call(func() (any, error) { return s.backend.WriteRecipeFile(ctx, req) })
}

func (s *Server) toolImportRecipe(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req ImportRecipeRequest
	if err := decodeToolArgs(raw, &req); err != nil {
		return nil, err
	}
	if req.Environment == "" || (req.Repo == "") != req.TemplateBox {
		return nil, invalidParams("environment and exactly one of repo and template_box are required")
	}
	return s.call(func() (any, error) { return s.backend.ImportRecipe(ctx, req) })
}

// toolRestoreRecipe restores a revision, or lists them without one.
func (s *Server) toolRestoreRecipe(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var args struct {
		Environment string `json:"environment"`
		Revision    int    `json:"revision"`
	}
	if err := decodeToolArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Environment == "" {
		return nil, invalidParams("environment is required")
	}
	return s.call(func() (any, error) {
		if args.Revision == 0 {
			revisions, err := s.backend.RecipeHistory(ctx, args.Environment)
			return map[string]any{"revisions": revisions}, err
		}
		return s.backend.RestoreRecipe(ctx, args.Environment, args.Revision)
	})
}

func (s *Server) toolForkBox(ctx context.Context, raw json.RawMessage) (*toolCallResult, *rpcError) {
	var req ForkBoxRequest
	if rpcErr := decodeToolArgs(raw, &req); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(req.Box) == "" {
		return nil, &rpcError{Code: errCodeInvalidParams, Message: "box is required"}
	}
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
	}
	box, err := s.backend.ForkBox(ctx, req)
	if err != nil {
		return toolErrorResult(err), nil
	}
	return toolJSONResult(box, box, false), nil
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
	if errRes := s.ensureBackend(); errRes != nil {
		return errRes, nil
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
