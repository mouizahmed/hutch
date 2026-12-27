package mcpserver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// ProtocolVersion is the MCP protocol version implemented by this server.
const ProtocolVersion = "2025-03-26"

// MachineInfo describes a placement target and its last known capacity.
type MachineInfo struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Online            bool     `json:"online"`
	Lead              bool     `json:"lead"`
	Draining          bool     `json:"draining"`
	Runtime           string   `json:"runtime"`
	CPUs              int      `json:"cpus"`
	MemFreeMiB        int      `json:"mem_free_mib"`
	DiskFreeBytes     int64    `json:"disk_free_bytes"`
	Load1             *float64 `json:"load_1m,omitempty"`
	MemPressureSome10 *float64 `json:"mem_pressure_some10,omitempty"`
}

// BoxInfo describes a Hutch sandbox.
type BoxInfo struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Creating    string `json:"creating,omitempty"` // as api.Box.Creating
	Machine     string `json:"machine,omitempty"`
	Worker      string `json:"worker,omitempty"`
	Image       string `json:"image,omitempty"`
	Environment string `json:"environment,omitempty"`
	Profile     string `json:"profile,omitempty"` // the credential profile its logins come from
	GitHub      string `json:"github,omitempty"`  // the GitHub account it uses
	Branch      string `json:"branch,omitempty"`
	VCPUs       int    `json:"vcpus,omitempty"`
	MemMiB      int    `json:"mem_mib,omitempty"`
	Changes     int    `json:"changes,omitempty"`
	Unpushed    int    `json:"unpushed,omitempty"`
	// Expires is when the box is removed, for one created with a ttl.
	Expires *time.Time `json:"expires,omitempty"`
	// Warnings are what failed or was skipped when the box was set up.
	Warnings []string `json:"warnings,omitempty"`
}

// ProfileInfo is a credential profile: what a box that takes it runs when a
// thread names no agent or model. Its logins aren't listed.
type ProfileInfo struct {
	Name         string            `json:"name"`
	Default      bool              `json:"default,omitempty"`
	DefaultAgent string            `json:"default_agent"`
	Models       map[string]string `json:"models,omitempty"`
}

// OperationInfo is a long box operation hutchd runs on its own: a move, a
// resize, a template build. Its state is running, done, failed, canceled, or
// interrupted (hutchd stopped before it finished).
type OperationInfo struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Box  string `json:"box,omitempty"`
	// Environment is set for work on its template.
	Environment string          `json:"environment,omitempty"`
	State       string          `json:"state"`
	Started     time.Time       `json:"started"`
	Ended       *time.Time      `json:"ended,omitempty"`
	Waiting     string          `json:"waiting,omitempty"`
	Progress    string          `json:"progress,omitempty"`
	Error       string          `json:"error,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
}

// CreateBoxRequest specifies parameters for creating a new sandbox.
type CreateBoxRequest struct {
	ID          string `json:"id,omitempty"`
	Environment string `json:"environment,omitempty"`
	Image       string `json:"image,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Worker      string `json:"worker,omitempty"`
	VCPUs       int    `json:"vcpus,omitempty"`
	MemMiB      int    `json:"mem_mib,omitempty"`
	// DiskBytes, From, WorkFrom, FromWorktree, Egress, Domains, Thread and DryRun are POST /v1/boxes's
	// fields of the same names.
	DiskBytes    int64    `json:"disk_bytes,omitempty"`
	From         string   `json:"from,omitempty"`
	WorkFrom     string   `json:"work_from,omitempty"`
	FromWorktree string   `json:"from_worktree,omitempty"`
	Egress       string   `json:"egress,omitempty"`
	Domains      []string `json:"domains,omitempty"`
	// Credentials are the logins to grant: unset all (a fork keeps its source's), [] none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile they come from.
	Profile string           `json:"profile,omitempty"`
	Thread  *CreateBoxThread `json:"thread,omitempty"`
	DryRun  bool             `json:"dry_run,omitempty"`
	TTL     string           `json:"ttl,omitempty"`
	// IdempotencyKey makes a retried call return the first call's box instead
	// of making another; see POST /v1/boxes's Idempotency-Key header.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// CreateBoxesRequest is hutch_create_boxes: CreateBoxRequest's fields, with ID
// as the names' prefix, and how many to make.
type CreateBoxesRequest struct {
	CreateBoxRequest
	Count int `json:"count"`
}

// CreateBoxesResult is what became of each sandbox, in order.
type CreateBoxesResult struct {
	Boxes []CreatedBoxResult `json:"boxes"`
}

// CreatedBoxResult is one sandbox of a CreateBoxesResult.
type CreatedBoxResult struct {
	Name  string           `json:"name"`
	Box   *CreateBoxResult `json:"box,omitempty"`
	Error string           `json:"error,omitempty"`
}

// CreateBoxThread is the terminal to start once the box exists: an agent
// (with an optional prompt, model and provider) or a command.
type CreateBoxThread struct {
	Agent    string `json:"agent,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Cmd      string `json:"cmd,omitempty"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// CreateBoxResult is the created box and the terminal started in it. A failed
// terminal leaves the box in place and is reported in ThreadError.
type CreateBoxResult struct {
	BoxInfo
	Thread      *ThreadInfo `json:"thread,omitempty"`
	ThreadError string      `json:"thread_error,omitempty"`
	// Withheld is what the environment's hutch.toml asks for and the box didn't get.
	Withheld []api.ConfigSetting `json:"withheld,omitempty"`
}

// ExecRequest specifies a command to run inside a sandbox.
type ExecRequest struct {
	Box     string   `json:"box"`
	Command string   `json:"command,omitempty"` // run via sh -lc if Argv is empty
	Argv    []string `json:"argv,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	User    string   `json:"user,omitempty"`
	// Env and Stdin are never stored or logged.
	Env     map[string]string `json:"env,omitempty"`
	Stdin   string            `json:"stdin,omitempty"`
	Timeout int               `json:"timeout,omitempty"` // seconds
	Detach  bool              `json:"detach,omitempty"`
}

// ExecResult holds the result of executing a command inside a sandbox.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
}

// CommandInfo is a detached command: its status, and its output up to a bound.
type CommandInfo struct {
	ID        string `json:"id"`
	Box       string `json:"box"`
	Status    string `json:"status"` // running, exited, timed_out or failed
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	Error     string `json:"error,omitempty"`
}

// RunAgentRequest specifies a headless agent invocation inside a sandbox.
type RunAgentRequest struct {
	Box       string `json:"box"`
	Prompt    string `json:"prompt"`
	Agent     string `json:"agent,omitempty"`
	Model     string `json:"model,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Autonomy  string `json:"autonomy,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Dir       string `json:"dir,omitempty"`
}

// RunAgentResult holds the output of a headless agent invocation.
type RunAgentResult struct {
	SessionID string   `json:"session_id,omitempty"`
	Text      string   `json:"text"`
	ToolsUsed []string `json:"tools_used,omitempty"`
	ExitCode  int      `json:"exit_code"`
	IsError   bool     `json:"is_error,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
}

// RunOnceRequest runs a command in a new box with Files copied into
// /workspace first, and removes the box afterwards unless Keep.
type RunOnceRequest struct {
	Command string            `json:"command,omitempty"` // run via sh -lc if Argv is empty
	Argv    []string          `json:"argv,omitempty"`
	Dir     string            `json:"dir,omitempty"` // under /workspace
	Env     map[string]string `json:"env,omitempty"`
	Timeout int               `json:"timeout,omitempty"` // seconds
	Files   map[string]string `json:"files,omitempty"`   // path under /workspace: content
	Keep    bool              `json:"keep,omitempty"`
	From    string            `json:"from,omitempty"`
	Image   string            `json:"image,omitempty"`
	Egress  string            `json:"egress,omitempty"`
	Domains []string          `json:"domains,omitempty"`
	// Credentials are the logins to grant: unset all (a fork keeps its source's), [] none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile they come from.
	Profile string `json:"profile,omitempty"`
}

// RunOnceResult is the command's result and the box it ran in.
type RunOnceResult struct {
	Box      string `json:"box"`
	Kept     bool   `json:"kept"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
	// Withheld is as CreateBoxResult's.
	Withheld []api.ConfigSetting `json:"withheld,omitempty"`
	Warnings []string            `json:"warnings,omitempty"`
}

// FileContent represents the contents of a file or directory listing in a sandbox.
type FileContent struct {
	Path    string   `json:"path"`
	IsDir   bool     `json:"is_dir,omitempty"`
	Content string   `json:"content,omitempty"`
	Entries []string `json:"entries,omitempty"`
}

// GitDiffResult holds git branch, status, and diff output for a sandbox.
type GitDiffResult struct {
	Branch string `json:"branch,omitempty"`
	Status string `json:"status"`
	Diff   string `json:"diff"`
}

// ForkBoxRequest copies a box, its disk and (for a running box) its memory as
// they are now, into a new box.
type ForkBoxRequest struct {
	Box    string `json:"box"`
	Name   string `json:"name,omitempty"`
	Branch string `json:"branch,omitempty"`
	Worker string `json:"worker,omitempty"`
	// VCPUs, MemMiB, Egress and Domains
	// are its fields of the same names.
	VCPUs   int      `json:"vcpus,omitempty"`
	MemMiB  int      `json:"mem_mib,omitempty"`
	Egress  string   `json:"egress,omitempty"`
	Domains []string `json:"domains,omitempty"`
	// TTL is CreateBoxRequest's, for the fork; it never takes its source's.
	TTL string `json:"ttl,omitempty"`
	// Credentials is CreateBoxRequest's, for the fork: unset keeps its source's.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile the fork takes: unset keeps its source's.
	Profile string `json:"profile,omitempty"`
	// IdempotencyKey is CreateBoxRequest's, for a fork.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// ThreadInfo is one of a box's threads: an agent (or, with no agent, a
// command) in a terminal, and whether it's working, waiting or exited.
type ThreadInfo struct {
	N      int    `json:"n"`
	Agent  string `json:"agent,omitempty"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state,omitempty"`
	Unread bool   `json:"unread,omitempty"`
	// Finished is how the agent's task last ended, until a message is sent
	// to it or someone works in its terminal.
	Finished *FinishedInfo `json:"finished,omitempty"`
}

// FinishedInfo is how an agent's task ended: verify passed, failed, pending
// (CI still running at verify.ci_timeout) or none (nothing checked), and how
// many times the checks ran.
type FinishedInfo struct {
	Verify   string `json:"verify"`
	Attempts int    `json:"attempts"`
}

// Thread states, as hutchd reports them.
const (
	ThreadWorking   = "working"
	ThreadWaiting   = "waiting"
	ThreadExited    = "exited"
	ThreadVerifying = "verifying"
)

// What hutch_wait waits for.
const (
	UntilIdle   = "idle"   // the thread, or every agent thread, has stopped working
	UntilExited = "exited" // the thread, or every agent thread, has exited
	// UntilFinished: the thread's task, or every agent thread's, has ended,
	// the verify loop settled, since a message was last sent to it.
	UntilFinished = "finished"
	UntilAsleep   = "asleep"
	UntilAwake    = "awake"
)

// WaitRequest blocks until a box or one of its threads reaches Until, or
// TimeoutSeconds pass.
type WaitRequest struct {
	Box            string `json:"box"`
	Thread         int    `json:"thread,omitempty"`
	Until          string `json:"until,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// WaitResult is the box and its threads when the wait ended.
type WaitResult struct {
	Box      BoxInfo      `json:"box"`
	Threads  []ThreadInfo `json:"threads"`
	Until    string       `json:"until"`
	Met      bool         `json:"met"`
	TimedOut bool         `json:"timed_out,omitempty"`
}

// EnvironmentRepo is one repository of an environment, as /v1/environments has it.
type EnvironmentRepo struct {
	Repo string `json:"repo"`
	Path string `json:"path,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

// CreateEnvironmentRequest is POST /v1/environments's fields of the same names.
type CreateEnvironmentRequest struct {
	Name     string            `json:"name,omitempty"`
	Slug     string            `json:"slug,omitempty"`
	Repos    []EnvironmentRepo `json:"repos,omitempty"`
	Recipe   map[string]string `json:"recipe,omitempty"`
	Isolated bool              `json:"isolated,omitempty"`
	Profile  string            `json:"profile,omitempty"`
	GitHub   string            `json:"github,omitempty"`
	Mode     string            `json:"mode,omitempty"`
}

// UpdateEnvironmentReposRequest sets an environment's repositories, adds one or
// removes the one at a path: exactly one of the three.
type UpdateEnvironmentReposRequest struct {
	Environment string            `json:"environment"`
	Repos       []EnvironmentRepo `json:"repos"`
	Add         *EnvironmentRepo  `json:"add,omitempty"`
	Remove      string            `json:"remove,omitempty"`
}

// WriteRecipeFileRequest saves one file of an environment's recipe.
type WriteRecipeFileRequest struct {
	Environment string `json:"environment"`
	Path        string `json:"path"`
	Text        string `json:"text"`
	SHA         string `json:"sha"`
}

// ImportRecipeRequest copies files into an environment's recipe, from a GitHub
// repository's .hutch/ or the environment's template box.
type ImportRecipeRequest struct {
	Environment string   `json:"environment"`
	Repo        string   `json:"repo"`
	Ref         string   `json:"ref"`
	TemplateBox bool     `json:"template_box"`
	Paths       []string `json:"paths"`
	Preview     bool     `json:"preview"`
}

// SaveSnapshotRequest saves a box as a snapshot.
type SaveSnapshotRequest struct {
	Box            string `json:"box"`
	Name           string `json:"name"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Backend abstracts Hutch operations exposed by the MCP server.
type Backend interface {
	// Route answers a /v1 request as the caller; one that starts an operation
	// answers with its ID at once.
	Route(ctx context.Context, method, target string, body []byte) (status int, reply []byte, err error)
	ListMachines(ctx context.Context) ([]MachineInfo, error)
	// ListModels is what GET /v1/models returns, for a credential profile
	// ("" is the default).
	ListModels(ctx context.Context, profile string) (any, error)
	ListProviders(ctx context.Context, profile string) (any, error)
	ListMCPServers(ctx context.Context, profile, environment string) (any, error)
	// ListProfiles is the credential profiles a box can take.
	ListProfiles(ctx context.Context) ([]ProfileInfo, error)
	SetMachineDraining(ctx context.Context, id string, draining bool) error
	ListBoxes(ctx context.Context) ([]BoxInfo, error)
	GetBox(ctx context.Context, id string) (BoxInfo, error)
	// ListOperations is the operations running, or with all, the ended ones
	// still kept too; with an environment, only the work on its template.
	ListOperations(ctx context.Context, all bool, environment string) ([]OperationInfo, error)
	GetOperation(ctx context.Context, id string) (OperationInfo, error)
	// CreateBox returns a CreateBoxResult, or the placement plan for a dry run.
	CreateBox(ctx context.Context, req CreateBoxRequest) (any, error)
	CreateBoxes(ctx context.Context, req CreateBoxesRequest) (any, error)
	WakeBox(ctx context.Context, id string) (BoxInfo, error)
	SleepBox(ctx context.Context, id string) (BoxInfo, error)
	PreviewDelete(ctx context.Context, kind, id string, version int) (api.DeletePlan, error)
	RemoveBox(ctx context.Context, id string, force bool) (pending string, err error)
	RemoveTemplateVersion(ctx context.Context, environment string, version int, force bool) (pending string, err error)
	UseTemplateVersion(ctx context.Context, environment string, version int, restoreRecipe bool) (any, error)
	// The snapshot methods are the /v1/snapshots routes.
	SaveSnapshot(ctx context.Context, req SaveSnapshotRequest) (any, error)
	ListSnapshots(ctx context.Context, box, environment string) (any, error)
	RemoveSnapshot(ctx context.Context, name string) (pending string, err error)
	// The environment methods are the /v1/environments routes of the same names.
	ListEnvironments(ctx context.Context) (any, error)
	GetEnvironment(ctx context.Context, environment string) (any, error)
	CreateEnvironment(ctx context.Context, req CreateEnvironmentRequest) (any, error)
	UpdateEnvironmentRepos(ctx context.Context, req UpdateEnvironmentReposRequest) (any, error)
	ApplyEnvironmentConfig(ctx context.Context, environment string, boxes []string) (any, error)
	// These are the routes under /v1/environments/{id}/recipe. Revision 0 is the newest.
	ReadRecipeFile(ctx context.Context, environment, path string, revision int) (any, error)
	WriteRecipeFile(ctx context.Context, req WriteRecipeFileRequest) (any, error)
	RecipeHistory(ctx context.Context, environment string) (any, error)
	RestoreRecipe(ctx context.Context, environment string, revision int) (any, error)
	ImportRecipe(ctx context.Context, req ImportRecipeRequest) (any, error)
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
	StartCommand(ctx context.Context, req ExecRequest) (CommandInfo, error)
	GetCommand(ctx context.Context, box, id string) (CommandInfo, error)
	RunAgent(ctx context.Context, req RunAgentRequest) (RunAgentResult, error)
	RunOnce(ctx context.Context, req RunOnceRequest) (RunOnceResult, error)
	ReadFile(ctx context.Context, box, path string) (FileContent, error)
	WriteFile(ctx context.Context, box, path, content string) error
	GitDiff(ctx context.Context, box string) (GitDiffResult, error)
	ForkBox(ctx context.Context, req ForkBoxRequest) (BoxInfo, error)
	// Watch calls state with the box and its threads now, then again each time
	// they change, until state returns true or ctx ends. It fails when the box
	// is removed.
	Watch(ctx context.Context, box string, state func(BoxInfo, []ThreadInfo) bool) error
}
