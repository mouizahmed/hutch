package guestproto

import (
	"errors"
	"time"

	"github.com/mouizahmed/hutch/internal/rpc"

	"github.com/mouizahmed/hutch/internal/agents"
)

// Version 2 added input to exec (Exec.Stdin); 3 gives every process the
// machine's environment (EnvPath), which points it at the keys proxy; 4 adds
// native persistent PTY thread management in hutch-guest (replacing tmux); 5
// gives a terminal to its user, so their processes without one can write to it;
// 6 gives a command an ID, so it outlives the connection it was started over; 7
// takes connections to the box's ports over TCP, which a save leaves open.
//
// Bump it too when a guest change must reach boxes forked from existing environment
// templates: a fork of a template version whose saved memory holds an older protocol
// cold boots with the machine's guest instead of restoring the old one.
const (
	Version = 7
	Port    = 1024
)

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

type ThreadOpKind string

const (
	ThreadNew    ThreadOpKind = "new"
	ThreadRm     ThreadOpKind = "rm"
	ThreadRename ThreadOpKind = "rename"
	ThreadResume ThreadOpKind = "resume"
	ThreadSend   ThreadOpKind = "send"
)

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
	N    int `json:"n"`
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

// StatusParams asks for the workspace's git status. Older guests ignore it.
type StatusParams struct {
	Git bool `json:"git,omitempty"`
}

// Files writes files atomically, owned by User (default dev).
type Files struct {
	User  string `json:"user,omitempty"`
	Files []File `json:"files"`
	// Root makes every path relative to it, reached without following any
	// symlink, and lets files be removed.
	Root string `json:"root,omitempty"`
	// Keep, under Root, leaves a file whose contents are not one of its Was,
	// and fails naming it.
	Keep bool `json:"keep,omitempty"`
}

type File struct {
	// Path is absolute, or under the user's home with a "~/" prefix, or
	// relative to Files.Root.
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Data []byte `json:"data"`
	// Merge deep-merges Data into the existing file instead of replacing it; the
	// format comes from the extension (.json or .toml).
	Merge bool `json:"merge,omitempty"`
	// Delete lists key paths (each as segments, so names with dots stay intact)
	// removed from the existing file before Merge applies Data. Older guests
	// ignore it.
	Delete [][]string `json:"delete,omitempty"`
	// Under Files.Root: Remove deletes the file, and Was is the hex SHA-256 of
	// each content the writer may have left there.
	Remove bool     `json:"remove,omitempty"`
	Was    []string `json:"was,omitempty"`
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
	// PortToken is what a TCP connection to the box's ports must now present. It
	// is new at each start, so a copy of a box never takes its source's.
	PortToken string `json:"port_token,omitempty"`
}

type Exec struct {
	Argv []string `json:"argv"`
	User string   `json:"user,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	Env  []string `json:"env,omitempty"`
	// Stdin means the host sends the command's input as Input frames after the
	// request, ending with InputEOF.
	Stdin bool `json:"stdin,omitempty"`
	// ID names the command, which belongs to the box and not to the connection:
	// the guest keeps it, and its output, for another connection to take up.
	ID string `json:"id"`
	// Attach means the command already started: take it up, never start it.
	Attach bool `json:"attach,omitempty"`
	// Offset is how many bytes of output, both streams together, the host has.
	Offset int64 `json:"offset,omitempty"`
	// Timeout is how many seconds of the box being awake the command may run,
	// 0 for no limit. The host enforces its own; this one outlives the host.
	Timeout int `json:"timeout,omitempty"`
	// Cancel kills the command: its caller gave up.
	Cancel bool `json:"cancel,omitempty"`
	// Quiet means it isn't use of the box: it doesn't keep it awake, and its CPU
	// counts as the desktop's.
	Quiet bool `json:"quiet,omitempty"`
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

type InputType string

const (
	InputStdin      InputType = "stdin"
	InputResize     InputType = "resize"
	InputEOF        InputType = "eof"
	InputVisibility InputType = "visibility"
	// InputAck says an exec's host has its output up to Offset.
	InputAck InputType = "ack"
	// InputDone says the host has an exec's exit, so the guest can forget it.
	InputDone InputType = "done"
)

type Input struct {
	Type       InputType `json:"type"`
	Data       []byte    `json:"data,omitempty"`
	Rows       int       `json:"rows,omitempty"`
	Cols       int       `json:"cols,omitempty"`
	Visibility string    `json:"visibility,omitempty"`
	// Offset is where an exec's InputStdin or InputEOF starts in its input, or
	// how far an InputAck's output goes.
	Offset int64 `json:"offset,omitempty"`
}

type Response struct {
	Type     ResponseType  `json:"type"`
	Version  int           `json:"version,omitempty"`
	Guest    string        `json:"guest,omitempty"`
	Error    string        `json:"error,omitempty"`
	Code     rpc.Kind      `json:"code,omitempty"` // with Error: its kind, from guests that send one
	Data     []byte        `json:"data,omitempty"`
	ExitCode int           `json:"exit_code,omitempty"`
	Status   *Status       `json:"status,omitempty"`
	Thread   *ThreadStatus `json:"thread,omitempty"`
	// Offset, on an exec's RespOK, is how many bytes of its input the command took.
	Offset int64 `json:"offset,omitempty"`
}

// Status is what the guest knows about activity; hutchd adds CPU from the host.
type Status struct {
	Threads  []ThreadStatus `json:"threads"`
	Clients  int            `json:"clients"`  // attached terminal clients, which keep the box awake
	Sessions int            `json:"sessions"` // open exec and terminal sessions
	// InputIdle is the time since the desktop's last input; nil without one to ask.
	InputIdle *time.Duration `json:"input_idle,omitempty"`
	// DesktopCPU is what showing the desktop has cost, which isn't activity.
	DesktopCPU time.Duration `json:"desktop_cpu,omitempty"`
	Ports      []ListenPort  `json:"ports,omitempty"`
	Git        *GitStatus    `json:"git,omitempty"`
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

type ListenPort struct {
	Port     int  `json:"port"`
	Loopback bool `json:"loopback"` // bound to 127.0.0.1 or ::1 only
}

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
	// Viewed: a client shows it in a focused window.
	Viewed bool `json:"viewed,omitempty"`
	// What hutchd started in the thread: the agent (empty for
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

// ThreadsPath keeps the box's thread list on its disk, to recreate agent threads
// after a cold boot.
const ThreadsPath = "/var/lib/hutch-guest/threads.json"

// HiddenAway is the visibility of a client on screen in a window that isn't
// focused: it keeps the box awake without looking at the terminal.
const HiddenAway = "away"

// ServicesPath lists a box's services, one shell command per line, run as dev by
// its init; a SIGHUP to PID 1 applies changes.
const ServicesPath = "/etc/hutch/services"

const RecipeDir = "/var/lib/hutch/recipe"

// EnvPath holds KEY=VALUE lines every process in the box gets: the machine's keys
// proxy and its CA. hutchd writes it.
const EnvPath = "/etc/hutch/env"

// DesktopEnvPath holds more of them in a box with a desktop, and says it has one.
const DesktopEnvPath = "/etc/hutch/desktop"

// DesktopPort is where the desktop is served, on the box's loopback.
const DesktopPort = 6080

// InitStatusPath is where a box's init keeps what it runs: a list of ServiceStatus.
const InitStatusPath = "/run/hutch/init.json"

type ServiceStatus struct {
	Name  string    `json:"name"`
	PID   int       `json:"pid"`
	UID   int       `json:"uid"`
	Since time.Time `json:"since,omitzero"`
	Fails int       `json:"fails"`
}

func (r Response) Err() error {
	msg := rpc.Printable(r.Error)
	if r.Code != "" {
		return rpc.Errorf(r.Code, "%s", msg)
	}
	return errors.New(msg)
}
