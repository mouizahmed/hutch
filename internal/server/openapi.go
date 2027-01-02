package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/version"
)

// apiOp is one operation in /v1/openapi.json. Its schemas come from the Go
// types the handler reads and writes, so they change when those do.
type apiOp struct {
	summary     string
	description string
	query       []apiParam
	public      bool // needs no token
	idempotent  bool // takes an Idempotency-Key header
	async       bool // runs an operation, and takes Prefer: respond-async

	body    reflect.Type // the JSON request body
	rawBody bool         // also takes the body as raw bytes (application/octet-stream)

	status int                  // the success status; 200 when 0
	resp   reflect.Type         // the JSON success body
	oneOf  []reflect.Type       // the JSON success body when it is one of these instead
	media  string               // a success body that isn't JSON, or with resp, the stream it can be instead
	events []string             // the event types of a text/event-stream body
	event  reflect.Type         // the data of each of those events
	alt    map[int]reflect.Type // other success statuses and their JSON bodies
	other  map[int]string       // other statuses worth naming, beside the default Error
}

type apiParam struct {
	name, typ, doc string
	required       bool
}

const (
	mediaSSE    = "text/event-stream"
	mediaBinary = "application/octet-stream"
	mediaWS     = "websocket"
	mediaAny    = "*/*"
)

var preferAsyncParam = map[string]any{
	"name": "Prefer", "in": "header", "required": false,
	"schema":      map[string]any{"type": "string", "enum": []string{"respond-async"}},
	"description": "Answer 202 with the operation's ID once the work has begun, instead of waiting for it (RFC 7240). Follow it with GET /v1/operations/{id}.",
}

func ty[T any]() reflect.Type { return reflect.TypeFor[T]() }

func q(name, doc string) apiParam     { return apiParam{name: name, typ: "string", doc: doc} }
func qBool(name, doc string) apiParam { return apiParam{name: name, typ: "boolean", doc: doc} }
func qInt(name, doc string) apiParam  { return apiParam{name: name, typ: "integer", doc: doc} }

var (
	deleteDryRunParam = qBool("dry_run", "Return goes, lost, and blocked without deleting anything")
	deleteForceParam  = qBool("force", "Delete even if the preview lists losses")
	wakeParam         = q("wake", "1 wakes an asleep box; 0 answers 409 box_asleep instead. Token callers wake by default, browser sessions don't")
	streamParam       = qBool("stream", "Stream progress as server-sent events, as Accept: text/event-stream does")
	wtParam           = q("wt", "A git worktree's path to act in instead of /workspace")
	repoParam         = q("repo", "The path of the repository to act in, for a box with several; without it, the one at /workspace, else the first. wt takes precedence")
	pathParam         = q("path", "A path under /workspace")
	onParam           = q("on", "A machine's name, to change its own config over every machine's")
)

// opEvents are the event types of a long operation's stream; each event's
// data has its type in a type field, done carries the result.
var opEvents = []string{"operation", "log", "done", "error"}

func withWake(ps ...apiParam) []apiParam { return append([]apiParam{wakeParam}, ps...) }
func gitQuery(ps ...apiParam) []apiParam {
	return append([]apiParam{wakeParam, wtParam, repoParam}, ps...)
}

// opStreamEvent is the data of a long operation's server-sent events: a log
// line, the result (opDoneHTTPResponse, type done), or the error that ended it.
type opStreamEvent struct {
	Type   string `json:"type" doc:"operation, log, done or error"`
	ID     string `json:"id,omitempty" doc:"The operation's ID, for operation, the first event: GET /v1/operations/{id} follows it again, and the operation goes on if this stream ends"`
	Stream string `json:"stream,omitempty" doc:"stdout or stderr, for log"`
	Text   string `json:"text,omitempty" doc:"The output, for log"`
	At     string `json:"at,omitempty" doc:"When it was printed, for log; the time now, for operation"`
	Error  string `json:"error,omitempty" doc:"Why it failed, for error"`
}

var headlessEvents = []string{
	string(headless.EventSession), string(headless.EventText), string(headless.EventThinking),
	string(headless.EventToolUse), string(headless.EventToolResult), string(headless.EventResult),
	string(headless.EventError), string(headless.EventStderr), string(headless.EventExit),
}

var apiEvents = []string{
	string(api.EventBox), string(api.EventBoxRemoved), string(api.EventThread), string(api.EventThreadRemoved),
	string(api.EventWorker), string(api.EventWorkerRemoved), string(api.EventAlert), string(api.EventFinished), string(api.EventSynced), string(api.EventUsage), string(api.EventOperation), string(api.EventUpgrade), string(api.EventMachineThreshold),
}

var apiOps = map[string]map[string]apiOp{
	"/v1/health": {
		"get": {summary: "Health check", public: true, resp: ty[healthHTTPResponse]()},
	},
	"/v1/openapi.json": {
		"get": {summary: "OpenAPI 3.1 specification", public: true, resp: ty[map[string]any]()},
	},
	"/v1/session": {
		"post":   {summary: "Exchange a console code or API key for a session cookie, replacing the cookie's session (unauthenticated; same-origin only). A code from a caller api.tailscale_allow lets in makes no session", public: true, body: ty[sessionHTTPRequest](), resp: ty[sessionHTTPResponse]()},
		"get":    {summary: "Read the calling token, how it signed in (with its Tailscale identity), and the preview origin", resp: ty[sessionHTTPResponse]()},
		"delete": {summary: "End the session and clear its cookie (unauthenticated)", public: true, resp: ty[signedOutHTTPResponse]()},
	},

	"/v1/sizes": {
		"get": {
			summary: "Estimate how many more boxes of each size fit per machine (fleet-wide boxes:read)",
			query: []apiParam{
				qInt("cpu", "Size to mark as current, in vCPUs, with mem_mib. Defaults to what a new box from image gets, and without image to your configured size"),
				qInt("mem_mib", "Size to mark as current, in MiB, with cpu"),
				{name: "image", typ: "string", doc: "Image of a new box, like base: the size it gets is marked when cpu and mem_mib are left out"},
			},
			resp: ty[[]api.SizeFit](),
		},
	},
	"/v1/workers": {
		"get": {summary: "List workers", resp: ty[[]api.Worker]()},
	},
	"/v1/workers/enroll": {
		"post": {summary: "Enroll a machine and get its join command (admin)", body: ty[enrollHTTPRequest](), status: http.StatusCreated, resp: ty[enrollHTTPResponse]()},
	},
	"/v1/workers/{id}/drain": {
		"post": {summary: "Stop new placements on a machine (admin)", resp: ty[workerDrainHTTPResponse]()},
	},
	"/v1/workers/{id}/undrain": {
		"post": {summary: "Allow placements on a machine again (admin)", resp: ty[workerDrainHTTPResponse]()},
	},
	"/v1/workers/{id}": {
		"delete": {summary: "Remove a machine (admin)", query: []apiParam{qBool("lost", "Remove a machine that is gone for good, forgetting its boxes")}, resp: ty[deletedHTTPResponse]()},
	},
	"/v1/workers/{id}/lead": {
		"post": {
			summary:     "Hand the lead to a connected machine (admin)",
			description: "The live handover hutch machine lead does: writes pause for seconds (calls under way get machines.handover_timeout), the machine gets the database and master key, and this lead becomes its worker. Boxes keep running. Answers once the machine has the database, before this lead leaves the tailnet and restarts; requests then go to console_url. A lead that's down is promoted from a backup with the CLI instead (hutch machine lead --from-backup).",
			body:        ty[workerLeadHTTPRequest](),
			resp:        ty[workerLeadHTTPResponse](),
			other: map[int]string{
				http.StatusConflict:           "The machine already leads, isn't connected, runs another hutchd version, or a handover is under way",
				http.StatusBadRequest:         "No address the other machines can dial it at",
				http.StatusServiceUnavailable: "Changes under way didn't finish within machines.handover_timeout; nothing changed",
			},
		},
	},
	"/v1/workers/{id}/logs": {
		"get": {
			summary: "Read a machine's hutchd log (admin only): the last lines as JSON, or with follow=true new lines over SSE (event: log, one line per data)",
			query: []apiParam{
				qInt("lines", "How many recent lines: 200 by default, at most 1000"),
				q("since", "A duration like 10m, or an RFC 3339 time"),
				qBool("follow", "Stream new lines as server-sent events"),
			},
			resp: ty[workerLogsHTTPResponse](), media: mediaSSE, events: []string{"log", "error"},
			other: map[int]string{http.StatusNotFound: "No such machine, or it is offline"},
		},
	},
	"/v1/workers/{id}/metrics": {
		"get": {
			summary: "Read a machine's last hour of host load, memory pressure, memory, and disk samples",
			resp:    ty[api.WorkerMetricsResponse](),
			other:   map[int]string{http.StatusNotFound: "No such machine"},
		},
	},
	"/v1/upgrade": {
		"get": {summary: "List commands that restarting the lead will end", resp: ty[[]api.RunningCommand]()},
		"post": {
			async:       true,
			summary:     "Upgrade the lead and connected workers to a release version (admin)",
			description: "Fetches the release bundle, checkpoints running boxes on each machine first, upgrades connected workers over their link connections (skipping unreachable ones), then upgrades and restarts the lead.",
			query:       []apiParam{streamParam},
			body:        ty[upgradeHTTPRequest](),
			resp:        ty[opDoneHTTPResponse](),
			media:       mediaSSE,
			events:      opEvents,
		},
	},
	"/v1/doctor": {
		"get": {summary: "Run machine, bucket, box and config diagnostics (admin)", query: []apiParam{q("default_agent", "The agent to check the login of. Defaults to your configured one")}, resp: ty[api.DoctorResult]()},
	},
	"/v1/tailnet": {
		"get": {summary: "Read the lead's embedded Tailscale node: its state, name, addresses and console URL (admin)", resp: ty[api.TailnetStatus]()},
		"post": {
			summary:     "Join the lead to a tailnet (admin)",
			description: "Starts an embedded Tailscale node in hutchd that serves /v1, the console and previews on the tailnet, alongside api.listen. With auth_key it joins with that key, stored sealed and never returned; without one the answer's auth_url is where to approve the node. control_url points it at Headscale. Waits up to 15 seconds for the node to run or to have an approval link, then answers with its state.",
			body:        ty[api.TailnetUpParams](),
			resp:        ty[api.TailnetStatus](),
			other:       map[int]string{http.StatusConflict: "The lead is already on a tailnet"},
		},
		"delete": {
			summary:     "Leave the tailnet (admin)",
			description: "Logs the node out, closes its listeners, and deletes its state and auth key. Asked over the tailnet itself, it answers 202 first, since leaving cuts that connection.",
			resp:        ty[api.TailnetStatus](),
			alt:         map[int]reflect.Type{http.StatusAccepted: ty[api.TailnetStatus]()},
		},
	},

	"/v1/environments": {
		"get": {summary: "List environments (environment-scoped tokens see only their environment)", resp: ty[[]httpEnvironmentSummary]()},
		"post": {
			async:   true,
			summary: "Create an environment (mode=register by default; SSE when it also builds a template)",
			query:   []apiParam{streamParam}, body: ty[environmentCreateHTTPRequest](),
			status: http.StatusCreated, resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent](),
		},
	},
	"/v1/environments/{id}": {
		"get":    {summary: "One environment, by ID or slug, with its templates and boxes", resp: ty[httpEnvironmentDetailResp]()},
		"patch":  {summary: "Change an environment's name, slug, isolation, credential profile or GitHub account (admin)", body: ty[environmentUpdateHTTPRequest](), resp: ty[api.Environment]()},
		"delete": {summary: "Delete an environment, stopping what runs in it (admin)", description: "Refused while it has boxes or snapshots.", query: []apiParam{deleteDryRunParam, deleteForceParam}, oneOf: []reflect.Type{ty[environmentDeletedHTTPResponse](), ty[api.DeletePlan]()}, alt: map[int]reflect.Type{http.StatusConflict: ty[deleteRefusedHTTPResponse]()}},
	},
	"/v1/environments/{id}/repos": {
		"put":    {summary: "Replace an environment's repositories (admin)", body: ty[environmentReposPutHTTPRequest](), resp: ty[api.Environment]()},
		"post":   {summary: "Add a repository to an environment (admin)", description: "Without a path it goes at . when the environment has no repository, else in a directory of its name.", body: ty[api.EnvironmentRepo](), resp: ty[api.Environment]()},
		"delete": {summary: "Remove a repository from an environment (admin)", query: []apiParam{q("path", "The repository's path")}, resp: ty[api.Environment]()},
	},
	"/v1/github/repos": {
		"get": {summary: "List every GitHub account's repositories in one list", query: []apiParam{q("q", "Filter by name")}, resp: ty[httpGitReposResp]()},
	},
	"/v1/github/branches": {
		"get": {summary: "List a GitHub repository's branches and tags, before or after an environment uses it", query: []apiParam{q("repo", "The repository's URL or host/owner/name"), q("github", "The GitHub account to ask as; the main one without it")}, resp: ty[githubBranchesHTTPResponse]()},
	},
	"/v1/environments/{id}/recipe": {
		"get": {summary: "List the files of an environment's recipe (admin)", resp: ty[recipeHTTPResponse]()},
	},
	"/v1/environments/{id}/recipe/file": {
		"delete": {summary: "Delete a file of an environment's recipe, as a new revision (admin)", query: []apiParam{q("path", "The file's path, such as on-create.sh")}, resp: ty[deletedHTTPResponse]()},
		"get":    {summary: "Read a file of an environment's recipe (admin)", query: []apiParam{q("path", "The file's path, such as on-create.sh"), q("revision", "The revision to read; the newest without it")}, resp: ty[recipeFileHTTPResponse]()},
		"put":    {summary: "Save a file of an environment's recipe, as a new revision (admin)", body: ty[recipeFileHTTPRequest](), resp: ty[recipeSavedHTTPResponse]()},
	},
	"/v1/environments/{id}/recipe/revisions": {
		"get": {summary: "List the revisions of an environment's recipe, newest first (admin)", resp: ty[[]recipeRevision]()},
	},
	"/v1/environments/{id}/recipe/restore": {
		"post": {summary: "Use an older revision of an environment's recipe again, as a new revision (admin)", body: ty[recipeRestoreHTTPRequest](), resp: ty[recipeHTTPResponse]()},
	},
	"/v1/environments/{id}/recipe/import": {
		"post": {summary: "Copy recipe files from a GitHub repository, the template box or the request into an environment's recipe, as a new revision; files are added or replaced whole (admin)", body: ty[recipeImportHTTPRequest](), resp: ty[recipeImportHTTPResponse]()},
	},
	"/v1/environments/{id}/github": {
		"get": {summary: "List the GitHub accounts and what each can do with an environment's repository (admin)", resp: ty[environmentGitHubHTTPResponse]()},
	},
	"/v1/environments/{id}/template-box": {
		"post": {async: true, summary: "Start a box to prepare an environment's template", description: "A template box that gets logins, which is all of them unless the credentials setting says otherwise, needs the logins scope.", query: []apiParam{streamParam}, body: ty[environmentTemplateHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/environments/{id}/template-build": {
		"post": {async: true, summary: "Build an environment's template", description: "A template box that gets logins, which is all of them unless the credentials setting says otherwise, needs the logins scope.", query: []apiParam{streamParam}, body: ty[environmentTemplateHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/environments/{id}/template-publish": {
		"post": {async: true, summary: "Publish a prepared template box as the environment's template version", description: "A template box that gets logins, which is all of them unless the credentials setting says otherwise, needs the logins scope.", query: []apiParam{streamParam}, body: ty[environmentTemplateHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/environments/{id}/templates/{version}": {
		"delete": {
			summary:     "Remove an environment template version",
			description: "Accepts a positive version number such as 2 or v2. Requires boxes:write and a token without a box allowlist. The version in use cannot be removed.",
			query: []apiParam{
				deleteDryRunParam, deleteForceParam,
			},
			oneOf: []reflect.Type{ty[deletedHTTPResponse](), ty[api.DeletePlan]()},
			alt:   map[int]reflect.Type{http.StatusConflict: ty[deleteRefusedHTTPResponse]()},
			other: map[int]string{
				http.StatusBadRequest: "Invalid version, dry_run, or force",
				http.StatusForbidden:  "The token lacks boxes:write or has a box allowlist",
				http.StatusNotFound:   "No such template version",
			},
		},
	},
	"/v1/environments/{id}/templates/{version}/use": {
		"post": {
			summary:     "Start new boxes from a kept template version",
			description: "Builds nothing and changes no box and no version; the next publish takes over. Requires boxes:write and a token without a box allowlist. recipe_differs says the version was built from another recipe than the current one, and recipe_revision which revision made it, absent when none is kept. restore_recipe restores it, and needs an admin token not limited to one environment.",
			body:        ty[useTemplateHTTPRequest](),
			resp:        ty[api.TemplateUseResult](),
		},
	},
	"/v1/environments/{id}/doctor": {
		"post": {async: true, summary: "Check an environment's recipe by building it from scratch (admin)", query: []apiParam{streamParam}, body: ty[environmentDoctorHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/environments/{id}/apply-config": {
		"post": {summary: "Bring running boxes up to the environment's secrets, logins and network policy (admin)", description: "Without boxes, every one with older config. Sleeping boxes are reported and left as they are. needs_rebuild names what only a rebuilt template has.", body: ty[applyConfigHTTPRequest](), resp: ty[applyConfigHTTPResponse]()},
	},
	"/v1/environments/{id}/secrets": {
		"get": {summary: "List an environment's secret files, without their values (admin)", resp: ty[api.Secrets]()},
		"put": {summary: "Replace an environment's secret files (admin)", body: ty[environmentSecretsPutHTTPRequest](), resp: ty[api.Secrets]()},
	},
	"/v1/environments/{id}/secrets/file": {
		"post":   {summary: "Add or replace one environment secret file (admin)", body: ty[environmentSecretFileHTTPRequest](), resp: ty[api.Secrets]()},
		"delete": {summary: "Remove one environment secret file (admin)", query: []apiParam{q("path", "The secret file's path")}, resp: ty[api.Secrets]()},
	},

	"/v1/agents": {
		"get": {summary: "List the agent adapters boxes can run, with a credential profile's default agent and models", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[[]agentInfo]()},
	},
	"/v1/providers": {
		"get":  {summary: "List the built-in, custom LLM, and HTTP API (protocol http) providers of a credential profile: whether each has a key, its host and env name (key_env), the accounts signed in to it, which agents can use it natively or by endpoint, and which agents default to it (no secrets returned) (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[api.ProvidersResult]()},
		"post": {summary: "Add a custom LLM provider (protocol anthropic or openai) or non-LLM HTTP API (protocol http, with optional env) and seal its key; the key is never returned (admin)", body: ty[api.ProviderAddParams](), status: http.StatusCreated, resp: ty[api.Provider]()},
	},
	"/v1/providers/{provider}": {
		"delete": {summary: "Remove a custom provider and its key (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[authRemovedHTTPResponse]()},
	},
	"/v1/providers/{provider}/key": {
		"put":    {summary: "Seal an API key for a provider, one for every agent that uses it, and make it the one in use; the key is never returned (admin)", body: ty[api.ProviderKeyParams](), resp: ty[api.Provider]()},
		"delete": {summary: "Remove one of a provider's API keys by its last four characters, or the one in use without a hint (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile"), q("hint", "Last four characters of the key to remove; empty is the one in use")}, resp: ty[api.Provider]()},
	},
	"/v1/providers/{provider}/key/active": {
		"put": {summary: "Select which of a provider's API keys is in use, by its last four characters (admin)", body: ty[api.ProviderKeyUseParams](), resp: ty[api.Provider]()},
	},
	"/v1/providers/{provider}/oauth": {
		"post": {summary: "Start a sign-in to a provider through an agent that signs in to it; finish it with /v1/auth/oauth/{id} (admin)", body: ty[api.ProviderOAuthParams](), resp: ty[api.AuthOAuthStartResult]()},
	},
	"/v1/providers/{provider}/sign-ins": {
		"delete": {summary: "Remove a provider sign-in for an agent (admin)", query: []apiParam{q("profile", "Credential profile"), q("agent", "Agent using the sign-in"), q("account", "Account; omit for active")}, resp: ty[authRemovedHTTPResponse]()},
	},
	"/v1/providers/{provider}/sign-ins/active": {
		"put": {summary: "Select a provider sign-in account for an agent (admin)", body: ty[api.ProviderSignInParams](), resp: ty[api.AuthUseResult]()},
	},
	"/v1/mcp": {
		"get": {summary: "List a credential profile's shared MCP servers (no secret values returned) (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile"), q("environment", "Optional environment filter")}, resp: ty[api.MCPListResult]()},
	},
	"/v1/mcp/{name}": {
		"put":    {summary: "Create or update a shared MCP server in a credential profile (admin)", body: ty[api.MCPPutParams](), resp: ty[api.MCPServer]()},
		"delete": {summary: "Delete a shared MCP server from a credential profile (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[map[string]bool]()},
	},
	"/v1/mcp/found": {
		"get": {summary: "List MCP servers found in synced agent configs (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile"), q("agent", "Optional agent filter")}, resp: ty[api.MCPFoundResult]()},
	},
	"/v1/mcp/found/promote": {
		"post": {summary: "Promote an MCP server from a synced agent config into the shared list without modifying its source file (admin)", body: ty[api.MCPPromoteParams](), resp: ty[api.MCPPromoteResult]()},
	},
	"/v1/mcp/oauth": {
		"get": {summary: "List a credential profile's host-side MCP server OAuth sign-ins (no tokens returned) (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[api.MCPOAuthListResult]()},
	},
	"/v1/mcp/oauth/start": {
		"post": {summary: "Start a host-side OAuth sign-in for an MCP server (admin)", body: ty[api.MCPOAuthStartParams](), resp: ty[api.MCPOAuthStartResult]()},
	},
	"/v1/mcp/oauth/{id}/complete": {
		"post": {summary: "Complete a host-side MCP server OAuth sign-in with the redirect URL or authorization code (admin)", body: ty[oauthCompleteHTTPRequest](), resp: ty[api.MCPOAuthSignIn]()},
	},
	"/v1/mcp/oauth/{name}": {
		"delete": {summary: "Sign out of a host-side MCP server OAuth sign-in and revoke its tokens (admin)", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[map[string]bool]()},
	},
	"/v1/agents/{agent}/provider": {
		"put": {summary: "Set an agent's default provider and optional credential kind in a profile (admin)", body: ty[api.AgentProviderParams](), resp: ty[api.AuthUseResult]()},
	},
	"/v1/models": {
		"get": {summary: "List the models of a credential profile grouped by provider, and by login, with the agents that can run each", query: []apiParam{q("profile", "Credential profile; empty is the default profile")}, resp: ty[api.ModelsResult]()},
	},

	"/v1/boxes": {
		"get": {summary: "List boxes", resp: ty[[]api.Box]()},
		"post": {
			async:      true,
			summary:    "Create or fork a box, optionally starting a terminal in it (thread) or returning its plan (dry_run)",
			idempotent: true,
			body:       ty[createBoxHTTPRequest](),
			status:     http.StatusCreated, resp: ty[createBoxHTTPResponse](),
			alt: map[int]reflect.Type{http.StatusOK: ty[boxPlanHTTPResponse]()},
		},
	},
	"/v1/boxes/batch": {
		"post": {
			async:       true,
			summary:     "Create several boxes from one source, optionally starting a terminal in each (thread)",
			description: "Takes POST /v1/boxes's body plus count, and makes the boxes one at a time as one operation, each held to what that route holds one to. id is their prefix. A box that fails leaves the others, and the answer lists every box in order with its error. Every name is checked before the first is made.",
			idempotent:  true, body: ty[createBoxesHTTPRequest](), resp: ty[api.BoxBatch](),
		},
	},
	"/v1/boxes/{id}": {
		"get": {summary: "Get a box by ID", resp: ty[api.Box]()},
		"patch": {summary: "Change a box's deletion time or GitHub account, or keep it awake", body: ty[boxPatchHTTPRequest](), resp: ty[api.Box](),
			query:       []apiParam{wakeParam},
			description: "ttl counts from now; empty removes the deletion time, and changing it never wakes the box. keep_awake keeps the box from sleeping for being idle, and from limits.box_max_awake; it holds its memory all that time, and is the last to be put to sleep when its machine runs short of it. Sleeping the box turns it off. github never wakes the box either: a sleeping one isn't asked which repositories it has, so the account isn't checked against them. Refused with 409 for a snapshot, template box or template version, for a box still being created, and, for ttl, once the old time has passed."},
		"delete": {
			summary: "Delete a box",
			query:   []apiParam{deleteDryRunParam, deleteForceParam},
			oneOf:   []reflect.Type{ty[deletedHTTPResponse](), ty[api.DeletePlan]()},
			alt:     map[int]reflect.Type{http.StatusConflict: ty[deleteRefusedHTTPResponse]()},
		},
	},
	"/v1/boxes/{id}/wake": {
		"post": {summary: "Wake a sleeping box", resp: ty[api.Box]()},
	},
	"/v1/boxes/{id}/sleep": {
		"post": {summary: "Put a box to sleep", resp: ty[api.Box]()},
	},
	"/v1/boxes/{id}/fork": {
		"post": {async: true, summary: "Fork a box: copy its disk and, if it is running, its memory into a new box. Also starts a box from a snapshot, by its name", idempotent: true, body: ty[forkHTTPRequest](), status: http.StatusCreated, resp: ty[api.Box]()},
	},
	"/v1/snapshots": {
		"get": {summary: "List snapshots", query: []apiParam{q("box", "Only those saved from this box"), q("environment", "Only those of this environment, by ID, slug or root repository")}, resp: ty[[]api.Snapshot]()},
		"post": {
			async:       true,
			summary:     "Save a box as a snapshot, to start boxes from",
			description: "It holds the box's disk and, if it is running, its memory as they are now, and stays until it's deleted, after the box changes or is gone too. Needs what forking the box needs: for a box with logins, the logins scope. Start a box from it with from in POST /v1/boxes, or with POST /v1/boxes/{id}/fork and its name.",
			idempotent:  true, body: ty[api.SnapshotParams](), status: http.StatusCreated, resp: ty[api.Snapshot](),
		},
	},
	"/v1/snapshots/{name}": {
		"get":    {summary: "Get a snapshot", resp: ty[api.Snapshot]()},
		"delete": {summary: "Delete a snapshot, on its machine and in the bucket; boxes started from it stay", query: []apiParam{deleteDryRunParam}, oneOf: []reflect.Type{ty[deletedHTTPResponse](), ty[api.DeletePlan]()}},
	},
	"/v1/boxes/{id}/network": {
		"get":   {summary: "Read a box's egress policy, allowed domains and inbound preview setting", resp: ty[networkHTTPResponse]()},
		"patch": {summary: "Change a box's egress, domains or inbound setting", body: ty[networkPatchHTTPRequest](), resp: ty[networkHTTPResponse]()},
	},
	"/v1/boxes/{id}/profile": {
		"put": {summary: "Move a box to another credential profile, without waking it (admin)", body: ty[boxProfileHTTPRequest](), resp: ty[api.BoxProfileResult](),
			description: "The first profile's logins stop working in the box at once. A running box gets the new profile's logins now, a sleeping one when it wakes. restart lists the terminals whose agents hold the login they started with until they're restarted: POST /v1/boxes/{id}/threads/{n}/resume?restart=1. If it fails after the box changed profile, the same call again finishes it, and so does the box's next wake."},
	},
	"/v1/boxes/{id}/resize": {
		"post": {async: true, summary: "Change a box's vCPUs, memory or disk; saves and reboots an awake box", query: []apiParam{streamParam}, body: ty[resizeHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/boxes/{id}/move": {
		"post": {async: true, summary: "Move a box to another machine, warm or cold", query: []apiParam{streamParam}, body: ty[moveHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent]()},
	},
	"/v1/boxes/{id}/repos": {
		"post": {
			async: true, summary: "Clone a repository into a running box, on the box's branch",
			description: "It is cloned as a new box's repositories are: with the box's GitHub account, or the one the request gives a box without an environment, and by the lead where the box's network doesn't reach the host. Nothing in the box is overwritten, and one that fails leaves nothing behind. GET /v1/boxes/{id}/git/status then lists it in repos.",
			query:       withWake(streamParam), body: ty[boxRepoHTTPRequest](), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent](),
		},
	},
	"/v1/boxes/{id}/pr": {
		"post": {summary: "Push the box's branch and open a pull request with gh (hutch pr)", query: gitQuery(), body: ty[prHTTPRequest](), resp: ty[prHTTPResponse](), other: map[int]string{http.StatusUnprocessableEntity: "Refused or gh failed: Error with exit_code, stdout and stderr"}},
	},

	"/v1/boxes/{id}/exec": {
		"post": {
			summary:     "Execute a command in a box",
			description: "Runs command (through sh -lc) or argv. The command is killed, process group and all, after timeout seconds (default 300, at most 3600) and the response has timed_out true and exit_code 124. env and stdin reach the command and are never stored or logged. With detach the call returns 202 and a command at once; read it with GET /v1/boxes/{id}/commands/{cid}.",
			query:       withWake(), body: ty[execHTTPRequest](),
			resp: ty[execHTTPResponse](),
			alt:  map[int]reflect.Type{http.StatusAccepted: ty[api.Command]()},
		},
	},
	"/v1/run": {
		"post": {
			summary:     "Run a command in a new box, then remove the box",
			description: "Creates a box (from the base image, or from or image), writes archive and then files into /workspace, runs command (through sh -lc) or argv in dir under /workspace, and removes the box when the command ends, times out or the caller disconnects, unless keep. Needs the boxes:write and exec scopes. The timeout is exec's (default 300, at most 3600 seconds). The whole request is at most 16 MiB of JSON, so the base64 archive is at most about 12 MiB.",
			body:        ty[runOnceHTTPRequest](), resp: ty[runOnceHTTPResponse](),
		},
	},
	"/v1/boxes/{id}/commands/{cid}": {
		"get": {
			summary:     "Read a detached command: status, exit code and output",
			description: "status is running, exited, timed_out or failed (error says why). Each output stream keeps its first 1 MiB and truncated says when more was dropped. The command stays readable after it ends, until hutchd restarts or newer commands push it out (the newest 256 are kept).",
			resp:        ty[api.Command](),
			other:       map[int]string{http.StatusNotFound: "No such command in this box"},
		},
	},
	"/v1/boxes/{id}/run": {
		"post": {summary: "Run an agent headlessly: the result as JSON, or its events as they happen over SSE", description: "The run is kept, and ends when its caller goes away. With detach the call returns 202 and the run at once, which goes on by itself: read it with GET /v1/boxes/{id}/runs/{run}. A provider the box isn't granted yet needs the logins scope.", query: withWake(streamParam), body: ty[runHTTPRequest](), resp: ty[runHTTPResponse](), alt: map[int]reflect.Type{http.StatusAccepted: ty[api.Run]()}, media: mediaSSE, events: headlessEvents, event: ty[headless.Event]()},
	},
	"/v1/boxes/{id}/runs": {
		"get": {summary: "List a box's headless agent runs, newest first", description: "Every run, however it was started, asleep or not, without its events. The newest 100 are kept until the box is removed. A run that continues another's session has its conversation.", resp: ty[[]api.Run]()},
	},
	"/v1/boxes/{id}/runs/{run}": {
		"get": {summary: "Read a headless agent run with its events, or follow it over SSE", description: "The stream has the events from the first and ends with the run. Events are kept without raw, up to 1 MiB of them, with a tool's input and output up to 16 KiB each: truncated says when more was dropped.", query: []apiParam{streamParam}, resp: ty[api.Run](), media: mediaSSE, events: headlessEvents, event: ty[headless.Event](), other: map[int]string{http.StatusNotFound: "No such run in this box"}},
	},
	"/v1/boxes/{id}/runs/{run}/stop": {
		"post": {summary: "Stop a headless agent run and the commands it is running", description: "One that has ended stays as it is.", resp: ty[api.Run](), other: map[int]string{http.StatusNotFound: "No such run in this box"}},
	},
	"/v1/boxes/{id}/files": {
		"get": {summary: "Read a file or list a directory in a box", query: withWake(q("path", "The file or directory")), resp: ty[mcpserver.FileContent]()},
		"put": {
			summary: "Write a file in a box: JSON {path, content} for text, or raw bytes with Content-Type application/octet-stream and the path in the path query parameter (up to 32 MiB)",
			query:   withWake(q("path", "The file, for a raw upload")), body: ty[writeFileHTTPRequest](), rawBody: true,
			resp: ty[writeFileHTTPResponse](), other: map[int]string{http.StatusRequestEntityTooLarge: "Raw upload over 32 MiB"},
		},
	},
	"/v1/boxes/{id}/threads": {
		"get":  {summary: "List threads in a box", resp: ty[[]api.Thread]()},
		"post": {summary: "Create a new thread in a box", description: "A provider the box isn't granted yet needs the logins scope.", body: ty[api.ThreadParams](), status: http.StatusCreated, resp: ty[api.Thread]()},
	},
	"/v1/boxes/{id}/threads/{n}": {
		"patch":  {summary: "Rename a thread", query: withWake(), body: ty[threadRenameHTTPRequest](), resp: ty[threadRenamedHTTPResponse]()},
		"delete": {summary: "Delete a thread", query: withWake(), resp: ty[deletedHTTPResponse]()},
	},
	"/v1/boxes/{id}/threads/{n}/send": {
		"post": {summary: "Type a message into a box's terminal (hutch send)", query: withWake(), body: ty[threadSendHTTPRequest](), resp: ty[threadSendHTTPResponse]()},
	},
	"/v1/boxes/{id}/threads/{n}/resume": {
		"post": {summary: "Start an exited agent thread again in its own session", query: withWake(q("restart", "1 restarts an agent that's still running too, in a new thread that replaces its own; n in the response is its number")), resp: ty[threadResumeHTTPResponse]()},
	},
	"/v1/boxes/{id}/console": {
		"get": {summary: "Read a box's serial console log", resp: ty[boxConsoleHTTPResponse]()},
	},
	"/v1/boxes/{id}/status": {
		"get": {summary: "Read live guest status (listening ports, sessions, threads) without waking asleep boxes", oneOf: []reflect.Type{ty[guestproto.Status](), ty[asleepBoxStatus]()}},
	},
	"/v1/boxes/{id}/attach": {
		"get": {
			summary: "Attach to a box PTY thread or shell over WebSocket",
			query:   withWake(q("token", "A token, for browsers that can't set a header"), qInt("thread", "The thread to attach to"), qBool("shell", "A new shell instead"), qInt("cols", "Terminal width"), qInt("rows", "Terminal height")),
			status:  http.StatusSwitchingProtocols, media: mediaWS,
		},
	},
	"/v1/boxes/{id}/serial": {
		"get": {summary: "Interactive serial console over WebSocket (admin; never wakes the box)", query: []apiParam{q("token", "A token, for browsers"), qInt("cols", "Terminal width"), qInt("rows", "Terminal height")}, status: http.StatusSwitchingProtocols, media: mediaWS},
	},
	"/v1/boxes/{id}/ports/{port}": {
		"get": {summary: "Reverse-proxy HTTP and WebSocket traffic to a port inside a box (boxes:write; auto-wakes asleep boxes)", query: withWake(q("token", "A token, for browsers")), media: mediaAny},
	},
	"/v1/boxes/{id}/ports/{port}/{rest}": {
		"get": {summary: "Reverse-proxy to a path under a port inside a box (any method, as /v1/boxes/{id}/ports/{port})", query: withWake(q("token", "A token, for browsers")), media: mediaAny},
	},
	"/v1/boxes/{id}/ports/{port}/link": {
		"get": {summary: "Get a link that opens a box port on the preview origin (boxes:write)", query: withWake(), resp: ty[previewLinkHTTPResponse]()},
	},
	"/v1/boxes/{id}/desktop/link": {
		"get": {
			summary:     "Get a link that opens a box's desktop in a browser (boxes:write)",
			description: "A preview link at an address browsers treat as secure, which the desktop's page needs: HTTPS, or <port>.<box>.localhost for an SSH tunnel. Refused (409) with no_desktop for a box without one, and with needs_https when this machine has no such address.",
			query:       withWake(),
			resp:        ty[previewLinkHTTPResponse](),
		},
	},
	"/v1/boxes/{id}/desktop": {
		"post": {
			summary:     "See and use a box's desktop (exec)",
			description: "Passes one call to CUA's driver 0.91.1 in the box and returns its answer: apps lists the programs with a window and selects one, computer returns a picture of its window, its controls and a view, and acts on that view. The arguments and the texts are the driver's own: https://github.com/trycua/cua/tree/main/libs/cua-driver. Everyone who calls this for a box shares one driver, which stops after 10 minutes without a call, and when the box sleeps or hutchd restarts; actions on any view but its last are refused, with nothing sent: with is_error, or with 409 when the session isn't the current one. A call that takes over a minute is stopped (503). What's on the screen is untrusted input. Refused (409) with no_desktop for a box without one.",
			query:       withWake(), body: ty[desktopHTTPRequest](), resp: ty[desktopHTTPResponse](),
		},
	},
	"/v1/boxes/{id}/desktop/screenshot": {
		"get": {
			summary:     "A picture of a box's whole screen (boxes:read)",
			description: "It never wakes the box (409 box_asleep), and isn't use of it: a page that asks for it again and again doesn't keep the box awake. Refused (409) with no_desktop for a box without a desktop.",
			query:       []apiParam{qInt("max_size", "Make its longer side at most this many pixels; the screen's own size without it")}, media: "image/png",
		},
	},
	"/v1/boxes/{id}/desktop/install": {
		"post": {
			async:       true,
			summary:     "Add a desktop to a running box that has none (exec)",
			description: "Installs what a template with desktop = true has, leaving what runs in the box alone; a box that has a desktop is left as it is. It needs an image with apt-get, 2 GB of memory, 500 MB of free disk, and a network that reaches github.com and the image's package mirrors. One that failed or was cut off can be sent again.",
			query:       withWake(streamParam), resp: ty[opDoneHTTPResponse](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent](),
		},
	},
	"/v1/boxes/{id}/ports/{port}/shares": {
		"post": {
			summary:     "Share a box port: a revocable link on an address of its own that opens only this port, for anyone who has it, until it expires",
			description: "The link's key is returned only here. Opening the link gives the browser a cookie for this box port alone, with no access to /v1 or the console; a request through it wakes an asleep box. The link stays on one port of the lead, machine_port, for as long as it lasts: a tunnel or proxy for it points there. Refused (403 inbound_locked) while the box's inbound is locked.",
			body:        ty[shareCreateHTTPRequest](),
			status:      http.StatusCreated,
			resp:        ty[api.ShareCreateResult](),
			other:       map[int]string{http.StatusForbidden: "The box's inbound is locked"},
		},
	},
	"/v1/boxes/{id}/shares": {
		"get": {summary: "List a box's live share links (never their keys)", resp: ty[[]api.PortShare]()},
	},
	"/v1/boxes/{id}/shares/{share}": {
		"delete": {summary: "Revoke a share link and every browser grant it made", resp: ty[deletedHTTPResponse]()},
	},

	"/v1/boxes/{id}/workspace/list": {
		"get": {summary: "List a directory under /workspace", query: withWake(pathParam), resp: ty[workspaceListing]()},
	},
	"/v1/boxes/{id}/workspace/file": {
		"get": {summary: "Read a /workspace file with its revision", query: withWake(pathParam), resp: ty[workspaceFile]()},
		"put": {
			summary: "Save a /workspace file atomically if its revision is unchanged: JSON {path, content, base_revision, overwrite} for text, or raw bytes with Content-Type application/octet-stream and path, base_revision and overwrite as query parameters (up to 32 MiB)",
			query:   withWake(pathParam, q("base_revision", "The revision it was opened at, for a raw upload"), qBool("overwrite", "Save whatever changed, for a raw upload")),
			body:    ty[workspaceWriteRequest](), rawBody: true, resp: ty[workspaceSavedHTTPResponse](),
			other: map[int]string{http.StatusConflict: "Changed since it was opened", http.StatusRequestEntityTooLarge: "Raw upload over 32 MiB"},
		},
		"delete": {summary: "Delete a /workspace file, or a folder with recursive=1", query: withWake(pathParam, q("base_revision", "Refuse if the file changed since this revision"), qBool("recursive", "Delete a folder and what's in it")), resp: ty[workspaceDeletedHTTPResponse]()},
	},
	"/v1/boxes/{id}/workspace/stat": {
		"get": {summary: "Read a /workspace file's size and revision without its content", query: withWake(pathParam), resp: ty[workspaceStat]()},
	},
	"/v1/boxes/{id}/workspace/download": {
		"get": {summary: "Download a /workspace file as an attachment", query: withWake(pathParam), media: mediaBinary},
	},
	"/v1/boxes/{id}/workspace/mkdir": {
		"post": {summary: "Create a /workspace folder", query: withWake(), body: ty[workspacePathRequest](), resp: ty[workspacePathHTTPResponse]()},
	},
	"/v1/boxes/{id}/workspace/rename": {
		"post": {summary: "Rename or move a /workspace entry", query: withWake(), body: ty[workspacePathRequest](), resp: ty[workspaceRenamedHTTPResponse]()},
	},

	"/v1/boxes/{id}/git/status": {
		"get": {summary: "Branch, upstream, ahead/behind and staged, unstaged, untracked and conflicted files in /workspace", query: gitQuery(), resp: ty[gitStatus]()},
	},
	"/v1/boxes/{id}/git/diff": {
		"get": {summary: "One file's diff (mode=staged, unstaged or untracked), or mode=all against HEAD", query: gitQuery(q("mode", "staged, unstaged, untracked or all"), q("path", "The file; not for all")), resp: ty[gitDiffHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/branches": {
		"get": {summary: "Local branches with their upstreams", query: gitQuery(), resp: ty[[]gitBranch]()},
	},
	"/v1/boxes/{id}/git/pr-draft": {
		"get": {summary: "Draft a pull request title and body from the branch's commits against a base", query: gitQuery(q("base", "The base branch")), resp: ty[prDraft]()},
	},
	"/v1/boxes/{id}/git/log": {
		"get": {summary: "Commit log of the current branch", query: gitQuery(q("ref", "Another branch or commit's log"), q("path", "Only commits that change this path"), qInt("limit", "How many"), qInt("skip", "How many to skip, to page")), resp: ty[gitLogHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/pr": {
		"get": {summary: "The pull request for the current branch (needs gh)", query: gitQuery(q("branch", "Another branch's"), qBool("cached", "The last answer, without asking GitHub")), resp: ty[prAnswer]()},
	},
	"/v1/boxes/{id}/git/stashes": {
		"get": {summary: "List stashes", query: gitQuery(), resp: ty[[]gitStash]()},
	},
	"/v1/boxes/{id}/git/stashes/{n}": {
		"get": {summary: "One stash's diff", query: gitQuery(), resp: ty[gitDiffHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/blob": {
		"get": {summary: "An image file as one version of the repository has it", query: gitQuery(q("path", "The file"), q("rev", "A commit, index or worktree")), media: "image/*"},
	},
	"/v1/boxes/{id}/git/blame": {
		"get": {summary: "Blame for a file", query: gitQuery(q("path", "The file"), q("rev", "A commit or HEAD; none for the file as it is now")), resp: ty[gitBlameHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/text": {
		"get": {summary: "A text file as one version of the repository has it", query: gitQuery(q("path", "The file"), q("rev", "A commit, index or worktree")), resp: ty[gitTextHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/compare": {
		"get": {summary: "The diff between two commits (from, to)", query: gitQuery(q("from", "The older commit"), q("to", "The newer commit")), resp: ty[gitDiffHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/commits/{sha}": {
		"get": {summary: "One commit's message and diff, or one file's change in it with path", query: gitQuery(q("path", "Only this file's change")), resp: ty[gitCommitDetail]()},
	},
	"/v1/boxes/{id}/git/apply": {
		"post": {summary: "Stage, unstage or discard part of a file from a patch of the hunks or lines picked", query: gitQuery(), body: ty[gitApplyRequest](), resp: ty[gitApplyHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/worktrees": {
		"get":  {summary: "List git worktrees in /workspace", query: gitQuery(), resp: ty[[]gitWorktree]()},
		"post": {summary: "Add a git worktree", query: gitQuery(), body: ty[worktreeAddRequest](), resp: ty[gitWorktreeAddHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/worktrees/remove": {
		"post": {summary: "Remove a git worktree (force discards uncommitted changes)", query: gitQuery(), body: ty[worktreeRemoveRequest](), resp: ty[gitWorktreesHTTPResponse]()},
	},
	"/v1/boxes/{id}/git/{op}": {
		"post": {
			summary: "stage, unstage, discard, commit, branch, switch, fetch, pull (fast-forward only) or push (never forced)",
			query:   gitQuery(), body: ty[gitActionRequest](), resp: ty[gitActionHTTPResponse](),
			other: map[int]string{http.StatusUnprocessableEntity: "Git refused; its message"},
		},
	},

	"/v1/operations": {
		"get": {
			summary:     "List long box operations: running ones, or with all, the ended ones still kept too",
			description: "A move, resize, desktop install, template build or publish, or environment setup runs on hutchd's own lifetime: the request that started it ending, or its caller disconnecting, doesn't stop it. An operation's state is running, done, failed, canceled, or interrupted (hutchd stopped before it finished). Ended ones are kept for 24 hours, and the newest 20 of each environment's template work (setup, template box, build, publish, doctor) however old.",
			query:       []apiParam{qBool("all", "Include the ended ones still kept"), q("environment", "Only this environment's template work: its ID, slug or root repository")},
			resp:        ty[[]api.Operation](),
		},
	},
	"/v1/operations/{id}": {
		"get": {
			summary:     "Read an operation, or with Accept: text/event-stream follow it again",
			description: "The event stream replays the output kept (the last 256 KiB), then follows it live, then ends with done (its result) or error, as the request that started it did. After hutchd restarts, only an environment's template work still has its output.",
			resp:        ty[api.Operation](), media: mediaSSE, events: opEvents, event: ty[opStreamEvent](),
			other: map[int]string{http.StatusNotFound: "No such operation, or it is no longer kept"},
		},
	},
	"/v1/operations/{id}/cancel": {
		"post": {
			summary: "Cancel a running operation through its own cancel path, and wait briefly for it to stop",
			resp:    ty[api.Operation](),
			other:   map[int]string{http.StatusConflict: "The operation isn't running"},
		},
	},
	"/v1/operations/{id}/give-up": {
		"post": {
			summary: "Cancel a box create only while it is queued for room",
			resp:    ty[api.Operation](),
			other:   map[int]string{http.StatusConflict: "The operation isn't queued for room to create a box"},
		},
	},
	"/v1/events": {
		"get": {summary: "Subscribe to live box/worker/thread events over SSE", media: mediaSSE, events: apiEvents, event: ty[api.Event]()},
	},
	"/v1/bucket": {
		"get": {summary: "Read backup bucket status and protection settings without credentials (admin)", resp: ty[api.BucketInfo]()},
		"put": {
			summary:     "Add a backup bucket, or change to another (admin)",
			description: "The bucket must be empty. Setup tries what Hutch does to a bucket, then writes the machine's keys, wrapped by the recovery passphrase (at least 12 characters), and a first backup; only then does the machine use it. A setup that was cut off is carried on by sending the same request again. With replace, the machine changes from its bucket to this one and hutchd restarts; the old bucket is kept as it is, and has the only backup of each box until that box is uploaded again.",
			body:        ty[api.BucketSetParams](), resp: ty[api.BucketInfo](),
			other: map[int]string{http.StatusConflict: "The machine already has a bucket and replace is not set, or something is in the way: blockers lists each"},
		},
		"delete": {summary: "Disconnect the backup bucket (admin)", description: "Nothing is deleted from the bucket. The machine must be the only one; hutchd restarts.", resp: ty[api.BucketInfo](), other: map[int]string{http.StatusConflict: "The machine has no bucket, or something is in the way: blockers lists each"}},
	},
	"/v1/bucket/key": {
		"put": {
			summary: "Replace the access key for the backup bucket (admin)",
			body:    ty[api.BucketKeyParams](), resp: ty[api.BucketInfo](),
			other: map[int]string{http.StatusConflict: "The machine has no bucket"},
		},
	},
	"/v1/bucket/passphrase": {
		"put": {
			summary:     "Change the recovery passphrase (admin)",
			description: "The old passphrase isn't needed. Bucket details saved on computers still open with it, and a bucket with versioning on keeps the key locked with it in older versions.",
			body:        ty[api.BucketPassphraseParams](), resp: ty[api.BucketInfo](),
			other: map[int]string{http.StatusConflict: "The machine has no bucket, or the bucket isn't this machine's"},
		},
	},
	"/v1/bucket/passphrase/check": {
		"post": {
			summary: "Check whether a recovery passphrase is the right one (admin)",
			body:    ty[api.BucketPassphraseParams](), resp: ty[api.BucketPassphraseCheck](),
			other: map[int]string{http.StatusConflict: "The machine has no bucket", http.StatusTooManyRequests: "A passphrase is being checked already"},
		},
	},
	"/v1/gc": {
		"post": {
			summary:     "Preview or run backup bucket garbage collection (admin)",
			description: "Set dry_run to true to preview without modifying the bucket, or false to recalculate and delete eligible backup manifests and unreferenced chunks. Chunk deletion honors gc.grace. Pruned and pruned_bytes count manifests, and deleted and bytes count chunks. Counts exclude internal maintenance of versioned backup head records.",
			body:        ty[gcHTTPRequest](), resp: ty[api.GCResult](),
		},
	},
	"/v1/config": {
		"get": {summary: "Read machine and user configuration documents", resp: ty[api.Configs]()},
		"put": {summary: "Validate and save a configuration document", body: ty[api.ConfigPutParams](), resp: ty[api.ConfigDoc](), other: map[int]string{http.StatusConflict: "Changed since it was read"}},
	},
	"/v1/config/explain": {
		"get": {
			summary: "Resolve effective configuration values and their source layers (admin)",
			query: []apiParam{
				q("environment", "Registered environment ID or slug"),
				q("machine", "Enrolled machine name or worker ID"),
			},
			resp: ty[api.ConfigExplainResult](),
		},
	},
	"/v1/config/user/{key}": {
		"put":    {summary: "Set one key of your config, as hutch config set does, like autonomy (admin)", body: ty[configSetHTTPRequest](), resp: ty[api.ConfigDoc]()},
		"delete": {summary: "Remove one key from your config, so the layers below it apply (admin)", resp: ty[api.ConfigDoc]()},
	},
	"/v1/config/machine/{key}": {
		"put":    {summary: "Set one key of the machine config, keeping its comments, as hutch config set --machine does (admin)", query: []apiParam{onParam}, body: ty[configSetHTTPRequest](), resp: ty[api.ConfigDoc]()},
		"delete": {summary: "Remove one key from the machine config (admin)", query: []apiParam{onParam}, resp: ty[api.ConfigDoc]()},
	},
	"/v1/config/validate": {
		"post": {summary: "Validate a configuration document without saving it (admin)", body: ty[configValidateHTTPRequest](), resp: ty[configValidateHTTPResponse]()},
	},
	"/v1/github/oauth": {
		"post": {summary: "Start a GitHub device sign-in (admin)", resp: ty[api.AuthOAuthStartResult]()},
	},
	"/v1/github/accounts": {
		"get":  {summary: "List GitHub accounts and which is the main one (no secrets returned) (admin)", resp: ty[api.GitHubAccounts]()},
		"post": {summary: "Sign in to a GitHub account with a token, or replace its login; POST /v1/github/oauth uses a code instead (admin)", body: ty[githubAddHTTPRequest](), status: http.StatusCreated, resp: ty[api.GitHubSignIn]()},
	},
	"/v1/github/accounts/{login}": {
		"patch":  {summary: "Set a GitHub account's commit name and email (admin)", body: ty[githubUpdateHTTPRequest](), resp: ty[api.GitHubAccount]()},
		"delete": {summary: "Sign out of a GitHub account; not one environments use or boxes were given, nor the main one while there are others (admin)", resp: ty[githubRemovedHTTPResponse]()},
	},
	"/v1/github/accounts/{login}/main": {
		"post": {summary: "Make a GitHub account the main one, which new environments and boxes without an environment use unless another is named (admin)", resp: ty[api.GitHubAccounts]()},
	},
	"/v1/credential-profiles": {
		"get":  {summary: "List credential profiles and which is the default (admin)", resp: ty[api.CredentialProfilesResult]()},
		"post": {summary: "Create a credential profile, optionally copying another's API keys, providers and defaults; OAuth logins are never copied (admin)", body: ty[api.ProfileParams](), resp: ty[api.CredentialProfile]()},
	},
	"/v1/credential-profiles/{name}": {
		"patch":  {summary: "Rename a credential profile or set its default agent and models (admin)", body: ty[profileUpdateHTTPRequest](), resp: ty[api.CredentialProfile]()},
		"delete": {summary: "Delete a credential profile and its logins; not the default, nor one boxes or environments take (admin)", resp: ty[profileRemovedHTTPResponse]()},
	},
	"/v1/credential-profiles/{name}/default": {
		"post": {summary: "Make a credential profile the default (admin)", resp: ty[api.CredentialProfilesResult]()},
	},
	"/v1/auth/usage": {
		"get": {summary: "Agent subscription usage per login (admin)", resp: ty[api.AuthUsageResult]()},
	},
	"/v1/keys/identity": {
		"get": {summary: "Read the machine's issuer and public JSON Web Key Set for verifying box identities (admin)", resp: ty[keys.PublicIdentity]()},
	},
	"/v1/auth/oauth/{id}": {
		"get":    {summary: "Poll an OAuth login; a finished one is reported once (admin)", resp: ty[oauthStatus]()},
		"delete": {summary: "Cancel an OAuth login (admin)", resp: ty[oauthCancelHTTPResponse]()},
	},
	"/v1/auth/oauth/{id}/complete": {
		"post": {summary: "Finish a PKCE login with the pasted redirect URL or code (admin)", body: ty[oauthCompleteHTTPRequest](), resp: ty[api.AuthEntry]()},
	},
	"/v1/user": {
		"get": {summary: "Read the user layer: agent adapters, skills, MCP servers and git identity (admin)", resp: ty[userView]()},
	},
	"/v1/user/file": {
		"get": {summary: "Read one user-layer config file's text; sealed values are not in it (admin)", query: []apiParam{q("adapter", "The agent adapter"), q("path", "The file")}, resp: ty[userFileHTTPResponse]()},
	},
	"/v1/sessions": {
		"get":    {summary: "List the browsers signed in to the console (admin)", resp: ty[[]api.BrowserSession]()},
		"delete": {summary: "Sign every browser out, the caller's too (admin)", resp: ty[sessionsEndedHTTPResponse]()},
	},
	"/v1/sessions/{id}": {
		"delete": {summary: "Sign one browser out (admin)", resp: ty[sessionsEndedHTTPResponse]()},
	},
	"/v1/tokens": {
		"get":  {summary: "List API keys", query: []apiParam{q("box", "Only tokens that can reach this box")}, resp: ty[[]api.APIToken]()},
		"post": {summary: "Create a scoped API token (optionally restricted to boxes or an environment)", body: ty[api.TokenCreateParams](), status: http.StatusCreated, resp: ty[api.TokenCreateResult]()},
	},
	"/v1/tokens/{id}": {
		"delete": {summary: "Revoke an API token", resp: ty[deletedHTTPResponse]()},
	},
	"/v1/notify/test": {
		"post": {
			summary:     "Send a test notification now, once (admin)",
			description: "Runs notify.command with a test event, when it's set, and sends a Web Push to every subscribed device. Expired subscriptions (404 or 410 from the push service) are dropped.",
			resp:        ty[api.NotifyTestResult](),
			other:       map[int]string{http.StatusBadRequest: "notify.command is empty and no device is subscribed to push"},
		},
	},
	"/v1/push": {
		"get": {
			summary:     "Web Push setup: the VAPID public key and the subscribed devices (admin)",
			description: "The key pair is made on first use and kept sealed in the lead's database; only the public key is returned. A device's subscription keys and endpoint are never returned.",
			resp:        ty[api.PushInfo](),
		},
	},
	"/v1/push/devices": {
		"post": {
			summary:     "Subscribe a device to Web Push (admin)",
			description: "Takes a browser's PushSubscription (as its toJSON() gives it) and a name. Subscribing the same endpoint again replaces its keys and name. Attention and finished alerts, and test notifications, are pushed to every subscribed device. The endpoint must be https and public.",
			body:        ty[api.PushSubscribeParams](),
			resp:        ty[api.PushDevice](),
			other:       map[int]string{http.StatusConflict: "100 devices are subscribed already"},
		},
	},
	"/v1/push/devices/{id}": {
		"delete": {summary: "Unsubscribe a device from Web Push (admin)", resp: ty[deletedHTTPResponse]()},
	},
	"/v1/webhooks": {
		"get":  {summary: "List webhook endpoints and their last delivery (admin, every box)", resp: ty[[]api.Webhook]()},
		"post": {summary: "Add a webhook endpoint; its secret is returned only here (admin, every box)", body: ty[api.WebhookAddParams](), status: http.StatusCreated, resp: ty[api.WebhookAddResult]()},
	},
	"/v1/webhooks/{id}": {
		"delete": {summary: "Remove a webhook endpoint (admin, every box)", resp: ty[deletedHTTPResponse]()},
	},
	"/v1/webhooks/{id}/test": {
		"post": {summary: "Send a webhook endpoint a test event now, once (admin, every box)", resp: ty[api.Webhook]()},
	},

	"/mcp": {
		"post":   {summary: "MCP Streamable HTTP JSON-RPC 2.0 endpoint", body: ty[map[string]any](), resp: ty[map[string]any]()},
		"get":    {summary: "MCP Streamable HTTP GET endpoint", status: http.StatusMethodNotAllowed},
		"delete": {summary: "MCP Streamable HTTP session termination", status: http.StatusNoContent},
	},
}

var pathParamRE = regexp.MustCompile(`\{([^}]+)\}`)

func openAPISpec(s *schemaSet) map[string]any {
	paths := slices.Sorted(maps.Keys(apiOps))
	built := map[string]map[string]map[string]any{}
	// Responses first, so a type also used as a request names that schema Input.
	for _, p := range paths {
		built[p] = map[string]map[string]any{}
		for m, op := range apiOps[p] {
			built[p][m] = op.operation(s, p)
		}
	}
	s.request = true
	for _, p := range paths {
		for m, op := range apiOps[p] {
			if op.body == nil {
				continue
			}
			content := map[string]any{"application/json": map[string]any{"schema": s.schema(op.body)}}
			if op.rawBody {
				content[mediaBinary] = map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}
			}
			built[p][m]["requestBody"] = map[string]any{"content": content}
		}
	}
	s.components["Error"] = map[string]any{
		"type":     "object",
		"required": []string{"error", "code"},
		"properties": map[string]any{
			"error": map[string]any{"type": "string"},
			"code":  map[string]any{"type": "string", "description": "invalid, unauthorized, forbidden, not_found, conflict, too_large, rate_limited, unavailable, internal, or a more specific code such as box_asleep or git_failed"},
		},
	}
	pathsOut := map[string]any{}
	for p, ops := range built {
		m := map[string]any{}
		for k, v := range ops {
			m[k] = v
		}
		pathsOut[p] = m
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "Hutch Control Plane API",
			"version": version.String(),
		},
		"components": map[string]any{
			"schemas": s.components,
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"},
			},
		},
		"security": []map[string]any{{"bearerAuth": []string{}}},
		"paths":    pathsOut,
	}
}

func (op apiOp) operation(s *schemaSet, path string) map[string]any {
	o := map[string]any{"summary": op.summary}
	if op.description != "" {
		o["description"] = op.description
	}
	if op.public {
		o["security"] = []any{}
	}
	var params []any
	for _, m := range pathParamRE.FindAllStringSubmatch(path, -1) {
		params = append(params, map[string]any{"name": m[1], "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
	}
	if op.idempotent {
		params = append(params, idempotencyKeyParam)
	}
	if op.async {
		params = append(params, preferAsyncParam)
	}
	for _, p := range op.query {
		param := map[string]any{"name": p.name, "in": "query", "schema": map[string]any{"type": p.typ}, "description": p.doc}
		if p.required {
			param["required"] = true
		}
		params = append(params, param)
	}
	if len(params) > 0 {
		o["parameters"] = params
	}

	status := op.status
	if status == 0 {
		status = http.StatusOK
	}
	content := map[string]any{}
	switch {
	case op.resp != nil:
		content["application/json"] = map[string]any{"schema": s.schema(op.resp)}
	case op.oneOf != nil:
		var alts []any
		for _, t := range op.oneOf {
			alts = append(alts, s.schema(t))
		}
		content["application/json"] = map[string]any{"schema": map[string]any{"oneOf": alts}}
	}
	desc := http.StatusText(status)
	switch op.media {
	case "", mediaWS:
		if op.media == mediaWS {
			desc = "WebSocket stream"
		}
	case mediaSSE:
		schema := map[string]any{"type": "string", "description": "Server-sent events"}
		if op.event != nil {
			schema["x-event-data"] = s.schema(op.event)
		}
		if len(op.events) > 0 {
			schema["x-events"] = op.events
		}
		content[mediaSSE] = map[string]any{"schema": schema}
	default:
		content[op.media] = map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}
	}
	resp := map[string]any{"description": desc}
	if len(content) > 0 {
		resp["content"] = content
	}
	responses := map[string]any{
		strconv.Itoa(status): resp,
		"default": map[string]any{
			"description": "Error",
			"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Error"}}},
		},
	}
	for code, t := range op.alt {
		responses[strconv.Itoa(code)] = map[string]any{
			"description": http.StatusText(code),
			"content":     map[string]any{"application/json": map[string]any{"schema": s.schema(t)}},
		}
	}
	if op.async {
		started := ty[api.OperationStarted]()
		if op.resp == ty[opDoneHTTPResponse]() {
			started = op.resp
		}
		responses[strconv.Itoa(http.StatusAccepted)] = map[string]any{
			"description": "With Prefer: respond-async, the operation that does the work",
			"content":     map[string]any{"application/json": map[string]any{"schema": s.schema(started)}},
		}
	}
	if op.idempotent {
		responses[strconv.Itoa(http.StatusUnprocessableEntity)] = map[string]any{"description": "The Idempotency-Key was used with a different body"}
	}
	for code, d := range op.other {
		responses[strconv.Itoa(code)] = map[string]any{"description": d}
	}
	o["responses"] = responses
	return o
}

var openAPIJSON = sync.OnceValue(func() []byte {
	b, err := json.Marshal(openAPISpec(newSchemaSet()))
	if err != nil {
		panic(err)
	}
	return b
})

func (s *Server) httpOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(openAPIJSON())
}
