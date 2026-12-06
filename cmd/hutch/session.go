package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// The box's agents live in the tmux session "hutch"; each `hutch shell` is its own
// session, shell-1, shell-2, ...
const agentSession = "hutch"

func sessionCommands() []*cobra.Command {
	attach := &cobra.Command{
		Use:     "attach <box>[/<terminal>]",
		Short:   "Attach to a box's terminals (wakes it if asleep)",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			box, n, err := parseTarget(args[0])
			if err != nil {
				return err
			}
			var (
				isAgent bool
				boxInfo api.Box
				hasInfo bool
			)
			if b, err := findBox(ctx, sess, box); err == nil {
				boxInfo, hasInfo = b, true
				target := n
				if target == 0 && len(b.Threads) > 0 {
					// Pick the first live thread, or the lowest-numbered exited one.
					for _, t := range b.Threads {
						if t.State != api.ThreadExited {
							target = t.N
							break
						}
					}
					if target == 0 {
						target = b.Threads[0].N
					}
				}
				for _, t := range b.Threads {
					if t.N == target {
						n = t.N
						isAgent = t.Agent != ""
						if t.Agent != "" && t.State == api.ThreadExited {
							if err := rpc.Call(ctx, sess, api.ThreadResume, api.ThreadTarget{Box: box, N: n}, nil); err != nil {
								return err
							}
						}
						break
					}
				}
			}
			meta := attachMeta(box, n, boxInfo, hasInfo)
			err = attachThread(ctx, sess, box, n, isAgent, meta)
			if isLegacyAttachErr(err) {
				argv := []string{"tmux", "new-session", "-A", "-s", agentSession}
				if n > 0 {
					argv = viewArgv(n)
				}
				return terminal(ctx, sess, box, argv)
			}
			return err
		}),
	}

	shell := &cobra.Command{
		Use:     "shell <box>",
		Short:   "Open a terminal running bash in a box, and attach to it",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			return openShell(ctx, sess, args[0])
		}),
	}
	return []*cobra.Command{attach, shell}
}

func isLegacyAttachErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unsupported request type") ||
		strings.Contains(msg, "unknown method") ||
		strings.Contains(msg, "no thread ")
}

// openShell starts a thread running bash in a box and attaches to it; the thread
// closes when bash exits.
func openShell(ctx context.Context, sess *yamux.Session, box string) error {
	if leadDown {
		// Terminals are the lead's to number; this one lasts as long as the connection.
		return terminal(ctx, sess, box, []string{"sh", "-c", "cd /workspace 2>/dev/null; exec bash -l"})
	}
	var t api.Thread
	if err := rpc.Call(ctx, sess, api.ThreadNew, api.ThreadParams{Box: box, Cmd: "bash"}, &t); err != nil {
		return err
	}
	b, berr := findBox(ctx, sess, box)
	meta := attachMeta(box, t.N, b, berr == nil)
	err := attachThread(ctx, sess, box, t.N, false, meta)
	if isLegacyAttachErr(err) {
		return terminal(ctx, sess, box, shellViewArgv(t.N))
	}
	return err
}

type attachStatus struct {
	label  string // e.g. "misty-owl/1"
	worker string // e.g. "homelab" or worker name
	branch string // optional git branch
}

func attachMeta(box string, n int, b api.Box, hasBox bool) attachStatus {
	label := box
	if n > 0 {
		label = fmt.Sprintf("%s/%d", box, n)
	}
	worker := ""
	branch := ""
	if hasBox {
		worker = b.Machine
		if worker == "" {
			worker = machineTarget()
		}
		if worker == "" {
			worker = b.Worker
		}
		branch = b.Branch
	} else {
		worker = machineTarget()
	}
	if worker == "" {
		worker = "local"
	}
	return attachStatus{label: label, worker: worker, branch: branch}
}

func (s attachStatus) title() string {
	return fmt.Sprintf("hutch: %s @ %s", s.label, s.worker)
}

func (s attachStatus) renderBar(cols int) string {
	if cols <= 0 {
		return ""
	}
	left := fmt.Sprintf(" hutch  %s  @ %s", s.label, s.worker)
	if s.branch != "" {
		cand := left + "  (" + s.branch + ")"
		if len(cand)+18 <= cols {
			left = cand
		}
	}
	right := "Ctrl-] detach "
	if len(left)+len(right)+1 > cols {
		if len(left) > cols {
			left = left[:cols]
		}
		return left + strings.Repeat(" ", max(0, cols-len(left)))
	}
	gap := cols - len(left) - len(right)
	return left + strings.Repeat(" ", gap) + right
}

// attachThread connects this terminal directly to a native hutch-guest PTY
// thread (protocol v4+), with a pinned 1-line box/worker bar, window title,
// Ctrl-] detach, and clean exit handling.
func attachThread(ctx context.Context, sess *yamux.Session, box string, n int, isAgent bool, meta attachStatus) error {
	detached, err := connectTerminalOpts(box, "", true, &meta, func(rows, cols int) (net.Conn, error) {
		return rpc.OpenStream(ctx, sess, api.BoxAttach, api.AttachParams{ID: box, N: n, Rows: rows, Cols: cols})
	})
	if detached {
		fmt.Fprintf(os.Stderr, "[hutch] detached from %s (@ %s)\n", meta.label, meta.worker)
		return nil
	}
	if err == nil && isAgent {
		fmt.Fprintf(os.Stderr, "\n[hutch] %s exited. Reattach to resume: hutch attach %s\n", meta.label, meta.label)
	}
	return err
}

// terminal runs argv on a pseudo-terminal in the box, connected to this terminal.
func terminal(ctx context.Context, sess *yamux.Session, box string, argv []string) error {
	return connectTerminal(box, "", func(rows, cols int) (net.Conn, error) {
		return rpc.OpenStream(ctx, sess, api.BoxPTY, api.PTYParams{ID: box, Argv: argv, User: "dev",
			Term: os.Getenv("TERM"), Rows: rows, Cols: cols})
	})
}

// serialConsole connects this terminal to a running box's serial console.
func serialConsole(ctx context.Context, sess *yamux.Session, box string) error {
	banner := fmt.Sprintf("Connected to %s's serial console. Press Enter for a prompt; Enter ~ . quits.", box)
	return connectTerminal(box, banner, func(int, int) (net.Conn, error) {
		return rpc.OpenStream(ctx, sess, api.BoxSerial, api.ConsoleParams{ID: box})
	})
}

// escape filters keystrokes for a serial console, which has no exit of its own: "~."
// at the start of a line quits, as in ssh, and "~~" sends one "~". Hutch's local tmux
// already binds Ctrl-] and Ctrl-\, so those can't be the escape.
type escape struct {
	lineStart, tilde bool
}

func (e *escape) filter(in []byte) (out []byte, quit bool) {
	for _, b := range in {
		switch {
		case e.tilde:
			e.tilde = false
			if b == '.' {
				return out, true
			}
			out = append(out, '~')
			if b == '~' {
				continue
			}
		case e.lineStart && b == '~':
			e.tilde = true
			continue
		}
		out = append(out, b)
		e.lineStart = b == '\r' || b == '\n'
	}
	return out, false
}

// connectTerminal relays a terminal stream that speaks guestproto Input and Response
// frames. A banner means a serial console: it is printed on connect and "~." quits.
func connectTerminal(box, banner string, open func(rows, cols int) (net.Conn, error)) error {
	_, err := connectTerminalOpts(box, banner, false, nil, open)
	return err
}

// connectTerminalOpts relays a terminal stream. When ctrlBracketDetach is true
// (native thread attach), Ctrl-] (0x1d) detaches cleanly without ending the
// remote process; when status is non-nil, the bottom row shows box/worker info
// and the remote PTY gets rows-1 so apps never collide with the bar.
func connectTerminalOpts(box, banner string, ctrlBracketDetach bool, status *attachStatus, open func(rows, cols int) (net.Conn, error)) (detached bool, err error) {
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return false, errors.New("needs an interactive terminal")
	}
	cols, rows, err := term.GetSize(out)
	if err != nil {
		return false, err
	}
	ptyRows := func(total int) int {
		if status != nil && total > 3 {
			return total - 1
		}
		return total
	}
	conn, err := open(ptyRows(rows), cols)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	var first guestproto.Response
	if err := wire.Read(conn, &first); err != nil {
		return false, fmt.Errorf("open terminal: %w", err)
	}
	if first.Type == guestproto.RespError {
		return false, errors.New(first.Error)
	}
	if banner != "" {
		fmt.Fprintln(os.Stderr, banner)
	}

	old, err := term.MakeRaw(in)
	if err != nil {
		return false, err
	}
	var (
		outMu       sync.Mutex
		clearOnce   sync.Once
		inAltScreen bool
	)
	curCols, curRows := cols, rows
	drawBar := func(r, c int) {
		if status == nil || r <= 3 || c <= 0 {
			return
		}
		bar := status.renderBar(c)
		// Save cursor, set scroll region to rows 1..(r-1), paint muted bottom bar on row r, restore cursor.
		fmt.Fprintf(os.Stdout, "\x1b7\x1b[1;%dr\x1b[%d;1H\x1b[48;5;235;38;5;250m%s\x1b[0m\x1b8\x1b]0;%s\x07",
			r-1, r, bar, status.title())
	}
	clearBar := func() {
		clearOnce.Do(func() {
			outMu.Lock()
			if ctrlBracketDetach {
				// Cleanly undo modes an attached TUI (like Claude Code) may have
				// enabled so the user's shell isn't stuck in Kitty keyboard / mouse /
				// bracketed-paste / alt-screen mode after detaching.
				if inAltScreen {
					fmt.Fprint(os.Stdout, "\x1b[?1049l")
				}
				fmt.Fprint(os.Stdout, "\x1b[<u\x1b[>4;0m\x1b[?2004l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?25h\x1b[0m")
			}
			if status != nil && curRows > 3 {
				fmt.Fprintf(os.Stdout, "\x1b[r\x1b[%d;1H\x1b[2K\x1b]0;\x07", curRows)
			}
			outMu.Unlock()
		})
	}
	defer func() {
		clearBar()
		term.Restore(in, old)
	}()

	if status != nil && rows > 3 {
		outMu.Lock()
		// Ensure cursor is above the reserved bottom row (handles prompt on last row).
		fmt.Fprint(os.Stdout, "\n\x1b[A")
		drawBar(rows, cols)
		outMu.Unlock()
	}

	var mu sync.Mutex
	send := func(i guestproto.Input) error {
		mu.Lock()
		defer mu.Unlock()
		return wire.Write(conn, i)
	}

	prepareTerminal()
	winch, stop := resized()
	defer stop()
	go func() {
		for range winch {
			if c, r, err := term.GetSize(out); err == nil {
				outMu.Lock()
				curCols, curRows = c, r
				drawBar(r, c)
				outMu.Unlock()
				send(guestproto.Input{Type: guestproto.InputResize, Rows: ptyRows(r), Cols: c})
			}
		}
	}()
	done := make(chan struct{})
	defer close(done)
	var quit atomic.Bool
	esc := &escape{lineStart: true}
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := os.Stdin.Read(buf)
			select {
			case <-done:
				return
			default:
			}
			data := append([]byte(nil), buf[:n]...)
			if ctrlBracketDetach {
				if prefix, ok := splitDetachKey(data); ok {
					data = prefix
					quit.Store(true)
				}
			} else if banner != "" {
				var q bool
				data, q = esc.filter(data)
				quit.Store(q)
			}
			if len(data) > 0 && send(guestproto.Input{Type: guestproto.InputStdin, Data: data}) != nil {
				return
			}
			if quit.Load() {
				conn.SetDeadline(time.Now())
				conn.Close()
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var r guestproto.Response
		if err := wire.Read(conn, &r); err != nil {
			clearBar()
			term.Restore(in, old)
			if quit.Load() {
				fmt.Fprintln(os.Stderr)
				return true, nil
			}
			return false, fmt.Errorf("connection to %s lost: %w", box, err)
		}
		switch r.Type {
		case guestproto.RespStdout:
			outMu.Lock()
			inAltScreen = trackAltScreen(r.Data, inAltScreen)
			os.Stdout.Write(r.Data)
			if status != nil && needsBarRedraw(r.Data) {
				drawBar(curRows, curCols)
			}
			outMu.Unlock()
		case guestproto.RespExit:
			if r.ExitCode != 0 {
				clearBar()
				term.Restore(in, old)
				return false, exitError(r.ExitCode)
			}
			return false, nil
		case guestproto.RespError:
			clearBar()
			term.Restore(in, old)
			return false, errors.New(r.Error)
		}
	}
}

func needsBarRedraw(data []byte) bool {
	s := string(data)
	return strings.Contains(s, "\x1b[2J") ||
		strings.Contains(s, "\x1b[3J") ||
		strings.Contains(s, "\x1b[?1049") ||
		strings.Contains(s, "\x1bc") ||
		strings.Contains(s, "\x1b[r")
}

func trackAltScreen(data []byte, current bool) bool {
	s := string(data)
	enter := max(strings.LastIndex(s, "\x1b[?1049h"), strings.LastIndex(s, "\x1b[?1047h"), strings.LastIndex(s, "\x1b[?47h"))
	leave := max(strings.LastIndex(s, "\x1b[?1049l"), strings.LastIndex(s, "\x1b[?1047l"), strings.LastIndex(s, "\x1b[?47l"))
	if enter < 0 && leave < 0 {
		return current
	}
	return enter > leave
}

// splitDetachKey detects Ctrl-] in stdin: raw ASCII GS (0x1d), Kitty keyboard
// protocol CSI u sequences (\x1b[93;5u, \x1b[93;5:1u, etc.), and xterm
// modifyOtherKeys (\x1b[27;5;93~). Returns any bytes before the earliest match.
func splitDetachKey(data []byte) ([]byte, bool) {
	earliest := -1
	if idx := strings.IndexByte(string(data), 0x1d); idx >= 0 {
		earliest = idx
	}
	for i := 0; i+3 < len(data); i++ {
		if earliest >= 0 && i >= earliest {
			break
		}
		if data[i] != 0x1b || data[i+1] != '[' {
			continue
		}
		j := i + 2
		for j < len(data) && data[j] >= 0x30 && data[j] <= 0x3f {
			j++
		}
		if j >= len(data) {
			break
		}
		if isCtrlBracketCSI(string(data[i+2:j]), data[j]) {
			earliest = i
			break
		}
		i = j
	}
	if earliest < 0 {
		return data, false
	}
	return data[:earliest], true
}

func isCtrlBracketCSI(params string, final byte) bool {
	parts := strings.Split(params, ";")
	switch final {
	case 'u':
		// Kitty keyboard protocol: <key[:shifted[:base]]>;<mod[:event]>u
		if len(parts) < 2 || !csiKeyIsRightBracket(parts[0]) {
			return false
		}
		return csiModIsCtrlPress(parts[1])
	case '~':
		// xterm modifyOtherKeys: 27;<mod>;93~
		if len(parts) != 3 || parts[0] != "27" || parts[2] != "93" {
			return false
		}
		return csiModIsCtrlPress(parts[1])
	}
	return false
}

func csiKeyIsRightBracket(keySpec string) bool {
	sub := strings.Split(keySpec, ":")
	if sub[0] == "93" {
		return true
	}
	// Base-layout codepoint (3rd sub-parameter) for non-US keyboard layouts.
	return len(sub) >= 3 && sub[2] == "93"
}

func csiModIsCtrlPress(modSpec string) bool {
	sub := strings.Split(modSpec, ":")
	mod, err := strconv.Atoi(sub[0])
	if err != nil || mod < 1 {
		return false
	}
	// Ignore key release (event=3); accept press (1), repeat (2), or omitted.
	if len(sub) >= 2 && sub[1] != "" && sub[1] != "1" && sub[1] != "2" {
		return false
	}
	bits := mod - 1
	// Ctrl (4) set; Alt (2), Super (8), Hyper (16), Meta (32) unset.
	return bits&4 != 0 && bits&(2|8|16|32) == 0
}

// viewArgv attaches a thread in a session of its own grouped with the box's
// "hutch" session, so several viewers can each show a different thread.
func viewArgv(n int) []string {
	b := make([]byte, 4)
	rand.Read(b)
	name := "view-" + hex.EncodeToString(b)
	return []string{"tmux", "new-session", "-t", agentSession, "-s", name,
		";", "set-option", "destroy-unattached", "on", ";", "select-window", "-t", name + ":" + strconv.Itoa(n)}
}

// shellViewArgv is viewArgv for a shell: when the shell exits and its window
// closes, the view ends too, instead of tmux showing another of the box's
// terminals in its place.
func shellViewArgv(n int) []string {
	view := viewArgv(n)
	name := view[5]
	script := `w=$(tmux display-message -p -t "$1:$2" '#{window_id}') || exit
shift 2
exec "$@" \; set-hook -t "$name" window-unlinked "if -F '#{==:#{hook_window},$w}' 'kill-session -t $name'"`
	return append([]string{"sh", "-c", "name=" + name + "\n" + script, "sh", agentSession, strconv.Itoa(n)}, view...)
}
