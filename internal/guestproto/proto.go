package guestproto

import (
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
)

// Version 2 added input to exec (Exec.Stdin); 3 gives every process the
// machine's environment (EnvPath), which points it at the keys proxy; 4 adds
// native persistent PTY thread management in hutch-guest (replacing tmux).
const (
	Version = 4
	Port    = 1024
)

// RequestType names what a Request asks the guest for.
type RequestType string

const (
	TypeHello   RequestType = "hello"
	TypeRestore RequestType = "restore"
	TypeExec    RequestType = "exec"
	TypePTY     RequestType = "pty"
	TypeStatus  RequestType = "status"
	TypeFiles   RequestType = "files"
	TypeDial    RequestType = "dial"
	TypeThread  RequestType = "thread"
	TypeAttach  RequestType = "attach"
)

// ResponseType names what a Response carries.
type ResponseType string

const (
	RespHello  ResponseType = "hello"
	RespOK     ResponseType = "ok"
	RespError  ResponseType = "error"
	RespStdout ResponseType = "stdout"
	RespStderr ResponseType = "stderr"
	RespExit   ResponseType = "exit"
	RespStatus ResponseType = "status"
	RespThread ResponseType = "thread"
)

type Request struct {
	Type    RequestType   `json:"type"`
	Version int           `json:"version"`
	Restore *Restore      `json:"restore,omitempty"`
	Exec    *Exec         `json:"exec,omitempty"`
	PTY     *PTY          `json:"pty,omitempty"`
	Files   *Files        `json:"files,omitempty"`
	Dial    *Dial         `json:"dial,omitempty"`
	Status  *StatusParams `json:"status,omitempty"`
	Thread  *ThreadOp     `json:"thread,omitempty"`
	Attach  *Attach       `json:"attach,omitempty"`
}

// ThreadOpKind is what a ThreadOp does to a thread.
type ThreadOpKind string

const (
	ThreadNew    ThreadOpKind = "new"
	ThreadRm     ThreadOpKind = "rm"
	ThreadRename ThreadOpKind = "rename"
	ThreadResume ThreadOpKind = "resume"
	ThreadSend   ThreadOpKind = "send"
)

// ThreadOp manages persistent PTY threads owned directly by hutch-guest.
type ThreadOp struct {
	Op       ThreadOpKind    `json:"op"`
	N        int             `json:"n,omitempty"`
	Argv     []string        `json:"argv,omitempty"`
	User     string          `json:"user,omitempty"`
	Dir      string          `json:"dir,omitempty"`
	Env      []string        `json:"env,omitempty"`
	Agent    string          `json:"agent,omitempty"`
	Autonomy agents.Autonomy `json:"autonomy,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
	Name     string          `json:"name,omitempty"`
	Created  int64           `json:"created,omitempty"`
	Rows     int             `json:"rows,omitempty"`
	Cols     int             `json:"cols,omitempty"`
	Message  string          `json:"message,omitempty"`
	Keep     bool            `json:"keep,omitempty"`
}

// Attach connects a streaming terminal client to a persistent thread PTY.
// After RespOK, hutch-guest replays scrollback and streams live output; the
// client sends InputStdin, InputResize, and InputVisibility frames.
type Attach struct {
	N          int    `json:"n"`
	Rows       int    `json:"rows"`
	Cols       int    `json:"cols"`
	Visibility string `json:"visibility,omitempty"` // "", HiddenAway, or HiddenOff
}

// StatusParams asks for the workspace's git status. Older guests ignore it.
type StatusParams struct {
	Git bool `json:"git,omitempty"`
}

// Files writes files atomically, owned by User (default dev).
type Files struct {
	User  string `json:"user,omitempty"`
	Files []File `json:"files"`
}

type File struct {
	// Path is absolute, or under the user's home with a "~/" prefix.
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Data []byte `json:"data"`
	// Merge deep-merges Data into the existing file instead of replacing it; the
	// format comes from the extension (.json or .toml).
	Merge bool `json:"merge,omitempty"`
}

// Dial connects to a TCP port on the guest's loopback. After the guest answers
// "ok", the connection carries the raw byte stream both ways.
type Dial struct {
	Port int `json:"port"`
}

type Restore struct {
	UnixNano int64  `json:"unix_nano"`
	BoxID    string `json:"box_id"`
	Hostname string `json:"hostname"`
	Seed     []byte `json:"seed,omitempty"`
}

type Exec struct {
	Argv []string `json:"argv"`
	User string   `json:"user,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	Env  []string `json:"env,omitempty"`
	// Stdin means the host sends the command's input as Input frames after the
	// request, ending with InputEOF.
	Stdin bool `json:"stdin,omitempty"`
}

// PTY starts a command on a pseudo-terminal. After the guest answers "ok", the
// host sends Input frames and the guest sends "stdout" frames, then "exit".
type PTY struct {
	Argv []string `json:"argv"`
	User string   `json:"user,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	Env  []string `json:"env,omitempty"`
	Term string   `json:"term,omitempty"`
	Rows int      `json:"rows"`
	Cols int      `json:"cols"`
}

// InputType names what an Input to a PTY carries.
type InputType string

const (
	InputStdin      InputType = "stdin"
	InputResize     InputType = "resize"
	InputEOF        InputType = "eof"
	InputVisibility InputType = "visibility"
)

type Input struct {
	Type       InputType `json:"type"`
	Data       []byte    `json:"data,omitempty"`
	Rows       int       `json:"rows,omitempty"`
	Cols       int       `json:"cols,omitempty"`
	Visibility string    `json:"visibility,omitempty"`
}

type Response struct {
	Type     ResponseType  `json:"type"`
	Version  int           `json:"version,omitempty"`
	Guest    string        `json:"guest,omitempty"`
	Error    string        `json:"error,omitempty"`
	Data     []byte        `json:"data,omitempty"`
	ExitCode int           `json:"exit_code,omitempty"`
	Status   *Status       `json:"status,omitempty"`
	Thread   *ThreadStatus `json:"thread,omitempty"`
}

// Status is what the guest knows about activity; hutchd adds CPU from the host.
type Status struct {
	Threads  []ThreadStatus `json:"threads"`
	Clients  int            `json:"clients"`  // attached tmux clients, any session
	Viewers  int            `json:"viewers"`  // those that keep the box awake: all but the TUI's off-screen views
	Sessions int            `json:"sessions"` // open exec and terminal sessions, but tmux clients
	Ports    []ListenPort   `json:"ports,omitempty"`
	Git      *GitStatus     `json:"git,omitempty"`
}

// GitStatus is /workspace's repository as it is now: the branch checked out (empty
// when detached), uncommitted and untracked files, and commits on no remote.
// Added and Removed count the lines of that work: everything since the last
// commit a remote has, committed or not, new files included.
type GitStatus struct {
	Branch   string `json:"branch"`
	Changes  int    `json:"changes"`
	Unpushed int    `json:"unpushed"`
	Added    int    `json:"added,omitempty"`
	Removed  int    `json:"removed,omitempty"`
}

// ListenPort is a listening TCP socket in the guest.
type ListenPort struct {
	Port     int  `json:"port"`
	Loopback bool `json:"loopback"` // bound to 127.0.0.1 or ::1 only
}

// ThreadStatus is what a thread's terminal shows, the same for every agent.
type ThreadStatus struct {
	N          int   `json:"n"`
	Dead       bool  `json:"dead"`
	LastOutput int64 `json:"last_output"` // unix seconds
	// LastInput is when a client showing it was last typed in (unix seconds).
	LastInput int64 `json:"last_input,omitempty"`
	// Bell: it rang the bell and has printed nothing since; BellAt is when it
	// last rang (unix seconds).
	Bell   bool  `json:"bell,omitempty"`
	BellAt int64 `json:"bell_at,omitempty"`
	// Redraw: its last output came right after its window was resized, the app
	// redrawing rather than working.
	Redraw bool `json:"redraw,omitempty"`
	// Viewed: a client shows it, other than a view the TUI keeps off screen.
	Viewed bool `json:"viewed,omitempty"`
	// What hutchd started in the window, from its tmux options: the agent (empty for
	// a command), its autonomy, the prompt's first line or the command, your name
	// for it, and when (unix seconds); and the terminal title its program sets.
	Agent    string          `json:"agent,omitempty"`
	Autonomy agents.Autonomy `json:"autonomy,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
	Name     string          `json:"name,omitempty"`
	Created  int64           `json:"created,omitempty"`
	Title    string          `json:"title,omitempty"`
	// Dir is where it started, and where a resume starts it again.
	Dir string `json:"dir,omitempty"`
}

// A thread's tmux window carries what hutchd started in it, so the box's tmux is
// the only record of its threads; the session carries the highest number used, so
// numbers aren't reused.
const (
	OptAgent    = "@hutch-agent"
	OptAutonomy = "@hutch-autonomy"
	OptPrompt   = "@hutch-prompt"
	OptName     = "@hutch-name"
	OptCreated  = "@hutch-created"
	OptLast     = "@hutch-last"
)

// ThreadsPath keeps the box's thread list on its disk, to recreate agent threads
// after a cold boot.
const ThreadsPath = "/var/lib/hutch-guest/threads.json"

// HiddenOption marks a tmux view session the TUI keeps: HiddenOff while it's off
// screen, which neither looks at its window nor keeps the box awake; HiddenAway
// while it's on screen in a terminal that isn't focused, which keeps the box
// awake without looking.
const (
	HiddenOption = "@hutch-hidden"
	HiddenOff    = "off"
	HiddenAway   = "away"
)

// ServicesPath lists a box's services, one shell command per line, run as dev by
// its init; a SIGHUP to PID 1 applies changes.
const ServicesPath = "/etc/hutch/services"

// EnvPath holds KEY=VALUE lines every process in the box gets: the machine's keys
// proxy and its CA. hutchd writes it.
const EnvPath = "/etc/hutch/env"

// InitStatusPath is where a box's init keeps what it runs: a list of ServiceStatus.
const InitStatusPath = "/run/hutch/init.json"

type ServiceStatus struct {
	Name  string    `json:"name"`
	PID   int       `json:"pid"`
	UID   int       `json:"uid"`
	Since time.Time `json:"since,omitzero"`
	Fails int       `json:"fails"`
}
