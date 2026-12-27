package mcpserver

import (
	"context"
	"net/http"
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

// CreateBoxesResult is what became of each sandbox, in order.
type CreateBoxesResult struct {
	Boxes []CreatedBoxResult `json:"boxes"`
}

// CreatedBoxResult is one sandbox of a CreateBoxesResult.
type CreatedBoxResult struct {
	Name        string           `json:"name"`
	Box         *CreateBoxResult `json:"box,omitempty"`
	Thread      *ThreadInfo      `json:"thread,omitempty"`
	ThreadError string           `json:"thread_error,omitempty"`
	Error       string           `json:"error,omitempty"`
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

// RunAgentResult holds the output of a headless agent invocation.
type RunAgentResult struct {
	SessionID string   `json:"session_id,omitempty"`
	Text      string   `json:"text"`
	ToolsUsed []string `json:"tools_used,omitempty"`
	ExitCode  int      `json:"exit_code"`
	IsError   bool     `json:"is_error,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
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

// Backend is what the MCP server asks of Hutch.
type Backend interface {
	// Route answers a /v1 request as the caller; one that starts an operation
	// answers with its ID at once.
	Route(ctx context.Context, method, target string, header http.Header, body []byte) (status int, reply []byte, err error)
	// ListProfiles is the credential profiles a box can take.
	ListProfiles(ctx context.Context) ([]ProfileInfo, error)
	// GitDiff and Watch check nothing: their tools ask the box's route first.
	GitDiff(ctx context.Context, box string) (GitDiffResult, error)
	// Watch calls state with the box and its threads now, then again each time
	// they change, until state returns true or ctx ends. It fails when the box
	// is removed.
	Watch(ctx context.Context, box string, state func(BoxInfo, []ThreadInfo) bool) error
}
